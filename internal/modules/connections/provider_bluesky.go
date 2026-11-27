package connections

import (
	"context"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"encoding/base64"
	"encoding/json"
	"errors"
	"net/http"
	"net/url"
	"strings"
	"time"

	"github.com/golang-jwt/jwt/v5"
)

// Bluesky (and any AT Protocol service) through AT Protocol OAuth. Strafe is its own client:
// the client_id is the URL of a metadata document this instance serves
// (/connections/bluesky/client-metadata.json), so nothing is registered anywhere. The flow:
// handle → DID (DNS `_atproto.<handle>` or https://<handle>/.well-known/atproto-did) → DID
// document (the PLC directory, or did:web) → the account's PDS → its authorization server →
// a pushed authorization request with PKCE and a DPoP-bound key → sign-in → the token
// endpoint's `sub` must be the DID resolved at the start. The tokens are DPoP-bound to a key
// that is dropped with the challenge, so they are useless the moment the round trip ends.

const atprotoScope = "atproto"

type blueskyProvider struct {
	f *fetcher
	// apiBase is this API's public base URL (https://chat.example/api), or a loopback http URL
	// in development; "" disables the provider.
	apiBase string
	// plc is the DID PLC directory (https://plc.directory).
	plc string
}

func (blueskyProvider) ID() string { return ProviderBluesky }

func (p blueskyProvider) Enabled() bool { return p.clientID() != "" }

// loopback reports whether the API is a development instance on this machine, which AT
// Protocol OAuth supports with a special `http://localhost` client.
func (p blueskyProvider) loopback() (string, bool) {
	u, err := url.Parse(p.apiBase)
	if err != nil || u.Scheme != "http" {
		return "", false
	}
	host := u.Hostname()
	if host != "localhost" && host != "127.0.0.1" && host != "::1" {
		return "", false
	}
	// The redirect must name the loopback address, not "localhost".
	u.Host = strings.Replace(u.Host, "localhost", "127.0.0.1", 1)
	return strings.TrimRight(u.String(), "/"), true
}

func (p blueskyProvider) redirectURI() string {
	if base, ok := p.loopback(); ok {
		return base + "/connections/bluesky/callback"
	}
	if !isHTTPS(p.apiBase) {
		return ""
	}
	return p.apiBase + "/connections/bluesky/callback"
}

func (p blueskyProvider) clientID() string {
	redirect := p.redirectURI()
	if redirect == "" {
		return ""
	}
	if _, ok := p.loopback(); ok {
		return "http://localhost?redirect_uri=" + url.QueryEscape(redirect) + "&scope=" + atprotoScope
	}
	return p.apiBase + "/connections/bluesky/client-metadata.json"
}

// ClientMetadata is the document behind the client_id.
func (p blueskyProvider) ClientMetadata(clientName, clientURI string) map[string]any {
	doc := map[string]any{
		"client_id":                  p.clientID(),
		"client_name":                clientName,
		"application_type":           "web",
		"grant_types":                []string{"authorization_code"},
		"response_types":             []string{"code"},
		"redirect_uris":              []string{p.redirectURI()},
		"scope":                      atprotoScope,
		"token_endpoint_auth_method": "none",
		"dpop_bound_access_tokens":   true,
	}
	if isHTTPS(clientURI) {
		doc["client_uri"] = clientURI
	}
	return doc
}

// Normalize takes "@alice.bsky.social", "alice.bsky.social" or a DID.
func (blueskyProvider) Normalize(input string) (string, error) {
	s := strings.TrimPrefix(strings.TrimSpace(input), "@")
	if strings.HasPrefix(s, "did:") {
		if (strings.HasPrefix(s, "did:plc:") || strings.HasPrefix(s, "did:web:")) && len(s) <= 2048 && !strings.ContainsAny(s, " /?#") {
			return s, nil
		}
		return "", ErrInvalidIdentifier
	}
	s = strings.TrimPrefix(strings.ToLower(s), "https://bsky.app/profile/")
	return (domainProvider{}).Normalize(s)
}

// ---- resolution -------------------------------------------------------------------------

func (p blueskyProvider) resolveHandle(ctx context.Context, handle string) (string, error) {
	if records, err := p.f.txt(ctx, "_atproto."+handle); err == nil {
		for _, r := range records {
			if did, ok := strings.CutPrefix(strings.TrimSpace(r), "did="); ok && strings.HasPrefix(did, "did:") {
				return did, nil
			}
		}
	}
	body, err := p.f.get(ctx, "https://"+handle+"/.well-known/atproto-did", "text/plain")
	if err != nil {
		return "", err
	}
	did := strings.TrimSpace(string(body))
	if !strings.HasPrefix(did, "did:plc:") && !strings.HasPrefix(did, "did:web:") {
		return "", errors.New("no DID for the handle")
	}
	return did, nil
}

