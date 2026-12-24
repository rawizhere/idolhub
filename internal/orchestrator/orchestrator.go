// Package orchestrator queues syncs, runs them within the configured limits and reports their progress to the dashboard.
package orchestrator

import (
	"context"
	"encoding/json"
	"errors"
	"log/slog"
	"maps"
	"net/http"
	"slices"
	"strings"
	"sync"
	"time"

	"idolhub/internal/config"
	"idolhub/internal/gallery"
	"idolhub/internal/scraper"
	"idolhub/internal/store"
)

// ErrBusy means the target is syncing, waiting in the queue or being changed by another request.
var ErrBusy = errors.New("the account is busy, try again when its sync or file update is done")

const (
	statusIdle      = "idle"
	statusQueued    = "queued"
	statusRunning   = "running"
	statusCompleted = "completed"
	statusFailed    = "failed"
)

type TaskLog struct {
	Timestamp time.Time `json:"timestamp"`
	Level     string    `json:"level"`
	Message   string    `json:"message"`
}

// TaskProgress is a target as the dashboard shows it.
type TaskProgress struct {
	Username   string    `json:"username"`
	Platform   string    `json:"platform"`
	Status     string    `json:"status"` // "idle", "queued", "running", "completed", "failed"
	Progress   int       `json:"progress"`
	Logs       []TaskLog `json:"logs"`
	UpdatedAt  time.Time `json:"updated_at"`
	MediaCount int       `json:"media_count"`
	NewCount   int       `json:"new_count"`
	AuthError  bool      `json:"auth_error"`
	Paused     bool      `json:"paused"`
}

// SSEEvent pushed to all connected SSE clients
type SSEEvent struct {
	Type     string `json:"type"` // "log", "status", "progress"
	Username string `json:"username"`
	Platform string `json:"platform,omitempty"`
	Level    string `json:"level,omitempty"`
	Message  string `json:"message,omitempty"`
	Status   string `json:"status,omitempty"`
	Progress int    `json:"progress,omitempty"`
}

// ScrapeFunc downloads what is new for a target; scraper.Scrape is the real one.
type ScrapeFunc func(ctx context.Context, t scraper.Target, opts scraper.Options) error

// target is the state of one account.
type target struct {
	TaskProgress
	// watermark is the start of the last successful sync; the next one looks for posts after it.
	watermark time.Time
	// forceFull is what the caller asked for when the target was queued.
	forceFull bool
	// resyncAgain is set when a full sync is requested during a run, so that run does not clear the request.
	resyncAgain bool
	// backfilled is set once a full sync has saved post text; an account whose posts all fail its filters stays at zero posts.
	backfilled bool
	// cancel stops the running sync.
	cancel context.CancelFunc
}

func (t *target) active() bool { return t.Status == statusRunning || t.Status == statusQueued }

type Orchestrator struct {
	scrape     ScrapeFunc
	mediaIndex *gallery.Index
	accounts   *store.AccountStore
	posts      *store.PostStore
	settings   *store.SettingsStore
	runs       *store.RunStore

	events    *sseHub
	logEvents chan logEvent
	// ctx ends with Shutdown and stops the schedulers.
	ctx  context.Context
	stop context.CancelFunc
	// wg counts the sync goroutines for Shutdown.
	wg sync.WaitGroup

	// mu guards everything below. Status changes are stored and broadcast while it is held, so they keep their order.
	mu sync.RWMutex
	// open is set once the startup migrations are done; there are no targets before that.
	open bool
	// renames counts the renames in progress; the target list is left alone meanwhile.
	renames int
	// held has the task keys whose files are being changed. Their syncs wait in the queue.
	held map[string]bool
	// targets is keyed by taskKey: the same handle on two platforms is two independent targets.
	targets map[string]*target
	// pending is the sync queue, oldest first.
	pending []*target
	// running holds the syncs in progress by taskKey. A removed target stays here until its sync has stopped.
	running map[string]*target
	// blockUntil pauses rejected sessions, by sessionKey.
	blockUntil map[string]time.Time
	// fullResync holds the task keys whose next sync must be a full one.
	fullResync map[string]bool
	globalLogs []TaskLog
	lastSync   time.Time
}

// taskKey identifies one target.
func taskKey(platform, username string) string {
	return platform + "/" + strings.ToLower(username)
}

// New builds an orchestrator without starting anything; targets arrive with Open.
func New(mediaIndex *gallery.Index, st *store.Store, scrape ScrapeFunc) *Orchestrator {
	ctx, stop := context.WithCancel(context.Background())
	return &Orchestrator{
		scrape:     scrape,
		mediaIndex: mediaIndex,
		accounts:   st.Accounts,
		posts:      st.Posts,
		settings:   st.Settings,
		runs:       st.Runs,
		events:     newSSEHub(),
		logEvents:  make(chan logEvent, 4096),
		ctx:        ctx,
		stop:       stop,
		held:       make(map[string]bool),
		targets:    make(map[string]*target),
		running:    make(map[string]*target),
		blockUntil: make(map[string]time.Time),
		fullResync: loadFullResync(st.Settings),
		lastSync:   time.Now(),
	}
}

