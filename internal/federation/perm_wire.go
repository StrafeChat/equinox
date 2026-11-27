package federation

import (
	"github.com/StrafeChat/equinox/internal/modules/permissions"
	"github.com/StrafeChat/equinox/internal/modules/spaces"
)

// Permission values in space-management forwards (role.create, role.update, override.put,
// bot.install) travel in two fields, so a mirror and an origin of any age agree on them:
//
//   - the plain field ("permissions", "allow", "deny") is a JSON number holding bits 0-30.
//     It is all an origin that predates bits 31 and up reads, and on a current origin it is
//     the legacy form (permissions.Input): the stored value's bits 31 and up are kept. An
//     older mirror sends only this, so it can never strip a bit it cannot see;
//   - the "_full" field ("permissions_full", ...) is the whole value as a decimal string,
//     sent when the member's own client wrote the full form. A current origin prefers it;
//     an older one ignores the unknown field.
//
// Reads (the snapshot, SpaceRoleWire, SpaceOverrideWire) stay plain numbers: Go reads an
// int64 exactly, and an older mirror stores bits it does not know without harm.

// permToWire splits an Input into the two wire fields.
func permToWire(in permissions.Input) (int64, string) {
	if in.Legacy {
		return in.Value & permissions.LegacyMask, ""
	}
	full, _ := in.MarshalJSON() // a quoted decimal string
	return in.Value & permissions.LegacyMask, string(full[1 : len(full)-1])
}

// permFromWire joins the two wire fields back into an Input: the full string when there is
// one, else the number with the legacy rule.
func permFromWire(n int64, full string) (permissions.Input, error) {
	if full != "" {
		v, err := permissions.ParseFull(full)
		if err != nil {
			return permissions.Input{}, err
		}
		return permissions.Full(v), nil
	}
	return permissions.Legacy(n), nil
}

// manageRoleCreate is role.create's params (an older mirror sends spaces.CreateSpaceRoleInput
// with a numeric permissions, which decodes here unchanged).
type manageRoleCreate struct {
	Name            string `json:"name"`
	Permissions     int64  `json:"permissions"`
	PermissionsFull string `json:"permissions_full,omitempty"`
	Color           int    `json:"color,omitempty"`
	Hoist           bool   `json:"hoist,omitempty"`
	Mentionable     bool   `json:"mentionable,omitempty"`
}

func roleCreateToWire(in *spaces.CreateSpaceRoleInput) manageRoleCreate {
	n, full := permToWire(in.Permissions)
	return manageRoleCreate{Name: in.Name, Permissions: n, PermissionsFull: full, Color: in.Color, Hoist: in.Hoist, Mentionable: in.Mentionable}
}

func (w manageRoleCreate) input() (*spaces.CreateSpaceRoleInput, error) {
	p, err := permFromWire(w.Permissions, w.PermissionsFull)
	if err != nil {
		return nil, err
	}
	return &spaces.CreateSpaceRoleInput{Name: w.Name, Permissions: p, Color: w.Color, Hoist: w.Hoist, Mentionable: w.Mentionable}, nil
}

// manageRolePatch is role.update's "update" (spaces.UpdateSpaceRoleInput on the wire, with the
// permissions split as above).
type manageRolePatch struct {
	Name            *string `json:"name,omitempty"`
	Permissions     *int64  `json:"permissions,omitempty"`
	PermissionsFull *string `json:"permissions_full,omitempty"`
	Position        *int    `json:"position,omitempty"`
	Color           *int    `json:"color,omitempty"`
	Hoist           *bool   `json:"hoist,omitempty"`
	Mentionable     *bool   `json:"mentionable,omitempty"`
}

func rolePatchToWire(in *spaces.UpdateSpaceRoleInput) manageRolePatch {
	w := manageRolePatch{Name: in.Name, Position: in.Position, Color: in.Color, Hoist: in.Hoist, Mentionable: in.Mentionable}
	if in.Permissions != nil {
		n, full := permToWire(*in.Permissions)
		w.Permissions = &n
		if full != "" {
			w.PermissionsFull = &full
		}
	}
	return w
}

func (w manageRolePatch) input() (*spaces.UpdateSpaceRoleInput, error) {
	in := &spaces.UpdateSpaceRoleInput{Name: w.Name, Position: w.Position, Color: w.Color, Hoist: w.Hoist, Mentionable: w.Mentionable}
	if w.Permissions != nil || w.PermissionsFull != nil {
		var n int64
		var full string
		if w.Permissions != nil {
			n = *w.Permissions
		}
		if w.PermissionsFull != nil {
			full = *w.PermissionsFull
		}
		p, err := permFromWire(n, full)
		if err != nil {
			return nil, err
		}
		in.Permissions = &p
	}
	return in, nil
}
