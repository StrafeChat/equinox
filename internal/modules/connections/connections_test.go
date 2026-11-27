package connections

import (
	"context"
	"crypto/ecdsa"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strings"
	"testing"

	"github.com/golang-jwt/jwt/v5"

	"github.com/StrafeChat/equinox/internal/modules/auth"
)

func proofReason(err error) string {
	var pe *ProofError
	if errors.As(err, &pe) {
		return pe.Reason
	}
	return ""
}

func TestDomainNormalize(t *testing.T) {
	ok := map[string]string{
		"example.org":                    "example.org",
		"  Example.ORG. ":                "example.org",
		"https://www.example.org/path?x": "www.example.org",
		"bücher.example.com":             "xn--bcher-kva.example.com",
		"example.org:8443":               "example.org",
	}
	for in, want := range ok {
		got, err := (domainProvider{}).Normalize(in)
		if err != nil || got != want {
			t.Errorf("Normalize(%q) = %q, %v; want %q", in, got, err, want)
		}
	}
	for _, in := range []string{"", "localhost", "printer.local", "10.0.0.1", "[::1]", "nodot", "a..b.org", "-bad.org", "nas.lan", "corp.internal", "a_b.org"} {
		if got, err := (domainProvider{}).Normalize(in); err == nil {
			t.Errorf("Normalize(%q) = %q, want refused", in, got)
		}
	}
}

func TestFediverseNormalize(t *testing.T) {
	for in, want := range map[string]string{
		"@Alice@Mastodon.Social":          "alice@mastodon.social",
		"alice@mastodon.social":           "alice@mastodon.social",
		"https://mastodon.social/@alice":  "alice@mastodon.social",
		"https://gts.example/users/alice": "alice@gts.example",
	} {
		got, err := (fediverseProvider{}).Normalize(in)
		if err != nil || got != want {
			t.Errorf("Normalize(%q) = %q, %v; want %q", in, got, err, want)
		}
	}
	for _, in := range []string{"alice", "@alice@", "alice@localhost", "https://mastodon.social/", "https://mastodon.social/@alice/123"} {
		if _, err := (fediverseProvider{}).Normalize(in); err == nil {
			t.Errorf("Normalize(%q) accepted", in)
		}
	}
}

func TestContainsAddress(t *testing.T) {
	addr := "https://chat.example/@bryden"
	for text, want := range map[string]bool{
		`<a href="https://chat.example/@bryden" rel="me">chat.example/@bryden</a>`: true,
		"HTTPS://Chat.Example/@Bryden":                                             true,
		"https://chat.example/@bryden2":                                            false,
		"https://chat.example/@bryden.alt":                                         false,
		"see https://chat.example/@bryden, thanks":                                 true,
		"https://chat.example/@bryden2 https://chat.example/@bryden":               true,
	} {
		if got := containsAddress(text, addr); got != want {
			t.Errorf("containsAddress(%q) = %v, want %v", text, got, want)
		}
	}
}

func TestVisibility(t *testing.T) {
	users := fixtureUsers()
	owner := users[ownerID]
	list := []Connection{
		{Provider: "domain", ExternalID: "me.example", Visibility: VisibilityMe},
		{Provider: "domain", ExternalID: "friends.example", Visibility: VisibilityFriends, Position: 1},
		{Provider: "domain", ExternalID: "spaces.example", Visibility: VisibilitySpaces, Position: 2},
		{Provider: "domain", ExternalID: "everyone.example", Visibility: VisibilityEveryone, Position: 3},
	}
	ids := func(viewer *auth.User) string {
		var out []string
		for _, c := range Visible(list, owner, viewer) {
			out = append(out, strings.TrimSuffix(c.ExternalID, ".example"))
		}
		return strings.Join(out, ",")
	}
	for name, tc := range map[string]struct {
		viewer *auth.User
		want   string
	}{
		"the owner sees everything":                  {owner, "me,friends,spaces,everyone"},
		"a friend sees friends and up":               {users[friendID], "friends,spaces,everyone"},
		"someone sharing a space sees spaces and up": {users[spacemate], "spaces,everyone"},
		"a stranger sees everyone's":                 {users[strangerID], "everyone"},
		"nobody in particular sees everyone's":       {nil, "everyone"},
		"someone the owner blocked sees nothing":     {users[blockedID], ""},
	} {
		if got := ids(tc.viewer); got != tc.want {
			t.Errorf("%s: %q, want %q", name, got, tc.want)
		}
	}
	// Blocking the owner hides their connections too.
	blocker := &auth.User{ID: 9, Blocks: []int64{ownerID}, Spaces: []int64{50}}
	if got := ids(blocker); got != "" {
		t.Errorf("a viewer who blocked the owner sees %q", got)
	}
}

