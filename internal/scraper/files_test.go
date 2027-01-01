package scraper

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"idolhub/internal/igbrowser"
	"idolhub/internal/library"
	"idolhub/internal/store"
	"idolhub/internal/xscraper"
)

func testPosts(t *testing.T) *store.PostStore {
	t.Helper()
	st, err := store.Open(":memory:")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = st.Close() })
	return st.Posts
}

func touch(t *testing.T, target library.Target, names ...string) {
	t.Helper()
	if err := target.Prepare(); err != nil {
		t.Fatal(err)
	}
	for _, n := range names {
		if err := os.WriteFile(target.Path(n), []byte("x"), 0644); err != nil {
			t.Fatal(err)
		}
	}
}

func TestTweetItemsNameEveryVideo(t *testing.T) {
	tw := &xscraper.Tweet{
		ID:     "42",
		Photos: []string{"https://pbs.twimg.com/media/AbC.jpg"},
		Videos: []string{"https://video.twimg.com/a/one.mp4?tag=12", "https://video.twimg.com/a/two.mp4"},
		GIFs:   []string{"https://video.twimg.com/tweet_video/g.mp4"},
	}
	var got []string
	for _, it := range tweetItems(tw, "2026-01-02_03-04-05") {
		got = append(got, it.Kind+" "+it.File)
	}
	want := []string{
		"photo 2026-01-02_03-04-05_AbC.jpg",
		"video 2026-01-02_03-04-05_42_video.mp4",
		"video 2026-01-02_03-04-05_42_video2.mp4",
		"gif 2026-01-02_03-04-05_42_video3.mp4",
	}
	if strings.Join(got, "\n") != strings.Join(want, "\n") {
		t.Errorf("items = %q, want %q", got, want)
	}
}

func TestLinkPostFiles(t *testing.T) {
	t.Chdir(t.TempDir())
	posts := testPosts(t)
	ctx := context.Background()
	at := time.Date(2026, 1, 2, 3, 4, 5, 0, time.UTC)

	files := map[string][]string{
		"twitter":   {"2026-01-02_03-04-05_AbC.jpg", "2026-01-02_03-04-05_42_video.mp4"},
		"instagram": {"2026-01-02_03-04-05_77.mp4", "2025-12-31_00-00-00_5_6_n.jpg"},
		"tiktok":    {"2026-08-25_12-02-23_7677938415496662293.mp4", "2026-08-25_12-02-21_7677938415496662293.mp4"},
		"youtube":   {"2026-01-02_00-00-00_ab_cdEFG-12.mp4"},
	}
	for platform, names := range files {
		target, err := library.Open(platform, "u", "")
		if err != nil {
			t.Fatal(err)
		}
		touch(t, target, names...)
	}
	for _, p := range []store.Post{
		{Platform: "twitter", ExternalID: "42", Media: []store.PostMedia{
			{URL: "https://pbs.twimg.com/media/AbC.jpg?name=orig", Kind: "photo"},
			{URL: "https://video.twimg.com/a/one.mp4?tag=12", Kind: "video"},
			{URL: "https://video.twimg.com/a/two.mp4", Kind: "video"},
			{URL: "https://youtu.be/x", Kind: "youtube"},
		}},
		{Platform: "instagram", ExternalID: "77", Media: []store.PostMedia{
			{URL: "77.mp4", Kind: "video"}, {URL: "https://cdn/v/5_6_n.jpg?x=1", Kind: "photo"}, {URL: "https://cdn/v/gone_n.jpg", Kind: "photo"},
		}},
		{Platform: "tiktok", ExternalID: "7677938415496662293", Media: []store.PostMedia{{URL: "7677938415496662293", Kind: "video"}}},
		{Platform: "youtube", ExternalID: "ab_cdEFG-12", Media: []store.PostMedia{{URL: "ab_cdEFG-12", Kind: "video"}}},
	} {
		p.Username, p.PostedAt = "u", at
		if err := posts.UpsertPost(ctx, p); err != nil {
			t.Fatal(err)
		}
	}

	want := map[string]string{
		"https://pbs.twimg.com/media/AbC.jpg?name=orig": "2026-01-02_03-04-05_AbC.jpg",
		"https://video.twimg.com/a/one.mp4?tag=12":      "2026-01-02_03-04-05_42_video_old.mp4",
		"77.mp4":                      "2026-01-02_03-04-05_77.mp4",
		"https://cdn/v/5_6_n.jpg?x=1": "2025-12-31_00-00-00_5_6_n.jpg",
		"7677938415496662293":         "2026-08-25_12-02-23_7677938415496662293.mp4",
		"ab_cdEFG-12":                 "2026-01-02_00-00-00_ab_cdEFG-12.mp4",
	}
	var resyncs []string
	resync := func(platform, username string) { resyncs = append(resyncs, platform+"/"+username) }
	for range 2 {
		LinkPostFiles(ctx, posts, "", resync)
		for platform := range files {
			list, err := posts.ListByAccount(ctx, platform, "u", 10)
			if err != nil {
				t.Fatal(err)
			}
			for _, p := range list {
				for _, m := range p.Media {
					if m.File != want[m.URL] {
						t.Errorf("%s: file = %q, want %q", m.URL, m.File, want[m.URL])
					}
				}
			}
		}
	}
	if strings.Join(resyncs, " ") != "twitter/u" {
		t.Errorf("full syncs requested for %v, want twitter/u once", resyncs)
	}
}

