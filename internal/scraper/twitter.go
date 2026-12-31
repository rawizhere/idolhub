package scraper

import (
	"context"
	"fmt"
	"log/slog"
	"net/http"
	"net/url"
	"slices"
	"strconv"
	"strings"
	"time"

	"idolhub/internal/browser"
	"idolhub/internal/download"
	"idolhub/internal/library"
	"idolhub/internal/store"
	"idolhub/internal/xscraper"
)

type twitterItem struct {
	URL     string
	File    string
	TweetID string
	Kind    string
	page    *feedPage
}

func snowflakeToTime(tweetIDStr string) (time.Time, error) {
	tweetID, err := strconv.ParseInt(tweetIDStr, 10, 64)
	if err != nil {
		return time.Time{}, err
	}
	const epoch int64 = 1288834974657
	return time.UnixMilli((tweetID >> 22) + epoch).UTC(), nil
}

type tweetSource interface {
	GetTweets(ctx context.Context, screenName, cursor string, max int) <-chan *xscraper.TweetResult
	GetMediaTweets(ctx context.Context, screenName, cursor string, max int) <-chan *xscraper.TweetResult
}

// Tests replace both.
var (
	newTweetSource = func(cookies string) (tweetSource, error) { return xscraper.New(cookies) }
	twitterJitter  = 2 * time.Second
)

// twitterTimelineMax caps tweets read per sync.
const twitterTimelineMax = 20000

// twitterOldStopThreshold is how many consecutive old tweets stop pagination so pinned tweets and reply threads are not cut short.
const twitterOldStopThreshold = 5

func scrapeTwitter(ctx context.Context, t Target, opts Options) error {
	username := t.Username
	saveText := t.SaveText
	lastSync := opts.cutoff()
	log := slog.With("user", username, "platform", t.Platform)
	log.Info("Scraping Twitter target user", "save_text", saveText, "skip_retweets", t.SkipRetweets, "filters", t.Filters, "download_photos", t.DownloadPhotos, "download_videos", t.DownloadVideos, "last_sync", lastSync)

	if opts.Session.Cookies == "" {
		err := fmt.Errorf("%w: paste an x.com cookie export in settings", ErrNoSession)
		log.Error("Scraper aborted", "error", err)
		return err
	}

	numWorkers := 5
	files, err := openFiles(t, opts)
	if err != nil {
		return err
	}

	s, err := newTweetSource(opts.Session.Cookies)
	if err != nil {
		return fmt.Errorf("failed to init twitter client: %w", err)
	}

	jobs := make(chan twitterItem, 10000)
	// A stalled CDN still fails fast on the response headers, but the body gets time: a 4K video at 20 Mbit/s runs
	// to hundreds of MB, and a whole-request limit of 45s failed it on every attempt, pinning the sync watermark.
	transport := http.DefaultTransport.(*http.Transport).Clone()
	transport.ResponseHeaderTimeout = 45 * time.Second
	client := &http.Client{Transport: transport, Timeout: 20 * time.Minute}
	defer client.CloseIdleConnections()
	pages := &feedPages{report: opts.OnPage}
	pool := download.Start(ctx, jobs, numWorkers, func(ctx context.Context, item twitterItem) download.Result {
		res := downloadTwitterMedia(ctx, item, files, client)
		pages.finish(item.page, res != download.Failed)
		return res
	})

	tlCtx, cancelTimeline := context.WithCancel(ctx)
	defer cancelTimeline()
	var ch <-chan *xscraper.TweetResult
	if saveText {
		ch = s.GetTweets(tlCtx, username, opts.Resume.Cursor, twitterTimelineMax)
	} else {
		ch = s.GetMediaTweets(tlCtx, username, opts.Resume.Cursor, twitterTimelineMax)
	}
	received := 0
	// stopTimeline cancels the fetch and drains the channel so its goroutine can exit.
	stopTimeline := func() {
		cancelTimeline()
		for range ch {
		}
	}
	// abort stops the timeline and the download workers; every early return goes through it so no goroutine outlives the scrape.
	abort := func(err error) error {
		stopTimeline()
		close(jobs)
		pool.Wait()
		return err
	}
	opts.OnProgress(30)

	queued := make(map[string]string)
	postsSaved := 0
	saveErrors := 0
	taken := opts.Resume.Taken
	consecutiveOld := 0
	page := pages.begin()
	nextCursor := ""

	for result := range ch {
		if nextCursor != "" {
			pages.end(page, Progress{Cursor: nextCursor, Taken: taken})
			page = pages.begin()
		}
		nextCursor = result.Next
		if result.Error != nil {
			err := result.Error
			// a cancelled or partial timeline is never a success: the caller would advance the watermark past unseen tweets
			if ctx.Err() != nil {
				return abort(ctx.Err())
			}
			log.Error("Twitter timeline fetch failed", "error", err)
			return abort(fmt.Errorf("twitter timeline fetch failed: %w", twitterErr(err)))
		}
		received++
		tw := &result.Tweet

		dateStr := "unknown_date"
		tweetTime, terr := snowflakeToTime(tw.ID)
		if terr == nil {
			if !lastSync.IsZero() && tweetTime.Before(lastSync) {
				consecutiveOld++
				if consecutiveOld >= twitterOldStopThreshold {
					log.Info("Reached tweets older than last sync, stopping timeline")
					stopTimeline()
					break
				}
				continue
			}
			consecutiveOld = 0
			dateStr = tweetTime.Format("2006-01-02_15-04-05")
		}

		if tw.IsRetweet && (t.SkipRetweets || !saveText) {
			continue
		}
		text := tw.Text
		if !MatchesFilters(text, t.Filters) {
			continue
		}

		if opts.MaxPosts > 0 && taken >= opts.MaxPosts {
			log.Info("Reached the post limit for this sync, stopping timeline", "max_posts", opts.MaxPosts)
			stopTimeline()
			break
		}
		taken++

		var media []store.PostMedia
		for _, item := range tweetItems(tw, dateStr) {
			file, seen := queued[item.URL]
			if !seen {
				file = item.File
				queued[item.URL] = file
			}
			if !seen && t.wants(item.Kind != "photo") {
				item.page = page
				pages.add(page)
				select {
				case jobs <- item:
				case <-ctx.Done():
				}
			}
			media = append(media, store.PostMedia{URL: item.URL, Kind: item.Kind, File: file})
		}

		if saveText {
			for _, u := range tw.URLs {
				if strings.Contains(u, "youtube.com") || strings.Contains(u, "youtu.be") {
					media = append(media, store.PostMedia{URL: u, Kind: "youtube"})
				}
			}
			postedAt, _ := time.Parse("2006-01-02_15-04-05", dateStr)
			if err := opts.savePost(ctx, t, store.Post{
				ExternalID: tw.ID,
				PostedAt:   postedAt,
				Text:       text,
				Media:      uniqueMedia(media),
			}); err != nil {
				log.Warn("Failed to save tweet to store", "tweet_id", tw.ID, "error", err)
				saveErrors++
				pages.fail(page)
			} else {
				postsSaved++
			}
		}
	}

	close(jobs)
	counts := pool.Wait()
	opts.OnProgress(90)
	if err := ctx.Err(); err != nil {
		return err
	}
	if counts.Failed > 0 || saveErrors > 0 {
		return fmt.Errorf("twitter: %d media downloads failed, %d posts failed to save; keeping watermark for retry", counts.Failed, saveErrors)
	}

	if received >= twitterTimelineMax && nextCursor != "" {
		pages.end(page, Progress{Cursor: nextCursor, Taken: taken})
		return fmt.Errorf("twitter: read %d tweets, the limit for one sync; the next sync continues from here", received)
	}

	log.Info("Twitter sync completed successfully", "downloaded", counts.Downloaded, "skipped_existing", counts.Skipped, "posts_saved", postsSaved)
	return nil
}