// ---- domain, end to end ----------------------------------------------------------------------

func TestDomainByDNSAndByFile(t *testing.T) {
	ctx := context.Background()
	w := newWorld(t)
	owner := w.user(ownerID)
	started, err := w.svc.Start(ctx, owner, ProviderDomain, "https://Example.org/")
	if err != nil {
		t.Fatal(err)
	}
	ins := started.Instructions
	if started.Kind != "proof" || ins == nil || ins.DNSName != "_strafe-verify.example.org" || !strings.HasPrefix(ins.DNSValue, "strafe-verify=") ||
		ins.HTTPSURL != "https://example.org/.well-known/strafe-verify" || ins.HTTPSBody != ins.DNSValue {
		t.Fatalf("instructions %+v", ins)
	}
	if _, err := w.svc.Verify(ctx, owner, started.ChallengeID); proofReason(err) != "not_found" {
		t.Fatalf("verify before publishing: %v", err)
	}
	w.web.txt["_strafe-verify.example.org"] = []string{"something else", ins.DNSValue}
	conn, err := w.svc.Verify(ctx, owner, started.ChallengeID)
	if err != nil {
		t.Fatal(err)
	}
	if conn.Method != MethodDNS || conn.Status != StatusVerified || conn.Visibility != VisibilityMe || conn.URL != "https://example.org" || conn.Proof != ins.DNSValue {
		t.Fatalf("connection %+v", conn)
	}
	if len(w.updates) != 1 || w.repo.claims["domain|example.org"] != ownerID {
		t.Fatalf("updates %v claims %v", w.updates, w.repo.claims)
	}
	if _, err := w.svc.Verify(ctx, owner, started.ChallengeID); !errors.Is(err, ErrChallengeExpired) {
		t.Errorf("a used challenge verified again: %v", err)
	}

	// Through the file, for someone else's domain.
	other := w.user(friendID)
	s2, err := w.svc.Start(ctx, other, ProviderDomain, "friends.example.net")
	if err != nil {
		t.Fatal(err)
	}
	w.web.handle("friends.example.net", func(rw http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/.well-known/strafe-verify" {
			fmt.Fprintf(rw, "# Strafe\n%s\n", s2.Instructions.HTTPSBody)
			return
		}
		http.NotFound(rw, r)
	})
	if conn, err := w.svc.Verify(ctx, other, s2.ChallengeID); err != nil || conn.Method != MethodHTTPS {
		t.Fatalf("https proof: %+v, %v", conn, err)
	}
}

func TestOneAccountPerIdentity(t *testing.T) {
	ctx := context.Background()
	w := newWorld(t)
	prove := func(u *auth.User) error {
		s, err := w.svc.Start(ctx, u, ProviderDomain, "shared.example")
		if err != nil {
			return err
		}
		w.web.txt["_strafe-verify.shared.example"] = []string{s.Instructions.DNSValue}
		_, err = w.svc.Verify(ctx, u, s.ChallengeID)
		return err
	}
	if err := prove(w.user(ownerID)); err != nil {
		t.Fatal(err)
	}
	if err := prove(w.user(friendID)); !errors.Is(err, ErrClaimed) {
		t.Fatalf("a second account claimed it: %v", err)
	}
	// Re-verifying one's own keeps its settings (and its token, so the published record works).
	if _, err := w.svc.Update(ctx, w.user(ownerID), ProviderDomain, "shared.example", Patch{Visibility: ptr(VisibilityEveryone)}); err != nil {
		t.Fatal(err)
	}
	mine, _ := w.repo.Get(ctx, ownerID, ProviderDomain, "shared.example")
	s, err := w.svc.Start(ctx, w.user(ownerID), ProviderDomain, "shared.example")
	if err != nil || s.Instructions.DNSValue != mine.Proof {
		t.Fatalf("re-verify got a new token: %+v %v", s, err)
	}
	w.web.txt["_strafe-verify.shared.example"] = []string{mine.Proof}
	conn, err := w.svc.Verify(ctx, w.user(ownerID), s.ChallengeID)
	if err != nil || conn.Visibility != VisibilityEveryone {
		t.Fatalf("re-verified %+v %v", conn, err)
	}
	// Removing it frees the identity.
	if err := w.svc.Remove(ctx, w.user(ownerID), ProviderDomain, "shared.example"); err != nil {
		t.Fatal(err)
	}
	if err := prove(w.user(friendID)); err != nil {
		t.Fatalf("a freed identity couldn't be connected: %v", err)
	}
}

