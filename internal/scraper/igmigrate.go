package scraper

import (
	"context"
	"log/slog"
	"maps"
	"net/url"
	"path"
	"slices"
	"strings"
	"time"

	"idolhub/internal/library"
	"idolhub/internal/store"
)

// dateLen is the length of the <date>_ prefix of media file names.
var dateLen = len(datePrefix(time.Time{}))

// MigrateInstagramVideoNames moves the Instagram library to media-id video names. For every stored post with a single
// video, the file its post_media row points at (or, when that url was never downloaded, the newest CDN-token copy of
// the post) is renamed <date>_<post id>.mp4 and the row follows; then every
// CDN-token video that no row points at, but that shares its date with one a row does point at, is a re-download of
// that post and moves to downloads/.duplicates. Carousels with several videos keep their names (unlinked rows are
// pointed at the post's copies when the counts match) until a sync fetches
// them under slide ids, after which the next run moves their old copies away. Safe to run on every start.
// It returns the accounts whose files changed, for the gallery cache.
func MigrateInstagramVideoNames(ctx context.Context, posts *store.PostStore, thumbsDir string) []string {
	var changed []string
	for _, t := range library.Accounts("instagram", thumbsDir) {
		fixed, moved, err := migrateIgAccount(ctx, posts, t)
		if err != nil {
			slog.Warn("Instagram video name migration failed", "user", t.Username, "platform", t.Platform, "error", err)
		}
		if fixed+moved > 0 {
			changed = append(changed, t.Username)
			slog.Info("Instagram video name migration", "user", t.Username, "platform", t.Platform, "fixed", fixed, "duplicates_moved", moved)
		}
	}
	return changed
}

func migrateIgAccount(ctx context.Context, posts *store.PostStore, t library.Target) (fixed, moved int, err error) {
	files := map[string]bool{}
	for _, name := range t.Names() {
		files[name] = true
	}
	rows, err := posts.ListByAccount(ctx, "instagram", t.Username, 100000)
	if err != nil {
		return 0, 0, err
	}

	referenced := map[string]bool{}
	for _, p := range rows {
		prefix := datePrefix(p.PostedAt)
		var videos []store.PostMedia
		for _, m := range p.Media {
			if m.Kind == "video" {
				videos = append(videos, m)
			}
		}
		resolved := make([]string, len(videos))
		allMissing := true
		for i, m := range videos {
			resolved[i] = igMediaFile(files, prefix, m)
			allMissing = allMissing && resolved[i] == ""
		}
		// Rows whose rotated url was never fetched leave the post's older copies unlinked. Pair them up when nothing
		// else can be meant: the newest copy for a lone video, one copy per row when the counts match.
		if allMissing {
			legacy := igLegacyVideos(t.Dir(), slices.Collect(maps.Keys(files)), prefix)
			switch {
			case len(videos) == 1 && len(legacy) > 0:
				resolved[0] = legacy[len(legacy)-1]
			case len(videos) > 1 && len(legacy) == len(videos):
				copy(resolved, legacy)
			}
		}
		for i, m := range videos {
			name := resolved[i]
			if name == "" {
				continue
			}
			newURL := ""
			if want := prefix + p.ExternalID + ".mp4"; len(videos) == 1 && name != want && !files[want] {
				if err := t.RenameFile(name, want); err != nil {
					slog.Warn("Failed to rename Instagram video", "user", t.Username, "platform", t.Platform, "file", name, "error", err)
				} else {
					delete(files, name)
					files[want] = true
					name, newURL = want, p.ExternalID+".mp4"
				}
			} else if allMissing {
				newURL = name[dateLen:]
			}
			if newURL != "" && (newURL != m.URL || name != m.File) {
				if err := posts.RenameMedia(ctx, p.ID, m.URL, newURL, name); err != nil {
					return fixed, moved, err
				}
				fixed++
			}
			referenced[name] = true
		}
	}

	twinDates := map[string]bool{}
	for name := range referenced {
		if len(name) > dateLen {
			twinDates[name[:dateLen]] = true
		}
	}
	for name := range files {
		if referenced[name] || len(name) <= dateLen {
			continue
		}
		prefix := name[:dateLen]
		if !twinDates[prefix] || len(igLegacyVideos(t.Dir(), []string{name}, prefix)) == 0 {
			continue
		}
		if err := t.SetDuplicateAside(name); err != nil {
			slog.Warn("Failed to move duplicate Instagram video", "user", t.Username, "platform", t.Platform, "file", name, "error", err)
			continue
		}
		moved++
	}
	return fixed, moved, nil
}

// igMediaFile finds the local file of a post_media row: the stored name, or else a file that carries the url's base name.
func igMediaFile(files map[string]bool, prefix string, m store.PostMedia) string {
	if files[m.File] {
		return m.File
	}
	base := urlBase(m.URL)
	if base == "" {
		return ""
	}
	if files[prefix+base] {
		return prefix + base
	}
	for name := range files {
		if strings.Contains(name, base) {
			return name
		}
	}
	return ""
}

// urlBase is the last path segment of a media url, without the query.
func urlBase(raw string) string {
	u, err := url.Parse(raw)
	if err != nil {
		return ""
	}
	if base := path.Base(u.Path); base != "." && base != "/" {
		return base
	}
	return ""
}
