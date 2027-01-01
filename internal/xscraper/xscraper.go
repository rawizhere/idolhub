package xscraper

import (
	"context"
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	mrand "math/rand"
	"net/url"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"golang.org/x/time/rate"
)

const (
	gqlURL = "https://x.com/i/api/graphql"
	bearer = "AAAAAAAAAAAAAAAAAAAAANRILgAAAAAAnNwIzUejRCOuH5E6I8xnZz4puTs%3D1Zv7ttfk8LF81IUq16cHjhLTvJu4FA33AGWWjCpTnA"

	opUserByScreenName = "UserByScreenName"
	opUserTweets       = "UserTweets"
	opUserMedia        = "UserMedia"
)

// defaultQueryIDs are the built-in queryId fallbacks.
var defaultQueryIDs = map[string]string{
	opUserByScreenName: "Gb-d6r0vxPOADdG62OEBpQ",
	opUserTweets:       "eoJ5zbv51Z_KVl81v9PmLQ",
	opUserMedia:        "2tLOJWwGuCTytDrGBg8VwQ",
}

// Scraper fetches user timelines from the x.com frontend GraphQL API.
type Scraper struct {
	client  *xClient
	limiter *rate.Limiter
	// features is the URL-escaped features parameter
	features string

	// queryIDs points to a map that is never changed after it is stored
	queryIDs atomic.Pointer[map[string]string]
	harvest  func(context.Context) (map[string]string, error)
	// harvestSlot serializes harvests and guards lastHarvest; a channel lets waiters give up on ctx
	harvestSlot chan struct{}
	lastHarvest time.Time
}

// maxShared bounds the shared scrapers; cookie re-exports leave unused ones behind.
const maxShared = 16

// shared holds one scraper per cookie export. Targets and sync windows reuse it, so each X account keeps one stable
// client identity and one rate limiter.
var shared = scraperCache{entries: map[string]*sharedScraper{}}

type scraperCache struct {
	mu      sync.Mutex
	entries map[string]*sharedScraper
}

type sharedScraper struct {
	*Scraper
	used time.Time
}

// New creates a scraper bound to an x.com cookie export. Repeated calls with the same export return the shared instance.
func New(cookies string) (*Scraper, error) {
	return shared.get(cookies)
}

func (c *scraperCache) get(cookies string) (*Scraper, error) {
	key := fmt.Sprintf("%x", sha256.Sum256([]byte(cookies)))
	c.mu.Lock()
	defer c.mu.Unlock()
	if e := c.entries[key]; e != nil {
		e.used = time.Now()
		return e.Scraper, nil
	}
	s, err := newScraper(cookies)
	if err != nil {
		return nil, err
	}
	if len(c.entries) >= maxShared {
		oldest := ""
		for k, e := range c.entries {
			if oldest == "" || e.used.Before(c.entries[oldest].used) {
				oldest = k
			}
		}
		delete(c.entries, oldest)
	}
	c.entries[key] = &sharedScraper{Scraper: s, used: time.Now()}
	return s, nil
}

func newScraper(cookies string) (*Scraper, error) {
	if cookies == "" {
		return nil, errors.New("twitter cookie export is empty")
	}
	// ct0 is a client-chosen csrf token; X only checks that the header and the cookie match
	b := make([]byte, 16)
	if _, err := rand.Read(b); err != nil {
		return nil, err
	}
	client, err := newXClient(hex.EncodeToString(b), cookies)
	if err != nil {
		return nil, err
	}
	features, err := json.Marshal(timelineFeatures())
	if err != nil {
		return nil, err
	}
	s := &Scraper{
		client:      client,
		limiter:     rate.NewLimiter(rate.Every(5*time.Second), 1),
		features:    url.QueryEscape(string(features)),
		harvest:     harvestQueryIDs,
		harvestSlot: make(chan struct{}, 1),
	}
	s.queryIDs.Store(&defaultQueryIDs)
	return s, nil
}

// TweetResult is one item of a timeline channel.
type TweetResult struct {
	Tweet
	Error error
	// Next is the cursor of the following page, set on the last tweet of a page.
	Next string
}

// send delivers r unless ctx ends first, so a reader that cancels and walks away never blocks the sender.
func send(ctx context.Context, ch chan<- *TweetResult, r *TweetResult) bool {
	select {
	case ch <- r:
		return true
	case <-ctx.Done():
		return false
	}
}

// maxEmptyPages: a page can hold only deleted or hidden tweets, so read past a few of those before giving up.
const maxEmptyPages = 4

// readPages sends the tweets of every page that fetch returns and moves the cursor in vars.
func readPages(ctx context.Context, ch chan<- *TweetResult, vars map[string]any, max int, fetch func() ([]*Tweet, string, error)) {
	empty := 0
	for sent := 0; sent < max; {
		tweets, next, err := fetch()
		if err != nil {
			send(ctx, ch, &TweetResult{Error: err})
			return
		}
		if len(tweets) > 0 {
			empty = 0
		} else if empty++; empty > maxEmptyPages {
			slog.Warn("X keeps sending pages without tweets, stopping the timeline", "platform", "twitter")
			return
		}
		// a page is never cut at max, so the last cursor always covers everything that was sent
		for i, tw := range tweets {
			r := &TweetResult{Tweet: *tw}
			if i == len(tweets)-1 {
				r.Next = next
			}
			if !send(ctx, ch, r) {
				return
			}
			sent++
		}
		if next == "" {
			return
		}
		vars["cursor"] = next
	}
}

// GetTweets returns own tweets of a user, from the given page cursor or from the top when it is empty.
// When ctx is cancelled the channel can close without an error, so check ctx.Err() before trusting a complete result.
func (s *Scraper) GetTweets(ctx context.Context, screenName, cursor string, max int) <-chan *TweetResult {
	return s.userTimeline(ctx, opUserTweets, screenName, cursor, max)
}

