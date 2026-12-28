package instance

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/gofiber/fiber/v3"

	"github.com/StrafeChat/equinox/internal/modules/applications"
	"github.com/StrafeChat/equinox/internal/modules/auth"
	"github.com/StrafeChat/equinox/internal/modules/spaces"
)

// stepUpRecorder stands in for auth.Service.StepUp: it accepts "right" (and, when code is
// set, only with that code) and records every call, so a test can tell whether a refusal
// spent the person's re-authentication.
type stepUpRecorder struct {
	calls int
	code  string
}

func (r *stepUpRecorder) fn(_ context.Context, u *auth.User, in auth.StepUpInput) (*auth.User, error) {
	password, code := in.Password, in.Code
	r.calls++
	if password != "right" {
		return nil, auth.ErrInvalidCredentials
	}
	if r.code != "" && code != r.code {
		if code == "" {
			return nil, auth.ErrSecondFactorRequired
		}
		return nil, auth.ErrInvalidTOTPCode
	}
	return u, nil
}

func newSelfDelEnv(t *testing.T) (*delEnv, *stepUpRecorder) {
	t.Helper()
	e := newDelEnv(t)
	r := &stepUpRecorder{}
	e.svc.SetStepUp(r.fn)
	return e, r
}

func TestDeleteOwnAccount(t *testing.T) {
	e, r := newSelfDelEnv(t)
	ctx := context.Background()
	res, err := e.svc.DeleteOwnAccount(ctx, aliceID, DeleteOwnAccountInput{Password: "right", ConfirmUsername: "alice"})
	if err != nil {
		t.Fatalf("delete own account: %v", err)
	}
	if r.calls != 1 || res.UserID != aliceID {
		t.Fatalf("step-ups %d, result %+v", r.calls, res)
	}
	// The same pipeline as an administrator's, with its own revocation reason.
	for _, step := range []string{"revoke:2", "SESSION_REVOKED/self_deleted:2", "broadcast:2", "devices:2", "notice:2", "identity:2"} {
		if !e.log.has(step) {
			t.Errorf("%s never happened; log %v", step, e.log.calls)
		}
	}
	if e.log.has("SESSION_REVOKED/deleted:2") {
		t.Error("the person's devices were told an administrator deleted the account")
	}
	if e.users.users[aliceID] != nil {
		t.Error("users row still there")
	}
	audit := e.audit()
	if len(audit) != 1 || audit[0].Action != AuditUserDelete || audit[0].ActorID != aliceID || audit[0].TargetID != aliceID {
		t.Fatalf("audit %+v", audit)
	}
	if !strings.HasSuffix(audit[0].Reason, "deleted by its owner") || strings.Contains(audit[0].Reason, "alice@x") {
		t.Errorf("audit reason %q", audit[0].Reason)
	}
}

// Everything that can be refused without the step-up is refused before it: a typo, a
// blocking space or a refused account never spends a TOTP or recovery code.
func TestDeleteOwnAccountRefusesBeforeStepUp(t *testing.T) {
	ctx := context.Background()
	cases := []struct {
		name string
		user int64
		in   DeleteOwnAccountInput
		want error
	}{
		{"administrator", admin2ID, DeleteOwnAccountInput{Password: "right", ConfirmUsername: "admin2"}, ErrSelfDeleteAdmin},
		{"official account", sysID, DeleteOwnAccountInput{Password: "right", ConfirmUsername: "system"}, ErrDeleteSystem},
		{"federation shadow", remoteID, DeleteOwnAccountInput{Password: "right", ConfirmUsername: "far"}, ErrCannotBanRemote},
		{"confirm differs", aliceID, DeleteOwnAccountInput{Password: "right", ConfirmUsername: "Alice"}, ErrConfirmMismatch},
		{"confirm missing", aliceID, DeleteOwnAccountInput{Password: "right"}, ErrConfirmMismatch},
		{"gone", 999, DeleteOwnAccountInput{Password: "right", ConfirmUsername: "x"}, ErrUserNotFound},
	}
	for _, c := range cases {
		e, r := newSelfDelEnv(t)
		if _, err := e.svc.DeleteOwnAccount(ctx, c.user, c.in); !errors.Is(err, c.want) {
			t.Errorf("%s: err = %v, want %v", c.name, err, c.want)
		}
		if r.calls != 0 || len(e.sessions.revoked) != 0 {
			t.Errorf("%s: step-ups %d, revoked %v", c.name, r.calls, e.sessions.revoked)
		}
	}

	e, r := newSelfDelEnv(t)
	e.apps.apps = map[int64]*applications.Application{}
	e.spaces.owned[ownerID] = []spaces.OwnedSpace{{ID: ownedLocal, Name: "Owned", MemberCount: 4}}
	_, err := e.svc.DeleteOwnAccount(ctx, ownerID, DeleteOwnAccountInput{Password: "right", ConfirmUsername: "owner"})
	var blocked *DeletionBlockedError
	if !errors.As(err, &blocked) || r.calls != 0 {
		t.Fatalf("owned space: err = %v, step-ups %d", err, r.calls)
	}
}

