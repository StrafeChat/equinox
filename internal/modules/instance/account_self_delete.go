package instance

import (
	"context"
	"encoding/json"
	"errors"
	"strings"

	"github.com/StrafeChat/equinox/internal/modules/auth"
)

// A person deleting their own account (GET /users/@me/deletion-preview, POST
// /users/@me/delete): the same pipeline as an administrator's deletion (account_delete.go),
// with the person as the actor in the instance audit log. It is refused for the instance's
// official account, a federation shadow and an instance administrator - there is no
// endpoint to demote one, and an instance must not lose its last administrator by accident.
//
// The person re-authenticates first: the password, and a TOTP code, a recovery code or a
// passkey when the account has a second factor (auth.Service.StepUp, with the email change's hourly budget).
// The username must be typed exactly, as an administrator must. Spaces and applications
// the account owns block the deletion unless the person asks for them to go too - a space
// owned on another instance always blocks (transfer it there first).

// ErrSelfDeleteAdmin is an instance administrator trying to delete their own account.
var ErrSelfDeleteAdmin = errors.New("an instance administrator cannot delete their own account; another administrator, or whoever runs the instance, has to remove the administrator role first (INSTANCE_ADMINS, or the instance_admin flag)")

// StepUpFunc re-authenticates a session's person (auth.Service.StepUp).
type StepUpFunc func(ctx context.Context, u *auth.User, in auth.StepUpInput) (*auth.User, error)

// SetStepUp hands in the re-authentication self-service deletion requires.
func (s *Service) SetStepUp(fn StepUpFunc) { s.stepUp = fn }

// DeleteOwnAccountInput is the body of POST /users/@me/delete.
type DeleteOwnAccountInput struct {
	Password           string          `json:"password"`
	Code               string          `json:"code"`
	RecoveryCode       string          `json:"recovery_code"`
	Passkey            json.RawMessage `json:"passkey"`
	ConfirmUsername    string          `json:"confirm_username"`
	DeleteSpaces       bool            `json:"delete_spaces"`
	DeleteApplications bool            `json:"delete_applications"`
}

// selfRefusal is why this account cannot delete itself ("" when it can).
func (s *Service) selfRefusal(ctx context.Context, u *auth.User) (string, error) {
	// No actor other than the account itself: "self" is what this path is for.
	return s.deletionRefusal(ctx, 0, u)
}

// PreviewOwnDeletion is what deleting the session's own account would do. Read-only.
func (s *Service) PreviewOwnDeletion(ctx context.Context, userID int64) (*DeletionPreview, error) {
	if s.mod == nil || s.del == nil {
		return nil, ErrDeletionUnavailable
	}
	u, err := s.mod.Users.GetByID(ctx, userID)
	if err != nil {
		return nil, err
	}
	if u == nil {
		return nil, ErrUserNotFound
	}
	p := &DeletionPreview{User: u, Kind: kindOf(u)}
	if p.Refusal, err = s.selfRefusal(ctx, u); err != nil {
		return nil, err
	}
	p.InstanceAdmin = p.Refusal == RefusalAdmin
	if p.Refusal != "" {
		return p, nil
	}
	snap, err := s.snapshotAccount(ctx, u)
	if err != nil {
		return nil, err
	}
	if p.Blockers, err = s.deletionBlockers(ctx, u, snap.spaceIDs); err != nil {
		return nil, err
	}
	p.Counts = snap.counts
	return p, nil
}

// DeleteOwnAccount deletes the session's own account, after re-authentication. Everything
// that can be refused without it is checked first, so a typo or a blocking space never
// spends a TOTP or recovery code.
func (s *Service) DeleteOwnAccount(ctx context.Context, userID int64, in DeleteOwnAccountInput) (*DeletionResult, error) {
	if s.mod == nil || s.del == nil || s.stepUp == nil {
		return nil, ErrDeletionUnavailable
	}
	u, err := s.mod.Users.GetByID(ctx, userID)
	if err != nil {
		return nil, err
	}
	if u == nil {
		return nil, ErrUserNotFound
	}
	refusal, err := s.selfRefusal(ctx, u)
	if err != nil {
		return nil, err
	}
	switch refusal {
	case "":
	case RefusalAdmin:
		return nil, ErrSelfDeleteAdmin
	default:
		return nil, refusalError(refusal)
	}
	if strings.TrimSpace(in.ConfirmUsername) != u.Username {
		return nil, ErrConfirmMismatch
	}
	spaceIDs, err := s.del.Spaces.AccountSpaceIDs(ctx, u.ID, u.Spaces)
	if err != nil {
		return nil, err
	}
	blockers, err := s.deletionBlockers(ctx, u, spaceIDs)
	if err != nil {
		return nil, err
	}
	if blockers.blocks(DeleteAccountInput{TakeDownSpaces: in.DeleteSpaces, DeleteApplications: in.DeleteApplications}) {
		return nil, &DeletionBlockedError{Blockers: blockers}
	}
	if _, err := s.stepUp(ctx, u, auth.StepUpInput{Password: in.Password, Code: in.Code, RecoveryCode: in.RecoveryCode, Passkey: in.Passkey}); err != nil {
		return nil, err
	}
	return s.runDeletion(ctx, u.ID, u, purgeOptions{
		takeDownSpaces:     in.DeleteSpaces,
		deleteApplications: in.DeleteApplications,
		auditNote:          "deleted by its owner",
		bySelf:             true,
	})
}
