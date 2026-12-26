package main

import (
	"archive/zip"
	"bytes"
	"compress/gzip"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"net/http/httptrace"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestGzipKeepAlive(t *testing.T) {
	body := []byte("body with no trailing bytes")
	srv := httptest.NewServer(gzipMiddleware(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", r.Header.Get("Accept"))
		_, _ = w.Write(body)
	})))
	defer srv.Close()
	for i, tc := range []struct {
		typ, encoding, rng string
		compressed         bool
	}{
		{"application/json", "gzip", "", true},
		{"application/zip", "gzip", "", false},
		{"text/event-stream", "gzip", "", false},
		{"text/plain", "br, gzip;q=0", "", false},
		{"text/plain", "gzip", "bytes=0-", false},
		{"text/plain", "identity", "", false},
		{"text/plain", "gzip;q=1", "", true},
	} {
		req, err := http.NewRequestWithContext(t.Context(), "GET", srv.URL, nil)
		if err != nil {
			t.Fatal(err)
		}
		req.Header.Set("Accept-Encoding", tc.encoding)
		req.Header.Set("Accept", tc.typ)
		req.Header.Set("Range", tc.rng)
		trace := &httptrace.ClientTrace{GotConn: func(info httptrace.GotConnInfo) {
			if i > 0 && !info.Reused {
				t.Error("connection was not reused")
			}
		}}
		resp, err := srv.Client().Do(req.WithContext(httptrace.WithClientTrace(req.Context(), trace)))
		if err != nil {
			t.Fatal(err)
		}
		raw, err := io.ReadAll(resp.Body)
		_ = resp.Body.Close()
		if err != nil {
			t.Fatal(err)
		}
		if (resp.Header.Get("Content-Encoding") == "gzip") != tc.compressed {
			t.Fatalf("wrong encoding for %+v", tc)
		}
		if tc.compressed {
			gz, err := gzip.NewReader(bytes.NewReader(raw))
			if err != nil {
				t.Fatal(err)
			}
			raw, err = io.ReadAll(gz)
			_ = gz.Close()
			if err != nil {
				t.Fatal(err)
			}
		}
		if !bytes.Equal(raw, body) {
			t.Errorf("%+v got %q", tc, raw)
		}
	}
}

func TestProtectedRequests(t *testing.T) {
	t.Setenv("ALLOWED_HOSTS", "dashboard.example")
	h, _, _ := newServer(t)
	for _, tc := range []struct {
		host, origin, typ string
		want              int
	}{
		{"localhost", "https://evil.example", "application/json", 403},
		{"rebind.example", "", "application/json", 403},
		{"localhost", "", "text/plain", 400},
		{"127.0.0.1:8080", "", "", 400},
		{"[::1]:8080", "", "application/json; charset=utf-8", 200},
		{"dashboard.example", "https://dashboard.example", "application/json", 200},
	} {
		req := httptest.NewRequest("POST", "/api/config", strings.NewReader("{}"))
		req.Host = tc.host
		req.Header.Set("Origin", tc.origin)
		req.Header.Set("Content-Type", tc.typ)
		w := httptest.NewRecorder()
		h.ServeHTTP(w, req)
		if w.Code != tc.want {
			t.Errorf("%+v got %d %s", tc, w.Code, w.Body)
		}
	}
}

func TestMediaZipIdentity(t *testing.T) {
	h, _, _ := newServer(t)
	req := httptest.NewRequest("POST", "/api/media/zip", strings.NewReader("platform=twitter&username=alice&file="+aliceFile))
	req.Host = "localhost"
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	req.Header.Set("Accept-Encoding", "gzip")
	w := httptest.NewRecorder()
	h.ServeHTTP(w, req)
	raw := w.Body.Bytes()
	z, err := zip.NewReader(bytes.NewReader(raw), int64(len(raw)))
	if err != nil || len(z.File) != 1 || w.Header().Get("Content-Encoding") != "" || !bytes.HasSuffix(raw, make([]byte, 2)) {
		t.Fatalf("invalid zip: %v", err)
	}
	f, err := z.File[0].Open()
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = f.Close() }()
	data, err := io.ReadAll(f)
	if err != nil || string(data) != "data" {
		t.Fatalf("content %q, error %v", data, err)
	}
}

