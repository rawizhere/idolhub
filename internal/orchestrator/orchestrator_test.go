package orchestrator

import (
	"context"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"idolhub/internal/config"
	"idolhub/internal/gallery"
	"idolhub/internal/scraper"
	"idolhub/internal/store"
)

type call struct {
	ctx    context.Context
	target scraper.Target
	opts   scraper.Options
	result chan error
}

func (c call) name() string { return c.target.Platform + "/" + c.target.Username }

type fixture struct {
	*Orchestrator
	t     *testing.T
	st    *store.Store
	calls chan call
}

func acc(platform, username string) config.Account {
	return config.Account{Account: store.Account{Platform: platform, Username: username}}
}

func newFixture(t *testing.T, accounts ...config.Account) fixture {
	t.Helper()
	t.Chdir(t.TempDir())
	st, err := store.Open(filepath.Join(t.TempDir(), "test.db"))
	if err != nil {
		t.Fatal(err)
	}
	f := fixture{t: t, st: st, calls: make(chan call, 1000)}
	f.Orchestrator = New(gallery.NewIndex(st.Posts), st, func(ctx context.Context, target scraper.Target, opts scraper.Options) error {
		c := call{ctx, target, opts, make(chan error, 1)}
		f.calls <- c
		select {
		case err := <-c.result:
			return err
		case <-ctx.Done():
			return ctx.Err()
		}
	})
	t.Cleanup(func() {
		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		f.Shutdown(ctx)
		_ = st.Close()
	})
	if err := config.LoadConfig(st); err != nil {
		t.Fatal(err)
	}
	f.settings(func(s *config.Settings) {})
	f.setAccounts(accounts...)
	f.Open()
	return f
}

func (f fixture) settings(fn func(*config.Settings)) {
	f.t.Helper()
	if _, _, err := config.UpdateSettings(f.st, func(s *config.Settings) error { fn(s); return nil }); err != nil {
		f.t.Fatal(err)
	}
}

func (f fixture) setAccounts(accounts ...config.Account) {
	f.t.Helper()
	_, err := config.UpdateAccounts(f.st, func([]config.Account) ([]config.Account, error) { return accounts, nil })
	if err != nil {
		f.t.Fatal(err)
	}
	f.SyncTargets()
}

func (f fixture) next() call {
	f.t.Helper()
	select {
	case c := <-f.calls:
		return c
	case <-time.After(5 * time.Second):
		f.t.Fatal("no sync started")
		return call{}
	}
}

func (f fixture) noneStarted() {
	f.t.Helper()
	select {
	case c := <-f.calls:
		f.t.Fatalf("sync of %s started, want none", c.name())
	case <-time.After(50 * time.Millisecond):
	}
}

func (f fixture) progress(platform, username string) TaskProgress {
	f.t.Helper()
	for _, p := range f.GetAllProgress(config.GetConfig().Accounts) {
		if p.Platform == platform && p.Username == username {
			return p
		}
	}
	f.t.Fatalf("no target %s/%s", platform, username)
	return TaskProgress{}
}

func (f fixture) waitStatus(platform, username, status string) TaskProgress {
	f.t.Helper()
	deadline := time.Now().Add(5 * time.Second)
	for {
		p := f.progress(platform, username)
		if p.Status == status {
			return p
		}
		if time.Now().After(deadline) {
			f.t.Fatalf("%s/%s is %q, want %q", platform, username, p.Status, status)
		}
		time.Sleep(5 * time.Millisecond)
	}
}

func (f fixture) sync(platform, username string, result error) call {
	f.t.Helper()
	f.StartScrape(platform, username, false)
	c := f.next()
	c.result <- result
	status := statusCompleted
	if result != nil {
		status = statusFailed
	}
	f.waitStatus(platform, username, status)
	return c
}

func TestSyncMovesTheWatermark(t *testing.T) {
	f := newFixture(t, acc("tiktok", "idol"))
	if c := f.sync("tiktok", "idol", nil); !c.opts.LastSync.IsZero() {
		t.Errorf("first sync has watermark %v", c.opts.LastSync)
	}
	c := f.sync("tiktok", "idol", errors.New("network"))
	if c.opts.LastSync.IsZero() || c.opts.ForceFull {
		t.Errorf("second sync = %+v, want an incremental one", c.opts)
	}
	if again := f.sync("tiktok", "idol", nil); !again.opts.LastSync.Equal(c.opts.LastSync) {
		t.Errorf("a failed sync moved the watermark from %v to %v", c.opts.LastSync, again.opts.LastSync)
	}
}

