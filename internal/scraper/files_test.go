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
		// which of the two videos was saved is unknown, so the file must not keep the name of the first
		"https://video.twimg.com/a/one.mp4?tag=12": "2026-01-02_03-04-05_42_video_old.mp4",
		"77.mp4":                      "2026-01-02_03-04-05_77.mp4",
		"https://cdn/v/5_6_n.jpg?x=1": "2025-12-31_00-00-00_5_6_n.jpg",
		"7677938415496662293":         "2026-08-25_12-02-23_7677938415496662293.mp4",
		"ab_cdEFG-12":                 "2026-01-02_00-00-00_ab_cdEFG-12.mp4",
	}
	var resyncs []string
	resync := func(platform, username string) { resyncs = append(resyncs, platform+"/"+username) }
	// the second round checks that a restart changes nothing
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

// A full sync brings both videos of the tweet; the old copy then leaves the library.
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

// fakeSidecar answers like the Instagram browser sidecar; answer gets the requested page.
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
	// a video from an earlier sync must keep its caption when videos are turned off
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
		{"login page", `<!doctype html><html></html>`, ErrAuthExpired},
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
		if c.want != ErrAuthExpired && errors.Is(err, ErrAuthExpired) {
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
