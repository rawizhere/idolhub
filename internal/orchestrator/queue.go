package orchestrator

import (
	"context"
	"errors"
	"log/slog"
	"slices"
	"strings"
	"time"

	"idolhub/internal/config"
	"idolhub/internal/scraper"
	"idolhub/internal/store"
)

// maxRunTime bounds one sync; the time spent in the queue does not count.
const maxRunTime = 2 * time.Hour

// account finds a configured target. One that was just removed gets default settings and the shared session.
func account(platform, username string) (config.Account, bool) {
	for _, acc := range config.GetConfig().Accounts {
		if acc.Platform == platform && strings.EqualFold(acc.Username, username) {
			return acc, true
		}
	}
	return config.Account{Account: store.Account{Platform: platform, Username: username}}, false
}

// StartScrape queues a sync and returns at once. It leaves active targets and paused sessions alone.
func (o *Orchestrator) StartScrape(platform, username string, forceFull bool) {
	o.mu.Lock()
	defer o.mu.Unlock()
	log := slog.With("user", username, "platform", platform)
	t, ok := o.targets[taskKey(platform, username)]
	switch {
	case o.ctx.Err() != nil:
		return
	case !ok:
		log.Warn("Skipping sync, the target is not ready yet")
		return
	case t.active():
		log.Warn("Scraping task already running or queued")
		return
	}
	if until, blocked := o.blockedLocked(platform, username); blocked {
		log.Warn("Skipping sync, the session was rejected; save a new session to resume", "resume_after", until.Format(time.RFC3339))
		return
	}
	t.forceFull = forceFull
	t.Logs = []TaskLog{}
	t.NewCount = 0
	t.AuthError = false
	o.setStatusLocked(t, statusQueued, 0)
	o.pending = append(o.pending, t)
	o.dispatchLocked()
}

// dispatchLocked starts every queued target that may run now, oldest first.
func (o *Orchestrator) dispatchLocked() {
	limit := config.GetConfig().Concurrency()
	for _, t := range slices.Clone(o.pending) {
		if len(o.running) >= limit {
			return
		}
		if o.laneBusyLocked(t) {
			continue
		}
		// the session may have been rejected while the target waited
		if until, blocked := o.blockedLocked(t.Platform, t.Username); blocked {
			o.dequeueLocked(t)
			slog.Warn("Skipping queued sync, the session was rejected; save a new session to resume",
				"user", t.Username, "platform", t.Platform, "resume_after", until.Format(time.RFC3339))
			continue
		}
		o.startLocked(t)
	}
}

// laneBusyLocked reports whether t has to wait: for a change of its files, or for another sync.
func (o *Orchestrator) laneBusyLocked(t *target) bool {
	key := taskKey(t.Platform, t.Username)
	// a target that was removed and added again may still have its old sync running
	if o.held[key] || o.running[key] != nil {
		return true
	}
	if p, _ := scraper.PlatformByName(t.Platform); !p.Serial {
		return false
	}
	for _, r := range o.running {
		if r.Platform == t.Platform {
			return true
		}
	}
	return false
}

func (o *Orchestrator) removePendingLocked(t *target) {
	o.pending = slices.DeleteFunc(o.pending, func(p *target) bool { return p == t })
}

// dequeueLocked takes a waiting target out of the queue; any other target is left alone.
func (o *Orchestrator) dequeueLocked(t *target) {
	if t.Status == statusQueued {
		o.removePendingLocked(t)
		o.setStatusLocked(t, statusIdle, 0)
	}
}

func (o *Orchestrator) startLocked(t *target) {
	o.removePendingLocked(t)
	key := taskKey(t.Platform, t.Username)
	full := t.forceFull || o.fullResync[key]
	t.resyncAgain = false
	ctx, cancel := context.WithCancel(context.Background())
	t.cancel = cancel
	o.running[key] = t
	o.setStatusLocked(t, statusRunning, 5)
	// neither changes while the target runs; run reads them without the lock
	platform, username, watermark := t.Platform, t.Username, t.watermark
	o.wg.Go(func() {
		defer cancel()
		o.run(ctx, t, platform, username, watermark, full)
	})
}