func TestResetTargetForgetsTheWatermark(t *testing.T) {
	f := newFixture(t, acc("tiktok", "idol"))
	f.sync("tiktok", "idol", nil)
	f.ResetTarget("tiktok", "idol")
	if c := f.sync("tiktok", "idol", nil); !c.opts.LastSync.IsZero() {
		t.Errorf("watermark after reset = %v, want zero", c.opts.LastSync)
	}
}

func TestSaveTextBackfillsOnce(t *testing.T) {
	withText := acc("tiktok", "idol")
	withText.SaveText = true
	f := newFixture(t, acc("tiktok", "idol"))
	f.sync("tiktok", "idol", nil)
	f.setAccounts(withText)
	if c := f.sync("tiktok", "idol", nil); !c.opts.ForceFull {
		t.Error("turning post text on must force a full sync")
	}
	if err := f.st.Posts.UpsertPost(context.Background(), store.Post{Platform: "tiktok", Username: "idol", ExternalID: "1"}); err != nil {
		t.Fatal(err)
	}
	if c := f.sync("tiktok", "idol", nil); c.opts.ForceFull {
		t.Error("stored posts still force a full sync")
	}
}

func TestSaveTextBackfillsWithoutWatermark(t *testing.T) {
	withText := acc("instagram", "idol")
	withText.SaveText = true
	f := newFixture(t, withText)
	if c := f.sync("instagram", "idol", nil); !c.opts.ForceFull {
		t.Error("the first sync with post text on must be a full one")
	}
	if c := f.sync("instagram", "idol", nil); c.opts.ForceFull {
		t.Error("an account without matching posts gets a full sync every time")
	}
}

func TestFullResyncRequest(t *testing.T) {
	f := newFixture(t, acc("tiktok", "Idol"))
	f.sync("tiktok", "Idol", nil)
	f.RequestFullResync("tiktok", "idol")
	if c := f.sync("tiktok", "Idol", errors.New("network")); !c.opts.ForceFull {
		t.Error("requested full sync ran as an incremental one")
	}
	f.StartScrape("tiktok", "Idol", false)
	c := f.next()
	if !c.opts.ForceFull || !c.opts.LastSync.IsZero() {
		t.Errorf("retry = %+v, want a full sync", c.opts)
	}
	f.RequestFullResync("tiktok", "idol")
	c.result <- nil
	f.waitStatus("tiktok", "Idol", statusCompleted)
	if c := f.sync("tiktok", "Idol", nil); !c.opts.ForceFull {
		t.Error("a request made during a full sync was dropped")
	}
	if c := f.sync("tiktok", "Idol", nil); c.opts.ForceFull {
		t.Error("the request outlived the full sync that served it")
	}
}

func TestSerialPlatformLeavesSlots(t *testing.T) {
	f := newFixture(t, acc("instagram", "a"), acc("instagram", "b"), acc("instagram", "c"), acc("tiktok", "d"), acc("youtube", "e"))
	for _, a := range config.GetConfig().Accounts {
		f.StartScrape(a.Platform, a.Username, false)
	}
	calls := []call{f.next(), f.next(), f.next()}
	f.noneStarted()
	var got []string
	for _, c := range calls {
		got = append(got, c.name())
	}
	slices.Sort(got)
	if len(got) != 3 || !strings.HasPrefix(got[0], "instagram/") || got[1] != "tiktok/d" || got[2] != "youtube/e" {
		t.Fatalf("running = %v, want one instagram, tiktok/d and youtube/e", got)
	}
	for _, c := range calls {
		if c.target.Platform == "instagram" {
			c.result <- nil
		}
	}
	if c := f.next(); c.target.Platform != "instagram" {
		t.Errorf("next sync = %s, want a waiting instagram target", c.name())
	}
}

func TestConcurrencyLimit(t *testing.T) {
	f := newFixture(t, acc("tiktok", "a"), acc("tiktok", "b"))
	f.settings(func(s *config.Settings) { s.MaxConcurrent = 1 })
	f.StartScrape("tiktok", "a", false)
	f.StartScrape("tiktok", "b", false)
	if c := f.next(); c.name() != "tiktok/a" {
		t.Errorf("first sync = %s, want tiktok/a", c.name())
	}
	f.noneStarted()
	f.settings(func(s *config.Settings) { s.MaxConcurrent = 2 })
	f.ConcurrencyChanged()
	if c := f.next(); c.name() != "tiktok/b" {
		t.Errorf("second sync = %s, want tiktok/b", c.name())
	}
}

