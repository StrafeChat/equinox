package sso

import (
	"context"
	"crypto/rand"
	"crypto/rsa"
	"crypto/sha256"
	"encoding/base64"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"sync"
	"testing"
	"time"

	jose "github.com/go-jose/go-jose/v4"

	"github.com/StrafeChat/equinox/internal/config"
	"github.com/StrafeChat/equinox/internal/modules/auth"
)

// ---------------------------------------------------------------- fake provider ----

type idpUser struct {
	sub, email, username string
	verified             *bool
}

type authz struct {
	user      idpUser
	nonce     string
	challenge string
}

// fakeIdP is an OpenID Connect provider good enough for go-oidc: discovery, JWKS, a token
// endpoint that checks PKCE, and userinfo.
type fakeIdP struct {
	t   *testing.T
	srv *httptest.Server
	key *rsa.PrivateKey

	mu     sync.Mutex
	codes  map[string]authz
	tokens map[string]idpUser
	// tamper hooks
	nonceOverride   string
	userinfoSubject string
	authTime        int64
}

func newFakeIdP(t *testing.T) *fakeIdP {
	key, err := rsa.GenerateKey(rand.Reader, 2048)
	if err != nil {
		t.Fatal(err)
	}
	f := &fakeIdP{t: t, key: key, codes: map[string]authz{}, tokens: map[string]idpUser{}}
	mux := http.NewServeMux()
	mux.HandleFunc("/.well-known/openid-configuration", func(w http.ResponseWriter, r *http.Request) {
		base := f.srv.URL
		_ = json.NewEncoder(w).Encode(map[string]any{
			"issuer":                                base,
			"authorization_endpoint":                base + "/authorize",
			"token_endpoint":                        base + "/token",
			"jwks_uri":                              base + "/jwks",
			"userinfo_endpoint":                     base + "/userinfo",
			"id_token_signing_alg_values_supported": []string{"RS256"},
		})
	})
	mux.HandleFunc("/jwks", func(w http.ResponseWriter, r *http.Request) {
		_ = json.NewEncoder(w).Encode(jose.JSONWebKeySet{Keys: []jose.JSONWebKey{{Key: &key.PublicKey, KeyID: "k1", Algorithm: "RS256", Use: "sig"}}})
	})
	mux.HandleFunc("/token", func(w http.ResponseWriter, r *http.Request) {
		_ = r.ParseForm()
		f.mu.Lock()
		a, ok := f.codes[r.Form.Get("code")]
		delete(f.codes, r.Form.Get("code"))
		f.mu.Unlock()
		sum := sha256.Sum256([]byte(r.Form.Get("code_verifier")))
		if !ok || base64.RawURLEncoding.EncodeToString(sum[:]) != a.challenge {
			w.WriteHeader(http.StatusBadRequest)
			_, _ = w.Write([]byte(`{"error":"invalid_grant"}`))
			return
		}
		access := "at-" + a.user.sub + "-" + r.Form.Get("code")
		f.mu.Lock()
		f.tokens[access] = a.user
		f.mu.Unlock()
		nonce := a.nonce
		if f.nonceOverride != "" {
			nonce = f.nonceOverride
		}
		claims := map[string]any{
			"iss": f.srv.URL, "sub": a.user.sub, "aud": "strafe", "nonce": nonce,
			"iat": time.Now().Unix(), "exp": time.Now().Add(5 * time.Minute).Unix(),
			"preferred_username": a.user.username,
		}
		if f.authTime != 0 {
			claims["auth_time"] = f.authTime
		}
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(map[string]any{
			"access_token": access, "token_type": "Bearer", "expires_in": 300,
			"id_token": f.sign(claims),
		})
	})
	mux.HandleFunc("/userinfo", func(w http.ResponseWriter, r *http.Request) {
		f.mu.Lock()
		u, ok := f.tokens[strings.TrimPrefix(r.Header.Get("Authorization"), "Bearer ")]
		f.mu.Unlock()
		if !ok {
			w.WriteHeader(http.StatusUnauthorized)
			return
		}
		sub := u.sub
		if f.userinfoSubject != "" {
			sub = f.userinfoSubject
		}
		body := map[string]any{"sub": sub, "email": u.email}
		if u.verified != nil {
			body["email_verified"] = *u.verified
		}
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(body)
	})
	f.srv = httptest.NewServer(mux)
	t.Cleanup(f.srv.Close)
	return f
}

