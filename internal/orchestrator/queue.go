package orchestrator

import (
	"context"
	"errors"
	"log/slog"
	"maps"
	"slices"
	"strings"
	"time"

	"idolhub/internal/config"
	"idolhub/internal/scraper"
	"idolhub/internal/store"
)

const maxRunTime = 2 * time.Hour

func account(platform, username string) (config.Account, bool) {
	for _, acc := range config.GetConfig().Accounts {
		if acc.Platform == platform && strings.EqualFold(acc.Username, username) {
			return acc, true
		}
	}
	return config.Account{Account: store.Account{Platform: platform, Username: username}}, false
}

type Admission string

const (
	Accepted      Admission = "accepted"
	AlreadyActive Admission = "already_active"
	Blocked       Admission = "blocked"
	Unavailable   Admission = "unavailable"
)

// StartScrape queues a sync and returns at once. It leaves active targets and paused sessions alone.
func (o *Orchestrator) StartScrape(platform, username string, forceFull bool) Admission {
	o.mu.Lock()
	defer o.unlockAndPersist()
	log := slog.With("user", username, "platform", platform)
	t, ok := o.targets[taskKey(platform, username)]
	switch {
	case o.ctx.Err() != nil:
		return Unavailable
	case !ok:
		log.Warn("Skipping sync, the target is not ready yet")
		return Unavailable
	case t.active():
		log.Warn("Scraping task already running or queued")
		return AlreadyActive
	}
	if until, blocked := o.blockedLocked(platform, username); blocked {
		log.Warn("Skipping sync, the session was rejected; save a new session to resume", "resume_after", until.Format(time.RFC3339))
		return Blocked
	}
	t.forceFull = forceFull
	t.Logs = []TaskLog{}
	t.AuthError, t.Error = false, ""
	o.setStatusLocked(t, statusQueued, 0)
	o.pending = append(o.pending, t)
	o.dispatchLocked()
	return Accepted
}

func (o *Orchestrator) dispatchLocked() {
	limit := config.GetConfig().Concurrency()
	for _, t := range slices.Clone(o.pending) {
		if len(o.running) >= limit {
			return
		}
		if o.laneBusyLocked(t) {
			continue
		}
		if until, blocked := o.blockedLocked(t.Platform, t.Username); blocked {
			o.dequeueLocked(t)
			slog.Warn("Skipping queued sync, the session was rejected; save a new session to resume",
				"user", t.Username, "platform", t.Platform, "resume_after", until.Format(time.RFC3339))
			continue
		}
		o.startLocked(t)
	}
}

func (o *Orchestrator) laneBusyLocked(t *target) bool {
	key := taskKey(t.Platform, t.Username)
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
	platform, username, watermark := t.Platform, t.Username, t.watermark
	o.wg.Go(func() {
		defer cancel()
		o.run(ctx, t, platform, username, watermark, full)
	})
}

