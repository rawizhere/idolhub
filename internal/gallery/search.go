package gallery

import (
	"slices"
	"strings"
	"unicode"
	"unicode/utf8"

	"github.com/agnivade/levenshtein"
)

type searchText struct {
	exact []string
	words []string
}

func newSearchText(caption string, exact ...string) searchText {
	caption = strings.ToLower(caption)
	st := searchText{exact: []string{caption}}
	for _, e := range exact {
		st.exact = append(st.exact, strings.ToLower(e))
	}
	st.words = strings.FieldsFunc(caption, func(r rune) bool { return !unicode.IsLetter(r) && !unicode.IsNumber(r) })
	return st
}

type matcher []queryWord

type queryWord struct {
	text  string
	runes int
	typos int
	seen  map[string]bool
}

func newMatcher(query string) matcher {
	var m matcher
	for _, w := range strings.Fields(strings.ToLower(query)) {
		n := utf8.RuneCountInString(w)
		m = append(m, queryWord{text: w, runes: n, typos: typosAllowed(n), seen: map[string]bool{}})
	}
	return m
}

func typosAllowed(runes int) int {
	switch {
	case runes < 4:
		return 0
	case runes < 8:
		return 1
	}
	return 2
}

func (m matcher) match(st searchText, extra ...string) bool {
	for _, w := range m {
		if !w.contained(st.exact) && !w.contained(extra) && !slices.ContainsFunc(st.words, w.near) {
			return false
		}
	}
	return true
}

func (w queryWord) contained(fields []string) bool {
	return slices.ContainsFunc(fields, func(f string) bool { return strings.Contains(f, w.text) })
}

func (w queryWord) near(word string) bool {
	if w.typos == 0 {
		return false
	}
	ok, known := w.seen[word]
	if !known {
		diff := utf8.RuneCountInString(word) - w.runes
		ok = max(diff, -diff) <= w.typos && levenshtein.ComputeDistance(word, w.text) <= w.typos
		w.seen[word] = ok
	}
	return ok
}