func TestLongQueueDoesNotBlock(t *testing.T) {
	var accounts []config.Account
	for i := range 250 {
		accounts = append(accounts, acc("instagram", fmt.Sprintf("u%d", i)))
	}
	f := newFixture(t, accounts...)
	done := make(chan struct{})
	go func() {
		defer close(done)
		for _, a := range accounts {
			f.StartScrape(a.Platform, a.Username, false)
		}
	}()
	select {
	case <-done:
	case <-time.After(10 * time.Second):
		t.Fatal("StartScrape blocked on a long queue")
	}
}

func TestRejectedSessionStopsTheQueue(t *testing.T) {
	f := newFixture(t, acc("twitter", "a"), acc("twitter", "b"), acc("tiktok", "c"))
	f.StartScrape("twitter", "a", false)
	f.StartScrape("twitter", "b", false)
	f.next().result <- fmt.Errorf("%w: test", scraper.ErrAuthExpired)
	if p := f.waitStatus("twitter", "a", statusFailed); !p.AuthError {
		t.Error("AuthError not set")
	}
	f.waitStatus("twitter", "b", statusIdle)
	f.StartScrape("twitter", "b", false)
	f.noneStarted()
	f.sync("tiktok", "c", nil)

	f.ResetSessionBlock("twitter", "")
	f.sync("twitter", "b", nil)
}

func TestFailureReasonIsReported(t *testing.T) {
	f := newFixture(t, acc("twitter", "a"), acc("tiktok", "b"))
	f.sync("twitter", "a", fmt.Errorf("%w: test", scraper.ErrNoSession))
	if p := f.progress("twitter", "a"); !p.AuthError || p.Error != "no saved session: test" {
		t.Errorf("progress = %+v", p)
	}
	f.sync("tiktok", "b", errors.New("network"))
	f.wg.Wait()

	if err := config.LoadConfig(f.st); err != nil {
		t.Fatal(err)
	}
	again := fixture{t: t, st: f.st, Orchestrator: New(f.mediaIndex, f.st, f.scrape)}
	again.Open()
	defer again.Shutdown(t.Context())
	if p := again.progress("tiktok", "b"); p.AuthError || p.Error != "network" {
		t.Errorf("after a restart = %+v", p)
	}

	f.ResetSessionBlock("twitter", "")
	if f.progress("twitter", "a").AuthError {
		t.Error("new cookies still count as rejected")
	}
	f.sync("twitter", "a", nil)
	if p := f.progress("twitter", "a"); p.Error != "" {
		t.Errorf("a good sync kept the error %q", p.Error)
	}
}

func TestRateLimitDoesNotPause(t *testing.T) {
	f := newFixture(t, acc("instagram", "a"))
	f.sync("instagram", "a", scraper.ErrRateLimited)
	f.sync("instagram", "a", nil)
}

func TestOwnSessionPausesAlone(t *testing.T) {
	own := acc("instagram", "own")
	own.Cookies = "own cookies"
	f := newFixture(t, own, acc("instagram", "shared"))
	f.settings(func(s *config.Settings) {
		s.InstagramCookies, s.InstagramSidecarURL = "shared cookies", "http://sidecar"
	})
	c := f.sync("instagram", "own", scraper.ErrAuthExpired)
	if c.opts.Session != (scraper.Session{Cookies: "own cookies"}) {
		t.Errorf("own session = %+v", c.opts.Session)
	}
	c = f.sync("instagram", "shared", nil)
	if c.opts.Session != (scraper.Session{Cookies: "shared cookies", SidecarURL: "http://sidecar"}) {
		t.Errorf("shared session = %+v", c.opts.Session)
	}
	f.StartScrape("instagram", "own", false)
	f.noneStarted()
	f.ResetSessionBlock("instagram", "own")
	f.sync("instagram", "own", nil)
}

func TestReplacedSessionIsNotPaused(t *testing.T) {
	f := newFixture(t, acc("twitter", "a"))
	f.StartScrape("twitter", "a", false)
	c := f.next()
	f.settings(func(s *config.Settings) { s.TwitterCookies = "fresh" })
	f.ResetSessionBlock("twitter", "")
	c.result <- scraper.ErrAuthExpired
	f.waitStatus("twitter", "a", statusFailed)
	f.sync("twitter", "a", nil)
}

