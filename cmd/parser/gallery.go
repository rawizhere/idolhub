package main

import (
	"errors"
	"net/http"
	"net/url"
	"strconv"
	"strings"

	"github.com/a-h/templ"

	"idolhub/cmd/parser/web/templates"
	"idolhub/internal/config"
	"idolhub/internal/gallery"
	"idolhub/internal/library"
)

const (
	recentDefaultLimit = 24
	recentMaxLimit     = 100
)

// galleryError answers a failed gallery query; a name that is not an account is the caller's mistake.
func galleryError(w http.ResponseWriter, err error) {
	status := http.StatusInternalServerError
	if errors.Is(err, library.ErrInvalidName) {
		status = http.StatusBadRequest
	}
	http.Error(w, err.Error(), status)
}

// listParam parses a comma list; empty and "all" mean no filter.
func listParam(v string) []string {
	if v == "" || v == "all" {
		return nil
	}
	return strings.Split(v, ",")
}

func galleryFilter(q url.Values) gallery.Filter {
	f := gallery.Filter{
		Query:       q.Get("q"),
		Type:        q.Get("filter"),
		Years:       listParam(q.Get("year")),
		Months:      listParam(q.Get("month")),
		Tags:        listParam(q.Get("tags")),
		OldestFirst: q.Get("sort") == "asc",
	}
	if f.Type == "all" {
		f.Type = ""
	}
	return f
}

func pageParam(r *http.Request) int {
	n, err := strconv.Atoi(r.PathValue("page"))
	if err != nil || n < 1 {
		return 1
	}
	return n
}

// nextPageURL keeps the request's filters, re-encoded, so captions with & or # survive into the next page.
func nextPageURL(r *http.Request, section string, page int, more bool) string {
	if !more {
		return ""
	}
	return "/gallery/" + url.PathEscape(r.PathValue("platform")) + "/" + url.PathEscape(r.PathValue("username")) + section +
		"/page/" + strconv.Itoa(page+1) + "?" + r.URL.Query().Encode()
}

// handleGalleryFiles renders one page of the file grid.
func (a *App) handleGalleryFiles(w http.ResponseWriter, r *http.Request) {
	page := pageParam(r)
	res, err := a.mediaIndex.Files(r.PathValue("platform"), r.PathValue("username"), galleryFilter(r.URL.Query()), page)
	if err != nil {
		galleryError(w, err)
		return
	}
	files := make([]templates.GalleryFileData, len(res.Items))
	for i, f := range res.Items {
		files[i] = templates.GalleryFileData{
			Filename: f.Filename, Type: f.Type, Date: f.Date, Size: f.Size,
			URL: f.URL, ThumbnailURL: f.ThumbnailURL, Caption: f.Caption, SourceURL: f.SourceURL,
		}
	}
	w.Header().Set("Cache-Control", "no-store")
	templ.Handler(templates.GalleryGridPage(files, nextPageURL(r, "", page, res.More))).ServeHTTP(w, r)
}

// handleGalleryPosts renders one page of post cards.
func (a *App) handleGalleryPosts(w http.ResponseWriter, r *http.Request) {
	page := pageParam(r)
	res, err := a.mediaIndex.Posts(r.PathValue("platform"), r.PathValue("username"), galleryFilter(r.URL.Query()), page)
	if err != nil {
		galleryError(w, err)
		return
	}
	posts := make([]templates.GalleryPostData, len(res.Items))
	for i, p := range res.Items {
		d := templates.GalleryPostData{
			TweetID: p.ID, TweetIDSuffix: p.ID[max(0, len(p.ID)-6):],
			DateLabel: p.Date, CleanText: p.Text, SourceURL: p.SourceURL,
		}
		for _, f := range p.Files {
			d.LocalFiles = append(d.LocalFiles, templates.GalleryPostMediaFile{
				Filename: f.Filename, Date: f.Date, URL: f.URL, ThumbnailURL: f.ThumbnailURL, IsVideo: f.Type == "video",
			})
		}
		for _, yt := range p.YouTube {
			d.YoutubeURLs = append(d.YoutubeURLs, templates.GalleryPostYoutubeURL{URL: yt.URL, VideoID: yt.VideoID})
		}
		posts[i] = d
	}
	w.Header().Set("Cache-Control", "no-store")
	templ.Handler(templates.GalleryPostsPage(posts, nextPageURL(r, "/posts", page, res.More))).ServeHTTP(w, r)
}

func (a *App) handleGalleryMeta(w http.ResponseWriter, r *http.Request) {
	meta, err := a.mediaIndex.Meta(r.URL.Query().Get("platform"), r.URL.Query().Get("username"))
	if err != nil {
		galleryError(w, err)
		return
	}
	writeJSON(w, http.StatusOK, meta)
}

func configuredAccounts() []gallery.Account {
	var out []gallery.Account
	for _, acc := range config.GetConfig().Accounts {
		out = append(out, gallery.Account{Platform: acc.Platform, Username: acc.Username})
	}
	return out
}

func (a *App) handleGlobalSearchAPI(w http.ResponseWriter, r *http.Request) {
	query := strings.ToLower(strings.TrimSpace(r.URL.Query().Get("q")))
	files, total := a.mediaIndex.Search(configuredAccounts(), query)
	writeJSON(w, http.StatusOK, map[string]any{"query": query, "total_files": total, "files": files})
}

// handleRecent lists the newest files across every target for the overview strip.
func (a *App) handleRecent(w http.ResponseWriter, r *http.Request) {
	limit := recentDefaultLimit
	if n, err := strconv.Atoi(r.URL.Query().Get("limit")); err == nil && n > 0 {
		limit = min(n, recentMaxLimit)
	}
	writeJSON(w, http.StatusOK, map[string]any{"files": a.mediaIndex.Recent(configuredAccounts(), limit)})
}
