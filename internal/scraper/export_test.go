package scraper

import (
	"context"
	"testing"

	"golang.org/x/time/rate"

	"idolhub/internal/xscraper"
)

type TweetPages func(ctx context.Context, cursor string) <-chan *xscraper.TweetResult

func (p TweetPages) GetTweets(ctx context.Context, _, cursor string, _ int) <-chan *xscraper.TweetResult {
	return p(ctx, cursor)
}

func (p TweetPages) GetMediaTweets(ctx context.Context, _, cursor string, _ int) <-chan *xscraper.TweetResult {
	return p(ctx, cursor)
}

// UseFakeTwitter serves tweets from pages and removes the pauses between platform requests.
func UseFakeTwitter(t *testing.T, pages TweetPages) {
	source, jitter, limit := newTweetSource, twitterJitter, igLimiter.Limit()
	newTweetSource = func(string) (tweetSource, error) { return pages, nil }
	twitterJitter = 0
	igLimiter.SetLimit(rate.Inf)
	t.Cleanup(func() {
		newTweetSource, twitterJitter = source, jitter
		igLimiter.SetLimit(limit)
	})
}
