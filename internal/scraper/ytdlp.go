package scraper

import (
	"bytes"
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"time"

	"idolhub/internal/download"
	"idolhub/internal/library"
	"idolhub/internal/store"

	ytdlp "github.com/lrstanley/go-ytdlp"
)

// ytMu serializes yt-dlp self-updates (write lock) against concurrent scrapes (read lock) and guards ytExecutable.
var (
	ytMu         sync.RWMutex
	ytExecutable string
)

// EnsureYTDLP resolves the yt-dlp binary, falling back to go-ytdlp install if missing from PATH.
func EnsureYTDLP(ctx context.Context) {
	if path, err := exec.LookPath("yt-dlp"); err == nil {
		ytMu.Lock()
		ytExecutable = path
		ytMu.Unlock()
		slog.Info("yt-dlp binary resolved from PATH", "path", path)
		return
	}
	slog.Info("yt-dlp not found in PATH, attempting auto-install...")
	resolved, err := ytdlp.Install(ctx, &ytdlp.InstallOptions{AllowVersionMismatch: true})
	if err != nil {
		slog.Warn("yt-dlp not found and auto-install failed; video sources will fail until yt-dlp is installed", "error", err)
		return
	}
	ytMu.Lock()
	ytExecutable = resolved.Executable
	ytMu.Unlock()
	slog.Info("yt-dlp binary auto-installed successfully", "path", resolved.Executable)
}

// StartYTDLPUpdateLoop self-updates yt-dlp at startup and then once per day via `--update-to nightly`.
func StartYTDLPUpdateLoop(ctx context.Context) {
	go func() {
		if ctx.Err() != nil {
			return
		}
		ticker := time.NewTicker(24 * time.Hour)
		defer ticker.Stop()
		updateYTDLP(ctx)
		for {
			select {
			case <-ctx.Done():
				return
			case <-ticker.C:
				updateYTDLP(ctx)
			}
		}
	}()
}

func updateYTDLP(parent context.Context) {
	if parent.Err() != nil {
		return
	}
	ytMu.Lock()
	defer ytMu.Unlock()
	if ytExecutable == "" {
		return
	}
	ctx, cancel := context.WithTimeout(parent, 5*time.Minute)
	defer cancel()
	cmd := exec.CommandContext(ctx, ytExecutable, "--update-to", "nightly")
	out, err := cmd.CombinedOutput()
	if err != nil {
		slog.Warn("yt-dlp self-update failed", "error", err, "output", strings.TrimSpace(string(out)))
		return
	}
	slog.Info("yt-dlp self-update done", "output", strings.TrimSpace(string(out)))
}

// ytdlpOutput names videos <UTC date>_<id> from TikTok's reported timestamp. The date drifts between requests, so
// NormalizeTikTokNames rewrites every download to the canonical id-derived date after the run; the gallery reads dates
// from this prefix layout.
const ytdlpOutput = "%(timestamp>%Y-%m-%d_%H-%M-%S,upload_date>%Y-%m-%d_00-00-00)s_%(id)s.%(ext)s"

