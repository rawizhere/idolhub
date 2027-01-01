package scraper

import (
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"math"
	"os/exec"
	"strconv"
	"strings"
)

type videoInfo struct {
	Codec string
	// Encoder is the tag that ffmpeg leaves in the files it encodes.
	Encoder       string
	Width, Height int
	FPS           float64
	Bitrate       float64
	Duration      float64
	Audio         bool
	AudioDuration float64
}

func probeVideo(ctx context.Context, path string) (videoInfo, error) {
	out, err := exec.CommandContext(ctx, "ffprobe", "-v", "error", "-show_streams", "-show_format", "-of", "json", path).Output()
	if err != nil {
		return videoInfo{}, fmt.Errorf("ffprobe failed: %w", err)
	}
	return parseProbe(out)
}

func parseProbe(raw []byte) (videoInfo, error) {
	var p struct {
		Streams []struct {
			Type        string            `json:"codec_type"`
			Codec       string            `json:"codec_name"`
			Width       int               `json:"width"`
			Height      int               `json:"height"`
			FPS         string            `json:"avg_frame_rate"`
			Bitrate     string            `json:"bit_rate"`
			Duration    string            `json:"duration"`
			Tags        map[string]string `json:"tags"`
			Disposition struct {
				Cover int `json:"attached_pic"`
			} `json:"disposition"`
		} `json:"streams"`
		Format struct {
			Duration string `json:"duration"`
			Bitrate  string `json:"bit_rate"`
		} `json:"format"`
	}
	if err := json.Unmarshal(raw, &p); err != nil {
		return videoInfo{}, fmt.Errorf("read the ffprobe output: %w", err)
	}
	var v videoInfo
	for _, s := range p.Streams {
		switch {
		case s.Type == "audio":
			v.Audio = true
			v.AudioDuration = max(v.AudioDuration, cmp.Or(number(s.Duration), number(p.Format.Duration)))
		case s.Type == "video" && s.Disposition.Cover == 0 && v.Codec == "":
			v.Codec, v.Encoder, v.Width, v.Height = s.Codec, s.Tags["encoder"], s.Width, s.Height
			num, den, _ := strings.Cut(s.FPS, "/")
			if d := number(den); d > 0 {
				v.FPS = number(num) / d
			}
			v.Bitrate = cmp.Or(number(s.Bitrate), number(p.Format.Bitrate))
			v.Duration = cmp.Or(number(s.Duration), number(p.Format.Duration))
		}
	}
	if v.Codec == "" || v.Width <= 0 || v.Height <= 0 || v.Duration <= 0 {
		return v, errors.New("the file has no playable video")
	}
	return v, nil
}

func number(s string) float64 {
	f, _ := strconv.ParseFloat(s, 64)
	return f
}

func videoMismatch(old, candidate videoInfo) string {
	shape := func(v videoInfo) float64 {
		return float64(min(v.Width, v.Height)) / float64(max(v.Width, v.Height))
	}
	switch {
	case old.Audio && !candidate.Audio:
		return "it has no sound"
	case math.Abs(old.Duration-candidate.Duration) > 0.5:
		return fmt.Sprintf("it lasts %.1f s instead of %.1f s", candidate.Duration, old.Duration)
	case old.AudioDuration-candidate.AudioDuration > 0.5:
		return fmt.Sprintf("its sound lasts %.1f s instead of %.1f s", candidate.AudioDuration, old.AudioDuration)
	case math.Abs(shape(old)-shape(candidate)) > 0.02:
		return "it has another aspect ratio"
	}
	return ""
}

func betterVideo(old, candidate videoInfo) bool {
	if candidate.FPS < old.FPS*0.95 || h264Bitrate(candidate) < h264Bitrate(old)*minBitrateShare {
		return false
	}
	before, after := float64(old.Width*old.Height), float64(candidate.Width*candidate.Height)
	if after > before*1.02 {
		return true
	}
	if after < before*0.98 {
		return false
	}
	// Our own H.264 copy has a high bitrate but is made from a version that TikTok compressed harder than the original.
	if reencoded(old) != reencoded(candidate) {
		return reencoded(old)
	}
	return h264Bitrate(candidate) > h264Bitrate(old)*1.1
}

func reencoded(v videoInfo) bool { return strings.Contains(v.Encoder, "libx264") }

const (
	hevcBitrateGain = 1.5
	// minBitrateShare: real originals had at least 0.48 of the bitrate of our re-encoded copies.
	minBitrateShare = 0.25
	// minSimilarity: copies of one video scored 0.70 and more, different videos of one account 0.29 and less.
	minSimilarity = 0.5
)

// compareContent decodes both files to the end and returns the average SSIM of their frames, two per second.
func compareContent(ctx context.Context, old, candidate string) (float64, error) {
	const frames = "fps=2,scale=240:240,format=gray"
	out, err := exec.CommandContext(ctx, "ffmpeg", "-nostdin", "-v", "error", "-xerror", "-i", old, "-i", candidate,
		"-filter_complex", "[0:v:0]"+frames+"[a];[1:v:0]"+frames+"[b];[a][b]ssim=stats_file=-:shortest=1[v]",
		"-map", "[v]", "-map", "1:a?", "-f", "null", "-").Output()
	if err != nil {
		return 0, fmt.Errorf("decode the videos: %w", err)
	}
	sum, count := 0.0, 0
	for line := range strings.Lines(string(out)) {
		if _, score, ok := strings.Cut(line, "All:"); ok {
			score, _, _ = strings.Cut(score, " ")
			sum += number(score)
			count++
		}
	}
	if count == 0 {
		return 0, errors.New("the videos have no frames to compare")
	}
	return sum / float64(count), nil
}

func h264Bitrate(v videoInfo) float64 {
	if incompatibleCodec(v.Codec) {
		return v.Bitrate * hevcBitrateGain
	}
	return v.Bitrate
}
