package library

import (
	"cmp"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync/atomic"
)

const diskMarker = ".idolhub"

// ErrUnavailable means the media folder is not the one this library was stored in, for example an empty mount point.
var ErrUnavailable = errors.New("the media disk is unavailable: mount the downloads folder, or create an empty " + diskMarker + " file in it if you restored a backup or emptied it on purpose")

// MarkerExpected makes CheckDisk require the marker file; gallery.Index.Load sets it.
var MarkerExpected atomic.Bool

// CheckDisk returns ErrUnavailable when the media disk is gone. Media without a marker may be a leftover under the mount point.
func CheckDisk() error {
	_, err := os.Stat(filepath.Join(Root, diskMarker))
	if errors.Is(err, fs.ErrNotExist) && !MarkerExpected.Load() {
		return nil
	}
	if errors.Is(err, fs.ErrNotExist) {
		return ErrUnavailable
	}
	if err != nil {
		return fmt.Errorf("%w: %w", ErrUnavailable, err)
	}
	return nil
}

// orUnavailable returns ErrUnavailable instead of err when the disk is gone, because then a missing file is not a deleted one.
func orUnavailable(err error) error {
	if err == nil {
		return nil
	}
	return cmp.Or(CheckDisk(), err)
}

// FileKey names a media file for MarkDisk and ignores case.
func FileKey(platform, username, name string) string {
	return strings.ToLower(platform + "/" + username + "/" + name)
}

// MarkDisk creates the marker of a library that never had one. A library that knows files must have at least one of them on the disk.
func MarkDisk(known map[string]bool) error {
	marker := filepath.Join(Root, diskMarker)
	if _, err := os.Stat(marker); !errors.Is(err, fs.ErrNotExist) {
		return CheckDisk()
	}
	found := slices.ContainsFunc(AllAccounts(""), func(t Target) bool {
		return slices.ContainsFunc(t.Names(), func(name string) bool { return known[FileKey(t.Platform, t.Username, name)] })
	})
	if len(known) > 0 && !found {
		return ErrUnavailable
	}
	if err := os.MkdirAll(Root, 0755); err != nil {
		return err
	}
	return os.WriteFile(marker, nil, 0644)
}