func TestOldTweetVideoIsRetired(t *testing.T) {
	files := testTarget(t, "twitter")
	touch(t, files, "2026-01-02_03-04-05_1_video_old.mp4", "2026-01-02_03-04-05_1_video.mp4")
	ctx, posts := context.Background(), testPosts(t)
	if err := posts.UpsertPost(ctx, store.Post{Platform: "twitter", Username: files.Username, ExternalID: "1", Media: []store.PostMedia{
		{URL: "https://v/one.mp4", Kind: "video", File: "2026-01-02_03-04-05_1_video_old.mp4"}, {URL: "https://v/two.mp4", Kind: "video"},
	}}); err != nil {
		t.Fatal(err)
	}
	noResync := func(string, string) { t.Error("requested another full sync") }
	LinkPostFiles(ctx, posts, "", noResync)
	if names := dirNames(t, files.Dir()); len(names) != 2 {
		t.Fatalf("files = %v, want the old copy kept until both videos exist", names)
	}
	touch(t, files, "2026-01-02_03-04-05_1_video2.mp4")
	LinkPostFiles(ctx, posts, "", noResync)
	LinkPostFiles(ctx, posts, "", noResync)
	if names := dirNames(t, files.Dir()); strings.Join(names, " ") != "2026-01-02_03-04-05_1_video.mp4 2026-01-02_03-04-05_1_video2.mp4" {
		t.Errorf("files = %v", names)
	}
	list, err := posts.ListByAccount(ctx, "twitter", files.Username, 10)
	if err != nil || len(list) != 1 || list[0].Media[0].File != "2026-01-02_03-04-05_1_video.mp4" {
		t.Errorf("posts = %+v, %v; want the first video linked to its new file", list, err)
	}
}

func TestBrowserStatusErrors(t *testing.T) {
	for _, c := range []struct {
		status int
		body   string
		want   error
	}{
		{401, `{"message":"Please wait a few minutes"}`, ErrRateLimited},
		{403, `{"message":"useragent mismatch"}`, ErrAuthExpired},
		{429, "", ErrRateLimited},
		{302, "", ErrAuthExpired},
	} {
		if _, err := handleBrowserStatus(&igbrowser.FetchResult{Status: c.status, Body: c.body}, "test"); !errors.Is(err, c.want) {
			t.Errorf("status %d %q: err = %v, want %v", c.status, c.body, err, c.want)
		}
	}
}

func fakeSidecar(t *testing.T, answer func(url string) (int, string)) Session {
	t.Helper()
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/session/status" {
			_, _ = w.Write([]byte(`{"session":"ok","ds_user_id":"1"}`))
			return
		}
		var req struct {
			URL string `json:"url"`
		}
		_ = json.NewDecoder(r.Body).Decode(&req)
		status, body := answer(req.URL)
		_ = json.NewEncoder(w).Encode(map[string]any{"status": status, "body": body})
	}))
	t.Cleanup(srv.Close)
	return Session{SidecarURL: srv.URL}
}