func scrapeYTDLP(ctx context.Context, t Target, opts Options) error {
	platform := t.Platform
	username := t.Username
	lastSync := opts.LastSync

	ytMu.RLock()
	hasBin := ytExecutable != ""
	ytMu.RUnlock()
	if !hasBin {
		return fmt.Errorf("yt-dlp is not available; install yt-dlp or restart the server")
	}

	slog.Info("yt-dlp scrape starting", "platform", platform, "user", username, "last_sync", lastSync)

	files, err := openFiles(t, opts)
	if err != nil {
		return err
	}
	if err := files.SyncArchive(opts.ForceFull); err != nil {
		return fmt.Errorf("update download archive: %w", err)
	}

	postLog := files.Path(ytdlpPostLog)
	if t.SaveText {
		if _, err := saveLoggedPosts(ctx, t, opts, files, postLog); err != nil {
			return err
		}
	}

	// YouTube: only the /shorts tab of the channel, H.264/AAC first for browser playback (gemfactory's shorts selector).
	// TikTok: only files that carry their own sound, because its separate audio format is the music track, not the sound of
	// the video. MatchFilters drops audio-only entries (photo-post soundtracks).
	targetURL := "https://www.tiktok.com/@" + username
	format := "best/bestvideo"
	if platform == "youtube" {
		targetURL = youtubeShortsURL(username)
		format = "bestvideo[vcodec^=avc1]+bestaudio[acodec^=mp4a]/bestvideo[ext=mp4]+bestaudio[ext=m4a]/bestvideo+bestaudio/best"
	}

	cmd := ytdlp.New().
		Format(format).
		MatchFilters("vcodec!=none").
		IgnoreErrors().
		SocketTimeout(15).
		ExtractorRetries("1").
		Paths(files.Dir()).
		Output(ytdlpOutput).
		DownloadArchive(files.ArchivePath())

	if platform == "tiktok" {
		cmd = cmd.FormatSort("res,vcodec:h264")
	}
	if platform == "youtube" {
		// mweb keeps DASH alive now that web is SABR'd; web_safari adds an HLS fallback (gemfactory's client set)
		cmd = cmd.ExtractorArgs("youtube:player_client=default,mweb,web_safari").
			AddHeaders("Accept-Language:en-US,en;q=0.9").
			ConcurrentFragments(4)
		if potURL := os.Getenv("BGUTIL_POT_URL"); potURL != "" {
			cmd = cmd.ExtractorArgs("youtubepot-bgutilhttp:base_url=" + potURL)
			slog.Info("yt-dlp using bgutil POT provider", "platform", platform, "user", username)
		}
	}

	if !lastSync.IsZero() {
		cmd = cmd.PlaylistItems(ytdlpRecentItems(time.Since(lastSync)))
	} else if opts.MaxPosts > 0 {
		cmd = cmd.PlaylistItems(fmt.Sprintf(":%d", opts.MaxPosts))
	}
	if cutoff := opts.cutoff(); !cutoff.IsZero() {
		cmd = cmd.DateAfter(ytdlpDateAfter(cutoff))
	}

	if cookies := opts.Session.Cookies; cookies != "" {
		cookiePath, err := writeCookieFile(cookies)
		if err != nil {
			slog.Warn("failed to write yt-dlp cookie file, continuing without cookies", "platform", platform, "user", username, "error", err)
		} else {
			defer func() { _ = os.Remove(cookiePath) }()
			cmd = cmd.Cookies(cookiePath)
			slog.Info("yt-dlp using cookies", "platform", platform, "user", username)
			opts.OnProgress(20)
		}
	}

	// A TikTok sync only lists the new videos first: their originals come from tikwm, and yt-dlp downloads the rest.
	listing := cmd
	if t.SaveText {
		// yt-dlp resolves this name inside Paths
		listing = listing.Clone().PrintToFile("video:%(.{id,title,description,upload_date})j", ytdlpPostLog)
	}
	urls := []string{targetURL}
	var listed, result *ytdlp.Result
	var listErr, runErr error
	if platform == "tiktok" {
		listed, listErr = runYTDLP(ctx, listing.Clone().Simulate().Print("video:%(id)s"), targetURL)
		urls = nil
		if listed != nil {
			opts.OnProgress(30)
			ids := listedVideos(listed.Stdout)
			for _, id := range saveTikTokOriginals(ctx, files, opts.Originals, ids, func(done int) { opts.OnProgress(30 + 50*done/len(ids)) }) {
				urls = append(urls, tiktokVideoURL(username, id))
			}
		}
	} else {
		cmd = listing
	}

	// Snapshot existing filenames before yt-dlp downloads so only its videos are probed; originals keep their codec.
	before := make(map[string]bool)
	for _, name := range files.Names() {
		before[name] = true
	}
	if len(urls) > 0 && ctx.Err() == nil {
		result, runErr = runYTDLP(ctx, cmd.PrintJSON().ProgressFunc(3*time.Second, func(u ytdlp.ProgressUpdate) {
			slog.Info("Downloading video stream", "platform", platform, "user", username, "filename", filepath.Base(u.Filename), "percent", u.PercentString(), "status", u.Status)
		}), urls...)
	}

	// Always process downloaded files, archive, metadata, thumbnails, and codecs even on partial failure.
	if platform == "tiktok" {
		if n := NormalizeTikTokNames(files); n > 0 {
			slog.Info("Normalized TikTok file names after sync", "platform", platform, "user", username, "renamed", n)
		}
	}
	if err := files.SyncArchive(false); err != nil {
		slog.Warn("Failed to update the download archive", "platform", platform, "user", username, "error", err)
	}

	// The archive already skips the finished videos next time, so their posts are saved even when the sync was cancelled.
	var saveErr error
	if t.SaveText {
		saved, err := saveLoggedPosts(context.WithoutCancel(ctx), t, opts, files, postLog)
		saveErr = err
		slog.Info("Saved video posts metadata", "platform", platform, "user", username, "count", saved)
	}

	files.EnsureVideoThumbnails()

	if ctx.Err() == nil {
		ensureVideoCodecs(ctx, files, newVideoFiles(before, files.Names()))
	}

	if err := ctx.Err(); err != nil {
		return err
	}
	if err := cmp.Or(ytdlpError(t, listed, listErr), ytdlpError(t, result, runErr)); err != nil {
		return err
	}
	if saveErr != nil {
		return saveErr
	}

	slog.Info("yt-dlp video scraping completed successfully", "platform", platform, "user", username)
	opts.OnProgress(90)
	return nil
}

