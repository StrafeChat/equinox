package spaces

import (
	"context"
	"errors"
	"net/http/httptest"
	"testing"

	"github.com/gofiber/fiber/v3"

	"github.com/StrafeChat/equinox/internal/modules/auth"
)

// The preview read can be stale by the time the member and ban checks finish.
type claimRepo struct {
	*visRepo
	first   *SpaceInvite
	failure error
	claims  int
}

func (r *claimRepo) GetInviteByCode(ctx context.Context, code string) (*SpaceInvite, error) {
	if r.first != nil {
		inv := r.first
		r.first = nil
		return inv, nil
	}
	return r.visRepo.GetInviteByCode(ctx, code)
}

func (r *claimRepo) TakeInviteUse(ctx context.Context, inv *SpaceInvite) (bool, error) {
	r.claims++
	if r.failure != nil {
		return false, r.failure
	}
	for i := range r.invites {
		stored := &r.invites[i]
		if stored.Code == inv.Code && stored.SpaceID == inv.SpaceID && stored.CurrentUses == inv.CurrentUses && stored.CreatedAt.Equal(inv.CreatedAt) {
			stored.CurrentUses++
			return true, nil
		}
	}
	return false, nil
}

func TestSpaceInviteLostLastUseHTTP(t *testing.T) {
	w := newVisWorld()
	r := &claimRepo{visRepo: w.repo, first: &SpaceInvite{Code: "limited", SpaceID: rfSpace, MaxUses: 1}}
	w.svc.repo = r
	app := fiber.New()
	app.Post("/invites/:code", func(c fiber.Ctx) error {
		c.Locals(auth.LocalsKeyUser, &auth.User{ID: 42})
		return NewHandler(w.svc, nil).JoinByInvite(c)
	})
	resp, err := app.Test(httptest.NewRequest("POST", "/invites/limited", nil))
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != 404 {
		t.Errorf("HTTP %d, want 404", resp.StatusCode)
	}
	if member, _ := r.IsMember(t.Context(), rfSpace, 42); member || len(w.log.of("SPACE_CREATE")) != 0 {
		t.Error("loser admitted to the space")
	}
}

func TestSpaceInviteClaim(t *testing.T) {
	w := newVisWorld()
	r := &claimRepo{visRepo: w.repo}
	w.svc.repo = r
	inv := SpaceInvite{Code: "limited", SpaceID: rfSpace, MaxUses: 2}
	r.invites = []SpaceInvite{inv}
	ctx := t.Context()
	if _, err := w.svc.JoinByInvite(ctx, rfOwnerID, inv.Code); err != nil || r.claims != 0 {
		t.Fatalf("existing member spent a use: %v", err)
	}
	r.failure = errors.New("claim failed")
	if _, err := w.svc.JoinByInvite(ctx, 42, inv.Code); !errors.Is(err, r.failure) {
		t.Errorf("claim error: %v", err)
	}
	if member, _ := r.IsMember(ctx, rfSpace, 42); member {
		t.Fatal("added a member without a successful claim")
	}
	r.failure = nil
	// Another user spent one use while the caller was being checked.
	r.first = &inv
	r.invites[0].CurrentUses = 1
	if _, err := w.svc.JoinByInvite(ctx, 42, inv.Code); err != nil {
		t.Fatalf("remaining use: %v", err)
	}
	if _, err := w.svc.JoinByInvite(ctx, 43, inv.Code); !errors.Is(err, ErrInviteNotFound) {
		t.Errorf("exhausted invite: %v", err)
	}
}
