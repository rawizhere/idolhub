package xscraper

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	fhttp "github.com/bogdanfinn/fhttp"
)

func export(token string) string {
	return ".x.com\tTRUE\t/\tTRUE\t2147483647\tauth_token\t" + token + "\n"
}

func testScraper(t *testing.T) *Scraper {
	t.Helper()
	s, err := newScraper(export("TOK"))
	if err != nil {
		t.Fatal(err)
	}
	return s
}

func TestConcurrentRefreshHarvestsOnce(t *testing.T) {
	s := testScraper(t)
	var harvests atomic.Int32
	s.harvest = func(context.Context) (map[string]string, error) {
		harvests.Add(1)
		time.Sleep(10 * time.Millisecond)
		return map[string]string{opUserTweets: "fresh"}, nil
	}
	rejected := s.queryID(opUserTweets)
	var wg sync.WaitGroup
	for range 20 {
		wg.Go(func() {
			if ok, err := s.refreshQueryIDs(context.Background(), opUserTweets, rejected); !ok || err != nil {
				t.Errorf("refresh = %v, %v", ok, err)
			}
		})
		wg.Go(func() {
			for range 1000 {
				_ = s.queryID(opUserTweets)
				_ = s.queryID(opUserByScreenName)
			}
		})
	}
	wg.Wait()
	if n := harvests.Load(); n != 1 {
		t.Errorf("harvests = %d, want 1", n)
	}
	if s.queryID(opUserTweets) != "fresh" || s.queryID(opUserByScreenName) != defaultQueryIDs[opUserByScreenName] {
		t.Errorf("queryIDs = %v", *s.queryIDs.Load())
	}
	if defaultQueryIDs[opUserTweets] == "fresh" {
		t.Error("the refresh changed the built-in table")
	}
	if ok, err := s.refreshQueryIDs(context.Background(), opUserTweets, "fresh"); ok || err != nil || harvests.Load() != 1 {
		t.Errorf("second refresh within the TTL = %v, %v", ok, err)
	}
}

func TestSharedScrapers(t *testing.T) {
	c := scraperCache{entries: map[string]*sharedScraper{}}
	get := func(token string) *Scraper {
		t.Helper()
		s, err := c.get(export(token))
		if err != nil {
			t.Fatal(err)
		}
		return s
	}
	a, b := get("a"), get("b")
	if a == b || get("a") != a || get("b") != b {
		t.Fatal("alternating exports must each keep their scraper")
	}
	for i := range maxShared {
		get(fmt.Sprint("filler", i))
		if get("a") != a {
			t.Fatal("a scraper in use was evicted")
		}
	}
	if len(c.entries) != maxShared {
		t.Errorf("entries = %d, want %d", len(c.entries), maxShared)
	}
}

