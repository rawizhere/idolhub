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
	pageSize       = 48
	searchLimit    = 200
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

// AllPages asks for every match at once instead of one page.
const AllPages = 0

type Page[T any] struct {
	Items []T
	More  bool
}

// UpTo cuts an AllPages result after the page that holds the item, or after page one if none does.
func (p Page[T]) UpTo(has func(T) bool) (Page[T], int) {
	page := max(0, slices.IndexFunc(p.Items, has))/pageSize + 1
	end := min(page*pageSize, len(p.Items))
	return Page[T]{Items: p.Items[:end], More: end < len(p.Items)}, page
}

// Files returns one page of an account's files; pages count from 1.
func (x *Index) Files(platform, username string, f Filter, page int) (Page[File], error) {
	s, err := x.open(platform, username)
	if err != nil {
		return Page[File]{}, err
	}
	m := s.text.matcher(f.Query)
	f.Tags = normalizeTags(f.Tags)
	return paginate(s.files, f.OldestFirst, page, func(it *fileEntry) bool {
		return (f.Type == "" || it.kind() == f.Type) && f.matchDate(it.date) && f.matchTags(it.tags) && m.match(it.text, strings.ToLower(it.name))
	}, s.file), nil
}

// Posts returns one page of an account's posts; pages count from 1.
func (x *Index) Posts(platform, username string, f Filter, page int) (Page[Post], error) {
	s, err := x.open(platform, username)
	if err != nil {
		return Page[Post]{}, err
	}
	m := s.text.matcher(f.Query)
	f.Tags = normalizeTags(f.Tags)
	return paginate(s.posts, f.OldestFirst, page, func(it *postEntry) bool {
		return f.matchDate(it.date) && f.matchTags(it.tags) && m.match(it.text, strings.ToLower(it.id), it.date)
	}, s.post), nil
}

func paginate[E, T any](items []E, reverse bool, page int, keep func(*E) bool, show func(*E) T) Page[T] {
	p := Page[T]{Items: []T{}}
	if page < 0 || page-1 > len(items)/pageSize {
		return p
	}
	size, skip := pageSize, (page-1)*pageSize
	if page == AllPages {
		size, skip = len(items), 0
	}
	for i := range items {
		if reverse {
			i = len(items) - 1 - i
		}
		if !keep(&items[i]) {
			continue
		}
		if skip > 0 {
			skip--
			continue
		}
		if len(p.Items) == size {
			p.More = true
			break
		}
		p.Items = append(p.Items, show(&items[i]))
	}
	return p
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

// matchTags expects f.Tags from normalizeTags.
func (f Filter) matchTags(tags []string) bool {
	return len(f.Tags) == 0 || slices.ContainsFunc(f.Tags, func(t string) bool { return slices.Contains(tags, t) })
}

// normalizeTags gives filter tags the form hashtags produces.
func normalizeTags(tags []string) []string {
	out := make([]string, 0, len(tags))
	for _, t := range tags {
		out = append(out, strings.ToLower(strings.TrimSpace(t)))
	}
	return out
}

type Account struct {
	Platform, Username string
}

// Search finds files across accounts by username, name, date or caption. It returns the newest ones and the total.
func (x *Index) Search(accounts []Account, query string) (files []File, total int) {
	if utf8.RuneCountInString(strings.TrimSpace(query)) < minSearchRunes {
		return []File{}, 0
	}
	var found []foundFile
	for _, acc := range accounts {
		s, err := x.open(acc.Platform, acc.Username)
		if err != nil {
			continue
		}
		m := s.text.matcher(query)
		user := strings.ToLower(acc.Username)
		kept := 0
		for i := range s.files {
			f := &s.files[i]
			if !m.match(f.text, strings.ToLower(f.name), user) {
				continue
			}
			total++
			if kept < searchLimit {
				kept++
				found = append(found, foundFile{s, f})
			}
		}
	}
	return newest(found, searchLimit), total
}

func (x *Index) Recent(accounts []Account, limit int) []File {
	var found []foundFile
	for _, acc := range accounts {
		if s, err := x.open(acc.Platform, acc.Username); err == nil {
			for i := range min(limit, len(s.files)) {
				found = append(found, foundFile{s, &s.files[i]})
			}
		}
	}
	return newest(found, limit)
}

type foundFile struct {
	s *snapshot
	*fileEntry
}

func newest(found []foundFile, limit int) []File {
	slices.SortStableFunc(found, func(a, b foundFile) int { return newestFirst(*a.fileEntry, *b.fileEntry) })
	files := []File{}
	for _, f := range found[:min(limit, len(found))] {
		files = append(files, f.s.file(f.fileEntry))
	}
	return files
}

type TagCount struct {
	Tag   string `json:"tag"`
	Count int    `json:"count"`
}

type Meta struct {
	FileCount int        `json:"file_count"`
	PostCount int        `json:"post_count"`
	Years     []string   `json:"years"`
	Hashtags  []TagCount `json:"hashtags"`
}

func (x *Index) Meta(platform, username string) (Meta, error) {
	s, err := x.open(platform, username)
	if err != nil {
		return Meta{}, err
	}
	years := map[string]bool{}
	counts := map[string]int{}
	for _, f := range s.files {
		if f.date != "" {
			years[f.date[:4]] = true
		}
	}
	for _, p := range s.posts {
		if p.date != "" {
			years[p.date[:4]] = true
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
