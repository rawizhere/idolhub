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
	// Error says why the last sync failed; it is empty after a good one.
	Error  string `json:"error,omitempty"`
	Paused bool   `json:"paused"`
	// LastSuccess is when the last complete sync started; UpdatedAt also moves with every log line.
	LastSuccess time.Time `json:"last_success"`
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

type target struct {
	TaskProgress
	watermark   time.Time
	forceFull   bool
	resyncAgain bool
	backfilled  bool
	newFiles    []string
	unfinished  []string
	// baseline holds the files before a sync whose gallery refresh failed; the next sync finds the new files of both.
	baseline map[string]int64
	cancel   context.CancelFunc
}

func (t *target) active() bool { return t.Status == statusRunning || t.Status == statusQueued }

type Orchestrator struct {
	scrape     ScrapeFunc
	mediaIndex *gallery.Index
	accounts   *store.AccountStore
	posts      *store.PostStore
	settings   *store.SettingsStore
	runs       *store.RunStore
	originals  *store.OriginalStore

	events    *sseHub
	logEvents chan logEvent
	ctx       context.Context
	stop      context.CancelFunc
	wg        sync.WaitGroup

	writeMu     sync.Mutex
	writes      []func()
	wake        chan struct{}
	nextSync    time.Time
	mu          sync.RWMutex
	open        bool
	renames     int
	held        map[string]bool
	targets     map[string]*target
	pending     []*target
	running     map[string]*target
	blockUntil  map[string]time.Time
	fullResync  map[string]bool
	checkpoints map[string]checkpoint
	globalLogs  []TaskLog
	lastSync    time.Time
}

func taskKey(platform, username string) string {
	return platform + "/" + strings.ToLower(username)
}

// New builds an orchestrator without starting anything; targets arrive with Open.
func New(mediaIndex *gallery.Index, st *store.Store, scrape ScrapeFunc) *Orchestrator {
	ctx, stop := context.WithCancel(context.Background())
	return &Orchestrator{
		scrape:      scrape,
		mediaIndex:  mediaIndex,
		accounts:    st.Accounts,
		posts:       st.Posts,
		settings:    st.Settings,
		runs:        st.Runs,
		originals:   st.Originals,
		events:      newSSEHub(),
		logEvents:   make(chan logEvent, 4096),
		ctx:         ctx,
		stop:        stop,
		held:        make(map[string]bool),
		targets:     make(map[string]*target),
		running:     make(map[string]*target),
		blockUntil:  loadBlocks(st.Settings),
		wake:        make(chan struct{}, 1),
		fullResync:  loadFullResync(st.Settings),
		checkpoints: loadCheckpoints(st.Settings),
		lastSync:    time.Now(),
	}
}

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
	o.unlockAndPersist()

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
	defer o.unlockAndPersist()
	o.open = true
	o.syncTargetsLocked()
}

// SyncTargets makes the configured accounts the known targets. Syncs of removed ones are cancelled.
func (o *Orchestrator) SyncTargets() {
	o.mu.Lock()
	defer o.unlockAndPersist()
	o.syncTargetsLocked()
}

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
		info := store.SyncInfo{Time: acc.LastSyncTime, Status: acc.LastSyncStatus}
		t := &target{watermark: info.Time, TaskProgress: TaskProgress{
			Username: acc.Username, Platform: acc.Platform, Status: info.Status, Logs: []TaskLog{}, UpdatedAt: info.Time,
		}}
		o.targets[key] = t
		added, unfinished, err := o.accounts.NewFiles(context.Background(), acc.Platform, acc.Username)
		if err != nil {
			slog.Warn("Failed to load the new files of the last sync", "user", acc.Username, "platform", acc.Platform, "error", err)
		}
		t.newFiles, t.unfinished = added, unfinished
		if t.Status == statusFailed {
			if runs, err := o.runs.List(o.ctx, acc.Platform, acc.Username, 1); err == nil && len(runs) > 0 {
				t.Error = runs[0].Error
			}
		}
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
	o.pruneCheckpointsLocked(current)
	known := len(o.fullResync)
	maps.DeleteFunc(o.fullResync, func(key string, _ bool) bool { return !current[key] })
	if len(o.fullResync) != known {
		o.saveFullResyncLocked()
	}
}

func (o *Orchestrator) setStatusLocked(t *target, status string, pct int) {
	t.Status, t.Progress = status, pct
	o.persistLocked(t)
	o.broadcast(SSEEvent{Type: "status", Username: t.Username, Platform: t.Platform, Status: status, Progress: pct})
}

func (o *Orchestrator) persistLocked(t *target) {
	platform, user, status, at := t.Platform, t.Username, t.Status, t.watermark
	o.writes = append(o.writes, func() {
		if err := o.accounts.SetSyncInfo(context.Background(), platform, user, status, at); err != nil {
			slog.Warn("Failed to persist sync info", "user", user, "platform", platform, "error", err)
		}
	})
}

