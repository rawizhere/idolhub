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
)

// A batch that can still be undone is named <deadline in unix ms>-<id>.
var trashTokenRe = regexp.MustCompile(`^([0-9]{13})-([A-Z0-9]+)$`)

// undo- is being filled or restored, purge- is being deleted; a restart finishes either.
var claimedRe = regexp.MustCompile("^(" + undoPrefix + "|" + purgePrefix + ")[A-Z0-9]+$")

type DeleteResult struct {
	Deleted int `json:"deleted"`
	Absent  int `json:"absent"`
	Failed  int `json:"failed"`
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
		switch {
		case errors.Is(err, fs.ErrNotExist):
			result.Absent++
			absent = append(absent, name)
		case err != nil:
			result.Failed++
		default:
			result.Deleted++
		}
	}
	err = t.forgetFiles(absent)
	if result.Deleted == 0 {
		_ = os.Remove(filling)
		_ = os.Remove(filepath.Dir(filling))
		return result, "", err
	}
	token = fmt.Sprintf("%013d-%s", time.Now().Add(keep).UnixMilli(), id)
	if rerr := os.Rename(filling, t.batchPath(token)); rerr != nil {
		return DeleteResult{}, "", errors.Join(rerr, t.restore(undoPrefix+id))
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
	// an account rename can move the batch during the first look
	for range 2 {
		for _, t := range TrashAccounts(thumbsDir) {
			if batches, _ := t.batches(); !slices.Contains(batches, token) {
				continue
			}
			if err := os.Rename(t.batchPath(token), t.batchPath(undoPrefix+m[2])); !errors.Is(err, fs.ErrNotExist) {
				return t, err
			}
		}
	}
	return Target{}, fs.ErrNotExist
}

// SettleTrash finishes every claimed and expired batch and returns the next deadline, if any. Run it while no sync uses the account.
func (t Target) SettleTrash() (next time.Time, err error) {
	batches, err := t.batches()
	if errors.Is(err, fs.ErrNotExist) {
		return next, nil
	}
	for _, name := range batches {
		batch := name
		if m := trashTokenRe.FindStringSubmatch(name); m != nil {
			ms, _ := strconv.ParseInt(m[1], 10, 64)
			if deadline := time.UnixMilli(ms); time.Now().Before(deadline) {
				if next.IsZero() || deadline.Before(next) {
					next = deadline
				}
				continue
			}
			batch = purgePrefix + m[2]
			if rerr := os.Rename(t.batchPath(name), t.batchPath(batch)); rerr != nil {
				// an undo claimed it first; that request settles it
				if !errors.Is(rerr, fs.ErrNotExist) {
					err = errors.Join(err, rerr)
				}
				continue
			}
		}
		if strings.HasPrefix(batch, purgePrefix) {
			err = errors.Join(err, t.purge(batch))
		} else {
			err = errors.Join(err, t.restore(batch))
		}
	}
	_ = os.Remove(filepath.Join(t.Dir(), trashDir))
	return next, err
}

func (t Target) batchFiles(batch string) ([]string, error) {
	entries, err := os.ReadDir(t.batchPath(batch))
	names := make([]string, len(entries))
	for i, e := range entries {
		names[i] = e.Name()
	}
	return names, err
}

func (t Target) restore(batch string) error {
	names, err := t.batchFiles(batch)
	if err != nil {
		return err
	}
	for _, name := range names {
		dst := t.Path(name)
		// a sync may have downloaded the file again; that copy stays and the hidden one is set aside
		if _, err := os.Lstat(dst); err == nil {
			dst = filepath.Join(Root, duplicatesDir, t.Platform, t.Username, batch, name)
			if err := os.MkdirAll(filepath.Dir(dst), 0755); err != nil {
				return err
			}
			slog.Info("Undo found a newer copy, the deleted one was set aside", "user", t.Username, "platform", t.Platform, "file", name, "moved_to", dst)
		}
		if err := os.Rename(filepath.Join(t.batchPath(batch), name), dst); err != nil {
			return err
		}
	}
	// a full sync rebuilds the archive from disk and may have dropped the hidden videos
	if err := t.SyncArchive(false); err != nil {
		return err
	}
	return os.Remove(t.batchPath(batch))
}

func (t Target) purge(batch string) error {
	names, err := t.batchFiles(batch)
	if err != nil {
		return err
	}
	if err := t.forgetFiles(names); err != nil {
		return err
	}
	return os.RemoveAll(t.batchPath(batch))
}

// forgetFiles drops the previews and archive entries of the named files. It skips files that are back on disk or that an undo can still bring back.
func (t Target) forgetFiles(names []string) error {
	kept := map[string]bool{}
	for _, name := range t.Names() {
		kept[name] = true
	}
	batches, err := t.batches()
	if err != nil && !errors.Is(err, fs.ErrNotExist) {
		return err
	}
	for _, batch := range batches {
		if strings.HasPrefix(batch, purgePrefix) {
			continue
		}
		hidden, err := t.batchFiles(batch)
		if err != nil {
			return err
		}
		for _, name := range hidden {
			kept[name] = true
		}
	}
	names = slices.DeleteFunc(names, func(name string) bool { return kept[name] })
	for _, name := range names {
		t.removeThumbs(name)
	}
	return t.forget(names)
}

func TrashAccounts(thumbsDir string) []Target {
	return slices.DeleteFunc(allAccounts(thumbsDir), func(t Target) bool { return t.checkTrash() != nil })
}
