package library

import (
	"errors"
	"io/fs"
	"os"
	"strings"
)

const tempDirPrefix = ".idolhub-original-"

// ErrChanged means the file is not the one that was examined before.
var ErrChanged = errors.New("the file changed meanwhile")

// TempDir creates a hidden folder next to the media files, so that a finished file can be renamed into place. It never creates the account folder.
func (t Target) TempDir() (string, error) {
	if err := CheckDisk(); err != nil {
		return "", err
	}
	if err := t.checkDirs(Root, false); err != nil {
		return "", err
	}
	return os.MkdirTemp(t.Dir(), tempDirPrefix)
}

// RemoveTempDirs deletes what a crash left behind. Call it while nothing downloads.
func (t Target) RemoveTempDirs() error {
	if err := t.checkDirs(Root, false); err != nil {
		return err
	}
	entries, err := os.ReadDir(t.Dir())
	if err != nil {
		return err
	}
	for _, e := range entries {
		if e.IsDir() && strings.HasPrefix(e.Name(), tempDirPrefix) {
			err = errors.Join(err, os.RemoveAll(t.Path(e.Name())))
		}
	}
	return err
}

func (t Target) Stat(name string) (fs.FileInfo, error) {
	f, err := t.OpenMedia(name)
	if err != nil {
		return nil, err
	}
	defer func() { _ = f.Close() }()
	return f.Stat()
}

// Add moves a finished file from a TempDir to a name that must be free.
func (t Target) Add(src, name string) error {
	if _, err := os.Lstat(t.Path(name)); !errors.Is(err, fs.ErrNotExist) {
		if err == nil {
			err = fs.ErrExist
		}
		return err
	}
	return t.moveIn(src, name)
}

// Replace puts a finished file from a TempDir in the place of the examined one. The old file stays whole until the rename.
func (t Target) Replace(src, name string, examined fs.FileInfo) error {
	now, err := t.Stat(name)
	if err != nil {
		return orUnavailable(err)
	}
	if now.Size() != examined.Size() || !now.ModTime().Equal(examined.ModTime()) {
		return ErrChanged
	}
	return t.moveIn(src, name)
}

// moveIn flushes the file first: after a power loss the name must not point to an empty file.
func (t Target) moveIn(src, name string) error {
	if !VisibleName(name) {
		return ErrInvalidName
	}
	f, err := os.OpenFile(src, os.O_RDWR, 0)
	if err != nil {
		return err
	}
	if err := errors.Join(f.Sync(), f.Close()); err != nil {
		return err
	}
	return os.Rename(src, t.Path(name))
}
