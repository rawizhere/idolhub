package scraper

import (
	"context"
	"errors"
	"fmt"
	"io/fs"
	"log/slog"
	"os"
	"sync/atomic"

	"idolhub/internal/download"
	"idolhub/internal/library"
	"idolhub/internal/store"
)

const (
	originalWorkers = 3
	// originalAttempts is how many starts try a video that tikwm cannot deliver.
	originalAttempts = 3
	// tikwmGiveUp failures in a row mean that the service is down, not that the videos are gone.
	tikwmGiveUp = 10
	// tikwmReserve requests of the daily quota stay for new videos.
	tikwmReserve = 500
	// upgradeFreeSpace must stay on the disk after a download.
	upgradeFreeSpace  = 2 << 30
	upgradesPerReload = 50
)

// saveTikTokOriginals downloads new videos through tikwm and returns the ids that are left for yt-dlp.
func saveTikTokOriginals(ctx context.Context, files library.Target, originals *store.OriginalStore, ids []string, onDone func(done int)) []string {
	if len(ids) == 0 {
		return nil
	}
	client := newTikwm()
	defer client.close()
	log := slog.With("user", files.Username, "platform", files.Platform)

	jobs := make(chan int, len(ids))
	for i := range ids {
		jobs <- i
	}
	close(jobs)
	saved := make([]bool, len(ids))
	var failures, done atomic.Int32
	counts := download.Start(ctx, jobs, originalWorkers, func(ctx context.Context, i int) download.Result {
		defer func() { onDone(int(done.Add(1))) }()
		id := ids[i]
		// a record of an earlier copy says nothing about the file that comes now
		if err := originals.Forget(ctx, id); err != nil {
			log.Warn("Failed to reset the original state", "video", id, "error", err)
		}
		if failures.Load() >= tikwmGiveUp {
			return download.Skipped
		}
		if err := client.saveNew(ctx, files, id); err != nil {
			if ctx.Err() != nil {
				return download.Failed
			}
			if errors.Is(err, errTikwmLimit) {
				failures.Store(tikwmGiveUp)
			} else {
				failures.Add(1)
			}
			log.Warn("No TikTok original, falling back to yt-dlp", "video", id, "error", err)
			return download.Failed
		}
		failures.Store(0)
		saved[i] = true
		// the file is in place, so its record must survive a cancelled sync
		if err := originals.Set(context.WithoutCancel(ctx), id, store.OriginalSaved); err != nil {
			log.Warn("Failed to record a TikTok original", "video", id, "error", err)
		}
		return download.Downloaded
	}).Wait()
	log.Info("Downloaded TikTok originals", "saved", counts.Downloaded, "left_for_ytdlp", len(ids)-int(counts.Downloaded))

	var left []string
	for i, id := range ids {
		if !saved[i] {
			left = append(left, id)
		}
	}
	return left
}

// errStopUpgrade ends the migration until the next start.
var errStopUpgrade = errors.New("stopped until the next start")

type originalUpgrade struct {
	client    *tikwm
	originals *store.OriginalStore
	guard     library.Guard
}

// MigrateTikTokOriginals replaces archived TikTok videos with their original uploads where those are better. It remembers every checked video, so it continues after a restart. onChanged runs after files of an account changed.
func MigrateTikTokOriginals(ctx context.Context, originals *store.OriginalStore, thumbsDir string, guard library.Guard, onChanged func(platform, username string)) {
	u := originalUpgrade{client: newTikwm(), originals: originals, guard: guard}
	defer u.client.close()
	for _, t := range library.Accounts("tiktok", thumbsDir) {
		if err := u.account(ctx, t, func() { onChanged(t.Platform, t.Username) }); err != nil {
			if ctx.Err() == nil {
				slog.Warn("TikTok original migration stopped", "user", t.Username, "platform", t.Platform, "error", err)
			}
			return
		}
	}
	slog.Info("TikTok original migration finished")
}

