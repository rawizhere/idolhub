package scraper

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"golang.org/x/time/rate"

	"idolhub/internal/library"
	"idolhub/internal/store"
)

func fakeVideo(v videoInfo) string {
	type m = map[string]any
	streams := []m{{"codec_type": "video", "codec_name": v.Codec, "width": v.Width, "height": v.Height, "avg_frame_rate": "30/1",
		"bit_rate": fmt.Sprint(v.Bitrate), "tags": m{"encoder": v.Encoder}}}
	if v.Audio {
		streams = append(streams, m{"codec_type": "audio", "codec_name": "aac"})
	}
	b, _ := json.Marshal(m{"streams": streams, "format": m{"duration": fmt.Sprint(v.Duration)}})
	return "video\n" + string(b)
}

var (
	oldCopy  = videoInfo{Codec: "h264", Encoder: "Lavc62 libx264", Width: 720, Height: 1280, Bitrate: 3e6, Duration: 10, Audio: true}
	original = videoInfo{Codec: "hevc", Width: 1080, Height: 1920, Bitrate: 2e6, Duration: 10, Audio: true}
)

type fakeTikwm struct {
	mu        sync.Mutex
	videos    map[string]string
	submitted []string
	remaining string
	polls     map[string]int
	clients   map[string]bool
	srv       *httptest.Server
}

func newFakeTikwm(t *testing.T, videos map[string]string) *fakeTikwm {
	t.Helper()
	f := &fakeTikwm{videos: videos, remaining: "9000", polls: map[string]int{}, clients: map[string]bool{}}
	f.srv = httptest.NewTLSServer(f)
	transport, base, limit, pause := http.DefaultTransport, tikwmURL, tikwmLimiter.Limit(), tikwmPause
	http.DefaultTransport, tikwmURL, tikwmPause = f.srv.Client().Transport, f.srv.URL, 0
	tikwmLimiter.SetLimit(rate.Inf)
	t.Cleanup(func() {
		http.DefaultTransport, tikwmURL, tikwmPause = transport, base, pause
		tikwmLimiter.SetLimit(limit)
		f.srv.Close()
	})
	return f
}

func (f *fakeTikwm) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.clients[r.RemoteAddr] = true
	answer := func(v any) { _ = json.NewEncoder(w).Encode(v) }
	type m = map[string]any
	switch r.URL.Path {
	case "/api/video/task/submit":
		link := r.PostFormValue("url")
		if r.Method != http.MethodPost || r.PostFormValue("web") != "1" || r.Header.Get("Cookie") != "" {
			http.Error(w, "bad request", http.StatusBadRequest)
			return
		}
		f.submitted = append(f.submitted, link)
		w.Header().Set("X-Limit-Request-Remaining", f.remaining)
		id := link[strings.LastIndex(link, "/")+1:]
		switch _, ok := f.videos[id]; {
		case f.remaining == "0":
			answer(m{"code": -1, "msg": "Free Api Limit"})
		case !ok:
			answer(m{"code": -1, "msg": "Url parsing is failed! Please check url."})
		default:
			answer(m{"code": 0, "msg": "success", "data": m{"task_id": id}})
		}
	case "/api/video/task/result":
		id := r.URL.Query().Get("task_id")
		f.polls[id]++
		if f.polls[id]%2 == 1 {
			answer(m{"code": 0, "data": m{"status": 1}})
			return
		}
		answer(m{"code": 0, "data": m{"status": 2, "detail": m{"play_url": f.srv.URL + "/cdn/" + id, "size": len(f.videos[id]), "duration": 10}}})
	default:
		_, _ = w.Write([]byte(f.videos[filepath.Base(r.URL.Path)]))
	}
}

func useFakeTools(t *testing.T, ytdlpScript string) {
	t.Helper()
	bin := t.TempDir()
	last := "for last; do :; done\n"
	tools := map[string]string{"ffprobe": last + `tail -n 1 "$last"`, "ffmpeg": last + `case "$*" in
*ssim*) s=0.98
	for f; do if [ -f "$f" ]; then
		grep -q damaged "$f" && exit 1
		grep -q another-clip "$f" && s=0.21
	fi; done
	echo "n:1 Y:$s All:$s (9.1)";;
*) echo fresh > "$last";;
esac`, "yt-dlp": ytdlpScript}
	for name, script := range tools {
		if err := os.WriteFile(filepath.Join(bin, name), []byte("#!/bin/sh\n"+script+"\n"), 0o755); err != nil {
			t.Fatal(err)
		}
	}
	t.Setenv("PATH", bin+":/usr/bin:/bin")
}

