package gallery

import (
	"context"
	"encoding/json"
	"errors"
	"io/fs"
	"log/slog"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"golang.org/x/sync/errgroup"

	"idolhub/internal/config"
	"idolhub/internal/library"
	"idolhub/internal/store"
)

const (
	refreshEvery  = 9 * time.Minute
	restoreAtOnce = 4
)

// Index serves gallery views from memory. The methods are safe for concurrent use; returned files and posts must not be modified.
type Index struct {
	posts *store.PostStore
	scan  func(context.Context, library.Target) (library.Scan, error)
	// ctx stops the scans that Invalidate starts; Load sets it.
	ctx       context.Context
	tickets   atomic.Uint64
	volumeDue chan struct{}

	// publishing keeps the saved scans and the views in the same order.
	publishing sync.Mutex

	mu     sync.RWMutex
	snaps  map[string]*snapshot
	volume Volume
	// published holds the ticket of each account's newest data, so a scan that started earlier cannot replace it.
	published map[string]uint64
}

// Volume describes the media disk as of the last scan.
type Volume struct {
	FreeBytes  int64
	Quarantine library.Usage
}

func NewIndex(posts *store.PostStore) *Index {
	return &Index{
		posts:     posts,
		scan:      func(ctx context.Context, t library.Target) (library.Scan, error) { return t.Scan(ctx) },
		ctx:       context.Background(),
		volumeDue: make(chan struct{}, 1),
		snaps:     map[string]*snapshot{},
		published: map[string]uint64{},
	}
}

func keyOf(platform, username string) string {
	return strings.ToLower(platform + "/" + username)
}

func (x *Index) get(platform, username string) *snapshot {
	x.mu.RLock()
	defer x.mu.RUnlock()
	return x.snaps[keyOf(platform, username)]
}

// open returns the last known view. An account whose folder was never seen has only its posts.
func (x *Index) open(platform, username string) (*snapshot, error) {
	t, err := library.Open(platform, username, "")
	if err != nil {
		return nil, err
	}
	key := keyOf(platform, username)
	x.mu.RLock()
	s, before := x.snaps[key], x.published[key]
	x.mu.RUnlock()
	if s != nil {
		return s, nil
	}
	s, err = x.build(t, library.Scan{})
	if err != nil {
		slog.Warn("Failed to list posts from store", "platform", platform, "user", username, "error", err)
		return &snapshot{}, nil
	}
	s.unscanned = true
	x.mu.Lock()
	defer x.mu.Unlock()
	// Names without posts are not kept, because a request can ask for any name.
	if len(s.posts) > 0 && x.snaps[key] == nil && x.published[key] == before {
		x.snaps[key] = s
	}
	return s, nil
}