func TestSidecarSession(t *testing.T) {
	for _, c := range []struct {
		name, before, after, saved string
		imports                    int
		want                       error
	}{
		{"valid", "ok", "ok", "saved", 0, nil},
		{"lost and restored", "lost", "ok", "saved", 1, nil},
		{"lost for good", "lost", "lost", "saved", 1, ErrNoSession},
		{"nothing saved", "lost", "lost", "", 0, ErrNoSession},
		{"logged out", "rejected", "rejected", "saved", 0, ErrAuthExpired},
		{"saved cookies are dead", "lost", "rejected", "saved", 1, ErrAuthExpired},
	} {
		imports, session := 0, c.before
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if r.URL.Path == "/session/import" {
				imports++
				session = c.after
			}
			_ = json.NewEncoder(w).Encode(map[string]string{"session": session})
		}))
		_, err := sidecarSession(t.Context(), igbrowser.New(srv.URL), c.saved)
		srv.Close()
		if !errors.Is(err, c.want) || imports != c.imports {
			t.Errorf("%s: err = %v after %d imports, want %v after %d", c.name, err, imports, c.want, c.imports)
		}
	}
}

func TestInstagramRespectsMediaToggles(t *testing.T) {
	cdn := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) { _, _ = w.Write([]byte("bytes")) }))
	defer cdn.Close()
	files := testTarget(t, "instagram")
	posts := testPosts(t)

	node := `{"node":{"pk":"%d","taken_at":%d,"media_type":%d,"caption":{"text":"c"},
	  "image_versions2":{"candidates":[{"url":"` + cdn.URL + `/v/%d_n.jpg","width":1,"height":1}]},
	  "video_versions":[{"url":"` + cdn.URL + `/v/AQ%d.mp4","width":1,"height":1}]}}`
	feed := `{"data":{"xdt_api__v1__feed__user_timeline_graphql_connection":{"edges":[` +
		fmt.Sprintf(node, 101, 1782205201, 1, 101, 101) + "," + fmt.Sprintf(node, 102, 1782205202, 2, 102, 102) + `]}}}`
	session := fakeSidecar(t, func(url string) (int, string) {
		if strings.Contains(url, "graphql") {
			return 200, feed
		}
		return 200, `<html>profilePage_9</html>`
	})

	target := Target{Username: "u", Platform: "instagram", SaveText: true, DownloadPhotos: true}
	if err := Scrape(context.Background(), target, Options{Session: session, Posts: posts, OnProgress: func(int) {}}); err != nil {
		t.Fatal(err)
	}
	if names := dirNames(t, files.Dir()); len(names) != 1 || !strings.HasSuffix(names[0], "_101_n.jpg") {
		t.Errorf("files = %v, want the photo only", names)
	}
	list, err := posts.ListByAccount(context.Background(), "instagram", "u", 10)
	if err != nil || len(list) != 2 {
		t.Fatalf("posts = %+v, %v; want both captions saved", list, err)
	}
	if m := list[1].Media; len(m) != 1 || m[0].File != "2026-06-23_09-00-01_101_n.jpg" {
		t.Errorf("photo post media = %+v", m)
	}
	if m := list[0].Media; len(m) != 1 || m[0].File != "2026-06-23_09-00-02_102.mp4" {
		t.Errorf("video post media = %+v", m)
	}
}

func TestInstagramUserLookupErrors(t *testing.T) {
	cases := []struct {
		name, body string
		want       error
	}{
		{"no such user", `{"data":{"user":null},"status":"ok"}`, ErrProfileNotFound},
		{"login page", `<!doctype html><html><a href=/accounts/login/></a></html>`, ErrAuthExpired},
	}
	for _, c := range cases {
		session := fakeSidecar(t, func(url string) (int, string) {
			if strings.Contains(url, "web_profile_info") {
				return 200, c.body
			}
			return 404, ""
		})
		_, err := newIGBrowserClient(session.SidecarURL).resolveUserID(context.Background(), "ghost")
		if !errors.Is(err, c.want) {
			t.Errorf("%s: err = %v, want %v", c.name, err, c.want)
		}
		if !errors.Is(c.want, ErrAuthExpired) && errors.Is(err, ErrAuthExpired) {
			t.Errorf("%s: err = %v must not blame the session", c.name, err)
		}
	}
}

