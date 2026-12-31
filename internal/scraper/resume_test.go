package scraper_test

import (
	"bufio"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"math/rand/v2"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"idolhub/internal/config"
	"idolhub/internal/gallery"
	"idolhub/internal/orchestrator"
	"idolhub/internal/scraper"
	"idolhub/internal/store"
	"idolhub/internal/xscraper"
)

const (
	fakePageSize = 5
	fakeUser     = "idol"
)

// TestMain lets the test binary stand in for yt-dlp.
func TestMain(m *testing.M) {
	if server := os.Getenv("FAKE_YTDLP"); server != "" {
		os.Exit(fakeYTDLP(server, os.Args[1:]))
	}
	os.Exit(m.Run())
}

type fakePost struct {
	n     int
	at    time.Time
	media int
}

// platformWorld is a fake platform that breaks at chosen requests.
type platformWorld struct {
	t        *testing.T
	srv      *httptest.Server
	mu       sync.Mutex
	posts    []fakePost
	pinned   int
	live     bool
	requests int
	faults   map[int]string
	cancel   func()
	feeds    []string
	served   map[string]int
}

func (w *platformWorld) id(p fakePost) string {
	const twitterEpoch = 1288834974657
	return strconv.FormatInt((p.at.UnixMilli()-twitterEpoch)<<22, 10)
}

func (w *platformWorld) mediaURL(p fakePost, i int) string {
	return fmt.Sprintf("%s/cdn/m%04d_%d.jpg", w.srv.URL, p.n, i)
}

// addNew publishes n newer posts: old ones on the first call, then ones made right now.
func (w *platformWorld) addNew(n int) {
	w.mu.Lock()
	defer w.mu.Unlock()
	defer func() { w.live = true }()
	for range n {
		next := len(w.posts)
		at := time.Now().Truncate(time.Second).Add(time.Duration(next) * time.Millisecond)
		if !w.live {
			at = at.Add(time.Duration(next-100000) * time.Minute)
		}
		w.posts = append(w.posts, fakePost{n: next, at: at, media: 1 + next%3})
	}
}

// step counts a request and returns the fault planned for it.
func (w *platformWorld) step() string {
	w.mu.Lock()
	fault := w.faults[w.requests]
	delete(w.faults, w.requests)
	w.requests++
	cancel := w.cancel
	w.mu.Unlock()
	if fault == "cancel" {
		cancel()
	}
	return fault
}

// page returns one feed page: pinned old posts first, then the rest from new to old.
func (w *platformWorld) page(cursor string) (posts []fakePost, next string) {
	w.mu.Lock()
	defer w.mu.Unlock()
	w.feeds = append(w.feeds, cursor)
	from := len(w.posts)
	if cursor == "" {
		posts = append(posts, w.posts[:min(w.pinned, len(w.posts))]...)
	} else {
		from, _ = strconv.Atoi(cursor)
	}
	to := max(0, from-fakePageSize)
	for i := from - 1; i >= to; i-- {
		posts = append(posts, w.posts[i])
	}
	if to > 0 {
		next = strconv.Itoa(to)
	}
	return posts, next
}

func (w *platformWorld) ServeHTTP(rw http.ResponseWriter, r *http.Request) {
	switch {
	case r.URL.Path == "/session/status":
		_, _ = io.WriteString(rw, `{"session":"ok","ds_user_id":"1"}`)
	case r.URL.Path == "/fetch":
		w.serveInstagram(rw, r)
	case r.URL.Path == "/playlist":
		if w.step() != "" {
			http.Error(rw, "broken", http.StatusTooManyRequests)
			return
		}
		w.mu.Lock()
		defer w.mu.Unlock()
		for _, p := range slices.Backward(w.posts) {
			_, _ = fmt.Fprintf(rw, "vid%08d %s\n", p.n, p.at.UTC().Format("20060102"))
		}
	default:
		if w.step() != "" {
			http.Error(rw, "broken", http.StatusTooManyRequests)
			return
		}
		w.mu.Lock()
		w.served[r.URL.Path]++
		w.mu.Unlock()
		_, _ = io.WriteString(rw, "media "+r.URL.Path)
	}
}

