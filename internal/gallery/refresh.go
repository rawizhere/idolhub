package gallery

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"log/slog"
	"strings"
	"sync"
	"time"

	"golang.org/x/sync/errgroup"

	"idolhub/internal/config"
	"idolhub/internal/library"
	"idolhub/internal/store"
)

const (
	// refreshEvery leaves room for a slow scan, so files added outside the app show within 10 minutes.
	refreshEvery = 9 * time.Minute
	// firstScanWait limits how long the first start waits for the disk.
	firstScanWait = 30 * time.Second
	// restoreAtOnce keeps the memory peak of a restart low.
	restoreAtOnce = 3
)

// Index serves gallery views from memory. The methods are safe for concurrent use; returned files and posts must not be modified.
type Index struct {
	posts *store.PostStore
	scan  func(context.Context, library.Target) (library.Scan, error)

	// scanning allows one disk scan at a time, so a scan that starts after a change also publishes last.
	scanning sync.Mutex

	mu     sync.RWMutex
	snaps  map[string]*snapshot
	volume Volume
}

// Volume describes the media disk as of the last scan.
type Volume struct {
	FreeBytes  int64
	Quarantine library.Usage
}

func NewIndex(posts *store.PostStore) *Index {
	return &Index{
		posts: posts,
		scan:  func(ctx context.Context, t library.Target) (library.Scan, error) { return t.Scan(ctx) },
		snaps: map[string]*snapshot{},
	}
}

// keyOf ignores case.
func keyOf(platform, username string) string {
	return strings.ToLower(platform + "/" + username)
}

func (x *Index) get(platform, username string) *snapshot {
	x.mu.RLock()
	defer x.mu.RUnlock()
	return x.snaps[keyOf(platform, username)]
}

func (x *Index) set(platform, username string, s *snapshot) {
	x.mu.Lock()
	defer x.mu.Unlock()
	if s == nil {
		delete(x.snaps, keyOf(platform, username))
		return
	}
	x.snaps[keyOf(platform, username)] = s
}

// open returns the last known view. An account whose folder was never seen has only its posts.
func (x *Index) open(platform, username string) (*snapshot, error) {
	t, err := library.Open(platform, username, "")
	if err != nil {
		return nil, err
	}
	if s := x.get(platform, username); s != nil {
		return s, nil
	}
	s, err := x.build(context.Background(), t, library.Scan{})
	if err != nil {
		slog.Warn("Failed to list posts from store", "platform", platform, "user", username, "error", err)
		return &snapshot{}, nil
	}
	return s, nil
}

func (x *Index) build(ctx context.Context, t library.Target, scan library.Scan) (*snapshot, error) {
	rows, err := x.posts.ListByAccount(ctx, t.Platform, t.Username, noLimit)
	if err != nil {
		return nil, err
	}
	s := newSnapshot(t, scan.Files, rows)
	s.media, s.thumbs = scan.Media, scan.Thumbs
	return s, nil
}

func (x *Index) Count(platform, username string) int {
	if s := x.get(platform, username); s != nil {
		return len(s.files)
	}
	return 0
}

// Usage reports an account's media and previews as of its last scan.
func (x *Index) Usage(platform, username string) (media, thumbs library.Usage) {
	if s := x.get(platform, username); s != nil {
		return s.media, s.thumbs
	}
	return library.Usage{}, library.Usage{}
}

func (x *Index) Volume() Volume {
	x.mu.RLock()
	defer x.mu.RUnlock()
	return x.volume
}

// Load restores the views of the last run without the media disk. Only the first start has none and waits for a scan.
func (x *Index) Load(ctx context.Context) {
	scans, err := x.posts.MediaScans(ctx)
	if err != nil {
		slog.Warn("Failed to load the saved media scans", "error", err)
	}
	var group errgroup.Group
	group.SetLimit(restoreAtOnce)
	for _, m := range scans {
		group.Go(func() error {
			if err := x.restore(ctx, m); err != nil {
				slog.Warn("Failed to restore a media scan", "platform", m.Platform, "user", m.Username, "error", err)
			}
			return nil
		})
	}
	_ = group.Wait()
	if len(scans) > 0 {
		return
	}
	done := make(chan struct{})
	go func() {
		defer close(done)
		x.Refresh(ctx)
	}()
	select {
	case <-done:
	case <-ctx.Done():
	case <-time.After(firstScanWait):
		slog.Warn("The media disk is slow, starting without a complete gallery")
	}
}