func runYTDLP(ctx context.Context, cmd *ytdlp.Command, urls ...string) (*ytdlp.Result, error) {
	ytMu.RLock()
	defer ytMu.RUnlock()
	// go-ytdlp would prefer a copy in the user cache over the one that EnsureYTDLP found
	return cmd.SetExecutable(ytExecutable).Run(ctx, urls...)
}

// ytdlpError logs why a run failed. It returns nil when yt-dlp only stopped early or skipped unavailable videos.
func ytdlpError(t Target, result *ytdlp.Result, runErr error) error {
	log := slog.With("platform", t.Platform, "user", t.Username)
	switch {
	case runErr == nil:
		return nil
	case result == nil:
		reason := ytdlpFailure(runErr.Error())
		log.Error("yt-dlp run failed", "reason", reason)
		return fmt.Errorf("yt-dlp run failed: %s", reason)
	case result.ExitCode == 101:
		log.Info("yt-dlp reached previously downloaded or older videos, stopped early")
		return nil
	case ytdlpErrorsAllGone(result.Stderr):
		log.Warn("yt-dlp skipped unavailable videos", "reason", ytdlpFailure(result.Stderr))
		return nil
	}
	reason := ytdlpFailure(result.Stderr)
	log.Error("yt-dlp run failed", "code", result.ExitCode, "reason", reason)
	return fmt.Errorf("yt-dlp exited with code %d: %s", result.ExitCode, reason)
}

// listedVideos reads the TikTok video ids that a listing run printed, one per line.
func listedVideos(stdout string) []string {
	var ids []string
	for line := range strings.Lines(stdout) {
		id := strings.TrimSpace(line)
		if got, _, ok := library.VideoID("tiktok", id+".mp4"); ok && got == id && !slices.Contains(ids, id) {
			ids = append(ids, id)
		}
	}
	return ids
}

// shortcut: more new videos than this between two syncs need a full sync, raise it when an account posts that much
func ytdlpRecentItems(sinceLastSync time.Duration) string {
	if sinceLastSync > 3*24*time.Hour {
		return ":500"
	}
	return ":50"
}

// ytdlpPostLog is where yt-dlp writes the text of each video before it downloads the file, so a crash cannot lose it.
const ytdlpPostLog = ".posts.jsonl"

func saveLoggedPosts(ctx context.Context, t Target, opts Options, files library.Target, path string) (int, error) {
	raw, err := os.ReadFile(path)
	if errors.Is(err, os.ErrNotExist) {
		return 0, nil
	}
	if err != nil {
		return 0, fmt.Errorf("read the yt-dlp post log: %w", err)
	}
	var infos []*ytdlp.ExtractedInfo
	for line := range bytes.Lines(raw) {
		var info ytdlp.ExtractedInfo
		if err := json.Unmarshal(line, &info); err != nil {
			slog.Warn("Skipping an unreadable line of the yt-dlp post log", "platform", t.Platform, "user", t.Username)
			continue
		}
		infos = append(infos, &info)
	}
	saved := 0
	for _, p := range collectYTDLPPosts(infos, videoFiles(files)) {
		if err := opts.savePost(ctx, t, p); err != nil {
			return saved, fmt.Errorf("yt-dlp: a post failed to save, it will be retried: %w", err)
		}
		saved++
	}
	if err := os.Remove(path); err != nil {
		return saved, fmt.Errorf("remove the yt-dlp post log: %w", err)
	}
	return saved, nil
}

// ytdlpDateAfter formats cutoff as UTC minus 1 day to avoid timezone edge misses; the archive deduplicates overlap.
func ytdlpDateAfter(cutoff time.Time) string {
	return cutoff.UTC().AddDate(0, 0, -1).Format("20060102")
}

// newVideoFiles returns video filenames in after that were not present in before.
func newVideoFiles(before map[string]bool, after []string) []string {
	var out []string
	for _, name := range after {
		if !before[name] && download.IsVideo(name) {
			out = append(out, name)
		}
	}
	return out
}