func (f *fakeIdP) sign(claims map[string]any) string {
	signer, err := jose.NewSigner(jose.SigningKey{Algorithm: jose.RS256, Key: f.key}, (&jose.SignerOptions{}).WithHeader("kid", "k1"))
	if err != nil {
		f.t.Fatal(err)
	}
	payload, _ := json.Marshal(claims)
	obj, err := signer.Sign(payload)
	if err != nil {
		f.t.Fatal(err)
	}
	s, _ := obj.CompactSerialize()
	return s
}

// authorize plays the person signing in at the provider: it returns the code the provider
// would redirect back with.
func (f *fakeIdP) authorize(authURL string, u idpUser) string {
	q, err := url.Parse(authURL)
	if err != nil {
		f.t.Fatal(err)
	}
	v := q.Query()
	if v.Get("code_challenge_method") != "S256" || v.Get("redirect_uri") != "https://chat.example/auth/sso/callback" {
		f.t.Fatalf("bad authorization request %s", authURL)
	}
	code := "code-" + randomHex(8)
	f.mu.Lock()
	f.codes[code] = authz{user: u, nonce: v.Get("nonce"), challenge: v.Get("code_challenge")}
	f.mu.Unlock()
	return code
}

// ------------------------------------------------------------------ fake accounts ----

type fakeAccounts struct {
	mu     sync.Mutex
	byID   map[int64]*auth.User
	next   int64
	mfa    map[int64]bool
	banned map[int64]bool
	// beforeClaim runs once everything about a registration checked out, createErr is what
	// storing the account then answers.
	beforeClaim func()
	createErr   error
}

func newFakeAccounts() *fakeAccounts {
	return &fakeAccounts{byID: map[int64]*auth.User{}, next: 100, mfa: map[int64]bool{}, banned: map[int64]bool{}}
}

func (a *fakeAccounts) add(email, username, hash string, verified bool) *auth.User {
	a.mu.Lock()
	defer a.mu.Unlock()
	a.next++
	u := &auth.User{ID: a.next, Email: email, Username: username, PasswordHash: hash, VerifiedEmail: verified}
	a.byID[u.ID] = u
	return u
}

func (a *fakeAccounts) GetByID(_ context.Context, id int64) (*auth.User, error) {
	a.mu.Lock()
	defer a.mu.Unlock()
	return a.byID[id], nil
}

func (a *fakeAccounts) GetByEmail(_ context.Context, email string) (*auth.User, error) {
	a.mu.Lock()
	defer a.mu.Unlock()
	for _, u := range a.byID {
		if strings.EqualFold(u.Email, email) {
			return u, nil
		}
	}
	return nil, nil
}

func (a *fakeAccounts) UsernameTaken(_ context.Context, name string) (bool, error) {
	a.mu.Lock()
	defer a.mu.Unlock()
	for _, u := range a.byID {
		if strings.EqualFold(u.Username, name) {
			return true, nil
		}
	}
	return false, nil
}

func (a *fakeAccounts) SignInExternal(_ context.Context, u *auth.User, _, _ string) (*auth.LoginResult, error) {
	if a.banned[u.ID] {
		return nil, &auth.BannedError{Reason: "spam"}
	}
	if a.mfa[u.ID] {
		return &auth.LoginResult{User: u, MFA: &auth.MFAChallenge{Token: "mfa"}}, nil
	}
	return &auth.LoginResult{User: u, Token: "session-for-" + u.Username}, nil
}

func (a *fakeAccounts) RegisterExternal(ctx context.Context, in auth.ExternalRegisterInput) (*auth.User, error) {
	if t, _ := a.UsernameTaken(ctx, in.Username); t {
		return nil, auth.ErrUsernameTaken
	}
	if a.beforeClaim != nil {
		a.beforeClaim()
	}
	a.mu.Lock()
	next := a.next + 1 // what add hands out
	a.mu.Unlock()
	if err := in.Claim(ctx, next); err != nil {
		in.Release(ctx, next)
		return nil, err
	}
	if a.createErr != nil {
		in.Release(ctx, next)
		return nil, a.createErr
	}
	return a.add(in.Email, in.Username, "", true), nil
}

func (a *fakeAccounts) LoginLinkingSSO(context.Context, string, string, string, string) (*auth.LoginResult, error) {
	return nil, errors.New("not used")
}

// --------------------------------------------------------------------- harness ----

