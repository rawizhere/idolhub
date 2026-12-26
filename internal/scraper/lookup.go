package scraper

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/url"

	"idolhub/internal/igbrowser"
	"idolhub/internal/xscraper"
)

var (
	// ErrLookupUnsupported means the platform has no cheap way to inspect a profile or session.
	ErrLookupUnsupported = errors.New("not supported for this platform")
	// ErrProfileNotFound means the platform reports no such account.
	ErrProfileNotFound = errors.New("profile not found")
)

// Profile is a public account summary shown before a target is added.
type Profile struct {
	Username  string `json:"username"`
	Name      string `json:"name,omitempty"`
	Avatar    string `json:"avatar,omitempty"`
	Posts     int    `json:"posts,omitempty"`
	Followers int    `json:"followers,omitempty"`
	Private   bool   `json:"private,omitempty"`
}

func twitterErr(err error) error {
	var rle *xscraper.RateLimitError
	switch {
	case errors.Is(err, xscraper.ErrNotFound):
		return ErrProfileNotFound
	case errors.As(err, &rle):
		return fmt.Errorf("%w: %w", ErrRateLimited, err)
	case errors.Is(err, xscraper.ErrAuthExpired):
		return fmt.Errorf("%w: twitter rejected the session: %w", ErrAuthExpired, err)
	}
	return err
}

func lookupTwitter(ctx context.Context, sess Session, username string) (Profile, error) {
	s, err := xscraper.New(sess.Cookies)
	if err != nil {
		return Profile{}, err
	}
	p, err := s.Profile(ctx, username)
	if err != nil {
		return Profile{}, twitterErr(err)
	}
	return Profile{Username: p.ScreenName, Name: p.Name, Avatar: p.Avatar, Posts: p.Tweets, Followers: p.Followers, Private: p.Protected}, nil
}

func checkTwitter(ctx context.Context, sess Session) (string, error) {
	if sess.Cookies == "" {
		return "", errors.New("no x.com cookies saved")
	}
	s, err := xscraper.New(sess.Cookies)
	if err != nil {
		return "", err
	}
	name, err := s.Viewer(ctx)
	if err != nil {
		return "", twitterErr(err)
	}
	return "@" + name, nil
}

func lookupInstagramProfile(ctx context.Context, sess Session, username string) (Profile, error) {
	f, err := instagramFetcher(ctx, sess)
	if err != nil {
		return Profile{}, err
	}
	return lookupInstagram(ctx, f, username)
}

func checkInstagram(ctx context.Context, sess Session) (string, error) {
	if sess.SidecarURL != "" {
		st, err := igbrowser.New(sess.SidecarURL).Status(ctx)
		if err != nil {
			return "", fmt.Errorf("sidecar unreachable: %w", err)
		}
		if st.Session != "ok" {
			return "", fmt.Errorf("%w: sidecar session is %s", ErrAuthExpired, st.Session)
		}
		return "user id " + st.DsUserID, nil
	}
	if sess.Cookies == "" {
		return "", errors.New("no instagram.com cookies saved")
	}
	c, err := getIGClient(sess.Cookies)
	if err != nil {
		return "", err
	}
	uid, err := c.ownUserID(ctx)
	if err != nil {
		return "", err
	}
	return "user id " + uid, nil
}

// instagramFetcher picks the sidecar when one is configured, else the shared direct client.
func instagramFetcher(ctx context.Context, sess Session) (igFetcher, error) {
	if sess.SidecarURL != "" {
		bc := newIGBrowserClient(sess.SidecarURL)
		if err := bc.OwnID(ctx); err != nil {
			return nil, err
		}
		return bc, nil
	}
	if sess.Cookies == "" {
		return nil, errors.New("instagram session is not configured")
	}
	c, err := getIGClient(sess.Cookies)
	if err != nil {
		return nil, err
	}
	if err := c.ensureBootstrapped(ctx); err != nil {
		return c, err
	}
	return c, nil
}

// lookupInstagram fetches profile metadata via web_profile_info (topsearch returns 404 for web clients).
func lookupInstagram(ctx context.Context, f igFetcher, username string) (Profile, error) {
	body, err := f.doGet(ctx, "https://www.instagram.com/api/v1/users/web_profile_info/?username="+url.QueryEscape(username), username)
	if err != nil {
		return Profile{}, err
	}
	if isIGStaleBody(body) {
		return Profile{}, fmt.Errorf("%w: instagram answered the profile request for @%s with a web page", ErrAuthExpired, username)
	}
	return parseInstagramWebProfile(body)
}

func parseInstagramWebProfile(body []byte) (Profile, error) {
	var resp struct {
		Data *struct {
			User *struct {
				Username      string `json:"username"`
				FullName      string `json:"full_name"`
				ProfilePicURL string `json:"profile_pic_url"`
				IsPrivate     bool   `json:"is_private"`
				FollowedBy    struct {
					Count int `json:"count"`
				} `json:"edge_followed_by"`
				TimelineMedia struct {
					Count int `json:"count"`
				} `json:"edge_owner_to_timeline_media"`
			} `json:"user"`
		} `json:"data"`
	}
	if err := json.Unmarshal(body, &resp); err != nil {
		return Profile{}, fmt.Errorf("parse instagram profile: %w", err)
	}
	if resp.Data == nil || resp.Data.User == nil || resp.Data.User.Username == "" {
		return Profile{}, ErrProfileNotFound
	}
	u := resp.Data.User
	return Profile{
		Username:  u.Username,
		Name:      u.FullName,
		Avatar:    u.ProfilePicURL,
		Posts:     u.TimelineMedia.Count,
		Followers: u.FollowedBy.Count,
		Private:   u.IsPrivate,
	}, nil
}
