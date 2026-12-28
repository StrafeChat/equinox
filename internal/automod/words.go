package automod

import (
	"slices"
	"strings"
	"unicode"
	"unicode/utf8"

	"github.com/StrafeChat/equinox/internal/masquerade"
)

// How a word is found however it is dressed up. Text and entries are both folded with
// masquerade.Skeleton (case, accents, invisible characters, letters of other scripts that look
// Latin) and split into words, and then the text is read a few more ways:
//
//	b4d, b@d     digits and signs as the letters they stand for, in words that have letters too
//	b.a.d, b a d three or more single letters in a row as one word
//	baaad        a letter three or more times in a row as one, and as two
//
// Each is one more reading beside the plain one, never instead of it.

// needle is an entry that is not simply one whole word.
type needle struct {
	text  string // with a space at an end that has to be the end of a word
	entry int
}

type wordList struct {
	exact    map[string]int // a whole word -> its entry
	needles  []needle       // looked for in " word word "
	literals []needle       // looked for in the folded text: entries with other signs in them
}

// cleanWord trims an entry and refuses one that could not be meant.
func cleanWord(raw string) (string, error) {
	e := oneLine(raw)
	if utf8.RuneCountInString(e) > MaxEntryRunes {
		return "", &RuleError{Problem: "a word or phrase can be up to 60 characters", Entry: string([]rune(e)[:MaxEntryRunes])}
	}
	core := strings.Trim(e, "*")
	if strings.TrimSpace(core) == "" {
		return "", &RuleError{Problem: "that would match everything", Entry: e}
	}
	// Nor could it be told from a * somebody writes: "f*ck" is looked for as it stands.
	if strings.Contains(e, " *") || strings.Contains(e, "* ") {
		return "", &RuleError{Problem: "a * can only be at the start or the end of an entry, touching a word", Entry: e}
	}
	folded := masquerade.Skeleton(core)
	switch n := utf8.RuneCountInString(folded); {
	case n == 0:
		return "", &RuleError{Problem: "there is nothing to match in that entry", Entry: e}
	case n == 1 && core != e && folded[0] < utf8.RuneSelf, n == 1 && isSign(folded) && folded[0] < utf8.RuneSelf:
		return "", &RuleError{Problem: "that would match nearly everything", Entry: e}
	}
	return e, nil
}

func isSign(folded string) bool {
	return strings.ContainsFunc(folded, func(r rune) bool { return !wordRune(r) && !joiner(r) })
}

func wordRune(r rune) bool { return unicode.IsLetter(r) || unicode.IsDigit(r) }

// joiner: signs that are written inside a phrase and say nothing.
func joiner(r rune) bool { return r == ' ' || r == '-' || r == '\'' || r == '’' || r == '_' }

// unspaced: scripts written without spaces between words, where a whole word cannot be told.
func unspaced(s string) bool {
	return strings.ContainsFunc(s, func(r rune) bool {
		return unicode.In(r, unicode.Han, unicode.Hiragana, unicode.Katakana, unicode.Thai, unicode.Lao, unicode.Khmer, unicode.Myanmar)
	})
}

func compileWords(entries []string) *wordList {
	w := &wordList{exact: map[string]int{}}
	for i, e := range entries {
		core := strings.Trim(e, "*")
		folded := masquerade.Skeleton(core)
		if isSign(folded) {
			w.literals = append(w.literals, needle{folded, i})
			continue
		}
		words := splitWords(folded)
		if len(words) == 0 {
			continue
		}
		text := strings.Join(words, " ")
		open, tail := strings.HasPrefix(e, "*"), strings.HasSuffix(e, "*")
		if unspaced(text) {
			open, tail = true, true
		}
		if len(words) == 1 && !open && !tail {
			if _, dup := w.exact[text]; !dup {
				w.exact[text] = i
			}
			continue
		}
		if !open {
			text = " " + text
		}
		if !tail {
			text += " "
		}
		w.needles = append(w.needles, needle{text, i})
	}
	return w
}

