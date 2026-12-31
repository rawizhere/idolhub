package scraper

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"net/url"
	"regexp"
	"strings"

	"idolhub/internal/igbrowser"
)

type igFetcher interface {
	doGet(ctx context.Context, apiURL, username string) ([]byte, error)
	doGraphQL(ctx context.Context, username, userID, after string, count int) ([]byte, error)
	resolveUserID(ctx context.Context, username string) (string, error)
}

// resolveUserIDShared resolves the numeric user id via web_profile_info. Works over any fetcher.
func resolveUserIDShared(ctx context.Context, f igFetcher, username string) (string, error) {
	profile, err := f.doGet(ctx, fmt.Sprintf("https://www.instagram.com/api/v1/users/web_profile_info/?username=%s", url.PathEscape(username)), username)
	if err != nil {
		// transport-level failure (sidecar down, network): report as-is, not as auth expiry
		if !errors.Is(err, ErrAuthExpired) {
			return "", fmt.Errorf("could not resolve Instagram user ID for @%s: %w", username, err)
		}
		return "", fmt.Errorf("%w: could not resolve Instagram user ID for @%s (session may be expired or rate-limited)", ErrAuthExpired, username)
	}
	// a logged-out session gets the login page with status 200
	if strings.HasPrefix(strings.TrimSpace(string(profile)), "<") {
		return "", fmt.Errorf("%w: instagram answered the profile request for @%s with a web page", ErrAuthExpired, username)
	}
	var answer struct {
		Data *struct {
			User struct {
				ID string `json:"id"`
			} `json:"user"`
		} `json:"data"`
	}
	if err := json.Unmarshal(profile, &answer); err != nil || answer.Data == nil {
		return "", fmt.Errorf("could not resolve Instagram user ID for @%s: unexpected answer", username)
	}
	if answer.Data.User.ID == "" {
		return "", fmt.Errorf("%w: instagram has no account @%s", ErrProfileNotFound, username)
	}
	return answer.Data.User.ID, nil
}

// igBrowserClient runs instagram requests inside the camoufox sidecar. The sidecar swaps its freshly captured
// fb_dtsg and doc_id into every graphql body, so the client sends the built-in defaults.
type igBrowserClient struct {
	sc    *igbrowser.Client
	ownID string
}

func newIGBrowserClient(sidecarURL string) *igBrowserClient {
	return &igBrowserClient{sc: igbrowser.New(sidecarURL)}
}

func (b *igBrowserClient) doGet(ctx context.Context, apiURL, username string) ([]byte, error) {
	res, err := b.sc.Fetch(ctx, apiURL, "GET", "", "")
	if err != nil {
		return nil, err
	}
	out, herr := handleBrowserStatus(res, apiURL)
	if herr == nil {
		return out, nil
	}
	// A stale page context answers as logged-out HTML (topsearch 404) even when the cookie session is valid; retry once with a fresh instagram.com load.
	if !errors.Is(herr, ErrRateLimited) {
		if res2, err2 := b.sc.Fetch(ctx, apiURL, "GET", "", "https://www.instagram.com/"); err2 == nil {
			if out2, herr2 := handleBrowserStatus(res2, apiURL); herr2 == nil {
				return out2, nil
			}
		}
	}
	return nil, herr
}

func (b *igBrowserClient) doGraphQL(ctx context.Context, username, userID, after string, count int) ([]byte, error) {
	profileURL := "https://www.instagram.com/" + username + "/"
	send := func(navigate string) ([]byte, error) {
		form := buildGraphQLForm(username, userID, after, count, b.ownID, defaultIGGraphQLDocID)
		form.Set("fb_dtsg", "")
		res, err := b.sc.Fetch(ctx, "https://www.instagram.com/api/graphql", "POST", form.Encode(), navigate)
		if err != nil {
			return nil, err
		}
		return handleBrowserStatus(res, "graphql")
	}
	nav := ""
	if after == "" {
		nav = profileURL
	}
	out, err := send(nav)
	if !errors.Is(err, ErrAuthExpired) {
		return out, err
	}
	// Navigate to the profile on stale-identity retry so the sidecar re-harvests fb_dtsg/doc_id.
	return send(profileURL)
}

// handleBrowserStatus maps page fetch statuses to scraper errors.
func handleBrowserStatus(res *igbrowser.FetchResult, what string) ([]byte, error) {
	body := []byte(res.Body)
	if err := classifyIGStatus(res.Status, body, what); err != nil {
		return nil, err
	}
	return body, nil
}

var profilePagePK = regexp.MustCompile(`profilePage_([0-9]+)`)

// resolveUserID reads the numeric pk straight from the profile page HTML: topsearch is dead for web clients (404 for everyone) and web_profile_info is aggressively rate-limited, while the page itself always renders.
func (b *igBrowserClient) resolveUserID(ctx context.Context, username string) (string, error) {
	res, err := b.sc.Fetch(ctx, "https://www.instagram.com/"+username+"/", "GET", "", "https://www.instagram.com/")
	if err == nil && res.Status == 200 {
		if m := profilePagePK.FindStringSubmatch(res.Body); m != nil {
			return m[1], nil
		}
	}
	return resolveUserIDShared(ctx, b, username)
}

// sidecarSession checks the sidecar's login. When the browser lost its cookies, it puts the saved ones back once.
func sidecarSession(ctx context.Context, sc *igbrowser.Client, saved string) (*igbrowser.Status, error) {
	st, err := sc.Status(ctx)
	if err != nil {
		return nil, fmt.Errorf("check the sidecar session: %w", err)
	}
	if st.Session != "ok" && st.Session != "rejected" && saved != "" {
		slog.Warn("The sidecar browser lost its Instagram cookies, restoring the saved ones", "platform", "instagram")
		if err := sc.ImportCookies(ctx, saved); err != nil {
			return nil, fmt.Errorf("restore the Instagram session: %w", err)
		}
		if st, err = sc.Status(ctx); err != nil {
			return nil, fmt.Errorf("check the restored session: %w", err)
		}
	}
	switch st.Session {
	case "ok":
		return st, nil
	case "rejected":
		return nil, fmt.Errorf("%w: instagram logged the sidecar session out", ErrAuthExpired)
	}
	return nil, fmt.Errorf("%w: the sidecar browser has no Instagram login and the saved cookies do not restore it", ErrNoSession)
}
