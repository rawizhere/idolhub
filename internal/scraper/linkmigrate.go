package scraper

import (
	"context"
	"log/slog"
	"strings"

	"idolhub/internal/library"
	"idolhub/internal/store"
)

const (
	videoSuffix = "_video.mp4"
	// oldVideoSuffix marks the one file earlier builds kept of a tweet with several videos; it may be any of them.
	oldVideoSuffix = "_video_old.mp4"
)

// LinkPostFiles fills in missing file names of post media, on every start. It calls resync for accounts that lost videos.
func LinkPostFiles(ctx context.Context, posts *store.PostStore, thumbsDir string, resync func(platform, username string)) {
	for _, p := range platforms {
		for _, t := range library.Accounts(p.Name, thumbsDir) {
			linked, err := linkAccountFiles(ctx, posts, t, func() { resync(t.Platform, t.Username) })
			if err != nil {
				slog.Warn("Failed to link posts to their files", "user", t.Username, "platform", t.Platform, "error", err)
			}
			if linked > 0 {
				slog.Info("Linked posts to their files", "user", t.Username, "platform", t.Platform, "linked", linked)
			}
		}
	}
}

func linkAccountFiles(ctx context.Context, posts *store.PostStore, t library.Target, resync func()) (int, error) {
	if err := retireOldVideos(ctx, posts, t); err != nil {
		return 0, err
	}
	unlinked, err := posts.ListUnlinked(ctx, t.Platform, t.Username)
	if err != nil || len(unlinked) == 0 {
		return 0, err
	}
	find := newFileFinder(t)
	markOldVideos(t, unlinked, find, resync)
	linked := 0
	for _, p := range unlinked {
		used := map[string]bool{}
		for _, m := range p.Media {
			used[m.File] = true
		}
		videos := 0
		for _, m := range p.Media {
			if m.Kind == "video" || m.Kind == "gif" {
				videos++
			}
			if m.File != "" || m.Kind == "youtube" {
				continue
			}
			file := find.file(p, m, videos)
			// two rows of one post never share a file
			if file == "" || used[file] {
				continue
			}
			used[file] = true
			if err := posts.LinkMedia(ctx, p.ID, m.URL, file); err != nil {
				return linked, err
			}
			linked++
		}
	}
	return linked, nil
}

// markOldVideos renames the only saved video of tweets that had several, so a full sync can fetch them all.
func markOldVideos(t library.Target, unlinked []store.Post, find fileFinder, resync func()) {
	requested := false
	for _, p := range unlinked {
		videos := 0
		for _, m := range p.Media {
			if m.Kind == "video" || m.Kind == "gif" {
				videos++
			}
		}
		name, ok := find.bySuffix[p.ExternalID+videoSuffix]
		_, fetched := find.bySuffix[p.ExternalID+tweetVideoSuffix(2)]
		// already marked: the file is the first video of an unfinished full sync
		_, marked := find.bySuffix[p.ExternalID+oldVideoSuffix]
		if videos < 2 || !ok || fetched || marked {
			continue
		}
		// before the rename: a crash in between must not lose the request
		if !requested {
			resync()
			requested = true
		}
		old := strings.TrimSuffix(name, videoSuffix) + oldVideoSuffix
		if err := t.RenameFile(name, old); err != nil {
			slog.Warn("Failed to rename an old tweet video", "user", t.Username, "platform", t.Platform, "file", name, "error", err)
			continue
		}
		delete(find.bySuffix, p.ExternalID+videoSuffix)
		find.bySuffix[p.ExternalID+oldVideoSuffix] = old
	}
}

// retireOldVideos sets a marked video aside once a sync has fetched the videos of its tweet.
func retireOldVideos(ctx context.Context, posts *store.PostStore, t library.Target) error {
	names := map[string]bool{}
	for _, name := range t.Names() {
		names[name] = true
	}
	for name := range names {
		base, ok := strings.CutSuffix(name, oldVideoSuffix)
		if !ok || !names[base+videoSuffix] || !names[base+tweetVideoSuffix(2)] {
			continue
		}
		// a sync without post text leaves the row on the old file
		if err := posts.UnlinkFile(ctx, t.Platform, t.Username, name); err != nil {
			return err
		}
		if err := t.SetDuplicateAside(name); err != nil {
			slog.Warn("Failed to set an old tweet video aside", "user", t.Username, "platform", t.Platform, "file", name, "error", err)
		}
	}
	return nil
}

// fileFinder matches old post rows to files by the names earlier builds used.
type fileFinder struct {
	names map[string]bool
	// videos maps the ids of yt-dlp videos to their files.
	videos map[string]string
	// bySuffix indexes files by the part of the name after the date.
	bySuffix map[string]string
}

func newFileFinder(t library.Target) fileFinder {
	f := fileFinder{names: map[string]bool{}, bySuffix: map[string]string{}, videos: videoFiles(t)}
	for _, name := range t.Names() {
		f.names[name] = true
		f.bySuffix[nameAfterDate(name)] = name
	}
	return f
}

// file returns the file of a media row, or "". nthVideo is the row's place among the videos of its post.
func (f fileFinder) file(p store.Post, m store.PostMedia, nthVideo int) string {
	if name, ok := f.videos[p.ExternalID]; ok {
		return name
	}
	if m.Kind != "photo" {
		for _, suffix := range []string{tweetVideoSuffix(nthVideo), oldVideoSuffix} {
			if name, ok := f.bySuffix[p.ExternalID+suffix]; ok {
				return name
			}
		}
	}
	base := urlBase(m.URL)
	if base == "" {
		return ""
	}
	if name := datePrefix(p.PostedAt) + base; f.names[name] {
		return name
	}
	// a CDN name without an extension got one when it was saved
	for _, ext := range []string{"", ".mp4", ".jpg"} {
		if name, ok := f.bySuffix[base+ext]; ok {
			return name
		}
	}
	return ""
}

// nameAfterDate cuts the date prefix, or the placeholder used when the date was unknown.
func nameAfterDate(name string) string {
	if rest, ok := strings.CutPrefix(name, "unknown_date_"); ok {
		return rest
	}
	if len(name) > dateLen && name[4] == '-' && name[7] == '-' && name[10] == '_' && name[13] == '-' && name[16] == '-' && name[dateLen-1] == '_' {
		return name[dateLen:]
	}
	return name
}