func TestInstagramRateLimitIsNotRetried(t *testing.T) {
	calls := 0
	session := fakeSidecar(t, func(string) (int, string) {
		calls++
		return 401, `{"message":"Please wait a few minutes"}`
	})
	_, err := newIGBrowserClient(session.SidecarURL).doGet(context.Background(), "https://www.instagram.com/api", "u")
	if !errors.Is(err, ErrRateLimited) || calls != 1 {
		t.Errorf("err = %v after %d requests, want ErrRateLimited after one", err, calls)
	}
}

func TestInstagramStatusErrors(t *testing.T) {
	for _, c := range []struct {
		status int
		body   string
		want   error
	}{
		{302, "", ErrAuthExpired},
		{401, "", ErrAuthExpired},
		{401, `{"message":"Please wait a few minutes"}`, ErrRateLimited},
		{429, "", ErrRateLimited},
	} {
		if err := igStatusErr(c.status, []byte(c.body)); !errors.Is(err, c.want) {
			t.Errorf("status %d %q: err = %v, want %v", c.status, c.body, err, c.want)
		}
	}
	if err := igStatusErr(500, nil); errors.Is(err, ErrAuthExpired) || errors.Is(err, ErrRateLimited) {
		t.Errorf("status 500: err = %v", err)
	}
}

func TestInstagramDoesNotStopOnAllExistingAfterFailure(t *testing.T) {
	var failPost4 atomic.Bool
	failPost4.Store(true)
	cdn := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if strings.Contains(r.URL.Path, "104_n.jpg") && failPost4.Load() {
			http.Error(w, "upstream error", http.StatusInternalServerError)
			return
		}
		_, _ = w.Write([]byte("img-bytes"))
	}))
	defer cdn.Close()
	files := testTarget(t, "instagram")

	node := func(id int, ts int64) string {
		return fmt.Sprintf(`{"node":{"pk":"%d","taken_at":%d,"media_type":1,"image_versions2":{"candidates":[{"url":"%s/v/%d_n.jpg","width":1,"height":1}]}}}`, id, ts, cdn.URL, id)
	}
	feed := `{"data":{"xdt_api__v1__feed__user_timeline_graphql_connection":{"edges":[` +
		strings.Join([]string{
			node(101, 1782205204),
			node(102, 1782205203),
			node(103, 1782205202),
			node(104, 1782205201),
		}, ",") + `]}}}`
	session := fakeSidecar(t, func(url string) (int, string) {
		if strings.Contains(url, "graphql") {
			return 200, feed
		}
		return 200, `<html>profilePage_9</html>`
	})

	target := Target{Username: "u", Platform: "instagram", DownloadPhotos: true}
	if err := Scrape(context.Background(), target, Options{Session: session, OnProgress: func(int) {}}); err == nil {
		t.Fatal("first sync should fail when post 104 download fails")
	}
	if got := len(dirNames(t, files.Dir())); got != 3 {
		t.Fatalf("after first sync: %d files on disk, want 3", got)
	}

	failPost4.Store(false)
	if err := Scrape(context.Background(), target, Options{Session: session, OnProgress: func(int) {}}); err != nil {
		t.Fatalf("second sync failed: %v", err)
	}
	if got := len(dirNames(t, files.Dir())); got != 4 {
		t.Fatalf("after second sync: %d files on disk, want 4 (must not stop early on 3 existing posts)", got)
	}
}

func TestInstagramUnknownFeedShapeReturnsError(t *testing.T) {
	testTarget(t, "instagram")
	session := fakeSidecar(t, func(url string) (int, string) {
		if strings.Contains(url, "graphql") {
			return 200, `{"data":{"renamed_feed_field":{"edges":[]}}}`
		}
		return 200, `<html>profilePage_9</html>`
	})
	err := Scrape(context.Background(), Target{Username: "u", Platform: "instagram", DownloadPhotos: true}, Options{Session: session, OnProgress: func(int) {}})
	if err == nil {
		t.Fatal("expected error for missing timeline feed field in HTTP 200 response")
	}
}