func (x *Index) build(t library.Target, scan library.Scan) (*snapshot, error) {
	rows, err := x.posts.ListByAccount(context.Background(), t.Platform, t.Username, noLimit)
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

// CountOf counts the named files that still exist.
func (x *Index) CountOf(platform, username string, names []string) int {
	s, n := x.get(platform, username), 0
	if s == nil {
		return 0
	}
	for _, name := range names {
		if _, ok := slices.BinarySearchFunc(s.files, fileEntry{name: name, date: nameDate(name)}, newestFirst); ok {
			n++
		}
	}
	return n
}

// Sizes returns the size of every known file by name. It reports false when the folder was never scanned.
func (x *Index) Sizes(platform, username string) (map[string]int64, bool) {
	s := x.get(platform, username)
	if s == nil || s.unscanned {
		return nil, false
	}
	sizes := make(map[string]int64, len(s.files))
	for _, f := range s.files {
		sizes[f.name] = f.size
	}
	return sizes, true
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

func (x *Index) Load(ctx context.Context) {
	x.ctx = ctx
	library.MarkerExpected.Store(true)
	scans, err := x.posts.MediaScans(ctx)
	if err != nil {
		slog.Warn("Failed to load the saved media scans", "error", err)
	}
	var group errgroup.Group
	group.SetLimit(restoreAtOnce)
	for _, m := range scans {
		group.Go(func() error {
			if err := x.restore(m); err != nil {
				slog.Warn("Failed to restore a media scan", "platform", m.Platform, "user", m.Username, "error", err)
			}
			return nil
		})
	}
	_ = group.Wait()
}

// MarkDisk checks the media disk and gives a library that never had a marker file its first one.
func (x *Index) MarkDisk(ctx context.Context) error {
	recorded, err := x.posts.MediaMarkerRecorded(ctx)
	if err != nil {
		return err
	}
	if recorded {
		return library.CheckDisk()
	}
	files, err := x.posts.MediaFiles(ctx)
	if err != nil {
		return err
	}
	known := map[string]bool{}
	for _, f := range files {
		known[library.FileKey(f[0], f[1], f[2])] = true
	}
	x.mu.RLock()
	for _, s := range x.snaps {
		for _, f := range s.files {
			known[library.FileKey(s.platform, s.username, f.name)] = true
		}
	}
	x.mu.RUnlock()
	if err := library.MarkDisk(known); err != nil {
		return err
	}
	return x.posts.RecordMediaMarker(ctx)
}

func (x *Index) restore(m store.MediaScan) error {
	t, err := library.Open(m.Platform, m.Username, "")
	if err != nil {
		return err
	}
	var scan library.Scan
	if err := json.Unmarshal([]byte(m.Data), &scan); err != nil {
		return err
	}
	s, err := x.build(t, scan)
	if err != nil {
		return err
	}
	x.mu.Lock()
	defer x.mu.Unlock()
	x.snaps[keyOf(t.Platform, t.Username)] = s
	return nil
}

// Run rescans the library now and then every refreshEvery. It returns when ctx ends and its scans stopped.
func (x *Index) Run(ctx context.Context) {
	var measuring sync.WaitGroup
	defer measuring.Wait()
	measuring.Go(func() {
		for {
			select {
			case <-ctx.Done():
				return
			case <-x.volumeDue:
				x.measureVolume(ctx)
			}
		}
	})
	next := time.NewTicker(refreshEvery)
	defer next.Stop()
	for ctx.Err() == nil {
		x.Refresh(ctx)
		select {
		case <-ctx.Done():
		case <-next.C:
		}
	}
}

// Refresh rescans every known account, one after another.
func (x *Index) Refresh(ctx context.Context) {
	if err := x.MarkDisk(ctx); err != nil {
		slog.Warn("Skipping the gallery refresh, keeping the last known files", "error", err)
		return
	}
	x.volumeChanged()
	seen := map[string]bool{}
	for _, acc := range x.accounts() {
		key := keyOf(acc.Platform, acc.Username)
		if ctx.Err() != nil || seen[key] {
			continue
		}
		seen[key] = true
		if err := x.rescan(ctx, acc.Platform, acc.Username); err != nil && ctx.Err() == nil {
			slog.Warn("Failed to refresh the gallery", "platform", acc.Platform, "user", acc.Username, "error", err)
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

// Invalidate rescans an account after its files changed. The old view stays unless only saving the new one failed.
func (x *Index) Invalidate(platform, username string) error {
	x.volumeChanged()
	return x.rescan(x.ctx, platform, username)
}

// Removed takes deleted files out of an account's view and reads its posts again, without a scan.
func (x *Index) Removed(platform, username string, r library.DeleteResult) {
	x.change(platform, username, username, func(scan *library.Scan) {
		gone := map[string]bool{}
		for _, name := range r.Gone {
			gone[name] = true
		}
		scan.Files = slices.DeleteFunc(scan.Files, func(f library.File) bool {
			if gone[f.Name] {
				scan.Media.Files--
				scan.Media.Bytes -= f.Size
			}
			return gone[f.Name]
		})
		// Previews made after the last scan were never counted.
		scan.Thumbs.Files = max(0, scan.Thumbs.Files-r.Thumbs.Files)
		scan.Thumbs.Bytes = max(0, scan.Thumbs.Bytes-r.Thumbs.Bytes)
	})
}

// Settled puts restored files back into an account's view and drops removed previews from its usage, without a scan.
func (x *Index) Settled(platform, username string, done library.Settled) {
	x.change(platform, username, username, func(scan *library.Scan) {
		for _, f := range done.Restored {
			// A scan that ran after the restore already has the file.
			if slices.ContainsFunc(scan.Files, func(known library.File) bool { return known.Name == f.Name }) {
				continue
			}
			scan.Files = append(scan.Files, f)
			scan.Media.Files++
			scan.Media.Bytes += f.Size
		}
		scan.Thumbs.Files = max(0, scan.Thumbs.Files-done.Thumbs.Files)
		scan.Thumbs.Bytes = max(0, scan.Thumbs.Bytes-done.Thumbs.Bytes)
	})
}

// Cleared empties an account's view without a scan.
func (x *Index) Cleared(platform, username string) {
	x.change(platform, username, username, func(scan *library.Scan) { *scan = library.Scan{} })
}

// Renamed moves an account's view without a scan; its folder and its posts already have the new name.
func (x *Index) Renamed(platform, from, to string) {
	x.change(platform, from, to, func(*library.Scan) {})
}

func (x *Index) change(platform, from, to string, edit func(*library.Scan)) {
	if err := x.tryChange(platform, from, to, edit); err != nil {
		slog.Warn("Failed to update the gallery", "platform", platform, "user", to, "error", err)
	}
}

func (x *Index) tryChange(platform, from, to string, edit func(*library.Scan)) error {
	x.publishing.Lock()
	s := x.get(platform, from)
	sameKey := keyOf(platform, from) == keyOf(platform, to)
	// A refresh during a rename finds the old folder already gone and leaves a view without files.
	if s == nil || s.unscanned || from != to && len(s.files) == 0 {
		x.publishing.Unlock()
		err := x.Invalidate(platform, to)
		if s != nil && !sameKey {
			err = errors.Join(err, x.Invalidate(platform, from))
		}
		return err
	}
	defer x.volumeChanged()
	defer x.publishing.Unlock()
	t, err := library.Open(platform, configured(platform, to), "")
	if err != nil {
		return err
	}
	scan := s.scan()
	edit(&scan)
	ticket := x.tickets.Add(1)
	err = x.publishLocked(ticket, t, &scan)
	if sameKey {
		return err
	}
	old, oerr := library.Open(platform, from, "")
	if oerr != nil {
		return errors.Join(err, oerr)
	}
	return errors.Join(err, x.publishLocked(ticket, old, nil))
}

// QuarantineCleared shows an empty quarantine folder at once.
func (x *Index) QuarantineCleared() {
	x.mu.Lock()
	x.volume.Quarantine = library.Usage{}
	x.mu.Unlock()
	x.volumeChanged()
}

// volumeChanged lets Run measure the disk, because the walk through the quarantine folder can be slow.
func (x *Index) volumeChanged() {
	select {
	case x.volumeDue <- struct{}{}:
	default:
	}
}

func (x *Index) measureVolume(ctx context.Context) {
	if library.CheckDisk() != nil {
		return
	}
	quarantine, err := library.QuarantineUsage(ctx)
	if err != nil && ctx.Err() == nil {
		slog.Warn("Failed to measure the quarantine folder", "error", err)
	}
	if err != nil {
		return
	}
	v := Volume{FreeBytes: library.FreeBytes(), Quarantine: quarantine}
	x.mu.Lock()
	defer x.mu.Unlock()
	x.volume = v
}

// configured returns the spelling from the settings, because posts are stored under it.
func configured(platform, username string) string {
	for _, acc := range config.GetConfig().Accounts {
		if keyOf(acc.Platform, acc.Username) == keyOf(platform, username) {
			return acc.Username
		}
	}
	return username
}

func (x *Index) rescan(ctx context.Context, platform, username string) error {
	t, err := library.Open(platform, configured(platform, username), config.GetConfig().ThumbnailsDir)
	if err != nil {
		return err
	}
	ticket := x.tickets.Add(1)
	scan, err := x.scan(ctx, t)
	missing := errors.Is(err, fs.ErrNotExist)
	if err != nil && !missing {
		return err
	}
	// Checked after the scan, because the disk may vanish during it.
	if err := library.CheckDisk(); err != nil {
		return err
	}
	x.publishing.Lock()
	defer x.publishing.Unlock()
	if missing {
		return x.publishLocked(ticket, t, nil)
	}
	return x.publishLocked(ticket, t, &scan)
}

// publishLocked replaces an account's view and its saved scan, and a failed save still shows the new view. A nil scan means no folder.
func (x *Index) publishLocked(ticket uint64, t library.Target, scan *library.Scan) error {
	ctx, key := context.Background(), keyOf(t.Platform, t.Username)
	if ticket < x.published[key] {
		return nil
	}
	known := library.Scan{}
	if scan != nil {
		known = *scan
	}
	s, err := x.build(t, known)
	if err != nil {
		return err
	}
	if scan == nil {
		err = x.posts.DeleteMediaScan(ctx, t.Platform, t.Username)
	} else {
		err = x.saveScan(ctx, t, known)
	}
	x.mu.Lock()
	defer x.mu.Unlock()
	x.published[key] = ticket
	if scan == nil && len(s.posts) == 0 {
		delete(x.snaps, key)
	} else {
		x.snaps[key] = s
	}
	return err
}

func (x *Index) saveScan(ctx context.Context, t library.Target, scan library.Scan) error {
	data, err := json.Marshal(scan)
	if err != nil {
		return err
	}
	return x.posts.SaveMediaScan(ctx, store.MediaScan{Platform: t.Platform, Username: t.Username, Data: string(data)})
}