// ytdlpErrorsAllGone reports whether every ERROR line in stderr is a permanently unavailable/deleted video.
func ytdlpErrorsAllGone(stderr string) bool {
	goneMarkers := []string{
		"video unavailable",
		"private video",
		"this video has been removed",
		"this video is no longer available",
		"status code 404",
		"status code 410",
		"http error 404",
		"http error 410",
	}
	errCount := 0
	for line := range strings.Lines(stderr) {
		line = strings.TrimSpace(line)
		if !strings.HasPrefix(line, "ERROR:") {
			continue
		}
		errCount++
		lower := strings.ToLower(line)
		matched := false
		for _, m := range goneMarkers {
			if strings.Contains(lower, m) {
				matched = true
				break
			}
		}
		if !matched {
			return false
		}
	}
	return errCount > 0
}

// youtubeShortsURL points yt-dlp at the channel's shorts tab only. Accepts @handles and /channel/UC… links; a bare
// handle becomes a handle URL.
func youtubeShortsURL(username string) string {
	u := strings.TrimSpace(username)
	if i := strings.Index(u, "youtube.com/"); i >= 0 {
		u = u[i+len("youtube.com/"):]
		if rest, ok := strings.CutPrefix(u, "channel/"); ok {
			return "https://www.youtube.com/channel/" + strings.Trim(rest, "/") + "/shorts"
		}
	}
	u = strings.Trim(strings.Trim(u, "/"), "@")
	// a raw channel id is not a handle; @UC… does not resolve
	if len(u) == 24 && strings.HasPrefix(u, "UC") {
		return "https://www.youtube.com/channel/" + u + "/shorts"
	}
	return "https://www.youtube.com/@" + u + "/shorts"
}

func videoFiles(t library.Target) map[string]string {
	out := map[string]string{}
	for _, name := range t.Names() {
		id, ext, ok := library.VideoID(t.Platform, name)
		if !ok {
			continue
		}
		if _, taken := out[id]; !taken || t.Platform == "tiktok" && name == ttCanonicalName(id, ext) {
			out[id] = name
		}
	}
	return out
}

func collectYTDLPPosts(infos []*ytdlp.ExtractedInfo, files map[string]string) []store.Post {
	var posts []store.Post
	for _, info := range infos {
		videos := info.Entries
		if videos == nil {
			videos = []*ytdlp.ExtractedInfo{info}
		}
		for _, v := range videos {
			if v == nil || v.ID == "" {
				continue
			}
			var postedAt time.Time
			if v.UploadDate != nil && len(*v.UploadDate) == 8 {
				if t, err := time.Parse("20060102", *v.UploadDate); err == nil {
					postedAt = t
				}
			}
			title := ""
			if v.Title != nil {
				title = *v.Title
			}
			description := ""
			if v.Description != nil {
				description = *v.Description
			}
			text := description
			if title != "" && description != "" && title != description {
				text = title + "\n\n" + description
			} else if title != "" {
				text = title
			}
			posts = append(posts, store.Post{
				ExternalID: v.ID,
				PostedAt:   postedAt,
				Text:       text,
				Media:      []store.PostMedia{{URL: v.ID, Kind: "video", File: files[v.ID]}},
			})
		}
	}
	return posts
}

// writeCookieFile writes raw Netscape cookies (Cookie-Editor export format) to a temp file for yt-dlp.
func writeCookieFile(raw string) (string, error) {
	f, err := os.CreateTemp("", "ytdlp-cookies-*.txt")
	if err != nil {
		return "", err
	}
	defer func() { _ = f.Close() }()
	if _, err := f.WriteString(raw); err != nil {
		_ = os.Remove(f.Name())
		return "", err
	}
	return f.Name(), nil
}

// ytdlpFailure picks the ERROR lines out of yt-dlp's stderr, or else its last plain line, capped in length. Progress
// lines are never returned: they embed the info dict, request headers and cookies included.
func ytdlpFailure(stderr string) string {
	var errs []string
	last := ""
	for line := range strings.Lines(stderr) {
		line = strings.TrimSpace(line)
		if line == "" || strings.HasPrefix(line, "progress:") {
			continue
		}
		last = line
		if strings.HasPrefix(line, "ERROR:") && !slices.Contains(errs, line) {
			errs = append(errs, line)
		}
	}
	reason := strings.Join(errs, "; ")
	if reason == "" {
		reason = last
	}
	if r := []rune(reason); len(r) > 500 {
		reason = string(r[:500]) + "…"
	}
	return reason
}