func ptr[T any](v T) *T { return &v }

func TestLimitsAndWho(t *testing.T) {
	ctx := context.Background()
	w := newWorld(t)
	owner := w.user(ownerID)
	for i := 0; i < MaxPerAccount; i++ {
		_ = w.repo.Put(ctx, &Connection{UserID: ownerID, Provider: ProviderDomain, ExternalID: fmt.Sprintf("d%d.example", i)})
	}
	if _, err := w.svc.Start(ctx, owner, ProviderDomain, "one-more.example"); !errors.Is(err, ErrLimit) {
		t.Errorf("past the limit: %v", err)
	}
	if _, err := w.svc.Start(ctx, w.user(botID), ProviderDomain, "bot.example"); !errors.Is(err, ErrProviderDisabled) {
		t.Errorf("a bot started one: %v", err)
	}
	if _, err := w.svc.Start(ctx, w.user(friendID), "myspace", ""); !errors.Is(err, ErrUnknownProvider) {
		t.Errorf("unknown provider: %v", err)
	}
	if _, err := w.svc.Start(ctx, w.user(friendID), ProviderDomain, "localhost"); !errors.Is(err, ErrInvalidIdentifier) {
		t.Errorf("a private name: %v", err)
	}
	if _, err := w.svc.Update(ctx, owner, ProviderDomain, "d0.example", Patch{Visibility: ptr(Visibility("public"))}); !errors.Is(err, ErrInvalidIdentifier) {
		t.Errorf("an unknown visibility: %v", err)
	}
}

// ---- fediverse ---------------------------------------------------------------------------------

func fediverseActor(w *web, bio string, fields map[string]string, status int) {
	w.handle("social.example", func(rw http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/.well-known/webfinger":
			if r.URL.Query().Get("resource") != "acct:alice@social.example" {
				http.NotFound(rw, r)
				return
			}
			_ = json.NewEncoder(rw).Encode(map[string]any{"subject": "acct:alice@social.example", "links": []map[string]string{
				{"rel": "http://webfinger.net/rel/profile-page", "type": "text/html", "href": "https://social.example/@alice"},
				{"rel": "self", "type": "application/activity+json", "href": "https://social.example/users/alice"},
			}})
		case "/users/alice":
			if status != 0 {
				rw.WriteHeader(status)
				return
			}
			var att []map[string]string
			for k, v := range fields {
				att = append(att, map[string]string{"type": "PropertyValue", "name": k, "value": v})
			}
			_ = json.NewEncoder(rw).Encode(map[string]any{"id": "https://social.example/users/alice", "preferredUsername": "alice",
				"summary": bio, "url": "https://social.example/@alice", "attachment": att})
		default:
			http.NotFound(rw, r)
		}
	})
}

func TestFediverse(t *testing.T) {
	ctx := context.Background()
	w := newWorld(t)
	owner := w.user(ownerID)
	started, err := w.svc.Start(ctx, owner, ProviderFediverse, "@alice@social.example")
	if err != nil || started.Instructions.Address != "https://chat.example/@bryden" {
		t.Fatalf("start %+v %v", started, err)
	}
	fediverseActor(w.web, "<p>hi</p>", map[string]string{"Strafe": `<a href="https://chat.example/@bryden2">chat.example/@bryden2</a>`}, 0)
	if _, err := w.svc.Verify(ctx, owner, started.ChallengeID); proofReason(err) != "not_found" {
		t.Fatalf("a lookalike address verified: %v", err)
	}
	fediverseActor(w.web, "<p>hi</p>", map[string]string{"Strafe": `<a href="https://chat.example/@bryden" rel="me">chat.example/@bryden</a>`}, 0)
	conn, err := w.svc.Verify(ctx, owner, started.ChallengeID)
	if err != nil {
		t.Fatal(err)
	}
	if conn.ExternalID != "https://social.example/users/alice" || conn.Name != "@alice@social.example" || conn.URL != "https://social.example/@alice" || conn.Method != MethodProfile {
		t.Fatalf("connection %+v", conn)
	}

	// Re-checks: two misses in a row unverify, a hit puts it back; "couldn't tell" changes nothing.
	fediverseActor(w.web, "", nil, 0)
	bucket := recheckBucket(ownerID)
	w.svc.RecheckBucket(ctx, bucket)
	if c, _ := w.repo.Get(ctx, ownerID, ProviderFediverse, conn.ExternalID); c.Status != StatusVerified || c.Misses != 1 {
		t.Fatalf("after one miss: %+v", c)
	}
	fediverseActor(w.web, "", nil, http.StatusServiceUnavailable)
	w.svc.RecheckBucket(ctx, bucket)
	if c, _ := w.repo.Get(ctx, ownerID, ProviderFediverse, conn.ExternalID); c.Misses != 1 {
		t.Fatalf("an outage counted: %+v", c)
	}
	fediverseActor(w.web, "", nil, 0)
	w.svc.RecheckBucket(ctx, bucket)
	if c, _ := w.repo.Get(ctx, ownerID, ProviderFediverse, conn.ExternalID); c.Status != StatusUnverified {
		t.Fatalf("after two misses: %+v", c)
	}
	fediverseActor(w.web, `see https://chat.example/@bryden`, nil, 0)
	if c, err := w.svc.Recheck(ctx, owner, ProviderFediverse, conn.ExternalID); err != nil || c.Status != StatusVerified || c.Misses != 0 {
		t.Fatalf("manual re-check: %+v %v", c, err)
	}

	// A server that wants signed fetches says so.
	s2, _ := w.svc.Start(ctx, w.user(friendID), ProviderFediverse, "alice@social.example")
	fediverseActor(w.web, "", nil, http.StatusUnauthorized)
	if _, err := w.svc.Verify(ctx, w.user(friendID), s2.ChallengeID); proofReason(err) != "signed_fetch" {
		t.Fatalf("signed fetch: %v", err)
	}
}