// GetMediaTweets returns tweets with media attached. It treats cancellation like GetTweets.
func (s *Scraper) GetMediaTweets(ctx context.Context, screenName, cursor string, max int) <-chan *TweetResult {
	return s.userTimeline(ctx, opUserMedia, screenName, cursor, max)
}

func (s *Scraper) userTimeline(ctx context.Context, op, screenName, cursor string, max int) <-chan *TweetResult {
	// The web app always sends its page URL as referer on graphql XHRs.
	referer := "https://x.com/" + url.PathEscape(screenName) + "/"
	ch := make(chan *TweetResult)
	go func() {
		defer close(ch)
		uid, err := s.userID(ctx, screenName, referer)
		if err != nil {
			send(ctx, ch, &TweetResult{Error: err})
			return
		}
		vars := map[string]any{
			"userId":                 uid,
			"count":                  50,
			"includePromotedContent": false,
			"withClientEventToken":   false,
			"withBirdwatchNotes":     false,
			"withVoice":              true,
			"withV2Timeline":         true,
		}
		if op == opUserTweets {
			delete(vars, "withClientEventToken")
			delete(vars, "withBirdwatchNotes")
			vars["includePromotedContent"] = true
			vars["withCommunity"] = true
			vars["withQuickPromoteEligibilityTweetFields"] = false
		}
		if cursor != "" {
			vars["cursor"] = cursor
		}
		readPages(ctx, ch, vars, max, func() ([]*Tweet, string, error) { return s.doTimelinePage(ctx, op, vars, referer) })
	}()
	return ch
}

func (s *Scraper) userID(ctx context.Context, screenName, referer string) (string, error) {
	body, err := s.doGet(ctx, opUserByScreenName, map[string]any{"screen_name": screenName}, referer)
	if err != nil {
		return "", err
	}
	p, err := parseProfile(body)
	return p.ID, err
}

const maxRateLimitRetries = 5

func (s *Scraper) doGet(ctx context.Context, op string, vars map[string]any, referer string) ([]byte, error) {
	qid := s.queryID(op)
	body, err := s.doGetOnce(ctx, op, qid, vars, referer)
	if !isUnknownQueryErr(err) {
		return body, err
	}
	// Deploy rotated the hashes: re-harvest once and retry.
	refreshed, herr := s.refreshQueryIDs(ctx, op, qid)
	if herr != nil {
		slog.Warn("Twitter queryId harvest failed", "operation", op, "error", herr)
	}
	if !refreshed {
		return nil, err
	}
	return s.doGetOnce(ctx, op, s.queryID(op), vars, referer)
}

func (s *Scraper) doGetOnce(ctx context.Context, op, qid string, vars map[string]any, referer string) ([]byte, error) {
	if qid == "" {
		return nil, fmt.Errorf("no queryId known for operation %s", op)
	}
	if err := s.limiter.Wait(ctx); err != nil {
		return nil, err
	}
	// Random extra pause, heavy-tailed: a thin uniform band reads as automation.
	pause := time.Duration(mrand.Int63n(2500)) * time.Millisecond
	if mrand.Intn(10) == 0 {
		pause = time.Duration(8+mrand.Int63n(18)) * time.Second
	}
	if err := sleep(ctx, pause); err != nil {
		return nil, err
	}
	varsJSON, err := json.Marshal(vars)
	if err != nil {
		return nil, err
	}
	u := gqlURL + "/" + qid + "/" + op + "?variables=" + url.QueryEscape(string(varsJSON)) + "&features=" + s.features
	return s.client.get(ctx, u, referer)
}

// sleep waits for d or returns ctx's error as soon as ctx ends.
func sleep(ctx context.Context, d time.Duration) error {
	select {
	case <-ctx.Done():
		return ctx.Err()
	case <-time.After(d):
		return nil
	}
}

// isUnknownQueryErr reports whether X rejected the queryId hash.
func isUnknownQueryErr(err error) bool {
	return err != nil && strings.Contains(err.Error(), "Cannot find query with id")
}

// doTimelinePage fetches one timeline page, retrying rate limits and transient failures; auth errors are final.
func (s *Scraper) doTimelinePage(ctx context.Context, op string, vars map[string]any, referer string) ([]*Tweet, string, error) {
	backoff := 15 * time.Second
	for attempt := 0; ; attempt++ {
		body, err := s.doGet(ctx, op, vars, referer)
		var parseErr error
		if err == nil {
			var tweets []*Tweet
			var next string
			tweets, next, parseErr = parseTimeline(body)
			var prle *RateLimitError
			if !errors.As(parseErr, &prle) {
				return tweets, next, parseErr
			}
			err = parseErr
		}
		if errors.Is(err, ErrAuthExpired) || ctx.Err() != nil {
			return nil, "", err
		}
		var rle *RateLimitError
		isRate := errors.As(err, &rle)
		// one transient network/5xx blip must not kill the whole sync
		isTransient := !isRate && attempt < 2
		if (!isRate && !isTransient) || attempt >= maxRateLimitRetries {
			return nil, "", err
		}
		wait := time.Duration(0)
		if isRate {
			wait = rle.RetryAfter
		}
		if wait <= 0 {
			wait = backoff + time.Duration(mrand.Int63n(int64(backoff/2)))
			backoff *= 2
		}
		slog.Warn("x.com page fetch failed, backing off", "operation", op, "attempt", attempt+1, "wait", wait, "error", err)
		if err := sleep(ctx, wait); err != nil {
			return nil, "", err
		}
	}
}
