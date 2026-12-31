// Package library owns the on-disk layout of downloaded media: media folders, previews and yt-dlp archives.
package library

import (
	"context"
	"errors"
	"fmt"
	"io/fs"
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
	thumbsName    = "thumbnails"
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

func ValidThumbsDir(dir string) bool {
	if dir == "" {
		return true
	}
	clean := filepath.Clean(dir)
	if clean == "." || clean == "/" || strings.ContainsRune(dir, 0) || strings.TrimSpace(dir) != dir || strings.Contains("/"+dir+"/", "/../") {
		return false
	}
	abs, err := filepath.Abs(clean)
	root, _ := filepath.Abs(Root)
	return err == nil && abs != root && !strings.HasPrefix(abs, root+"/")
}

func VisibleName(name string) bool { return ValidName(name) && !inProgressName(name) }

// Reject symlinked account and preview folders as well as symlinked files.
func (t Target) checkDirs(base string, preview bool) error {
	parts := []string{t.Platform, t.Username}
	if preview {
		parts = append(parts, thumbsName)
	}
	for _, part := range parts {
		base = filepath.Join(base, part)
		info, err := os.Lstat(base)
		if err != nil {
			return err
		}
		if !info.IsDir() {
			return ErrInvalidName
		}
	}
	return nil
}

func openRegular(path string) (*os.File, error) {
	f, err := os.OpenFile(path, os.O_RDONLY|syscall.O_NOFOLLOW|syscall.O_NONBLOCK, 0)
	if err != nil {
		return nil, err
	}
	info, err := f.Stat()
	if err != nil || !info.Mode().IsRegular() {
		_ = f.Close()
		if err != nil {
			return nil, err
		}
		return nil, ErrInvalidName
	}
	return f, nil
}

func (t Target) OpenMedia(name string) (*os.File, error) {
	if !VisibleName(name) {
		return nil, ErrInvalidName
	}
	if err := t.checkDirs(Root, false); err != nil {
		return nil, err
	}
	return openRegular(t.Path(name))
}

type Target struct {
	Platform, Username string
	thumbsDir          string
}

// ValidUsername reports whether s can name an account folder; folders starting with a dot are not accounts.
func ValidUsername(s string) bool { return ValidName(s) && !strings.HasPrefix(s, ".") }

// Open names a target's files; it touches nothing on disk. thumbsDir is the optional fast preview folder.
func Open(platform, username, thumbsDir string) (Target, error) {
	if !ValidUsername(platform) || !ValidUsername(username) || !ValidThumbsDir(thumbsDir) {
		return Target{}, fmt.Errorf("%w: %q/%q", ErrInvalidName, platform, username)
	}
	return Target{Platform: platform, Username: username, thumbsDir: thumbsDir}, nil
}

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

// AllAccounts lists every account folder on disk, configured or not.
func AllAccounts(thumbsDir string) []Target {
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

func (t Target) Path(name string) string { return filepath.Join(t.Dir(), name) }

func (t Target) Prepare() error { return os.MkdirAll(t.Dir(), 0755) }

type File struct {
	Name string
	Size int64
}

func (t Target) Names() []string {
	var out []string
	for _, e := range t.entries() {
		out = append(out, e.Name())
	}
	return out
}

func (t Target) entries() []fs.DirEntry {
	if t.checkDirs(Root, false) != nil {
		return nil
	}
	entries, err := os.ReadDir(t.Dir())
	if err != nil {
		return nil
	}
	return slices.DeleteFunc(entries, func(e fs.DirEntry) bool { return !e.Type().IsRegular() || !VisibleName(e.Name()) })
}

func (t Target) Clear() error {
	if err := t.checkDirs(Root, false); err != nil && !errors.Is(err, fs.ErrNotExist) {
		return err
	}
	if err := os.RemoveAll(t.Dir()); err != nil {
		return err
	}
	if fast := t.fastDir(); fast != "" {
		if err := t.checkDirs(t.thumbsDir, false); err != nil && !errors.Is(err, fs.ErrNotExist) {
			return err
		}
		if err := os.RemoveAll(filepath.Join(fast, thumbsName)); err != nil {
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

func (t Target) RenameFile(from, to string) error {
	if err := os.Rename(t.Path(from), t.Path(to)); err != nil {
		return err
	}
	newThumbs := t.thumbPaths(to)
	for i, p := range t.thumbPaths(from) {
		_ = os.Rename(p, newThumbs[i])
	}
	return nil
}

type DeleteResult struct {
	Deleted int `json:"deleted"`
	Absent  int `json:"absent"`
	Failed  int `json:"failed"`
}

func (t Target) Delete(names []string) (int, error) {
	result, err := t.DeleteSelected(names)
	return result.Deleted, err
}

func (t Target) DeleteSelected(names []string) (DeleteResult, error) {
	var result DeleteResult
	seen := map[string]bool{}
	for _, name := range names {
		if !VisibleName(name) {
			return result, ErrInvalidName
		}
		seen[name] = true
	}
	var gone []string
	for name := range seen {
		f, err := t.OpenMedia(name)
		if err == nil {
			_ = f.Close()
			err = os.Remove(t.Path(name))
		}
		switch {
		case errors.Is(err, fs.ErrNotExist):
			result.Absent++
		case err != nil:
			result.Failed++
			continue
		default:
			result.Deleted++
		}
		t.removeThumbs(name)
		gone = append(gone, name)
	}
	return result, t.forget(gone)
}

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

type Usage struct {
	Files int   `json:"files"`
	Bytes int64 `json:"bytes"`
}

// Scan is the content of one account folder.
type Scan struct {
	// Files lists the finished media files; temporary files are left out.
	Files []File
	// Media counts every file of the folder, also temporary ones; Thumbs counts the previews in both locations.
	Media, Thumbs Usage
}

// Scan reads the folder in one walk. It fails when the disk does, so an outage never looks like an empty folder.
func (t Target) Scan(ctx context.Context) (Scan, error) {
	var s Scan
	if err := t.checkDirs(Root, false); err != nil {
		return s, err
	}
	err := filepath.WalkDir(t.Dir(), func(path string, d fs.DirEntry, err error) error {
		if ctx.Err() != nil {
			return ctx.Err()
		}
		if err != nil && path == t.Dir() {
			return err
		}
		if err != nil || d.IsDir() {
			return nil
		}
		info, err := d.Info()
		if errors.Is(err, fs.ErrNotExist) {
			return nil
		}
		if err != nil {
			return err
		}
		dir := filepath.Dir(path)
		if dir == t.Dir() && info.Mode().IsRegular() && VisibleName(d.Name()) {
			s.Files = append(s.Files, File{Name: d.Name(), Size: info.Size()})
		}
		u := &s.Media
		if filepath.Base(dir) == thumbsName {
			u = &s.Thumbs
		}
		u.Files++
		u.Bytes += info.Size()
		return nil
	})
	if err == nil {
		// An unmount during the walk makes the remaining files look deleted.
		err = t.checkDirs(Root, false)
	}
	if err != nil {
		return Scan{}, err
	}
	if fast := t.fastDir(); fast != "" {
		_, f := dirUsage(fast)
		s.Thumbs.Files += f.Files
		s.Thumbs.Bytes += f.Bytes
	}
	return s, nil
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

func QuarantineUsage() Usage {
	media, thumbs := dirUsage(filepath.Join(Root, quarantineDir))
	return Usage{Files: media.Files + thumbs.Files, Bytes: media.Bytes + thumbs.Bytes}
}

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