type harness struct {
	idp   *fakeIdP
	svc   *Service
	accts *fakeAccounts
	repo  *MemoryRepository
	cfg   *config.Config
}

func newHarness(t *testing.T, tweak func(*config.SSOConfig)) *harness {
	idp := newFakeIdP(t)
	cfg := &config.Config{App: config.AppConfig{WebURL: "https://chat.example"}}
	cfg.SSO = config.SSOConfig{
		Mode: config.SSOModeOptional, Issuer: idp.srv.URL, ClientID: "strafe", ClientSecret: "secret",
		Scopes: []string{"openid", "email", "profile"}, AutoRegister: true,
	}
	if tweak != nil {
		tweak(&cfg.SSO)
	}
	accts := newFakeAccounts()
	repo := NewMemoryRepository()
	svc := NewService(cfg, repo, NewMemoryStore(), accts, accts, idp.srv.Client())
	return &harness{idp: idp, svc: svc, accts: accts, repo: repo, cfg: cfg}
}

var yes, no = true, false

func person(sub, email string) idpUser {
	return idpUser{sub: sub, email: email, username: "Ada Lovelace", verified: &yes}
}

// roundTrip is one whole sign-in: start, the provider, complete.
func (h *harness) roundTrip(t *testing.T, intent string, userID int64, u idpUser) (*Outcome, error) {
	t.Helper()
	ctx := context.Background()
	start, err := h.svc.Start(ctx, StartInput{Client: "web", Intent: intent}, userID)
	if err != nil {
		t.Fatalf("start: %v", err)
	}
	code := h.idp.authorize(start.AuthorizationURL, u)
	return h.svc.Complete(ctx, CompleteInput{Code: code, State: start.State, ClientBinding: start.ClientBinding}, userID, "1.2.3.4", "test")
}

// ----------------------------------------------------------------------- tests ----

func TestNewPersonRegistersThenSignsIn(t *testing.T) {
	h := newHarness(t, nil)
	h.accts.add("other@example.org", "Ada_Lovelace", "hash", true) // the suggestion must skip this

	out, err := h.roundTrip(t, "", 0, person("sub-1", "ada@example.org"))
	if err != nil {
		t.Fatal(err)
	}
	if out.Kind != OutcomeRegister || out.Email != "ada@example.org" || out.SuggestedUsername != "Ada_Lovelace2" {
		t.Fatalf("got %+v", out)
	}
	ctx := context.Background()
	if _, err := h.svc.Register(ctx, RegisterInput{Ticket: out.Ticket, Username: "ada", DateOfBirth: time.Now().AddDate(-12, 0, 0)}, "", ""); !errors.Is(err, ErrBirthdate) {
		t.Fatalf("a 12-year-old: %v", err)
	}
	if _, err := h.svc.Register(ctx, RegisterInput{Ticket: out.Ticket, Username: "Ada_Lovelace", DateOfBirth: time.Date(1990, 1, 1, 0, 0, 0, 0, time.UTC)}, "", ""); !errors.Is(err, auth.ErrUsernameTaken) {
		t.Fatalf("taken username: %v", err)
	}
	// The ticket survived the refused username.
	res, err := h.svc.Register(ctx, RegisterInput{Ticket: out.Ticket, Username: "ada", DateOfBirth: time.Date(1990, 1, 1, 0, 0, 0, 0, time.UTC)}, "", "")
	if err != nil || res.Token != "session-for-ada" {
		t.Fatalf("register: %+v %v", res, err)
	}
	if _, err := h.svc.Register(ctx, RegisterInput{Ticket: out.Ticket, Username: "ada2", DateOfBirth: time.Date(1990, 1, 1, 0, 0, 0, 0, time.UTC)}, "", ""); !errors.Is(err, ErrTicketInvalid) {
		t.Fatalf("ticket reused: %v", err)
	}
	u, _ := h.accts.GetByEmail(ctx, "ada@example.org")
	if !u.VerifiedEmail || u.PasswordHash != "" {
		t.Fatalf("account %+v", u)
	}

	out, err = h.roundTrip(t, "", 0, person("sub-1", "ada@example.org"))
	if err != nil || out.Kind != OutcomeSession || out.Login.Token != "session-for-ada" {
		t.Fatalf("second sign-in: %+v %v", out, err)
	}
}

