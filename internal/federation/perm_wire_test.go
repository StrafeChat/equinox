package federation

import (
	"encoding/json"
	"testing"

	"github.com/StrafeChat/equinox/internal/modules/permissions"
	"github.com/StrafeChat/equinox/internal/modules/spaces"
)

func TestPermWireBothForms(t *testing.T) {
	high := permissions.PermManageWebhooks | permissions.PermMasquerade
	n, full := permToWire(permissions.Full(permissions.PermViewRoom | high))
	if n != permissions.PermViewRoom || full != "6442450945" {
		t.Fatalf("full -> %d, %q", n, full)
	}
	in, err := permFromWire(n, full)
	if err != nil || in != permissions.Full(permissions.PermViewRoom|high) {
		t.Fatalf("back = %+v, %v", in, err)
	}
	n, full = permToWire(permissions.Legacy(3))
	if n != 3 || full != "" {
		t.Fatalf("legacy -> %d, %q", n, full)
	}
	if in, _ := permFromWire(n, full); !in.Legacy || in.Resolve(high) != 3|high {
		t.Errorf("legacy back = %+v", in)
	}
	if _, err := permFromWire(0, "17179869184"); err == nil {
		t.Error("an unknown bit in the full form was accepted")
	}
}

// What an older origin reads (int64 fields, unknown fields ignored) from a current mirror,
// and what a current origin reads from an older mirror.
func TestRoleCreateWireAcrossVersions(t *testing.T) {
	high := permissions.PermManageWebhooks | permissions.PermMasquerade
	b, _ := json.Marshal(roleCreateToWire(&spaces.CreateSpaceRoleInput{Name: "ci", Permissions: permissions.Full(3 | high)}))
	var old struct {
		Name        string `json:"name"`
		Permissions int64  `json:"permissions"`
	}
	if err := json.Unmarshal(b, &old); err != nil || old.Permissions != 3 || old.Name != "ci" {
		t.Fatalf("an older origin reads %+v, %v from %s", old, err, b)
	}
	var cur manageRoleCreate
	if err := json.Unmarshal(b, &cur); err != nil {
		t.Fatal(err)
	}
	in, err := cur.input()
	if err != nil || in.Permissions != permissions.Full(3|high) {
		t.Fatalf("a current origin reads %+v, %v", in, err)
	}

	// An older mirror sends spaces.CreateSpaceRoleInput as it was: a number.
	var fromOld manageRoleCreate
	if err := json.Unmarshal([]byte(`{"name":"x","permissions":-2147483645}`), &fromOld); err != nil {
		t.Fatal(err)
	}
	in, _ = fromOld.input()
	if !in.Permissions.Legacy || in.Permissions.Resolve(0) != 3 {
		t.Errorf("older mirror's create = %+v", in.Permissions)
	}
}

func TestRolePatchAndOverrideWire(t *testing.T) {
	p := permissions.Full(permissions.PermMasquerade)
	b, _ := json.Marshal(manageRoleUpdate{Role: "1", Update: rolePatchToWire(&spaces.UpdateSpaceRoleInput{Permissions: &p})})
	var back manageRoleUpdate
	if err := json.Unmarshal(b, &back); err != nil {
		t.Fatal(err)
	}
	in, err := back.Update.input()
	if err != nil || in.Permissions == nil || *in.Permissions != p {
		t.Fatalf("patch round trip = %+v, %v (%s)", in, err, b)
	}
	// A position-only patch carries no permissions at all.
	pos := 3
	in, _ = rolePatchToWire(&spaces.UpdateSpaceRoleInput{Position: &pos}).input()
	if in.Permissions != nil {
		t.Error("a position-only patch grew a permissions value")
	}

	var o manageOverride
	if err := json.Unmarshal([]byte(`{"room":"1","role":"2","allow":1,"deny":0}`), &o); err != nil {
		t.Fatal(err)
	}
	allow, deny, err := o.inputs()
	if err != nil || !allow.Legacy || !deny.Legacy {
		t.Errorf("older mirror's override = %+v %+v %v", allow, deny, err)
	}
	o = manageOverride{Room: "1", Role: "2"}
	o.Allow, o.AllowFull = permToWire(permissions.Full(permissions.PermManageWebhooks))
	allow, _, _ = o.inputs()
	if allow != permissions.Full(permissions.PermManageWebhooks) {
		t.Errorf("full override = %+v", allow)
	}
}
