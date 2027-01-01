package library

import (
	"cmp"
	"crypto/rand"
	"errors"
	"fmt"
	"io/fs"
	"log/slog"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"time"
)

// Batches live in downloads/<platform>/<username>/.trash/<batch>/; the batch name is its state, so each rename is an atomic step.
const (
	trashDir    = ".trash"
	undoPrefix  = "undo-"
	purgePrefix = "purge-"
	// batchID matches what rand.Text makes.
	batchID = "[A-Z2-7]{26}"
)

// A batch that can still be undone is named <deadline in unix ms>-<id>.
var trashTokenRe = regexp.MustCompile(`^([0-9]{13})-(` + batchID + `)$`)

// undo- is being filled or restored, purge- is being deleted; a restart finishes either.
var claimedRe = regexp.MustCompile("^(" + undoPrefix + "|" + purgePrefix + ")" + batchID + "$")

// lstat is a variable so that a test can make the disk fail.
var lstat = os.Lstat

type DeleteResult struct {
	Deleted int `json:"deleted"`
	Absent  int `json:"absent"`
	Failed  int `json:"failed"`
	// Gone lists the files that left the account, and Thumbs counts the removed previews; a file that can come back keeps its preview.
	Gone   []string `json:"-"`
	Thumbs Usage    `json:"-"`
}

// Settled is what SettleTrash changed.
type Settled struct {
	Restored []File
	// Thumbs counts the removed previews.
	Thumbs Usage
	// Next is the deadline of the oldest batch that can still be undone, if any.
	Next time.Time
}

func (t Target) batchPath(batch string) string { return filepath.Join(t.Dir(), trashDir, batch) }

// Trash returns the token that brings the files back within the keep time. It is empty when no file moved.
func (t Target) Trash(names []string, keep time.Duration) (result DeleteResult, token string, err error) {
	seen := map[string]bool{}
	for _, name := range names {
		if !VisibleName(name) {
			return result, "", ErrInvalidName
		}
		seen[name] = true
	}
	if err := CheckDisk(); err != nil {
		return result, "", err
	}
	if err := t.checkTrash(); err != nil && !errors.Is(err, fs.ErrNotExist) {
		return result, "", err
	}
	id := rand.Text()
	filling := t.batchPath(undoPrefix + id)
	var absent []string
	for name := range seen {
		f, err := t.OpenMedia(name)
		if err == nil {
			_ = f.Close()
			err = cmp.Or(os.MkdirAll(filling, 0755), os.Rename(t.Path(name), filepath.Join(filling, name)))
		}
		// Files that already moved come back when the half-filled batch is settled.
		if err = orUnavailable(err); errors.Is(err, ErrUnavailable) {
			return DeleteResult{}, "", err
		}
		switch {
		case errors.Is(err, fs.ErrNotExist):
			result.Absent++
			absent = append(absent, name)
		case err != nil:
			result.Failed++
			continue
		default:
			result.Deleted++
		}
		result.Gone = append(result.Gone, name)
	}
	result.Thumbs, err = t.forgetFiles(absent)
	if errors.Is(err, ErrUnavailable) {
		return DeleteResult{}, "", err
	}
	if result.Deleted == 0 {
		_ = os.Remove(filling)
		_ = os.Remove(filepath.Dir(filling))
		return result, "", err
	}
	token = fmt.Sprintf("%013d-%s", time.Now().Add(keep).UnixMilli(), id)
	if rerr := os.Rename(filling, t.batchPath(token)); rerr != nil {
		_, err := t.restore(undoPrefix + id)
		return DeleteResult{}, "", orUnavailable(errors.Join(rerr, err))
	}
	return result, token, err
}

