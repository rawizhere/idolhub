package scraper

import (
	"slices"
	"testing"
	"time"
)

func TestYouTubeShortsURL(t *testing.T) {
	cases := map[string]string{
		"RESCENE_official":               "https://www.youtube.com/@RESCENE_official/shorts",
		"@dayeon_you":                    "https://www.youtube.com/@dayeon_you/shorts",
		"https://www.youtube.com/@x.y-z": "https://www.youtube.com/@x.y-z/shorts",
		"UCaHwGJXFb28TekZMf7iFg5Q":       "https://www.youtube.com/channel/UCaHwGJXFb28TekZMf7iFg5Q/shorts",
		"https://www.youtube.com/channel/UCabcd1234abcd1234abcd": "https://www.youtube.com/channel/UCabcd1234abcd1234abcd/shorts",
	}
	for in, want := range cases {
		if got := youtubeShortsURL(in); got != want {
			t.Errorf("youtubeShortsURL(%q) = %s, want %s", in, got, want)
		}
	}
}

func TestYTDLPDateAfterUTCMinusOneDay(t *testing.T) {
	// 2026-03-02 01:00+09:00 is 2026-03-01 16:00 UTC -> UTC minus 1 day is 20260228.
	jst := time.FixedZone("JST", 9*3600)
	cutoff := time.Date(2026, 3, 2, 1, 0, 0, 0, jst)
	if got := ytdlpDateAfter(cutoff); got != "20260228" {
		t.Errorf("ytdlpDateAfter(%v) = %s, want 20260228", cutoff, got)
	}
}

func TestNewVideoFilesOnlyReturnsNewlyAddedVideos(t *testing.T) {
	before := map[string]bool{
		"2026-01-01_00-00-00_old.mp4": true,
	}
	after := []string{
		"2026-01-01_00-00-00_old.mp4",
		"2026-01-02_00-00-00_new.mp4",
		"2026-01-02_00-00-00_pic.jpg",
		"2026-01-02_00-00-01_new2.webm",
	}
	got := newVideoFiles(before, after)
	want := []string{"2026-01-02_00-00-00_new.mp4", "2026-01-02_00-00-01_new2.webm"}
	if !slices.Equal(got, want) {
		t.Errorf("newVideoFiles = %v, want %v", got, want)
	}
}

func TestYTDLPErrorsAllGone(t *testing.T) {
	if !ytdlpErrorsAllGone("ERROR: [youtube] abc: Video unavailable\nERROR: [youtube] def: Private video\n") {
		t.Error("expected gone-only errors to return true")
	}
	if ytdlpErrorsAllGone("ERROR: [youtube] abc: Video unavailable\nERROR: [youtube] def: HTTP Error 429: Too Many Requests\n") {
		t.Error("expected mixed gone + retryable errors to return false")
	}
	if ytdlpErrorsAllGone("some warning without ERROR prefix\n") {
		t.Error("expected no ERROR lines to return false")
	}
}

func TestIncompatibleVideoStream(t *testing.T) {
	if !incompatiblePixFmt("yuv420p10le") {
		t.Error("10-bit yuv420p10le must be flagged for transcoding")
	}
	if incompatiblePixFmt("yuv420p") || incompatiblePixFmt("yuvj420p") {
		t.Error("8-bit yuv420p/yuvj420p should be accepted")
	}
	if !incompatibleCodec("hevc") || incompatibleCodec("h264") {
		t.Error("hevc must be flagged and h264 accepted")
	}
}