func TestStateIsBoundAndSingleUse(t *testing.T) {
	h := newHarness(t, nil)
	ctx := context.Background()
	start, err := h.svc.Start(ctx, StartInput{Client: "web"}, 0)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.HasPrefix(start.State, "w.l.0.") {
		t.Fatalf("state %q", start.State)
	}
	code := h.idp.authorize(start.AuthorizationURL, person("s", "a@example.org"))
	// Someone else's browser: right code and state, no binding. The state is spent either way.
	if _, err := h.svc.Complete(ctx, CompleteInput{Code: code, State: start.State, ClientBinding: "nope"}, 0, "", ""); !errors.Is(err, ErrStateInvalid) {
		t.Fatalf("wrong binding: %v", err)
	}
	if _, err := h.svc.Complete(ctx, CompleteInput{Code: code, State: start.State, ClientBinding: start.ClientBinding}, 0, "", ""); !errors.Is(err, ErrStateInvalid) {
		t.Fatalf("reused state: %v", err)
	}
}

func TestDesktopNeedsALoopbackPort(t *testing.T) {
	h := newHarness(t, nil)
	ctx := context.Background()
	if _, err := h.svc.Start(ctx, StartInput{Client: "desktop"}, 0); !errors.Is(err, ErrBadRequest) {
		t.Fatalf("no port: %v", err)
	}
	start, err := h.svc.Start(ctx, StartInput{Client: "desktop", LoopbackPort: 53682}, 0)
	if err != nil || !strings.HasPrefix(start.State, "d.l.53682.") {
		t.Fatalf("%+v %v", start, err)
	}
	if _, err := h.svc.Start(ctx, StartInput{Client: "web", Intent: "reauth"}, 0); !errors.Is(err, ErrBadRequest) {
		t.Fatalf("reauth without a session: %v", err)
	}
}

func TestExistingAccountLinksWithItsPassword(t *testing.T) {
	h := newHarness(t, nil)
	ctx := context.Background()
	existing := h.accts.add("ada@example.org", "ada", "hash", true)

	out, err := h.roundTrip(t, "", 0, person("sub-1", "ADA@example.org"))
	if err != nil || out.Kind != OutcomeLink || out.Email != "ada@example.org" {
		t.Fatalf("got %+v %v", out, err)
	}
	if ok, _ := h.svc.LinkTicketValid(ctx, out.Ticket); !ok {
		t.Fatal("link ticket should be valid for /auth/login")
	}
	if _, err := h.svc.LinkWithTicket(ctx, existing.ID, out.Ticket); err != nil {
		t.Fatal(err)
	}
	if ok, _ := h.svc.LinkTicketValid(ctx, out.Ticket); ok {
		t.Fatal("link ticket is single use")
	}
	out, err = h.roundTrip(t, "", 0, person("sub-1", "ada@example.org"))
	if err != nil || out.Kind != OutcomeSession {
		t.Fatalf("after linking: %+v %v", out, err)
	}
	// Second factor: the account's own, asked for after SSO too.
	h.accts.mfa[existing.ID] = true
	out, err = h.roundTrip(t, "", 0, person("sub-1", "ada@example.org"))
	if err != nil || out.Kind != OutcomeMFA {
		t.Fatalf("with 2FA: %+v %v", out, err)
	}
}

func TestLinkByVerifiedEmailWhenTheOperatorAllowsIt(t *testing.T) {
	h := newHarness(t, func(c *config.SSOConfig) { c.LinkVerifiedEmail = true })
	h.accts.add("ada@example.org", "ada", "hash", true)
	out, err := h.roundTrip(t, "", 0, person("sub-1", "ada@example.org"))
	if err != nil || out.Kind != OutcomeSession {
		t.Fatalf("%+v %v", out, err)
	}
	// An unverified local address is not matched: the password is needed.
	h.accts.add("bob@example.org", "bob", "hash", false)
	out, err = h.roundTrip(t, "", 0, person("sub-2", "bob@example.org"))
	if err != nil || out.Kind != OutcomeLink {
		t.Fatalf("%+v %v", out, err)
	}
}

