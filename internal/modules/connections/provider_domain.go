package connections

import (
	"context"
	"errors"
	"net"
	"net/netip"
	"strings"

	"golang.org/x/net/idna"

	"github.com/StrafeChat/equinox/internal/modules/auth"
)

// The domain proof: a TXT record `_strafe-verify.<domain>` holding `strafe-verify=<token>`, or
// the same line in https://<domain>/.well-known/strafe-verify (for a host without DNS access).
const (
	domainRecordPrefix = "_strafe-verify."
	domainWellKnown    = "/.well-known/strafe-verify"
	domainValuePrefix  = "strafe-verify="
)

// Names under these suffixes are never anyone's to prove: they name machines on someone's own
// network (RFC 6761 / 6762, and the usual in-network ones).
var privateSuffixes = []string{".localhost", ".local", ".internal", ".invalid", ".home.arpa", ".lan", ".onion"}

type domainProvider struct{ f *fetcher }

func (domainProvider) ID() string    { return ProviderDomain }
func (domainProvider) Enabled() bool { return true }

// Normalize takes "example.org", "https://Example.org/path", "bücher.example." and returns
// the lower-case ASCII (punycode) name, or ErrInvalidIdentifier.
func (domainProvider) Normalize(input string) (string, error) {
	s := strings.TrimSpace(strings.ToLower(input))
	if i := strings.Index(s, "://"); i >= 0 {
		s = s[i+3:]
	}
	if i := strings.IndexAny(s, "/?#"); i >= 0 {
		s = s[:i]
	}
	if i := strings.LastIndex(s, "@"); i >= 0 {
		s = s[i+1:]
	}
	s = strings.TrimSuffix(s, ".")
	if h, _, err := net.SplitHostPort(s); err == nil {
		s = h
	}
	ascii, err := idna.Lookup.ToASCII(s)
	if err != nil || ascii == "" || len(ascii) > 253 || !strings.Contains(ascii, ".") {
		return "", ErrInvalidIdentifier
	}
	if _, err := netip.ParseAddr(ascii); err == nil {
		return "", ErrInvalidIdentifier
	}
	for _, suffix := range privateSuffixes {
		if strings.HasSuffix("."+ascii, suffix) {
			return "", ErrInvalidIdentifier
		}
	}
	for _, label := range strings.Split(ascii, ".") {
		if label == "" || len(label) > 63 || strings.HasPrefix(label, "-") || strings.HasSuffix(label, "-") {
			return "", ErrInvalidIdentifier
		}
		for _, r := range label {
			if !(r >= 'a' && r <= 'z' || r >= '0' && r <= '9' || r == '-') {
				return "", ErrInvalidIdentifier
			}
		}
	}
	return ascii, nil
}

func domainValue(token string) string { return domainValuePrefix + token }

func (domainProvider) Instructions(domain, token string, _ *auth.User) Instructions {
	v := domainValue(token)
	return Instructions{
		DNSName:   domainRecordPrefix + domain,
		DNSValue:  v,
		HTTPSURL:  "https://" + domain + domainWellKnown,
		HTTPSBody: v,
	}
}

// look checks both places: (found, method, err). err is "couldn't tell" only when neither
// place could be read at all.
func (p domainProvider) look(ctx context.Context, domain, value string) (bool, string, error) {
	records, dnsErr := p.f.txt(ctx, domainRecordPrefix+domain)
	for _, r := range records {
		if strings.TrimSpace(r) == value {
			return true, MethodDNS, nil
		}
	}
	var dnsNotFound bool
	var de *net.DNSError
	if dnsErr == nil || (errors.As(dnsErr, &de) && de.IsNotFound) {
		dnsNotFound = true
	}
	body, httpErr := p.f.get(ctx, "https://"+domain+domainWellKnown, "text/plain")
	if httpErr == nil {
		for _, line := range strings.Split(string(body), "\n") {
			if strings.TrimSpace(line) == value {
				return true, MethodHTTPS, nil
			}
		}
		return false, "", nil
	}
	var se *StatusError
	if errors.As(httpErr, &se) || dnsNotFound {
		// The file isn't there, or DNS answered without the record: not found, not "couldn't tell".
		return false, "", nil
	}
	return false, "", httpErr
}

func (p domainProvider) Check(ctx context.Context, domain, token string, _ *auth.User) (*Identity, error) {
	value := domainValue(token)
	found, method, err := p.look(ctx, domain, value)
	if err != nil {
		return nil, &ProofError{Reason: "unreachable"}
	}
	if !found {
		return nil, &ProofError{Reason: "not_found"}
	}
	return &Identity{ExternalID: domain, Name: domain, URL: "https://" + domain, Method: method, Proof: value}, nil
}

func (p domainProvider) Recheck(ctx context.Context, c *Connection, _ *auth.User) (bool, error) {
	if c.Proof == "" {
		return false, nil
	}
	found, _, err := p.look(ctx, c.ExternalID, c.Proof)
	return found, err
}