// find is the entry the text has in it, or -1. Inside a link only whole words count: half of
// every address contains something.
func (w *wordList) find(t *text) int {
	for _, words := range t.readings() {
		for _, word := range words {
			if i, ok := w.exact[word]; ok {
				return i
			}
		}
		if len(w.needles) > 0 {
			line := " " + strings.Join(words, " ") + " "
			for _, n := range w.needles {
				if strings.Contains(line, n.text) {
					return n.entry
				}
			}
		}
	}
	for _, n := range w.literals {
		if strings.Contains(t.folded, n.text) {
			return n.entry
		}
	}
	for _, word := range t.linkWords() {
		if i, ok := w.exact[word]; ok {
			return i
		}
	}
	return -1
}

func splitWords(folded string) []string {
	return strings.FieldsFunc(folded, func(r rune) bool { return !wordRune(r) })
}

// formatting is what the client draws as style rather than text: ba**d** reads "bad".
var formatting = strings.NewReplacer("**", "", "__", "", "~~", "", "||", "", "`", "", "\\", "")

// foldText is the text words are looked for in, its links taken out.
func foldText(raw string) string {
	return masquerade.Skeleton(formatting.Replace(linkRe.ReplaceAllString(raw, " ")))
}

func readings(folded string) [][]string {
	out := [][]string{splitWords(folded)}
	for _, one := range []rune{'i', 'l'} {
		if words, changed := unleet(folded, one); changed && !slices.EqualFunc(out, [][]string{words}, slices.Equal) {
			out = append(out, words)
		}
	}
	for _, f := range []func([]string) ([]string, bool){joinLetters, squeeze(1), squeeze(2)} {
		for _, words := range slices.Clone(out) {
			if w, changed := f(words); changed {
				out = append(out, w)
			}
		}
	}
	return out
}

var leet = map[rune]rune{'0': 'o', '3': 'e', '4': 'a', '5': 's', '7': 't', '8': 'b', '9': 'g', '@': 'a', '$': 's'}

// unleet reads digits and signs as letters in the words that have a letter too; one is what 1
// and ! stand for.
func unleet(folded string, one rune) ([]string, bool) {
	words := strings.FieldsFunc(folded, func(r rune) bool { return !wordRune(r) && r != '@' && r != '$' && r != '!' })
	changed := false
	for i, w := range words {
		w = strings.Trim(w, "!") // the end of a sentence
		if strings.ContainsFunc(w, unicode.IsLetter) {
			read := strings.Map(func(r rune) rune {
				if r == '1' || r == '!' {
					return one
				}
				if l, ok := leet[r]; ok {
					return l
				}
				return r
			}, w)
			changed = changed || read != w
			w = read
		}
		words[i] = w
	}
	return words, changed
}

// joinLetters makes one word of three or more single letters in a row.
func joinLetters(words []string) ([]string, bool) {
	var out []string
	changed := false
	for i := 0; i < len(words); {
		j := i
		for j < len(words) && utf8.RuneCountInString(words[j]) == 1 && !unspaced(words[j]) {
			j++
		}
		if j-i >= 3 {
			out = append(out, strings.Join(words[i:j], ""))
			changed = true
			i = j
			continue
		}
		out = append(out, words[i])
		i++
	}
	return out, changed
}

// squeeze keeps n of a letter that comes three or more times in a row.
func squeeze(n int) func([]string) ([]string, bool) {
	return func(words []string) ([]string, bool) {
		out := make([]string, len(words))
		changed := false
		for i, w := range words {
			var b strings.Builder
			rs := []rune(w)
			for at := 0; at < len(rs); {
				end := at
				for end < len(rs) && rs[end] == rs[at] {
					end++
				}
				run := end - at
				if run >= 3 && unicode.IsLetter(rs[at]) {
					run, changed = n, true
				}
				for range run {
					b.WriteRune(rs[at])
				}
				at = end
			}
			out[i] = b.String()
		}
		return out, changed
	}
}
