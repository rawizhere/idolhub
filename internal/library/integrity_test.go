package library

import (
	"bytes"
	"image"
	"image/jpeg"
	"os"
	"path/filepath"
	"strconv"
	"testing"
)

func unguarded(_, _ string, fn func() error) error { return fn() }

func encodeJPEG(t *testing.T) []byte {
	t.Helper()
	var buf bytes.Buffer
	if err := jpeg.Encode(&buf, image.NewRGBA(image.Rect(0, 0, 64, 64)), nil); err != nil {
		t.Fatal(err)
	}
	return buf.Bytes()
}

func TestQuarantineIncomplete(t *testing.T) {
	t.Chdir(t.TempDir())
	root := Root
	thumbs := t.TempDir()
	jpg := encodeJPEG(t)
	write := func(rel string, data []byte) string {
		p := filepath.Join(root, rel)
		if err := os.MkdirAll(filepath.Dir(p), 0755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(p, data, 0644); err != nil {
			t.Fatal(err)
		}
		return p
	}
	good := write("twitter/idol/good.jpg", jpg)
	bad := write("instagram/idol/bad.jpg", jpg[:len(jpg)/2])
	part := write("instagram/idol/clip.mp4.part", []byte("\x00\x00\x00\x20ftypisom"))
	legacyThumb := write("instagram/idol/thumbnails/bad.jpg", jpg)
	fastThumb := filepath.Join(thumbs, "instagram", "idol", "thumbnails", "bad.jpg")
	_ = os.MkdirAll(filepath.Dir(fastThumb), 0755)
	_ = os.WriteFile(fastThumb, jpg, 0644)

	affected, err := QuarantineIncomplete(thumbs, unguarded)
	if err != nil {
		t.Fatal(err)
	}
	if len(affected) != 1 || affected[0].Platform != "instagram" || affected[0].Username != "idol" {
		t.Fatalf("affected = %+v, want instagram/idol only", affected)
	}
	for _, p := range []string{bad, legacyThumb, fastThumb} {
		if _, err := os.Stat(p); !os.IsNotExist(err) {
			t.Errorf("%s still present", p)
		}
	}
	for _, p := range []string{good, part, filepath.Join(root, quarantineDir, "instagram", "idol", "bad.jpg")} {
		if _, err := os.Stat(p); err != nil {
			t.Errorf("%s missing: %v", p, err)
		}
	}

	// Runs once: the marker makes the second call a no-op.
	write("instagram/idol/bad2.jpg", jpg[:10])
	affected, err = QuarantineIncomplete(thumbs, unguarded)
	if err != nil || len(affected) != 0 {
		t.Errorf("second run = %+v, %v; want no-op", affected, err)
	}
}

// A flood of "incomplete" files means the checker is wrong: nothing may be moved.
func TestQuarantineIncompleteRefusesMassFlagging(t *testing.T) {
	t.Chdir(t.TempDir())
	root := Root
	dir := filepath.Join(root, "twitter", "idol")
	if err := os.MkdirAll(dir, 0755); err != nil {
		t.Fatal(err)
	}
	for i := range 60 {
		_ = os.WriteFile(filepath.Join(dir, strconv.Itoa(i)+".jpg"), []byte{0xFF, 0xD8, 0x00}, 0644)
	}
	if _, err := QuarantineIncomplete("", unguarded); err == nil {
		t.Fatal("want error on mass flagging")
	}
	if entries, _ := os.ReadDir(dir); len(entries) != 60 {
		t.Errorf("files left = %d, want 60", len(entries))
	}
	if _, err := os.Stat(filepath.Join(root, integrityMarker)); !os.IsNotExist(err) {
		t.Error("marker written despite refusal")
	}
}
