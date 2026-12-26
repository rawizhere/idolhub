package scraper

import (
	"context"
	"log/slog"
	"net/url"
	"path"
	"strings"
	"time"

	"idolhub/internal/library"
	"idolhub/internal/store"
)

var dateLen = len(datePrefix(time.Time{}))

func isIGLegacyVideo(rest string) bool {
	return strings.HasSuffix(rest, ".mp4") && !igIDName.MatchString(rest)
}

// MigrateInstagramVideoNames moves the Instagram library to media-id video names and returns changed usernames.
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
	legacyByPrefix := map[string][]string{}
	for _, name := range t.Names() {
		files[name] = true
		if len(name) > dateLen && isIGLegacyVideo(name[dateLen:]) {
			prefix := name[:dateLen]
			legacyByPrefix[prefix] = append(legacyByPrefix[prefix], name)
		}
	}
	rows, err := posts.ListByAccount(ctx, "instagram", t.Username, -1)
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
		// Pair unlinked rows with legacy copies sharing the post timestamp when unambiguous.
		if allMissing && len(legacyByPrefix[prefix]) > 0 {
			var active []string
			for _, cand := range legacyByPrefix[prefix] {
				if files[cand] {
					active = append(active, cand)
				}
			}
			legacy := igLegacyVideos(t.Dir(), active, prefix)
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
		if !twinDates[prefix] || !isIGLegacyVideo(name[dateLen:]) {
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
