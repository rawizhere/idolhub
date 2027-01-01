package scraper

import (
	"context"
	"fmt"
	"slices"
	"strings"
	"time"

	"idolhub/internal/library"
	"idolhub/internal/store"
)

type Target struct {
	Username       string
	Platform       string
	SaveText       bool
	SkipRetweets   bool
	Filters        []string
	DownloadPhotos bool
	DownloadVideos bool
}

func (t Target) wants(video bool) bool {
	if video {
		return t.DownloadVideos
	}
	return t.DownloadPhotos
}

// MatchesFilters reports whether a post is kept: no filters keep everything, otherwise the text must contain one, case-insensitively.
func MatchesFilters(text string, filters []string) bool {
	text = strings.ToLower(text)
	return len(filters) == 0 || slices.ContainsFunc(filters, func(f string) bool { return strings.Contains(text, strings.ToLower(f)) })
}

type Session struct {
	Cookies string
	// SidecarURL routes Instagram requests through the browser sidecar, which holds its own session.
	SidecarURL string
}

type Options struct {
	Session       Session
	LastSync      time.Time
	ForceFull     bool
	OnProgress    func(pct int)
	ThumbnailsDir string
	Posts         *store.PostStore
	Originals     *store.OriginalStore
	// Since is the oldest post date a sync fetches; zero means unbounded.
	Since time.Time
	// MaxPosts caps the number of posts taken; the orchestrator only sets it when there is no watermark.
	MaxPosts int
	// Resume continues an interrupted sync; OnPage reports each new place to continue from.
	Resume Progress
	OnPage func(Progress)
}

// lateBy is how far behind the watermark a sync still looks: a post can show up in the feed after its own timestamp.
const lateBy = 10 * time.Minute

// cutoff is the date before which a scrape stops: the later of the watermark and the account's Since bound.
func (o Options) cutoff() time.Time {
	if o.LastSync.IsZero() {
		return o.Since
	}
	if last := o.LastSync.Add(-lateBy); last.After(o.Since) {
		return last
	}
	return o.Since
}

func openFiles(t Target, opts Options) (library.Target, error) {
	files, err := library.Open(t.Platform, t.Username, opts.ThumbnailsDir)
	if err != nil {
		return files, err
	}
	if err := files.Prepare(); err != nil {
		return files, fmt.Errorf("create media folder: %w", err)
	}
	return files, nil
}

func (o Options) savePost(ctx context.Context, t Target, p store.Post) error {
	p.Platform, p.Username = t.Platform, t.Username
	return o.Posts.UpsertPost(ctx, p)
}
