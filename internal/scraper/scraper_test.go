package scraper

import (
	"encoding/json"
	"strconv"
	"strings"
	"testing"
	"time"

	ytdlp "github.com/lrstanley/go-ytdlp"
)

func TestSnowflakeToTime(t *testing.T) {
	const epoch int64 = 1288834974657
	ms := time.Date(2023, 1, 2, 15, 4, 5, 0, time.UTC).UnixMilli()
	id := ((ms - epoch) << 22) + 123
	got, err := snowflakeToTime(strconv.FormatInt(id, 10))
	if err != nil {
		t.Fatal(err)
	}
	if got.UnixMilli() != ms {
		t.Errorf("snowflakeToTime = %v, want ms %d", got, ms)
	}
	if _, err := snowflakeToTime("not-a-number"); err == nil {
		t.Error("expected error for non-numeric id")
	}
}

func TestCollectYTDLPPosts(t *testing.T) {
	raw := []byte(`[
	  {
	    "id": "playlist1",
	    "entries": [
	      {"id": "vid1", "title": "Title One", "description": "Desc One", "upload_date": "20230102"},
	      {"id": "vid2", "title": "Same", "description": "Same", "upload_date": "bad-date"},
	      null,
	      {"id": "", "title": "no id"},
	      {"id": "vid3"}
	    ]
	  }
	]`)
	var infos []*ytdlp.ExtractedInfo
	if err := json.Unmarshal(raw, &infos); err != nil {
		t.Fatal(err)
	}
	posts := collectYTDLPPosts(infos, map[string]string{"vid1": "2023-01-02_00-00-00_vid1.mp4"})
	if len(posts) != 3 {
		t.Fatalf("got %d posts, want 3", len(posts))
	}
	first := posts[0]
	if first.ExternalID != "vid1" {
		t.Errorf("post[0] = %+v", first)
	}
	want := time.Date(2023, 1, 2, 0, 0, 0, 0, time.UTC)
	if !first.PostedAt.Equal(want) {
		t.Errorf("post[0].PostedAt = %v, want %v", first.PostedAt, want)
	}
	if first.Text != "Title One\n\nDesc One" {
		t.Errorf("post[0].Text = %q", first.Text)
	}
	if len(first.Media) != 1 || first.Media[0].URL != "vid1" || first.Media[0].Kind != "video" || first.Media[0].File != "2023-01-02_00-00-00_vid1.mp4" {
		t.Errorf("post[0].Media = %+v", first.Media)
	}
	if posts[1].Text != "Same" || !posts[1].PostedAt.IsZero() {
		t.Errorf("post[1] = %+v", posts[1])
	}
	if posts[2].Text != "" {
		t.Errorf("post[2].Text = %q", posts[2].Text)
	}
}

func TestYTDLPFailureKeepsCookiesOut(t *testing.T) {
	stderr := `progress:{"info":{"http_headers":{"Cookie":"sessionid=SECRET"}}}
[TikTok] Extracting URL: https://www.tiktok.com/@x/video/1
ERROR: [TikTok] 1: curl: (56) Connection closed abruptly
progress:{"info":{"http_headers":{"Cookie":"sessionid=SECRET"}}}
`
	got := ytdlpFailure(stderr)
	if got != "ERROR: [TikTok] 1: curl: (56) Connection closed abruptly" {
		t.Errorf("ytdlpFailure = %q", got)
	}
	if got := ytdlpFailure("progress:{\"Cookie\":\"SECRET\"}\nsome warning\n"); got != "some warning" {
		t.Errorf("fallback = %q", got)
	}
	if got := ytdlpFailure("ERROR: " + strings.Repeat("x", 2000)); len([]rune(got)) != 501 {
		t.Errorf("not capped: %d runes", len([]rune(got)))
	}
}