type didDocument struct {
	ID          string   `json:"id"`
	AlsoKnownAs []string `json:"alsoKnownAs"`
	Service     []struct {
		ID              string `json:"id"`
		Type            string `json:"type"`
		ServiceEndpoint string `json:"serviceEndpoint"`
	} `json:"service"`
}

func (p blueskyProvider) resolveDID(ctx context.Context, did string) (*didDocument, error) {
	var u string
	switch {
	case strings.HasPrefix(did, "did:plc:"):
		u = strings.TrimRight(p.plc, "/") + "/" + did
	case strings.HasPrefix(did, "did:web:"):
		host := strings.TrimPrefix(did, "did:web:")
		if strings.Contains(host, ":") {
			return nil, errors.New("did:web with a path is not supported")
		}
		u = "https://" + host + "/.well-known/did.json"
	default:
		return nil, errors.New("unsupported DID method")
	}
	var doc didDocument
	if err := p.f.getJSON(ctx, u, "application/json", &doc); err != nil {
		return nil, err
	}
	if doc.ID != did {
		return nil, errors.New("the DID document is for another DID")
	}
	return &doc, nil
}

func (d *didDocument) pds() string {
	for _, s := range d.Service {
		if (s.ID == "#atproto_pds" || strings.HasSuffix(s.ID, "#atproto_pds")) && s.Type == "AtprotoPersonalDataServer" && isHTTPS(s.ServiceEndpoint) {
			return strings.TrimRight(s.ServiceEndpoint, "/")
		}
	}
	return ""
}

// handle is the document's handle (its first at:// alias), lower case.
func (d *didDocument) handle() string {
	for _, aka := range d.AlsoKnownAs {
		if h, ok := strings.CutPrefix(aka, "at://"); ok && h != "" {
			return strings.ToLower(h)
		}
	}
	return ""
}

type authServer struct {
	Issuer        string   `json:"issuer"`
	PAR           string   `json:"pushed_authorization_request_endpoint"`
	Authorization string   `json:"authorization_endpoint"`
	Token         string   `json:"token_endpoint"`
	DPoPAlgs      []string `json:"dpop_signing_alg_values_supported"`
}

func (p blueskyProvider) authServerFor(ctx context.Context, pds string) (*authServer, error) {
	var res struct {
		AuthorizationServers []string `json:"authorization_servers"`
	}
	if err := p.f.getJSON(ctx, pds+"/.well-known/oauth-protected-resource", "", &res); err != nil {
		return nil, err
	}
	if len(res.AuthorizationServers) == 0 || !isHTTPS(res.AuthorizationServers[0]) {
		return nil, errors.New("no authorization server")
	}
	issuer := strings.TrimRight(res.AuthorizationServers[0], "/")
	var as authServer
	if err := p.f.getJSON(ctx, issuer+"/.well-known/oauth-authorization-server", "", &as); err != nil {
		return nil, err
	}
	if strings.TrimRight(as.Issuer, "/") != issuer || !isHTTPS(as.PAR) || !isHTTPS(as.Authorization) || !isHTTPS(as.Token) {
		return nil, errors.New("authorization server metadata doesn't match")
	}
	return &as, nil
}

// ---- DPoP -------------------------------------------------------------------------------

func newDPoPKey(ch *Challenge) (*ecdsa.PrivateKey, error) {
	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		return nil, err
	}
	d, err := key.Bytes()
	if err != nil {
		return nil, err
	}
	pub, err := key.PublicKey.Bytes() // 0x04 || X || Y
	if err != nil {
		return nil, err
	}
	ch.DPoPD = base64.RawURLEncoding.EncodeToString(d)
	ch.DPoPX = base64.RawURLEncoding.EncodeToString(pub[1:33])
	ch.DPoPY = base64.RawURLEncoding.EncodeToString(pub[33:65])
	return key, nil
}

func dpopKey(ch *Challenge) (*ecdsa.PrivateKey, error) {
	d, err := base64.RawURLEncoding.DecodeString(ch.DPoPD)
	if err != nil {
		return nil, err
	}
	return ecdsa.ParseRawPrivateKey(elliptic.P256(), d)
}

// dpopProof is the DPoP header for one request (RFC 9449): ES256 over htm and htu, with the
// server's nonce when it gave one.
func dpopProof(key *ecdsa.PrivateKey, ch *Challenge, method, target string) (string, error) {
	u, err := url.Parse(target)
	if err != nil {
		return "", err
	}
	u.RawQuery, u.Fragment = "", ""
	claims := jwt.MapClaims{"jti": randomToken(16), "htm": method, "htu": u.String(), "iat": time.Now().Unix()}
	if ch.DPoPNonce != "" {
		claims["nonce"] = ch.DPoPNonce
	}
	t := jwt.NewWithClaims(jwt.SigningMethodES256, claims)
	t.Header["typ"] = "dpop+jwt"
	t.Header["jwk"] = map[string]string{"kty": "EC", "crv": "P-256", "x": ch.DPoPX, "y": ch.DPoPY}
	return t.SignedString(key)
}

