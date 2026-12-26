package main

import (
	"context"
	"errors"
	"fmt"
	"idolhub/internal/library"
	"net/http"
	"net/url"
	"slices"
	"strings"
	"time"

	"idolhub/internal/config"
	"idolhub/internal/cookies"
	"idolhub/internal/igbrowser"
	"idolhub/internal/orchestrator"
	"idolhub/internal/scraper"

	fhttp "github.com/bogdanfinn/fhttp"
)

// configDTO is the wire shape of /api/config. Its pointer fields hide the secrets: nil keeps the stored one, "" clears it.
type configDTO struct {
	config.Settings
	TwitterCookies   *string `json:"twitter_cookies,omitempty"`
	InstagramCookies *string `json:"instagram_cookies,omitempty"`
	TikTokCookies    *string `json:"tiktok_cookies,omitempty"`
	YouTubeCookies   *string `json:"youtube_cookies,omitempty"`

	CookieStatus map[string]cookieStatus `json:"cookie_status,omitempty"`
}

type cookieStatus struct {
	Set     bool     `json:"set"`
	Count   int      `json:"count"`
	Missing []string `json:"missing,omitempty"`
	// Expires is the earliest expiry among the required cookies; empty for session cookies.
	Expires string `json:"expires,omitempty"`
	Expired bool   `json:"expired,omitempty"`
	Error   string `json:"error,omitempty"`
}

// inspectCookies is a static check of a Netscape export: it cannot tell a revoked session from a live one.
func inspectCookies(platform, raw string) cookieStatus {
	st := cookieStatus{Set: strings.TrimSpace(raw) != ""}
	if !st.Set {
		return st
	}
	parsed, err := cookies.ParseNetscape(raw, "")
	if err != nil {
		st.Error = err.Error()
		return st
	}
	st.Count = len(parsed)
	var earliest time.Time
	p, _ := scraper.PlatformByName(platform)
	for _, name := range p.RequiredCookies {
		i := slices.IndexFunc(parsed, func(c *fhttp.Cookie) bool { return c.Name == name })
		if i < 0 {
			st.Missing = append(st.Missing, name)
			continue
		}
		exp := parsed[i].Expires
		if exp.Unix() <= 0 {
			continue
		}
		if earliest.IsZero() || exp.Before(earliest) {
			earliest = exp
		}
	}
	if !earliest.IsZero() {
		st.Expires = earliest.UTC().Format(time.RFC3339)
		st.Expired = earliest.Before(time.Now())
	}
	return st
}

func (a *App) handleConfigGet(w http.ResponseWriter, r *http.Request) {
	settings := config.GetConfig().Settings
	status := make(map[string]cookieStatus)
	for _, p := range scraper.Platforms() {
		status[p.Name] = inspectCookies(p.Name, settings.Cookies(p.Name))
	}
	writeJSON(w, http.StatusOK, configDTO{Settings: settings, CookieStatus: status})
}

var errInvalidSettings = errors.New("invalid settings")

func (d configDTO) applyTo(cur *config.Settings) error {
	next := d.Settings
	if raw := next.InstagramSidecarURL; raw != "" {
		u, err := url.Parse(raw)
		if err != nil || (u.Scheme != "http" && u.Scheme != "https") || u.Hostname() == "" || u.User != nil || strings.ContainsAny(raw, "?#") {
			return fmt.Errorf("%w: invalid Instagram sidecar URL", errInvalidSettings)
		}
	}
	if !library.ValidThumbsDir(next.ThumbnailsDir) {
		return fmt.Errorf("%w: invalid thumbnails directory", errInvalidSettings)
	}
	if err := validateSyncSettings(syncSettings{AutoSyncInterval: next.AutoSyncInterval, QuietHours: next.QuietHours, MaxConcurrent: next.MaxConcurrent}); err != nil {
		return fmt.Errorf("%w: %w", errInvalidSettings, err)
	}
	for _, f := range []struct {
		dst *string
		v   *string
		cur string
	}{
		{&next.TwitterCookies, d.TwitterCookies, cur.TwitterCookies},
		{&next.InstagramCookies, d.InstagramCookies, cur.InstagramCookies},
		{&next.TikTokCookies, d.TikTokCookies, cur.TikTokCookies},
		{&next.YouTubeCookies, d.YouTubeCookies, cur.YouTubeCookies},
	} {
		*f.dst = f.cur
		if f.v == nil {
			continue
		}
		val, err := normaliseCookies(*f.v)
		if err != nil {
			return fmt.Errorf("%w: %w", errInvalidSettings, err)
		}
		*f.dst = val
	}
	*cur = next
	return nil
}

func (a *App) handleConfigPost(w http.ResponseWriter, r *http.Request) {
	var req configDTO
	if err := decodeJSON(w, r, &req); err != nil {
		http.Error(w, err.Error(), http.StatusBadRequest)
		return
	}
	a.settingsMu.Lock()
	defer a.settingsMu.Unlock()
	next := config.GetConfig().Settings
	oldURL := next.InstagramSidecarURL
	if err := req.applyTo(&next); err != nil {
		http.Error(w, err.Error(), http.StatusBadRequest)
		return
	}
	if req.InstagramCookies != nil {
		endpoint, raw := next.InstagramSidecarURL, next.InstagramCookies
		if raw == "" {
			// The sidecar replaces its entire jar but rejects empty imports.
			// An expired session cookie clears the previous profile.
			endpoint = oldURL
			raw = ".instagram.com\tTRUE\t/\tTRUE\t1\tsessionid\tcleared\n"
		}
		if endpoint != "" {
			ctx, cancel := context.WithTimeout(r.Context(), 2*time.Minute)
			defer cancel()
			if err := igbrowser.New(endpoint).ImportCookies(ctx, raw); err != nil {
				http.Error(w, "Instagram sidecar rejected the session update", http.StatusBadGateway)
				return
			}
		}
	}
	before, after, err := config.UpdateSettings(a.st, req.applyTo)
	if err != nil {
		status := http.StatusInternalServerError
		if errors.Is(err, errInvalidSettings) {
			status = http.StatusBadRequest
		}
		http.Error(w, err.Error(), status)
		return
	}

	for _, p := range scraper.Platforms() {
		if orchestrator.SharedSession(before, p.Name) != orchestrator.SharedSession(after, p.Name) {
			a.orch.ResetSessionBlock(p.Name, "")
		}
	}
	a.orch.ConcurrencyChanged()
	writeJSON(w, http.StatusOK, map[string]string{"status": "ok"})
}