func TestEmailRules(t *testing.T) {
	h := newHarness(t, func(c *config.SSOConfig) { c.AllowedEmailDomains = []string{"example.org"} })
	u := person("s1", "a@example.org")
	u.verified = &no
	if _, err := h.roundTrip(t, "", 0, u); !errors.Is(err, ErrEmailMissing) {
		t.Fatalf("unverified: %v", err)
	}
	u.verified = nil
	if _, err := h.roundTrip(t, "", 0, u); !errors.Is(err, ErrEmailMissing) {
		t.Fatalf("no email_verified claim: %v", err)
	}
	if _, err := h.roundTrip(t, "", 0, person("s2", "a@evil.example")); !errors.Is(err, ErrEmailDomain) {
		t.Fatalf("other domain: %v", err)
	}
	if out, err := h.roundTrip(t, "", 0, person("s3", "a@team.example.org")); err != nil || out.Kind != OutcomeRegister {
		t.Fatalf("subdomain: %+v %v", out, err)
	}

	h = newHarness(t, func(c *config.SSOConfig) { c.AssumeEmailVerified = true })
	u.verified = nil
	if out, err := h.roundTrip(t, "", 0, u); err != nil || out.Kind != OutcomeRegister {
		t.Fatalf("assumed verified: %+v %v", out, err)
	}
}

func TestNoAutoRegister(t *testing.T) {
	h := newHarness(t, func(c *config.SSOConfig) { c.AutoRegister = false })
	if _, err := h.roundTrip(t, "", 0, person("s", "a@example.org")); !errors.Is(err, ErrNoAccount) {
		t.Fatal(err)
	}
}

func TestProviderTampering(t *testing.T) {
	h := newHarness(t, nil)
	h.idp.nonceOverride = "replayed"
	if _, err := h.roundTrip(t, "", 0, person("s", "a@example.org")); !errors.Is(err, ErrProvider) {
		t.Fatalf("wrong nonce: %v", err)
	}
	h.idp.nonceOverride = ""
	h.idp.userinfoSubject = "someone-else"
	if _, err := h.roundTrip(t, "", 0, person("s", "a@example.org")); !errors.Is(err, ErrProvider) {
		t.Fatalf("userinfo for another subject: %v", err)
	}
}

func TestReauthGivesAStepUpTokenForTheLinkedAccountOnly(t *testing.T) {
	h := newHarness(t, nil)
	ctx := context.Background()
	ada := h.accts.add("ada@example.org", "ada", "", true)
	bob := h.accts.add("bob@example.org", "bob", "hash", true)
	if _, err := h.repo.Claim(ctx, h.cfg.SSO.Issuer, "sub-ada", ada.ID, time.Now()); err != nil {
		t.Fatal(err)
	}
	h.idp.authTime = time.Now().Unix()
	out, err := h.roundTrip(t, "reauth", ada.ID, person("sub-ada", "ada@example.org"))
	if err != nil || out.Kind != OutcomeStepUp || !strings.HasPrefix(out.Ticket, auth.SSOStepUpPrefix) {
		t.Fatalf("%+v %v", out, err)
	}
	if ok, _ := h.svc.VerifyStepUp(ctx, ada.ID, out.Ticket); !ok {
		t.Fatal("token should work for its account")
	}
	if ok, _ := h.svc.VerifyStepUp(ctx, bob.ID, out.Ticket); ok {
		t.Fatal("token must not work for another account")
	}
	// Someone else's identity at the provider is no re-authentication of this account.
	if _, err := h.roundTrip(t, "reauth", ada.ID, person("sub-bob", "bob@example.org")); !errors.Is(err, ErrIdentityMismatch) {
		t.Fatalf("other identity: %v", err)
	}
	// A provider that answers prompt=login with an old sign-in.
	h.idp.authTime = time.Now().Add(-time.Hour).Unix()
	if _, err := h.roundTrip(t, "reauth", ada.ID, person("sub-ada", "ada@example.org")); !errors.Is(err, ErrProvider) {
		t.Fatalf("stale auth_time: %v", err)
	}
	// A reauth started by ada cannot be finished by bob's session.
	start, _ := h.svc.Start(ctx, StartInput{Client: "web", Intent: "reauth"}, ada.ID)
	code := h.idp.authorize(start.AuthorizationURL, person("sub-ada", "ada@example.org"))
	if _, err := h.svc.Complete(ctx, CompleteInput{Code: code, State: start.State, ClientBinding: start.ClientBinding}, bob.ID, "", ""); !errors.Is(err, ErrWrongAccount) {
		t.Fatalf("other session: %v", err)
	}
}