func (o *Orchestrator) run(ctx context.Context, t *target, platform, username string, watermark time.Time, full bool) {
	log := slog.With("user", username, "platform", platform)
	cfg := config.GetConfig()
	acc, _ := account(platform, username)
	o.mu.RLock()
	backfilled := t.backfilled
	o.mu.RUnlock()
	if !full && acc.SaveText && !backfilled {
		count, err := o.posts.CountByAccount(ctx, platform, username)
		if err != nil {
			log.Warn("Failed to count stored posts", "error", err)
		}
		full = err == nil && count == 0
	}
	o.mu.RLock()
	cp, resumed := o.unfinishedLocked(taskKey(platform, username), acc, full)
	o.mu.RUnlock()
	if resumed {
		full = cp.Full
	} else {
		cp = checkpoint{Full: full, Options: feedOptions(acc)}
	}
	if full {
		watermark = time.Time{}
	}
	log.Info("Starting sync", "full", full, "resumed", resumed)
	key := taskKey(platform, username)
	o.mu.RLock()
	before := t.baseline
	o.mu.RUnlock()
	known := before != nil
	if !known {
		before, known = o.mediaIndex.Sizes(platform, username)
	}
	if !known {
		known = o.mediaIndex.Invalidate(platform, username) == nil
		before, _ = o.mediaIndex.Sizes(platform, username)
	}

	opts := scraper.Options{
		Session:       SessionFor(cfg.Settings, acc),
		LastSync:      watermark,
		ForceFull:     full,
		OnProgress:    func(pct int) { o.setProgress(t, pct) },
		ThumbnailsDir: cfg.ThumbnailsDir,
		Posts:         o.posts,
		Originals:     o.originals,
	}
	if since, err := time.ParseInLocation(time.DateOnly, acc.SinceDate, time.Local); err == nil {
		opts.Since = since
	}
	if watermark.IsZero() {
		opts.MaxPosts = acc.MaxPosts
	}

	started := time.Now()
	runCtx, stop := context.WithTimeout(ctx, maxRunTime)
	reached, err := o.scrapeFeed(runCtx, t, scraper.Target{
		Username:       username,
		Platform:       platform,
		SaveText:       acc.SaveText,
		SkipRetweets:   acc.SkipRetweets,
		Filters:        acc.Filters,
		DownloadPhotos: acc.ShouldDownloadPhotos(),
		DownloadVideos: acc.ShouldDownloadVideos(),
	}, opts, cp)
	feedDone := !reached.IsZero()
	stop()
	cancelled := err != nil && ctx.Err() != nil

	rerr := o.mediaIndex.Invalidate(platform, username)
	if rerr != nil {
		log.Warn("Failed to refresh the gallery", "error", rerr)
	}
	after, _ := o.mediaIndex.Sizes(platform, username)
	var added []string
	if known && rerr == nil {
		added = addedFiles(before, after)
	}

	switch {
	case cancelled:
		log.Info("Sync cancelled")
	case err != nil:
		log.Error("Sync failed", "error", err)
		hintSessionRefresh(log, err)
	default:
		log.Info("Sync completed", "new_files", len(added), "total_files", o.mediaIndex.Count(platform, username))
	}

	o.mu.Lock()
	defer o.unlockAndPersist()
	delete(o.running, key)
	t.cancel = nil
	if !cancelled && errors.Is(err, scraper.ErrAuthExpired) {
		o.blockLocked(platform, username, opts.Session)
	}
	if o.targets[key] == t {
		found := slices.Concat(t.unfinished, added)
		slices.Sort(found)
		found = slices.DeleteFunc(slices.Compact(found), func(name string) bool {
			_, ok := after[name]
			return !ok
		})
		switch {
		case rerr != nil:
			t.baseline = before
		case err == nil:
			t.baseline = nil
			o.setNewLocked(t, found, nil)
		default:
			t.baseline = nil
			o.setNewLocked(t, t.newFiles, found)
		}
		if feedDone {
			o.dropCheckpointLocked(key)
			if !t.resyncAgain {
				t.watermark = reached
			}
		}
		switch {
		case cancelled:
			t.UpdatedAt = t.watermark
			o.setStatusLocked(t, statusIdle, 0)
		case err != nil:
			t.UpdatedAt = t.watermark
			t.AuthError = errors.Is(err, scraper.ErrAuthExpired) || errors.Is(err, scraper.ErrNoSession)
			t.Error = err.Error()
			o.setStatusLocked(t, statusFailed, 100)
		default:
			t.UpdatedAt = reached
			if full {
				t.backfilled = acc.SaveText
			}
			if full && o.fullResync[key] && !t.resyncAgain {
				delete(o.fullResync, key)
				o.saveFullResyncLocked()
			}
			o.setStatusLocked(t, statusCompleted, 100)
		}
		o.writes = append(o.writes, func() { o.recordRun(platform, username, started, full, len(added), err, cancelled) })
	}
	o.dispatchLocked()
}

// addedFiles names the files that are only in after. A file that replaced one of the same size only got a new name.
func addedFiles(before, after map[string]int64) []string {
	renamed := map[int64]int{}
	for name, size := range before {
		if _, ok := after[name]; !ok {
			renamed[size]++
		}
	}
	added := []string{}
	for _, name := range slices.Sorted(maps.Keys(after)) {
		if _, ok := before[name]; ok {
			continue
		}
		if size := after[name]; renamed[size] > 0 {
			renamed[size]--
			continue
		}
		added = append(added, name)
	}
	return added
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

func (o *Orchestrator) ConcurrencyChanged() {
	select {
	case o.wake <- struct{}{}:
	default:
	}
	o.mu.Lock()
	defer o.unlockAndPersist()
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
	defer o.unlockAndPersist()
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
