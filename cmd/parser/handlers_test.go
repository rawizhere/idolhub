package main

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"idolhub/internal/config"
	"idolhub/internal/gallery"
	"idolhub/internal/orchestrator"
	"idolhub/internal/scraper"
	"idolhub/internal/store"
)

const (
	aliceDir  = "downloads/twitter/alice"
	aliceFile = "2024-01-02_03-04-05_1.jpg"
)

func newServer(t *testing.T) (h http.Handler, started chan scraper.Options, finish chan struct{}) {
	t.Helper()
	t.Chdir(t.TempDir())
	st, err := store.Open(filepath.Join(t.TempDir(), "test.db"))
	if err != nil {
		t.Fatal(err)
	}
	if err := config.LoadConfig(st); err != nil {
		t.Fatal(err)
	}
	started, finish = make(chan scraper.Options, 10), make(chan struct{})
	index := gallery.NewIndex(st.Posts)
	orch := orchestrator.New(index, st, func(ctx context.Context, _ scraper.Target, opts scraper.Options) error {
		started <- opts
		select {
		case <-finish:
			return nil
		case <-ctx.Done():
			return ctx.Err()
		}
	})
	t.Cleanup(func() {
		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		orch.Shutdown(ctx)
		_ = st.Close()
	})
	orch.Open()
	h = (&App{orch: orch, mediaIndex: index, st: st}).routes()
	if w := do(h, "POST", "/api/accounts", `{"platform":"twitter","username":"alice"}`); w.Code != http.StatusCreated {
		t.Fatalf("create account: %d %s", w.Code, w.Body)
	}
	writeFile(t, filepath.Join(aliceDir, aliceFile))
	return h, started, finish
}

func writeFile(t *testing.T, path string) {
	t.Helper()
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, []byte("data"), 0o600); err != nil {
		t.Fatal(err)
	}
}

func do(h http.Handler, method, target, body string) *httptest.ResponseRecorder {
	w := httptest.NewRecorder()
	r := httptest.NewRequest(method, target, strings.NewReader(body))
	r.Host = "localhost"
	r.Header.Set("Content-Type", "application/json")
	h.ServeHTTP(w, r)
	return w
}

func exists(path string) bool {
	_, err := os.Stat(path)
	return err == nil
}

func TestPathsStayInsideDownloads(t *testing.T) {
	h, _, _ := newServer(t)
	writeFile(t, "configs/secret.jpg")
	writeFile(t, "downloads/twitter/.quarantine/x.jpg")
	for target, want := range map[string]int{
		"/gallery/twitter/alice":                                   http.StatusOK,
		"/gallery/..%2F..%2Fconfigs/x":                             http.StatusBadRequest,
		"/gallery/twitter/..%2F..%2Fconfigs":                       http.StatusBadRequest,
		"/gallery/twitter/..%2F..%2Fconfigs/posts":                 http.StatusBadRequest,
		"/api/gallery/meta?platform=..&username=configs":           http.StatusBadRequest,
		"/media/twitter/alice/" + aliceFile:                        http.StatusOK,
		"/media/twitter/alice/missing.jpg":                         http.StatusNotFound,
		"/media/twitter/alice/..%2F..%2F..%2Fconfigs%2Fsecret.jpg": http.StatusNotFound,
		"/media/twitter/..%2F..%2Fconfigs/secret.jpg":              http.StatusNotFound,
		"/media/twitter/.quarantine/x.jpg":                         http.StatusNotFound,
		"/media/twitter/alice/thumbnails/..%2Fsecret.jpg":          http.StatusNotFound,
	} {
		if w := do(h, "GET", target, ""); w.Code != want {
			t.Errorf("GET %s = %d, want %d", target, w.Code, want)
		}
	}
}

