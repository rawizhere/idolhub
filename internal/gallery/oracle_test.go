package gallery

import (
	"cmp"
	"slices"
	"strings"
	"unicode"
	"unicode/utf8"

	"github.com/agnivade/levenshtein"
)

// This file keeps the search as it was before the compact index, to compare the results.

type oldFile struct {
	File
	exact, words []string
}

func oldFiles(x *Index, accounts []Account) []oldFile {
	var out []oldFile
	for _, acc := range accounts {
		s := x.get(acc.Platform, acc.Username)
		for i := range s.files {
			f := s.file(&s.files[i])
			caption := strings.ToLower(f.Caption)
			out = append(out, oldFile{f, []string{caption, strings.ToLower(f.Filename), strings.ToLower(acc.Username)},
				strings.FieldsFunc(caption, func(r rune) bool { return !unicode.IsLetter(r) && !unicode.IsNumber(r) })})
		}
	}
	return out
}

func oldSearch(all []oldFile, query string) ([]File, int) {
	files := []File{}
	if utf8.RuneCountInString(strings.TrimSpace(query)) < minSearchRunes {
		return files, 0
	}
	words := strings.Fields(strings.ToLower(query))
	for _, f := range all {
		if !slices.ContainsFunc(words, func(w string) bool { return !oldMatch(f, w) }) {
			files = append(files, f.File)
		}
	}
	total := len(files)
	slices.SortStableFunc(files, func(a, b File) int {
		return cmp.Or(cmp.Compare(b.Date, a.Date), cmp.Compare(b.Filename, a.Filename))
	})
	return files[:min(searchLimit, total)], total
}

func oldMatch(f oldFile, query string) bool {
	if slices.ContainsFunc(f.exact, func(s string) bool { return strings.Contains(s, query) }) {
		return true
	}
	runes := utf8.RuneCountInString(query)
	typos := typosAllowed(runes)
	return typos > 0 && slices.ContainsFunc(f.words, func(w string) bool {
		diff := utf8.RuneCountInString(w) - runes
		return max(diff, -diff) <= typos && levenshtein.ComputeDistance(w, query) <= typos
	})
}