// twitterPhotoURL returns raw with name=orig so Twitter's CDN serves the unscaled original in its uploaded format.
func twitterPhotoURL(raw string) string {
	u, err := url.Parse(raw)
	if err != nil {
		return raw
	}
	q := u.Query()
	q.Set("name", "orig")
	u.RawQuery = q.Encode()
	return u.String()
}

func tweetItems(tw *xscraper.Tweet, dateStr string) []twitterItem {
	var items []twitterItem
	for _, raw := range tw.Photos {
		if u := twitterPhotoURL(raw); urlBase(u) != "" {
			items = append(items, twitterItem{URL: u, File: dateStr + "_" + urlBase(u), TweetID: tw.ID, Kind: "photo"})
		}
	}
	videos := 0
	addVideos := func(urls []string, kind string) {
		for _, u := range urls {
			if u == "" {
				continue
			}
			videos++
			items = append(items, twitterItem{URL: u, File: dateStr + "_" + tw.ID + tweetVideoSuffix(videos), TweetID: tw.ID, Kind: kind})
		}
	}
	addVideos(tw.Videos, "video")
	addVideos(tw.GIFs, "gif")
	return items
}

func tweetVideoSuffix(n int) string {
	if n == 1 {
		return videoSuffix
	}
	return fmt.Sprintf("_video%d.mp4", n)
}

func uniqueMedia(media []store.PostMedia) []store.PostMedia {
	seen := map[string]bool{}
	return slices.DeleteFunc(media, func(m store.PostMedia) bool {
		dup := seen[m.URL]
		seen[m.URL] = true
		return dup
	})
}

func downloadTwitterMedia(ctx context.Context, item twitterItem, files library.Target, client *http.Client) download.Result {
	log := slog.With("user", files.Username, "platform", files.Platform, "kind", item.Kind, "tweet_id", item.TweetID, "filename", item.File)
	log.Info("Starting Twitter media download")
	downloaded, err := download.File(ctx, client, item.URL, files.Path(item.File), download.FileOpts{
		Header: http.Header{"User-Agent": []string{browser.UA}},
		Jitter: twitterJitter,
	})
	if err != nil {
		log.Warn("Failed to download media", "error", err)
		if download.Gone(err) {
			return download.Skipped
		}
		return download.Failed
	}
	if !downloaded {
		return download.Skipped
	}
	log.Info("Twitter media downloaded successfully")
	_ = files.RefreshThumbnail(item.File)
	return download.Downloaded
}