func TestClearErasesFilesAndRestartsHistory(t *testing.T) {
	h, started, finish := newServer(t)
	const body = `{"platform":"twitter","username":"alice"}`

	do(h, "POST", "/api/scrape/start", body)
	<-started
	if w := do(h, "POST", "/api/scrape/clear", body); w.Code != http.StatusConflict {
		t.Fatalf("clear during a sync = %d, want 409", w.Code)
	}
	if !exists(filepath.Join(aliceDir, aliceFile)) {
		t.Fatal("clear during a sync deleted files")
	}

	finish <- struct{}{}
	deadline := time.Now().Add(5 * time.Second)
	for do(h, "POST", "/api/scrape/clear", body).Code != http.StatusOK {
		if time.Now().After(deadline) {
			t.Fatal("clear never succeeded after the sync")
		}
		time.Sleep(5 * time.Millisecond)
	}
	if exists(filepath.Join(aliceDir, aliceFile)) {
		t.Error("the file is still there")
	}
	do(h, "POST", "/api/scrape/start", body)
	if opts := <-started; !opts.LastSync.IsZero() {
		t.Errorf("sync after clear starts at %v, want the beginning", opts.LastSync)
	}

	if w := do(h, "POST", "/api/scrape/clear", `{"platform":"twitter","username":"nobody"}`); w.Code != http.StatusNotFound {
		t.Errorf("clear of an unknown target = %d, want 404", w.Code)
	}
}

func TestDeleteMediaWaitsForTheSync(t *testing.T) {
	h, started, _ := newServer(t)
	body := `{"platform":"twitter","username":"alice","files":["` + aliceFile + `"]}`
	do(h, "POST", "/api/scrape/start", `{"platform":"twitter","username":"alice"}`)
	<-started
	if w := do(h, "POST", "/api/media/delete", body); w.Code != http.StatusConflict {
		t.Errorf("delete during a sync = %d, want 409", w.Code)
	}
	if !exists(filepath.Join(aliceDir, aliceFile)) {
		t.Fatal("delete during a sync removed the file")
	}
	do(h, "POST", "/api/scrape/cancel", `{"platform":"twitter","username":"alice"}`)
	deadline := time.Now().Add(5 * time.Second)
	for do(h, "POST", "/api/media/delete", body).Code != http.StatusOK {
		if time.Now().After(deadline) {
			t.Fatal("delete never succeeded after the sync")
		}
		time.Sleep(5 * time.Millisecond)
	}
	if exists(filepath.Join(aliceDir, aliceFile)) {
		t.Error("the file is still there")
	}
}

func TestUndoDuringASyncRestoresTheFileAfterIt(t *testing.T) {
	h, started, finish := newServer(t)
	w := do(h, "POST", "/api/media/delete", `{"platform":"twitter","username":"alice","files":["`+aliceFile+`"]}`)
	var res struct{ Undo string }
	if err := json.Unmarshal(w.Body.Bytes(), &res); err != nil || res.Undo == "" || exists(filepath.Join(aliceDir, aliceFile)) {
		t.Fatalf("delete = %d %s", w.Code, w.Body)
	}
	do(h, "POST", "/api/scrape/start", `{"platform":"twitter","username":"alice"}`)
	<-started
	if w := do(h, "POST", "/api/media/undo", `{"undo":"`+res.Undo+`"}`); w.Code != http.StatusAccepted {
		t.Fatalf("undo during a sync = %d %s, want 202", w.Code, w.Body)
	}
	finish <- struct{}{}
	for deadline := time.Now().Add(5 * time.Second); !exists(filepath.Join(aliceDir, aliceFile)); time.Sleep(5 * time.Millisecond) {
		if time.Now().After(deadline) {
			t.Fatal("the file never came back")
		}
	}
	if w := do(h, "POST", "/api/media/undo", `{"undo":"`+res.Undo+`"}`); w.Code != http.StatusGone {
		t.Errorf("second undo = %d, want 410", w.Code)
	}
}

func TestRenameSettlesTheTrashUnderTheNewName(t *testing.T) {
	h, _, _ := newServer(t)
	do(h, "POST", "/api/media/delete", `{"platform":"twitter","username":"alice","files":["`+aliceFile+`"]}`)
	batches, _ := filepath.Glob(filepath.Join(aliceDir, ".trash", "*"))
	if len(batches) != 1 {
		t.Fatalf("batches = %v", batches)
	}
	if err := os.Rename(batches[0], filepath.Join(aliceDir, ".trash", "0000000000001-X")); err != nil {
		t.Fatal(err)
	}
	if w := do(h, "PATCH", "/api/accounts/twitter/alice", `{"username":"bob"}`); w.Code != http.StatusOK {
		t.Fatalf("rename = %d %s", w.Code, w.Body)
	}
	for deadline := time.Now().Add(5 * time.Second); exists("downloads/twitter/bob/.trash"); time.Sleep(5 * time.Millisecond) {
		if time.Now().After(deadline) {
			t.Fatal("the expired delete was never finished")
		}
	}
}