func (w *platformWorld) serveInstagram(rw http.ResponseWriter, r *http.Request) {
	var req struct{ URL, Body string }
	_ = json.NewDecoder(r.Body).Decode(&req)
	answer := func(status int, body string) {
		_ = json.NewEncoder(rw).Encode(map[string]any{"status": status, "body": body})
	}
	if !strings.Contains(req.URL, "graphql") {
		answer(200, "<html>profilePage_9</html>")
		return
	}
	if w.step() != "" {
		answer(429, "")
		return
	}
	form, _ := url.ParseQuery(req.Body)
	var vars struct {
		After string `json:"after"`
	}
	_ = json.Unmarshal([]byte(form.Get("variables")), &vars)
	posts, next := w.page(vars.After)
	var edges []any
	for _, p := range posts {
		var slides []any
		for i := range p.media {
			slides = append(slides, map[string]any{"pk": fmt.Sprintf("%d9%d", 1000+p.n, i), "media_type": 1,
				"image_versions2": map[string]any{"candidates": []any{map[string]any{"url": w.mediaURL(p, i), "width": 1, "height": 1}}}})
		}
		edges = append(edges, map[string]any{"node": map[string]any{"pk": w.id(p), "taken_at": p.at.Unix(), "media_type": 8,
			"caption": map[string]any{"text": fmt.Sprint("post ", p.n)}, "carousel_media": slides}})
	}
	body, _ := json.Marshal(map[string]any{"data": map[string]any{"xdt_api__v1__feed__user_timeline_graphql_connection": map[string]any{
		"edges": edges, "page_info": map[string]any{"has_next_page": next != "", "end_cursor": next}}}})
	answer(200, string(body))
}

func (w *platformWorld) tweets(ctx context.Context, cursor string) <-chan *xscraper.TweetResult {
	ch := make(chan *xscraper.TweetResult)
	go func() {
		defer close(ch)
		send := func(r *xscraper.TweetResult) bool {
			select {
			case ch <- r:
				return true
			case <-ctx.Done():
				return false
			}
		}
		for {
			if w.step() != "" {
				send(&xscraper.TweetResult{Error: &xscraper.RateLimitError{}})
				return
			}
			posts, next := w.page(cursor)
			for i, p := range posts {
				tw := xscraper.Tweet{ID: w.id(p), Text: fmt.Sprint("post ", p.n)}
				for m := range p.media {
					tw.Photos = append(tw.Photos, w.mediaURL(p, m))
				}
				r := &xscraper.TweetResult{Tweet: tw}
				if i == len(posts)-1 {
					r.Next = next
				}
				if !send(r) {
					return
				}
			}
			if cursor = next; cursor == "" {
				return
			}
		}
	}()
	return ch
}

// fakeYTDLP mimics the parts of yt-dlp that a sync relies on: the archive, the post log and the output folder.
func fakeYTDLP(server string, args []string) int {
	value := func(flag string) string {
		for i, a := range args {
			if a == flag && i+1 < len(args) {
				return args[i+1]
			}
			if v, ok := strings.CutPrefix(a, flag+"="); ok {
				return v
			}
		}
		return ""
	}
	get := func(path string) ([]byte, bool) {
		resp, err := http.Get(server + path)
		if err != nil {
			return nil, false
		}
		defer func() { _ = resp.Body.Close() }()
		b, err := io.ReadAll(resp.Body)
		return b, err == nil && resp.StatusCode == 200
	}
	postLog := ""
	if i := slices.Index(args, "--print-to-file"); i >= 0 {
		postLog = args[i+2]
	}
	appendTo := func(path, line string) {
		f, err := os.OpenFile(path, os.O_APPEND|os.O_CREATE|os.O_WRONLY, 0o644)
		if err != nil {
			panic(err)
		}
		defer func() { _ = f.Close() }()
		_, _ = f.WriteString(line + "\n")
	}
	list, ok := get("/playlist")
	if !ok {
		fmt.Fprintln(os.Stderr, "ERROR: playlist failed")
		return 1
	}
	archive, _ := os.ReadFile(value("--download-archive"))
	code := 0
	lines := bufio.NewScanner(strings.NewReader(string(list)))
	for lines.Scan() {
		id, date, _ := strings.Cut(lines.Text(), " ")
		if strings.Contains(string(archive), id) {
			continue
		}
		if postLog != "" {
			appendTo(postLog, fmt.Sprintf(`{"id": %q, "title": "post %s", "upload_date": %q}`, id, id, date))
		}
		body, ok := get("/cdn/" + id)
		if !ok {
			fmt.Fprintln(os.Stderr, "ERROR: download failed")
			code = 1
			continue
		}
		day, _ := time.Parse("20060102", date)
		if err := os.WriteFile(filepath.Join(value("--paths"), day.Format("2006-01-02")+"_00-00-00_"+id+".mp4"), body, 0o644); err != nil {
			panic(err)
		}
		appendTo(value("--download-archive"), "youtube "+id)
	}
	return code
}

