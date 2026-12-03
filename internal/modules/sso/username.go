package sso

import (
	"context"
	"strconv"
	"strings"
)

// suggestUsername turns the provider's preferred_username, name or email into something the
// username grammar accepts (2-32 of letters, digits, '_', '.', '-'), then the first free variant
// of it. Only a suggestion: the person picks their username on the finish-account step.
func suggestUsername(ctx context.Context, taken func(context.Context, string) (bool, error), candidates ...string) string {
	base := ""
	for _, c := range candidates {
		if c = sanitizeUsername(c); len(c) >= 2 {
			base = c
			break
		}
	}
	if base == "" {
		return ""
	}
	if taken == nil {
		return base
	}
	for i := 0; i < 20; i++ {
		name := base
		if i > 0 {
			suffix := strconv.Itoa(i + 1)
			if len(name)+len(suffix) > 32 {
				name = name[:32-len(suffix)]
			}
			name += suffix
		}
		t, err := taken(ctx, name)
		if err != nil {
			return base
		}
		if !t {
			return name
		}
	}
	return base
}

func sanitizeUsername(s string) string {
	s = strings.TrimSpace(s)
	if at := strings.IndexByte(s, '@'); at >= 0 {
		s = s[:at]
	}
	var b strings.Builder
	lastSep := false
	for _, r := range s {
		switch {
		case r >= 'a' && r <= 'z', r >= 'A' && r <= 'Z', r >= '0' && r <= '9':
			b.WriteRune(r)
			lastSep = false
		case r == '_' || r == '.' || r == '-':
			b.WriteRune(r)
			lastSep = true
		case r == ' ':
			if !lastSep && b.Len() > 0 {
				b.WriteRune('_')
				lastSep = true
			}
		}
		if b.Len() >= 32 {
			break
		}
	}
	out := b.String()
	if len(out) > 32 {
		out = out[:32]
	}
	return strings.Trim(out, "_.-")
}
