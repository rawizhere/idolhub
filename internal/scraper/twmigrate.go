package scraper

import (
	"context"
	"encoding/json"
	"errors"
	"log/slog"
	"maps"
	"net/http"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"time"

	"idolhub/internal/browser"
	"idolhub/internal/download"
	"idolhub/internal/store"
)

const twitterOrigMigrationKey = "twitter_orig_photos_migrated"

type twOrigJob struct {
	filePath string
	url      string
}

// MigrateTwitterOrigPhotos upgrades previously downloaded Twitter photos to name=orig once per account.
// It runs in the background so startup is not blocked, and skips accounts already recorded in settings.
func MigrateTwitterOrigPhotos(ctx context.Context, settings *store.SettingsStore, thumbsDir string, onAccountDone func(platform, username string)) {
	if settings == nil {
		return
	}
	raw, err := settings.Get(ctx, twitterOrigMigrationKey)
	if err == nil && raw == "done" {
		return
	}
	if err != nil && !errors.Is(err, store.ErrNotFound) {
		slog.Warn("Twitter orig migration: failed to read state", "error", err)
		return
	}

	doneAccounts := make(map[string]bool)
	if raw != "" {
		var list []string
		if err := json.Unmarshal([]byte(raw), &list); err == nil {
			for _, u := range list {
				doneAccounts[u] = true
			}
		}
	}

	root := filepath.Join(mediaRoot, "twitter")
	entries, err := os.ReadDir(root)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			_ = settings.Set(ctx, twitterOrigMigrationKey, "done")
		}
		return
	}

	transport := http.DefaultTransport.(*http.Transport).Clone()
	transport.ResponseHeaderTimeout = 45 * time.Second
	client := &http.Client{Transport: transport, Timeout: 5 * time.Minute}

	allDone := true
	for _, entry := range entries {
		if ctx.Err() != nil {
			allDone = false
			break
		}
		if !entry.IsDir() || strings.HasPrefix(entry.Name(), ".") {
			continue
		}
		username := entry.Name()
		if doneAccounts[username] {
			continue
		}

		dir := filepath.Join(root, username)
		jobs := collectTwitterOrigJobs(dir)
		if len(jobs) == 0 {
			doneAccounts[username] = true
			saveTwitterOrigProgress(ctx, settings, doneAccounts)
			continue
		}

		slog.Info("Upgrading existing Twitter photos to orig", "user", username, "files", len(jobs))
		ch := make(chan twOrigJob, len(jobs))
		for _, j := range jobs {
			ch <- j
		}
		close(ch)

		pool := download.Start(ctx, ch, 5, func(ctx context.Context, j twOrigJob) download.Result {
			downloaded, err := download.File(ctx, client, j.url, j.filePath, download.FileOpts{
				Header: http.Header{"User-Agent": []string{browser.UA}},
				Jitter: 200 * time.Millisecond,
				Force:  true,
			})
			if err != nil {
				if download.Gone(err) {
					slog.Debug("Twitter orig migration: media gone, keeping existing file", "file", j.filePath)
					return download.Skipped
				}
				slog.Warn("Twitter orig migration: download failed", "file", j.filePath, "error", err)
				return download.Failed
			}
			if !downloaded {
				return download.Skipped
			}
			if thumbsDir != "" {
				if dest := thumbDest(thumbsDir, j.filePath); dest != "" {
					_ = download.GenerateThumbnail(j.filePath, dest)
				}
			} else {
				download.ThumbnailAsync(j.filePath)
			}
			return download.Downloaded
		})
		counts := pool.Wait()
		slog.Info("Twitter orig migration finished for account", "user", username, "upgraded", counts.Downloaded, "skipped", counts.Skipped, "failed", counts.Failed)

		if counts.Downloaded > 0 && onAccountDone != nil {
			onAccountDone("twitter", username)
		}
		if counts.Failed == 0 && ctx.Err() == nil {
			doneAccounts[username] = true
			saveTwitterOrigProgress(ctx, settings, doneAccounts)
		} else {
			allDone = false
		}
	}

	if allDone && ctx.Err() == nil {
		if err := settings.Set(ctx, twitterOrigMigrationKey, "done"); err != nil {
			slog.Warn("Twitter orig migration: failed to mark done", "error", err)
		} else {
			slog.Info("Twitter orig photo migration completed for all accounts")
		}
	}
}

func saveTwitterOrigProgress(ctx context.Context, settings *store.SettingsStore, done map[string]bool) {
	b, _ := json.Marshal(slices.Sorted(maps.Keys(done)))
	if err := settings.Set(ctx, twitterOrigMigrationKey, string(b)); err != nil {
		slog.Warn("Twitter orig migration: failed to save progress", "error", err)
	}
}

func collectTwitterOrigJobs(accountDir string) []twOrigJob {
	entries, err := os.ReadDir(accountDir)
	if err != nil {
		return nil
	}
	var jobs []twOrigJob
	for _, e := range entries {
		if e.IsDir() || strings.HasPrefix(e.Name(), ".") {
			continue
		}
		mediaBase, ok := twitterMediaBase(e.Name())
		if !ok {
			continue
		}
		jobs = append(jobs, twOrigJob{
			filePath: filepath.Join(accountDir, e.Name()),
			url:      "https://pbs.twimg.com/media/" + mediaBase + "?name=orig",
		})
	}
	return jobs
}

func twitterMediaBase(filename string) (string, bool) {
	ext := strings.ToLower(filepath.Ext(filename))
	switch ext {
	case ".jpg", ".jpeg", ".png":
	default:
		return "", false
	}
	var rest string
	switch {
	case strings.HasPrefix(filename, "unknown_date_"):
		rest = strings.TrimPrefix(filename, "unknown_date_")
	case len(filename) > 20 && filename[4] == '-' && filename[7] == '-' && filename[10] == '_' && filename[13] == '-' && filename[16] == '-' && filename[19] == '_':
		rest = filename[20:]
	default:
		return "", false
	}
	if rest == "" || strings.Contains(rest, "/") {
		return "", false
	}
	return rest, true
}