func TestInstagramSavePostFailureReturnsError(t *testing.T) {
	cdn := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) { _, _ = w.Write([]byte("bytes")) }))
	defer cdn.Close()
	testTarget(t, "instagram")

	st, err := store.Open(":memory:")
	if err != nil {
		t.Fatal(err)
	}
	_ = st.Close()

	feed := fmt.Sprintf(`{"data":{"xdt_api__v1__feed__user_timeline_graphql_connection":{"edges":[{"node":{"pk":"101","taken_at":1782205201,"media_type":1,"caption":{"text":"hi"},"image_versions2":{"candidates":[{"url":"%s/v/101_n.jpg","width":1,"height":1}]}}}]}}}`, cdn.URL)
	session := fakeSidecar(t, func(url string) (int, string) {
		if strings.Contains(url, "graphql") {
			return 200, feed
		}
		return 200, `<html>profilePage_9</html>`
	})

	err = Scrape(context.Background(), Target{Username: "u", Platform: "instagram", SaveText: true, DownloadPhotos: true}, Options{
		Session:    session,
		Posts:      st.Posts,
		OnProgress: func(int) {},
	})
	if err == nil {
		t.Fatal("expected error when savePost fails so watermark does not advance")
	}
}

func TestIGBrowserGraphQLNavigateOnlyPageOneOrRetry(t *testing.T) {
	var navs []string
	staleOnce := true
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var req struct {
			Navigate string `json:"navigate"`
		}
		_ = json.NewDecoder(r.Body).Decode(&req)
		navs = append(navs, req.Navigate)
		if len(navs) == 2 && staleOnce {
			staleOnce = false
			_ = json.NewEncoder(w).Encode(map[string]any{"status": 200, "body": "for (;;);{}"})
			return
		}
		_ = json.NewEncoder(w).Encode(map[string]any{"status": 200, "body": `{"data":{}}`})
	}))
	defer srv.Close()

	bc := newIGBrowserClient(srv.URL)
	if _, err := bc.doGraphQL(context.Background(), "alice", "1", "", 12); err != nil {
		t.Fatalf("page 1: %v", err)
	}
	if _, err := bc.doGraphQL(context.Background(), "alice", "1", "cursor1", 12); err != nil {
		t.Fatalf("page 2: %v", err)
	}
	want := []string{
		"https://www.instagram.com/alice/",
		"",
		"https://www.instagram.com/alice/",
	}
	if strings.Join(navs, "|") != strings.Join(want, "|") {
		t.Errorf("navigates = %q, want %q", navs, want)
	}
}

func TestIGClientConcurrentAccessAndBoundedCache(t *testing.T) {
	igSharedClientMu.Lock()
	igSharedClients = map[string]*igClient{}
	igSharedClientOrder = nil
	igSharedClientMu.Unlock()

	var wg sync.WaitGroup
	for i := range maxIGClients + 6 {
		wg.Add(1)
		go func(n int) {
			defer wg.Done()
			cookie := fmt.Sprintf(".instagram.com\tTRUE\t/\tTRUE\t0\tcsrftoken\ttok%d\n.instagram.com\tTRUE\t/\tTRUE\t0\tds_user_id\t%d\n", n, n)
			c, err := getIGClient(cookie)
			if err != nil {
				t.Errorf("getIGClient(%d): %v", n, err)
				return
			}
			c.setCSRF(fmt.Sprintf("csrf-%d", n))
			c.setDocID(fmt.Sprintf("doc-%d", n), fmt.Sprintf("dtsg-%d", n))
			_ = c.tryArmDocIDRefresh()
			_, _, _, _ = c.sessionSnapshot()
			c.resetDocIDRefresh()
		}(i)
	}
	wg.Wait()

	igSharedClientMu.Lock()
	cacheLen := len(igSharedClients)
	igSharedClientMu.Unlock()
	if cacheLen > maxIGClients {
		t.Errorf("cache size = %d, exceeds bound %d", cacheLen, maxIGClients)
	}
}
