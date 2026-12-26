package orchestrator

import (
	"log/slog"
	"math/rand"
	"slices"
	"time"

	"idolhub/internal/config"
)

func (o *Orchestrator) LastSyncTime() time.Time {
	o.mu.RLock()
	defer o.mu.RUnlock()
	return o.lastSync
}

func (o *Orchestrator) NextAutoSync() *time.Time {
	o.mu.RLock()
	defer o.mu.RUnlock()
	if o.nextSync.IsZero() {
		return nil
	}
	return new(o.nextSync)
}

func (o *Orchestrator) autoSyncLoop() {
	for o.ctx.Err() == nil {
		interval := config.GetConfig().AutoSyncInterval
		var next time.Time
		var tick <-chan time.Time
		if interval > 0 {
			d := time.Duration(interval) * time.Hour
			next = time.Now().Truncate(d).Add(d + time.Duration(rand.Int63n(int64(20*time.Minute))))
			tick = time.After(time.Until(next))
		}
		o.mu.Lock()
		o.nextSync = next
		o.mu.Unlock()
		select {
		case <-o.ctx.Done():
			return
		case <-o.wake:
			continue
		case <-tick:
		}
		if c := config.GetConfig(); c.AutoSyncInterval != interval || c.InQuietHours(time.Now()) {
			continue
		}
		o.mu.Lock()
		o.nextSync = time.Time{}
		o.lastSync = time.Now()
		o.mu.Unlock()
		o.autoSyncRound()
	}
}

func (o *Orchestrator) autoSyncRound() {
	// random order and uneven gaps: a fixed sequence at fixed gaps reads as a batch job
	accs := slices.Clone(config.GetConfig().Accounts)
	rand.Shuffle(len(accs), func(i, j int) { accs[i], accs[j] = accs[j], accs[i] })
	for _, listed := range accs {
		if config.GetConfig().AutoSyncInterval <= 0 {
			return
		}
		if config.GetConfig().InQuietHours(time.Now()) {
			slog.Info("Quiet hours started, leaving the remaining targets for the next run")
			return
		}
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
		select {
		case <-o.ctx.Done():
			return
		case <-o.wake:
			return
		case <-time.After(5*time.Minute + time.Duration(rand.Int63n(int64(10*time.Minute)))):
		}
	}
}