func TestStuckCheckpointIsDropped(t *testing.T) {
	f := newFixture(t, acc("tiktok", "idol"))
	f.StartScrape("tiktok", "idol", true)
	c := f.next()
	c.opts.OnPage(scraper.Progress{Cursor: "page2"})
	c.result <- errors.New("network")
	f.waitStatus("tiktok", "idol", statusFailed)
	for range maxStalls {
		f.StartScrape("tiktok", "idol", false)
		if news := f.next(); news.opts.Resume.Cursor != "" || news.opts.ForceFull {
			t.Fatalf("new posts first, got %+v", news.opts)
		} else {
			news.result <- nil
		}
		tail := f.next()
		if tail.opts.Resume.Cursor != "page2" || !tail.opts.ForceFull {
			t.Fatalf("the rest = %+v, want it from page2", tail.opts)
		}
		tail.result <- errors.New("bad cursor")
		f.waitStatus("tiktok", "idol", statusFailed)
	}
	if c := f.sync("tiktok", "idol", nil); c.opts.Resume.Cursor != "" || !c.opts.ForceFull {
		t.Errorf("want the full sync from the top, got %+v", c.opts)
	}
}

func TestChangedOptionsRestartTheFeed(t *testing.T) {
	f := newFixture(t, acc("tiktok", "idol"))
	f.StartScrape("tiktok", "idol", true)
	c := f.next()
	c.opts.OnPage(scraper.Progress{Cursor: "page2"})
	c.result <- errors.New("network")
	f.waitStatus("tiktok", "idol", statusFailed)
	changed := acc("tiktok", "idol")
	changed.SinceDate = "2026-01-01"
	f.setAccounts(changed)
	if c := f.sync("tiktok", "idol", nil); c.opts.Resume.Cursor != "" {
		t.Errorf("resumed with other options: %+v", c.opts)
	}
}

func TestCancel(t *testing.T) {
	f := newFixture(t, acc("instagram", "idol"), acc("twitter", "idol"), acc("twitter", "queued"))
	f.sync("twitter", "idol", nil)
	before := f.progress("twitter", "idol").UpdatedAt
	f.StartScrape("instagram", "idol", false)
	f.StartScrape("twitter", "idol", false)
	f.StartScrape("twitter", "queued", false)
	f.next()
	f.next()
	if !f.CancelScrape("twitter", "queued") || f.progress("twitter", "queued").Status != statusIdle {
		t.Error("queued sync not cancelled")
	}
	if !f.CancelScrape("twitter", "idol") {
		t.Error("running sync not cancelled")
	}
	if p := f.waitStatus("twitter", "idol", statusIdle); !p.UpdatedAt.Equal(before) {
		t.Errorf("a cancelled sync moved the watermark from %v to %v", before, p.UpdatedAt)
	}
	if p := f.progress("instagram", "idol"); p.Status != statusRunning {
		t.Errorf("instagram/idol = %q, want running", p.Status)
	}
	if f.CancelScrape("twitter", "idol") {
		t.Error("cancelled an idle target")
	}
	// the run is saved after the status changes
	var runs []store.Run
	var err error
	for deadline := time.Now().Add(5 * time.Second); err == nil && len(runs) < 2 && time.Now().Before(deadline); time.Sleep(time.Millisecond) {
		runs, err = f.st.Runs.List(context.Background(), "twitter", "idol", 10)
	}
	if err != nil || len(runs) != 2 || runs[0].Status != "cancelled" {
		t.Errorf("runs = %+v, %v", runs, err)
	}
}

