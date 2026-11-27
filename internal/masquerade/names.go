// Package masquerade holds the rules for names a message is posted under by something that
// is not the account it names: a webhook's name and its per-message `username`, and (with
// bridges) a puppet's name. Such a name always renders with a tag (WEBHOOK, or a platform's)
// and the real sender is one click away; on top of that it may not take a name that would
// pass for the instance, a mass mention, the space's staff or one of its roles.
//
// Comparison is on a skeleton: NFKC, case-folded, decomposed with every combining mark and
// default-ignorable, format and bidi character removed, letters of other scripts that look
// like Latin ones (Cyrillic "а", Greek "Α") folded to the Latin letter and whitespace
// collapsed, so "Ａｄｍｉｎ", "a​dmin", "Ádmin", "аdmin" and "ADMIN" are all "admin". Bidi
// embedding, override and isolate controls are refused in a name outright: "\u202Enimda"
// renders as "admin". A name equal to an ordinary member's is allowed (a Discord "Alice"
// and a Strafe "Alice" are usually the same person); clients say "not the Strafe account".
package masquerade

import (
	"strings"
	"unicode"
	"unicode/utf8"

	"golang.org/x/text/cases"
	"golang.org/x/text/unicode/norm"
)

// Refusal reasons, the `reason` of a 400 invalid_name.
const (
	ReasonEmpty      = "empty"
	ReasonLength     = "length"
	ReasonReserved   = "reserved"
	ReasonStaff      = "staff"
	ReasonRole       = "role"
	ReasonCharacters = "characters"
)

// NameError is a refused name.
type NameError struct{ Reason string }

func (e *NameError) Error() string {
	switch e.Reason {
	case ReasonEmpty:
		return "the name is empty"
	case ReasonLength:
		return "the name is too long"
	case ReasonReserved:
		return "that name is reserved"
	case ReasonStaff:
		return "that name belongs to a member of this space's staff"
	case ReasonRole:
		return "that name is a role's in this space"
	case ReasonCharacters:
		return "the name contains characters that are not allowed"
	}
	return "invalid name"
}

// Reserved is the built-in reserved list (compared as skeletons).
var Reserved = []string{
	"strafe", "strafechat", "strafe chat", "system", "official", "everyone", "here",
	"@everyone", "@here", "admin", "administrator", "moderator", "deleted user",
}

// Rules is what a name is checked against.
type Rules struct {
	// MaxRunes caps the cleaned name's length (80 for webhooks, 32 for puppets).
	MaxRunes int
	// Reserved adds names to the built-in list: the instance's official account,
	// RESERVED_NAMES.
	Reserved []string
	// Staff are the usernames, display names and space nicknames of the space's owner and
	// of members holding a moderation bit; Roles the names of the space's roles.
	Staff []string
	Roles []string
}

var fold = cases.Fold()

// Skeleton is the form names are compared in.
func Skeleton(name string) string {
	s := norm.NFKC.String(name)
	s = fold.String(s)
	// Decomposed, so a precomposed accent ("á") leaves its mark to drop as a separate one does.
	s = norm.NFD.String(s)
	var b strings.Builder
	b.Grow(len(s))
	space := false
	for _, r := range s {
		switch {
		case unicode.IsSpace(r):
			space = b.Len() > 0
			continue
		case invisible(r):
			continue
		}
		if space {
			b.WriteByte(' ')
			space = false
		}
		if l, ok := confusable[r]; ok {
			r = l
		}
		b.WriteRune(r)
	}
	return b.String()
}

// confusable folds the (case-folded) Cyrillic and Greek letters that render like a Latin one,
// and a few Latin lookalikes, to that letter (after Unicode's confusables list, UTS #39): a name
// mixing them in reads as the Latin name it imitates. Digits and l/I/1 are left alone - folding
// them refuses too many honest names.
var confusable = map[rune]rune{
	// Cyrillic
	'а': 'a', 'в': 'b', 'е': 'e', 'ѕ': 's', 'і': 'i', 'ј': 'j', 'к': 'k', 'м': 'm', 'н': 'h',
	'о': 'o', 'р': 'p', 'с': 'c', 'т': 't', 'у': 'y', 'х': 'x', 'ԁ': 'd', 'һ': 'h', 'ӏ': 'l',
	'ԛ': 'q', 'ԝ': 'w', 'ү': 'y', 'ѵ': 'v', 'ɡ': 'g',
	// Greek
	'α': 'a', 'β': 'b', 'ε': 'e', 'ζ': 'z', 'η': 'h', 'ι': 'i', 'κ': 'k', 'μ': 'm', 'ν': 'n',
	'ο': 'o', 'ρ': 'p', 'τ': 't', 'υ': 'y', 'χ': 'x', 'ϲ': 'c', 'ϳ': 'j',
	// Latin lookalikes
	'ı': 'i', 'ɑ': 'a', 'ȷ': 'j',
}

// bidiControl: the embedding, override and isolate controls, which reorder what follows them.
func bidiControl(r rune) bool {
	return (r >= 0x202A && r <= 0x202E) || (r >= 0x2066 && r <= 0x2069)
}

// invisible: format characters (zero-width, bidi controls, soft hyphen), combining marks,
// variation selectors and other default-ignorables, which make two names look alike.
func invisible(r rune) bool {
	return unicode.Is(unicode.Cf, r) || unicode.Is(unicode.Mn, r) || unicode.Is(unicode.Me, r) ||
		unicode.Is(unicode.Variation_Selector, r) || unicode.Is(unicode.Other_Default_Ignorable_Code_Point, r)
}

// Clean trims a name and collapses its inner whitespace runs to single spaces. Control
// characters, line breaks and bidi embedding/override/isolate controls refuse it
// (ReasonCharacters).
func Clean(name string) (string, error) {
	var b strings.Builder
	space := false
	for _, r := range name {
		if r == utf8.RuneError || unicode.IsControl(r) || bidiControl(r) || r == '\u2028' || r == '\u2029' {
			if r == ' ' {
				continue
			}
			return "", &NameError{Reason: ReasonCharacters}
		}
		if unicode.IsSpace(r) {
			space = b.Len() > 0
			continue
		}
		if space {
			b.WriteByte(' ')
			space = false
		}
		b.WriteRune(r)
	}
	return b.String(), nil
}

// Check cleans a name and applies the rules, returning the name to store.
func Check(name string, r Rules) (string, error) {
	cleaned, err := Clean(name)
	if err != nil {
		return "", err
	}
	if cleaned == "" {
		return "", &NameError{Reason: ReasonEmpty}
	}
	if r.MaxRunes > 0 && utf8.RuneCountInString(cleaned) > r.MaxRunes {
		return "", &NameError{Reason: ReasonLength}
	}
	sk := Skeleton(cleaned)
	if sk == "" {
		return "", &NameError{Reason: ReasonEmpty}
	}
	for _, list := range [][]string{Reserved, r.Reserved} {
		if matches(sk, list) {
			return "", &NameError{Reason: ReasonReserved}
		}
	}
	if matches(sk, r.Staff) {
		return "", &NameError{Reason: ReasonStaff}
	}
	if matches(sk, r.Roles) {
		return "", &NameError{Reason: ReasonRole}
	}
	return cleaned, nil
}

func matches(sk string, list []string) bool {
	for _, n := range list {
		if n == "" {
			continue
		}
		if Skeleton(n) == sk {
			return true
		}
	}
	return false
}
