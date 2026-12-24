package scraper

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/url"
	"strings"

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

// twitterErr translates the X client's errors to the ones callers of this package check for.
func twitterErr(err error) error {
	switch {
	case errors.Is(err, xscraper.ErrNotFound):
		return ErrProfileNotFound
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
	c := getIGClient(sess.Cookies)
	if err := c.bootstrap(ctx); err != nil {
		return "", err
	}
	return "user id " + c.userID, nil
}

// instagramFetcher picks the sidecar when one is configured, else the shared direct client. A nil fetcher is a
// hard failure; a fetcher with an error is a direct client whose bootstrap failed, which may still work.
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
	c := getIGClient(sess.Cookies)
	if c.csrf == "" || c.userID == "" {
		if err := c.bootstrap(ctx); err != nil {
			return c, err
		}
	}
	return c, nil
}

// lookupInstagram uses topsearch, which is far less throttled than web_profile_info.
func lookupInstagram(ctx context.Context, f igFetcher, username string) (Profile, error) {
	body, err := f.doGet(ctx, "https://www.instagram.com/api/v1/web/search/topsearch/?query="+url.QueryEscape(username), username)
	if err != nil {
		return Profile{}, err
	}
	return parseInstagramSearch(body, username)
}

func parseInstagramSearch(body []byte, username string) (Profile, error) {
	var search struct {
		Users []struct {
			User struct {
				Username      string `json:"username"`
				FullName      string `json:"full_name"`
				ProfilePicURL string `json:"profile_pic_url"`
				IsPrivate     bool   `json:"is_private"`
				FollowerCount int    `json:"follower_count"`
			} `json:"user"`
		} `json:"users"`
	}
	if err := json.Unmarshal(body, &search); err != nil {
		return Profile{}, fmt.Errorf("parse instagram search: %w", err)
	}
	for _, u := range search.Users {
		if strings.EqualFold(u.User.Username, username) {
			return Profile{
				Username:  u.User.Username,
				Name:      u.User.FullName,
				Avatar:    u.User.ProfilePicURL,
				Followers: u.User.FollowerCount,
				Private:   u.User.IsPrivate,
			}, nil
		}
	}
	return Profile{}, ErrProfileNotFound
}