func TestConfigKeepsSecretsPrivate(t *testing.T) {
	h, _, _ := newServer(t)
	post := func(body string, want int) {
		t.Helper()
		if w := do(h, "POST", "/api/config", body); w.Code != want {
			t.Fatalf("POST %s = %d %s, want %d", body, w.Code, w.Body, want)
		}
	}
	post(`{"twitter_cookies":".x.com\tTRUE\t/\tTRUE\t0\tauth_token\tSECRET","max_concurrent":2}`, http.StatusOK)
	post(`{"max_concurrent":3}`, http.StatusOK)
	if c := config.GetConfig(); !strings.HasSuffix(c.TwitterCookies, "SECRET") || c.MaxConcurrent != 3 || len(c.Accounts) != 1 {
		t.Errorf("config = %+v; an absent secret and the accounts must be kept", c)
	}
	if w := do(h, "GET", "/api/config", ""); strings.Contains(w.Body.String(), "SECRET") {
		t.Error("GET /api/config returned a cookie")
	}
	post(`{"quiet_hours":"garbage"}`, http.StatusBadRequest)
	post(`{"twitter_cookies":"not a cookie export"}`, http.StatusBadRequest)
	post(`{"twitter_cookies":""}`, http.StatusOK)
	if c := config.GetConfig(); c.TwitterCookies != "" {
		t.Error("an empty secret must clear the stored one")
	}
}

func TestRenameMovesFilesAndAccount(t *testing.T) {
	h, _, _ := newServer(t)
	writeFile(t, "downloads/twitter/taken/x.jpg")
	if w := do(h, "PATCH", "/api/accounts/twitter/alice", `{"username":"taken"}`); w.Code != http.StatusConflict {
		t.Errorf("rename onto an existing folder = %d, want 409", w.Code)
	}
	if w := do(h, "PATCH", "/api/accounts/twitter/alice", `{"username":"bob","max_posts":-1}`); w.Code != http.StatusBadRequest || !exists(aliceDir) {
		t.Errorf("rename with an invalid field = %d, want 400 and no rename", w.Code)
	}
	if w := do(h, "PATCH", "/api/accounts/twitter/alice", `{"username":"bob"}`); w.Code != http.StatusOK {
		t.Fatalf("rename = %d %s", w.Code, w.Body)
	}
	if exists(aliceDir) || !exists(filepath.Join("downloads/twitter/bob", aliceFile)) {
		t.Error("files did not move")
	}
	if accs := config.GetConfig().Accounts; len(accs) != 1 || accs[0].Username != "bob" {
		t.Errorf("accounts = %+v", accs)
	}
}

func TestPlatformsDescribeEveryCapability(t *testing.T) {
	h, _, _ := newServer(t)
	var res struct {
		Platforms []map[string]any `json:"platforms"`
	}
	if err := json.Unmarshal(do(h, "GET", "/api/platforms", "").Body.Bytes(), &res); err != nil {
		t.Fatal(err)
	}
	if len(res.Platforms) != len(scraper.Platforms()) {
		t.Fatalf("got %d platforms", len(res.Platforms))
	}
	for _, p := range res.Platforms {
		for _, key := range []string{"name", "label", "short", "profile", "media_toggles", "text_options", "online"} {
			if v, ok := p[key]; !ok || v == "" {
				t.Errorf("%v has no %s", p["name"], key)
			}
		}
		if !strings.Contains(p["profile"].(string), "{user}") {
			t.Errorf("profile link %v has no {user}", p["profile"])
		}
	}
}

