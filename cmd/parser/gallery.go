package main

import (
	"errors"
	"math"
	"net/http"
	"net/url"
	"slices"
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

func galleryError(w http.ResponseWriter, err error) {
	status := http.StatusInternalServerError
	if errors.Is(err, library.ErrInvalidName) {
		status = http.StatusBadRequest
	}
	http.Error(w, err.Error(), status)
}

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
	q := r.URL.Query()
	q.Del("file")
	return "/gallery/" + url.PathEscape(r.PathValue("platform")) + "/" + url.PathEscape(r.PathValue("username")) + section +
		"/page/" + strconv.Itoa(page+1) + "?" + q.Encode()
}

// loadPages returns the requested page. If ?file= names a file on a later page, it returns every page up to that one.
func loadPages[T any](r *http.Request, load func(page int) (gallery.Page[T], error), has func(item T, file string) bool) (gallery.Page[T], int, error) {
	page := pageParam(r)
	first, err := load(page)
	file := r.URL.Query().Get("file")
	if err != nil || !library.VisibleName(file) {
		return first, page, err
	}
	all, next := first, first
	for last := page; ; {
		if slices.ContainsFunc(next.Items, func(item T) bool { return has(item, file) }) {
			return all, last, nil
		}
		if !next.More {
			return first, page, nil
		}
		last++
		if next, err = load(last); err != nil {
			return first, page, err
		}
		all.Items = slices.Concat(all.Items, next.Items)
		all.More = next.More
	}
}

func (a *App) handleGalleryFiles(w http.ResponseWriter, r *http.Request) {
	res, page, err := loadPages(r, func(page int) (gallery.Page[gallery.File], error) {
		return a.mediaIndex.Files(r.PathValue("platform"), r.PathValue("username"), galleryFilter(r.URL.Query()), page)
	}, func(f gallery.File, name string) bool { return f.Filename == name })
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

// handleGalleryNames lists every file that matches the filters, for "Select all".
func (a *App) handleGalleryNames(w http.ResponseWriter, r *http.Request) {
	names := []string{}
	// shortcut: every page filters the whole account again, add an unpaged query to internal/gallery if this gets slow
	for page, more := 1, true; more; page++ {
		res, err := a.mediaIndex.Files(r.PathValue("platform"), r.PathValue("username"), galleryFilter(r.URL.Query()), page)
		if err != nil {
			galleryError(w, err)
			return
		}
		for _, f := range res.Items {
			names = append(names, f.Filename)
		}
		more = res.More
	}
	w.Header().Set("Cache-Control", "no-store")
	writeJSON(w, http.StatusOK, map[string]any{"files": names})
}

func (a *App) handleGalleryPosts(w http.ResponseWriter, r *http.Request) {
	res, page, err := loadPages(r, func(page int) (gallery.Page[gallery.Post], error) {
		return a.mediaIndex.Posts(r.PathValue("platform"), r.PathValue("username"), galleryFilter(r.URL.Query()), page)
	}, func(p gallery.Post, name string) bool {
		return slices.ContainsFunc(p.Files, func(f gallery.File) bool { return f.Filename == name })
	})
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

// handleRecent lists the newest files across every target. With new=1 it lists only what the last sync of each target added.
func (a *App) handleRecent(w http.ResponseWriter, r *http.Request) {
	q := r.URL.Query()
	limit := recentDefaultLimit
	if n, err := strconv.Atoi(q.Get("limit")); err == nil && n > 0 {
		limit = min(n, recentMaxLimit)
	}
	offset, err := strconv.Atoi(q.Get("offset"))
	if err != nil || offset < 0 || offset > math.MaxInt32 {
		offset = 0
	}
	var files []gallery.File
	if q.Get("new") == "1" {
		files = a.newFiles()
	} else {
		files = a.mediaIndex.Recent(configuredAccounts(), offset+limit+1)
	}
	end := min(offset+limit, len(files))
	writeJSON(w, http.StatusOK, map[string]any{"files": files[min(offset, end):end], "more": len(files) > end})
}

func (a *App) newFiles() []gallery.File {
	added := map[gallery.Account]map[string]bool{}
	var accounts []gallery.Account
	for _, acc := range configuredAccounts() {
		if names := a.orch.NewFiles(acc.Platform, acc.Username); len(names) > 0 {
			added[acc] = map[string]bool{}
			for _, name := range names {
				added[acc][name] = true
			}
			accounts = append(accounts, acc)
		}
	}
	files := []gallery.File{}
	for _, f := range a.mediaIndex.Recent(accounts, math.MaxInt) {
		if added[gallery.Account{Platform: f.Platform, Username: f.Username}][f.Filename] {
			files = append(files, f)
		}
	}
	return files
}