func TestResponseStatuses(t *testing.T) {
	var status int
	var body string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Retry-After", "7")
		w.WriteHeader(status)
		_, _ = w.Write([]byte(body))
	}))
	defer srv.Close()
	s := testScraper(t)

	for _, tc := range []struct {
		name       string
		status     int
		body       string
		auth, rate bool
	}{
		{"401", 401, "", true, false},
		{"403 bad token", 403, `{"errors":[{"code":89,"message":"Invalid or expired token"}]}`, true, false},
		{"403 csrf", 403, `{"errors":[{"code":353,"message":"csrf"}]}`, true, false},
		{"403 rate limit", 403, `{"errors":[{"code":88,"message":"slow down"}]}`, false, true},
		{"403 protected", 403, `{"errors":[{"code":179,"message":"Not authorized"}]}`, false, false},
		{"403 waf", 403, "<html>" + strings.Repeat("x", 10000), false, false},
		{"403 empty", 403, "", false, false},
		{"429 empty", 429, "", false, true},
		{"500", 500, strings.Repeat("ы", 10000), false, false},
		{"200 empty", 200, "", false, false},
	} {
		status, body = tc.status, tc.body
		_, err := s.client.do(context.Background(), srv.URL, fhttp.Header{})
		if err == nil {
			t.Errorf("%s: no error", tc.name)
			continue
		}
		var rle *RateLimitError
		if errors.Is(err, ErrAuthExpired) != tc.auth || errors.As(err, &rle) != tc.rate {
			t.Errorf("%s: err = %v", tc.name, err)
		}
		if tc.status == 429 && rle != nil && rle.RetryAfter != 7*time.Second {
			t.Errorf("%s: retry after = %v", tc.name, rle.RetryAfter)
		}
		if len(err.Error()) > maxErrorText+100 {
			t.Errorf("%s: error is %d bytes long", tc.name, len(err.Error()))
		}
	}
	status, body = 200, "ok"
	if got, err := s.client.do(context.Background(), srv.URL, fhttp.Header{}); err != nil || string(got) != "ok" {
		t.Errorf("200 = %q, %v", got, err)
	}
	body = strings.Repeat("x", maxBodyBytes+1)
	if _, err := s.client.do(context.Background(), srv.URL, fhttp.Header{}); err == nil {
		t.Error("oversized body accepted")
	}
}

func TestSleepStopsOnCancel(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	start := time.Now()
	if err := sleep(ctx, time.Minute); !errors.Is(err, context.Canceled) || time.Since(start) > time.Second {
		t.Errorf("sleep = %v after %v", err, time.Since(start))
	}
}

// The reader is gone after a cancel, so the sender must finish on its own.
func TestSendGivesUpOnCancel(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan bool)
	go func() { done <- send(ctx, make(chan *TweetResult), &TweetResult{}) }()
	cancel()
	select {
	case ok := <-done:
		if ok {
			t.Error("send reported a delivery without a reader")
		}
	case <-time.After(5 * time.Second):
		t.Fatal("send is still blocked after the cancel")
	}
}

func TestTimelineClosesAfterCancel(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	ch := testScraper(t).GetTweets(ctx, "idol", "", 10)
	timeout := time.After(5 * time.Second)
	for {
		select {
		case _, open := <-ch:
			if !open {
				return
			}
		case <-timeout:
			t.Fatal("the channel stayed open after the cancel")
		}
	}
}

func TestTimelinePages(t *testing.T) {
	tweets := func(ids ...string) (out []*Tweet) {
		for _, id := range ids {
			out = append(out, &Tweet{ID: id})
		}
		return out
	}
	pages := map[string]struct {
		tweets []*Tweet
		next   string
	}{
		"":  {tweets("5", "4"), "a"},
		"a": {nil, "b"},
		"b": {tweets("3"), "c"},
		"c": {nil, "d"},
		"d": {nil, "e"},
		"e": {nil, "f"},
		"f": {nil, "g"},
		"g": {nil, "h"},
		"h": {tweets("never read"), ""},
	}
	read := func(cursor string, max int) (got []string) {
		vars := map[string]any{}
		if cursor != "" {
			vars["cursor"] = cursor
		}
		ch := make(chan *TweetResult, 10)
		readPages(t.Context(), ch, vars, max, func() ([]*Tweet, string, error) {
			cursor, _ := vars["cursor"].(string)
			return pages[cursor].tweets, pages[cursor].next, nil
		})
		close(ch)
		for r := range ch {
			got = append(got, r.ID+">"+r.Next)
		}
		return got
	}
	for _, c := range []struct {
		cursor string
		max    int
		want   []string
	}{
		{"", 10, []string{"5>", "4>a", "3>c"}},
		{"a", 10, []string{"3>c"}},
		{"", 1, []string{"5>", "4>a"}},
	} {
		if got := read(c.cursor, c.max); !slices.Equal(got, c.want) {
			t.Errorf("from %q, max %d: %v, want %v", c.cursor, c.max, got, c.want)
		}
	}
}
