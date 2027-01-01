package gallery

import (
	"slices"
	"strings"
	"unicode"
	"unicode/utf8"

	"github.com/agnivade/levenshtein"
)

// maxQueryWords is above the number of words in any real caption; later words are ignored.
const maxQueryWords = 500

const (
	wordUnknown uint8 = iota
	wordNear
	wordFar
)

type textIndex struct {
	vocab []string
	words []uint32
}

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

type matcher struct {
	index *textIndex
	query []queryWord
}

type queryWord struct {
	text  string
	runes int
	typos int
	seen  []uint8
}

func (x *textIndex) matcher(query string) matcher {
	m := matcher{index: x}
	used := map[string]bool{}
	for w := range strings.FieldsSeq(strings.ToLower(query)) {
		if used[w] {
			continue
		}
		if len(used) == maxQueryWords {
			break
		}
		used[w] = true
		n := utf8.RuneCountInString(w)
		m.query = append(m.query, queryWord{text: w, runes: n, typos: typosAllowed(n)})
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
	if w.seen == nil {
		w.seen = make([]uint8, len(m.index.vocab))
	}
	for _, id := range m.index.words[st.from:st.to] {
		if w.seen[id] == wordUnknown {
			w.seen[id] = wordFar
			word := m.index.vocab[id]
			diff := utf8.RuneCountInString(word) - w.runes
			if max(diff, -diff) <= w.typos && levenshtein.ComputeDistance(word, w.text) <= w.typos {
				w.seen[id] = wordNear
			}
		}
		if w.seen[id] == wordNear {
			return true
		}
	}
	return false
}
