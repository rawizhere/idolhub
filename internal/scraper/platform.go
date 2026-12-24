package scraper

import (
	"context"
	"fmt"
	"slices"
)

// Platform describes one source: what the UI can offer for it and how to reach it. AGENTS.md lists what a new one needs.
type Platform struct {
	Name  string `json:"name"`
	Label string `json:"label"`
	// Short is the label for tight spots.
	Short string `json:"short"`
	// Profile is the profile link without its scheme; {user} stands for the username.
	Profile string `json:"profile"`
	// MediaToggles: photos and videos can be turned off separately.
	MediaToggles bool `json:"media_toggles"`
	// TextOptions: retweets can be skipped and posts kept by keyword.
	TextOptions bool `json:"text_options"`
	// Online: a profile can be previewed and a session checked with one cheap request.
	Online bool `json:"online"`

	// RequiredCookies are the cookies a session does not work without.
	RequiredCookies []string `json:"-"`
	// Serial platforms run one sync at a time, because parallel ones share a rate limit.
	Serial bool `json:"-"`
	// Sidecar: the shared session can go through the browser sidecar.
	Sidecar bool `json:"-"`

	scrape  func(ctx context.Context, t Target, opts Options) error
	lookup  func(ctx context.Context, s Session, username string) (Profile, error)
	check   func(ctx context.Context, s Session) (string, error)
	postURL func(username, externalID string) string
}

var platforms = []Platform{
	{
		Name: "instagram", Label: "Instagram", Short: "IG", Profile: "instagram.com/{user}",
		MediaToggles: true, Online: true, Serial: true, Sidecar: true,
		RequiredCookies: []string{"sessionid"},
		scrape:          scrapeInstagram, lookup: lookupInstagramProfile, check: checkInstagram,
	},
	{
		Name: "twitter", Label: "Twitter / X", Short: "X", Profile: "x.com/{user}",
		MediaToggles: true, TextOptions: true, Online: true, Serial: true,
		RequiredCookies: []string{"auth_token", "ct0"},
		scrape:          scrapeTwitter, lookup: lookupTwitter, check: checkTwitter,
		postURL: func(u, id string) string { return "https://x.com/" + u + "/status/" + id },
	},
	{
		Name: "tiktok", Label: "TikTok", Short: "TT", Profile: "tiktok.com/@{user}",
		RequiredCookies: []string{"sessionid"},
		scrape:          scrapeYTDLP,
		postURL:         func(u, id string) string { return "https://www.tiktok.com/@" + u + "/video/" + id },
	},
	{
		Name: "youtube", Label: "YouTube", Short: "YT", Profile: "youtube.com/@{user}",
		scrape:  scrapeYTDLP,
		postURL: func(_, id string) string { return "https://www.youtube.com/shorts/" + id },
	},
}

// Platforms lists the supported platforms in display order.
func Platforms() []Platform { return slices.Clone(platforms) }

// PlatformByName finds a supported platform.
func PlatformByName(name string) (Platform, bool) {
	i := slices.IndexFunc(platforms, func(p Platform) bool { return p.Name == name })
	if i < 0 {
		return Platform{}, false
	}
	return platforms[i], true
}

// Scrape downloads what is new for a target.
func Scrape(ctx context.Context, t Target, opts Options) error {
	p, ok := PlatformByName(t.Platform)
	if !ok {
		return fmt.Errorf("unknown platform: %s", t.Platform)
	}
	return p.scrape(ctx, t, opts)
}

// Lookup fetches a profile summary. It is one request, made only on user action.
func (p Platform) Lookup(ctx context.Context, s Session, username string) (Profile, error) {
	if p.lookup == nil {
		return Profile{}, ErrLookupUnsupported
	}
	return p.lookup(ctx, s, username)
}

// CheckSession makes one authenticated request and reports who the session belongs to.
func (p Platform) CheckSession(ctx context.Context, s Session) (string, error) {
	if p.check == nil {
		return "", ErrLookupUnsupported
	}
	return p.check(ctx, s)
}

// PostURL links to the original post; empty when the platform gives no link from the stored id.
func (p Platform) PostURL(username, externalID string) string {
	if p.postURL == nil || externalID == "" {
		return ""
	}
	return p.postURL(username, externalID)
}
