package auth

import (
	"context"
	"errors"
	"testing"
	"time"

	"golang.org/x/crypto/bcrypt"

	"github.com/StrafeChat/equinox/internal/config"
)

type adminGate struct {
	InviteGate
	admins map[int64]bool
}

func (g adminGate) IsAdmin(_ context.Context, id int64) (bool, error) { return g.admins[id], nil }

func ssoTestService(t *testing.T, mode string) (*service, *memUsers) {
	t.Helper()
	cfg := &config.Config{}
	cfg.SSO.Mode = mode
	users := newMemUsers()
	s := NewService(cfg, users, &memSessions{}, newMemTwoFactor(), nil).(*service)
	return s, users
}

func addPasswordUser(t *testing.T, users *memUsers, id int64, email, password string) {
	t.Helper()
	h, err := bcrypt.GenerateFromPassword([]byte(password), bcrypt.MinCost)
	if err != nil {
		t.Fatal(err)
	}
	users.add(&User{ID: id, Email: email, Username: email[:3], PasswordHash: string(h), VerifiedEmail: true})
}

func TestRequiredSSOClosesPasswordSignInExceptForAdministrators(t *testing.T) {
	ctx := context.Background()
	s, users := ssoTestService(t, config.SSOModeRequired)
	addPasswordUser(t, users, 1, "ada@example.org", "correct horse")
	addPasswordUser(t, users, 2, "bob@example.org", "correct horse")
	addPasswordUser(t, users, 3, "cat@example.org", "correct horse")
	s.cfg.Flags.InstanceAdmins = []int64{2}
	s.gate = adminGate{admins: map[int64]bool{3: true}}

	// A wrong password still reads as a wrong password: only the owner learns about SSO.
	if _, err := s.Login(ctx, "ada@example.org", "wrong", "", ""); !errors.Is(err, ErrInvalidCredentials) {
		t.Fatalf("wrong password: %v", err)
	}
	if _, err := s.Login(ctx, "ada@example.org", "correct horse", "", ""); !errors.Is(err, ErrSSORequired) {
		t.Fatalf("member: %v", err)
	}
	for _, email := range []string{"bob@example.org", "cat@example.org"} {
		if res, err := s.Login(ctx, email, "correct horse", "", ""); err != nil || res.Token == "" {
			t.Fatalf("%s (administrator): %+v %v", email, res, err)
		}
	}
	// Linking an SSO identity is the one password sign-in everyone keeps.
	if res, err := s.LoginLinkingSSO(ctx, "ada@example.org", "correct horse", "", ""); err != nil || res.Token == "" {
		t.Fatalf("linking: %+v %v", res, err)
	}
	if _, err := s.Register(ctx, RegisterInput{Email: "new@example.org", Username: "newbie", Password: "longenough"}); !errors.Is(err, ErrSSORequired) {
		t.Fatalf("register: %v", err)
	}
	if _, _, err := s.RequestEmailChange(ctx, users.row(1), EmailChangeInput{Email: "x@example.org", Password: "correct horse"}); !errors.Is(err, ErrSSORequired) {
		t.Fatalf("email change: %v", err)
	}
}

func TestOptionalSSOLeavesPasswordsAlone(t *testing.T) {
	s, users := ssoTestService(t, config.SSOModeOptional)
	addPasswordUser(t, users, 1, "ada@example.org", "correct horse")
	if res, err := s.Login(context.Background(), "ada@example.org", "correct horse", "", ""); err != nil || res.Token == "" {
		t.Fatalf("%+v %v", res, err)
	}
}

func TestRegisterExternalHasNoPasswordAndAVerifiedEmail(t *testing.T) {
	ctx := context.Background()
	s, users := ssoTestService(t, config.SSOModeRequired)
	s.cfg.Flags.InviteOnly = true // the provider is the admission gate: no invite is asked for
	s.gate = adminGate{InviteGate: openGate{}}
	u, err := s.RegisterExternal(ctx, ExternalRegisterInput{Email: "Ada@Example.org", Username: "ada", DateOfBirth: time.Date(1990, 1, 1, 0, 0, 0, 0, time.UTC)})
	if err != nil {
		t.Fatal(err)
	}
	row := users.row(u.ID)
	if row.PasswordHash != "" || !row.VerifiedEmail || row.Email != "ada@example.org" {
		t.Fatalf("row %+v", row)
	}
	// No password to sign in with, whatever is typed.
	if _, err := s.Login(ctx, "ada@example.org", "", "", ""); !errors.Is(err, ErrInvalidCredentials) {
		t.Fatalf("empty password: %v", err)
	}
	res, err := s.SignInExternal(ctx, row, "", "")
	if err != nil || res.Token == "" {
		t.Fatalf("sign in: %+v %v", res, err)
	}
}

