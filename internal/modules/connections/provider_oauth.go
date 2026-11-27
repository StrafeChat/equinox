package connections

import (
	"context"
	"crypto/sha256"
	"encoding/base64"
	"encoding/json"
	"errors"
	"net/http"
	"net/url"
	"strconv"
	"strings"
)

// oauthProvider is a classic OAuth2 provider run with the operator's own app: authorization
// code + PKCE, the identity read once with the token, and the token revoked (best effort) and
// dropped. GitHub and Discord.
type oauthProvider struct {
	f            *fetcher
	id           string
	clientID     string
	clientSecret string
	redirectURI  string
	authorizeURL string
	tokenURL     string
	userURL      string
	scope        string
	// extra authorize parameters.
	extra url.Values
	// identity reads the provider's user object.
	identity func(body []byte) (*Identity, error)
	// revoke drops the token at the provider, best effort; nil when it can't be done.
	revoke func(ctx context.Context, p *oauthProvider, token string)
}

func (p *oauthProvider) ID() string { return p.id }
func (p *oauthProvider) Enabled() bool {
	return p.clientID != "" && p.clientSecret != "" && p.redirectURI != ""
}
func (p *oauthProvider) Normalize(string) (string, error) { return "", nil }

// pkce returns a verifier and its S256 challenge.
func pkce() (verifier, challenge string) {
	verifier = randomToken(32)
	sum := sha256.Sum256([]byte(verifier))
	return verifier, base64.RawURLEncoding.EncodeToString(sum[:])
}

func (p *oauthProvider) Authorize(_ context.Context, ch *Challenge) (string, error) {
	verifier, challenge := pkce()
	ch.Verifier = verifier
	q := url.Values{
		"response_type":         {"code"},
		"client_id":             {p.clientID},
		"redirect_uri":          {p.redirectURI},
		"state":                 {ch.State},
		"code_challenge":        {challenge},
		"code_challenge_method": {"S256"},
	}
	if p.scope != "" {
		q.Set("scope", p.scope)
	}
	for k, v := range p.extra {
		q[k] = v
	}
	return p.authorizeURL + "?" + q.Encode(), nil
}

func (p *oauthProvider) Exchange(ctx context.Context, ch *Challenge, query url.Values) (*Identity, error) {
	if query.Get("error") != "" {
		return nil, ErrDenied
	}
	code := query.Get("code")
	if code == "" {
		return nil, ErrDenied
	}
	form := url.Values{
		"grant_type":    {"authorization_code"},
		"code":          {code},
		"redirect_uri":  {p.redirectURI},
		"client_id":     {p.clientID},
		"client_secret": {p.clientSecret},
		"code_verifier": {ch.Verifier},
	}
	body, _, err := p.f.postForm(ctx, p.tokenURL, form, nil)
	if err != nil {
		return nil, err
	}
	var tok struct {
		AccessToken string `json:"access_token"`
		Error       string `json:"error"`
	}
	if err := json.Unmarshal(body, &tok); err != nil || tok.AccessToken == "" {
		return nil, ErrDenied
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, p.userURL, nil)
	if err != nil {
		return nil, err
	}
	req.Header.Set("Authorization", "Bearer "+tok.AccessToken)
	req.Header.Set("Accept", "application/json")
	userBody, _, err := p.f.do(req)
	if p.revoke != nil {
		p.revoke(ctx, p, tok.AccessToken)
	}
	if err != nil {
		return nil, err
	}
	id, err := p.identity(userBody)
	if err != nil {
		return nil, err
	}
	id.Method = MethodOAuth
	return id, nil
}

// newGitHub is GitHub with no scopes: the public profile only.
func newGitHub(f *fetcher, clientID, secret, redirectURI string) *oauthProvider {
	return &oauthProvider{
		f: f, id: ProviderGitHub, clientID: clientID, clientSecret: secret, redirectURI: redirectURI,
		authorizeURL: "https://github.com/login/oauth/authorize",
		tokenURL:     "https://github.com/login/oauth/access_token",
		userURL:      "https://api.github.com/user",
		extra:        url.Values{"allow_signup": {"false"}},
		identity: func(body []byte) (*Identity, error) {
			var u struct {
				ID      int64  `json:"id"`
				Login   string `json:"login"`
				HTMLURL string `json:"html_url"`
			}
			if err := json.Unmarshal(body, &u); err != nil || u.ID == 0 || u.Login == "" {
				return nil, errors.New("github: no user in the answer")
			}
			link := u.HTMLURL
			if !isHTTPS(link) {
				link = "https://github.com/" + u.Login
			}
			return &Identity{ExternalID: strconv.FormatInt(u.ID, 10), Name: u.Login, URL: link}, nil
		},
		revoke: func(ctx context.Context, p *oauthProvider, token string) {
			body, _ := json.Marshal(map[string]string{"access_token": token})
			req, err := http.NewRequestWithContext(ctx, http.MethodDelete, "https://api.github.com/applications/"+p.clientID+"/token", strings.NewReader(string(body)))
			if err != nil {
				return
			}
			req.SetBasicAuth(p.clientID, p.clientSecret)
			req.Header.Set("Accept", "application/vnd.github+json")
			_, _, _ = p.f.do(req)
		},
	}
}

// newDiscord is Discord with the identify scope.
func newDiscord(f *fetcher, clientID, secret, redirectURI string) *oauthProvider {
	return &oauthProvider{
		f: f, id: ProviderDiscord, clientID: clientID, clientSecret: secret, redirectURI: redirectURI,
		authorizeURL: "https://discord.com/oauth2/authorize",
		tokenURL:     "https://discord.com/api/oauth2/token",
		userURL:      "https://discord.com/api/users/@me",
		scope:        "identify",
		extra:        url.Values{"prompt": {"none"}},
		identity: func(body []byte) (*Identity, error) {
			var u struct {
				ID         string `json:"id"`
				Username   string `json:"username"`
				GlobalName string `json:"global_name"`
			}
			if err := json.Unmarshal(body, &u); err != nil || u.ID == "" || u.Username == "" {
				return nil, errors.New("discord: no user in the answer")
			}
			return &Identity{ExternalID: u.ID, Name: u.Username, URL: "https://discord.com/users/" + u.ID}, nil
		},
		revoke: func(ctx context.Context, p *oauthProvider, token string) {
			form := url.Values{"token": {token}, "client_id": {p.clientID}, "client_secret": {p.clientSecret}}
			_, _, _ = p.f.postForm(ctx, "https://discord.com/api/oauth2/token/revoke", form, nil)
		},
	}
}