func TestLinkFromSettingsAndUnlink(t *testing.T) {
	h := newHarness(t, nil)
	ctx := context.Background()
	ada := h.accts.add("ada@example.org", "ada", "hash", true)
	bob := h.accts.add("bob@example.org", "bob", "hash", true)
	out, err := h.roundTrip(t, "link", ada.ID, person("sub-x", "whatever@example.org"))
	if err != nil || out.Kind != OutcomeLinked {
		t.Fatalf("%+v %v", out, err)
	}
	if _, err := h.roundTrip(t, "link", bob.ID, person("sub-x", "whatever@example.org")); !errors.Is(err, ErrIdentityTaken) {
		t.Fatalf("taken: %v", err)
	}
	if _, err := h.roundTrip(t, "link", ada.ID, person("sub-y", "y@example.org")); !errors.Is(err, ErrAlreadyLinked) {
		t.Fatalf("second identity: %v", err)
	}
	st, _ := h.svc.Status(ctx, ada)
	if !st.Linked || !st.HasPassword {
		t.Fatalf("status %+v", st)
	}
	if err := h.svc.Unlink(ctx, ada); err != nil {
		t.Fatal(err)
	}
	// No password: SSO is the only way in, so it stays.
	carol := h.accts.add("carol@example.org", "carol", "", true)
	if _, err := h.roundTrip(t, "link", carol.ID, person("sub-c", "carol@example.org")); err != nil {
		t.Fatal(err)
	}
	if err := h.svc.Unlink(ctx, carol); !errors.Is(err, ErrUnlinkNoPassword) {
		t.Fatalf("no password: %v", err)
	}
	h.svc.cfg.Mode = config.SSOModeRequired
	if err := h.svc.Unlink(ctx, ada); !errors.Is(err, ErrUnlinkRequired) {
		t.Fatalf("required: %v", err)
	}
}

func TestDeletionReleasesOrBlocks(t *testing.T) {
	h := newHarness(t, nil)
	ctx := context.Background()
	ada := h.accts.add("ada@example.org", "ada", "", true)
	_, _ = h.repo.Claim(ctx, h.cfg.SSO.Issuer, "sub-ada", ada.ID, time.Now())
	bob := h.accts.add("bob@example.org", "bob", "", true)
	_, _ = h.repo.Claim(ctx, h.cfg.SSO.Issuer, "sub-bob", bob.ID, time.Now())

	// Deleted by themselves: the identity is free, and signing in again starts afresh.
	if err := h.svc.PurgeUser(ctx, ada.ID, false); err != nil {
		t.Fatal(err)
	}
	delete(h.accts.byID, ada.ID)
	if out, err := h.roundTrip(t, "", 0, person("sub-ada", "ada@example.org")); err != nil || out.Kind != OutcomeRegister {
		t.Fatalf("released: %+v %v", out, err)
	}
	// Banned, then deleted by an administrator: no way back in through the provider.
	if err := h.svc.PurgeUser(ctx, bob.ID, true); err != nil {
		t.Fatal(err)
	}
	delete(h.accts.byID, bob.ID)
	if _, err := h.roundTrip(t, "", 0, person("sub-bob", "bob@example.org")); !errors.Is(err, ErrIdentityBlocked) {
		t.Fatalf("blocked: %v", err)
	}
	// An account whose deletion never released its identity (a crash mid-way).
	carol := h.accts.add("carol@example.org", "carol", "", true)
	_, _ = h.repo.Claim(ctx, h.cfg.SSO.Issuer, "sub-carol", carol.ID, time.Now().Add(-2*registeringFor))
	delete(h.accts.byID, carol.ID)
	if out, err := h.roundTrip(t, "", 0, person("sub-carol", "carol@example.org")); err != nil || out.Kind != OutcomeRegister {
		t.Fatalf("orphan: %+v %v", out, err)
	}
}

