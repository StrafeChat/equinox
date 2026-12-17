package spaces

import (
	"context"
	"errors"
	"testing"
)

func TestNormalizeVanityCode(t *testing.T) {
	cases := []struct {
		in   string
		want string
		err  error
	}{
		{"", "", nil},
		{"  ", "", nil},
		{"My-Space", "my-space", nil},
		{"Strafe", "strafe", nil},
		{"a1", "a1", nil},
		{"a-b-c", "a-b-c", nil},
		{"a", "", ErrInvalidVanityCode},
		{"-abc", "", ErrInvalidVanityCode},
		{"abc-", "", ErrInvalidVanityCode},
		{"ab cd", "", ErrInvalidVanityCode},
		{"ab_cd", "", ErrInvalidVanityCode},
		{"abc.d", "", ErrInvalidVanityCode},
		{"123456789012345678901234567890123", "", ErrInvalidVanityCode},
		{"admin", "", ErrVanityReserved},
		{"Discord", "", ErrVanityReserved},
	}
	for _, tc := range cases {
		got, err := normalizeVanityCode(tc.in)
		if err != tc.err {
			t.Errorf("normalizeVanityCode(%q) err = %v, want %v", tc.in, err, tc.err)
			continue
		}
		if got != tc.want {
			t.Errorf("normalizeVanityCode(%q) = %q, want %q", tc.in, got, tc.want)
		}
	}
}

func officialWorld(t *testing.T) (*visWorld, context.Context) {
	t.Helper()
	ctx := context.Background()
	w := newVisWorld()
	if _, err := w.svc.SetOfficial(ctx, rfSpace, true); err != nil {
		t.Fatalf("SetOfficial: %v", err)
	}
	return w, ctx
}

func TestSetVanityURLRequiresOfficialSpace(t *testing.T) {
	ctx := context.Background()
	w := newVisWorld()
	if _, err := w.svc.SetVanityURL(ctx, rfOwnerID, rfSpace, "strafe-hq"); !errors.Is(err, ErrNotOfficialSpace) {
		t.Fatalf("err = %v, want ErrNotOfficialSpace", err)
	}
	if len(w.repo.vanities) != 0 {
		t.Fatalf("claimed %v without the official mark", w.repo.vanities)
	}
}

func TestSetVanityURLPermissions(t *testing.T) {
	w, ctx := officialWorld(t)
	if _, err := w.svc.SetVanityURL(ctx, rfMemberID, rfSpace, "strafe-hq"); !errors.Is(err, ErrMissingPerm) {
		t.Fatalf("member err = %v, want ErrMissingPerm", err)
	}
	if _, err := w.svc.SetVanityURL(ctx, rfAdminID, rfSpace, "Strafe-HQ"); err != nil {
		t.Fatalf("admin: %v", err)
	}
	sp, _ := w.repo.GetByID(ctx, rfSpace)
	if sp.VanityURLCode != "strafe-hq" {
		t.Errorf("vanity = %q, want strafe-hq", sp.VanityURLCode)
	}
	if got := w.repo.vanities["strafe-hq"]; got != rfSpace {
		t.Errorf("claim = %d, want %d", got, rfSpace)
	}
	foundAudit := false
	for _, a := range w.repo.audits {
		if a.ActionType == AuditVanityUpdate {
			foundAudit = true
			if a.UserID != rfAdminID {
				t.Errorf("audit user = %d, want %d", a.UserID, rfAdminID)
			}
		}
	}
	if !foundAudit {
		t.Error("no vanity_update audit entry")
	}
	if ev := w.log.of("SPACE_UPDATE"); len(ev) == 0 {
		t.Error("no SPACE_UPDATE published")
	} else if got := ev[len(ev)-1].Data["vanity_url_code"]; got != "strafe-hq" {
		t.Errorf("event vanity = %v", got)
	}
}

