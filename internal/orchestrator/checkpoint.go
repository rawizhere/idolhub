package orchestrator

import (
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"maps"
	"time"

	"idolhub/internal/config"
	"idolhub/internal/scraper"
	"idolhub/internal/store"
)

// checkpoint is an unfinished sync. The next one takes the new posts first, then goes on from Progress.
type checkpoint struct {
	scraper.Progress
	// Head is the time up to which new posts are saved: the watermark once the rest of the feed is done.
	Head time.Time `json:"head"`
	Full bool      `json:"full"`
	// Options are the account options the feed was read with. Other options would need the skipped posts again.
	Options string `json:"options"`
	// Stalls counts the failed attempts in a row that saved nothing more.
	Stalls int `json:"stalls,omitempty"`
}

const (
	checkpointsSetting = "sync_checkpoints"
	// a cursor that X or Instagram no longer accepts must not block the account forever
	maxStalls = 3
)

func feedOptions(acc config.Account) string {
	return fmt.Sprintf("%t %t %q %t %t %s %d", acc.SaveText, acc.SkipRetweets, acc.Filters, acc.ShouldDownloadPhotos(), acc.ShouldDownloadVideos(), acc.SinceDate, acc.MaxPosts)
}

func loadCheckpoints(st *store.SettingsStore) map[string]checkpoint {
	var out map[string]checkpoint
	raw, err := st.Get(context.Background(), checkpointsSetting)
	if err == nil {
		err = json.Unmarshal([]byte(raw), &out)
	}
	if err != nil && !errors.Is(err, store.ErrNotFound) {
		slog.Warn("Failed to load unfinished syncs, they start over", "error", err)
	}
	if out == nil {
		out = make(map[string]checkpoint)
	}
	return out
}

func (o *Orchestrator) saveCheckpointsLocked() {
	b, _ := json.Marshal(o.checkpoints)
	o.writes = append(o.writes, func() {
		if err := o.settings.Set(context.Background(), checkpointsSetting, string(b)); err != nil {
			slog.Warn("Failed to save unfinished syncs", "error", err)
		}
	})
}

func (o *Orchestrator) dropCheckpointLocked(key string) {
	if _, ok := o.checkpoints[key]; ok {
		delete(o.checkpoints, key)
		o.saveCheckpointsLocked()
	}
}

// unfinishedLocked returns the sync to continue, or false when the request needs a new one.
func (o *Orchestrator) unfinishedLocked(key string, acc config.Account, full bool) (checkpoint, bool) {
	cp, ok := o.checkpoints[key]
	return cp, ok && cp.Options == feedOptions(acc) && (cp.Full || !full)
}

// keepCheckpoint saves cp unless the target was reset, which asks for the whole feed again.
func (o *Orchestrator) keepCheckpoint(t *target, key string, cp checkpoint) {
	o.mu.Lock()
	defer o.unlockAndPersist()
	if o.targets[key] == t && !t.resyncAgain {
		o.checkpoints[key] = cp
		o.saveCheckpointsLocked()
	}
}

// scrapeFeed runs one sync and returns the new watermark. The watermark can move even when the sync failed.
func (o *Orchestrator) scrapeFeed(ctx context.Context, t *target, st scraper.Target, opts scraper.Options, cp checkpoint) (time.Time, error) {
	key := taskKey(t.Platform, t.Username)
	watermark := opts.LastSync
	var newsErr error
	if cp.Cursor != "" {
		news := opts
		news.LastSync, news.ForceFull, news.MaxPosts = cp.Head, false, 0
		started := time.Now()
		newsErr = o.scrape(ctx, st, news)
		if ctx.Err() != nil || errors.Is(newsErr, scraper.ErrRateLimited) || errors.Is(newsErr, scraper.ErrAuthExpired) || errors.Is(newsErr, scraper.ErrNoSession) {
			return watermark, cmp.Or(newsErr, ctx.Err())
		}
		if newsErr == nil {
			cp.Head = started
			o.keepCheckpoint(t, key, cp)
		}
		opts.Resume = cp.Progress
	} else {
		cp.Head = time.Now()
		if cp.Full {
			// remembered from the start, so that an early failure does not turn a full sync into a short one
			o.keepCheckpoint(t, key, cp)
		}
	}

	from := cp.Cursor
	reached := from
	head, full, options, stalls := cp.Head, cp.Full, cp.Options, cp.Stalls
	opts.OnPage = func(p scraper.Progress) {
		reached = p.Cursor
		o.keepCheckpoint(t, key, checkpoint{Progress: p, Head: head, Full: full, Options: options})
	}
	err := o.scrape(ctx, st, opts)
	if err == nil {
		err = ctx.Err()
	}
	if err == nil {
		return head, newsErr
	}
	if reached == from && (full || from != "") && ctx.Err() == nil && !errors.Is(err, scraper.ErrRateLimited) && !errors.Is(err, scraper.ErrAuthExpired) && !errors.Is(err, scraper.ErrNoSession) {
		cp.Stalls = stalls + 1
		o.mu.Lock()
		if _, ok := o.checkpoints[key]; ok && cp.Stalls >= maxStalls {
			slog.Warn("The unfinished sync does not move on, dropping its position", "user", t.Username, "platform", t.Platform)
			o.dropCheckpointLocked(key)
		} else if ok {
			o.checkpoints[key] = cp
			o.saveCheckpointsLocked()
		}
		o.unlockAndPersist()
	}
	return watermark, err
}

func (o *Orchestrator) pruneCheckpointsLocked(current map[string]bool) {
	known := len(o.checkpoints)
	maps.DeleteFunc(o.checkpoints, func(key string, _ checkpoint) bool { return !current[key] })
	if len(o.checkpoints) != known {
		o.saveCheckpointsLocked()
	}
}
