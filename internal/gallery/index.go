// Package gallery serves files and posts to the web UI. It joins the disk with the store and keeps the result in memory, so views never wait for the disk.
package gallery

import (
	"cmp"
	"net/url"
	"regexp"
	"slices"
	"strings"
	"time"

	"idolhub/internal/download"
	"idolhub/internal/library"
	"idolhub/internal/scraper"
	"idolhub/internal/store"
)

type File struct {
	Platform     string `json:"platform"`
	Username     string `json:"username"`
	Filename     string `json:"filename"`
	Type         string `json:"type"` // "image" or "video"
	Date         string `json:"date"` // YYYY-MM-DD, empty when the name carries none
	Size         int64  `json:"size"`
	URL          string `json:"url"`
	ThumbnailURL string `json:"thumbnail_url"`
	Caption      string `json:"caption,omitempty"`
	SourceURL    string `json:"-"`
}

type Post struct {
	ID        string
	Date      string // YYYY-MM-DD
	Text      string
	SourceURL string
	Files     []File
	YouTube   []YouTubeLink
}

type YouTubeLink struct {
	URL, VideoID string
}

type snapshot struct {
	platform, username string
	files              []fileEntry
	posts              []postEntry
	text               textIndex
	media, thumbs      library.Usage
	// unscanned marks a view made from posts alone, before the first scan of the folder.
	unscanned bool
}

type fileEntry struct {
	name, date string
	size       int64
	video      bool
	caption    string
	postID     string
	tags       []string
	text       searchText
}

type postEntry struct {
	id, date string
	caption  string
	raw      string
	postedAt time.Time
	files    []int32
	youtube  []YouTubeLink
	tags     []string
	text     searchText
}

// noLimit is SQLite's LIMIT value for all rows.
const noLimit = -1

var tcoRe = regexp.MustCompile(`https://t\.co/\S+`)

func newSnapshot(t library.Target, files []library.File, rows []store.Post) *snapshot {
	s := &snapshot{platform: t.Platform, username: t.Username, files: make([]fileEntry, len(files)), posts: make([]postEntry, len(rows))}
	ids := map[string]uint32{}
	byName := make(map[string]int32, len(files))
	for i, f := range files {
		s.files[i] = fileEntry{name: f.Name, date: nameDate(f.Name), size: f.Size, video: download.IsVideo(f.Name)}
	}
	slices.SortFunc(s.files, newestFirst)
	for i, f := range s.files {
		byName[f.name] = int32(i)
	}
	for i, row := range rows {
		p := postEntry{id: row.ExternalID, caption: postCaption(row.Text), raw: row.Text, postedAt: row.PostedAt, tags: hashtags(row.Text)}
		p.text = s.text.add(p.caption, ids)
		if !row.PostedAt.IsZero() {
			p.date = row.PostedAt.Format(time.DateOnly)
		}
		for _, name := range postFiles(row) {
			at, ok := byName[name]
			if !ok {
				continue
			}
			p.files = append(p.files, at)
			f := &s.files[at]
			f.postID = p.id
			f.tags = append(f.tags, p.tags...)
			switch {
			case f.caption == "":
				f.caption, f.text = p.caption, p.text
			case p.caption != "":
				f.caption += " " + p.caption
				f.text = s.text.add(f.caption, ids)
			}
		}
		for _, m := range row.Media {
			if m.Kind != "youtube" {
				continue
			}
			if id := youtubeID(m.URL); id != "" {
				p.youtube = append(p.youtube, YouTubeLink{URL: m.URL, VideoID: id})
			}
		}
		s.posts[i] = p
	}
	slices.SortStableFunc(s.posts, func(a, b postEntry) int { return b.postedAt.Compare(a.postedAt) })
	s.text.words = slices.Clip(s.text.words)
	return s
}

func postCaption(text string) string {
	if strings.Contains(text, "https://t.co/") {
		text = tcoRe.ReplaceAllString(text, "")
	}
	return strings.TrimSpace(text)
}

func (s *snapshot) file(f *fileEntry) File {
	base := "/media/" + s.platform + "/" + s.username + "/"
	thumb := f.name
	if dot := strings.LastIndexByte(thumb, '.'); dot >= 0 {
		thumb = thumb[:dot]
	}
	out := File{
		Platform:     s.platform,
		Username:     s.username,
		Filename:     f.name,
		Type:         f.kind(),
		Date:         f.date,
		Size:         f.size,
		URL:          base + url.PathEscape(f.name),
		ThumbnailURL: base + "thumbnails/" + url.PathEscape(thumb) + ".jpg",
		Caption:      f.caption,
	}
	if f.postID != "" {
		out.SourceURL = s.postURL(f.postID)
	}
	return out
}

func (f *fileEntry) kind() string {
	if f.video {
		return "video"
	}
	return "image"
}

func (s *snapshot) post(p *postEntry) Post {
	out := Post{ID: p.id, Date: p.date, Text: p.caption, SourceURL: s.postURL(p.id), YouTube: p.youtube}
	for _, i := range p.files {
		out.Files = append(out.Files, s.file(&s.files[i]))
	}
	return out
}

func (s *snapshot) postURL(id string) string {
	platform, _ := scraper.PlatformByName(s.platform)
	return platform.PostURL(s.username, id)
}

func newestFirst(a, b fileEntry) int {
	return cmp.Or(cmp.Compare(b.date, a.date), cmp.Compare(b.name, a.name))
}

func (s *snapshot) scan() library.Scan {
	scan := library.Scan{Media: s.media, Thumbs: s.thumbs}
	for _, f := range s.files {
		scan.Files = append(scan.Files, library.File{Name: f.name, Size: f.size})
	}
	return scan
}

func postFiles(p store.Post) []string {
	var names []string
	for _, m := range p.Media {
		if m.File != "" && !slices.Contains(names, m.File) {
			names = append(names, m.File)
		}
	}
	return names
}

func nameDate(name string) string {
	if len(name) < len(time.DateOnly) {
		return ""
	}
	date := name[:len(time.DateOnly)]
	if _, err := time.Parse(time.DateOnly, date); err != nil {
		return ""
	}
	return date
}

// hashtagRe includes combining marks, which Thai and Hindi words need.
var hashtagRe = regexp.MustCompile(`#[\p{L}\p{M}\p{N}_]+`)

func hashtags(text string) []string {
	return hashtagRe.FindAllString(strings.ToLower(text), -1)
}

var youtubeRe = regexp.MustCompile(`^.*(youtu\.be/|v/|u/\w/|embed/|watch\?v=|&v=|shorts/)([^#&?]*).*`)

func youtubeID(rawURL string) string {
	if m := youtubeRe.FindStringSubmatch(rawURL); m != nil && len(m[2]) == 11 {
		return m[2]
	}
	return ""
}