// batches lists the known batches, oldest first. Anything else in the trash folder, such as a symlink, is not ours and stays.
func (t Target) batches() ([]string, error) {
	if err := t.checkTrash(); err != nil {
		return nil, err
	}
	entries, err := os.ReadDir(filepath.Join(t.Dir(), trashDir))
	var names []string
	for _, e := range entries {
		if e.IsDir() && (trashTokenRe.MatchString(e.Name()) || claimedRe.MatchString(e.Name())) {
			names = append(names, e.Name())
		}
	}
	return names, err
}

func (t Target) checkTrash() error {
	if err := t.checkDirs(Root, false); err != nil {
		return err
	}
	info, err := os.Lstat(filepath.Join(t.Dir(), trashDir))
	if err == nil && !info.IsDir() {
		return ErrInvalidName
	}
	return err
}

// ClaimUndo stops a batch from being purged and returns the account that owns it. SettleTrash then puts the files back.
func ClaimUndo(token, thumbsDir string) (Target, error) {
	m := trashTokenRe.FindStringSubmatch(token)
	if m == nil {
		return Target{}, ErrInvalidName
	}
	if err := CheckDisk(); err != nil {
		return Target{}, err
	}
	// an account rename can move the batch during the first look
	for range 2 {
		for _, t := range TrashAccounts(thumbsDir) {
			batches, _ := t.batches()
			// An earlier claim that could not finish may be repeated.
			if slices.Contains(batches, undoPrefix+m[2]) {
				return t, nil
			}
			if !slices.Contains(batches, token) {
				continue
			}
			if err := os.Rename(t.batchPath(token), t.batchPath(undoPrefix+m[2])); !errors.Is(err, fs.ErrNotExist) {
				return t, orUnavailable(err)
			}
		}
	}
	return Target{}, orUnavailable(fs.ErrNotExist)
}

// SettleTrash finishes every claimed and expired batch. Run it while no sync uses the account. ErrUnavailable means some batches wait for the disk.
func (t Target) SettleTrash() (done Settled, err error) {
	if err := CheckDisk(); err != nil {
		return done, err
	}
	batches, err := t.batches()
	if err = orUnavailable(err); errors.Is(err, fs.ErrNotExist) {
		return done, nil
	}
	for _, name := range batches {
		batch := name
		if m := trashTokenRe.FindStringSubmatch(name); m != nil {
			ms, _ := strconv.ParseInt(m[1], 10, 64)
			if deadline := time.UnixMilli(ms); time.Now().Before(deadline) {
				if done.Next.IsZero() || deadline.Before(done.Next) {
					done.Next = deadline
				}
				continue
			}
			batch = purgePrefix + m[2]
			if rerr := os.Rename(t.batchPath(name), t.batchPath(batch)); rerr != nil {
				// an undo claimed it first; that request settles it
				if rerr = orUnavailable(rerr); !errors.Is(rerr, fs.ErrNotExist) {
					err = errors.Join(err, rerr)
				}
				continue
			}
		}
		if strings.HasPrefix(batch, purgePrefix) {
			thumbs, perr := t.purge(batch)
			done.Thumbs.add(thumbs)
			err = errors.Join(err, orUnavailable(perr))
		} else {
			restored, rerr := t.restore(batch)
			done.Restored = append(done.Restored, restored...)
			err = errors.Join(err, orUnavailable(rerr))
		}
	}
	_ = os.Remove(filepath.Join(t.Dir(), trashDir))
	return done, err
}

// clearTrash deletes the trash folder dir. Renaming a batch first decides the race with ClaimUndo: whoever renames it owns it.
func clearTrash(dir string) error {
	entries, err := os.ReadDir(dir)
	if err != nil {
		return err
	}
	for _, e := range entries {
		name := e.Name()
		if m := trashTokenRe.FindStringSubmatch(name); m != nil {
			err := os.Rename(filepath.Join(dir, name), filepath.Join(dir, purgePrefix+m[2]))
			if errors.Is(err, fs.ErrNotExist) {
				continue
			}
			if err != nil {
				return err
			}
			name = purgePrefix + m[2]
		}
		if claimedRe.MatchString(name) && strings.HasPrefix(name, undoPrefix) {
			continue
		}
		if err := os.RemoveAll(filepath.Join(dir, name)); err != nil {
			return err
		}
	}
	_ = os.Remove(dir)
	return nil
}