func TestSetVanityURLValidationAndCollisions(t *testing.T) {
	w, ctx := officialWorld(t)
	for _, raw := range []string{"a", "-bad", "bad-", "has space", "admin"} {
		if _, err := w.svc.SetVanityURL(ctx, rfOwnerID, rfSpace, raw); err == nil {
			t.Errorf("SetVanityURL(%q) succeeded, want error", raw)
		}
	}

	w.repo.invites = []SpaceInvite{{SpaceID: rfSpace, Code: "taken", InviterID: rfOwnerID}}
	if _, err := w.svc.SetVanityURL(ctx, rfOwnerID, rfSpace, "taken"); !errors.Is(err, ErrVanityTaken) {
		t.Errorf("invite collision err = %v, want ErrVanityTaken", err)
	}
	w.repo.invites = nil

	w.repo.vanities["elsewhere"] = 999
	if _, err := w.svc.SetVanityURL(ctx, rfOwnerID, rfSpace, "elsewhere"); !errors.Is(err, ErrVanityTaken) {
		t.Errorf("space collision err = %v, want ErrVanityTaken", err)
	}
	if _, err := w.svc.SetVanityURL(ctx, rfOwnerID, rfSpace, "strafe-hq"); err != nil {
		t.Fatalf("valid claim: %v", err)
	}
}

func TestVanityPreviewAndJoin(t *testing.T) {
	w, ctx := officialWorld(t)
	if _, err := w.svc.SetVanityURL(ctx, rfOwnerID, rfSpace, "strafe-hq"); err != nil {
		t.Fatalf("SetVanityURL: %v", err)
	}

	preview, err := w.svc.GetInvitePreview(ctx, "strafe-hq")
	if err != nil {
		t.Fatalf("preview: %v", err)
	}
	if preview.Space == nil || preview.Space.ID != rfSpace {
		t.Fatalf("preview space = %+v", preview.Space)
	}
	if preview.InviterName != "" {
		t.Errorf("inviter = %q, want none", preview.InviterName)
	}
	if len(w.log.of("SPACE_INVITE")) != 0 {
		t.Error("preview published invite events")
	}

	const joiner = int64(42)
	sp, err := w.svc.JoinByInvite(ctx, joiner, "strafe-hq")
	if err != nil {
		t.Fatalf("join: %v", err)
	}
	if sp.ID != rfSpace {
		t.Errorf("joined %d, want %d", sp.ID, rfSpace)
	}
	ok, _ := w.repo.IsMember(ctx, rfSpace, joiner)
	if !ok {
		t.Error("joiner is not a member")
	}
	// The vanity claim survives a join: it is a permanent alias, not a single-use invite.
	if _, err := w.svc.GetInvitePreview(ctx, "strafe-hq"); err != nil {
		t.Fatalf("preview after join: %v", err)
	}
}

func TestSetVanityURLClearAndUnmark(t *testing.T) {
	w, ctx := officialWorld(t)
	if _, err := w.svc.SetVanityURL(ctx, rfOwnerID, rfSpace, "strafe-hq"); err != nil {
		t.Fatalf("SetVanityURL: %v", err)
	}
	if _, err := w.svc.SetVanityURL(ctx, rfOwnerID, rfSpace, ""); err != nil {
		t.Fatalf("clear: %v", err)
	}
	sp, _ := w.repo.GetByID(ctx, rfSpace)
	if sp.VanityURLCode != "" {
		t.Errorf("vanity = %q, want cleared", sp.VanityURLCode)
	}
	if _, ok := w.repo.vanities["strafe-hq"]; ok {
		t.Error("claim survived clearing")
	}
	if _, err := w.svc.GetInvitePreview(ctx, "strafe-hq"); !errors.Is(err, ErrInviteNotFound) {
		t.Errorf("preview after clear = %v, want ErrInviteNotFound", err)
	}

	// Clearing by unmarking the space official releases the code and the path.
	if _, err := w.svc.SetVanityURL(ctx, rfOwnerID, rfSpace, "strafe-hq"); err != nil {
		t.Fatalf("reclaim: %v", err)
	}
	if _, err := w.svc.SetOfficial(ctx, rfSpace, false); err != nil {
		t.Fatalf("unmark: %v", err)
	}
	sp, _ = w.repo.GetByID(ctx, rfSpace)
	if sp.VanityURLCode != "" {
		t.Errorf("vanity after unmark = %q, want cleared", sp.VanityURLCode)
	}
	if _, ok := w.repo.vanities["strafe-hq"]; ok {
		t.Error("claim survived unmark")
	}
	if _, err := w.svc.SetVanityURL(ctx, rfOwnerID, rfSpace, "another"); !errors.Is(err, ErrNotOfficialSpace) {
		t.Errorf("claim after unmark = %v, want ErrNotOfficialSpace", err)
	}
}
