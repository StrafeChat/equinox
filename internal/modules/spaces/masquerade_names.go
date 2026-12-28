package spaces

import (
	"context"
	"sync"
	"time"

	"github.com/StrafeChat/equinox/internal/modules/permissions"
)

// The names a webhook (and, later, a bridged person) may not post under in a space: its staff
// and its roles (internal/masquerade, rule 3). Staff is the owner and every member holding a
// role with a moderation bit; their usernames, display names and space nicknames all count.

// moderationBits are the bits that make a member staff for the masquerade name rule.
const moderationBits = permissions.PermAdministrator | permissions.PermManageSpace | permissions.PermManageRoles |
	permissions.PermKickMembers | permissions.PermBanMembers | permissions.PermTimeoutMembers | permissions.PermManageMessages | permissions.PermManageWebhooks

// MasqueradeNames are a space's staff and role names, for masquerade.Rules.
type MasqueradeNames struct {
	Staff []string
	Roles []string
}

// masqueradeNamesTTL is how long a space's list is kept in this process: staff change seldom,
// and a webhook may post five times in two seconds.
const masqueradeNamesTTL = 30 * time.Second

type cachedNames struct {
	names *MasqueradeNames
	at    time.Time
}

var masqueradeNameCache sync.Map // spaceID -> cachedNames

// SpaceMasqueradeNames returns the names nothing may masquerade as in a space.
func (s *Service) SpaceMasqueradeNames(ctx context.Context, spaceID int64) (*MasqueradeNames, error) {
	if v, ok := masqueradeNameCache.Load(spaceID); ok {
		if c := v.(cachedNames); time.Since(c.at) < masqueradeNamesTTL {
			return c.names, nil
		}
	}
	sp, err := s.repo.GetByID(ctx, spaceID)
	if err != nil {
		return nil, err
	}
	if sp == nil {
		return nil, ErrSpaceNotFound
	}
	roles, err := s.repo.ListSpaceRoles(ctx, spaceID)
	if err != nil {
		return nil, err
	}
	out := &MasqueradeNames{}
	staffRoles := map[int64]bool{}
	for _, r := range roles {
		if r.ID != sp.EveryoneRoleID {
			out.Roles = append(out.Roles, r.Name)
		}
		if r.Permissions&moderationBits != 0 {
			staffRoles[r.ID] = true
		}
	}
	members, err := s.repo.ListMembers(ctx, spaceID)
	if err != nil {
		return nil, err
	}
	ids := []int64{sp.OwnerID}
	for _, m := range members {
		staff := m.UserID == sp.OwnerID
		for _, rid := range m.RoleIDs {
			if staffRoles[rid] {
				staff = true
				break
			}
		}
		if !staff {
			continue
		}
		if m.UserID != sp.OwnerID {
			ids = append(ids, m.UserID)
		}
		if m.Nickname != "" {
			out.Staff = append(out.Staff, m.Nickname)
		}
	}
	if s.userRepo != nil {
		if users, err := s.userRepo.GetByIDs(ctx, ids); err == nil {
			for _, u := range users {
				if u == nil {
					continue
				}
				out.Staff = append(out.Staff, u.Username)
				if u.DisplayName != "" {
					out.Staff = append(out.Staff, u.DisplayName)
				}
			}
		}
	}
	masqueradeNameCache.Store(spaceID, cachedNames{names: out, at: time.Now()})
	return out, nil
}
