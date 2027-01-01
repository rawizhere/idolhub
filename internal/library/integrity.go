package library

import (
	"errors"
	"fmt"
	"io/fs"
	"log/slog"
	"os"
	"path/filepath"
	"strings"

	"idolhub/internal/download"
)

const integrityMarker = ".integrity_v1"

// QuarantineIncomplete moves truncated media to downloads/.quarantine, once per library. It returns the targets that need a full sync.
func QuarantineIncomplete(thumbsDir string, guard Guard) ([]Target, error) {
	if err := CheckDisk(); err != nil {
		return nil, err
	}
	marker := filepath.Join(Root, integrityMarker)
	if _, err := os.Stat(marker); err == nil {
		return nil, nil
	} else if !errors.Is(err, fs.ErrNotExist) {
		return nil, err
	}
	if err := os.MkdirAll(Root, 0755); err != nil {
		return nil, err
	}

	suspects := map[Target][]string{}
	checked, flagged := 0, 0
	err := filepath.WalkDir(Root, func(path string, d fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		if path == Root {
			return nil
		}
		parts := strings.Split(strings.TrimPrefix(path, Root+"/"), "/")
		if d.IsDir() {
			if len(parts) > 2 || !ValidUsername(d.Name()) {
				return filepath.SkipDir
			}
			return nil
		}
		if len(parts) != 3 || !VisibleName(d.Name()) || !d.Type().IsRegular() {
			return nil
		}
		t, err := Open(parts[0], parts[1], thumbsDir)
		if err != nil {
			return err
		}
		name := d.Name()
		checked++
		if err := download.CheckComplete(t.Path(name)); errors.Is(err, download.ErrIncomplete) {
			flagged++
			suspects[t] = append(suspects[t], name)
			if flagged <= 10 {
				slog.Warn("Incomplete media file", "user", t.Username, "platform", t.Platform, "file", name, "reason", err)
			}
		} else if err != nil {
			return err
		}
		return nil
	})
	if err != nil {
		return nil, err
	}
	if limit := max(50, checked/20); flagged > limit {
		return nil, fmt.Errorf("integrity check flagged %d of %d files (limit %d); nothing moved, see the first ones in the log", flagged, checked, limit)
	}

	var affected []Target
	for t, names := range suspects {
		err := guard(t.Platform, t.Username, func() error {
			moved, err := t.quarantine(names)
			if moved {
				affected = append(affected, t)
			}
			return err
		})
		if err != nil {
			return affected, err
		}
	}
	if err := os.WriteFile(marker, []byte("1\n"), 0644); err != nil {
		return affected, err
	}
	slog.Info("Media integrity check completed", "checked", checked, "incomplete", flagged, "targets", len(affected))
	return affected, nil
}

func (t Target) quarantine(names []string) (bool, error) {
	moved := false
	// Remove archive entries first so an interrupted migration can retry every move.
	var bad []string
	for _, name := range names {
		err := download.CheckComplete(t.Path(name))
		if errors.Is(err, download.ErrIncomplete) {
			bad = append(bad, name)
		} else if err != nil {
			return false, err
		}
	}
	if err := t.forget(bad); err != nil {
		return false, err
	}
	for _, name := range bad {
		if err := t.setAside(quarantineDir, name); err != nil {
			return moved, err
		}
		moved = true
		slog.Warn("Quarantined incomplete media file", "user", t.Username, "platform", t.Platform, "file", name)
	}
	return moved, nil
}