// Start routes the process logs into the task logs and starts the auto-sync loop.
func (o *Orchestrator) Start() {
	o.captureLogs()
	scraper.EnsureYTDLP(o.ctx)
	scraper.StartYTDLPUpdateLoop(o.ctx)
	go o.autoSyncLoop()
}

// Shutdown stops the auto-sync loop, cancels every sync and waits for them to stop, at most until ctx ends.
func (o *Orchestrator) Shutdown(ctx context.Context) {
	slog.Info("Shutting down orchestrator")
	o.stop()
	o.mu.Lock()
	for _, t := range slices.Clone(o.pending) {
		o.dequeueLocked(t)
	}
	for _, t := range o.running {
		t.cancel()
	}
	o.mu.Unlock()

	done := make(chan struct{})
	go func() {
		o.wg.Wait()
		close(done)
	}()
	select {
	case <-done:
		slog.Info("Orchestrator shut down")
	case <-ctx.Done():
		slog.Warn("Some syncs did not stop in time")
	}
}

// Open lets syncs start. Call it once, after the startup migrations.
func (o *Orchestrator) Open() {
	o.mu.Lock()
	defer o.mu.Unlock()
	o.open = true
	o.syncTargetsLocked()
}

// SyncTargets makes the configured accounts the known targets. Syncs of removed ones are cancelled.
func (o *Orchestrator) SyncTargets() {
	o.mu.Lock()
	defer o.mu.Unlock()
	o.syncTargetsLocked()
}

// syncTargetsLocked reads the config under mu, so the last of several concurrent calls sees the newest account list.
func (o *Orchestrator) syncTargetsLocked() {
	if !o.open || o.renames > 0 {
		return
	}
	current := make(map[string]bool)
	for _, acc := range config.GetConfig().Accounts {
		key := taskKey(acc.Platform, acc.Username)
		current[key] = true
		if _, exists := o.targets[key]; exists {
			continue
		}
		info, err := o.accounts.GetSyncInfo(context.Background(), acc.Platform, acc.Username)
		if err != nil {
			slog.Warn("Failed to load sync info", "user", acc.Username, "platform", acc.Platform, "error", err)
		}
		t := &target{watermark: info.Time, TaskProgress: TaskProgress{
			Username: acc.Username, Platform: acc.Platform, Status: info.Status, Logs: []TaskLog{}, UpdatedAt: info.Time,
		}}
		o.targets[key] = t
		// "running" or "queued" is left over from a process that was killed
		if t.Status == "" || t.active() {
			t.Status = statusIdle
			o.persistLocked(t)
		}
	}
	for key, t := range o.targets {
		if current[key] {
			continue
		}
		o.dequeueLocked(t)
		if t.cancel != nil {
			t.cancel()
		}
		delete(o.targets, key)
	}
	known := len(o.fullResync)
	maps.DeleteFunc(o.fullResync, func(key string, _ bool) bool { return !current[key] })
	if len(o.fullResync) != known {
		o.saveFullResyncLocked()
	}
}

// setStatusLocked records a status change, stores it and tells the dashboard.
func (o *Orchestrator) setStatusLocked(t *target, status string, pct int) {
	t.Status, t.Progress = status, pct
	o.persistLocked(t)
	o.broadcast(SSEEvent{Type: "status", Username: t.Username, Platform: t.Platform, Status: status, Progress: pct})
}

func (o *Orchestrator) persistLocked(t *target) {
	if err := o.accounts.SetSyncInfo(context.Background(), t.Platform, t.Username, t.Status, t.watermark); err != nil {
		slog.Warn("Failed to persist sync info", "user", t.Username, "platform", t.Platform, "error", err)
	}
}

// setProgress records a running target's percentage and pushes changes to the dashboard.
func (o *Orchestrator) setProgress(t *target, pct int) {
	o.mu.Lock()
	defer o.mu.Unlock()
	if t.Status == statusRunning && t.Progress != pct {
		t.Progress = pct
		o.broadcast(SSEEvent{Type: "progress", Username: t.Username, Platform: t.Platform, Status: t.Status, Progress: pct})
	}
}

// WhileIdle runs fn, which may change the target's files, while its syncs wait. It returns ErrBusy when a sync is active.
func (o *Orchestrator) WhileIdle(platform, username string, fn func() error) error {
	o.mu.Lock()
	key := taskKey(platform, username)
	t, ok := o.targets[key]
	if !o.open || ok && t.active() || o.held[key] || o.running[key] != nil {
		o.mu.Unlock()
		return ErrBusy
	}
	o.held[key] = true
	o.mu.Unlock()
	defer func() {
		o.mu.Lock()
		defer o.mu.Unlock()
		delete(o.held, key)
		o.dispatchLocked()
	}()
	return fn()
}

// idlePoll is how often WhenIdle looks whether a busy target is free.
const idlePoll = 2 * time.Second

