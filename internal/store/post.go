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
ORDER BY posted_at DESC, id DESC LIMIT ?`, platform, username, limit)
}

func (s *PostStore) list(ctx context.Context, query string, args ...any) ([]Post, error) {
	// Limit the posts before joining so a page never splits a post's media.
	rows, err := s.db.QueryContext(ctx, `
 SELECT p.id,p.platform,p.username,p.external_id,p.posted_at,p.text,m.url,m.kind,m.file
 FROM (`+query+`) p LEFT JOIN post_media m ON m.post_id=p.id
 ORDER BY p.posted_at DESC,p.id DESC,m.url`, args...)
	if err != nil {
		return nil, fmt.Errorf("store: post list: %w", err)
	}
	defer func() { _ = rows.Close() }()
	var out []Post
	for rows.Next() {
		var p Post
		var at sql.NullTime
		var url, kind, file sql.NullString
		if err := rows.Scan(&p.ID, &p.Platform, &p.Username, &p.ExternalID, &at, &p.Text, &url, &kind, &file); err != nil {
			return nil, fmt.Errorf("store: post scan: %w", err)
		}
		if len(out) == 0 || out[len(out)-1].ID != p.ID {
			p.PostedAt = at.Time
			out = append(out, p)
		}
		if url.Valid {
			last := &out[len(out)-1]
			last.Media = append(last.Media, PostMedia{URL: url.String, Kind: kind.String, File: file.String})
		}
	}
	return out, rows.Err()
}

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

func (s *PostStore) UnlinkFile(ctx context.Context, platform, username, file string) error {
	if _, err := s.db.ExecContext(ctx, `
UPDATE post_media SET file = '' WHERE file = ?
AND post_id IN (SELECT id FROM posts WHERE platform = ? AND username = ?)`, file, platform, username); err != nil {
		return fmt.Errorf("store: media unlink: %w", err)
	}
	return nil
}

func (s *PostStore) LinkMedia(ctx context.Context, postID int64, url, file string) error {
	if _, err := s.db.ExecContext(ctx,
		`UPDATE post_media SET file = ? WHERE post_id = ? AND url = ? AND file = ''`, file, postID, url); err != nil {
		return fmt.Errorf("store: media link: %w", err)
	}
	return nil
}
