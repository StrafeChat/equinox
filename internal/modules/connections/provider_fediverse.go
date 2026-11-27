package connections

import (
	"context"
	"encoding/json"
	"errors"
	"html"
	"net/http"
	"net/url"
	"strings"

	"github.com/StrafeChat/equinox/internal/modules/auth"
)

// The fediverse proof (Mastodon, GoToSocial, Misskey, Akkoma...): the account's own profile -
// a profile field ("Strafe" → https://chat.example/@bryden) or the bio - holds the owner's
// Strafe address. Read through WebFinger and the ActivityPub actor, which every server
// publishes; nothing is registered anywhere and the proof can be re-checked by anyone.
const (
	activityJSON = "application/activity+json"
	ldJSON       = `application/ld+json; profile="https://www.w3.org/ns/activitystreams"`
)

type fediverseProvider struct {
	f *fetcher
	// webURL is this instance's web client (https://chat.example): addresses are <webURL>/@<username>.
	webURL string
}

func (fediverseProvider) ID() string      { return ProviderFediverse }
func (p fediverseProvider) Enabled() bool { return p.webURL != "" }

// Address is the owner's Strafe address, which their fediverse profile must name.
func (p fediverseProvider) Address(owner *auth.User) string {
	return p.webURL + "/@" + strings.ToLower(owner.Username)
}

// Normalize takes "@alice@mastodon.social", "alice@mastodon.social" or
// "https://mastodon.social/@alice" and returns "alice@mastodon.social".
func (fediverseProvider) Normalize(input string) (string, error) {
	s := strings.TrimSpace(input)
	if strings.HasPrefix(strings.ToLower(s), "https://") {
		u, err := url.Parse(s)
		if err != nil || u.Host == "" {
			return "", ErrInvalidIdentifier
		}
		path := strings.Trim(u.Path, "/")
		path = strings.TrimPrefix(path, "users/")
		path = strings.TrimPrefix(path, "@")
		if path == "" || strings.Contains(path, "/") {
			return "", ErrInvalidIdentifier
		}
		s = path + "@" + u.Host
	}
	s = strings.TrimPrefix(s, "@")
	user, host, ok := strings.Cut(s, "@")
	if !ok || user == "" || len(user) > 64 || strings.ContainsAny(user, "/?#: ") {
		return "", ErrInvalidIdentifier
	}
	host, err := (domainProvider{}).Normalize(host)
	if err != nil {
		return "", ErrInvalidIdentifier
	}
	return strings.ToLower(user) + "@" + host, nil
}

func (p fediverseProvider) Instructions(_, _ string, owner *auth.User) Instructions {
	return Instructions{Address: p.Address(owner)}
}

type webfinger struct {
	Subject string `json:"subject"`
	Links   []struct {
		Rel  string `json:"rel"`
		Type string `json:"type"`
		Href string `json:"href"`
	} `json:"links"`
}

type actor struct {
	ID                string          `json:"id"`
	PreferredUsername string          `json:"preferredUsername"`
	Summary           string          `json:"summary"`
	URL               json.RawMessage `json:"url"`
	Attachment        []struct {
		Type  string `json:"type"`
		Name  string `json:"name"`
		Value string `json:"value"`
	} `json:"attachment"`
}

// actorURL resolves acct:user@host to the actor's URL through WebFinger.
func (p fediverseProvider) actorURL(ctx context.Context, acct string) (string, error) {
	_, host, _ := strings.Cut(acct, "@")
	var wf webfinger
	u := "https://" + host + "/.well-known/webfinger?resource=" + url.QueryEscape("acct:"+acct)
	if err := p.f.getJSON(ctx, u, "application/jrd+json, application/json", &wf); err != nil {
		return "", err
	}
	for _, l := range wf.Links {
		if l.Rel == "self" && (strings.HasPrefix(l.Type, "application/activity+json") || strings.HasPrefix(l.Type, "application/ld+json")) && isHTTPS(l.Href) {
			return l.Href, nil
		}
	}
	return "", errors.New("no actor link")
}

