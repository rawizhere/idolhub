// Package library owns the on-disk layout of downloaded media: media folders, previews and yt-dlp archives.
package library

import (
	"errors"
	"fmt"
	"io/fs"
	"log/slog"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"syscall"
)

// Root is the media folder, relative to the working directory.
const Root = "downloads"

const (
	thumbsName = "thumbnails"
	// quarantineDir and duplicatesDir sit under Root; every walk of the library skips dot dirs.
	quarantineDir = ".quarantine"
	duplicatesDir = ".duplicates"
)

var (
	// ErrInvalidName means a platform, username or file name could escape its folder.
	ErrInvalidName = errors.New("invalid name")
	// ErrExists means a rename would land on an existing folder.
	ErrExists = errors.New("folder already exists")
)

var nameRe = regexp.MustCompile(`^[a-zA-Z0-9._-]+$`)

// ValidName reports whether s is safe as a single path segment.
func ValidName(s string) bool {
	return s != "." && !strings.Contains(s, "..") && nameRe.MatchString(s)
}

// Target is the files of one account.
type Target struct {
	Platform, Username string
	thumbsDir          string
}

// ValidUsername reports whether s can name an account folder; folders starting with a dot are not accounts.
func ValidUsername(s string) bool { return ValidName(s) && !strings.HasPrefix(s, ".") }

// Open names a target's files; it touches nothing on disk. thumbsDir is the optional fast preview folder.
func Open(platform, username, thumbsDir string) (Target, error) {
	if !ValidUsername(platform) || !ValidUsername(username) {
		return Target{}, fmt.Errorf("%w: %q/%q", ErrInvalidName, platform, username)
	}
	return Target{Platform: platform, Username: username, thumbsDir: thumbsDir}, nil
}

// Accounts lists the accounts of a platform that have a folder.
func Accounts(platform, thumbsDir string) []Target {
	entries, err := os.ReadDir(filepath.Join(Root, platform))
	if err != nil {
		return nil
	}
	var out []Target
	for _, e := range entries {
		if !e.IsDir() {
			continue
		}
		if t, err := Open(platform, e.Name(), thumbsDir); err == nil {
			out = append(out, t)
		}
	}
	return out
}

// allAccounts lists every account folder, configured or not.
func allAccounts(thumbsDir string) []Target {
	entries, _ := os.ReadDir(Root)
	var out []Target
	for _, e := range entries {
		out = append(out, Accounts(e.Name(), thumbsDir)...)
	}
	return out
}

// Guard runs fn, which changes the files of an account, while no sync uses them.
type Guard func(platform, username string, fn func() error) error

func (t Target) Dir() string { return filepath.Join(Root, t.Platform, t.Username) }

// Path is where a media file of the target lives.
func (t Target) Path(name string) string { return filepath.Join(t.Dir(), name) }

// Prepare creates the target's folder.
func (t Target) Prepare() error { return os.MkdirAll(t.Dir(), 0755) }

// File is one finished media file.
type File struct {
	Name string
	Size int64
}

// Files lists the finished media files; temporary files are left out.
func (t Target) Files() []File {
	var out []File
	for _, e := range t.entries() {
		if info, err := e.Info(); err == nil {
			out = append(out, File{Name: e.Name(), Size: info.Size()})
		}
	}
	return out
}

// Names is Files without the sizes, which cost a stat per file.
func (t Target) Names() []string {
	var out []string
	for _, e := range t.entries() {
		out = append(out, e.Name())
	}
	return out
}

func (t Target) entries() []fs.DirEntry {
	entries, err := os.ReadDir(t.Dir())
	if err != nil {
		return nil
	}
	return slices.DeleteFunc(entries, func(e fs.DirEntry) bool { return e.IsDir() || inProgressName(e.Name()) })
}

// Clear deletes everything downloaded for the target, so the next sync starts from nothing.
func (t Target) Clear() error {
	if err := os.RemoveAll(t.Dir()); err != nil {
		return err
	}
	if fast := t.fastDir(); fast != "" {
		if err := os.RemoveAll(fast); err != nil {
			return err
		}
	}
	if err := removeIfExists(t.ArchivePath()); err != nil {
		return err
	}
	return t.Prepare()
}