func (u originalUpgrade) account(ctx context.Context, t library.Target, onChanged func()) error {
	log := slog.With("user", t.Username, "platform", t.Platform)
	type job struct{ name, id string }
	var jobs []job
	for _, name := range t.Names() {
		id, ext, ok := library.VideoID(t.Platform, name)
		if !ok || ext != "mp4" {
			continue
		}
		state, err := u.originals.Get(ctx, id)
		if err != nil {
			return err
		}
		if state.State == "" || state.State == store.OriginalFailed && state.Attempts < originalAttempts {
			jobs = append(jobs, job{name, id})
		}
	}
	if len(jobs) == 0 {
		return nil
	}
	log.Info("Upgrading TikTok videos to originals", "files", len(jobs))

	upgraded, kept, failed, failures, unseen := 0, 0, 0, 0, 0
	var grown int64
	defer func() {
		if unseen > 0 {
			onChanged()
		}
		log.Info("TikTok original migration finished for account", "upgraded", upgraded, "kept", kept, "failed", failed, "grown_bytes", grown)
	}()
	for i, j := range jobs {
		growth, state, err := u.video(ctx, t, j.name, j.id)
		if ctx.Err() != nil && state != store.OriginalSaved {
			return ctx.Err()
		}
		if errors.Is(err, errStopUpgrade) || errors.Is(err, errTikwmLimit) || errors.Is(err, library.ErrUnavailable) {
			return err
		}
		// the user deleted it or a sync changed it, which says nothing about tikwm
		if errors.Is(err, fs.ErrNotExist) || errors.Is(err, library.ErrChanged) {
			if err := library.CheckDisk(); err != nil {
				return err
			}
			continue
		}
		progress := fmt.Sprintf("%d/%d", i+1, len(jobs))
		switch {
		case err != nil:
			failed++
			failures++
			log.Warn("Kept the old TikTok video, no usable original", "file", j.name, "progress", progress, "error", err)
			if errors.Is(err, errOriginalMissing) {
				if err := u.originals.Set(ctx, j.id, store.OriginalFailed); err != nil {
					return err
				}
			}
			if failures >= tikwmGiveUp {
				return fmt.Errorf("%w: %d failures in a row", errStopUpgrade, failures)
			}
			continue
		case state == store.OriginalSaved:
			upgraded++
			unseen++
			grown += growth
			log.Info("Upgraded a TikTok video to the original", "file", j.name, "progress", progress, "grown_bytes", growth)
		default:
			kept++
		}
		failures = 0
		if unseen >= upgradesPerReload {
			onChanged()
			unseen = 0
		}
	}
	return nil
}

// video upgrades one file and records the outcome. The old file stays untouched unless the new one is whole, the same video and better.
func (u originalUpgrade) video(ctx context.Context, t library.Target, name, id string) (growth int64, state store.OriginalState, err error) {
	if left := u.client.remaining.Load(); left >= 0 && left < tikwmReserve {
		return 0, "", fmt.Errorf("%w: %d requests left", errTikwmLimit, left)
	}
	examined, err := t.Stat(name)
	if err != nil {
		return 0, "", err
	}
	old, err := probeVideo(ctx, t.Path(name))
	if err != nil {
		return 0, "", fmt.Errorf("probe the old file: %w", err)
	}
	file, err := u.client.find(ctx, t.Username, id)
	if err != nil {
		return 0, "", err
	}
	// a crash after the rename leaves the original in place without a record
	if file.Size > 0 && file.Size == examined.Size() {
		return 0, store.OriginalNotBetter, u.originals.Set(ctx, id, store.OriginalSaved)
	}
	if free := library.FreeBytes(); free > 0 && free-file.Size < upgradeFreeSpace {
		return 0, "", fmt.Errorf("%w: the disk is almost full", errStopUpgrade)
	}
	dir, err := t.TempDir()
	if err != nil {
		return 0, "", err
	}
	defer func() { _ = os.RemoveAll(dir) }()
	path, info, err := u.client.fetch(ctx, file, dir)
	if err != nil {
		return 0, "", err
	}
	if reason := sameVideo(old, info); reason != "" {
		return 0, "", fmt.Errorf("%w: %s", errOriginalMissing, reason)
	}
	if !betterVideo(old, info) {
		return 0, store.OriginalNotBetter, u.originals.Set(ctx, id, store.OriginalNotBetter)
	}
	fetched, err := os.Stat(path)
	if err != nil {
		return 0, "", err
	}
	err = u.guard(t.Platform, t.Username, func() error {
		if err := t.Replace(path, name, examined); err != nil {
			return err
		}
		if err := t.RefreshThumbnail(name); err != nil {
			slog.Warn("Failed to refresh a preview", "user", t.Username, "platform", t.Platform, "file", name, "error", err)
		}
		if err := u.originals.Set(context.WithoutCancel(ctx), id, store.OriginalSaved); err != nil {
			slog.Warn("Failed to record a TikTok original", "user", t.Username, "platform", t.Platform, "file", name, "error", err)
		}
		return nil
	})
	if err != nil {
		return 0, "", err
	}
	return fetched.Size() - examined.Size(), store.OriginalSaved, nil
}
