package library

import (
	"errors"
	"fmt"
	"io/fs"
	"log/slog"
	"os"
	"path/filepath"
	"slices"
	"sync/atomic"
)

const diskMarker = ".idolhub"

// ErrUnavailable means the media folder is not the one this library was stored in, for example an empty mount point.
var ErrUnavailable = errors.New("the media disk is unavailable: mount the downloads folder, or create an empty " + diskMarker + " file in it if it is empty on purpose")

// MarkerExpected is true once the database recorded that this library has a marker file.
var MarkerExpected atomic.Bool

// CheckDisk returns ErrUnavailable when the media disk is gone. A disk with media but no marker, like a restored backup, gets a new one.
func CheckDisk() error {
	marker := filepath.Join(Root, diskMarker)
	_, err := os.Stat(marker)
	if err == nil {
		return nil
	}
	if !errors.Is(err, fs.ErrNotExist) {
		return fmt.Errorf("%w: %w", ErrUnavailable, err)
	}
	if slices.ContainsFunc(AllAccounts(""), func(t Target) bool { return len(t.entries()) > 0 }) {
		if err := os.WriteFile(marker, nil, 0644); err != nil {
			slog.Warn("Failed to mark the media disk", "error", err)
		}
		return nil
	}
	if MarkerExpected.Load() {
		return ErrUnavailable
	}
	return nil
}