// Rename moves the target's files to a new username and returns the renamed target. A failure moves everything back.
func (t Target) Rename(username string) (Target, error) {
	to, err := Open(t.Platform, username, t.thumbsDir)
	if err != nil {
		return t, err
	}
	moves := [][2]string{{t.Dir(), to.Dir()}}
	if t.fastDir() != "" {
		moves = append(moves, [2]string{t.fastDir(), to.fastDir()})
	}
	// on a case-insensitive filesystem a case-only rename finds its own folder at the destination
	if caseOnly := strings.EqualFold(t.Username, username); !caseOnly {
		for _, m := range moves {
			if _, err := os.Stat(m[1]); err == nil {
				return t, fmt.Errorf("%w: %s", ErrExists, m[1])
			}
		}
		// an archive without a folder is left over from an account that is gone
		if err := removeIfExists(to.ArchivePath()); err != nil {
			return t, err
		}
	}
	moves = append(moves, [2]string{t.ArchivePath(), to.ArchivePath()})
	for i, m := range moves {
		if err := os.Rename(m[0], m[1]); err != nil && !errors.Is(err, fs.ErrNotExist) {
			for _, done := range moves[:i] {
				_ = os.Rename(done[1], done[0])
			}
			return t, fmt.Errorf("move %s: %w", m[0], err)
		}
	}
	return to, nil
}

// RenameFile renames a media file and carries its previews along.
func (t Target) RenameFile(from, to string) error {
	if err := os.Rename(t.Path(from), t.Path(to)); err != nil {
		return err
	}
	// a missing preview is generated on demand
	newThumbs := t.thumbPaths(to)
	for i, p := range t.thumbPaths(from) {
		_ = os.Rename(p, newThumbs[i])
	}
	return nil
}

// Delete removes media files with their previews and returns how many are gone. A full sync can fetch them again.
func (t Target) Delete(names []string) (int, error) {
	for _, n := range names {
		if !ValidName(n) {
			return 0, fmt.Errorf("%w: %q", ErrInvalidName, n)
		}
	}
	var gone []string
	for _, n := range names {
		if err := removeIfExists(t.Path(n)); err != nil {
			slog.Warn("Failed to delete media file", "user", t.Username, "platform", t.Platform, "file", n, "error", err)
			continue
		}
		t.removeThumbs(n)
		gone = append(gone, n)
	}
	return len(gone), t.forget(gone)
}

// SetDuplicateAside moves a redundant copy out of the library without deleting it.
func (t Target) SetDuplicateAside(name string) error { return t.setAside(duplicatesDir, name) }

func (t Target) setAside(dir, name string) error {
	dst := filepath.Join(Root, dir, t.Platform, t.Username, name)
	if err := os.MkdirAll(filepath.Dir(dst), 0755); err != nil {
		return err
	}
	if err := os.Rename(t.Path(name), dst); err != nil {
		return err
	}
	t.removeThumbs(name)
	return nil
}

// Usage counts files and their size.
type Usage struct {
	Files int   `json:"files"`
	Bytes int64 `json:"bytes"`
}

// Usage reports the target's media and, separately, its previews in both locations.
func (t Target) Usage() (media, thumbs Usage) {
	media, thumbs = dirUsage(t.Dir())
	if fast := t.fastDir(); fast != "" {
		_, f := dirUsage(fast)
		thumbs.Files += f.Files
		thumbs.Bytes += f.Bytes
	}
	return media, thumbs
}

func dirUsage(dir string) (media, thumbs Usage) {
	_ = filepath.WalkDir(dir, func(path string, d fs.DirEntry, err error) error {
		if err != nil || d.IsDir() {
			return nil
		}
		info, err := d.Info()
		if err != nil {
			return nil
		}
		u := &media
		if filepath.Base(filepath.Dir(path)) == thumbsName {
			u = &thumbs
		}
		u.Files++
		u.Bytes += info.Size()
		return nil
	})
	return media, thumbs
}

// QuarantineUsage reports the truncated files kept for inspection.
func QuarantineUsage() Usage {
	media, thumbs := dirUsage(filepath.Join(Root, quarantineDir))
	return Usage{Files: media.Files + thumbs.Files, Bytes: media.Bytes + thumbs.Bytes}
}

// ClearQuarantine deletes the truncated files kept for inspection.
func ClearQuarantine() error { return os.RemoveAll(filepath.Join(Root, quarantineDir)) }

// FreeBytes is the space left on the media volume, 0 when unknown.
func FreeBytes() int64 {
	var st syscall.Statfs_t
	if err := syscall.Statfs(Root, &st); err != nil {
		return 0
	}
	return int64(st.Bavail) * int64(st.Bsize)
}

// inProgressName skips files another writer may still own: our temp files, yt-dlp parts, transcoder outputs.
func inProgressName(name string) bool {
	return strings.HasPrefix(name, ".") ||
		strings.HasSuffix(name, ".part") ||
		strings.HasSuffix(name, ".ytdl") ||
		strings.Contains(name, ".tmp.") ||
		strings.Contains(name, ".transcoding.") ||
		name == "posts.json" || strings.HasSuffix(name, ".bak")
}

func removeIfExists(path string) error {
	if err := os.Remove(path); err != nil && !errors.Is(err, fs.ErrNotExist) {
		return err
	}
	return nil
}

func stem(name string) string { return strings.TrimSuffix(name, filepath.Ext(name)) }
