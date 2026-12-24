// Package gallery serves files and posts to the web UI. It joins the disk with the store and caches the result per account.
package gallery

import (
	"cmp"
	"context"
	"log/slog"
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

// File is one media file with what its post says about it.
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

	tags []string
	text searchText
}

// Post is a stored post with the files it brought.
type Post struct {
	ID        string
	Date      string // YYYY-MM-DD
	Text      string
	SourceURL string
	Files     []File
	YouTube   []YouTubeLink

	raw      string
	postedAt time.Time
	tags     []string
	text     searchText
}

// YouTubeLink is a video a post links to.
type YouTubeLink struct {
	URL, VideoID string
}

// Index serves gallery views. The methods are safe for concurrent use; returned files and posts must not be modified.
type Index struct {
	posts *store.PostStore
	files cache[[]library.File]
	snaps cache[*snapshot]
}

func NewIndex(posts *store.PostStore) *Index {
	return &Index{posts: posts}
}

// snapshot is everything known about one account, files and posts newest first.
type snapshot struct {
	files []File
	posts []Post
}

func keyOf(platform, username string) string {
	return platform + "/" + username
}

// Count returns the number of media files of an account.
func (x *Index) Count(platform, username string) int {
	t, err := library.Open(platform, username, "")
	if err != nil {
		return 0
	}
	return len(x.listFiles(t))
}

// Invalidate makes the next view of an account read the disk and the store again.
func (x *Index) Invalidate(platform, username string) {
	key := keyOf(platform, username)
	x.files.drop(key)
	x.snaps.drop(key)
}

func (x *Index) listFiles(t library.Target) []library.File {
	return x.files.get(keyOf(t.Platform, t.Username), func() ([]library.File, error) {
		files := t.Files()
		// names start with the date and time; the ones without a date go last
		slices.SortFunc(files, func(a, b library.File) int {
			return cmp.Or(cmp.Compare(nameDate(b.Name), nameDate(a.Name)), cmp.Compare(b.Name, a.Name))
		})
		return files, nil
	})
}

// open returns the account's snapshot, or library.ErrInvalidName for a name that is not an account.
func (x *Index) open(platform, username string) (*snapshot, error) {
	t, err := library.Open(platform, username, "")
	if err != nil {
		return nil, err
	}
	return x.snaps.get(keyOf(platform, username), func() (*snapshot, error) {
		rows, err := x.posts.ListByAccount(context.Background(), platform, username, noLimit)
		if err != nil {
			slog.Warn("Failed to list posts from store", "platform", platform, "user", username, "error", err)
		}
		return newSnapshot(t, x.listFiles(t), rows), err
	}), nil
}

// noLimit is SQLite's LIMIT value for all rows.
const noLimit = -1

var tcoRe = regexp.MustCompile(`https://t\.co/\S+`)

func newSnapshot(t library.Target, files []library.File, rows []store.Post) *snapshot {
	platform, _ := scraper.PlatformByName(t.Platform)
	base := "/media/" + t.Platform + "/" + t.Username + "/"
	s := &snapshot{files: make([]File, len(files)), posts: make([]Post, 0, len(rows))}
	byName := make(map[string]*File, len(files))
	for i, f := range files {
		thumb := f.Name
		if dot := strings.LastIndexByte(thumb, '.'); dot >= 0 {
			thumb = thumb[:dot]
		}
		s.files[i] = File{
			Platform:     t.Platform,
			Username:     t.Username,
			Filename:     f.Name,
			Type:         "image",
			Date:         nameDate(f.Name),
			Size:         f.Size,
			URL:          base + url.PathEscape(f.Name),
			ThumbnailURL: base + "thumbnails/" + url.PathEscape(thumb) + ".jpg",
		}
		if download.IsVideo(f.Name) {
			s.files[i].Type = "video"
		}
		byName[f.Name] = &s.files[i]
	}

	// captions first, so the copies of a file inside its posts carry the complete one
	captions := make([]string, len(rows))
	for i, row := range rows {
		captions[i] = strings.TrimSpace(tcoRe.ReplaceAllString(row.Text, ""))
		tags := hashtags(row.Text)
		for _, name := range postFiles(row) {
			f := byName[name]
			if f == nil {
				continue
			}
			f.Caption = strings.TrimSpace(f.Caption + " " + captions[i])
			f.SourceURL = platform.PostURL(t.Username, row.ExternalID)
			f.tags = append(f.tags, tags...)
		}
	}
	for i := range s.files {
		s.files[i].text = newSearchText(s.files[i].Caption, s.files[i].Filename)
	}

	for i, row := range rows {
		p := Post{
			ID:        row.ExternalID,
			Text:      captions[i],
			SourceURL: platform.PostURL(t.Username, row.ExternalID),
			raw:       row.Text,
			postedAt:  row.PostedAt,
			tags:      hashtags(row.Text),
		}
		if !row.PostedAt.IsZero() {
			p.Date = row.PostedAt.Format(time.DateOnly)
		}
		for _, name := range postFiles(row) {
			if f := byName[name]; f != nil {
				p.Files = append(p.Files, *f)
			}
		}
		for _, m := range row.Media {
			if id := youtubeID(m.URL); m.Kind == "youtube" && id != "" {
				p.YouTube = append(p.YouTube, YouTubeLink{URL: m.URL, VideoID: id})
			}
		}
		p.text = newSearchText(p.Text, p.ID, p.Date)
		s.posts = append(s.posts, p)
	}
	slices.SortStableFunc(s.posts, func(a, b Post) int { return b.postedAt.Compare(a.postedAt) })
	return s
}

// postFiles lists the local file names of a post, each once.
func postFiles(p store.Post) []string {
	var names []string
	for _, m := range p.Media {
		if m.File != "" && !slices.Contains(names, m.File) {
			names = append(names, m.File)
		}
	}
	return names
}

// nameDate reads the date from a YYYY-MM-DD_HH-MM-SS_ file name prefix.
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

var hashtagRe = regexp.MustCompile(`#\w+`)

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