// WhenIdle is WhileIdle for background work: it waits for a busy target until ctx ends.
func (o *Orchestrator) WhenIdle(ctx context.Context, platform, username string, fn func() error) error {
	for {
		if err := ctx.Err(); err != nil {
			return err
		}
		if err := o.WhileIdle(platform, username, fn); !errors.Is(err, ErrBusy) {
			return err
		}
		select {
		case <-ctx.Done():
		case <-time.After(idlePoll):
		}
	}
}

// ResetTarget forgets what the target has already synced, so the next sync starts from its first post.
func (o *Orchestrator) ResetTarget(platform, username string) {
	o.mu.Lock()
	defer o.mu.Unlock()
	if t, ok := o.targets[taskKey(platform, username)]; ok {
		t.watermark, t.UpdatedAt = time.Time{}, time.Time{}
		t.NewCount, t.backfilled = 0, false
		// a sync that waits for the reset keeps its place in the queue
		if t.active() {
			o.persistLocked(t)
			return
		}
		o.setStatusLocked(t, statusIdle, 0)
	}
}

// Rename gives an idle target a new handle: move renames its files and rows, then its state here follows.
func (o *Orchestrator) Rename(platform, from, to string, move func() error) error {
	renameFiles := func() error {
		o.mu.Lock()
		o.renames++
		o.mu.Unlock()

		err := move()

		o.mu.Lock()
		defer o.mu.Unlock()
		if err == nil {
			o.renameLocked(platform, from, to)
		}
		o.renames--
		// picks up the account changes made during the move
		o.syncTargetsLocked()
		return err
	}
	return o.WhileIdle(platform, from, func() error {
		if taskKey(platform, from) == taskKey(platform, to) {
			return renameFiles()
		}
		// a removed account of that name may still be finishing its sync
		return o.WhileIdle(platform, to, renameFiles)
	})
}

func (o *Orchestrator) renameLocked(platform, from, to string) {
	oldKey, newKey := taskKey(platform, from), taskKey(platform, to)
	if t, ok := o.targets[oldKey]; ok {
		delete(o.targets, oldKey)
		t.Username = to
		o.targets[newKey] = t
	}
	if until, ok := o.blockUntil[oldKey]; ok {
		delete(o.blockUntil, oldKey)
		o.blockUntil[newKey] = until
	}
	if o.fullResync[oldKey] {
		delete(o.fullResync, oldKey)
		o.fullResync[newKey] = true
		o.saveFullResyncLocked()
	}
}

// GetAllProgress returns the state of every account, in the given order.
func (o *Orchestrator) GetAllProgress(accounts []config.Account) []TaskProgress {
	result := make([]TaskProgress, len(accounts))
	o.mu.RLock()
	for i, acc := range accounts {
		// accounts are unknown until the startup migrations are done
		result[i] = TaskProgress{Username: acc.Username, Platform: acc.Platform, Status: statusIdle, Logs: []TaskLog{}, UpdatedAt: acc.LastSyncTime}
		if t, ok := o.targets[taskKey(acc.Platform, acc.Username)]; ok {
			result[i] = t.TaskProgress
		}
		result[i].Paused = acc.Paused
	}
	o.mu.RUnlock()
	// counting may read the disk, so it stays outside the lock
	for i := range result {
		result[i].MediaCount = o.mediaIndex.Count(result[i].Platform, result[i].Username)
	}
	return result
}

// SSEHandler serves the dashboard event stream.
func (o *Orchestrator) SSEHandler() http.Handler {
	return o.events
}

// ShutdownSSE ends every open event stream so the HTTP server can drain.
func (o *Orchestrator) ShutdownSSE() {
	o.events.close()
}

// broadcast never blocks, so it may be called with mu held.
func (o *Orchestrator) broadcast(evt SSEEvent) {
	data, err := json.Marshal(evt)
	if err != nil {
		return
	}
	o.events.publish(data)
}

const fullResyncSetting = "pending_full_resync"

func loadFullResync(st *store.SettingsStore) map[string]bool {
	out := make(map[string]bool)
	raw, err := st.Get(context.Background(), fullResyncSetting)
	if err != nil {
		return out
	}
	var keys []string
	if err := json.Unmarshal([]byte(raw), &keys); err != nil {
		slog.Warn("Failed to parse pending full resyncs", "error", err)
		return out
	}
	for _, k := range keys {
		out[k] = true
	}
	return out
}

func (o *Orchestrator) saveFullResyncLocked() {
	b, _ := json.Marshal(slices.Sorted(maps.Keys(o.fullResync)))
	if err := o.settings.Set(context.Background(), fullResyncSetting, string(b)); err != nil {
		slog.Warn("Failed to persist pending full resyncs", "error", err)
	}
}

// RequestFullResync makes the next sync of a target a full one. The request survives restarts until a full sync succeeds.
func (o *Orchestrator) RequestFullResync(platform, username string) {
	o.mu.Lock()
	defer o.mu.Unlock()
	key := taskKey(platform, username)
	if t := o.running[key]; t != nil {
		t.resyncAgain = true
	}
	o.fullResync[key] = true
	o.saveFullResyncLocked()
}