func TestStepUpTokenStandsInForThePassword(t *testing.T) {
	ctx := context.Background()
	_, users := ssoTestService(t, config.SSOModeOptional)
	addPasswordUser(t, users, 1, "ada@example.org", "correct horse")
	users.add(&User{ID: 2, Email: "sso@example.org", Username: "sso", VerifiedEmail: true})
	SetSSOStepUpVerifier(func(_ context.Context, userID int64, token string) (bool, error) {
		return userID == 2 && token == SSOStepUpPrefix+"good", nil
	})
	t.Cleanup(func() { SetSSOStepUpVerifier(nil) })

	if err := VerifyUserPassword(ctx, users, 2, SSOStepUpPrefix+"good"); err != nil {
		t.Fatalf("token for its account: %v", err)
	}
	if err := VerifyUserPassword(ctx, users, 2, SSOStepUpPrefix+"bad"); !errors.Is(err, ErrInvalidCredentials) {
		t.Fatalf("dead token: %v", err)
	}
	if err := VerifyUserPassword(ctx, users, 1, SSOStepUpPrefix+"good"); !errors.Is(err, ErrInvalidCredentials) {
		t.Fatalf("another account's token: %v", err)
	}
	if err := VerifyUserPassword(ctx, users, 2, ""); !errors.Is(err, ErrInvalidCredentials) {
		t.Fatalf("passwordless account, empty password: %v", err)
	}
	if err := VerifyUserPassword(ctx, users, 1, "correct horse"); err != nil {
		t.Fatalf("password still works: %v", err)
	}
}

// openGate is a bootstrapped instance whose invites all fail: an SSO registration must not
// need one.
type openGate struct{}

func (openGate) IsBootstrapped(context.Context) (bool, error)        { return true, nil }
func (openGate) ClaimBootstrap(context.Context, int64) (bool, error) { return false, nil }
func (openGate) ReleaseBootstrap(context.Context) error              { return nil }
func (openGate) Consume(context.Context, string) (bool, error)       { return false, nil }
func (openGate) SetInstanceAdmin(context.Context, int64, bool) error { return nil }

// firstGate is an instance nobody has registered on yet.
type firstGate struct {
	openGate
	claimed  int64
	released bool
	admin    int64
}

func (g *firstGate) IsBootstrapped(context.Context) (bool, error) { return false, nil }
func (g *firstGate) ClaimBootstrap(_ context.Context, id int64) (bool, error) {
	g.claimed = id
	return true, nil
}
func (g *firstGate) ReleaseBootstrap(context.Context) error { g.released = true; return nil }
func (g *firstGate) SetInstanceAdmin(_ context.Context, id int64, _ bool) error {
	g.admin = id
	return nil
}

func TestRegisterExternalCreatesNoAccountWithoutItsIdentity(t *testing.T) {
	ctx := context.Background()
	taken := errors.New("identity taken")
	s, users := ssoTestService(t, config.SSOModeRequired)
	gate := &firstGate{}
	s.gate = gate
	var claimedFor, releasedFor int64
	in := ExternalRegisterInput{
		Email: "ada@example.org", Username: "ada", DateOfBirth: time.Date(1990, 1, 1, 0, 0, 0, 0, time.UTC),
		Claim: func(_ context.Context, id int64) error {
			if row, _ := users.GetByID(ctx, id); row != nil {
				t.Error("claimed after the account was stored")
			}
			claimedFor = id
			return taken
		},
		Release: func(_ context.Context, id int64) { releasedFor = id },
	}
	if _, err := s.RegisterExternal(ctx, in); !errors.Is(err, taken) {
		t.Fatal(err)
	}
	if used, _ := users.EmailExists(ctx, in.Email); used {
		t.Fatal("the email is held by an account nobody can sign in to")
	}
	if !gate.released || gate.admin != 0 {
		t.Fatalf("the instance's first account was used up: %+v", gate)
	}
	if releasedFor == 0 || releasedFor != claimedFor {
		t.Fatalf("claimed for %d, released for %d", claimedFor, releasedFor)
	}

	// Free again: the same registration goes through, and keeps what it claimed.
	releasedFor = 0
	in.Claim = func(_ context.Context, id int64) error { claimedFor = id; return nil }
	u, err := s.RegisterExternal(ctx, in)
	if err != nil || u.ID != claimedFor || releasedFor != 0 || gate.admin != u.ID {
		t.Fatalf("%+v %v, claimed for %d, released for %d, admin %d", u, err, claimedFor, releasedFor, gate.admin)
	}
}