func (t Target) batchFiles(batch string) ([]string, error) {
	entries, err := os.ReadDir(t.batchPath(batch))
	names := make([]string, len(entries))
	for i, e := range entries {
		names[i] = e.Name()
	}
	return names, err
}

func (t Target) restore(batch string) (restored []File, err error) {
	names, err := t.batchFiles(batch)
	if err != nil {
		return nil, err
	}
	for _, name := range names {
		src, dst := filepath.Join(t.batchPath(batch), name), t.Path(name)
		info, err := os.Lstat(src)
		if err != nil {
			return restored, err
		}
		// a sync may have downloaded the file again; that copy stays and the hidden one is set aside
		_, err = lstat(dst)
		if err == nil {
			dst = filepath.Join(Root, duplicatesDir, t.Platform, t.Username, batch, name)
			if err := os.MkdirAll(filepath.Dir(dst), 0755); err != nil {
				return restored, err
			}
			slog.Info("Undo found a newer copy, the deleted one was set aside", "user", t.Username, "platform", t.Platform, "file", name, "moved_to", dst)
			if _, err = lstat(dst); err == nil {
				err = fs.ErrExist
			}
		}
		// Any other error may hide a file that the rename would overwrite.
		if !errors.Is(err, fs.ErrNotExist) {
			return restored, fmt.Errorf("check %s: %w", dst, err)
		}
		if err := os.Rename(src, dst); err != nil {
			return restored, err
		}
		if dst == t.Path(name) {
			restored = append(restored, File{Name: name, Size: info.Size()})
		}
	}
	// a full sync rebuilds the archive from disk and may have dropped the hidden videos
	if err := t.SyncArchive(false); err != nil {
		return restored, err
	}
	return restored, os.Remove(t.batchPath(batch))
}

func (t Target) purge(batch string) (thumbs Usage, err error) {
	names, err := t.batchFiles(batch)
	if err != nil {
		return thumbs, err
	}
	if thumbs, err = t.forgetFiles(names); err != nil {
		return thumbs, err
	}
	// RemoveAll also succeeds when the disk vanished with the batch.
	return thumbs, cmp.Or(os.RemoveAll(t.batchPath(batch)), CheckDisk())
}

// forgetFiles drops the previews and archive entries of the named files. It skips files that are back on disk or that an undo can still bring back.
func (t Target) forgetFiles(names []string) (thumbs Usage, err error) {
	kept := map[string]bool{}
	present, err := t.listNames()
	if err != nil && !errors.Is(err, fs.ErrNotExist) {
		return thumbs, err
	}
	for _, name := range present {
		kept[name] = true
	}
	batches, err := t.batches()
	if err != nil && !errors.Is(err, fs.ErrNotExist) {
		return thumbs, err
	}
	for _, batch := range batches {
		if strings.HasPrefix(batch, purgePrefix) {
			continue
		}
		hidden, err := t.batchFiles(batch)
		if err != nil {
			return thumbs, err
		}
		for _, name := range hidden {
			kept[name] = true
		}
	}
	// Checked after the listings, because without the disk every file looks deleted.
	if err := CheckDisk(); err != nil {
		return thumbs, err
	}
	names = slices.DeleteFunc(names, func(name string) bool { return kept[name] })
	for _, name := range names {
		thumbs.add(t.removeThumbs(name))
	}
	return thumbs, t.forget(names)
}

func (t Target) HasTrash() bool { return t.checkTrash() == nil }

func TrashAccounts(thumbsDir string) []Target {
	return slices.DeleteFunc(AllAccounts(thumbsDir), func(t Target) bool { return !t.HasTrash() })
}
