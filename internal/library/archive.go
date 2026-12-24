package library

import (
	"errors"
	"io/fs"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
)

const youtubeIDLen = 11

// ArchivePath is the target's yt-dlp download archive: yt-dlp skips the ids listed in it.
func (t Target) ArchivePath() string {
	return filepath.Join(Root, t.Platform, "."+t.Username+".archive.txt")
}

// SyncArchive adds the videos on disk to the download archive. With rebuild it also drops the ids that have no file.
func (t Target) SyncArchive(rebuild bool) error {
	var ids []string
	if !rebuild {
		var err error
		if ids, err = t.readArchive(); err != nil {
			return err
		}
	}
	seen := map[string]bool{}
	for _, id := range ids {
		seen[id] = true
	}
	before := len(ids)
	for _, name := range t.Names() {
		if id, _, ok := VideoID(t.Platform, name); ok && !seen[id] {
			seen[id] = true
			ids = append(ids, id)
		}
	}
	if !rebuild && len(ids) == before {
		return nil
	}
	return t.writeArchive(ids)
}

// forget drops files from the download archive.
func (t Target) forget(names []string) error {
	drop := map[string]bool{}
	for _, n := range names {
		if id, _, ok := VideoID(t.Platform, n); ok {
			drop[id] = true
		}
	}
	if len(drop) == 0 {
		return nil
	}
	ids, err := t.readArchive()
	if err != nil {
		return err
	}
	kept := slices.DeleteFunc(slices.Clone(ids), func(id string) bool { return drop[id] })
	if len(kept) == len(ids) {
		return nil
	}
	return t.writeArchive(kept)
}

func (t Target) readArchive() ([]string, error) {
	b, err := os.ReadFile(t.ArchivePath())
	if errors.Is(err, fs.ErrNotExist) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	var ids []string
	for line := range strings.Lines(string(b)) {
		if _, id, ok := strings.Cut(strings.TrimSpace(line), " "); ok {
			ids = append(ids, id)
		}
	}
	return ids, nil
}

func (t Target) writeArchive(ids []string) error {
	if len(ids) == 0 {
		return removeIfExists(t.ArchivePath())
	}
	var b strings.Builder
	for _, id := range ids {
		b.WriteString(t.Platform + " " + id + "\n")
	}
	tmp := t.ArchivePath() + ".tmp"
	if err := os.WriteFile(tmp, []byte(b.String()), 0644); err != nil {
		return err
	}
	return os.Rename(tmp, t.ArchivePath())
}

// VideoID reads the video id and the extension from a finished yt-dlp file name; other platforms never match.
func VideoID(platform, name string) (id, ext string, ok bool) {
	base, ext, _ := strings.Cut(name, ".")
	if ext == "" || strings.Contains(ext, ".") {
		return "", "", false
	}
	switch platform {
	case "tiktok":
		id = base[strings.LastIndex(base, "_")+1:]
		if _, err := strconv.ParseUint(id, 10, 64); err != nil || len(id) < 15 {
			return "", "", false
		}
		return id, ext, true
	case "youtube":
		// the id itself may contain an underscore, so it is cut by length
		at := len(base) - youtubeIDLen
		if at < 0 || at > 0 && base[at-1] != '_' {
			return "", "", false
		}
		return base[at:], ext, true
	}
	return "", "", false
}
