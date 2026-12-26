package scraper

import (
	"errors"
	"fmt"
	"testing"
	"time"

	"idolhub/internal/xscraper"
)

func TestParseInstagramWebProfile(t *testing.T) {
	body := `{"data":{"user":{"username":"Alice","full_name":"Alice A","profile_pic_url":"https://img/a.jpg","is_private":true,"edge_followed_by":{"count":12},"edge_owner_to_timeline_media":{"count":7}}}}`
	p, err := parseInstagramWebProfile([]byte(body))
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if p.Username != "Alice" || p.Name != "Alice A" || p.Avatar != "https://img/a.jpg" || !p.Private || p.Followers != 12 || p.Posts != 7 {
		t.Errorf("profile = %+v", p)
	}
	if _, err := parseInstagramWebProfile([]byte(`{"data":{"user":null}}`)); !errors.Is(err, ErrProfileNotFound) {
		t.Errorf("missing user err = %v, want ErrProfileNotFound", err)
	}
}

func TestTwitterErrMapsRateLimit(t *testing.T) {
	rle := &xscraper.RateLimitError{RetryAfter: 30 * time.Second}
	if err := twitterErr(fmt.Errorf("wrapped: %w", rle)); !errors.Is(err, ErrRateLimited) {
		t.Errorf("twitterErr(RateLimitError) = %v, want ErrRateLimited", err)
	}
	if err := twitterErr(xscraper.ErrAuthExpired); !errors.Is(err, ErrAuthExpired) {
		t.Errorf("twitterErr(ErrAuthExpired) = %v, want ErrAuthExpired", err)
	}
	if err := twitterErr(xscraper.ErrNotFound); !errors.Is(err, ErrProfileNotFound) {
		t.Errorf("twitterErr(ErrNotFound) = %v, want ErrProfileNotFound", err)
	}
}
