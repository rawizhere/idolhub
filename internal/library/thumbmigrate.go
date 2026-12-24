package library

import (
	"errors"
	"io"
	"io/fs"
	"log/slog"
	"os"
	"path/filepath"
	"strings"

	"idolhub/internal/download"
)

const thumbVersionMarker = ".thumb_v480p_fit"

// thumbOutcome is how a preview got into the fast folder.
type thumbOutcome string

const (
	thumbCopied    thumbOutcome = "copied"
	thumbGenerated thumbOutcome = "generated"
	thumbRelocated thumbOutcome = "relocated"
	thumbFailed    thumbOutcome = "failed"
)

// MigrateThumbnails fills thumbsDir with the previews of the whole library. Without a thumbsDir previews stay in downloads/.
func MigrateThumbnails(thumbsDir string, guard Guard) {
	if thumbsDir == "" {
		return
	}
	slog.Info("Thumbnail migration: copying previews to fast storage", "dir", thumbsDir)
	if err := os.MkdirAll(thumbsDir, 0755); err != nil {
		slog.Error("Cannot create thumbnails dir", "dir", thumbsDir, "error", err)
		return
	}
	marker := filepath.Join(thumbsDir, thumbVersionMarker)
	_, err := os.Stat(marker)
	upgradeAll := errors.Is(err, fs.ErrNotExist)

	checked := 0
	counts := map[thumbOutcome]int{}
	for _, t := range allAccounts(thumbsDir) {
		for _, name := range t.Names() {
			if !hasPreview(name) {
				continue
			}
			checked++
			if !upgradeAll && filled(t.thumbPaths(name)[0]) {
				continue
			}
			err := guard(t.Platform, t.Username, func() error {
				// the file may have been deleted or renamed while the guard waited
				if _, err := os.Stat(t.Path(name)); err == nil {
					counts[t.migrateThumb(name)]++
				}
				return nil
			})
			if err != nil {
				return
			}
		}
	}

	pruneMisplacedThumbs(thumbsDir)

	if err := os.WriteFile(marker, []byte("480p\n"), 0644); err != nil {
		slog.Error("Cannot write migration marker", "marker", marker, "error", err)
	}
	slog.Info("Thumbnail migration completed", "sources", checked, "copied", counts[thumbCopied],
		"generated", counts[thumbGenerated], "relocated", counts[thumbRelocated], "failed", counts[thumbFailed])
}

// migrateThumb puts the preview of a media file into the fast folder, reusing an existing one when it can.
func (t Target) migrateThumb(name string) thumbOutcome {
	log := slog.With("user", t.Username, "platform", t.Platform, "file", name)
	paths := t.thumbPaths(name)
	dest, legacy := paths[0], paths[1]
	if err := os.MkdirAll(filepath.Dir(dest), 0755); err != nil {
		log.Error("Cannot create the preview folder", "error", err)
		return thumbFailed
	}
	if old := t.misplacedThumb(name); old != legacy && !filled(dest) && filled(old) && os.Rename(old, dest) == nil {
		return thumbRelocated
	}
	err := copyFile(legacy, dest)
	if err == nil {
		return thumbCopied
	}
	if !errors.Is(err, fs.ErrNotExist) {
		log.Warn("Failed to copy a preview, generating it", "error", err)
	}
	if err := download.GenerateThumbnail(t.Path(name), dest); err != nil {
		log.Warn("Thumbnail generation failed during migration", "error", err)
		return thumbFailed
	}
	return thumbGenerated
}

func copyFile(from, to string) error {
	src, err := os.Open(from)
	if err != nil {
		return err
	}
	defer func() { _ = src.Close() }()
	// previews are served meanwhile, so a half-written one must not get the final name
	tmp := to + ".tmp"
	dst, err := os.Create(tmp)
	if err != nil {
		return err
	}
	_, err = io.Copy(dst, src)
	if err = errors.Join(err, dst.Close()); err == nil {
		err = os.Rename(tmp, to)
	}
	if err != nil {
		_ = os.Remove(tmp)
	}
	return err
}

// filled reports whether path is a file with content.
func filled(path string) bool {
	info, err := os.Stat(path)
	return err == nil && info.Size() > 0
}

// pruneMisplacedThumbs removes the empty directories left under <thumbs>/downloads after relocation. It only deletes empty dirs, and never touches the real media root even if thumbsDir points at its parent.
func pruneMisplacedThumbs(thumbsDir string) {
	old := filepath.Join(thumbsDir, Root)
	oldInfo, err := os.Stat(old)
	if err != nil || !oldInfo.IsDir() {
		return
	}
	if rootInfo, err := os.Stat(Root); err == nil && os.SameFile(oldInfo, rootInfo) {
		return
	}
	var dirs []string
	_ = filepath.WalkDir(old, func(path string, d os.DirEntry, err error) error {
		if err == nil && d.IsDir() {
			dirs = append(dirs, path)
		}
		return nil
	})
	// deepest first; os.Remove fails on non-empty dirs, which keeps any preview that was not moved
	for i := len(dirs) - 1; i >= 0; i-- {
		_ = os.Remove(dirs[i])
	}
}

// hasPreview reports whether a finished file is a photo or a video.
func hasPreview(name string) bool {
	switch strings.ToLower(filepath.Ext(name)) {
	case ".jpg", ".jpeg", ".png", ".webp":
		return true
	}
	return download.IsVideo(name)
}
