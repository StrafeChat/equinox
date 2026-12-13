// Package themecss checks the CSS a shared theme carries.
//
// A theme from Discover runs in every browser that installs it, so its CSS must not be able
// to reach the network: a background image on a selector that matches only when an
// attribute has some value turns CSS into a tracker or a key-logger, and an @import or a web
// font tells a third party who is looking. Strafe has no third-party requests (AGENTS.md,
// privacy first), and a theme is not a way to add one.
//
// So a theme's CSS may style anything but load nothing: no @import, no @font-face, no
// url() other than an inline data: image or a same-document #fragment, no image-set() or
// src() (which take plain strings as URLs), and none of the old script-in-CSS hooks. The
// check runs on the decoded text - CSS escapes (u\72l, \75rl) and comments are undone
// first - so spelling a forbidden word differently does not get it through.
//
// The web client runs the same rules (src/theme/cssSafety.ts) before it applies a theme;
// keep the two in step.
package themecss

import (
	"errors"
	"regexp"
	"strings"
	"unicode/utf8"
)

// MaxLength bounds a theme's CSS. Inline data: images are what make a theme large.
const MaxLength = 200_000

var (
	ErrTooLong   = errors.New("theme CSS is longer than 200,000 characters")
	ErrForbidden = errors.New("theme CSS may not load anything: no @import, @font-face or url() other than data: images")
	ErrInvalid   = errors.New("theme CSS is not valid text")
)

// forbidden are substrings that load something or run something, checked on decoded,
// comment-free, lower-cased text.
var forbidden = []string{
	"@import", "@font-face", "@namespace", "@document", "@-moz-document",
	"image-set(", "src(", "expression(", "javascript:", "vbscript:",
	"-moz-binding", "behavior:", "behaviour:",
}

// urlRe finds every url( and what starts its argument.
var urlRe = regexp.MustCompile(`url\(\s*['"]?([^'")\s]{0,32})`)

var allowedURL = regexp.MustCompile(`^(?:#|data:image/(?:png|jpe?g|gif|webp|avif)[;,])`)

// decode undoes CSS escapes: \ followed by one to six hex digits (and one optional space)
// is that code point, \ before a newline is nothing, \ before anything else is that thing.
func decode(s string) string {
	if !strings.Contains(s, `\`) {
		return s
	}
	var b strings.Builder
	for i := 0; i < len(s); i++ {
		c := s[i]
		if c != '\\' || i+1 >= len(s) {
			b.WriteByte(c)
			continue
		}
		j := i + 1
		n := 0
		for j < len(s) && n < 6 && isHex(s[j]) {
			j++
			n++
		}
		if n > 0 {
			var r rune
			for _, h := range s[i+1 : j] {
				r = r*16 + hexVal(byte(h))
			}
			if r == 0 || r > utf8.MaxRune || (r >= 0xD800 && r <= 0xDFFF) {
				r = utf8.RuneError
			}
			b.WriteRune(r)
			if j < len(s) && (s[j] == ' ' || s[j] == '\t' || s[j] == '\n') {
				j++
			}
			i = j - 1
			continue
		}
		if s[j] == '\n' {
			i = j
			continue
		}
		_, size := utf8.DecodeRuneInString(s[j:])
		b.WriteString(s[j : j+size])
		i = j + size - 1
	}
	return b.String()
}

func isHex(c byte) bool {
	return (c >= '0' && c <= '9') || (c >= 'a' && c <= 'f') || (c >= 'A' && c <= 'F')
}

func hexVal(c byte) rune {
	switch {
	case c >= '0' && c <= '9':
		return rune(c - '0')
	case c >= 'a' && c <= 'f':
		return rune(c-'a') + 10
	default:
		return rune(c-'A') + 10
	}
}

// stripComments removes /* ... */ (an unterminated one runs to the end, as in CSS).
func stripComments(s string) string {
	var b strings.Builder
	for {
		i := strings.Index(s, "/*")
		if i < 0 {
			b.WriteString(s)
			return b.String()
		}
		b.WriteString(s[:i])
		j := strings.Index(s[i+2:], "*/")
		if j < 0 {
			return b.String()
		}
		// A comment separates tokens; keep that, so "@im/**/port" does not become "@import"
		// unseen but also is not read as something it is not.
		b.WriteByte(' ')
		s = s[i+2+j+2:]
	}
}

// Normalize is the text the rules are checked against.
func Normalize(css string) string {
	// Per CSS Syntax Level 3 §3.3 preprocessing, browsers normalize \r\n, \r and \f to \n
	// before tokenizing (so hex-escape terminators and line continuations consume them too).
	s := strings.NewReplacer("\r\n", "\n", "\r", "\n", "\f", "\n").Replace(css)
	// Comments first (an escape cannot start one), then escapes, then comments again in
	// case escapes spelled a "/*".
	s = stripComments(s)
	s = decode(s)
	s = stripComments(s)
	return strings.ToLower(s)
}

// Check reports whether css may ship in a theme.
func Check(css string) error {
	if len(css) > MaxLength {
		return ErrTooLong
	}
	if !utf8.ValidString(css) || strings.ContainsRune(css, 0) {
		return ErrInvalid
	}
	s := Normalize(css)
	// Whitespace inside a word is not CSS, but whitespace before "(" is not a function call
	// either; squash it out of function names so "url (" style tricks match.
	squashed := strings.NewReplacer(" (", "(", "\t(", "(", "\n(", "(").Replace(s)
	for _, f := range forbidden {
		if strings.Contains(s, f) || strings.Contains(squashed, f) {
			return ErrForbidden
		}
	}
	for _, m := range urlRe.FindAllStringSubmatch(squashed, -1) {
		if !allowedURL.MatchString(m[1]) {
			return ErrForbidden
		}
	}
	return nil
}
