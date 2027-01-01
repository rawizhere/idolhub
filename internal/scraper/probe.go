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
		case s.Type == "video" && s.Disposition.Cover == 0 && v.Codec == "":
			v.Codec, v.Encoder, v.Width, v.Height = s.Codec, s.Tags["encoder"], s.Width, s.Height
			num, den, _ := strings.Cut(s.FPS, "/")
			if d := number(den); d > 0 {
				v.FPS = number(num) / d
			}
			v.Bitrate = cmp.Or(number(s.Bitrate), number(p.Format.Bitrate))
		}
	}
	v.Duration = number(p.Format.Duration)
	if v.Codec == "" || v.Width <= 0 || v.Height <= 0 || v.Duration <= 0 {
		return v, errors.New("the file has no playable video")
	}
	return v, nil
}

func number(s string) float64 {
	f, _ := strconv.ParseFloat(s, 64)
	return f
}

// sameVideo returns why the candidate cannot stand in for the old file, or an empty string.
func sameVideo(old, candidate videoInfo) string {
	shape := func(v videoInfo) float64 {
		return float64(min(v.Width, v.Height)) / float64(max(v.Width, v.Height))
	}
	switch {
	case old.Audio && !candidate.Audio:
		return "it has no sound"
	case math.Abs(old.Duration-candidate.Duration) > 0.5:
		return fmt.Sprintf("it lasts %.1f s instead of %.1f s", candidate.Duration, old.Duration)
	case math.Abs(shape(old)-shape(candidate)) > 0.02:
		return "it has another aspect ratio"
	}
	return ""
}

// betterVideo reports whether the candidate clearly has more picture quality than the old file of the same video.
func betterVideo(old, candidate videoInfo) bool {
	if candidate.FPS < old.FPS*0.95 {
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
	return weightedBitrate(candidate) > weightedBitrate(old)*1.1
}

func reencoded(v videoInfo) bool { return strings.Contains(v.Encoder, "libx264") }

// weightedBitrate makes codecs comparable: HEVC needs about two thirds of the H.264 bitrate.
func weightedBitrate(v videoInfo) float64 {
	if incompatibleCodec(v.Codec) {
		return v.Bitrate * 1.5
	}
	return v.Bitrate
}