// run does one sync of a target and records the outcome.
func (o *Orchestrator) run(ctx context.Context, t *target, platform, username string, watermark time.Time, full bool) {
	log := slog.With("user", username, "platform", platform)
	cfg := config.GetConfig()
	acc, _ := account(platform, username)
	o.mu.RLock()
	backfilled := t.backfilled
	o.mu.RUnlock()
	if !full && acc.SaveText && !backfilled {
		// no text stored yet: only a full pass looks past files that are already on disk
		count, err := o.posts.CountByAccount(ctx, platform, username)
		if err != nil {
			log.Warn("Failed to count stored posts", "error", err)
		}
		full = err == nil && count == 0
	}
	if full {
		watermark = time.Time{}
		log.Info("Starting full sync")
	} else {
		log.Info("Starting sync")
	}
	before := o.mediaIndex.Count(platform, username)

	opts := scraper.Options{
		Session:       SessionFor(cfg.Settings, acc),
		LastSync:      watermark,
		ForceFull:     full,
		OnProgress:    func(pct int) { o.setProgress(t, pct) },
		ThumbnailsDir: cfg.ThumbnailsDir,
		Posts:         o.posts,
	}
	if since, err := time.ParseInLocation(time.DateOnly, acc.SinceDate, time.Local); err == nil {
		opts.Since = since
	}
	// the cap bounds how far back a first or full sync reaches; the others stop at the watermark anyway
	if watermark.IsZero() {
		opts.MaxPosts = acc.MaxPosts
	}

	// the next watermark is the start time: posts published during a long sync must not be skipped
	started := time.Now()
	runCtx, stop := context.WithTimeout(ctx, maxRunTime)
	err := o.scrape(runCtx, scraper.Target{
		Username:       username,
		Platform:       platform,
		SaveText:       acc.SaveText,
		SkipRetweets:   acc.SkipRetweets,
		Filters:        acc.Filters,
		DownloadPhotos: acc.ShouldDownloadPhotos(),
		DownloadVideos: acc.ShouldDownloadVideos(),
	}, opts)
	if err == nil {
		// a sync cut short is not complete, whatever it returned
		err = runCtx.Err()
	}
	stop()
	cancelled := err != nil && ctx.Err() != nil

	o.mediaIndex.Invalidate(platform, username)
	after := o.mediaIndex.Count(platform, username)
	newFiles := max(0, after-before)

	switch {
	case cancelled:
		log.Info("Sync cancelled")
	case err != nil:
		log.Error("Sync failed", "error", err)
		hintSessionRefresh(log, err)
	default:
		log.Info("Sync completed", "new_files", newFiles, "total_files", after)
	}

	key := taskKey(platform, username)
	o.mu.Lock()
	defer o.mu.Unlock()
	delete(o.running, key)
	t.cancel = nil
	if !cancelled && errors.Is(err, scraper.ErrAuthExpired) {
		o.blockLocked(platform, username, opts.Session)
	}
	if o.targets[key] == t {
		t.NewCount = newFiles
		switch {
		case cancelled:
			t.UpdatedAt = t.watermark
			o.setStatusLocked(t, statusIdle, 0)
		case err != nil:
			t.UpdatedAt = t.watermark
			t.AuthError = errors.Is(err, scraper.ErrAuthExpired)
			o.setStatusLocked(t, statusFailed, 100)
		default:
			t.watermark, t.UpdatedAt = started, started
			if full {
				t.backfilled = acc.SaveText
			}
			if full && o.fullResync[key] && !t.resyncAgain {
				delete(o.fullResync, key)
				o.saveFullResyncLocked()
			}
			o.setStatusLocked(t, statusCompleted, 100)
		}
		o.recordRun(platform, username, started, full, newFiles, err, cancelled)
	}
	o.dispatchLocked()
}

func (o *Orchestrator) recordRun(platform, username string, started time.Time, full bool, newFiles int, err error, cancelled bool) {
	run := store.Run{Platform: platform, Username: username, StartedAt: started, FinishedAt: time.Now(), Status: "completed", FullSync: full, NewFiles: newFiles}
	switch {
	case cancelled:
		run.Status = "cancelled"
	case err != nil:
		run.Status = "failed"
		run.Error = err.Error()
	}
	if rerr := o.runs.Add(context.Background(), run); rerr != nil {
		slog.Warn("Failed to record sync run", "user", username, "platform", platform, "error", rerr)
	}
}

// ConcurrencyChanged starts waiting syncs after the limit was raised.
func (o *Orchestrator) ConcurrencyChanged() {
	o.mu.Lock()
	defer o.mu.Unlock()
	o.dispatchLocked()
}

// IsActive reports whether a target is running or queued.
func (o *Orchestrator) IsActive(platform, username string) bool {
	o.mu.RLock()
	defer o.mu.RUnlock()
	t, ok := o.targets[taskKey(platform, username)]
	return ok && t.active()
}

// CancelScrape cancels the running or queued sync of a target. An empty platform cancels every target with that username.
func (o *Orchestrator) CancelScrape(platform, username string) bool {
	o.mu.Lock()
	defer o.mu.Unlock()
	found := false
	for _, t := range o.targets {
		if !t.active() || !strings.EqualFold(t.Username, username) || (platform != "" && t.Platform != platform) {
			continue
		}
		found = true
		if t.cancel != nil {
			t.cancel()
		} else {
			o.dequeueLocked(t)
		}
	}
	return found
}
