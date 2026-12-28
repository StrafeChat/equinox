package oauth

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"testing"
	"time"

	"github.com/StrafeChat/equinox/internal/modules/applications"
	"github.com/gofiber/fiber/v3"
)

func newRefreshTest(repo Repository) (*Service, string) {
	secret, secretHash := newToken()
	apps := memApps{apps: map[int64]*applications.Application{42: {ID: 42, SecretHash: secretHash}}}
	return NewService(repo, apps, memAccountUsers{}), secret
}

func TestRefreshHTTP(t *testing.T) {
	ctx := context.Background()
	tokens := &memTokens{tokens: make(map[string]*tokenRow), grants: make(map[int64]map[int64]string)}
	s, secret := newRefreshTest(tokens)
	pair, err := s.issue(ctx, 7, 42, []string{ScopeIdentify}, "")
	if err != nil {
		t.Fatal(err)
	}
	app := fiber.New()
	app.Post("/oauth2/token", NewHandler(s, "").Token)
	refresh := func(raw string) (int, map[string]any) {
		t.Helper()
		form := url.Values{"grant_type": {"refresh_token"}, "refresh_token": {raw}}
		req := httptest.NewRequest(http.MethodPost, "/oauth2/token", strings.NewReader(form.Encode()))
		req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
		req.SetBasicAuth("42", secret)
		resp, err := app.Test(req)
		if err != nil {
			t.Fatal(err)
		}
		defer resp.Body.Close()
		var result map[string]any
		if err := json.NewDecoder(resp.Body).Decode(&result); err != nil {
			t.Fatal(err)
		}
		return resp.StatusCode, result
	}
	code, body := refresh(pair.RefreshToken)
	if code != http.StatusOK || body["scope"] != ScopeIdentify || body["expires_in"] != AccessTTL.Seconds() {
		t.Fatalf("refresh: status %d, scope %v, expires_in %v", code, body["scope"], body["expires_in"])
	}
	if code, b := refresh(pair.RefreshToken); code != http.StatusBadRequest || b["error"] != "invalid_grant" {
		t.Fatalf("consumed token: status %d error %v", code, b["error"])
	}
	if u, _, err := s.ResolveToken(ctx, pair.AccessToken); u != nil || err != nil {
		t.Fatalf("old access token resolved: %v %v", u, err)
	}
	access, ok := body["access_token"].(string)
	if !ok {
		t.Fatal("no access token")
	}
	if u, _, err := s.ResolveToken(ctx, access); u == nil || err != nil {
		t.Fatalf("new access token: %v %v", u, err)
	}
	next, ok := body["refresh_token"].(string)
	if !ok {
		t.Fatal("no refresh token")
	}
	// Include legacy rows, stored before tokens had a database TTL.
	tokens.tokens[hashToken(access)].CreatedAt = time.Now().Add(-RefreshTTL)
	if code, b := refresh(next); code != http.StatusBadRequest || b["error"] != "invalid_grant" {
		t.Fatalf("expired token: status %d error %v", code, b["error"])
	}
}

// At the grant boundary, two legitimate clients migrating a session (or a
// client retrying a request) may both hold the old pair. Only one succeeds.
func TestOneGrantReplacement(t *testing.T) {
	ctx := context.Background()
	tokens := &memTokens{tokens: make(map[string]*tokenRow), grants: make(map[int64]map[int64]string)}
	s, _ := newRefreshTest(tokens)
	pair, err := s.issue(ctx, 7, 42, []string{ScopeIdentify}, "")
	if err != nil {
		t.Fatal(err)
	}
	type result struct {
		pair *TokenResult
		err  error
	}
	resultCh := make(chan result, 2)
	run := func() {
		next, err := s.issue(ctx, 7, 42, []string{ScopeIdentify}, hashToken(pair.AccessToken))
		resultCh <- result{next, err}
	}
	go run()
	go run()
	var good, refused int
	for range 2 {
		res := <-resultCh
		switch {
		case res.err == nil && res.pair != nil:
			good++
		case errors.Is(res.err, ErrInvalidGrant):
			refused++
		default:
			t.Fatalf("unexpected rotation result: %v", res.err)
		}
	}
	if good != 1 || refused != 1 {
		t.Errorf("accepted %d, declined %d; want one of each", good, refused)
	}
}

func TestStaleIndexIsNotAGrant(t *testing.T) {
	ctx := context.Background()
	tokens := &memTokens{tokens: make(map[string]*tokenRow), grants: make(map[int64]map[int64]string)}
	s, secret := newRefreshTest(tokens)
	old, err := s.issue(ctx, 7, 42, []string{ScopeIdentify}, "")
	if err != nil {
		t.Fatal(err)
	}
	// Model an interrupted physical cleanup after a logically successful revoke.
	oldHash := hashToken(old.AccessToken)
	delete(tokens.grants[7], 42)
	if _, err := s.Refresh(ctx, 42, secret, old.RefreshToken); !errors.Is(err, ErrInvalidGrant) {
		t.Fatalf("revoked grant refreshed: %v", err)
	}
	if _, err := s.Introspect(ctx, old.AccessToken); !errors.Is(err, ErrInvalidGrant) {
		t.Fatalf("orphaned access token passed introspection: %v", err)
	}
	if u, _, err := s.ResolveToken(ctx, old.AccessToken); u != nil || err != nil {
		t.Fatalf("orphaned access token resolved: %v %v", u, err)
	}
	newPair, err := s.issue(ctx, 7, 42, []string{ScopeSpaces}, "")
	if err != nil {
		t.Fatal(err)
	}
	if err := s.Revoke(ctx, 42, secret, old.RefreshToken); err != nil {
		t.Fatal(err)
	}
	if _, found := tokens.tokens[oldHash]; found {
		t.Fatal("stale indirection not cleaned")
	}
	if _, err := s.Refresh(ctx, 42, secret, newPair.RefreshToken); err != nil {
		t.Fatalf("stale revoke removed a fresh authorization: %v", err)
	}
}
