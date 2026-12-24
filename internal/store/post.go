package store

import (
	"context"
	"database/sql"
	"fmt"
	"time"
)

// PostMedia is one media item attached to a post.
type PostMedia struct {
	URL  string
	Kind string
	// File is the media file's name in the target's folder; empty when the item has no local file, such as a link.
	File string
}

// Post mirrors a posts row with its media.
type Post struct {
	ID         int64
	Platform   string
	Username   string
	ExternalID string
	PostedAt   time.Time
	Text       string
	Media      []PostMedia
}

// PostStore reads and writes posts and their media.
type PostStore struct {
	db *sql.DB
}

func (s *PostStore) UpsertPost(ctx context.Context, p Post) error {
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return fmt.Errorf("store: post upsert: %w", err)
	}
	defer func() { _ = tx.Rollback() }()

	var id int64
	err = tx.QueryRowContext(ctx, `
INSERT INTO posts (platform, username, external_id, posted_at, text) VALUES (?, ?, ?, ?, ?)
ON CONFLICT (platform, username, external_id) DO UPDATE SET
	posted_at = excluded.posted_at,
	text = excluded.text
RETURNING id`,
		p.Platform, p.Username, p.ExternalID, nullTime(p.PostedAt), p.Text).Scan(&id)
	if err != nil {
		return fmt.Errorf("store: post upsert: %w", err)
	}

	if _, err := tx.ExecContext(ctx, `DELETE FROM post_media WHERE post_id = ?`, id); err != nil {
		return fmt.Errorf("store: post upsert: %w", err)
	}
	for _, m := range p.Media {
		if _, err := tx.ExecContext(ctx,
			`INSERT INTO post_media (post_id, url, kind, file) VALUES (?, ?, ?, ?)`, id, m.URL, m.Kind, m.File); err != nil {
			return fmt.Errorf("store: post upsert: %w", err)
		}
	}

	if err := tx.Commit(); err != nil {
		return fmt.Errorf("store: post upsert: %w", err)
	}
	return nil
}

func (s *PostStore) CountByAccount(ctx context.Context, platform, username string) (int, error) {
	var count int
	err := s.db.QueryRowContext(ctx,
		`SELECT COUNT(*) FROM posts WHERE platform = ? AND username = ?`, platform, username).Scan(&count)
	if err != nil {
		return 0, fmt.Errorf("store: post count: %w", err)
	}
	return count, nil
}

func (s *PostStore) ListByAccount(ctx context.Context, platform, username string, limit int) ([]Post, error) {
	return s.list(ctx, `
SELECT id, platform, username, external_id, posted_at, text
FROM posts WHERE platform = ? AND username = ?
ORDER BY posted_at DESC LIMIT ?`, platform, username, limit)
}

func (s *PostStore) list(ctx context.Context, query string, args ...any) ([]Post, error) {
	rows, err := s.db.QueryContext(ctx, query, args...)
	if err != nil {
		return nil, fmt.Errorf("store: post list: %w", err)
	}
	defer func() { _ = rows.Close() }()
	var out []Post
	for rows.Next() {
		var (
			p        Post
			postedAt sql.NullTime
		)
		if err := rows.Scan(&p.ID, &p.Platform, &p.Username, &p.ExternalID, &postedAt, &p.Text); err != nil {
			return nil, fmt.Errorf("store: post scan: %w", err)
		}
		p.PostedAt = postedAt.Time
		out = append(out, p)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("store: post list: %w", err)
	}
	if err := s.attachMedia(ctx, out); err != nil {
		return nil, err
	}
	return out, nil
}

func (s *PostStore) attachMedia(ctx context.Context, posts []Post) error {
	if len(posts) == 0 {
		return nil
	}
	stmt, err := s.db.PrepareContext(ctx,
		`SELECT url, kind, file FROM post_media WHERE post_id = ? ORDER BY url`)
	if err != nil {
		return fmt.Errorf("store: media load: %w", err)
	}
	defer func() { _ = stmt.Close() }()
	for i := range posts {
		rows, err := stmt.QueryContext(ctx, posts[i].ID)
		if err != nil {
			return fmt.Errorf("store: media load: %w", err)
		}
		for rows.Next() {
			var m PostMedia
			if err := rows.Scan(&m.URL, &m.Kind, &m.File); err != nil {
				_ = rows.Close()
				return fmt.Errorf("store: media scan: %w", err)
			}
			posts[i].Media = append(posts[i].Media, m)
		}
		if err := rows.Err(); err != nil {
			_ = rows.Close()
			return fmt.Errorf("store: media load: %w", err)
		}
		_ = rows.Close()
	}
	return nil
}

// RenameMedia repoints one media row of a post at a new url and local file.
func (s *PostStore) RenameMedia(ctx context.Context, postID int64, oldURL, newURL, file string) error {
	if _, err := s.db.ExecContext(ctx,
		`UPDATE post_media SET url = ?, file = ? WHERE post_id = ? AND url = ?`, newURL, file, postID, oldURL); err != nil {
		return fmt.Errorf("store: media rename: %w", err)
	}
	return nil
}

// ListUnlinked returns the account's posts that have a photo or video without a local file name.
func (s *PostStore) ListUnlinked(ctx context.Context, platform, username string) ([]Post, error) {
	return s.list(ctx, `
SELECT id, platform, username, external_id, posted_at, text
FROM posts p WHERE platform = ? AND username = ?
AND EXISTS (SELECT 1 FROM post_media m WHERE m.post_id = p.id AND m.file = '' AND m.kind <> 'youtube')`, platform, username)
}

// UnlinkFile clears a local file name from the account's media rows, so they can be linked again.
func (s *PostStore) UnlinkFile(ctx context.Context, platform, username, file string) error {
	if _, err := s.db.ExecContext(ctx, `
UPDATE post_media SET file = '' WHERE file = ?
AND post_id IN (SELECT id FROM posts WHERE platform = ? AND username = ?)`, file, platform, username); err != nil {
		return fmt.Errorf("store: media unlink: %w", err)
	}
	return nil
}

// LinkMedia records the local file of a media row that has none yet.
func (s *PostStore) LinkMedia(ctx context.Context, postID int64, url, file string) error {
	if _, err := s.db.ExecContext(ctx,
		`UPDATE post_media SET file = ? WHERE post_id = ? AND url = ? AND file = ''`, file, postID, url); err != nil {
		return fmt.Errorf("store: media link: %w", err)
	}
	return nil
}
