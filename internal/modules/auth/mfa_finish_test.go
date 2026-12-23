package auth

import (
	"context"
	"encoding/json"
	"errors"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"

	"github.com/go-webauthn/webauthn/webauthn"
	"github.com/gofiber/fiber/v3"

	"github.com/StrafeChat/equinox/internal/redistest"
)

type loginBan struct{ err error }

func (b loginBan) BanReason(context.Context, int64) (bool, string, error) {
	return true, "suspended", b.err
}

type loginSessions struct {
	memSessions
	issued int
}

func (s *loginSessions) Create(context.Context, *Session) error { s.issued++; return nil }

func TestPendingLoginAdmission(t *testing.T) {
	for _, tc := range []struct {
		name   string
		bans   BanChecker
		status int
	}{
		{"active", nil, 200},
		{"banned during challenge", loginBan{}, 403},
		{"cannot check ban", loginBan{errors.New("unavailable")}, 500},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ctx := context.Background()
			s, users := ssoTestService(t, "off")
			s.authState = newMemEphemeralStore()
			sessions := &loginSessions{}
			s.srepo = sessions
			u := &User{ID: 101, TOTPEnabled: true}
			users.add(u)
			if err := s.tfrepo.CreateRecoveryCodes(ctx, u.ID, []string{hashRecoveryCode("test-code")}); err != nil {
				t.Fatal(err)
			}
			ch, err := s.beginPendingMFA(ctx, u, false)
			if err != nil {
				t.Fatal(err)
			}
			s.SetBanChecker(tc.bans)
			app := fiber.New()
			app.Post("/auth/2fa/recovery", NewHandler(s).VerifyRecoveryCode)
			body, _ := json.Marshal(recoveryVerifyInput{MFAToken: ch.Token, Code: "test-code"})
			res, err := app.Test(httptest.NewRequest("POST", "/auth/2fa/recovery", strings.NewReader(string(body))))
			if err != nil {
				t.Fatal(err)
			}
			defer res.Body.Close()
			if res.StatusCode != tc.status || (sessions.issued == 1) != (tc.status == 200) {
				t.Fatalf("status %d, sessions %d, want status %d", res.StatusCode, sessions.issued, tc.status)
			}
			if tc.status == 403 {
				var out struct{ Code, Reason string }
				if err := json.NewDecoder(res.Body).Decode(&out); err != nil || out.Code != "banned" || out.Reason != "suspended" {
					t.Errorf("expected normal ban response, got %+v, %v", out, err)
				}
			}
		})
	}
}

// Simulate cancellation or another successful factor between the initial
// challenge lookup and session issuance.
type cancelledLoginUsers struct {
	*memUsers
	cancel func()
}

func (r cancelledLoginUsers) GetByID(ctx context.Context, id int64) (*User, error) {
	r.cancel()
	return r.memUsers.GetByID(ctx, id)
}

func TestCancelledPendingLoginCannotIssueSession(t *testing.T) {
	ctx := context.Background()
	s, users := ssoTestService(t, "off")
	s.authState = newMemEphemeralStore()
	u := &User{ID: 101, TOTPEnabled: true}
	users.add(u)
	if err := s.tfrepo.CreateRecoveryCodes(ctx, u.ID, []string{hashRecoveryCode("test-code")}); err != nil {
		t.Fatal(err)
	}
	ch, err := s.beginPendingMFA(ctx, u, false)
	if err != nil {
		t.Fatal(err)
	}
	s.repo = cancelledLoginUsers{users, func() { s.clearPendingMFA(ctx, ch.Token) }}
	_, token, err := s.VerifyRecoveryCodeLogin(ctx, ch.Token, "test-code", "", "")
	if !errors.Is(err, ErrMFATokenInvalid) || token != "" {
		t.Fatalf("cancelled login returned a session=%t, error=%v", token != "", err)
	}
}

func TestLoginCeremonyIsSingleUse(t *testing.T) {
	ctx := context.Background()
	s, _ := ssoTestService(t, "off")
	s.webauthn = &webauthn.WebAuthn{}
	s.authState = newMemEphemeralStore()
	ch, err := s.beginPendingMFA(ctx, &User{ID: 101}, true)
	if err != nil {
		t.Fatal(err)
	}
	key := mfaTokenHash(ch.Token)
	// Even a ceremony that cannot be decoded must be claimed before validation.
	if err := s.authState.Put(ctx, authNSMCeremony, key, []byte("invalid"), mfaCeremonyTTL); err != nil {
		t.Fatal(err)
	}
	if _, _, err := s.FinishWebAuthnLogin(ctx, ch.Token, nil, "", ""); !errors.Is(err, ErrMFATokenInvalid) {
		t.Fatal(err)
	}
	if _, ok, err := s.authState.Get(ctx, authNSMCeremony, key); err != nil || ok {
		t.Fatalf("ceremony still present=%t, error=%v", ok, err)
	}
	if _, err := s.loadPendingMFA(ctx, ch.Token); err != nil {
		t.Fatalf("cannot begin a new ceremony: %v", err)
	}
}

func TestOnlyOneMFACompletion(t *testing.T) {
	for _, backend := range []string{"Redis", "regional", "live Redis"} {
		t.Run(backend, func(t *testing.T) {
			ctx := context.Background()
			s, _ := ssoTestService(t, "off")
			switch backend {
			case "Redis":
				s.redis, _ = redistest.New()
				defer s.redis.Close()
			case "live Redis":
				s = newECEnv(t, false).svc
			case "regional":
				s.authState = newMemEphemeralStore()
			}
			u := &User{ID: 101, TOTPEnabled: true}
			ch, err := s.beginPendingMFA(ctx, u, false)
			if err != nil {
				t.Fatal(err)
			}
			// Both factors have already been verified. Only one can claim the session.
			var results [2]error
			var wg sync.WaitGroup
			for i := range results {
				wg.Go(func() {
					_, _, err := s.finishMFA(ctx, ch.Token, u, "", "")
					results[i] = err
				})
			}
			wg.Wait()
			first, second := results[0], results[1]
			if first != nil {
				first, second = second, first
			}
			if first != nil || !errors.Is(second, ErrMFATokenInvalid) {
				t.Fatalf("expected one winner, got %v and %v", first, second)
			}
		})
	}
}