// ---- OAuth (GitHub, Discord) ---------------------------------------------------------------------

func TestOAuthRoundTrip(t *testing.T) {
	ctx := context.Background()
	w := newWorld(t)
	var revoked bool
	var gotVerifier string
	w.web.handle("gh.test.example", func(rw http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/token":
			_ = r.ParseForm()
			gotVerifier = r.PostForm.Get("code_verifier")
			if r.PostForm.Get("code") != "good" || r.PostForm.Get("client_secret") != "gh-secret" {
				rw.WriteHeader(http.StatusBadRequest)
				_, _ = io.WriteString(rw, `{"error":"bad_verification_code"}`)
				return
			}
			_, _ = io.WriteString(rw, `{"access_token":"tok-1"}`)
		case "/user":
			if r.Header.Get("Authorization") != "Bearer tok-1" {
				rw.WriteHeader(http.StatusUnauthorized)
				return
			}
			_, _ = io.WriteString(rw, `{"id":583231,"login":"octocat","html_url":"https://github.com/octocat"}`)
		}
	})
	gh := newGitHub(w.web.fetcher(), "gh-id", "gh-secret", "https://chat.example/api/connections/github/callback")
	gh.tokenURL, gh.userURL = "https://gh.test.example/token", "https://gh.test.example/user"
	gh.revoke = func(context.Context, *oauthProvider, string) { revoked = true }
	w.svc.setProvider(gh)

	owner := w.user(ownerID)
	started, err := w.svc.Start(ctx, owner, ProviderGitHub, "")
	if err != nil {
		t.Fatal(err)
	}
	au, _ := url.Parse(started.AuthorizeURL)
	q := au.Query()
	if started.Kind != "oauth" || au.Host != "github.com" || q.Get("client_id") != "gh-id" || q.Get("code_challenge_method") != "S256" || q.Get("state") == "" ||
		q.Get("redirect_uri") != "https://chat.example/api/connections/github/callback" {
		t.Fatalf("authorize URL %s", started.AuthorizeURL)
	}
	state := q.Get("state")

	if got := w.svc.Callback(ctx, ProviderGitHub, url.Values{"state": {state}, "error": {"access_denied"}}); !strings.Contains(got, "error=denied") {
		t.Fatalf("denied: %s", got)
	}
	// The state is spent: start again.
	started, _ = w.svc.Start(ctx, owner, ProviderGitHub, "")
	au, _ = url.Parse(started.AuthorizeURL)
	state = au.Query().Get("state")
	got := w.svc.Callback(ctx, ProviderGitHub, url.Values{"state": {state}, "code": {"good"}})
	if got != "https://chat.example/settings/connections?connected=github" {
		t.Fatalf("callback went to %s", got)
	}
	if gotVerifier == "" || !revoked {
		t.Errorf("PKCE verifier sent %q, token revoked %v", gotVerifier, revoked)
	}
	conn, _ := w.repo.Get(ctx, ownerID, ProviderGitHub, "583231")
	if conn == nil || conn.Name != "octocat" || conn.URL != "https://github.com/octocat" || conn.Method != MethodOAuth || conn.Visibility != VisibilityMe {
		t.Fatalf("connection %+v", conn)
	}
	// Replaying the callback finds nothing.
	if got := w.svc.Callback(ctx, ProviderGitHub, url.Values{"state": {state}, "code": {"good"}}); !strings.Contains(got, "error=challenge_expired") {
		t.Fatalf("replay: %s", got)
	}
	// Another account signing in as the same GitHub user is refused.
	s3, _ := w.svc.Start(ctx, w.user(friendID), ProviderGitHub, "")
	au, _ = url.Parse(s3.AuthorizeURL)
	if got := w.svc.Callback(ctx, ProviderGitHub, url.Values{"state": {au.Query().Get("state")}, "code": {"good"}}); !strings.Contains(got, "error=connection_claimed") {
		t.Fatalf("claimed: %s", got)
	}
	// A provider without its app isn't offered.
	off := NewService(newMemRepo(), w.users, nil, Config{WebURL: "https://chat.example"})
	for _, p := range off.Providers() {
		if p.ID == ProviderGitHub || p.ID == ProviderDiscord || p.ID == ProviderBluesky {
			t.Errorf("%s offered without its configuration", p.ID)
		}
	}
	if _, err := off.Start(ctx, owner, ProviderDiscord, ""); !errors.Is(err, ErrProviderDisabled) {
		t.Errorf("start without the app: %v", err)
	}
}