func TestWhileIdle(t *testing.T) {
	f := newFixture(t, acc("tiktok", "idol"))
	err := f.WhileIdle("tiktok", "idol", func() error {
		f.StartScrape("tiktok", "idol", false)
		f.ResetTarget("tiktok", "idol")
		f.noneStarted()
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
	c := f.next()
	if err := f.WhileIdle("tiktok", "idol", func() error { t.Error("ran during a sync"); return nil }); !errors.Is(err, ErrBusy) {
		t.Errorf("error = %v, want ErrBusy", err)
	}
	c.result <- nil
}

func TestNothingRunsBeforeOpen(t *testing.T) {
	f := newFixture(t, acc("tiktok", "idol"))
	closed := New(f.mediaIndex, f.st, f.scrape)
	closed.SyncTargets()
	closed.StartScrape("tiktok", "idol", false)
	f.noneStarted()
	if err := closed.WhileIdle("tiktok", "idol", func() error { return nil }); !errors.Is(err, ErrBusy) {
		t.Errorf("error = %v, want ErrBusy", err)
	}
}

func TestHoldSurvivesRemoval(t *testing.T) {
	f := newFixture(t, acc("tiktok", "idol"))
	_ = f.WhileIdle("tiktok", "idol", func() error {
		f.setAccounts()
		f.setAccounts(acc("tiktok", "idol"))
		f.StartScrape("tiktok", "idol", false)
		f.noneStarted()
		return nil
	})
	f.next().result <- nil
}

func TestWhenIdleWaits(t *testing.T) {
	f := newFixture(t, acc("tiktok", "idol"))
	f.StartScrape("tiktok", "idol", false)
	c := f.next()
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	if err := f.WhenIdle(ctx, "tiktok", "idol", func() error { t.Error("ran during a sync"); return nil }); !errors.Is(err, context.Canceled) {
		t.Errorf("error = %v, want context.Canceled", err)
	}
	done := make(chan error, 1)
	ran := false
	go func() {
		done <- f.WhenIdle(context.Background(), "tiktok", "idol", func() error { ran = true; return nil })
	}()
	c.result <- nil
	select {
	case err := <-done:
		if err != nil || !ran {
			t.Errorf("ran = %v, err = %v", ran, err)
		}
	case <-time.After(3 * idlePoll):
		t.Fatal("WhenIdle never ran")
	}
}

func TestRemovedTargetStops(t *testing.T) {
	f := newFixture(t, acc("tiktok", "idol"))
	f.StartScrape("tiktok", "idol", false)
	c := f.next()
	f.setAccounts()
	select {
	case <-c.ctx.Done():
	case <-time.After(5 * time.Second):
		t.Fatal("sync of a removed target keeps running")
	}
}

func TestRenameKeepsState(t *testing.T) {
	f := newFixture(t, acc("tiktok", "old"))
	f.sync("tiktok", "old", nil)
	f.RequestFullResync("tiktok", "old")
	err := f.Rename("tiktok", "old", "new", func() error {
		if err := f.st.Accounts.Rename(context.Background(), "tiktok", "old", "new"); err != nil {
			return err
		}
		f.setAccounts(acc("tiktok", "new"), acc("tiktok", "other"))
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
	f.sync("tiktok", "other", nil)
	if p := f.progress("tiktok", "new"); p.UpdatedAt.IsZero() {
		t.Error("rename lost the last sync time")
	}
	if c := f.sync("tiktok", "new", nil); !c.opts.ForceFull {
		t.Error("rename lost the full sync request")
	}
}

func TestRenameWaitsForTheNewName(t *testing.T) {
	f := newFixture(t, acc("tiktok", "old"), acc("tiktok", "new"))
	f.StartScrape("tiktok", "new", false)
	c := f.next()
	f.setAccounts(acc("tiktok", "old"))
	err := f.Rename("tiktok", "old", "new", func() error { t.Error("moved files during a sync"); return nil })
	if !errors.Is(err, ErrBusy) {
		t.Errorf("error = %v, want ErrBusy", err)
	}
	c.result <- nil
}

func TestTaskLogKeepsLoggerAttrs(t *testing.T) {
	events := make(chan logEvent, 1)
	log := slog.New(&taskLogHandler{Handler: slog.NewJSONHandler(io.Discard, nil), events: events})
	log.With("user", "idol", "platform", "twitter").Warn("Photo failed", "file", "a.jpg")
	select {
	case evt := <-events:
		if evt.user != "idol" || evt.platform != "twitter" || !strings.Contains(evt.msg, "file=a.jpg") {
			t.Errorf("event = %+v", evt)
		}
	default:
		t.Error("record did not reach the task logs")
	}
}

func TestAdmissionAndPersistedPause(t *testing.T) {
	f := newFixture(t, acc("twitter", "u"))
	if got := f.StartScrape("twitter", "other", false); got != Unavailable {
		t.Fatal(got)
	}
	if got := f.StartScrape("twitter", "u", false); got != Accepted {
		t.Fatal(got)
	}
	if got := f.StartScrape("twitter", "u", false); got != AlreadyActive {
		t.Fatal(got)
	}
	f.next().result <- scraper.ErrAuthExpired
	f.waitStatus("twitter", "u", statusFailed)
	f.wg.Wait()
	if got := f.StartScrape("twitter", "u", false); got != Blocked {
		t.Fatal(got)
	}
	again := New(f.mediaIndex, f.st, f.scrape)
	again.Open()
	defer again.Shutdown(t.Context())
	if got := again.StartScrape("twitter", "u", false); got != Blocked {
		t.Fatal(got)
	}
	if !again.GetAllProgress(config.GetConfig().Accounts)[0].AuthError {
		t.Error("a paused session is not reported after a restart")
	}
}

func TestOverflowDisconnectsEventStream(t *testing.T) {
	hub := newSSEHub()
	ch := make(chan []byte, 1)
	hub.clients[ch] = struct{}{}
	hub.publish([]byte("first"))
	hub.publish([]byte("terminal"))
	<-ch
	select {
	case _, ok := <-ch:
		if ok {
			t.Fatal("expected disconnect")
		}
	default:
		t.Fatal("stream still connected")
	}
}

func TestNewFilesIncludeUnfinishedSyncs(t *testing.T) {
	f := newFixture(t, acc("tiktok", "idol"))
	dir := filepath.Join("downloads", "tiktok", "idol")
	start := func(file string) call {
		t.Helper()
		f.StartScrape("tiktok", "idol", false)
		c := f.next()
		if err := errors.Join(os.MkdirAll(dir, 0o755), os.WriteFile(filepath.Join(dir, file), nil, 0o600)); err != nil {
			t.Fatal(err)
		}
		return c
	}
	check := func(o *Orchestrator, want ...string) {
		t.Helper()
		got := o.NewFiles("tiktok", "idol")
		count := o.GetAllProgress(config.GetConfig().Accounts)[0].NewCount
		if !slices.Equal(got, want) || count != len(want) {
			t.Errorf("new files = %v, count %d, want %v", got, count, want)
		}
	}
	finish := func(c call, result error, status string) {
		t.Helper()
		c.result <- result
		f.waitStatus("tiktok", "idol", status)
	}
	finish(start("first.mp4"), nil, statusCompleted)
	finish(start("failed.mp4"), errors.New("network"), statusFailed)
	finish(start("deleted.mp4"), errors.New("network"), statusFailed)
	start("cancelled.mp4")
	check(f.Orchestrator, "first.mp4")
	f.CancelScrape("tiktok", "idol")
	f.waitStatus("tiktok", "idol", statusIdle)
	check(f.Orchestrator, "first.mp4")
	if err := os.Remove(filepath.Join(dir, "deleted.mp4")); err != nil {
		t.Fatal(err)
	}

	f.Orchestrator = New(gallery.NewIndex(f.st.Posts), f.st, f.scrape)
	f.Open()
	if err := f.mediaIndex.Invalidate("tiktok", "idol"); err != nil {
		t.Fatal(err)
	}
	check(f.Orchestrator, "first.mp4")
	finish(start("last.mp4"), nil, statusCompleted)
	check(f.Orchestrator, "cancelled.mp4", "failed.mp4", "last.mp4")

	finish(start("next.mp4"), nil, statusCompleted)
	check(f.Orchestrator, "next.mp4")

	c := start("half.mp4")
	c.opts.OnPage(scraper.Progress{Cursor: "page2"})
	finish(c, errors.New("network"), statusFailed)
	start("news.mp4").result <- errors.New("network")
	finish(f.next(), nil, statusFailed)
	check(f.Orchestrator, "next.mp4")
	finish(start("rest.mp4"), nil, statusCompleted)
	check(f.Orchestrator, "half.mp4", "news.mp4", "rest.mp4")

	write := func(file, content string) {
		t.Helper()
		if err := os.WriteFile(filepath.Join(dir, file), []byte(content), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	write("legacy.mp4", "old video")
	if err := f.mediaIndex.Invalidate("tiktok", "idol"); err != nil {
		t.Fatal(err)
	}
	finish(start("before.mp4"), nil, statusCompleted)
	c = start("new.mp4")
	if err := os.Rename(filepath.Join(dir, "legacy.mp4"), filepath.Join(dir, "renamed.mp4")); err != nil {
		t.Fatal(err)
	}
	finish(c, errors.New("network"), statusFailed)

	c = start("unseen.mp4")
	if err := os.Rename("downloads", "elsewhere"); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile("downloads", nil, 0o600); err != nil {
		t.Fatal(err)
	}
	finish(c, nil, statusCompleted)
	check(f.Orchestrator, "before.mp4")
	if err := errors.Join(os.Remove("downloads"), os.Rename("elsewhere", "downloads")); err != nil {
		t.Fatal(err)
	}
	if err := f.mediaIndex.Invalidate("tiktok", "idol"); err != nil {
		t.Fatal(err)
	}
	finish(start("after.mp4"), nil, statusCompleted)
	check(f.Orchestrator, "after.mp4", "new.mp4", "unseen.mp4")
}