func (o *Orchestrator) setNewLocked(t *target, added, unfinished []string) {
	t.newFiles, t.unfinished = added, unfinished
	platform, user := t.Platform, t.Username
	o.writes = append(o.writes, func() {
		if err := o.accounts.SetNewFiles(context.Background(), platform, user, added, unfinished); err != nil {
			slog.Warn("Failed to persist the new files", "user", user, "platform", platform, "error", err)
		}
	})
}

// Capture immutable writes under mu and drain them in transition order outside it.
func (o *Orchestrator) unlockAndPersist() {
	pending := len(o.writes) > 0
	o.mu.Unlock()
	if !pending {
		return
	}
	o.writeMu.Lock()
	defer o.writeMu.Unlock()
	o.mu.Lock()
	writes := o.writes
	o.writes = nil
	o.mu.Unlock()
	for _, write := range writes {
		write()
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
		defer o.unlockAndPersist()
		delete(o.held, key)
		o.dispatchLocked()
	}()
	return fn()
}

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

func (o *Orchestrator) ResetTarget(platform, username string) {
	o.mu.Lock()
	defer o.unlockAndPersist()
	key := taskKey(platform, username)
	o.dropCheckpointLocked(key)
	if t, ok := o.targets[key]; ok {
		t.resyncAgain = t.active()
		t.watermark, t.UpdatedAt = time.Time{}, time.Time{}
		t.backfilled = false
		t.baseline = nil
		o.setNewLocked(t, nil, nil)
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
		defer o.unlockAndPersist()
		if err == nil {
			o.renameLocked(platform, from, to)
		}
		o.renames--
		o.syncTargetsLocked()
		return err
	}
	return o.WhileIdle(platform, from, func() error {
		if taskKey(platform, from) == taskKey(platform, to) {
			return renameFiles()
		}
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
		o.saveBlocksLocked()
	}
	if cp, ok := o.checkpoints[oldKey]; ok {
		delete(o.checkpoints, oldKey)
		o.checkpoints[newKey] = cp
		o.saveCheckpointsLocked()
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
	added := make([][]string, len(accounts))
	o.mu.RLock()
	for i, acc := range accounts {
		result[i] = TaskProgress{Username: acc.Username, Platform: acc.Platform, Status: statusIdle, Logs: []TaskLog{}, UpdatedAt: acc.LastSyncTime, LastSuccess: acc.LastSyncTime}
		if t, ok := o.targets[taskKey(acc.Platform, acc.Username)]; ok {
			result[i] = t.TaskProgress
			result[i].LastSuccess = t.watermark
			added[i] = t.newFiles
			result[i].Logs = slices.Clone(t.Logs[max(0, len(t.Logs)-10):])
		}
		if _, blocked := o.blockedLocked(acc.Platform, acc.Username); blocked {
			result[i].AuthError = true
		}
		result[i].Paused = acc.Paused
	}
	o.mu.RUnlock()
	for i := range result {
		result[i].MediaCount = o.mediaIndex.Count(result[i].Platform, result[i].Username)
		result[i].NewCount = o.mediaIndex.CountOf(result[i].Platform, result[i].Username, added[i])
	}
	return result
}

// NewFiles names the files that the last completed sync of an account and the unfinished ones before it added. NewCount leaves out the deleted ones.
func (o *Orchestrator) NewFiles(platform, username string) []string {
	o.mu.RLock()
	defer o.mu.RUnlock()
	if t, ok := o.targets[taskKey(platform, username)]; ok {
		return t.newFiles
	}
	return nil
}

// SSEHandler serves the dashboard event stream.
func (o *Orchestrator) SSEHandler() http.Handler {
	return o.events
}

// ShutdownSSE ends every open event stream so the HTTP server can drain.
func (o *Orchestrator) ShutdownSSE() {
	o.events.close()
}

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

func (o *Orchestrator) saveFullResyncLocked() *error {
	b, _ := json.Marshal(slices.Sorted(maps.Keys(o.fullResync)))
	var result error
	o.writes = append(o.writes, func() {
		result = o.settings.Set(context.Background(), fullResyncSetting, string(b))
		if result != nil {
			slog.Warn("Failed to persist pending full resyncs", "error", result)
		}
	})
	return &result
}

// RequestFullResync is the callback used by legacy file migrations.
func (o *Orchestrator) RequestFullResync(platform, username string) {
	_ = o.RequireFullResync(platform, username)
}

// RequireFullResync returns once the next full sync is durable.
func (o *Orchestrator) RequireFullResync(platform, username string) error {
	o.mu.Lock()
	key := taskKey(platform, username)
	if t := o.running[key]; t != nil {
		t.resyncAgain = true
	}
	o.dropCheckpointLocked(key)
	o.fullResync[key] = true
	result := o.saveFullResyncLocked()
	o.unlockAndPersist()
	return *result
}