// ---- Bluesky (AT Protocol OAuth) ---------------------------------------------------------------

func TestBlueskyClientIDs(t *testing.T) {
	p := blueskyProvider{apiBase: "https://chat.example/api"}
	if p.clientID() != "https://chat.example/api/connections/bluesky/client-metadata.json" || p.redirectURI() != "https://chat.example/api/connections/bluesky/callback" {
		t.Fatalf("public: %s %s", p.clientID(), p.redirectURI())
	}
	doc := p.ClientMetadata("Lobby", "https://chat.example")
	if doc["client_id"] != p.clientID() || doc["dpop_bound_access_tokens"] != true || doc["token_endpoint_auth_method"] != "none" {
		t.Fatalf("metadata %v", doc)
	}
	dev := blueskyProvider{apiBase: "http://localhost:4000"}
	if dev.redirectURI() != "http://127.0.0.1:4000/connections/bluesky/callback" ||
		dev.clientID() != "http://localhost?redirect_uri="+url.QueryEscape("http://127.0.0.1:4000/connections/bluesky/callback")+"&scope=atproto" {
		t.Fatalf("loopback: %s %s", dev.clientID(), dev.redirectURI())
	}
	if (blueskyProvider{apiBase: "http://chat.example/api"}).Enabled() {
		t.Error("enabled over plain http on a public name")
	}
}

func TestDPoPProof(t *testing.T) {
	ch := &Challenge{DPoPNonce: "n-1"}
	key, err := newDPoPKey(ch)
	if err != nil {
		t.Fatal(err)
	}
	again, err := dpopKey(ch)
	if err != nil || !again.Equal(key) {
		t.Fatalf("key round trip: %v", err)
	}
	proof, err := dpopProof(key, ch, "POST", "https://as.example/par?x=1#f")
	if err != nil {
		t.Fatal(err)
	}
	tok, err := jwt.Parse(proof, func(*jwt.Token) (any, error) { return key.Public().(*ecdsa.PublicKey), nil })
	if err != nil {
		t.Fatal(err)
	}
	claims := tok.Claims.(jwt.MapClaims)
	jwk, _ := tok.Header["jwk"].(map[string]any)
	if tok.Header["typ"] != "dpop+jwt" || tok.Header["alg"] != "ES256" || jwk["x"] != ch.DPoPX || jwk["crv"] != "P-256" ||
		claims["htm"] != "POST" || claims["htu"] != "https://as.example/par" || claims["nonce"] != "n-1" || claims["jti"] == "" {
		t.Fatalf("proof header %v claims %v", tok.Header, claims)
	}
}