func openTestStore(t *testing.T) *store.Store {
	t.Helper()
	st, err := store.Open(filepath.Join(t.TempDir(), "test.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = st.Close() })
	return st
}

func testID(n int) string { return fmt.Sprintf("76779384154966%05d", n) }

func write(t *testing.T, path, content string) {
	t.Helper()
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, []byte(content), 0o644); err != nil {
		t.Fatal(err)
	}
}

func read(t *testing.T, path string) string {
	t.Helper()
	b, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	return string(b)
}

func runNow(_, _ string, fn func() error) error { return fn() }

func TestMigrateTikTokOriginals(t *testing.T) {
	t.Chdir(t.TempDir())
	useFakeTools(t, "exit 1")
	with := func(v videoInfo, change func(*videoInfo)) string {
		change(&v)
		return fakeVideo(v)
	}
	silent := with(original, func(v *videoInfo) { v.Audio = false })
	cases := []struct {
		name, old, offered string
		state              store.OriginalState
		replaced           bool
	}{
		{"more pixels", fakeVideo(oldCopy), fakeVideo(original), store.OriginalSaved, true},
		{"our own re-encode", with(oldCopy, func(v *videoInfo) { v.Width, v.Height, v.Bitrate = 1080, 1920, 9e6 }), fakeVideo(original), store.OriginalSaved, true},
		{"fewer pixels", with(oldCopy, func(v *videoInfo) { v.Width, v.Height = 2160, 3840 }), fakeVideo(original), store.OriginalNotBetter, false},
		{"already the original", fakeVideo(original), fakeVideo(original), store.OriginalNotBetter, false},
		{"another clip", fakeVideo(oldCopy), with(original, func(v *videoInfo) { v.Encoder = "another-clip" }), store.OriginalFailed, false},
		{"damaged", fakeVideo(oldCopy), with(original, func(v *videoInfo) { v.Encoder = "damaged" }), store.OriginalFailed, false},
		{"upscaled mush", fakeVideo(oldCopy), with(original, func(v *videoInfo) { v.Bitrate = 1e5 }), store.OriginalNotBetter, false},
		{"sound lost", fakeVideo(oldCopy), silent, store.OriginalFailed, false},
		{"silent on both sides", with(oldCopy, func(v *videoInfo) { v.Audio = false }), silent, store.OriginalSaved, true},
		{"cut short", fakeVideo(oldCopy), with(original, func(v *videoInfo) { v.Duration = 9 }), store.OriginalFailed, false},
		{"another shape", fakeVideo(oldCopy), with(original, func(v *videoInfo) { v.Width = 1920 }), store.OriginalFailed, false},
		{"unreadable", fakeVideo(oldCopy), "video\n{}", store.OriginalFailed, false},
		{"gone", fakeVideo(oldCopy), "", store.OriginalFailed, false},
	}
	offered := map[string]string{}
	path := func(i int) string {
		return filepath.Join("downloads", "tiktok", "u", ttCanonicalName(testID(i), "mp4"))
	}
	thumb := func(i int) string {
		return filepath.Join("downloads", "tiktok", "u", "thumbnails", ttCanonicalName(testID(i), "jpg"))
	}
	for i, c := range cases {
		write(t, path(i), c.old)
		write(t, thumb(i), "stale")
		if c.offered != "" {
			offered[testID(i)] = c.offered
		}
	}
	names := dirNames(t, filepath.Dir(path(0)))
	tikwm := newFakeTikwm(t, offered)
	st := openTestStore(t)
	refreshed := 0
	migrate := func() {
		MigrateTikTokOriginals(t.Context(), st.Originals, "", runNow, func(platform, username string) {
			if platform != "tiktok" || username != "u" {
				t.Errorf("refreshed %s/%s", platform, username)
			}
			refreshed++
		})
	}
	migrate()
	for i, c := range cases {
		want, wantThumb := c.old, "stale"
		if c.replaced {
			want, wantThumb = c.offered, "fresh\n"
		}
		if read(t, path(i)) != want {
			t.Errorf("%s: wrong file content", c.name)
		}
		if got := read(t, thumb(i)); got != wantThumb {
			t.Errorf("%s: preview = %q, want %q", c.name, got, wantThumb)
		}
		if got, err := st.Originals.Get(t.Context(), testID(i)); err != nil || got.State != c.state {
			t.Errorf("%s: state = %q, %v, want %q", c.name, got.State, err, c.state)
		}
	}
	if got := dirNames(t, filepath.Dir(path(0))); !slices.Equal(got, names) {
		t.Errorf("files = %v, want %v", got, names)
	}
	if left, _ := filepath.Glob("downloads/tiktok/u/.idolhub-original-*"); len(left) > 0 {
		t.Errorf("temporary folders left: %v", left)
	}
	if refreshed != 1 {
		t.Errorf("the gallery was refreshed %d times", refreshed)
	}
	if want := "https://www.tiktok.com/@u/video/" + testID(0); tikwm.submitted[0] != want {
		t.Errorf("submitted %q, want %q", tikwm.submitted[0], want)
	}

	failed := 0
	for _, c := range cases {
		if c.state == store.OriginalFailed {
			failed++
		}
	}
	for start, want := range []int{failed, failed, 0} {
		tikwm.submitted = nil
		migrate()
		if len(tikwm.submitted) != want {
			t.Errorf("restart %d submitted %d videos, want %d", start+1, len(tikwm.submitted), want)
		}
	}
}

func TestMigrateTikTokOriginalsStops(t *testing.T) {
	for _, c := range []struct {
		name, remaining string
		offered         bool
		submitted       int
	}{
		{"before the reserve is used", "499", true, 1},
		{"at the limit", "0", true, 1},
		{"when nothing works", "9000", false, tikwmGiveUp},
	} {
		t.Run(c.name, func(t *testing.T) {
			t.Chdir(t.TempDir())
			useFakeTools(t, "exit 1")
			offered := map[string]string{}
			for i := range 15 {
				write(t, filepath.Join("downloads", "tiktok", "u", ttCanonicalName(testID(i), "mp4")), fakeVideo(oldCopy))
				if c.offered {
					offered[testID(i)] = fakeVideo(original)
				}
			}
			tikwm := newFakeTikwm(t, offered)
			tikwm.remaining = c.remaining
			st := openTestStore(t)
			MigrateTikTokOriginals(t.Context(), st.Originals, "", runNow, func(string, string) {})
			if len(tikwm.submitted) != c.submitted {
				t.Errorf("submitted %d videos, want %d", len(tikwm.submitted), c.submitted)
			}
		})
	}
}

func TestMigrateTikTokOriginalsKeepsAChangedFile(t *testing.T) {
	t.Chdir(t.TempDir())
	useFakeTools(t, "exit 1")
	path := filepath.Join("downloads", "tiktok", "u", ttCanonicalName(testID(1), "mp4"))
	write(t, path, fakeVideo(oldCopy))
	newFakeTikwm(t, map[string]string{testID(1): fakeVideo(original)})
	st := openTestStore(t)
	MigrateTikTokOriginals(t.Context(), st.Originals, "", func(_, _ string, fn func() error) error {
		write(t, path, "from a sync")
		return fn()
	}, func(string, string) {})
	if got := read(t, path); got != "from a sync" {
		t.Errorf("file = %q", got)
	}
	if got, _ := st.Originals.Get(t.Context(), testID(1)); got.State != store.OriginalPending {
		t.Errorf("state = %q, want another try at the next start", got.State)
	}
}

func TestMigrateTikTokOriginalsFinishesAfterACrash(t *testing.T) {
	t.Chdir(t.TempDir())
	useFakeTools(t, "exit 1")
	files := filepath.Join("downloads", "tiktok", "u")
	before, after := filepath.Join(files, ttCanonicalName(testID(1), "mp4")), filepath.Join(files, ttCanonicalName(testID(2), "mp4"))
	write(t, before, fakeVideo(oldCopy))
	write(t, after, fakeVideo(original))
	preview := filepath.Join(files, "thumbnails", ttCanonicalName(testID(2), "jpg"))
	write(t, preview, "stale")
	newFakeTikwm(t, map[string]string{testID(1): fakeVideo(original), testID(2): fakeVideo(original)})
	st := openTestStore(t)
	for n := 1; n <= 2; n++ {
		if err := st.Originals.Set(t.Context(), testID(n), store.OriginalPending); err != nil {
			t.Fatal(err)
		}
	}
	MigrateTikTokOriginals(t.Context(), st.Originals, "", runNow, func(string, string) {})
	if read(t, before) != fakeVideo(original) || read(t, after) != fakeVideo(original) {
		t.Error("an interrupted replacement was not finished")
	}
	if got := read(t, preview); got != "fresh\n" {
		t.Errorf("preview = %q", got)
	}
	for n := 1; n <= 2; n++ {
		if got, _ := st.Originals.Get(t.Context(), testID(n)); got.State != store.OriginalSaved {
			t.Errorf("state %d = %q", n, got.State)
		}
	}
}

func TestParseProbeReadsStreamDurations(t *testing.T) {
	v, err := parseProbe([]byte(`{"streams": [
		{"codec_type": "video", "codec_name": "hevc", "width": 720, "height": 1280, "duration": "1.0"},
		{"codec_type": "audio", "duration": "10.0"}], "format": {"duration": "10.0"}}`))
	if err != nil || v.Duration != 1 || v.AudioDuration != 10 {
		t.Errorf("video = %+v, %v", v, err)
	}
}

func TestTikTokSyncPrefersOriginals(t *testing.T) {
	t.Chdir(t.TempDir())
	useFakeTools(t, `
case " $* " in *" --simulate "*)
	log=; prev=; for a; do case "$prev" in video:%\(.*) log=downloads/tiktok/u/$a;; esac; prev=$a; done
	mkdir -p "$(dirname "$log")"
	for id in `+strings.Join([]string{testID(1), testID(2), testID(3)}, " ")+`; do
		echo $id
		echo "{\"id\": \"$id\", \"title\": \"post $id\", \"upload_date\": \"20260825\"}" >> "$log"
	done
	exit 0;;
esac
for a; do case "$a" in https://*) echo "$a" >> urls.txt; printf 'video\n%s' '`+strings.TrimPrefix(fakeVideo(videoInfo{Codec: "h264", Width: 720, Height: 1280, Duration: 10, Audio: true}), "video\n")+`' > "downloads/tiktok/u/2026-08-25_00-00-00_${a##*/}.mp4";; esac; done`)
	EnsureYTDLP(t.Context())
	silent := original
	silent.Audio = false
	newFakeTikwm(t, map[string]string{testID(1): fakeVideo(original), testID(3): fakeVideo(silent)})
	st := openTestStore(t)
	err := scrapeYTDLP(t.Context(), Target{Platform: "tiktok", Username: "u", SaveText: true}, Options{
		OnProgress: func(int) {}, Posts: st.Posts, Originals: st.Originals, Session: Session{Cookies: "secret"},
	})
	if err != nil {
		t.Fatal(err)
	}
	if got, want := read(t, "urls.txt"), tiktokVideoURL("u", testID(2))+"\n"+tiktokVideoURL("u", testID(3))+"\n"; got != want {
		t.Errorf("yt-dlp downloaded %q, want %q", got, want)
	}
	if got := read(t, filepath.Join("downloads", "tiktok", "u", ttCanonicalName(testID(1), "mp4"))); got != fakeVideo(original) {
		t.Errorf("the original was changed: %q", got)
	}
	posts, err := st.Posts.ListByAccount(t.Context(), "tiktok", "u", 10)
	if err != nil || len(posts) != 3 {
		t.Fatalf("posts = %v, %v", posts, err)
	}
	for _, p := range posts {
		if want := ttCanonicalName(p.ExternalID, "mp4"); p.Media[0].File != want {
			t.Errorf("post %s has file %q, want %q", p.ExternalID, p.Media[0].File, want)
		}
	}
	archive := read(t, filepath.Join("downloads", "tiktok", ".u.archive.txt"))
	for n := 1; n <= 3; n++ {
		if !strings.Contains(archive, "tiktok "+testID(n)+"\n") {
			t.Errorf("video %d is not in the archive", n)
		}
	}
	if got, _ := st.Originals.Get(t.Context(), testID(1)); got.State != store.OriginalSaved {
		t.Errorf("state = %q", got.State)
	}
	if got, _ := st.Originals.Get(t.Context(), testID(2)); got != (store.Original{State: store.OriginalFailed, Attempts: 1}) {
		t.Errorf("state after the fallback = %+v", got)
	}
}

func TestTikTokSyncRetriesMissingOriginals(t *testing.T) {
	t.Chdir(t.TempDir())
	useFakeTools(t, "exit 0")
	EnsureYTDLP(t.Context())
	write(t, filepath.Join("downloads", ".idolhub"), "")
	path := func(n int) string {
		return filepath.Join("downloads", "tiktok", "u", ttCanonicalName(testID(n), "mp4"))
	}
	for n := 1; n <= 3; n++ {
		write(t, path(n), fakeVideo(oldCopy))
	}
	st := openTestStore(t)
	for n := 1; n <= 2; n++ {
		if err := st.Originals.Set(t.Context(), testID(n), store.OriginalFailed); err != nil {
			t.Fatal(err)
		}
	}
	tikwm := newFakeTikwm(t, map[string]string{testID(1): fakeVideo(original), testID(3): fakeVideo(original)})
	for range originalAttempts + 1 {
		if err := scrapeYTDLP(t.Context(), Target{Platform: "tiktok", Username: "u"}, Options{OnProgress: func(int) {}, Posts: st.Posts, Originals: st.Originals}); err != nil {
			t.Fatal(err)
		}
	}
	if got := read(t, path(1)); got != fakeVideo(original) {
		t.Errorf("the missing original was not fetched: %q", got)
	}
	for n := 2; n <= 3; n++ {
		if got := read(t, path(n)); got != fakeVideo(oldCopy) {
			t.Errorf("video %d was changed: %q", n, got)
		}
	}
	if got, want := len(tikwm.submitted), originalAttempts; got != want {
		t.Errorf("submitted %d lookups, want %d: %v", got, want, tikwm.submitted)
	}
}

func TestVideoCodecMigrationKeepsOriginals(t *testing.T) {
	t.Chdir(t.TempDir())
	useFakeTools(t, "exit 1")
	hevc := "video\ncodec_name=hevc"
	paths := make([]string, 2)
	for i := range paths {
		paths[i] = filepath.Join("downloads", "tiktok", "u", ttCanonicalName(testID(i), "mp4"))
		write(t, paths[i], hevc)
	}
	st := openTestStore(t)
	if err := st.Originals.Set(t.Context(), testID(0), store.OriginalSaved); err != nil {
		t.Fatal(err)
	}
	MigrateVideoCodecs(t.Context(), st.Originals, "", runNow)
	if got := read(t, paths[0]); got != hevc {
		t.Error("the original was transcoded")
	}
	if got := read(t, paths[1]); got == hevc {
		t.Error("the other video was not transcoded")
	}
}

func TestTikwmOpensAConnectionPerRequest(t *testing.T) {
	f := newFakeTikwm(t, map[string]string{testID(1): "video"})
	if _, err := newTikwm().find(t.Context(), "u", testID(1)); err != nil {
		t.Fatal(err)
	}
	// one submit and two polls
	if got := len(f.clients); got != 3 {
		t.Errorf("opened %d connections, want 3", got)
	}
}

func TestTikwmCancelled(t *testing.T) {
	newFakeTikwm(t, nil)
	ctx, cancel := context.WithTimeout(t.Context(), time.Millisecond)
	defer cancel()
	<-ctx.Done()
	if _, err := newTikwm().find(ctx, "u", testID(1)); err == nil || errors.Is(err, errOriginalMissing) {
		t.Errorf("err = %v, a cancelled lookup must not count as a missing original", err)
	}
}

func TestBetterVideo(t *testing.T) {
	plain := videoInfo{Codec: "h264", Width: 1080, Height: 1920, FPS: 30, Bitrate: 3e6}
	for name, c := range map[string]struct {
		change func(*videoInfo)
		want   bool
	}{
		"same":              {func(*videoInfo) {}, false},
		"higher bitrate":    {func(v *videoInfo) { v.Bitrate = 4e6 }, true},
		"efficient codec":   {func(v *videoInfo) { v.Codec, v.Bitrate = "hevc", 2.5e6 }, true},
		"low HEVC bitrate":  {func(v *videoInfo) { v.Codec, v.Bitrate = "hevc", 1e6 }, false},
		"4K, half the rate": {func(v *videoInfo) { v.Width, v.Height, v.FPS = 2160, 3840, 15 }, false},
		"re-encoded copy":   {func(v *videoInfo) { v.Encoder, v.Bitrate = "Lavc62 libx264", 9e6 }, false},
	} {
		candidate := plain
		c.change(&candidate)
		if got := betterVideo(plain, candidate); got != c.want {
			t.Errorf("%s: better = %v, want %v", name, got, c.want)
		}
	}
}

func TestLibraryAddKeepsAnExistingFile(t *testing.T) {
	t.Chdir(t.TempDir())
	write(t, "downloads/tiktok/u/a.mp4", "old")
	files, err := library.Open("tiktok", "u", "")
	if err != nil {
		t.Fatal(err)
	}
	dir, err := files.TempDir()
	if err != nil {
		t.Fatal(err)
	}
	write(t, filepath.Join(dir, "new"), "new")
	if err := files.Add(filepath.Join(dir, "new"), "a.mp4"); !errors.Is(err, os.ErrExist) {
		t.Errorf("err = %v", err)
	}
	if got := read(t, "downloads/tiktok/u/a.mp4"); got != "old" {
		t.Errorf("file = %q", got)
	}
	if err := files.RemoveTempDirs(); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(dir); !errors.Is(err, os.ErrNotExist) {
		t.Errorf("the temporary folder is still there: %v", err)
	}
}
