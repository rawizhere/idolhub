package library

import (
	"errors"
	"fmt"
	"log/slog"
	"os"
	"path/filepath"

	"idolhub/internal/download"
)

const integrityMarker = ".integrity_v1"

// QuarantineIncomplete moves truncated media to downloads/.quarantine, once per library. It returns the targets that need a full sync.
func QuarantineIncomplete(thumbsDir string, guard Guard) ([]Target, error) {
	marker := filepath.Join(Root, integrityMarker)
	if _, err := os.Stat(marker); err == nil {
		return nil, nil
	}

	suspects := map[Target][]string{}
	checked, flagged := 0, 0
	for _, t := range allAccounts(thumbsDir) {
		for _, f := range t.Files() {
			checked++
			if err := download.CheckComplete(t.Path(f.Name)); errors.Is(err, download.ErrIncomplete) {
				flagged++
				suspects[t] = append(suspects[t], f.Name)
				if flagged <= 10 {
					slog.Warn("Incomplete media file", "user", t.Username, "platform", t.Platform, "file", f.Name, "reason", err)
				}
			}
		}
	}
	// truncated downloads are rare, so a large share means the checker misreads some format; a fixed build retries
	if limit := max(50, checked/20); flagged > limit {
		return nil, fmt.Errorf("integrity check flagged %d of %d files (limit %d); nothing moved, see the first ones in the log", flagged, checked, limit)
	}

	var affected []Target
	for t, names := range suspects {
		err := guard(t.Platform, t.Username, func() error {
			if t.quarantine(names) {
				affected = append(affected, t)
			}
			return nil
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

// quarantine moves the files that are still incomplete and reports whether it moved any.
func (t Target) quarantine(names []string) bool {
	log := slog.With("user", t.Username, "platform", t.Platform)
	var moved []string
	for _, name := range names {
		if !errors.Is(download.CheckComplete(t.Path(name)), download.ErrIncomplete) {
			continue
		}
		if err := t.setAside(quarantineDir, name); err != nil {
			log.Warn("Failed to quarantine incomplete media", "file", name, "error", err)
			continue
		}
		log.Warn("Quarantined incomplete media file; it will be downloaded again", "file", name)
		moved = append(moved, name)
	}
	if err := t.forget(moved); err != nil {
		log.Warn("Failed to update the download archive", "error", err)
	}
	return len(moved) > 0
}
