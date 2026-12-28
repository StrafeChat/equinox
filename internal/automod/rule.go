// Package automod is a space's own rules on words and links: what a rule may say, and whether a
// text breaks it. What happens then is the messages and spaces modules' business.
package automod

import (
	"errors"
	"fmt"
	"slices"
	"strings"
	"unicode/utf8"
)

// Kinds of rule.
const (
	KindWords = "words"
	KindLinks = "links"
)

// Actions, mildest first. A message several rules object to gets the strongest.
const (
	ActionWarn    = "warn"    // it is sent; the sender is told, the moderators can see
	ActionBlock   = "block"   // it is refused
	ActionTimeout = "timeout" // it is refused, and the sender timed out
)

var actionRank = map[string]int{ActionWarn: 1, ActionBlock: 2, ActionTimeout: 3}

const (
	MaxRules       = 10 // in a space
	MaxEntries     = 500
	MaxEntryRunes  = 60  // of a word or phrase
	MaxDomainBytes = 253 // of a domain
	// maxEntryBytes bounds all of a rule's entries together, and so a space's one row.
	maxEntryBytes  = 24 << 10
	MaxNameRunes   = 60
	MaxNoticeRunes = 300
	MaxExempt      = 100 // roles, and rooms

	// MinTimeout and MaxTimeout, in seconds, are those of any timeout (spaces/service_timeouts.go).
	MinTimeout = 60
	MaxTimeout = 28 * 24 * 60 * 60
)

// ErrInvalidRule is what every refusal of a rule matches.
var ErrInvalidRule = errors.New("invalid automod rule")

// RuleError says what is wrong with a rule; Entry is the offending word or domain, if one is.
type RuleError struct {
	Problem string
	Entry   string
}

func (e *RuleError) Error() string {
	if e.Entry != "" {
		return fmt.Sprintf("%s: %q", e.Problem, e.Entry)
	}
	return e.Problem
}
func (e *RuleError) Is(target error) bool { return target == ErrInvalidRule }

// Rule is one rule of a space.
type Rule struct {
	ID      string `json:"id"`
	Name    string `json:"name"`
	Enabled bool   `json:"enabled"`
	Kind    string `json:"kind"`
	// Entries are the words and phrases, where a * at an end stands for the rest of a word, or
	// the domains, which cover their subdomains.
	Entries []string `json:"entries"`
	// AllowOnly turns a links rule around: every link but these breaks it.
	AllowOnly bool   `json:"allow_only,omitempty"`
	Action    string `json:"action"`
	// Timeout is how many seconds ActionTimeout lasts.
	Timeout int64 `json:"timeout,omitempty"`
	// Notice is what the space says to whoever breaks the rule, beside Strafe's own words.
	Notice string `json:"notice,omitempty"`
	// ExemptRoles are role ids, ExemptRooms spaces.RoomTags; a thread goes by its room.
	ExemptRoles []string `json:"exempt_roles,omitempty"`
	ExemptRooms []string `json:"exempt_rooms,omitempty"`
}

// Clean puts a rule in the form it is stored in, or says what is wrong with it. Roles and rooms
// are only counted: whether they are the space's is for the caller.
func (r *Rule) Clean() error {
	r.Name = oneLine(r.Name)
	if n := utf8.RuneCountInString(r.Name); n == 0 || n > MaxNameRunes {
		return &RuleError{Problem: fmt.Sprintf("a rule needs a name of up to %d characters", MaxNameRunes)}
	}
	r.Notice = oneLine(r.Notice)
	if utf8.RuneCountInString(r.Notice) > MaxNoticeRunes {
		return &RuleError{Problem: fmt.Sprintf("the notice can be up to %d characters", MaxNoticeRunes)}
	}
	if actionRank[r.Action] == 0 {
		return &RuleError{Problem: "the action must be warn, block or timeout"}
	}
	if r.Action != ActionTimeout {
		r.Timeout = 0
	} else if r.Timeout < MinTimeout || r.Timeout > MaxTimeout {
		return &RuleError{Problem: "a timeout lasts between one minute and 28 days"}
	}
	if len(r.ExemptRoles) > MaxExempt || len(r.ExemptRooms) > MaxExempt {
		return &RuleError{Problem: fmt.Sprintf("a rule can exempt up to %d roles and as many rooms", MaxExempt)}
	}
	var clean func(string) (string, error)
	switch r.Kind {
	case KindWords:
		clean, r.AllowOnly = cleanWord, false
	case KindLinks:
		clean = cleanDomain
	default:
		return &RuleError{Problem: "a rule is about words or links"}
	}
	seen := map[string]bool{}
	kept := []string{}
	size := 0
	for _, raw := range r.Entries {
		if strings.TrimSpace(raw) == "" {
			continue
		}
		e, err := clean(raw)
		if err != nil {
			return err
		}
		if key := strings.ToLower(e); !seen[key] {
			seen[key] = true
			kept = append(kept, e)
			size += len(e)
		}
	}
	// With nothing on it, a list of the only links allowed forbids them all, which is a rule.
	if len(kept) == 0 && !r.AllowOnly {
		return &RuleError{Problem: "a rule needs at least one entry"}
	}
	if len(kept) > MaxEntries || size > maxEntryBytes {
		return &RuleError{Problem: fmt.Sprintf("a rule can have up to %d entries, and not that long", MaxEntries)}
	}
	r.Entries = kept
	return nil
}

func (r *Rule) exempts(roles, roomTags []string) bool {
	in := func(list []string) func(string) bool {
		return func(v string) bool { return slices.Contains(list, v) }
	}
	return slices.ContainsFunc(roles, in(r.ExemptRoles)) || slices.ContainsFunc(roomTags, in(r.ExemptRooms))
}

func oneLine(s string) string {
	return strings.Join(strings.Fields(strings.ToValidUTF8(s, "")), " ")
}
