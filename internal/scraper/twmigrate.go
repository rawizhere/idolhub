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
	"idolhub/internal/library"
	"idolhub/internal/store"
)

const twitterOrigMigrationKey = "twitter_orig_photos_migrated"

type twOrigJob struct {
	name string
	url  string
}

// twOrigBatch is how many photos are replaced before a waiting sync gets its turn.
const twOrigBatch = 100

// MigrateTwitterOrigPhotos upgrades previously downloaded Twitter photos to name=orig once per account.
func MigrateTwitterOrigPhotos(ctx context.Context, settings *store.SettingsStore, thumbsDir string, guard library.Guard, onAccountDone func(platform, username string)) {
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

	transport := http.DefaultTransport.(*http.Transport).Clone()
	transport.ResponseHeaderTimeout = 45 * time.Second
	client := &http.Client{Transport: transport, Timeout: 5 * time.Minute}

	allDone := true
	for _, t := range library.Accounts("twitter", thumbsDir) {
		if ctx.Err() != nil {
			allDone = false
			break
		}
		username := t.Username
		if doneAccounts[username] {
			continue
		}

		jobs := collectTwitterOrigJobs(t)
		if len(jobs) == 0 {
			doneAccounts[username] = true
			saveTwitterOrigProgress(ctx, settings, doneAccounts)
			continue
		}

		log := slog.With("user", username, "platform", t.Platform)
		log.Info("Upgrading existing Twitter photos to orig", "files", len(jobs))
		upgrade := func(ctx context.Context, j twOrigJob) download.Result {
			// deleted or renamed since the scan
			if _, err := os.Stat(t.Path(j.name)); err != nil {
				return download.Skipped
			}
			downloaded, err := download.File(ctx, client, j.url, t.Path(j.name), download.FileOpts{
				Header: http.Header{"User-Agent": []string{browser.UA}},
				Jitter: 200 * time.Millisecond,
				Force:  true,
			})
			if err != nil {
				if download.Gone(err) {
					log.Debug("Twitter orig migration: media gone, keeping existing file", "file", j.name)
					return download.Skipped
				}
				log.Warn("Twitter orig migration: download failed", "file", j.name, "error", err)
				return download.Failed
			}
			if !downloaded {
				return download.Skipped
			}
			t.RefreshThumbnail(j.name)
			return download.Downloaded
		}
		var counts download.Counts
		for batch := range slices.Chunk(jobs, twOrigBatch) {
			err := guard(t.Platform, username, func() error {
				ch := make(chan twOrigJob, len(batch))
				for _, j := range batch {
					ch <- j
				}
				close(ch)
				c := download.Start(ctx, ch, 5, upgrade).Wait()
				counts.Downloaded += c.Downloaded
				counts.Skipped += c.Skipped
				counts.Failed += c.Failed
				return nil
			})
			// the guard fails only when the app shuts down
			if err != nil {
				break
			}
		}
		log.Info("Twitter orig migration finished for account", "upgraded", counts.Downloaded, "skipped", counts.Skipped, "failed", counts.Failed)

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

func collectTwitterOrigJobs(t library.Target) []twOrigJob {
	var jobs []twOrigJob
	for _, f := range t.Files() {
		if base, ok := twitterMediaBase(f.Name); ok {
			jobs = append(jobs, twOrigJob{name: f.Name, url: "https://pbs.twimg.com/media/" + base + "?name=orig"})
		}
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
