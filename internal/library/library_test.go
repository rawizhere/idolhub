package library

import (
	"errors"
	"os"
	"path/filepath"
	"testing"
)

const ttID = "7677938415496662293"

func write(t *testing.T, path, content string) {
	t.Helper()
	if err := os.MkdirAll(filepath.Dir(path), 0755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, []byte(content), 0644); err != nil {
		t.Fatal(err)
	}
}

func exists(path string) bool {
	_, err := os.Stat(path)
	return err == nil
}

// tiktokTarget has one video with previews in both locations and a download archive that also lists a failed video.
func tiktokTarget(t *testing.T) (target Target, video string, previews []string) {
	t.Helper()
	t.Chdir(t.TempDir())
	target, err := Open("tiktok", "u", "fast")
	if err != nil {
		t.Fatal(err)
	}
	video = "2026-08-25_12-02-23_" + ttID + ".mp4"
	write(t, target.Path(video), "x")
	previews = target.thumbPaths(video)
	for _, p := range previews {
		write(t, p, "x")
	}
	write(t, target.ArchivePath(), "tiktok "+ttID+"\ntiktok 7000000000000000001\n")
	return target, video, previews
}

func archive(t *testing.T, target Target) string {
	t.Helper()
	b, err := os.ReadFile(target.ArchivePath())
	if err != nil && !os.IsNotExist(err) {
		t.Fatal(err)
	}
	return string(b)
}

func TestOpenRejectsPathsOutsideTheLibrary(t *testing.T) {
	for _, c := range [][2]string{{"x", "../../configs"}, {"..", "u"}, {"x", ".."}, {"x", "."}, {".quarantine", "u"}, {"x", "a/b"}, {"", "u"}, {"x", ""}} {
		if _, err := Open(c[0], c[1], ""); !errors.Is(err, ErrInvalidName) {
			t.Errorf("Open(%q, %q) = %v, want ErrInvalidName", c[0], c[1], err)
		}
	}
	if _, err := Open("instagram", "some.user_1-x", ""); err != nil {
		t.Errorf("valid name rejected: %v", err)
	}
}

func TestClearForgetsEverything(t *testing.T) {
	target, video, previews := tiktokTarget(t)
	if err := target.Clear(); err != nil {
		t.Fatal(err)
	}
	for _, p := range append(previews, target.Path(video), target.ArchivePath()) {
		if exists(p) {
			t.Errorf("%s left behind", p)
		}
	}
	if !exists(target.Dir()) {
		t.Error("empty media folder missing")
	}
}

func TestDeleteForgetsTheVideo(t *testing.T) {
	target, video, previews := tiktokTarget(t)
	if n, err := target.Delete([]string{video}); n != 1 || err != nil {
		t.Fatalf("Delete = %d, %v", n, err)
	}
	for _, p := range append(previews, target.Path(video)) {
		if exists(p) {
			t.Errorf("%s left behind", p)
		}
	}
	if got := archive(t, target); got != "tiktok 7000000000000000001\n" {
		t.Errorf("archive = %q", got)
	}
	if _, err := target.Delete([]string{"../x"}); !errors.Is(err, ErrInvalidName) {
		t.Errorf("traversal err = %v", err)
	}
}

func TestSyncArchiveRebuildDropsMissingVideos(t *testing.T) {
	target, _, _ := tiktokTarget(t)
	if err := target.SyncArchive(false); err != nil {
		t.Fatal(err)
	}
	if got := archive(t, target); got != "tiktok "+ttID+"\ntiktok 7000000000000000001\n" {
		t.Errorf("archive after sync = %q", got)
	}
	if err := target.SyncArchive(true); err != nil {
		t.Fatal(err)
	}
	if got := archive(t, target); got != "tiktok "+ttID+"\n" {
		t.Errorf("archive after rebuild = %q", got)
	}
}

func TestRenameMovesEverythingOrNothing(t *testing.T) {
	target, video, _ := tiktokTarget(t)
	taken, _ := Open("tiktok", "taken", "fast")
	write(t, taken.Path("x.mp4"), "x")
	if _, err := target.Rename("taken"); !errors.Is(err, ErrExists) {
		t.Fatalf("rename onto an existing folder = %v, want ErrExists", err)
	}
	if !exists(target.Path(video)) || archive(t, target) == "" {
		t.Fatal("refused rename moved files")
	}

	to, err := target.Rename("v")
	if err != nil {
		t.Fatal(err)
	}
	for _, p := range append(to.thumbPaths(video), to.Path(video), to.ArchivePath()) {
		if !exists(p) {
			t.Errorf("%s not moved", p)
		}
	}
	if exists(target.Dir()) || exists(target.ArchivePath()) {
		t.Error("old files left behind")
	}
}

func TestVideoID(t *testing.T) {
	for _, c := range []struct{ platform, name, id string }{
		{"tiktok", ttID + ".mp4", ttID},
		{"tiktok", "2026-08-25_12-02-23_" + ttID + ".mp4", ttID},
		{"tiktok", "notes.txt", ""},
		{"youtube", "2026-01-02_00-00-00_ab_cdEFG-12.webm", "ab_cdEFG-12"},
		{"youtube", "2026-01-02_00-00-00_ab_cdEFG-12.f137.mp4", ""},
		{"instagram", "2026-08-25_12-02-23_" + ttID + ".mp4", ""},
	} {
		id, _, ok := VideoID(c.platform, c.name)
		if id != c.id || ok != (c.id != "") {
			t.Errorf("VideoID(%s, %s) = %q, %v", c.platform, c.name, id, ok)
		}
	}
}