// dpopPost posts a form with a DPoP proof, retrying once with the nonce the server asks for
// (`use_dpop_nonce`), and keeps the newest nonce on the challenge.
func (p blueskyProvider) dpopPost(ctx context.Context, ch *Challenge, target string, form url.Values) ([]byte, error) {
	key, err := dpopKey(ch)
	if err != nil {
		return nil, err
	}
	for attempt := 0; ; attempt++ {
		proof, err := dpopProof(key, ch, http.MethodPost, target)
		if err != nil {
			return nil, err
		}
		body, headers, err := p.f.postForm(ctx, target, form, map[string]string{"DPoP": proof})
		if headers != nil {
			if n := headers.Get("DPoP-Nonce"); n != "" {
				ch.DPoPNonce = n
			}
		}
		if err == nil {
			return body, nil
		}
		var se *StatusError
		var oe struct {
			Error string `json:"error"`
		}
		if attempt == 0 && errors.As(err, &se) && (se.Status == http.StatusBadRequest || se.Status == http.StatusUnauthorized) &&
			json.Unmarshal(body, &oe) == nil && oe.Error == "use_dpop_nonce" {
			continue
		}
		if json.Unmarshal(body, &oe) == nil && (oe.Error == "access_denied" || oe.Error == "invalid_grant") {
			return nil, ErrDenied
		}
		return nil, err
	}
}

// ---- the flow ---------------------------------------------------------------------------

func (p blueskyProvider) Authorize(ctx context.Context, ch *Challenge) (string, error) {
	did, handle := ch.Identifier, ""
	if !strings.HasPrefix(did, "did:") {
		handle = did
		var err error
		if did, err = p.resolveHandle(ctx, handle); err != nil {
			return "", &ProofError{Reason: "not_found"}
		}
	}
	doc, err := p.resolveDID(ctx, did)
	if err != nil {
		return "", &ProofError{Reason: "unreachable"}
	}
	// The handle must point at the DID and the DID back at the handle.
	if handle != "" && doc.handle() != handle {
		return "", &ProofError{Reason: "mismatch"}
	}
	pds := doc.pds()
	if pds == "" {
		return "", &ProofError{Reason: "not_found"}
	}
	as, err := p.authServerFor(ctx, pds)
	if err != nil {
		return "", &ProofError{Reason: "unreachable"}
	}
	if _, err := newDPoPKey(ch); err != nil {
		return "", err
	}
	verifier, challenge := pkce()
	ch.Verifier, ch.DID, ch.Issuer, ch.TokenEndpoint = verifier, did, strings.TrimRight(as.Issuer, "/"), as.Token
	if handle == "" {
		handle = doc.handle()
	}
	ch.Identifier = handle
	form := url.Values{
		"client_id":             {p.clientID()},
		"redirect_uri":          {p.redirectURI()},
		"response_type":         {"code"},
		"scope":                 {atprotoScope},
		"state":                 {ch.State},
		"code_challenge":        {challenge},
		"code_challenge_method": {"S256"},
	}
	if handle != "" {
		form.Set("login_hint", handle)
	}
	body, err := p.dpopPost(ctx, ch, as.PAR, form)
	if err != nil {
		return "", &ProofError{Reason: "unreachable"}
	}
	var par struct {
		RequestURI string `json:"request_uri"`
	}
	if err := json.Unmarshal(body, &par); err != nil || par.RequestURI == "" {
		return "", &ProofError{Reason: "unreachable"}
	}
	q := url.Values{"client_id": {p.clientID()}, "request_uri": {par.RequestURI}}
	return as.Authorization + "?" + q.Encode(), nil
}

func (p blueskyProvider) Exchange(ctx context.Context, ch *Challenge, query url.Values) (*Identity, error) {
	if query.Get("error") != "" || query.Get("code") == "" {
		return nil, ErrDenied
	}
	if strings.TrimRight(query.Get("iss"), "/") != ch.Issuer {
		return nil, errors.New("bluesky: the callback came from another authorization server")
	}
	form := url.Values{
		"grant_type":    {"authorization_code"},
		"code":          {query.Get("code")},
		"redirect_uri":  {p.redirectURI()},
		"client_id":     {p.clientID()},
		"code_verifier": {ch.Verifier},
	}
	body, err := p.dpopPost(ctx, ch, ch.TokenEndpoint, form)
	if err != nil {
		return nil, err
	}
	var tok struct {
		Sub   string `json:"sub"`
		Scope string `json:"scope"`
	}
	if err := json.Unmarshal(body, &tok); err != nil {
		return nil, err
	}
	// The account that signed in must be the one the handle named.
	if tok.Sub == "" || tok.Sub != ch.DID {
		return nil, &ProofError{Reason: "mismatch"}
	}
	handle := ch.Identifier
	link := ""
	if handle != "" {
		link = "https://bsky.app/profile/" + handle
	}
	name := handle
	if name == "" {
		name = ch.DID
	}
	return &Identity{ExternalID: ch.DID, Name: name, URL: link, Method: MethodATProto}, nil
}