// atproto is a fake AT Protocol world: the handle alice.bsky.example, its DID in the PLC
// directory, its PDS and authorization server, which insists on a DPoP nonce.
func atproto(t *testing.T, w *web, sub string) *[]string {
	t.Helper()
	did := "did:plc:abc123"
	w.handle("alice.bsky.example", func(rw http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/.well-known/atproto-did" {
			_, _ = io.WriteString(rw, did)
			return
		}
		http.NotFound(rw, r)
	})
	w.handle("plc.test.example", func(rw http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/"+did {
			http.NotFound(rw, r)
			return
		}
		_ = json.NewEncoder(rw).Encode(map[string]any{"id": did, "alsoKnownAs": []string{"at://alice.bsky.example"},
			"service": []map[string]string{{"id": "#atproto_pds", "type": "AtprotoPersonalDataServer", "serviceEndpoint": "https://pds.example"}}})
	})
	w.handle("pds.example", func(rw http.ResponseWriter, r *http.Request) {
		_ = json.NewEncoder(rw).Encode(map[string]any{"authorization_servers": []string{"https://as.example"}})
	})
	var steps []string
	w.handle("as.example", func(rw http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/.well-known/oauth-authorization-server":
			_ = json.NewEncoder(rw).Encode(map[string]any{"issuer": "https://as.example", "pushed_authorization_request_endpoint": "https://as.example/par",
				"authorization_endpoint": "https://as.example/authorize", "token_endpoint": "https://as.example/token"})
		case "/par", "/token":
			proof := r.Header.Get("DPoP")
			tok, _, err := jwt.NewParser().ParseUnverified(proof, jwt.MapClaims{})
			if err != nil {
				rw.WriteHeader(http.StatusBadRequest)
				return
			}
			if tok.Claims.(jwt.MapClaims)["nonce"] != "server-nonce" {
				steps = append(steps, r.URL.Path+":no-nonce")
				rw.Header().Set("DPoP-Nonce", "server-nonce")
				rw.WriteHeader(http.StatusBadRequest)
				_, _ = io.WriteString(rw, `{"error":"use_dpop_nonce"}`)
				return
			}
			_ = r.ParseForm()
			steps = append(steps, r.URL.Path+":ok")
			if r.URL.Path == "/par" {
				if r.PostForm.Get("code_challenge_method") != "S256" || r.PostForm.Get("login_hint") != "alice.bsky.example" || r.PostForm.Get("scope") != "atproto" {
					rw.WriteHeader(http.StatusBadRequest)
					return
				}
				rw.WriteHeader(http.StatusCreated)
				_, _ = io.WriteString(rw, `{"request_uri":"urn:ietf:params:oauth:request_uri:req-1","expires_in":60}`)
				return
			}
			if r.PostForm.Get("code") != "the-code" || r.PostForm.Get("code_verifier") == "" {
				rw.WriteHeader(http.StatusBadRequest)
				_, _ = io.WriteString(rw, `{"error":"invalid_grant"}`)
				return
			}
			_ = json.NewEncoder(rw).Encode(map[string]any{"access_token": "at", "token_type": "DPoP", "scope": "atproto", "sub": sub})
		}
	})
	return &steps
}

func TestBlueskyRoundTrip(t *testing.T) {
	ctx := context.Background()
	w := newWorld(t)
	steps := atproto(t, w.web, "did:plc:abc123")
	owner := w.user(ownerID)
	started, err := w.svc.Start(ctx, owner, ProviderBluesky, "@Alice.bsky.example")
	if err != nil {
		t.Fatal(err)
	}
	au, _ := url.Parse(started.AuthorizeURL)
	if au.Host != "as.example" || au.Query().Get("request_uri") != "urn:ietf:params:oauth:request_uri:req-1" ||
		au.Query().Get("client_id") != "https://chat.example/api/connections/bluesky/client-metadata.json" {
		t.Fatalf("authorize URL %s", started.AuthorizeURL)
	}
	ch, err := w.svc.challenges.get(ctx, started.ChallengeID)
	if err != nil || ch.DID != "did:plc:abc123" || ch.Issuer != "https://as.example" || ch.DPoPD == "" {
		t.Fatalf("challenge %+v %v", ch, err)
	}
	// The callback must name the issuer it went to.
	if got := w.svc.Callback(ctx, ProviderBluesky, url.Values{"state": {ch.State}, "code": {"the-code"}, "iss": {"https://evil.example"}}); !strings.Contains(got, "error=provider_error") {
		t.Fatalf("wrong issuer: %s", got)
	}
	started, _ = w.svc.Start(ctx, owner, ProviderBluesky, "alice.bsky.example")
	ch, _ = w.svc.challenges.get(ctx, started.ChallengeID)
	got := w.svc.Callback(ctx, ProviderBluesky, url.Values{"state": {ch.State}, "code": {"the-code"}, "iss": {"https://as.example"}})
	if got != "https://chat.example/settings/connections?connected=bluesky" {
		t.Fatalf("callback %s (steps %v)", got, *steps)
	}
	conn, _ := w.repo.Get(ctx, ownerID, ProviderBluesky, "did:plc:abc123")
	if conn == nil || conn.Name != "alice.bsky.example" || conn.URL != "https://bsky.app/profile/alice.bsky.example" || conn.Method != MethodATProto {
		t.Fatalf("connection %+v", conn)
	}
	// Each DPoP endpoint asked for its nonce once, and the nonce carried on.
	if (*steps)[0] != "/par:no-nonce" || (*steps)[1] != "/par:ok" {
		t.Errorf("steps %v", *steps)
	}
}

