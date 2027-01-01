package orchestrator

import (
	"context"
	"encoding/json"
	"errors"
	"idolhub/internal/store"
	"log/slog"
	"strings"
	"time"

	"idolhub/internal/config"
	"idolhub/internal/scraper"
)

// sessionPause is how long a rejected session rests. More requests with a flagged session only prolong the block.
const sessionPause = 6 * time.Hour

// SessionFor returns the login an account syncs with: its own cookies, or the shared session.
func SessionFor(s config.Settings, acc config.Account) scraper.Session {
	if acc.Cookies != "" {
		// never mixed with the shared cookies or the sidecar: cookies from two browsers are a strong bot signal
		return scraper.Session{Cookies: acc.Cookies}
	}
	return SharedSession(s, acc.Platform)
}

func SharedSession(s config.Settings, platform string) scraper.Session {
	sess := scraper.Session{Cookies: s.Cookies(platform)}
	if p, _ := scraper.PlatformByName(platform); p.Sidecar {
		sess.SidecarURL = s.InstagramSidecarURL
	}
	return sess
}

func sessionKey(platform, username string) string {
	if acc, ok := account(platform, username); ok && acc.Cookies != "" {
		return taskKey(platform, username)
	}
	return platform
}

func (o *Orchestrator) blockedLocked(platform, username string) (until time.Time, blocked bool) {
	until = o.blockUntil[sessionKey(platform, username)]
	return until, time.Now().Before(until)
}

func (o *Orchestrator) blockLocked(platform, username string, rejected scraper.Session) {
	acc, _ := account(platform, username)
	if SessionFor(config.GetConfig().Settings, acc) != rejected {
		return
	}
	until := time.Now().Add(sessionPause)
	o.blockUntil[sessionKey(platform, username)] = until
	o.saveBlocksLocked()
	slog.Warn("Session rejected; pausing the syncs that use it", "user", username, "platform", platform, "resume_after", until.Format(time.RFC3339))
}

// ResetSessionBlock lifts the pause of a replaced session. An empty username means the platform's shared one.
func (o *Orchestrator) ResetSessionBlock(platform, username string) {
	key := platform
	if username != "" {
		key = taskKey(platform, username)
	}
	o.mu.Lock()
	defer o.unlockAndPersist()
	delete(o.blockUntil, key)
	o.saveBlocksLocked()
	for _, t := range o.targets {
		if sessionKey(t.Platform, t.Username) == key {
			t.AuthError = false
		}
	}
}

func hintSessionRefresh(log *slog.Logger, err error) {
	switch {
	case errors.Is(err, scraper.ErrRateLimited):
		log.Warn("The platform is limiting requests (429); the session is still valid, so wait instead of saving the cookies again")
	case errors.Is(err, scraper.ErrAuthExpired):
		log.Warn("The platform rejected the session; paste a fresh cookie export in settings")
	case strings.Contains(err.Error(), "Cannot find query with id"):
		log.Warn("Twitter changed its internal API and the new query id was not found; IdolHub needs an update")
	}
}

const sessionBlocksSetting = "session_blocks"

func loadBlocks(st *store.SettingsStore) map[string]time.Time {
	var blocks map[string]time.Time
	if raw, err := st.Get(context.Background(), sessionBlocksSetting); err == nil && json.Unmarshal([]byte(raw), &blocks) == nil && blocks != nil {
		for k, v := range blocks {
			if !time.Now().Before(v) {
				delete(blocks, k)
			}
		}
		return blocks
	}
	return make(map[string]time.Time)
}

func (o *Orchestrator) saveBlocksLocked() {
	b, _ := json.Marshal(o.blockUntil)
	o.writes = append(o.writes, func() {
		if err := o.settings.Set(context.Background(), sessionBlocksSetting, string(b)); err != nil {
			slog.Warn("Failed to save session pauses", "error", err)
		}
	})
}
