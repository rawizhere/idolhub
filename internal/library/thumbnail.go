package library

import (
	"context"
	"errors"
	"io/fs"
	"os"
	"path/filepath"

	"golang.org/x/sync/singleflight"

	"idolhub/internal/download"
)

var (
	thumbFlight singleflight.Group
	thumbSlots  = make(chan struct{}, 2)
)

func (t Target) fastDir() string {
	if t.thumbsDir == "" {
		return ""
	}
	return filepath.Join(t.thumbsDir, t.Platform, t.Username)
}

func (t Target) thumbPaths(name string) []string {
	thumb := filepath.Join(thumbsName, stem(name)+".jpg")
	legacy := filepath.Join(t.Dir(), thumb)
	if fast := t.fastDir(); fast != "" {
		return []string{filepath.Join(fast, thumb), legacy}
	}
	return []string{legacy}
}

func (t Target) misplacedThumb(name string) string {
	return filepath.Join(t.thumbsDir, t.Dir(), thumbsName, stem(name)+".jpg")
}

func (t Target) removeThumbs(name string) Usage {
	var removed Usage
	for _, p := range t.thumbPaths(name) {
		if info, err := os.Lstat(p); err == nil && os.Remove(p) == nil {
			removed.add(Usage{1, info.Size()})
		}
	}
	if t.thumbsDir != "" {
		_ = os.Remove(t.misplacedThumb(name))
	}
	return removed
}

func (t Target) findThumb(name string) (string, bool) {
	for _, p := range t.thumbPaths(name) {
		base := Root
		if p != filepath.Join(t.Dir(), thumbsName, stem(name)+".jpg") {
			base = t.thumbsDir
		}
		if t.checkDirs(base, true) == nil && filled(p) {
			return p, true
		}
	}
	return "", false
}

func (t Target) RefreshThumbnail(name string) error {
	_, err := t.ensureThumbnail(context.Background(), name, true)
	return err
}

func (t Target) EnsureThumbnail(ctx context.Context, name string) (string, error) {
	return t.ensureThumbnail(ctx, name, false)
}

func (t Target) ensureThumbnail(ctx context.Context, name string, refresh bool) (string, error) {
	if !VisibleName(name) || !hasPreview(name) {
		return "", ErrInvalidName
	}
	if err := ctx.Err(); err != nil {
		return "", err
	}
	dst := t.thumbPaths(name)[0]
	result := thumbFlight.DoChan(dst, func() (any, error) {
		if !refresh {
			if path, ok := t.findThumb(name); ok {
				return path, nil
			}
		}
		select {
		case thumbSlots <- struct{}{}:
			defer func() { <-thumbSlots }()
		case <-ctx.Done():
			return "", ctx.Err()
		}
		src, err := t.OpenMedia(name)
		if err != nil {
			return "", err
		}
		defer func() { _ = src.Close() }()
		dir := filepath.Dir(dst)
		if t.thumbsDir != "" {
			if err := t.checkDirs(t.thumbsDir, false); err != nil && !errors.Is(err, fs.ErrNotExist) {
				return "", err
			}
			if err := os.MkdirAll(t.fastDir(), 0755); err != nil {
				return "", err
			}
		}
		// Mkdir cannot recreate the account if it was cleared or renamed.
		if err := os.Mkdir(dir, 0755); err != nil && !errors.Is(err, fs.ErrExist) {
			return "", err
		}
		if info, err := os.Lstat(dir); err != nil || !info.IsDir() {
			return "", ErrInvalidName
		}
		tmp, err := os.CreateTemp(dir, ".preview-*.jpg")
		if err != nil {
			return "", err
		}
		path := tmp.Name()
		defer func() { _ = os.Remove(path) }()
		if err := tmp.Close(); err != nil {
			return "", err
		}
		if err := download.RenderThumbnail(ctx, src, path); err != nil {
			return "", err
		}
		if err := ctx.Err(); err != nil {
			return "", err
		}
		if !filled(path) {
			return "", errors.New("empty thumbnail")
		}
		before, err := src.Stat()
		if err != nil {
			return "", err
		}
		after, err := os.Lstat(t.Path(name))
		if err != nil || !os.SameFile(before, after) {
			return "", fs.ErrNotExist
		}
		return dst, os.Rename(path, dst)
	})
	select {
	case <-ctx.Done():
		return "", ctx.Err()
	case r := <-result:
		if r.Err != nil {
			return "", r.Err
		}
		return r.Val.(string), nil
	}
}

func (t Target) thumbnail(ctx context.Context, thumbName string) (string, error) {
	if !VisibleName(thumbName) || filepath.Ext(thumbName) != ".jpg" {
		return "", ErrInvalidName
	}
	if p, ok := t.findThumb(thumbName); ok {
		return p, nil
	}
	for _, ext := range []string{".mp4", ".m4v", ".mov", ".webm", ".jpg", ".jpeg", ".png", ".webp"} {
		name := stem(thumbName) + ext
		if info, err := os.Lstat(t.Path(name)); err == nil && info.Mode().IsRegular() {
			return t.EnsureThumbnail(ctx, name)
		}
	}
	return "", fs.ErrNotExist
}

func (t Target) Thumbnail(name string) (string, bool) {
	path, err := t.thumbnail(context.Background(), name)
	return path, err == nil
}

func (t Target) OpenThumbnail(ctx context.Context, name string) (*os.File, error) {
	path, err := t.thumbnail(ctx, name)
	if err != nil {
		return nil, err
	}
	return openRegular(path)
}

func (t Target) EnsureVideoThumbnails() {
	for _, name := range t.Names() {
		if download.IsVideo(name) {
			_, _ = t.EnsureThumbnail(context.Background(), name)
		}
	}
}
