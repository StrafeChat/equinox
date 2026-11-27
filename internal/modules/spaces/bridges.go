package spaces

import (
	"context"
	"sync"
	"sync/atomic"
	"time"

	"github.com/StrafeChat/equinox/internal/masquerade"
	"github.com/StrafeChat/equinox/internal/modules/permissions"
)

// What bridges (internal/modules/webhooks) ask of a space: what a member with no roles may do
// in a room (a bridged person is held to exactly that), whether a room is open to everyone,
// and whether a bridged person's name is some member's. And what a space's room objects say
// about them: each room's bridges, as public summaries (BridgeDirectory).

// BridgeDirectory lists a space's bridges by room, as the public summaries room objects carry
// (`bridges`): what a room is bridged with is for everyone who can view it. Implemented by the
// webhooks module, which caches it per space.
type BridgeDirectory interface {
	RoomBridges(ctx context.Context, spaceID int64) map[int64][]map[string]interface{}
}

var bridgeDirectory atomic.Value // bridgeDirectoryBox

type bridgeDirectoryBox struct{ d BridgeDirectory }

// SetBridgeDirectory installs the bridges' directory for every spaces service of the process
// (the API's several and the gateway's), as SetActivityStore does for activities.
func SetBridgeDirectory(d BridgeDirectory) { bridgeDirectory.Store(bridgeDirectoryBox{d: d}) }

// attachBridges adds `bridges` to the room objects of a space that have any.
func attachBridges(ctx context.Context, spaceID int64, roomsByID map[int64]map[string]interface{}) {
	box, _ := bridgeDirectory.Load().(bridgeDirectoryBox)
	if box.d == nil || len(roomsByID) == 0 {
		return
	}
	for roomID, list := range box.d.RoomBridges(ctx, spaceID) {
		if m := roomsByID[roomID]; m != nil && len(list) > 0 {
			m["bridges"] = list
		}
	}
}

// EveryoneRoomPermissions is what a member holding no role but @everyone has in a room: the
// overwrite stack for @everyone alone, with the implicit rules. A bridged person (a puppet)
// is held to this.
func (s *Service) EveryoneRoomPermissions(ctx context.Context, spaceID, roomID int64) (int64, error) {
	snap, err := s.permissionSnapshot(ctx, spaceID, roomID)
	if err != nil {
		return 0, err
	}
	base := snap.basePermissions(nil)
	if permissions.Has(base, permissions.PermAdministrator) {
		return permissions.AllRoom, nil
	}
	ov := snap.EffectiveRoomOverrides(roomID)
	if m := snap.Meta[roomID]; m.Thread && m.Private {
		return 0, nil
	}
	return resolveEffectiveRoomPermissions(base, snap.EveryoneRoleID, nil, 0, ov.Roles, ov.Users), nil
}

// RoomAudience says whether everyone in the space may view a room and, when not, how many
// members can (what a bridge's private-room acknowledgement names). It fails closed: an
// unreadable snapshot is "not open, nobody".
func (s *Service) RoomAudience(ctx context.Context, spaceID, roomID int64) (open bool, audience int) {
	viewers, everyone := s.ViewersOf(ctx, spaceID, roomID)
	if everyone {
		n, err := s.repo.CountMembers(ctx, spaceID)
		if err != nil {
			n = 0
		}
		return true, n
	}
	return false, len(viewers)
}

// memberNamesTTL is how long a space's member-name index is kept in this process: it is read
// when a bridged person is first seen or renamed, not per message.
const memberNamesTTL = 60 * time.Second

type memberNameEntry struct {
	userID   int64
	username string
}

type cachedMemberNames struct {
	byName map[string]memberNameEntry
	at     time.Time
}

var memberNameCache sync.Map // spaceID -> cachedMemberNames

// MemberNamed finds the member of a space whose username, display name or space nickname has
// the same skeleton (internal/masquerade) as name: a bridged "Alice" next to a Strafe @alice,
// which clients mark "Not the Strafe account @alice". ok is false when nobody matches.
func (s *Service) MemberNamed(ctx context.Context, spaceID int64, name string) (userID int64, username string, ok bool) {
	sk := masquerade.Skeleton(name)
	if sk == "" {
		return 0, "", false
	}
	var index map[string]memberNameEntry
	if v, hit := memberNameCache.Load(spaceID); hit {
		if c := v.(cachedMemberNames); time.Since(c.at) < memberNamesTTL {
			index = c.byName
		}
	}
	if index == nil {
		members, err := s.repo.ListMembers(ctx, spaceID)
		if err != nil {
			return 0, "", false
		}
		index = make(map[string]memberNameEntry, len(members)*2)
		ids := make([]int64, 0, len(members))
		nicks := make(map[int64]string, len(members))
		for _, m := range members {
			ids = append(ids, m.UserID)
			if m.Nickname != "" {
				nicks[m.UserID] = m.Nickname
			}
		}
		if s.userRepo != nil && len(ids) > 0 {
			if users, err := s.userRepo.GetByIDs(ctx, ids); err == nil {
				for _, u := range users {
					if u == nil || u.IsDeleted() || u.Bot {
						continue
					}
					handle := u.Username
					if u.IsRemote() && u.HomeDomain != "" {
						handle += "@" + u.HomeDomain
					}
					e := memberNameEntry{userID: u.ID, username: handle}
					for _, n := range []string{u.Username, u.DisplayName, nicks[u.ID]} {
						if k := masquerade.Skeleton(n); k != "" {
							if _, taken := index[k]; !taken {
								index[k] = e
							}
						}
					}
				}
			}
		}
		memberNameCache.Store(spaceID, cachedMemberNames{byName: index, at: time.Now()})
	}
	e, found := index[sk]
	return e.userID, e.username, found
}