func (p fediverseProvider) fetchActor(ctx context.Context, actorURL string) (*actor, error) {
	var a actor
	if err := p.f.getJSON(ctx, actorURL, activityJSON+", "+ldJSON, &a); err != nil {
		return nil, err
	}
	if !isHTTPS(a.ID) {
		return nil, errors.New("actor without an https id")
	}
	return &a, nil
}

// profileURL is the actor's human page: `url` (a string, or a Link object or list of them),
// else its id.
func (a *actor) profileURL() string {
	var s string
	if json.Unmarshal(a.URL, &s) == nil && isHTTPS(s) {
		return s
	}
	var link struct {
		Href string `json:"href"`
	}
	if json.Unmarshal(a.URL, &link) == nil && isHTTPS(link.Href) {
		return link.Href
	}
	var list []json.RawMessage
	if json.Unmarshal(a.URL, &list) == nil {
		for _, item := range list {
			if json.Unmarshal(item, &s) == nil && isHTTPS(s) {
				return s
			}
			if json.Unmarshal(item, &link) == nil && isHTTPS(link.Href) {
				return link.Href
			}
		}
	}
	return a.ID
}

// names reports whether the actor's profile fields or bio name address.
func (a *actor) names(address string) bool {
	texts := []string{a.Summary}
	for _, att := range a.Attachment {
		texts = append(texts, att.Name, att.Value)
	}
	for _, t := range texts {
		if containsAddress(html.UnescapeString(t), address) {
			return true
		}
	}
	return false
}

// containsAddress finds address in text, case-insensitively, not as the start of a longer
// address ("…/@bryden" must not match "…/@bryden2").
func containsAddress(text, address string) bool {
	text, address = strings.ToLower(text), strings.ToLower(address)
	for from := 0; ; {
		i := strings.Index(text[from:], address)
		if i < 0 {
			return false
		}
		end := from + i + len(address)
		if end == len(text) || !isNameChar(text[end]) {
			return true
		}
		from = end
	}
}

func isNameChar(b byte) bool {
	return b >= 'a' && b <= 'z' || b >= '0' && b <= '9' || b == '_' || b == '.' || b == '-'
}

// signedFetch reports whether a fetch was refused because the server wants signed requests
// (Mastodon's secure mode, GoToSocial by default).
func signedFetch(err error) bool {
	var se *StatusError
	return errors.As(err, &se) && (se.Status == http.StatusUnauthorized || se.Status == http.StatusForbidden)
}

func (p fediverseProvider) Check(ctx context.Context, acct, _ string, owner *auth.User) (*Identity, error) {
	actorURL, err := p.actorURL(ctx, acct)
	if err != nil {
		var se *StatusError
		if errors.As(err, &se) && se.Status == http.StatusNotFound {
			return nil, &ProofError{Reason: "not_found"}
		}
		return nil, &ProofError{Reason: "unreachable"}
	}
	a, err := p.fetchActor(ctx, actorURL)
	if err != nil {
		if signedFetch(err) {
			return nil, &ProofError{Reason: "signed_fetch"}
		}
		return nil, &ProofError{Reason: "unreachable"}
	}
	if !a.names(p.Address(owner)) {
		return nil, &ProofError{Reason: "not_found"}
	}
	return &Identity{ExternalID: a.ID, Name: "@" + acct, URL: a.profileURL(), Method: MethodProfile}, nil
}

func (p fediverseProvider) Recheck(ctx context.Context, c *Connection, owner *auth.User) (bool, error) {
	a, err := p.fetchActor(ctx, c.ExternalID)
	if err != nil {
		var se *StatusError
		if errors.As(err, &se) && (se.Status == http.StatusNotFound || se.Status == http.StatusGone) {
			return false, nil
		}
		return false, err
	}
	return a.names(p.Address(owner)), nil
}