func (x *Index) restore(ctx context.Context, m store.MediaScan) error {
	t, err := library.Open(m.Platform, m.Username, "")
	if err != nil {
		return err
	}
	var scan library.Scan
	if err := json.Unmarshal([]byte(m.Data), &scan); err != nil {
		return err
	}
	s, err := x.build(ctx, t, scan)
	if err != nil {
		return err
	}
	x.set(t.Platform, t.Username, s)
	return nil
}

// Run rescans the library now and then every refreshEvery, until ctx ends.
func (x *Index) Run(ctx context.Context) {
	for {
		x.Refresh(ctx)
		select {
		case <-ctx.Done():
			return
		case <-time.After(refreshEvery):
		}
	}
}

// Refresh rescans every known account, one after another.
func (x *Index) Refresh(ctx context.Context) {
	x.RefreshVolume()
	seen := map[string]bool{}
	for _, acc := range x.accounts() {
		if key := keyOf(acc.Platform, acc.Username); ctx.Err() == nil && !seen[key] {
			seen[key] = true
			x.refresh(ctx, acc.Platform, acc.Username)
		}
	}
}

func (x *Index) accounts() []Account {
	var out []Account
	for _, acc := range config.GetConfig().Accounts {
		out = append(out, Account{acc.Platform, acc.Username})
	}
	for _, t := range library.AllAccounts("") {
		out = append(out, Account{t.Platform, t.Username})
	}
	x.mu.RLock()
	defer x.mu.RUnlock()
	for key, s := range x.snaps {
		platform, _, _ := strings.Cut(key, "/")
		out = append(out, Account{platform, s.username})
	}
	return out
}

// Invalidate rescans an account after its files or posts changed. The views are fresh when it returns.
func (x *Index) Invalidate(platform, username string) {
	x.refresh(context.Background(), platform, username)
	x.RefreshVolume()
}

// RefreshVolume measures the quarantine folder and the free space.
func (x *Index) RefreshVolume() {
	x.scanning.Lock()
	defer x.scanning.Unlock()
	v := Volume{FreeBytes: library.FreeBytes(), Quarantine: library.QuarantineUsage()}
	x.mu.Lock()
	defer x.mu.Unlock()
	x.volume = v
}

func (x *Index) refresh(ctx context.Context, platform, username string) {
	x.scanning.Lock()
	defer x.scanning.Unlock()
	if err := x.rescan(ctx, platform, username); err != nil && ctx.Err() == nil {
		slog.Warn("Failed to refresh the gallery, keeping the last known files", "platform", platform, "user", username, "error", err)
	}
}

func (x *Index) rescan(ctx context.Context, platform, username string) error {
	cfg := config.GetConfig()
	// The configured spelling wins, because posts are stored under it.
	for _, acc := range cfg.Accounts {
		if keyOf(acc.Platform, acc.Username) == keyOf(platform, username) {
			platform, username = acc.Platform, acc.Username
		}
	}
	t, err := library.Open(platform, username, cfg.ThumbnailsDir)
	if err != nil {
		return err
	}
	scan, err := x.scan(ctx, t)
	if errors.Is(err, fs.ErrNotExist) {
		if x.get(platform, username) == nil {
			return nil
		}
		if x.unmounted() {
			return fmt.Errorf("the media folder looks unmounted: %w", err)
		}
		x.set(platform, username, nil)
		return x.posts.DeleteMediaScan(ctx, platform, username)
	}
	if err != nil {
		return err
	}
	sortNewestFirst(scan.Files)
	data, err := json.Marshal(scan)
	if err != nil {
		return err
	}
	if err := x.posts.SaveMediaScan(ctx, store.MediaScan{Platform: platform, Username: username, Data: string(data)}); err != nil {
		slog.Warn("Failed to save a media scan", "platform", platform, "user", username, "error", err)
	}
	s, err := x.build(ctx, t, scan)
	if err != nil {
		return err
	}
	x.set(platform, username, s)
	return nil
}

// unmounted reports whether most known account folders are gone at once, which an outage does and a user rarely does.
func (x *Index) unmounted() bool {
	x.mu.RLock()
	known := len(x.snaps)
	x.mu.RUnlock()
	return 2*len(library.AllAccounts("")) < known
}
