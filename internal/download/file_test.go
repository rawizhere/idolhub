package download

import (
	"context"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"testing"
)

// A truncated body must leave nothing at dstPath, or the exists check skips the file forever.
func TestFileTruncatedBodyLeavesNoFile(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Length", "100")
		_, _ = w.Write([]byte("partial"))
	}))
	defer srv.Close()

	dir := t.TempDir()
	dst := filepath.Join(dir, "a.jpg")
	if _, err := File(context.Background(), srv.Client(), srv.URL, dst, FileOpts{}); err == nil {
		t.Fatal("want error for truncated body")
	}
	entries, _ := os.ReadDir(dir)
	if len(entries) != 0 {
		t.Errorf("dir has %d leftovers, want none", len(entries))
	}
}

func TestFileWritesCompleteBody(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = w.Write([]byte("hello"))
	}))
	defer srv.Close()

	dst := filepath.Join(t.TempDir(), "a.jpg")
	ok, err := File(context.Background(), srv.Client(), srv.URL, dst, FileOpts{})
	if err != nil || !ok {
		t.Fatalf("File = %v, %v", ok, err)
	}
	b, err := os.ReadFile(dst)
	if err != nil || string(b) != "hello" {
		t.Fatalf("content = %q, %v", b, err)
	}
}

func TestGone(t *testing.T) {
	for _, code := range []int{400, 401, 403, 404, 408, 410, 429, 500} {
		if Gone(StatusError(code)) != (code == 404 || code == 410) {
			t.Errorf("status %d", code)
		}
	}
}

func TestRejectInvalidDownload(t *testing.T) {
	for _, body := range []string{"", "  <html>login</html>"} {
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Content-Type", "image/jpeg")
			_, _ = w.Write([]byte(body))
		}))
		dst := filepath.Join(t.TempDir(), "file.jpg")
		_, err := File(t.Context(), srv.Client(), srv.URL, dst, FileOpts{})
		srv.Close()
		if err == nil {
			t.Fatal("accepted invalid media")
		}
		if _, err := os.Stat(dst); !os.IsNotExist(err) {
			t.Fatal("invalid media was published")
		}
	}
}
