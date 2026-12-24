package library

import (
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

func (t Target) removeThumbs(name string) {
	for _, p := range t.thumbPaths(name) {
		_ = os.Remove(p)
	}
	if t.thumbsDir != "" {
		_ = os.Remove(t.misplacedThumb(name))
	}
}

func (t Target) findThumb(name string) (string, bool) {
	for _, p := range t.thumbPaths(name) {
		if _, err := os.Stat(p); err == nil {
			return p, true
		}
	}
	return "", false
}

func (t Target) RefreshThumbnail(name string) {
	_ = download.GenerateThumbnail(t.Path(name), t.thumbPaths(name)[0])
}

// Thumbnail returns the preview file called thumbName, generating it when only the media file exists.
func (t Target) Thumbnail(thumbName string) (string, bool) {
	if p, ok := t.findThumb(thumbName); ok {
		return p, true
	}
	src := ""
	for _, ext := range []string{".mp4", ".mov", ".webm", ".jpg", ".jpeg", ".png", ".webp"} {
		name := stem(thumbName) + ext
		if _, err := os.Stat(t.Path(name)); err == nil {
			src = name
			break
		}
	}
	if src == "" {
		return "", false
	}
	_, _, _ = thumbFlight.Do(t.thumbPaths(thumbName)[0], func() (any, error) {
		thumbSlots <- struct{}{}
		defer func() { <-thumbSlots }()
		if _, ok := t.findThumb(thumbName); !ok {
			t.RefreshThumbnail(src)
		}
		return nil, nil
	})
	return t.findThumb(thumbName)
}

func (t Target) EnsureVideoThumbnails() {
	for _, name := range t.Names() {
		if !download.IsVideo(name) {
			continue
		}
		if _, ok := t.findThumb(name); !ok {
			t.RefreshThumbnail(name)
		}
	}
}
