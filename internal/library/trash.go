package library

import (
	"cmp"
	"crypto/rand"
	"errors"
	"fmt"
	"io/fs"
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
	trashDir = ".trash"
	// Being filled or restored: a restart puts the files back.
	undoPrefix = "undo-"
	// Being deleted for good: a restart finishes it.
	purgePrefix = "purge-"
)

// A batch that can still be undone is named <deadline in unix ms>-<id>.
var trashTokenRe = regexp.MustCompile(`^([0-9]{13})-([A-Z0-9]+)$`)

type DeleteResult struct {
	Deleted int `json:"deleted"`
	Absent  int `json:"absent"`
	Failed  int `json:"failed"`
}

func (t Target) batchPath(batch string) string { return filepath.Join(t.Dir(), trashDir, batch) }

// Trash hides the named files for the keep time and returns the token that brings them back. The token is empty when no file moved.
func (t Target) Trash(names []string, keep time.Duration) (result DeleteResult, token string, err error) {
	seen := map[string]bool{}
	for _, name := range names {
		if !VisibleName(name) {
			return result, "", ErrInvalidName
		}
		seen[name] = true
	}
	if err := t.checkDirs(Root, false); err != nil && !errors.Is(err, fs.ErrNotExist) {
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

// ClaimUndo stops a batch from being purged and returns the account that owns it. Restore then puts the files back.
func ClaimUndo(token, thumbsDir string) (Target, error) {
	m := trashTokenRe.FindStringSubmatch(token)
	if m == nil {
		return Target{}, ErrInvalidName
	}
	// the account may have been renamed since the delete
	paths, _ := filepath.Glob(filepath.Join(Root, "*", "*", trashDir, token))
	if len(paths) == 0 {
		return Target{}, fs.ErrNotExist
	}
	account := filepath.Dir(filepath.Dir(paths[0]))
	t, err := Open(filepath.Base(filepath.Dir(account)), filepath.Base(account), thumbsDir)
	if err != nil {
		return Target{}, err
	}
	return t, os.Rename(paths[0], t.batchPath(undoPrefix+m[2]))
}

// SettleTrash restores the claimed batches and deletes the expired ones. It returns when the next batch expires, zero if none is left.
// Run it while no sync uses the account.
func (t Target) SettleTrash() (next time.Time, err error) {
	entries, rerr := os.ReadDir(filepath.Join(t.Dir(), trashDir))
	if rerr != nil {
		if errors.Is(rerr, fs.ErrNotExist) {
			rerr = nil
		}
		return next, rerr
	}
	for _, e := range entries {
		batch := e.Name()
		if m := trashTokenRe.FindStringSubmatch(batch); m != nil {
			ms, _ := strconv.ParseInt(m[1], 10, 64)
			if deadline := time.UnixMilli(ms); time.Now().Before(deadline) {
				if next.IsZero() || deadline.Before(next) {
					next = deadline
				}
				continue
			}
			batch = purgePrefix + m[2]
			if rerr := os.Rename(t.batchPath(e.Name()), t.batchPath(batch)); rerr != nil {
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
		// a sync may have downloaded the file again; that copy stays
		if _, err := os.Lstat(t.Path(name)); err == nil {
			continue
		}
		if err := os.Rename(filepath.Join(t.batchPath(batch), name), t.Path(name)); err != nil {
			return err
		}
	}
	// a full sync rebuilds the archive from disk and may have dropped the hidden videos
	if err := t.SyncArchive(false); err != nil {
		return err
	}
	return os.RemoveAll(t.batchPath(batch))
}

func (t Target) purge(batch string) error {
	names, err := t.batchFiles(batch)
	if err != nil {
		return err
	}
	// a file that a sync downloaded again keeps its preview and archive entry
	names = slices.DeleteFunc(names, func(name string) bool {
		_, err := os.Lstat(t.Path(name))
		return err == nil
	})
	if err := t.forgetFiles(names); err != nil {
		return err
	}
	return os.RemoveAll(t.batchPath(batch))
}

// forgetFiles drops what the library keeps about files that are gone: previews and download archive entries.
func (t Target) forgetFiles(names []string) error {
	for _, name := range names {
		t.removeThumbs(name)
	}
	return t.forget(names)
}

// TrashAccounts lists the accounts that hold deleted files.
func TrashAccounts(thumbsDir string) []Target {
	return slices.DeleteFunc(allAccounts(thumbsDir), func(t Target) bool {
		_, err := os.Stat(filepath.Join(t.Dir(), trashDir))
		return err != nil
	})
}