// A registration that does not get its identity must not leave an account behind: it would hold
// the email and the username, and nobody could sign in to it.
func TestRegistrationWithoutItsIdentityCreatesNothing(t *testing.T) {
	ctx := context.Background()
	in := func(ticket string) RegisterInput {
		return RegisterInput{Ticket: ticket, Username: "ada", DateOfBirth: time.Date(1990, 1, 1, 0, 0, 0, 0, time.UTC)}
	}
	ticketFor := func(h *harness) string {
		out, err := h.roundTrip(t, "", 0, person("sub-1", "ada@example.org"))
		if err != nil || out.Kind != OutcomeRegister {
			t.Fatalf("%+v %v", out, err)
		}
		return out.Ticket
	}

	t.Run("another registration got there first", func(t *testing.T) {
		h := newHarness(t, nil)
		ticket := ticketFor(h)
		h.accts.beforeClaim = func() { _, _ = h.repo.Claim(ctx, h.cfg.SSO.Issuer, "sub-1", 7, time.Now()) }
		if _, err := h.svc.Register(ctx, in(ticket), "", ""); !errors.Is(err, ErrIdentityTaken) {
			t.Fatal(err)
		}
		if len(h.accts.byID) != 0 {
			t.Fatalf("an account was left behind: %+v", h.accts.byID)
		}
		if id, _ := h.repo.Get(ctx, h.cfg.SSO.Issuer, "sub-1"); id == nil || id.UserID != 7 {
			t.Fatalf("the winner lost its identity: %+v", id)
		}
	})
	t.Run("the account could not be stored", func(t *testing.T) {
		h := newHarness(t, nil)
		ticket := ticketFor(h)
		h.accts.createErr = auth.ErrEmailInUse
		if _, err := h.svc.Register(ctx, in(ticket), "", ""); !errors.Is(err, auth.ErrEmailInUse) {
			t.Fatal(err)
		}
		if id, _ := h.repo.Get(ctx, h.cfg.SSO.Issuer, "sub-1"); id != nil {
			t.Fatalf("the identity stayed claimed: %+v", id)
		}
		// Nothing is used up: the same ticket works once the reason is gone.
		h.accts.createErr = nil
		if res, err := h.svc.Register(ctx, in(ticket), "", ""); err != nil || res.Token == "" {
			t.Fatalf("%+v %v", res, err)
		}
	})
	t.Run("a sign-in while the account is being stored", func(t *testing.T) {
		h := newHarness(t, nil)
		now := time.Now()
		h.svc.now = func() time.Time { return now }
		_, _ = h.repo.Claim(ctx, h.cfg.SSO.Issuer, "sub-1", 7, now)
		if _, err := h.roundTrip(t, "", 0, person("sub-1", "ada@example.org")); !errors.Is(err, ErrRegistering) {
			t.Fatal(err)
		}
		if id, _ := h.repo.Get(ctx, h.cfg.SSO.Issuer, "sub-1"); id == nil {
			t.Fatal("the identity was taken from an account being created")
		}
		// Registering it stopped half-way: a minute later the person starts afresh.
		now = now.Add(registeringFor + time.Second)
		if out, err := h.roundTrip(t, "", 0, person("sub-1", "ada@example.org")); err != nil || out.Kind != OutcomeRegister {
			t.Fatalf("%+v %v", out, err)
		}
	})
}

func TestBannedAccountIsRefused(t *testing.T) {
	h := newHarness(t, nil)
	ctx := context.Background()
	ada := h.accts.add("ada@example.org", "ada", "", true)
	_, _ = h.repo.Claim(ctx, h.cfg.SSO.Issuer, "sub-ada", ada.ID, time.Now())
	h.accts.banned[ada.ID] = true
	var banned *auth.BannedError
	if _, err := h.roundTrip(t, "", 0, person("sub-ada", "ada@example.org")); !errors.As(err, &banned) {
		t.Fatal(err)
	}
}

func TestUnreachableProvider(t *testing.T) {
	cfg := &config.Config{App: config.AppConfig{WebURL: "https://chat.example"}}
	cfg.SSO = config.SSOConfig{Mode: config.SSOModeOptional, Issuer: "http://127.0.0.1:1", ClientID: "x"}
	svc := NewService(cfg, NewMemoryRepository(), NewMemoryStore(), newFakeAccounts(), newFakeAccounts(), nil)
	if _, err := svc.Start(context.Background(), StartInput{Client: "web"}, 0); !errors.Is(err, ErrUnavailable) {
		t.Fatal(err)
	}
}

func TestSuggestUsername(t *testing.T) {
	for in, want := range map[string]string{
		"Ada Lovelace":          "Ada_Lovelace",
		"  jun@example.org":     "jun",
		"émile zola":            "mile_zola",
		"x":                     "",
		"..__name__..":          "name",
		strings.Repeat("a", 40): strings.Repeat("a", 32),
	} {
		if got := suggestUsername(context.Background(), nil, in); got != want {
			t.Errorf("%q: got %q, want %q", in, got, want)
		}
	}
	if got := suggestUsername(context.Background(), nil, "", "x", "fallback@example.org"); got != "fallback" {
		t.Errorf("fallback: %q", got)
	}
}