func TestBlueskySignInAsSomeoneElse(t *testing.T) {
	ctx := context.Background()
	w := newWorld(t)
	atproto(t, w.web, "did:plc:someone-else")
	started, err := w.svc.Start(ctx, w.user(ownerID), ProviderBluesky, "alice.bsky.example")
	if err != nil {
		t.Fatal(err)
	}
	ch, _ := w.svc.challenges.get(ctx, started.ChallengeID)
	if got := w.svc.Callback(ctx, ProviderBluesky, url.Values{"state": {ch.State}, "code": {"the-code"}, "iss": {"https://as.example"}}); !strings.Contains(got, "error=proof_mismatch") {
		t.Fatalf("signed in as another account: %s", got)
	}
	if list, _ := w.repo.List(ctx, ownerID); len(list) != 0 {
		t.Fatalf("saved %v", list)
	}
}

// ---- reading, federation, the public page, deletion ---------------------------------------------

type fakeFed struct {
	asked   []FederatedRequest
	reply   FederatedReply
	fids    map[string][2]any // fid -> {local id, domain}
	failAsk bool
}

func (f *fakeFed) FIDOf(u *auth.User) string {
	if u.IsRemote() {
		return fmt.Sprintf("@%d:%s", *u.RemoteID, u.HomeDomain)
	}
	return fmt.Sprintf("@%d:chat.example", u.ID)
}
func (f *fakeFed) ResolveFID(_ context.Context, fid string) (int64, string, error) {
	v, ok := f.fids[fid]
	if !ok {
		return 0, "", errors.New("unknown")
	}
	return v[0].(int64), v[1].(string), nil
}
func (f *fakeFed) LocalDomain() string { return "chat.example" }
func (f *fakeFed) Ask(_ context.Context, domain, _, path string, body, out any) error {
	if f.failAsk {
		return errors.New("down")
	}
	f.asked = append(f.asked, body.(FederatedRequest))
	raw, _ := json.Marshal(f.reply)
	return json.Unmarshal(raw, out)
}

func TestListForLocalAndRemote(t *testing.T) {
	ctx := context.Background()
	w := newWorld(t)
	_ = w.repo.Put(ctx, &Connection{UserID: ownerID, Provider: ProviderDomain, ExternalID: "a.example", Name: "a.example", Status: StatusVerified, Visibility: VisibilityEveryone})
	_ = w.repo.Put(ctx, &Connection{UserID: ownerID, Provider: ProviderDomain, ExternalID: "b.example", Name: "b.example", Status: StatusUnverified, Visibility: VisibilityFriends})
	fed := &fakeFed{fids: map[string][2]any{}}
	w.svc.SetFederation(fed)

	got, err := w.svc.ListFor(ctx, w.user(friendID), ownerID)
	if err != nil || len(got) != 2 || got[0].VerifiedBy != "chat.example" {
		t.Fatalf("friend sees %+v %v", got, err)
	}
	if got, _ := w.svc.ListFor(ctx, w.user(strangerID), ownerID); len(got) != 1 || got[0].Name != "a.example" || !got[0].Verified {
		t.Fatalf("stranger sees %+v", got)
	}

	// A remote account: asked of its home, for this viewer, and labelled with who verified it.
	rid := int64(77)
	w.users[20] = &auth.User{ID: 20, Username: "far", HomeDomain: "far.example", RemoteID: &rid}
	fed.reply = FederatedReply{Connections: []Shown{
		{Provider: "github", Name: "farcat", URL: "https://github.com/farcat", Verified: true, VerifiedBy: "chat.example"},
		{Provider: "domain", Name: "evil", URL: "javascript:alert(1)", Verified: true},
	}}
	got, err = w.svc.ListFor(ctx, w.user(friendID), 20)
	if err != nil || len(got) != 1 || got[0].VerifiedBy != "far.example" || got[0].Name != "farcat" {
		t.Fatalf("remote %+v %v", got, err)
	}
	if len(fed.asked) != 1 || fed.asked[0].User != "@77:far.example" || fed.asked[0].Viewer != "@2:chat.example" {
		t.Fatalf("asked %+v", fed.asked)
	}
	// Cached for the same viewer; a home that is down answers nothing (not an error).
	_, _ = w.svc.ListFor(ctx, w.user(friendID), 20)
	if len(fed.asked) != 1 {
		t.Errorf("not cached: %d asks", len(fed.asked))
	}
	fed.failAsk = true
	if got, err := w.svc.ListFor(ctx, w.user(strangerID), 20); err != nil || len(got) != 0 {
		t.Errorf("home down: %+v %v", got, err)
	}
}

