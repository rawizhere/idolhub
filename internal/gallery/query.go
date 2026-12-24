package gallery

import (
	"cmp"
	"maps"
	"slices"
	"strings"
	"unicode/utf8"

	"idolhub/internal/scraper"
)

const (
	pageSize    = 48
	searchLimit = 200
	// minSearchRunes keeps a single typed letter from listing the whole library.
	minSearchRunes = 2
)

// Filter narrows a gallery page. Zero fields do not filter; the order is newest first unless OldestFirst is set.
type Filter struct {
	Query string
	// Type is "image" or "video"; it applies to files only.
	Type                string
	Years, Months, Tags []string
	OldestFirst         bool
}

// Page is one page of a listing.
type Page[T any] struct {
	Items []T
	// More reports whether another page follows.
	More bool
}

// Files returns one page of an account's files; pages count from 1.
func (x *Index) Files(platform, username string, f Filter, page int) (Page[File], error) {
	s, err := x.open(platform, username)
	if err != nil {
		return Page[File]{}, err
	}
	m := newMatcher(f.Query)
	return paginate(s.files, f.OldestFirst, page, func(it File) bool {
		return (f.Type == "" || it.Type == f.Type) && f.matchDate(it.Date) && f.matchTags(it.tags) && m.match(it.text)
	}), nil
}

// Posts returns one page of an account's posts; pages count from 1.
func (x *Index) Posts(platform, username string, f Filter, page int) (Page[Post], error) {
	s, err := x.open(platform, username)
	if err != nil {
		return Page[Post]{}, err
	}
	m := newMatcher(f.Query)
	return paginate(s.posts, f.OldestFirst, page, func(it Post) bool {
		return f.matchDate(it.Date) && f.matchTags(it.tags) && m.match(it.text)
	}), nil
}

func paginate[T any](items []T, reverse bool, page int, keep func(T) bool) Page[T] {
	kept := []T{}
	for _, it := range items {
		if keep(it) {
			kept = append(kept, it)
		}
	}
	if reverse {
		slices.Reverse(kept)
	}
	// compare before multiplying: a huge page number from the URL would overflow
	if page < 1 || page-1 > len(kept)/pageSize {
		return Page[T]{Items: kept[:0]}
	}
	from := (page - 1) * pageSize
	to := min(from+pageSize, len(kept))
	return Page[T]{Items: kept[from:to], More: to < len(kept)}
}

func (f Filter) matchDate(date string) bool {
	if len(f.Years) == 0 && len(f.Months) == 0 {
		return true
	}
	if date == "" {
		return false
	}
	return (len(f.Years) == 0 || slices.Contains(f.Years, date[:4])) &&
		(len(f.Months) == 0 || slices.Contains(f.Months, date[5:7]))
}

func (f Filter) matchTags(tags []string) bool {
	return len(f.Tags) == 0 || slices.ContainsFunc(f.Tags, func(t string) bool {
		return slices.Contains(tags, strings.ToLower(strings.TrimSpace(t)))
	})
}

// Account names one account to look through.
type Account struct {
	Platform, Username string
}

// Search finds files across accounts by username, name, date or caption. It returns the newest ones and the total.
func (x *Index) Search(accounts []Account, query string) (files []File, total int) {
	files = []File{}
	if utf8.RuneCountInString(strings.TrimSpace(query)) < minSearchRunes {
		return files, 0
	}
	m := newMatcher(query)
	for _, acc := range accounts {
		s, err := x.open(acc.Platform, acc.Username)
		if err != nil {
			continue
		}
		user := strings.ToLower(acc.Username)
		for _, f := range s.files {
			if m.match(f.text, user) {
				files = append(files, f)
			}
		}
	}
	total = len(files)
	return newest(files, searchLimit), total
}

// Recent returns the newest files across accounts.
func (x *Index) Recent(accounts []Account, limit int) []File {
	files := []File{}
	for _, acc := range accounts {
		if s, err := x.open(acc.Platform, acc.Username); err == nil {
			// each account's files are sorted, so the overall newest are among its first
			files = append(files, s.files[:min(limit, len(s.files))]...)
		}
	}
	return newest(files, limit)
}

// newest sorts files in place; names start with the date and time, so they order files within a day.
func newest(files []File, limit int) []File {
	slices.SortStableFunc(files, func(a, b File) int {
		return cmp.Or(cmp.Compare(b.Date, a.Date), cmp.Compare(b.Filename, a.Filename))
	})
	return files[:min(limit, len(files))]
}

// TagCount is how many posts carry a hashtag.
type TagCount struct {
	Tag   string `json:"tag"`
	Count int    `json:"count"`
}

// Meta is what the gallery filters offer for an account.
type Meta struct {
	FileCount int        `json:"file_count"`
	PostCount int        `json:"post_count"`
	Years     []string   `json:"years"`
	Hashtags  []TagCount `json:"hashtags"`
}

// Meta counts an account's files and posts and lists the years and hashtags to filter by.
func (x *Index) Meta(platform, username string) (Meta, error) {
	s, err := x.open(platform, username)
	if err != nil {
		return Meta{}, err
	}
	years := map[string]bool{}
	counts := map[string]int{}
	for _, f := range s.files {
		if f.Date != "" {
			years[f.Date[:4]] = true
		}
	}
	for _, p := range s.posts {
		if p.Date != "" {
			years[p.Date[:4]] = true
		}
		for _, tag := range p.tags {
			counts[tag]++
		}
	}
	m := Meta{FileCount: len(s.files), PostCount: len(s.posts), Years: []string{}, Hashtags: []TagCount{}}
	m.Years = slices.AppendSeq(m.Years, maps.Keys(years))
	slices.SortFunc(m.Years, func(a, b string) int { return cmp.Compare(b, a) })
	for tag, n := range counts {
		m.Hashtags = append(m.Hashtags, TagCount{tag, n})
	}
	slices.SortFunc(m.Hashtags, func(a, b TagCount) int {
		return cmp.Or(cmp.Compare(b.Count, a.Count), cmp.Compare(a.Tag, b.Tag))
	})
	return m, nil
}

// PreviewFilters counts the stored posts that keyword filters would keep, by the scraper's own rule.
func (x *Index) PreviewFilters(platform, username string, filters []string) (total, matched int, err error) {
	s, err := x.open(platform, username)
	if err != nil {
		return 0, 0, err
	}
	for _, p := range s.posts {
		if scraper.MatchesFilters(p.raw, filters) {
			matched++
		}
	}
	return len(s.posts), matched, nil
}