type syncRig struct {
	t        *testing.T
	w        *platformWorld
	platform string
	st       *store.Store
	orch     *orchestrator.Orchestrator
}

func newSyncRig(t *testing.T, platform string, w *platformWorld) *syncRig {
	t.Helper()
	t.Chdir(t.TempDir())
	w.t, w.served = t, map[string]int{}
	w.srv = httptest.NewServer(w)
	t.Cleanup(w.srv.Close)
	scraper.UseFakeTwitter(t, w.tweets)

	bin := t.TempDir()
	self, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	script := fmt.Sprintf("#!/bin/sh\nFAKE_YTDLP=%s exec %s \"$@\"\n", w.srv.URL, self)
	if err := os.WriteFile(filepath.Join(bin, "yt-dlp"), []byte(script), 0o755); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PATH", bin)
	scraper.EnsureYTDLP(context.Background())

	st, err := store.Open(filepath.Join(t.TempDir(), "test.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = st.Close() })
	if err := config.LoadConfig(st); err != nil {
		t.Fatal(err)
	}
	if _, _, err := config.UpdateSettings(st, func(s *config.Settings) error {
		s.InstagramSidecarURL, s.TwitterCookies = w.srv.URL, "fake"
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	if _, err := config.UpdateAccounts(st, func([]config.Account) ([]config.Account, error) {
		return []config.Account{{Account: store.Account{Platform: platform, Username: fakeUser, SaveText: true}}}, nil
	}); err != nil {
		t.Fatal(err)
	}
	r := &syncRig{t: t, w: w, platform: platform, st: st}
	r.start()
	t.Cleanup(r.stop)
	return r
}

func (r *syncRig) start() {
	if err := config.LoadConfig(r.st); err != nil {
		r.t.Fatal(err)
	}
	r.orch = orchestrator.New(gallery.NewIndex(r.st.Posts), r.st, scraper.Scrape)
	r.w.mu.Lock()
	r.w.cancel = func() { r.orch.CancelScrape(r.platform, fakeUser) }
	r.w.mu.Unlock()
	r.orch.Open()
}

func (r *syncRig) stop() {
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	r.orch.Shutdown(ctx)
}

func (r *syncRig) sync(full bool) (status string) {
	r.t.Helper()
	if got := r.orch.StartScrape(r.platform, fakeUser, full); got != orchestrator.Accepted {
		r.t.Fatalf("sync not accepted: %s", got)
	}
	deadline := time.Now().Add(30 * time.Second)
	for r.orch.IsActive(r.platform, fakeUser) {
		if time.Now().After(deadline) {
			r.t.Fatal("the sync hangs")
		}
		time.Sleep(time.Millisecond)
	}
	return r.orch.GetAllProgress(config.GetConfig().Accounts)[0].Status
}

// check compares the saved posts and files with everything the platform ever published.
func (r *syncRig) check() error {
	r.t.Helper()
	saved, err := r.st.Posts.ListByAccount(context.Background(), r.platform, fakeUser, 100000)
	if err != nil {
		r.t.Fatal(err)
	}
	ids := map[string]store.Post{}
	for _, p := range saved {
		ids[p.ExternalID] = p
	}
	wantFiles := 0
	for _, p := range r.w.posts {
		id, media := r.w.id(p), p.media
		if r.platform == "youtube" {
			id, media = fmt.Sprintf("vid%08d", p.n), 1
		}
		wantFiles += media
		post, ok := ids[id]
		if !ok {
			return fmt.Errorf("post %d is missing", p.n)
		}
		if len(post.Media) != media {
			return fmt.Errorf("post %d has %d media, want %d", p.n, len(post.Media), media)
		}
		for _, m := range post.Media {
			if _, err := os.Stat(filepath.Join("downloads", r.platform, fakeUser, m.File)); err != nil || m.File == "" {
				return fmt.Errorf("post %d: file %q is missing", p.n, m.File)
			}
		}
	}
	files, _ := filepath.Glob(filepath.Join("downloads", r.platform, fakeUser, "[0-9]*"))
	if len(saved) != len(r.w.posts) || len(files) != wantFiles {
		return fmt.Errorf("%d posts and %d files, want %d and %d", len(saved), len(files), len(r.w.posts), wantFiles)
	}
	return nil
}

// Any mix of rate limits, failed downloads, cancels and restarts must end with the same library as a clean sync.
func TestInterruptedSyncLosesNothing(t *testing.T) {
	trials := 40
	if testing.Short() {
		trials = 5
	}
	for _, platform := range []string{"instagram", "twitter", "youtube"} {
		t.Run(platform, func(t *testing.T) {
			for seed := range trials {
				t.Run(strconv.Itoa(seed), func(t *testing.T) {
					rng := rand.New(rand.NewPCG(uint64(seed), 1))
					w := &platformWorld{pinned: rng.IntN(4), faults: map[int]string{}}
					for range rng.IntN(5) {
						w.faults[rng.IntN(60)] = []string{"429", "cancel"}[rng.IntN(2)]
					}
					r := newSyncRig(t, platform, w)
					w.addNew(5 + rng.IntN(35))
					for round := range 12 {
						full := round == 0 && rng.IntN(2) == 0
						done := r.sync(full) == "completed"
						w.mu.Lock()
						left := len(w.faults)
						w.mu.Unlock()
						if done && (left == 0 || round > 8) {
							break
						}
						if rng.IntN(3) == 0 {
							r.stop()
							r.start()
						}
						w.addNew(rng.IntN(8))
					}
					w.mu.Lock()
					clear(w.faults)
					w.mu.Unlock()
					for range 5 {
						if r.sync(false) == "completed" {
							break
						}
					}
					if err := r.check(); err != nil {
						t.Error(err)
					}
				})
			}
		})
	}
}

func TestResumeSkipsFinishedPages(t *testing.T) {
	for _, platform := range []string{"instagram", "twitter"} {
		for _, stop := range []string{"429", "cancel"} {
			t.Run(platform+" "+stop, func(t *testing.T) {
				w := &platformWorld{faults: map[int]string{}}
				r := newSyncRig(t, platform, w)
				w.addNew(40)
				if s := r.sync(false); s != "completed" {
					t.Fatalf("first sync is %s", s)
				}
				for _, name := range []string{"m0001_0.jpg"} {
					matches, _ := filepath.Glob(filepath.Join("downloads", platform, fakeUser, "*"+name))
					for _, m := range matches {
						_ = os.Remove(m)
					}
				}
				w.mu.Lock()
				w.feeds = nil
				w.faults[w.requests+5] = stop
				w.mu.Unlock()
				if s := r.sync(true); s == "completed" {
					t.Fatal("the full sync did not stop at the fault")
				}
				r.stop()
				r.start()
				w.addNew(2)
				w.mu.Lock()
				w.feeds = nil
				w.mu.Unlock()
				if s := r.sync(false); s != "completed" {
					t.Fatalf("resumed sync is %s", s)
				}
				// the top for new posts, then only the pages from the stop on
				if len(w.feeds) > 6 || slices.Contains(w.feeds, "25") || slices.Contains(w.feeds, "30") || w.feeds[len(w.feeds)-1] != "5" {
					t.Errorf("pages read = %q, the finished ones must not repeat", w.feeds)
				}
				if err := r.check(); err != nil {
					t.Error(err)
				}
			})
		}
	}
}