func TestSettingsSidecarImports(t *testing.T) {
	h, _, _ := newServer(t)
	imports := make(chan string, 10)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		b, _ := io.ReadAll(r.Body)
		imports <- string(b)
		if strings.Contains(string(b), "reject") {
			w.WriteHeader(400)
		}
	}))
	defer srv.Close()
	post := func(url string, cookies *string, want int) {
		t.Helper()
		data := map[string]any{"instagram_sidecar_url": url}
		if cookies != nil {
			data["instagram_cookies"] = *cookies
		}
		body, _ := json.Marshal(data)
		if w := do(h, "POST", "/api/config", string(body)); w.Code != want {
			t.Fatalf("got %d %s", w.Code, w.Body)
		}
	}
	for _, raw := range []string{"file:///tmp/x", "http://user@host", "https://host?q", "https://host#x"} {
		post(raw, nil, 400)
	}
	cookie := ".instagram.com\tTRUE\t/\tTRUE\t0\tsessionid\tsecret"
	post("", &cookie, 200)
	post(srv.URL, nil, 200)
	post(srv.URL, nil, 200)
	if len(imports) != 0 {
		t.Fatal("stored credentials forwarded")
	}
	post(srv.URL, &cookie, 200)
	if len(imports) != 1 || <-imports != cookie {
		t.Fatal("missing explicit import")
	}
	post(srv.URL, new(cookie+"reject"), 502)
	post(srv.URL, new(""), 200)
	if len(imports) != 2 || !strings.Contains(<-imports, "reject") || strings.Contains(<-imports, "secret") {
		t.Fatal("unexpected session update")
	}
}

func TestMediaSymlinkAndDeleteAccounting(t *testing.T) {
	h, _, _ := newServer(t)
	if err := os.Symlink(aliceFile, filepath.Join(aliceDir, "link.jpg")); err != nil {
		t.Fatal(err)
	}
	if w := do(h, "GET", "/media/twitter/alice/link.jpg", ""); w.Code != http.StatusNotFound {
		t.Fatalf("symlink media = %d, want 404", w.Code)
	}
	if w := do(h, "GET", "/media/twitter/alice/thumbnails/missing.jpg", ""); w.Code != http.StatusNotFound {
		t.Fatalf("missing thumb = %d, want 404", w.Code)
	}
	body := `{"platform":"twitter","username":"alice","files":["` + aliceFile + `","` + aliceFile + `","missing.jpg","link.jpg"]}`
	w := do(h, "POST", "/api/media/delete", body)
	if w.Code != http.StatusOK {
		t.Fatalf("delete = %d %s", w.Code, w.Body)
	}
	var res struct {
		Deleted int `json:"deleted"`
		Absent  int `json:"absent"`
		Failed  int `json:"failed"`
	}
	if err := json.Unmarshal(w.Body.Bytes(), &res); err != nil {
		t.Fatal(err)
	}
	if res.Deleted != 1 || res.Absent != 1 || res.Failed != 1 {
		t.Fatalf("delete counts = %+v, want {1 1 1}", res)
	}
}

func TestScrapeAdmissionAndSyncNow(t *testing.T) {
	h, started, finish := newServer(t)
	w := do(h, "POST", "/api/accounts", `{"platform":"twitter","username":"bob","sync_now":true}`)
	if w.Code != http.StatusCreated {
		t.Fatalf("create = %d %s", w.Code, w.Body)
	}
	var created struct {
		SyncStatus string `json:"sync_status"`
	}
	if err := json.Unmarshal(w.Body.Bytes(), &created); err != nil || created.SyncStatus != "accepted" {
		t.Fatalf("sync_status = %q, err = %v", created.SyncStatus, err)
	}
	<-started

	w = do(h, "POST", "/api/scrape/start", `{"platform":"twitter","username":"bob"}`)
	if w.Code != http.StatusOK {
		t.Fatalf("scrape start = %d %s", w.Code, w.Body)
	}
	var res struct {
		Status  string            `json:"status"`
		Results map[string]string `json:"results"`
	}
	if err := json.Unmarshal(w.Body.Bytes(), &res); err != nil {
		t.Fatal(err)
	}
	if res.Status != "already_active" || res.Results["twitter/bob"] != "already_active" {
		t.Fatalf("scrape admission = %+v", res)
	}
	close(finish)
}

func TestAccountImportBatch(t *testing.T) {
	h, _, _ := newServer(t)
	w := do(h, "POST", "/api/accounts/import", `{"accounts":[{"platform":"twitter","username":"alice"},{"platform":"twitter","username":"bob"},{"platform":"twitter","username":"carol"},{"platform":"nope","username":"bad"}]}`)
	if w.Code != http.StatusOK {
		t.Fatalf("import = %d %s", w.Code, w.Body)
	}
	var imp struct {
		Added    int      `json:"added"`
		Skipped  int      `json:"skipped"`
		Problems []string `json:"problems"`
	}
	if err := json.Unmarshal(w.Body.Bytes(), &imp); err != nil {
		t.Fatal(err)
	}
	if imp.Added != 2 || imp.Skipped != 1 || len(imp.Problems) != 1 {
		t.Fatalf("import = %+v, want added=2 skipped=1 problems=1", imp)
	}
}
