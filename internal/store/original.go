package store

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
)

// OriginalState says what the search for the original upload of a TikTok video ended with.
type OriginalState string

const (
	// OriginalPending: the original is about to take its place, a crash may have come before or after that.
	OriginalPending OriginalState = "pending"
	// OriginalSaved: the file on disk is the original.
	OriginalSaved OriginalState = "saved"
	// OriginalNotBetter: the file on disk is at least as good as the one offered.
	OriginalNotBetter OriginalState = "not_better"
	// OriginalFailed: no usable original so far; Attempts counts the tries.
	OriginalFailed OriginalState = "failed"
)

type Original struct {
	State    OriginalState
	Attempts int
}

// OriginalStore remembers which TikTok videos were already looked up. Video ids are unique across accounts.
type OriginalStore struct {
	db *sql.DB
}

// Get returns a zero Original for a video that was never looked up.
func (s *OriginalStore) Get(ctx context.Context, videoID string) (Original, error) {
	var o Original
	err := s.db.QueryRowContext(ctx, `SELECT state, attempts FROM tiktok_originals WHERE video_id = ?`, videoID).Scan(&o.State, &o.Attempts)
	if err != nil && !errors.Is(err, sql.ErrNoRows) {
		return o, fmt.Errorf("store: original get: %w", err)
	}
	return o, nil
}

// Set records the state and counts one more attempt.
func (s *OriginalStore) Set(ctx context.Context, videoID string, state OriginalState) error {
	if _, err := s.db.ExecContext(ctx, `
INSERT INTO tiktok_originals (video_id, state, attempts) VALUES (?, ?, 1)
ON CONFLICT (video_id) DO UPDATE SET state = excluded.state, attempts = attempts + 1`, videoID, state); err != nil {
		return fmt.Errorf("store: original set: %w", err)
	}
	return nil
}

// Forget makes the video count as never looked up.
func (s *OriginalStore) Forget(ctx context.Context, videoID string) error {
	if _, err := s.db.ExecContext(ctx, `DELETE FROM tiktok_originals WHERE video_id = ?`, videoID); err != nil {
		return fmt.Errorf("store: original forget: %w", err)
	}
	return nil
}
