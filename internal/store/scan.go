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

// MediaFiles lists the platform, username and name of every media file that a post refers to.
func (s *PostStore) MediaFiles(ctx context.Context) ([][3]string, error) {
	rows, err := s.db.QueryContext(ctx, `SELECT p.platform, p.username, m.file FROM post_media m JOIN posts p ON p.id = m.post_id WHERE m.file <> ''`)
	if err != nil {
		return nil, fmt.Errorf("store: media file list: %w", err)
	}
	defer func() { _ = rows.Close() }()
	var out [][3]string
	for rows.Next() {
		var f [3]string
		if err := rows.Scan(&f[0], &f[1], &f[2]); err != nil {
			return nil, fmt.Errorf("store: media file list: %w", err)
		}
		out = append(out, f)
	}
	return out, rows.Err()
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
