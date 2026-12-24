package config

import (
	"context"
	"encoding/json"
	"errors"
	"log/slog"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"

	"idolhub/internal/store"
)

// Account is a stored account row plus its sync bookkeeping.
type Account struct {
	store.Account
	LastSyncStatus string
	LastSyncTime   time.Time
}

func (a Account) ShouldDownloadPhotos() bool {
	return a.DownloadPhotos == nil || *a.DownloadPhotos
}

func (a Account) ShouldDownloadVideos() bool {
	return a.DownloadVideos == nil || *a.DownloadVideos
}

// Config is a snapshot of the settings and the account list, which are saved separately.
type Config struct {
	Settings
	Accounts []Account
}

// Settings is everything configured globally; the JSON names are the wire and storage keys.
type Settings struct {
	TwitterCookies      string `json:"twitter_cookies"`
	InstagramCookies    string `json:"instagram_cookies"`
	InstagramSidecarURL string `json:"instagram_sidecar_url"`
	ThumbnailsDir       string `json:"thumbnails_dir"`
	TikTokCookies       string `json:"tiktok_cookies"`
	YouTubeCookies      string `json:"youtube_cookies"`
	AutoSyncInterval    int    `json:"auto_sync_interval"` // In hours
	// QuietHours is "HH-HH" in server local time; auto-sync does not start inside the window. Empty disables it.
	QuietHours string `json:"quiet_hours"`
	// MaxConcurrent bounds simultaneous scrapes; 0 means DefaultMaxConcurrent.
	MaxConcurrent int `json:"max_concurrent"`
}

// Cookies returns the shared session of a platform.
func (c Settings) Cookies(platform string) string {
	if v, ok := c.fields()[platform+"_cookies"].(*string); ok {
		return *v
	}
	return ""
}

// DefaultMaxConcurrent is the scrape parallelism when none is configured.
const DefaultMaxConcurrent = 3

// Concurrency returns the effective scrape parallelism.
func (c Settings) Concurrency() int {
	if c.MaxConcurrent <= 0 {
		return DefaultMaxConcurrent
	}
	return c.MaxConcurrent
}

// InQuietHours reports whether t falls inside the configured quiet window, which may wrap midnight.
func (c Settings) InQuietHours(t time.Time) bool {
	from, to, ok := ParseQuietHours(c.QuietHours)
	if !ok || from == to {
		return false
	}
	h := t.Hour()
	if from < to {
		return h >= from && h < to
	}
	return h >= from || h < to
}

// ParseQuietHours parses "HH-HH"; ok is false for an empty or malformed value.
func ParseQuietHours(v string) (from, to int, ok bool) {
	a, b, found := strings.Cut(strings.TrimSpace(v), "-")
	if !found {
		return 0, 0, false
	}
	from, err1 := strconv.Atoi(strings.TrimSpace(a))
	to, err2 := strconv.Atoi(strings.TrimSpace(b))
	if err1 != nil || err2 != nil || from < 0 || from > 23 || to < 0 || to > 23 {
		return 0, 0, false
	}
	return from, to, true
}

var (
	configMu     sync.RWMutex
	globalConfig Config
)

// LoadConfig loads the config from the store. It fails on a partial read, because the next save would overwrite the rest.
func LoadConfig(st *store.Store) error {
	configMu.Lock()
	defer configMu.Unlock()

	ctx := context.Background()
	rows, err := st.Accounts.List(ctx)
	if err != nil {
		return err
	}
	cfg := Config{Accounts: make([]Account, 0, len(rows))}
	for _, row := range rows {
		info, err := st.Accounts.GetSyncInfo(ctx, row.Platform, row.Username)
		if err != nil {
			return err
		}
		cfg.Accounts = append(cfg.Accounts, Account{Account: row, LastSyncStatus: info.Status, LastSyncTime: info.Time})
	}
	for key, dst := range cfg.fields() {
		raw, err := st.Settings.Get(ctx, key)
		if errors.Is(err, store.ErrNotFound) {
			continue
		}
		if err != nil {
			return err
		}
		if err := json.Unmarshal([]byte(raw), dst); err != nil {
			slog.Warn("Ignoring an unreadable setting", "key", key, "error", err)
		}
	}
	globalConfig = cfg
	return nil
}

// fields maps every stored settings key to its field.
func (c *Settings) fields() map[string]any {
	return map[string]any{
		"twitter_cookies":       &c.TwitterCookies,
		"instagram_cookies":     &c.InstagramCookies,
		"instagram_sidecar_url": &c.InstagramSidecarURL,
		"thumbnails_dir":        &c.ThumbnailsDir,
		"tiktok_cookies":        &c.TikTokCookies,
		"youtube_cookies":       &c.YouTubeCookies,
		"auto_sync_interval":    &c.AutoSyncInterval,
		"quiet_hours":           &c.QuietHours,
		"max_concurrent":        &c.MaxConcurrent,
	}
}

// UpdateSettings applies fn to the settings and saves them; an error changes nothing. It returns the old and new ones.
func UpdateSettings(st *store.Store, fn func(*Settings) error) (before, after Settings, err error) {
	configMu.Lock()
	defer configMu.Unlock()
	before = globalConfig.Settings
	next := before
	if err := fn(&next); err != nil {
		return before, before, err
	}
	values := map[string]string{}
	for key, v := range next.fields() {
		b, err := json.Marshal(v)
		if err != nil {
			return before, before, err
		}
		values[key] = string(b)
	}
	if err := st.Settings.SetAll(context.Background(), values); err != nil {
		return before, before, err
	}
	globalConfig.Settings = next
	return before, next, nil
}

// UpdateAccounts applies fn to the account list and persists the result under the config lock, so concurrent
// edits from several requests or tabs cannot overwrite each other.
func UpdateAccounts(st *store.Store, fn func([]Account) ([]Account, error)) (Config, error) {
	configMu.Lock()
	defer configMu.Unlock()
	next, err := fn(slices.Clone(globalConfig.Accounts))
	if err != nil {
		return globalConfig, err
	}
	rows := make([]store.Account, len(next))
	for i, acc := range next {
		rows[i] = acc.Account
	}
	if err := st.Accounts.ReplaceAll(context.Background(), rows); err != nil {
		return globalConfig, err
	}
	globalConfig.Accounts = next
	return globalConfig, nil
}

func GetConfig() Config {
	configMu.RLock()
	defer configMu.RUnlock()
	return globalConfig
}