func TestForPeer(t *testing.T) {
	ctx := context.Background()
	w := newWorld(t)
	_ = w.repo.Put(ctx, &Connection{UserID: ownerID, Provider: ProviderDomain, ExternalID: "a.example", Name: "a.example", Status: StatusVerified, Visibility: VisibilityEveryone})
	_ = w.repo.Put(ctx, &Connection{UserID: ownerID, Provider: ProviderDomain, ExternalID: "f.example", Name: "f.example", Status: StatusVerified, Visibility: VisibilityFriends})
	rid := int64(9)
	w.users[30] = &auth.User{ID: 30, Username: "pal", HomeDomain: "peer.example", RemoteID: &rid}
	w.users[ownerID].Relationships = append(w.users[ownerID].Relationships, 30)
	fed := &fakeFed{fids: map[string][2]any{
		"@1:chat.example":   {int64(ownerID), "chat.example"},
		"@9:peer.example":   {int64(30), "peer.example"},
		"@4:chat.example":   {int64(strangerID), "chat.example"},
		"@99:other.example": {int64(31), "other.example"},
	}}
	w.svc.SetFederation(fed)
	names := func(r *FederatedReply) string {
		var out []string
		for _, c := range r.Connections {
			out = append(out, c.Name)
		}
		return strings.Join(out, ",")
	}
	// The peer's own user, a friend of the owner, sees the friends-only one.
	r, err := w.svc.ForPeer(ctx, "peer.example", FederatedRequest{User: "@1:chat.example", Viewer: "@9:peer.example"})
	if err != nil || names(r) != "a.example,f.example" {
		t.Fatalf("friend over federation: %v %v", r, err)
	}
	// A peer can't ask as one of our users or someone else's: it gets what everyone sees.
	r, _ = w.svc.ForPeer(ctx, "peer.example", FederatedRequest{User: "@1:chat.example", Viewer: "@4:chat.example"})
	if names(r) != "a.example" {
		t.Fatalf("spoofed viewer: %v", names(r))
	}
	// Only this instance's accounts are answered for.
	if _, err := w.svc.ForPeer(ctx, "peer.example", FederatedRequest{User: "@9:peer.example"}); !errors.Is(err, ErrUnknownConnection) {
		t.Fatalf("answered for a remote account: %v", err)
	}
}

func TestPublicPageAndPurge(t *testing.T) {
	ctx := context.Background()
	w := newWorld(t)
	owner := w.user(ownerID)
	_ = w.repo.Put(ctx, &Connection{UserID: ownerID, Provider: ProviderDomain, ExternalID: "a.example", Name: "a.example", Status: StatusVerified, Visibility: VisibilityEveryone})
	_ = w.repo.Put(ctx, &Connection{UserID: ownerID, Provider: ProviderDomain, ExternalID: "s.example", Name: "s.example", Status: StatusVerified, Visibility: VisibilitySpaces})
	_, _ = w.repo.Claim(ctx, ProviderDomain, "a.example", ownerID)
	if _, err := w.svc.Public(ctx, "bryden"); !errors.Is(err, ErrPublicPageOff) {
		t.Fatalf("page off by default: %v", err)
	}
	if _, err := w.svc.SetPublicPage(ctx, owner, true); err != nil {
		t.Fatal(err)
	}
	p, err := w.svc.Public(ctx, "Bryden")
	if err != nil || p.Username != "bryden" || len(p.Connections) != 1 || p.Connections[0].Name != "a.example" {
		t.Fatalf("public page %+v %v", p, err)
	}
	if list, _ := w.svc.EveryoneVisible(ctx, owner); len(list) != 1 {
		t.Fatalf("connections scope sees %v", list)
	}
	if _, err := w.svc.Public(ctx, "ci-bot"); !errors.Is(err, ErrPublicPageOff) {
		t.Fatalf("a bot's page: %v", err)
	}
	n, err := w.svc.PurgeUser(ctx, ownerID)
	if err != nil || n != 2 {
		t.Fatalf("purge %d %v", n, err)
	}
	if list, _ := w.repo.List(ctx, ownerID); len(list) != 0 || len(w.repo.claims) != 0 || w.repo.pages[ownerID] {
		t.Fatalf("left behind: %v %v %v", list, w.repo.claims, w.repo.pages)
	}
}