func TestSelectAllCoversEveryPageOfTheFilter(t *testing.T) {
	h, _, _ := newServer(t)
	for i := range 130 {
		writeFile(t, fmt.Sprintf("%s/2023-05-06_07-08-09_%03d.jpg", aliceDir, i))
	}
	writeFile(t, filepath.Join(aliceDir, "2023-05-06_07-08-09_clip.mp4"))
	for query, want := range map[string]int{"": 132, "?filter=image&year=2023": 130, "?filter=video": 1, "?q=nothing": 0} {
		var got struct{ Files []string }
		w := do(h, "GET", "/gallery/twitter/alice/names"+query, "")
		if err := json.Unmarshal(w.Body.Bytes(), &got); err != nil || got.Files == nil || len(got.Files) != want {
			t.Errorf("names%s: %d files, want %d (status %d, %v)", query, len(got.Files), want, w.Code, err)
		}
	}
}

func TestGalleryLoadsUpToTheLinkedFile(t *testing.T) {
	h, _, _ := newServer(t)
	for i := range 199 {
		writeFile(t, fmt.Sprintf("%s/2023-05-06_07-08-09_%03d.jpg", aliceDir, i))
	}
	tiles := func(target string) (int, string) {
		body := do(h, "GET", target, "").Body.String()
		_, next, _ := strings.Cut(body, `data-next-url="`)
		next, _, _ = strings.Cut(next, `"`)
		return strings.Count(body, "data-filename="), next
	}
	first, firstNext := tiles("/gallery/twitter/alice?sort=desc")
	got, next := tiles("/gallery/twitter/alice?sort=desc&file=2023-05-06_07-08-09_100.jpg")
	if got != 3*first || !strings.Contains(next, "/page/4?") || strings.Contains(next, "file=") {
		t.Errorf("linked file: %d tiles, next %q, want %d tiles and page 4", got, next, 3*first)
	}
	if got, next := tiles("/gallery/twitter/alice?sort=desc&file=gone.jpg"); got != first || next != firstNext {
		t.Errorf("missing file: %d tiles, next %q, want page one", got, next)
	}
}

func TestBulkRequestsTakeThousandsOfFiles(t *testing.T) {
	h, _, _ := newServer(t)
	names := []string{aliceFile}
	for i := range 12_000 {
		names = append(names, fmt.Sprintf("2023-05-06_07-08-09_a-rather-long-file-name-that-fills-the-request-body-up-to-the-old-limit-%05d.jpg", i))
	}
	form := url.Values{"platform": {"twitter"}, "username": {"alice"}, "files": {strings.Join(names, ",")}}
	r := httptest.NewRequest("POST", "/api/media/zip", strings.NewReader(form.Encode()))
	r.Host = "localhost"
	r.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	w := httptest.NewRecorder()
	h.ServeHTTP(w, r)
	if w.Code != http.StatusOK || w.Header().Get("Content-Type") != "application/zip" {
		t.Errorf("zip: %d %.200s", w.Code, w.Body)
	}

	body, _ := json.Marshal(mediaDeleteRequest{Platform: "twitter", Username: "alice", Files: names})
	if w := do(h, "POST", "/api/media/delete", string(body)); w.Code != http.StatusOK || exists(filepath.Join(aliceDir, aliceFile)) {
		t.Errorf("delete: %d %.200s", w.Code, w.Body)
	}
}

func TestZipCheckNamesUnreadableFiles(t *testing.T) {
	h, _, _ := newServer(t)
	check := func(files string) *httptest.ResponseRecorder {
		form := url.Values{"platform": {"twitter"}, "username": {"alice"}, "files": {files}, "check": {"1"}}
		r := httptest.NewRequest("POST", "/api/media/zip", strings.NewReader(form.Encode()))
		r.Host = "localhost"
		r.Header.Set("Content-Type", "application/x-www-form-urlencoded")
		w := httptest.NewRecorder()
		h.ServeHTTP(w, r)
		return w
	}
	if w := check(aliceFile); w.Code != http.StatusNoContent {
		t.Errorf("readable file: %d %s", w.Code, w.Body)
	}
	if w := check(aliceFile + ",gone.jpg"); w.Code != http.StatusConflict || !strings.Contains(w.Body.String(), `["gone.jpg"]`) {
		t.Errorf("missing file: %d %s", w.Code, w.Body)
	}
}
