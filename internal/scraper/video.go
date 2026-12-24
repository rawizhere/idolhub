package scraper

import (
	"context"
	"fmt"
	"log/slog"
	"os"
	"os/exec"
	"strings"
	"time"

	"idolhub/internal/download"
	"idolhub/internal/library"
)

// probeVideoCodec returns the video codec name using ffprobe.
func probeVideoCodec(ctx context.Context, srcPath string) (string, error) {
	cmd := exec.CommandContext(ctx, "ffprobe",
		"-v", "error",
		"-select_streams", "v:0",
		"-show_entries", "stream=codec_name",
		"-of", "default=noprint_wrappers=1:nokey=1",
		srcPath,
	)
	out, err := cmd.Output()
	if err != nil {
		return "", fmt.Errorf("ffprobe failed: %w", err)
	}
	return strings.ToLower(strings.TrimSpace(string(out))), nil
}

// transcodeToH264 replaces a video of the target with an H.264 MP4 and refreshes its preview.
func transcodeToH264(ctx context.Context, t library.Target, name string) error {
	srcPath := t.Path(name)
	info, err := os.Stat(srcPath)
	if err != nil {
		return fmt.Errorf("stat src file: %w", err)
	}
	modTime := info.ModTime()

	tmpPath := srcPath + ".transcoding.tmp.mp4"
	_ = os.Remove(tmpPath)

	cmd := exec.CommandContext(ctx, "ffmpeg",
		"-y",
		"-i", srcPath,
		"-c:v", "libx264",
		"-preset", "fast",
		"-crf", "20",
		"-c:a", "copy",
		"-movflags", "+faststart",
		tmpPath,
	)

	if out, err := cmd.CombinedOutput(); err != nil {
		_ = os.Remove(tmpPath)
		return fmt.Errorf("ffmpeg transcoding failed: %w (output: %s)", err, strings.TrimSpace(string(out)))
	}

	if err := os.Rename(tmpPath, srcPath); err != nil {
		_ = os.Remove(tmpPath)
		return fmt.Errorf("replace original file with transcoded: %w", err)
	}

	_ = os.Chtimes(srcPath, modTime, modTime)

	t.RefreshThumbnail(name)
	return nil
}

// incompatibleCodec lists the codecs that do not play on Windows/Firefox without extra codec packs.
func incompatibleCodec(codec string) bool {
	return codec == "hevc" || codec == "h265" || codec == "bytevc1"
}

// needsTranscoding probes a video of the target; only finished files are ever listed by the library.
func needsTranscoding(ctx context.Context, t library.Target, name string) (bool, error) {
	codec, err := probeVideoCodec(ctx, t.Path(name))
	return incompatibleCodec(codec), err
}

// ensureVideoCodecs transcodes the target's HEVC/ByteVC1 videos to H.264.
func ensureVideoCodecs(ctx context.Context, t library.Target) {
	for _, f := range t.Files() {
		if !download.IsVideo(f.Name) {
			continue
		}
		if bad, err := needsTranscoding(ctx, t, f.Name); err != nil || !bad {
			continue
		}
		slog.Info("Transcoding video to H.264 for cross-browser playback", "user", t.Username, "platform", t.Platform, "file", f.Name)
		if err := transcodeToH264(ctx, t, f.Name); err != nil {
			slog.Warn("Failed to transcode video", "user", t.Username, "platform", t.Platform, "file", f.Name, "error", err)
		}
	}
}

// MigrateVideoCodecs scans the library and transcodes videos that some browsers cannot play to H.264, one file per guard call.
func MigrateVideoCodecs(ctx context.Context, thumbsDir string, guard library.Guard) {
	for _, tool := range []string{"ffmpeg", "ffprobe"} {
		if _, err := exec.LookPath(tool); err != nil {
			slog.Warn("Skipping video codec migration, tool not found in PATH", "tool", tool)
			return
		}
	}
	type job struct {
		target library.Target
		name   string
	}
	var jobs []job
	checked := 0
	for _, p := range platforms {
		for _, t := range library.Accounts(p.Name, thumbsDir) {
			for _, f := range t.Files() {
				if !download.IsVideo(f.Name) {
					continue
				}
				checked++
				bad, err := needsTranscoding(ctx, t, f.Name)
				if ctx.Err() != nil {
					return
				}
				if err != nil {
					slog.Warn("Failed to probe video codec", "user", t.Username, "platform", t.Platform, "file", f.Name, "error", err)
				}
				if bad {
					jobs = append(jobs, job{t, f.Name})
				}
			}
		}
	}
	slog.Info("Video codec scan completed", "checked", checked, "to_transcode", len(jobs))

	for i, j := range jobs {
		progress := fmt.Sprintf("%d/%d", i+1, len(jobs))
		err := guard(j.target.Platform, j.target.Username, func() error {
			ctx, cancel := context.WithTimeout(ctx, 10*time.Minute)
			defer cancel()
			return transcodeToH264(ctx, j.target, j.name)
		})
		if ctx.Err() != nil {
			return
		}
		if err != nil {
			slog.Warn("Failed to transcode video", "user", j.target.Username, "platform", j.target.Platform, "file", j.name, "progress", progress, "error", err)
		} else {
			slog.Info("Transcoded video to H.264", "user", j.target.Username, "platform", j.target.Platform, "file", j.name, "progress", progress)
		}
	}
}
