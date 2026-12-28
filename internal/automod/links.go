package automod

import (
	"net/url"
	"regexp"
	"strings"

	"golang.org/x/net/idna"

	"github.com/StrafeChat/equinox/internal/masquerade"
)

// linkRe is a link as clients make one; bareRe a domain written without http, which nobody can
// click but anybody can copy.
var (
	linkRe = regexp.MustCompile(`(?i)https?:[/\\]{2}[^\s<>"` + "`" + `]+`)
	bareRe = regexp.MustCompile(`@?[\p{L}\p{N}][\p{L}\p{N}-]*(?:\.[\p{L}\p{N}][\p{L}\p{N}-]*)+`)
)

var hostProfile = idna.New(idna.MapForLookup(), idna.Transitional(false), idna.StrictDomainName(true))

func asciiHost(host string) string {
	host = strings.Trim(host, ".")
	if host == "" || len(host) > MaxDomainBytes*4 {
		return ""
	}
	h, err := hostProfile.ToASCII(host)
	if err != nil || len(h) > MaxDomainBytes {
		return ""
	}
	return strings.ToLower(strings.Trim(h, "."))
}

// linkHost is where a browser would go for a link, "" when that cannot be told. By hand, not
// with net/url: a browser takes a \ for a /, and everything before the last @ for a name.
func linkHost(link string) string {
	_, rest, _ := strings.Cut(link, ":")
	rest = strings.TrimLeft(rest, `/\`)
	if i := strings.IndexAny(rest, `/\?#`); i >= 0 {
		rest = rest[:i]
	}
	rest = rest[strings.LastIndexByte(rest, '@')+1:]
	if strings.HasPrefix(rest, "[") { // an IPv6 address
		return strings.ToLower(rest)
	}
	if i := strings.LastIndexByte(rest, ':'); i >= 0 {
		rest = rest[:i]
	}
	if dec, err := url.PathUnescape(rest); err == nil {
		rest = dec
	}
	// What a sentence puts after a link: "(see https://example.com)."
	return asciiHost(strings.TrimRight(rest, ".,;:!?)]}*_~|'"))
}

// cleanDomain takes a domain however it was pasted: a link to it, with www. or a *. before it.
func cleanDomain(raw string) (string, error) {
	bad := func() (string, error) {
		s := strings.TrimSpace(raw)
		if len(s) > 80 {
			s = strings.ToValidUTF8(s[:80], "")
		}
		return "", &RuleError{Problem: "that is not a domain", Entry: s}
	}
	s := strings.TrimSpace(raw)
	if i := strings.Index(s, "://"); i >= 0 {
		s = s[i+3:]
	}
	if strings.ContainsAny(s, " \t\n@") {
		return bad()
	}
	h := linkHost("https://" + strings.TrimPrefix(s, "*."))
	h = strings.TrimPrefix(h, "www.")
	if !strings.Contains(h, ".") || strings.HasPrefix(h, "[") {
		return bad()
	}
	return h, nil
}

type domainList map[string]int

func compileDomains(entries []string) domainList {
	d := make(domainList, len(entries))
	for i, e := range entries {
		if _, dup := d[e]; !dup {
			d[e] = i
		}
	}
	return d
}

// covers is the entry that is the host or a domain it is under, or -1.
func (d domainList) covers(host string) int {
	for h := host; h != ""; {
		if i, ok := d[h]; ok {
			return i
		}
		_, parent, ok := strings.Cut(h, ".")
		if !ok {
			break
		}
		h = parent
	}
	return -1
}

// bareDomains are the domains written in a text without being links.
func bareDomains(raw string) []string {
	var out []string
	for _, m := range bareRe.FindAllString(formatting.Replace(linkRe.ReplaceAllString(raw, " ")), -1) {
		if strings.HasPrefix(m, "@") {
			continue // the end of a mail address
		}
		if h := asciiHost(m); h != "" {
			out = append(out, h)
		}
	}
	return out
}

func linkWords(links []string) []string {
	var out []string
	for _, l := range links {
		if dec, err := url.PathUnescape(l); err == nil {
			l = dec
		}
		out = append(out, splitWords(masquerade.Skeleton(l))...)
	}
	return out
}
