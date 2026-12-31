package gallery

import (
	"slices"
	"strings"
	"unicode"
	"unicode/utf8"

	"github.com/agnivade/levenshtein"
)

// textIndex stores each distinct word of an account once.
type textIndex struct {
	vocab []string
	words []uint32
}

// searchText is a lower-case caption and the range of its words in textIndex.words.
type searchText struct {
	caption  string
	from, to uint32
}

func (x *textIndex) add(caption string, ids map[string]uint32) searchText {
	st := searchText{caption: strings.ToLower(caption), from: uint32(len(x.words))}
	for w := range strings.FieldsFuncSeq(st.caption, func(r rune) bool { return !unicode.IsLetter(r) && !unicode.IsNumber(r) }) {
		id, ok := ids[w]
		if !ok {
			id = uint32(len(x.vocab))
			ids[w] = id
			x.vocab = append(x.vocab, w)
		}
		x.words = append(x.words, id)
	}
	st.to = uint32(len(x.words))
	return st
}

// matcher checks texts of one account against a query.
type matcher struct {
	index *textIndex
	query []queryWord
}

type queryWord struct {
	text  string
	runes int
	typos int
	// seen caches near by word id: 0 is unknown, 1 is near, 2 is not.
	seen []uint8
}

func (x *textIndex) matcher(query string) matcher {
	m := matcher{index: x}
	for _, w := range strings.Fields(strings.ToLower(query)) {
		n := utf8.RuneCountInString(w)
		m.query = append(m.query, queryWord{text: w, runes: n, typos: typosAllowed(n), seen: make([]uint8, len(x.vocab))})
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

// match expects exact in lower case.
func (m matcher) match(st searchText, exact ...string) bool {
	for i := range m.query {
		w := &m.query[i]
		if !strings.Contains(st.caption, w.text) && !w.contained(exact) && !m.near(w, st) {
			return false
		}
	}
	return true
}

func (w *queryWord) contained(fields []string) bool {
	return slices.ContainsFunc(fields, func(f string) bool { return strings.Contains(f, w.text) })
}

func (m matcher) near(w *queryWord, st searchText) bool {
	if w.typos == 0 {
		return false
	}
	for _, id := range m.index.words[st.from:st.to] {
		if w.seen[id] == 0 {
			w.seen[id] = 2
			word := m.index.vocab[id]
			diff := utf8.RuneCountInString(word) - w.runes
			if max(diff, -diff) <= w.typos && levenshtein.ComputeDistance(word, w.text) <= w.typos {
				w.seen[id] = 1
			}
		}
		if w.seen[id] == 1 {
			return true
		}
	}
	return false
}