func TestDeleteOwnAccountStepUp(t *testing.T) {
	ctx := context.Background()
	e, r := newSelfDelEnv(t)
	r.code = "123456"
	for _, c := range []struct {
		in   DeleteOwnAccountInput
		want error
	}{
		{DeleteOwnAccountInput{Password: "wrong", ConfirmUsername: "alice"}, auth.ErrInvalidCredentials},
		{DeleteOwnAccountInput{Password: "right", ConfirmUsername: "alice"}, auth.ErrSecondFactorRequired},
		{DeleteOwnAccountInput{Password: "right", Code: "000000", ConfirmUsername: "alice"}, auth.ErrInvalidTOTPCode},
	} {
		if _, err := e.svc.DeleteOwnAccount(ctx, aliceID, c.in); !errors.Is(err, c.want) {
			t.Errorf("%+v: err = %v, want %v", c.in, err, c.want)
		}
	}
	if len(e.sessions.revoked) != 0 || e.users.users[aliceID] == nil {
		t.Fatal("a failed step-up deleted something")
	}
	if _, err := e.svc.DeleteOwnAccount(ctx, aliceID, DeleteOwnAccountInput{Password: "right", Code: "123456", ConfirmUsername: "alice"}); err != nil {
		t.Fatalf("with the code: %v", err)
	}
}

// An owner may take their spaces and applications with them, as an administrator may.
func TestDeleteOwnAccountWithOwnedSpacesAndApplications(t *testing.T) {
	e, _ := newSelfDelEnv(t)
	e.spaces.owned[ownerID] = []spaces.OwnedSpace{{ID: ownedLocal, Name: "Owned", MemberCount: 4}}
	res, err := e.svc.DeleteOwnAccount(context.Background(), ownerID, DeleteOwnAccountInput{
		Password: "right", ConfirmUsername: "owner", DeleteSpaces: true, DeleteApplications: true,
	})
	if err != nil {
		t.Fatalf("delete: %v", err)
	}
	if !e.log.has("takedown:202") || len(res.SpacesTakenDown) != 1 || len(res.ApplicationsDeleted) != 1 {
		t.Fatalf("spaces/applications not taken: %v / %+v", e.log.calls, res)
	}
	if e.users.users[botID] != nil {
		t.Error("the application's bot is still there")
	}
}

func TestDeleteOwnAccountWithoutStepUpIsUnavailable(t *testing.T) {
	e := newDelEnv(t)
	if _, err := e.svc.DeleteOwnAccount(context.Background(), aliceID, DeleteOwnAccountInput{Password: "right", ConfirmUsername: "alice"}); !errors.Is(err, ErrDeletionUnavailable) {
		t.Fatalf("err = %v", err)
	}
}

func TestPreviewOwnDeletion(t *testing.T) {
	e, r := newSelfDelEnv(t)
	ctx := context.Background()
	p, err := e.svc.PreviewOwnDeletion(ctx, aliceID)
	if err != nil || p.Refusal != "" || p.Counts.Spaces != 2 || p.Counts.Devices != 2 {
		t.Fatalf("alice: %+v %v", p, err)
	}
	if p, err := e.svc.PreviewOwnDeletion(ctx, admin2ID); err != nil || p.Refusal != RefusalAdmin {
		t.Fatalf("administrator: %+v %v", p, err)
	}
	if r.calls != 0 || len(e.sessions.revoked) != 0 {
		t.Fatal("a preview did something")
	}
}

func TestOwnDeletionErrorMapping(t *testing.T) {
	cases := []struct {
		err    error
		status int
		code   string
	}{
		{auth.ErrInvalidCredentials, 401, "invalid_password"},
		{auth.ErrSecondFactorRequired, 403, "mfa_required"},
		{auth.ErrInvalidTOTPCode, 401, "invalid_code"},
		{auth.ErrInvalidRecoveryCode, 401, "invalid_recovery_code"},
		{auth.ErrReauthLocked, 429, "reauth_locked"},
		{auth.ErrPasswordRequired, 400, "invalid_body"},
		{ErrSelfDeleteAdmin, 403, "admin"},
		{ErrConfirmMismatch, 400, "confirm_mismatch"},
		{&DeletionBlockedError{}, 409, "blocked"},
	}
	for _, c := range cases {
		app := fiber.New()
		err := c.err
		app.Get("/", func(ctx fiber.Ctx) error { return ownDeletionError(ctx, err) })
		resp, rerr := app.Test(httptest.NewRequest("GET", "/", nil))
		if rerr != nil {
			t.Fatal(rerr)
		}
		raw, _ := io.ReadAll(resp.Body)
		var body map[string]interface{}
		_ = json.Unmarshal(raw, &body)
		if resp.StatusCode != c.status || body["code"] != c.code {
			t.Errorf("%v: %d %v, want %d %s", c.err, resp.StatusCode, body["code"], c.status, c.code)
		}
	}
}
