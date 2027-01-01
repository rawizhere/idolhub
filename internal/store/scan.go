package store

import (
	"context"
	"errors"
	"fmt"
)

// MediaScan is the last known content of an account's media folder; the gallery owns the format of Data.
type MediaScan struct {
	Platform, Username, Data string
}

func (s *PostStore) MediaScans(ctx context.Context) ([]MediaScan, error) {
	rows, err := s.db.QueryContext(ctx, `SELECT platform, username, data FROM media_scans`)
	if err != nil {
		return nil, fmt.Errorf("store: media scan list: %w", err)
	}
	defer func() { _ = rows.Close() }()
	var out []MediaScan
	for rows.Next() {
		var m MediaScan
		if err := rows.Scan(&m.Platform, &m.Username, &m.Data); err != nil {
			return nil, fmt.Errorf("store: media scan list: %w", err)
		}
		out = append(out, m)
	}
	return out, rows.Err()
}

// SaveMediaScan writes only when something changed. Usernames that differ only in case share a row.
func (s *PostStore) SaveMediaScan(ctx context.Context, m MediaScan) error {
	if _, err := s.db.ExecContext(ctx, `
INSERT INTO media_scans (platform, username, data) VALUES (?, ?, ?)
ON CONFLICT (platform, username) DO UPDATE SET username = excluded.username, data = excluded.data
WHERE data <> excluded.data OR username <> excluded.username COLLATE BINARY`, m.Platform, m.Username, m.Data); err != nil {
		return fmt.Errorf("store: media scan save: %w", err)
	}
	return nil
}

func (s *PostStore) DeleteMediaScan(ctx context.Context, platform, username string) error {
	if _, err := s.db.ExecContext(ctx, `DELETE FROM media_scans WHERE platform = ? AND username = ?`, platform, username); err != nil {
		return fmt.Errorf("store: media scan delete: %w", err)
	}
	return nil
}

const mediaMarkerKey = "media_marker_recorded"

// MediaMarkerRecorded reports whether the media disk ever got its marker file.
func (s *PostStore) MediaMarkerRecorded(ctx context.Context) (bool, error) {
	_, err := (&SettingsStore{db: s.db}).Get(ctx, mediaMarkerKey)
	if errors.Is(err, ErrNotFound) {
		return false, nil
	}
	return err == nil, err
}

func (s *PostStore) RecordMediaMarker(ctx context.Context) error {
	return (&SettingsStore{db: s.db}).Set(ctx, mediaMarkerKey, "1")
}
