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
	originalWorkers  = 3
	originalAttempts = 3
	tikwmGiveUp      = 10
	// tikwmReserve requests of the daily quota stay for new videos.
	tikwmReserve      = 500
	upgradeFreeSpace  = 2 << 30
	upgradesPerReload = 50
)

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
	var limited atomic.Bool
	counts := download.Start(ctx, jobs, originalWorkers, func(ctx context.Context, i int) download.Result {
		defer func() { onDone(int(done.Add(1))) }()
		id := ids[i]
		forget := func() {
			if err := originals.Forget(context.WithoutCancel(ctx), id); err != nil {
				log.Warn("Failed to reset the original state", "video", id, "error", err)
			}
		}
		retryLater := func() {
			forget()
			if err := originals.Set(context.WithoutCancel(ctx), id, store.OriginalFailed); err != nil {
				log.Warn("Failed to record a TikTok original", "video", id, "error", err)
			}
		}
		forget()
		if limited.Load() || failures.Load() >= tikwmGiveUp {
			retryLater()
			return download.Skipped
		}
		if err := originals.Set(ctx, id, store.OriginalPending); err != nil {
			log.Warn("Failed to record a TikTok original", "video", id, "error", err)
			return download.Failed
		}
		if err := client.saveNew(ctx, files, id); err != nil {
			if ctx.Err() != nil {
				forget()
				return download.Failed
			}
			retryLater()
			if errors.Is(err, errTikwmLimit) {
				limited.Store(true)
			} else {
				failures.Add(1)
			}
			log.Warn("No TikTok original, falling back to yt-dlp", "video", id, "error", err)
			return download.Failed
		}
		failures.Store(0)
		saved[i] = true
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

var errStopUpgrade = errors.New("stopped until the next start")

type originalUpgrade struct {
	client    *tikwm
	originals *store.OriginalStore
	guard     library.Guard
	// seenOnly leaves out the videos that were never looked up.
	seenOnly bool
	// retries counts the videos that the next start tries again.
	retries int
}

type upgradeJob struct {
	name, id string
	known    store.Original
}

// retryTikTokOriginals looks again for the originals that earlier syncs could not get. The caller must be the running sync of the account.
func retryTikTokOriginals(ctx context.Context, files library.Target, originals *store.OriginalStore) {
	u := &originalUpgrade{client: newTikwm(), originals: originals, seenOnly: true, guard: func(_, _ string, fn func() error) error {
		if err := library.CheckDisk(); err != nil {
			return err
		}
		return fn()
	}}
	defer u.client.close()
	if err := u.account(ctx, files, func() {}); err != nil && ctx.Err() == nil {
		slog.Warn("Stopped retrying TikTok originals", "user", files.Username, "platform", files.Platform, "error", err)
	}
}

// MigrateTikTokOriginals replaces archived TikTok videos with their original uploads where those are better. It remembers every checked video, so it continues after a restart. onChanged runs after files of an account changed.
func MigrateTikTokOriginals(ctx context.Context, originals *store.OriginalStore, thumbsDir string, guard library.Guard, onChanged func(platform, username string)) {
	u := &originalUpgrade{client: newTikwm(), originals: originals, guard: guard}
	defer u.client.close()
	for _, t := range library.Accounts("tiktok", thumbsDir) {
		if err := u.account(ctx, t, func() { onChanged(t.Platform, t.Username) }); err != nil {
			if ctx.Err() == nil {
				slog.Warn("TikTok original migration stopped", "user", t.Username, "platform", t.Platform, "error", err)
			}
			return
		}
	}
	if err := library.CheckDisk(); err != nil {
		slog.Warn("TikTok original migration stopped", "error", err)
		return
	}
	if u.retries > 0 {
		slog.Info("TikTok original migration tries the remaining videos again at the next start", "videos", u.retries)
		return
	}
	slog.Info("TikTok original migration finished")
}

func (u *originalUpgrade) account(ctx context.Context, t library.Target, onChanged func()) error {
	log := slog.With("user", t.Username, "platform", t.Platform)
	var jobs []upgradeJob
	for _, name := range t.Names() {
		id, ext, ok := library.VideoID(t.Platform, name)
		if !ok || ext != "mp4" {
			continue
		}
		known, err := u.originals.Get(ctx, id)
		if err != nil {
			return err
		}
		if known.State == "" && !u.seenOnly || known.State == store.OriginalPending || known.State == store.OriginalFailed && known.Attempts < originalAttempts {
			jobs = append(jobs, upgradeJob{name, id, known})
		}
	}
	if len(jobs) == 0 {
		return nil
	}
	log.Info("Upgrading TikTok videos to originals", "files", len(jobs))

	upgraded, kept, failedTotal, consecutiveFailures, pendingRefresh := 0, 0, 0, 0, 0
	var grown int64
	defer func() {
		if pendingRefresh > 0 {
			onChanged()
		}
		log.Info("Finished upgrading TikTok videos", "upgraded", upgraded, "kept", kept, "failed", failedTotal, "grown_bytes", grown)
	}()
	for i, j := range jobs {
		growth, state, err := u.video(ctx, t, j)
		if ctx.Err() != nil && state != store.OriginalSaved {
			return ctx.Err()
		}
		if errors.Is(err, errStopUpgrade) || errors.Is(err, errTikwmLimit) || errors.Is(err, library.ErrUnavailable) {
			return err
		}
		if errors.Is(err, fs.ErrNotExist) || errors.Is(err, library.ErrChanged) {
			if err := library.CheckDisk(); err != nil {
				return err
			}
			continue
		}
		progress := fmt.Sprintf("%d/%d", i+1, len(jobs))
		switch {
		case err != nil:
			failedTotal++
			consecutiveFailures++
			log.Warn("Kept the old TikTok video, no usable original", "file", j.name, "progress", progress, "error", err)
			if errors.Is(err, errOriginalMissing) {
				if err := u.record(ctx, t, j, store.OriginalFailed); err != nil {
					return err
				}
			}
			if !errors.Is(err, errOriginalMissing) || j.known.Attempts+1 < originalAttempts {
				u.retries++
			}
			if consecutiveFailures >= tikwmGiveUp {
				return fmt.Errorf("%w: %d failures in a row", errStopUpgrade, consecutiveFailures)
			}
			continue
		case state == store.OriginalSaved:
			upgraded++
			pendingRefresh++
			grown += growth
			log.Info("Upgraded a TikTok video to the original", "file", j.name, "progress", progress, "grown_bytes", growth)
		default:
			kept++
		}
		consecutiveFailures = 0
		if pendingRefresh >= upgradesPerReload {
			onChanged()
			pendingRefresh = 0
		}
	}
	return nil
}

// record saves an outcome unless a sync has stored the video again since the job was made.
func (u *originalUpgrade) record(ctx context.Context, t library.Target, j upgradeJob, state store.OriginalState) error {
	return u.guard(t.Platform, t.Username, func() error {
		if now, err := u.originals.Get(ctx, j.id); err != nil || now != j.known {
			return err
		}
		return u.originals.Set(ctx, j.id, state)
	})
}

func (u *originalUpgrade) video(ctx context.Context, t library.Target, j upgradeJob) (growth int64, state store.OriginalState, err error) {
	name, id := j.name, j.id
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
	finish := func() {
		if err := t.RefreshThumbnail(name); err != nil {
			slog.Warn("Failed to refresh a preview", "user", t.Username, "platform", t.Platform, "file", name, "error", err)
		}
		if err := u.originals.Set(context.WithoutCancel(ctx), id, store.OriginalSaved); err != nil {
			slog.Warn("Failed to record a TikTok original", "user", t.Username, "platform", t.Platform, "file", name, "error", err)
		}
	}
	replacedBeforeCrash := j.known.State == store.OriginalPending && file.Size > 0 && file.Size == examined.Size()
	if replacedBeforeCrash {
		err := u.guard(t.Platform, t.Username, func() error {
			finish()
			return nil
		})
		return 0, store.OriginalSaved, err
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
	if reason := videoMismatch(old, info); reason != "" {
		return 0, "", fmt.Errorf("%w: %s", errOriginalMissing, reason)
	}
	if !betterVideo(old, info) {
		return 0, store.OriginalNotBetter, u.record(ctx, t, j, store.OriginalNotBetter)
	}
	similarity, err := compareContent(ctx, t.Path(name), path)
	if err != nil {
		return 0, "", fmt.Errorf("%w: %w", errOriginalMissing, err)
	}
	if similarity < minSimilarity {
		return 0, "", fmt.Errorf("%w: it shows something else, similarity %.2f", errOriginalMissing, similarity)
	}
	fetched, err := os.Stat(path)
	if err != nil {
		return 0, "", err
	}
	err = u.guard(t.Platform, t.Username, func() error {
		if err := u.originals.Set(ctx, id, store.OriginalPending); err != nil {
			return err
		}
		if err := t.Replace(path, name, examined); err != nil {
			return err
		}
		finish()
		return nil
	})
	if err != nil {
		return 0, "", err
	}
	return fetched.Size() - examined.Size(), store.OriginalSaved, nil
}
