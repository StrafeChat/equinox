package spaces

import (
	"context"
	"encoding/json"
	"testing"

	"github.com/StrafeChat/equinox/internal/modules/permissions"
)

// The string-write rule (permissions.Input) at the service: a JSON number is a client that
// cannot hold bits 31 and up, so it never clears them; a decimal string is the full value.
func TestRoleWritesKeepHighBitsFromLegacyClients(t *testing.T) {
	ctx := context.Background()
	r := roleFixtureRepo()
	s, _ := roleService(r)
	high := permissions.PermManageWebhooks | permissions.PermMasquerade

	full := permissions.Full(permissions.PermViewRoom | permissions.PermSendMessages | high)
	role, err := s.UpdateSpaceRole(ctx, rfOwnerID, rfSpace, rfMember, &UpdateSpaceRoleInput{Permissions: &full})
	if err != nil {
		t.Fatal(err)
	}
	if role.Permissions&high != high {
		t.Fatalf("a full write did not set bits 31/32: %d", role.Permissions)
	}

	// An old web client saving the role (only View now) sends a number.
	var body UpdateSpaceRoleInput
	if err := json.Unmarshal([]byte(`{"permissions": 1}`), &body); err != nil {
		t.Fatal(err)
	}
	role, err = s.UpdateSpaceRole(ctx, rfOwnerID, rfSpace, rfMember, &body)
	if err != nil {
		t.Fatal(err)
	}
	if role.Permissions != permissions.PermViewRoom|high {
		t.Errorf("legacy write = %d, want View + bits 31/32 kept", role.Permissions)
	}

	// A new client clears them with the string form.
	if err := json.Unmarshal([]byte(`{"permissions": "1"}`), &body); err != nil {
		t.Fatal(err)
	}
	role, err = s.UpdateSpaceRole(ctx, rfOwnerID, rfSpace, rfMember, &body)
	if err != nil {
		t.Fatal(err)
	}
	if role.Permissions != permissions.PermViewRoom {
		t.Errorf("full write = %d, want View only", role.Permissions)
	}

	// A create from an old client: the low 31 bits, even when the number carried more.
	var create CreateSpaceRoleInput
	if err := json.Unmarshal([]byte(`{"name": "ci", "permissions": 6442450947}`), &create); err != nil {
		t.Fatal(err)
	}
	created, err := s.CreateSpaceRole(ctx, rfOwnerID, rfSpace, &create)
	if err != nil {
		t.Fatal(err)
	}
	if created.Permissions != 3 {
		t.Errorf("legacy create = %d, want 3", created.Permissions)
	}

	// Unknown bits in the string form never decode.
	if err := json.Unmarshal([]byte(`{"permissions": "17179869184"}`), &body); !permissions.IsInputError(err) {
		t.Errorf("1<<34 as a string decoded: %v", err)
	}
}

func TestOverrideWritesKeepHighBitsFromLegacyClients(t *testing.T) {
	ctx := context.Background()
	w := privateWorld(t)
	high := permissions.PermManageWebhooks | permissions.PermMasquerade
	put := func(raw string) SpaceRoomRoleOverride {
		t.Helper()
		var in PutRoomRoleOverrideInput
		if err := json.Unmarshal([]byte(raw), &in); err != nil {
			t.Fatal(err)
		}
		if err := w.svc.PutRoomRoleOverride(ctx, rfOwnerID, rfSpace, roomPublic, rfMember, &in); err != nil {
			t.Fatal(err)
		}
		return w.repo.roleOv[roomPublic][rfMember]
	}
	o := put(`{"allow": "6442450945", "deny": "0"}`)
	if o.Allow != permissions.PermViewRoom|high || o.Deny != 0 {
		t.Fatalf("full override = %+v", o)
	}
	o = put(`{"allow": "2147483648", "deny": "4294967296"}`)
	if o.Allow != permissions.PermManageWebhooks || o.Deny != permissions.PermMasquerade {
		t.Fatalf("full override = %+v", o)
	}
	// The old client turns View on: allow 1, deny 0 as numbers.
	o = put(`{"allow": 1, "deny": 0}`)
	if o.Allow != permissions.PermViewRoom|permissions.PermManageWebhooks || o.Deny != permissions.PermMasquerade {
		t.Errorf("legacy override = allow %d deny %d, want the stored bits 31/32 kept", o.Allow, o.Deny)
	}
	// A negative int32 from `1 << 31` is repaired, not stored.
	o = put(`{"allow": -2147483647, "deny": 0}`)
	if o.Allow != permissions.PermViewRoom|permissions.PermManageWebhooks {
		t.Errorf("negative legacy allow = %d", o.Allow)
	}
}

func TestNoSendClearsMasqueradeNotManageWebhooks(t *testing.T) {
	got := applyImplicitRoomRules(permissions.PermViewRoom | permissions.PermManageWebhooks | permissions.PermMasquerade)
	if got != permissions.PermViewRoom|permissions.PermManageWebhooks {
		t.Errorf("without Send = %d, want View + Manage Webhooks", got)
	}
	all := permissions.PermViewRoom | permissions.PermSendMessages | permissions.PermMasquerade
	if applyImplicitRoomRules(all) != all {
		t.Error("Masquerade cleared although Send is held")
	}
}
