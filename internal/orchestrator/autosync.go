package orchestrator

import (
	"log/slog"
	"math/rand"
	"slices"
	"time"

	"idolhub/internal/config"
)

// LastSyncTime is when the last automatic round finished.
func (o *Orchestrator) LastSyncTime() time.Time {
	o.mu.RLock()
	defer o.mu.RUnlock()
	return o.lastSync
}

// pause waits for d and reports false when the orchestrator shuts down first.
func (o *Orchestrator) pause(d time.Duration) bool {
	select {
	case <-o.ctx.Done():
		return false
	case <-time.After(d):
		return true
	}
}

func (o *Orchestrator) autoSyncLoop() {
	slog.Info("Starting auto-sync scheduler")
	for {
		interval := config.GetConfig().AutoSyncInterval
		wait := time.Minute
		if interval > 0 {
			d := time.Duration(interval) * time.Hour
			// up to 20 minutes past the exact hour: fixed wall-clock times twice a day are a signature
			wait = time.Until(time.Now().Truncate(d).Add(d)) + time.Duration(rand.Int63n(int64(20*time.Minute)))
		}
		if !o.pause(wait) {
			return
		}
		if interval <= 0 {
			continue
		}
		if c := config.GetConfig(); c.InQuietHours(time.Now()) {
			slog.Info("Auto-sync window falls in quiet hours, skipping this run", "quiet_hours", c.QuietHours)
			continue
		}
		slog.Info("Auto-sync interval reached, triggering sync for all accounts", "interval_hours", interval)
		if !o.autoSyncRound() {
			return
		}
		o.mu.Lock()
		o.lastSync = time.Now()
		o.mu.Unlock()
	}
}

// autoSyncRound queues every account once and reports false on shutdown.
func (o *Orchestrator) autoSyncRound() bool {
	// random order and uneven gaps: a fixed sequence at fixed gaps reads as a batch job
	accs := slices.Clone(config.GetConfig().Accounts)
	rand.Shuffle(len(accs), func(i, j int) { accs[i], accs[j] = accs[j], accs[i] })
	for _, listed := range accs {
		if config.GetConfig().InQuietHours(time.Now()) {
			slog.Info("Quiet hours started, leaving the remaining targets for the next run")
			return true
		}
		// a round takes hours, so the account may have been paused or removed since it began
		acc, ok := account(listed.Platform, listed.Username)
		if !ok || acc.Paused || o.IsActive(acc.Platform, acc.Username) {
			continue
		}
		o.mu.RLock()
		_, blocked := o.blockedLocked(acc.Platform, acc.Username)
		o.mu.RUnlock()
		if blocked {
			slog.Info("Skipping auto-sync, the session was rejected", "user", acc.Username, "platform", acc.Platform)
			continue
		}
		o.StartScrape(acc.Platform, acc.Username, false)
		if !o.pause(5*time.Minute + time.Duration(rand.Int63n(int64(10*time.Minute)))) {
			return false
		}
	}
	return true
}
