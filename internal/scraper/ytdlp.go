package scraper

import (
	"context"
	"fmt"
	"log/slog"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"time"

	"idolhub/internal/library"
	"idolhub/internal/store"

	ytdlp "github.com/lrstanley/go-ytdlp"
)

// ytExecutable is the resolved yt-dlp binary; empty until EnsureYTDLP finds or installs one.
var ytExecutable string

// EnsureYTDLP resolves the yt-dlp binary, falling back to go-ytdlp install if missing from PATH.
func EnsureYTDLP(ctx context.Context) {
	if path, err := exec.LookPath("yt-dlp"); err == nil {
		ytExecutable = path
		slog.Info("yt-dlp binary resolved from PATH", "path", ytExecutable)
		return
	}
	slog.Info("yt-dlp not found in PATH, attempting auto-install...")
	resolved, err := ytdlp.Install(ctx, &ytdlp.InstallOptions{AllowVersionMismatch: true})
	if err != nil {
		slog.Warn("yt-dlp not found and auto-install failed; video sources will fail until yt-dlp is installed", "error", err)
		return
	}
	ytExecutable = resolved.Executable
	slog.Info("yt-dlp binary auto-installed successfully", "path", ytExecutable)
}

// StartYTDLPUpdateLoop self-updates yt-dlp at startup and then once per day via `--update-to nightly`.
func StartYTDLPUpdateLoop(ctx context.Context) {
	go func() {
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

// scrapeYTDLP downloads TikTok videos and YouTube shorts via yt-dlp. Optional Netscape cookies from config are written to a temp file and cleaned up after.
func scrapeYTDLP(ctx context.Context, t Target, opts Options) error {
	platform := t.Platform
	username := t.Username
	lastSync := opts.LastSync
	if ytExecutable == "" {
		return fmt.Errorf("yt-dlp is not available; install yt-dlp or restart the server")
	}

	slog.Info("yt-dlp scrape starting", "platform", platform, "user", username, "last_sync", lastSync)

	files, err := openFiles(t, opts)
	if err != nil {
		return err
	}
	// a full sync rebuilds the archive from the disk, so deleted videos and downloads that failed are fetched again
	if err := files.SyncArchive(opts.ForceFull); err != nil {
		return fmt.Errorf("update download archive: %w", err)
	}

	// YouTube: only the /shorts tab of the channel, H.264/AAC first for browser playback (gemfactory's shorts selector).
	// TikTok: the profile, same H.264 preference. MatchFilters drops audio-only entries (photo-post soundtracks).
	targetURL := "https://www.tiktok.com/@" + username
	format := "bestvideo[vcodec^=avc]+bestaudio[ext=m4a]/bestvideo[vcodec^=avc]+bestaudio/best[vcodec^=avc]/bestvideo+bestaudio/best"
	if platform == "youtube" {
		targetURL = youtubeShortsURL(username)
		format = "bestvideo[vcodec^=avc1]+bestaudio[acodec^=mp4a]/bestvideo[ext=mp4]+bestaudio[ext=m4a]/bestvideo+bestaudio/best"
	}

	cmd := ytdlp.New().
		Format(format).
		MatchFilters("vcodec!=none").
		IgnoreErrors().
		PrintJSON().
		SocketTimeout(15).
		ExtractorRetries("1").
		Paths(files.Dir()).
		Output(ytdlpOutput).
		// skip by id: reported timestamps drift between requests, so name-based skipping re-downloads the whole
		// archive on a force sync
		DownloadArchive(files.ArchivePath()).
		ProgressFunc(3*time.Second, func(u ytdlp.ProgressUpdate) {
			slog.Info("Downloading video stream", "platform", platform, "user", username, "filename", filepath.Base(u.Filename), "percent", u.PercentString(), "status", u.Status)
		})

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
		cmd = cmd.BreakOnExisting().PlaylistItems(":50")
	} else if opts.MaxPosts > 0 {
		cmd = cmd.PlaylistItems(fmt.Sprintf(":%d", opts.MaxPosts))
	}
	if cutoff := opts.cutoff(); !cutoff.IsZero() {
		cmd = cmd.DateAfter(cutoff.Format("20060102"))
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

	result, err := cmd.Run(ctx, targetURL)
	if err != nil {
		if result != nil && result.ExitCode == 101 {
			slog.Info("yt-dlp reached previously downloaded or older videos, stopped early", "platform", platform, "user", username)
		} else {
			if result == nil {
				slog.Error("yt-dlp run failed", "platform", platform, "user", username, "error", err)
				return fmt.Errorf("yt-dlp run failed: %w", err)
			}
			// err and result.Stderr carry the whole yt-dlp output, progress lines with the session cookies included
			reason := ytdlpFailure(result.Stderr)
			slog.Error("yt-dlp run failed", "platform", platform, "user", username, "code", result.ExitCode, "reason", reason)
			return fmt.Errorf("yt-dlp exited with code %d: %s", result.ExitCode, reason)
		}
	}

	// before previews and post links are made, so they use the final names
	if platform == "tiktok" {
		if n := NormalizeTikTokNames(files); n > 0 {
			slog.Info("Normalized TikTok file names after sync", "platform", platform, "user", username, "renamed", n)
		}
	}
	if err := files.SyncArchive(false); err != nil {
		slog.Warn("Failed to update the download archive", "platform", platform, "user", username, "error", err)
	}

	if t.SaveText {
		infos, perr := result.GetExtractedInfo()
		if perr != nil {
			slog.Warn("failed to parse yt-dlp JSON output", "platform", platform, "user", username, "error", perr)
		} else if posts := collectYTDLPPosts(infos, videoFiles(files)); len(posts) > 0 {
			for _, p := range posts {
				if err := opts.savePost(ctx, t, p); err != nil {
					slog.Warn("Failed to save post to store", "platform", platform, "user", username, "external_id", p.ExternalID, "error", err)
				}
			}
			slog.Info("Saved video posts metadata", "platform", platform, "user", username, "count", len(posts))
		}
	}

	files.EnsureVideoThumbnails()

	// Ensure video codecs are browser-compatible (H.264)
	ensureVideoCodecs(ctx, files)

	slog.Info("yt-dlp video scraping completed successfully", "platform", platform, "user", username)
	opts.OnProgress(90)
	return nil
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

// videoFiles maps the video ids of a yt-dlp target to their files.
func videoFiles(t library.Target) map[string]string {
	out := map[string]string{}
	for _, f := range t.Files() {
		id, ext, ok := library.VideoID(t.Platform, f.Name)
		if !ok {
			continue
		}
		// a TikTok duplicate under a drifted date gives way to the canonical name
		if _, taken := out[id]; !taken || t.Platform == "tiktok" && f.Name == ttCanonicalName(id, ext) {
			out[id] = f.Name
		}
	}
	return out
}

// collectYTDLPPosts flattens yt-dlp playlist entries into store posts; files maps video ids to local files.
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
