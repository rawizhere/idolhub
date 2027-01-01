package scraper

import (
	"context"
	"fmt"
	"log/slog"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"time"

	"idolhub/internal/download"
	"idolhub/internal/library"
	"idolhub/internal/store"
)

const videoCodecMarker = ".video_codecs_v2"

// probeVideoStream returns the first video stream's codec and pixel format using ffprobe.
func probeVideoStream(ctx context.Context, srcPath string) (codec, pixFmt string, err error) {
	cmd := exec.CommandContext(ctx, "ffprobe",
		"-v", "error",
		"-select_streams", "v:0",
		"-show_entries", "stream=codec_name,pix_fmt",
		"-of", "default=noprint_wrappers=1",
		srcPath,
	)
	out, err := cmd.Output()
	if err != nil {
		return "", "", fmt.Errorf("ffprobe failed: %w", err)
	}
	for line := range strings.Lines(string(out)) {
		k, v, ok := strings.Cut(strings.TrimSpace(line), "=")
		if !ok {
			continue
		}
		switch k {
		case "codec_name":
			codec = strings.ToLower(strings.TrimSpace(v))
		case "pix_fmt":
			pixFmt = strings.ToLower(strings.TrimSpace(v))
		}
	}
	return codec, pixFmt, nil
}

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
		"-pix_fmt", "yuv420p",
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

	_ = t.RefreshThumbnail(name)
	return nil
}

// incompatibleCodec lists codecs that do not play on Windows/Firefox without extra codec packs.
func incompatibleCodec(codec string) bool {
	return codec == "hevc" || codec == "h265" || codec == "bytevc1"
}

// incompatiblePixFmt flags 10-bit or non-4:2:0 pixel formats that fail in browser H.264 decoders.
func incompatiblePixFmt(pixFmt string) bool {
	return pixFmt != "" && pixFmt != "yuv420p" && pixFmt != "yuvj420p"
}

func needsTranscoding(ctx context.Context, t library.Target, name string) (bool, error) {
	codec, pixFmt, err := probeVideoStream(ctx, t.Path(name))
	if err != nil {
		return false, err
	}
	return incompatibleCodec(codec) || incompatiblePixFmt(pixFmt), nil
}

func ensureVideoCodecs(ctx context.Context, t library.Target, names []string) {
	for _, name := range names {
		if ctx.Err() != nil {
			return
		}
		if !download.IsVideo(name) {
			continue
		}
		if bad, err := needsTranscoding(ctx, t, name); err != nil || !bad {
			continue
		}
		slog.Info("Transcoding video to H.264 for cross-browser playback", "user", t.Username, "platform", t.Platform, "file", name)
		if err := transcodeToH264(ctx, t, name); err != nil {
			slog.Warn("Failed to transcode video", "user", t.Username, "platform", t.Platform, "file", name, "error", err)
		}
	}
}

// MigrateVideoCodecs scans the library once and transcodes browser-incompatible videos to H.264 yuv420p.
// TikTok originals keep their codec.
func MigrateVideoCodecs(ctx context.Context, originals *store.OriginalStore, thumbsDir string, guard library.Guard) {
	marker := filepath.Join(library.Root, videoCodecMarker)
	if _, err := os.Stat(marker); err == nil {
		return
	}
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
	checked, probeFailed := 0, 0
	for _, p := range platforms {
		for _, t := range library.Accounts(p.Name, thumbsDir) {
			for _, name := range t.Names() {
				if !download.IsVideo(name) {
					continue
				}
				checked++
				bad, err := needsTranscoding(ctx, t, name)
				if ctx.Err() != nil {
					return
				}
				if err != nil {
					probeFailed++
					slog.Warn("Failed to probe video codec", "user", t.Username, "platform", t.Platform, "file", name, "error", err)
				}
				if bad {
					jobs = append(jobs, job{t, name})
				}
			}
		}
	}
	slog.Info("Video codec scan completed", "checked", checked, "to_transcode", len(jobs))

	failed := 0
	for i, j := range jobs {
		progress := fmt.Sprintf("%d/%d", i+1, len(jobs))
		keep := false
		err := guard(j.target.Platform, j.target.Username, func() error {
			if id, _, ok := library.VideoID(j.target.Platform, j.name); ok {
				known, err := originals.Get(ctx, id)
				keep = known.State == store.OriginalSaved || known.State == store.OriginalPending
				if err != nil || keep {
					return err
				}
			}
			ctx, cancel := context.WithTimeout(ctx, 10*time.Minute)
			defer cancel()
			return transcodeToH264(ctx, j.target, j.name)
		})
		if ctx.Err() != nil {
			return
		}
		if err != nil {
			failed++
			slog.Warn("Failed to transcode video", "user", j.target.Username, "platform", j.target.Platform, "file", j.name, "progress", progress, "error", err)
		} else if !keep {
			slog.Info("Transcoded video to H.264", "user", j.target.Username, "platform", j.target.Platform, "file", j.name, "progress", progress)
		}
	}
	if ctx.Err() == nil && probeFailed == 0 && failed == 0 && library.CheckDisk() == nil {
		if err := os.MkdirAll(library.Root, 0755); err == nil {
			_ = os.WriteFile(marker, []byte("2\n"), 0644)
		}
	}
}
