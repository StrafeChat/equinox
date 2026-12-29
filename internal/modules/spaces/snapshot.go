package spaces

import (
	"context"
	"errors"
	"sort"
	"strings"
	"sync"
	"time"

	"github.com/StrafeChat/equinox/internal/id"
	"github.com/StrafeChat/equinox/internal/logger"
	"github.com/StrafeChat/equinox/internal/modules/permissions"
	"github.com/StrafeChat/equinox/internal/modules/rooms"
	"github.com/StrafeChat/equinox/internal/safego"
)

// RoomOverrides is every permission override on one room.
type RoomOverrides struct {
	Roles []SpaceRoomRoleOverride `json:"roles"`
	Users []SpaceRoomUserOverride `json:"users"`
}

// RoomMeta is the little bit of a room the permission resolver needs beyond its overrides:
// its parent, whether it is a channel synced to that parent section (follows the section's
// overrides instead of its own - Discord's category sync), or a thread (always resolves
// through its parent channel), and whether a thread is private (members only).
type RoomMeta struct {
	ParentID int64 `json:"parent_id"`
	Synced   bool  `json:"synced"`
	Thread   bool  `json:"thread,omitempty"`
	Private  bool  `json:"private,omitempty"`
	// AgeRestricted is the room's own mark; Snapshot.ageRestricted has the whole answer.
	AgeRestricted bool `json:"age_restricted,omitempty"`
}

func metaOf(r *rooms.Room) RoomMeta {
	m := RoomMeta{
		Synced: r.PermissionsSynced != nil && *r.PermissionsSynced, Thread: r.Type == rooms.TypeThread,
		Private: r.ThreadIsPrivate(), AgeRestricted: r.IsAgeRestricted(),
	}
	if r.ParentID != nil {
		m.ParentID = *r.ParentID
	}
	return m
}

// Snapshot is everything needed to resolve any member's permissions anywhere in a space
// without touching the database again: the owner, the @everyone role, every role and every
// room's overrides. It is what a Discord client holds per guild after GUILD_CREATE, and
// here it is also what the server consults on every message send/list instead of the
// five Scylla reads that used to run per request.
//
// Loaded from Scylla for each authorization operation. A shared cache without a durable
// revision can resurrect revoked access when a fill races invalidation or Redis fails.
type Snapshot struct {
	OwnerID        int64                   `json:"owner_id"`
	EveryoneRoleID int64                   `json:"everyone_role_id"`
	Roles          []SpaceRole             `json:"roles"`
	Overrides      map[int64]RoomOverrides `json:"overrides"`
	Meta           map[int64]RoomMeta      `json:"meta"`
	BuiltAt        time.Time               `json:"built_at"`
	// AgeRestricted: every room is for adults only. ages says who is not one (age.go).
	AgeRestricted bool `json:"age_restricted,omitempty"`
	ages          *ages
}

var errSnapshotReadInterrupted = errors.New("permission snapshot read interrupted")

const (
	snapshotBuildConcurrency = 8
)

// RoomOverridesFor returns a room's own overrides (zero value when it has none).
func (snap *Snapshot) RoomOverridesFor(roomID int64) RoomOverrides {
	if snap == nil {
		return RoomOverrides{}
	}
	return snap.Overrides[roomID]
}

// EffectiveRoomOverrides returns the overrides that actually apply to a room: its parent
// section's when the room is synced to it (Discord category sync), otherwise its own. This is
// the single place inheritance is resolved, so every permission check and the wire form agree.
func (snap *Snapshot) EffectiveRoomOverrides(roomID int64) RoomOverrides {
	if snap == nil {
		return RoomOverrides{}
	}
	if m, ok := snap.Meta[roomID]; ok && m.ParentID != 0 {
		// A thread has no overrides of its own: it is its channel's, and through the channel a
		// synced section's (Discord: threads inherit the parent channel's overwrites).
		if m.Thread {
			return snap.EffectiveRoomOverrides(m.ParentID)
		}
		if m.Synced {
			return snap.Overrides[m.ParentID]
		}
	}
	return snap.Overrides[roomID]
}

// basePermissions ORs @everyone with every role the member holds.
func (snap *Snapshot) basePermissions(memberRoleIDs []int64) int64 {
	var base int64
	byID := make(map[int64]int64, len(snap.Roles))
	for i := range snap.Roles {
		byID[snap.Roles[i].ID] = snap.Roles[i].Permissions
	}
	base = byID[snap.EveryoneRoleID]
	for _, rid := range memberRoleIDs {
		if rid == snap.EveryoneRoleID {
			continue
		}
		base |= byID[rid]
	}
	return base
}

// roomPermissions is the one rule for what a member holds in a room; base is
// basePermissions(roleIDs), passed in so a walk over many rooms resolves it once. An
// age-restricted room gives nothing to anyone it is not for (age.go). Otherwise the owner
// and Administrators hold every room bit. Anyone else gets the overwrite stack on the room's
// effective overrides, so a synced channel is judged by its section and a thread by its
// channel. A private thread exists only for its members and Manage Threads holders (Discord's
// rule); everyone else holds nothing there, not even View. threadMember is asked only for a
// private thread, and nil means nobody is in it.
func (snap *Snapshot) roomPermissions(roomID, userID, base int64, roleIDs []int64, threadMember func(userID int64) bool) int64 {
	if snap.ageKeepsOut(roomID, userID) {
		return 0
	}
	if snap.OwnerID == userID || permissions.Has(base, permissions.PermAdministrator) {
		return permissions.AllRoom
	}
	ov := snap.EffectiveRoomOverrides(roomID)
	perms := resolveEffectiveRoomPermissions(base, snap.EveryoneRoleID, roleIDs, userID, ov.Roles, ov.Users)
	if m := snap.Meta[roomID]; m.Thread && m.Private && !permissions.Has(perms, permissions.PermManageThreads) {
		if threadMember == nil || !threadMember(userID) {
			return 0
		}
	}
	return perms
}

// CanViewRoom answers "can this member view this room"; roomPermissions has the rule.
func (snap *Snapshot) CanViewRoom(roomID, userID int64, roleIDs []int64, threadMember func(userID int64) bool) bool {
	if snap == nil {
		return false
	}
	return permissions.Has(snap.roomPermissions(roomID, userID, snap.basePermissions(roleIDs), roleIDs, threadMember), permissions.PermViewRoom)
}

// openToEveryone reports whether a room may be announced to the whole space: @everyone can
// view it, and no override keeps any role or user out. A deny on one role is enough to say
// no: whoever holds it must not hear about the room. A private thread is never open, and
// neither is an age-restricted room.
func (snap *Snapshot) openToEveryone(roomID int64) bool {
	m, known := snap.Meta[roomID]
	if !known || (m.Thread && m.Private) || snap.ageRestricted(roomID) {
		// Unknown is a snapshot built before the room existed: until the next rebuild nothing
		// says the room is open, so it is not.
		return false
	}
	base := snap.basePermissions(nil)
	if permissions.Has(base, permissions.PermAdministrator) {
		return true
	}
	ov := snap.EffectiveRoomOverrides(roomID)
	if !permissions.Has(resolveEffectiveRoomPermissions(base, snap.EveryoneRoleID, nil, 0, ov.Roles, ov.Users), permissions.PermViewRoom) {
		return false
	}
	for i := range ov.Roles {
		if ov.Roles[i].RoleID != snap.EveryoneRoleID && permissions.Has(ov.Roles[i].Deny, permissions.PermViewRoom) {
			return false
		}
	}
	for i := range ov.Users {
		if permissions.Has(ov.Users[i].Deny, permissions.PermViewRoom) {
			return false
		}
	}
	return true
}

// memberBases is basePermissions for each member, in order. Precomputes the role-to-bits
// map once instead of allocating a fresh map per member. Every walk over the members starts
// here, so where a room is age-restricted it also reads their ages, together.
func (snap *Snapshot) memberBases(members []SpaceMember) []int64 {
	if snap.restrictsAnything() {
		snap.ages.load(members)
	}
	byID := make(map[int64]int64, len(snap.Roles))
	for i := range snap.Roles {
		byID[snap.Roles[i].ID] = snap.Roles[i].Permissions
	}
	everyoneBits := byID[snap.EveryoneRoleID]
	out := make([]int64, len(members))
	for i := range members {
		base := everyoneBits
		for _, rid := range members[i].RoleIDs {
			if rid == snap.EveryoneRoleID {
				continue
			}
			base |= byID[rid]
		}
		out[i] = base
	}
	return out
}

// splitViewers sorts members into those who can view a room and those who cannot; bases is
// memberBases(members).
func (snap *Snapshot) splitViewers(roomID int64, members []SpaceMember, bases []int64, threadMember func(userID int64) bool) (canView, cannotView []int64) {
	for i := range members {
		m := &members[i]
		if permissions.Has(snap.roomPermissions(roomID, m.UserID, bases[i], m.RoleIDs, threadMember), permissions.PermViewRoom) {
			canView = append(canView, m.UserID)
		} else {
			cannotView = append(cannotView, m.UserID)
		}
	}
	return canView, cannotView
}

func (s *Service) snapshotCacheEnabled() bool {
	return s.redis != nil && s.cfg != nil && s.cfg.Database.Redis.CacheEnabled
}

func (s *Service) snapshotKey(spaceID int64) string {
	prefix := ""
	if s.cfg != nil {
		prefix = s.cfg.Database.Redis.CachePrefix
		if prefix != "" && !strings.HasSuffix(prefix, ":") {
			prefix += ":"
		}
	}
	// The version segment guards against a cache poisoned by a differently-shaped snapshot -
	// e.g. during a deploy when the API and the gateway (which share this cache) briefly run
	// different versions. Bump it whenever the Snapshot struct's stored shape changes.
	// v2 added RoomMeta (parent + sync) for category permission inheritance; v3 marks threads
	// (which resolve through their channel) and private threads in it.
	return prefix + "space:snapshot:v3:" + id.Format(spaceID)
}

// Snapshot reads current permission data for this operation. Do not reuse a Redis or
// singleflight result: a fill started before a completed revocation can otherwise grant
// the old permissions to a later request, even after the cache was invalidated.
func (s *Service) Snapshot(ctx context.Context, spaceID int64) (*Snapshot, error) {
	buildCtx, cancel := context.WithTimeout(ctx, 10*time.Second)
	defer cancel()
	return s.buildSnapshot(buildCtx, spaceID, nil, true)
}

// permissionSnapshot loads only the room and inherited overrides needed for a single
// permission check. Full lists call Snapshot once and reuse it within their operation.
func (s *Service) permissionSnapshot(ctx context.Context, spaceID, roomID int64) (*Snapshot, error) {
	var only []int64
	if roomID != 0 {
		only = []int64{roomID}
	}
	return s.buildSnapshot(ctx, spaceID, only, false)
}

// invalidateSnapshot clears legacy entries for older nodes during an upgrade. Current
// nodes never read them; upgrade every API and gateway to close the old cache race.
func (s *Service) invalidateSnapshot(ctx context.Context, spaceID int64) {
	if !s.snapshotCacheEnabled() {
		return
	}
	if err := s.redis.Del(ctx, s.snapshotKey(spaceID)).Err(); err != nil {
		logger.Warn("spaces", "could not invalidate snapshot for space %d: %v", spaceID, err)
	}
}

// buildSnapshot reads the space, its roles and - for every room when all is set, else
// just `only` - the room overrides. Override partitions are read concurrently.
func (s *Service) buildSnapshot(ctx context.Context, spaceID int64, only []int64, all bool) (*Snapshot, error) {
	sp, err := s.repo.GetByID(ctx, spaceID)
	if err != nil {
		return nil, err
	}
	if sp == nil {
		return nil, ErrSpaceNotFound
	}
	everyoneID, err := s.ensureEveryoneRoleID(ctx, sp)
	if err != nil {
		return nil, err
	}
	roles, err := s.repo.ListSpaceRoles(ctx, spaceID)
	if err != nil {
		return nil, err
	}
	sortRoles(roles)
	roomIDs := only
	if all {
		rows, err := s.roomRepo.ListBySpace(ctx, spaceID)
		if err != nil {
			return nil, err
		}
		roomIDs = make([]int64, 0, len(rows))
		for _, row := range rows {
			roomIDs = append(roomIDs, row.RoomID)
		}
	}
	// Room meta (parent + synced) for the rooms in scope. A synced room resolves against its
	// section, so in the single-room (cache-off) path its parent's overrides must be loaded too.
	meta := make(map[int64]RoomMeta, len(roomIDs))
	if len(roomIDs) > 0 {
		rs, err := s.roomRepo.GetByIDs(ctx, roomIDs)
		if err != nil {
			return nil, err
		}
		for _, r := range rs {
			if r == nil {
				continue
			}
			meta[r.ID] = metaOf(r)
		}
	}
	overrideIDs := roomIDs
	if !all {
		seen := make(map[int64]struct{}, len(roomIDs))
		for _, rid := range roomIDs {
			seen[rid] = struct{}{}
		}
		// A thread resolves through its channel: pull the channel in (its meta too, since the
		// channel may itself be synced to a section) so the single-room snapshot can resolve it.
		var parents []int64
		for _, m := range meta {
			if m.Thread && m.ParentID != 0 {
				if _, ok := seen[m.ParentID]; !ok {
					seen[m.ParentID] = struct{}{}
					parents = append(parents, m.ParentID)
					overrideIDs = append(overrideIDs, m.ParentID)
				}
			}
		}
		if len(parents) > 0 {
			rs, err := s.roomRepo.GetByIDs(ctx, parents)
			if err != nil {
				return nil, err
			}
			for _, r := range rs {
				if r == nil {
					continue
				}
				meta[r.ID] = metaOf(r)
			}
			// An orphaned thread has no known inheritance chain. Empty parent
			// metadata must not turn a Section deny into default access.
			for _, parentID := range parents {
				if _, known := meta[parentID]; !known {
					return nil, rooms.ErrRoomNotFound
				}
			}
		}
		for _, m := range meta {
			if m.Synced && m.ParentID != 0 {
				if _, ok := seen[m.ParentID]; !ok {
					seen[m.ParentID] = struct{}{}
					overrideIDs = append(overrideIDs, m.ParentID)
				}
			}
		}
	}
	snap := &Snapshot{
		OwnerID:        sp.OwnerID,
		EveryoneRoleID: everyoneID,
		Roles:          roles,
		Overrides:      make(map[int64]RoomOverrides, len(overrideIDs)),
		Meta:           meta,
		BuiltAt:        time.Now().UTC(),
		AgeRestricted:  sp.AgeRestricted,
		ages:           s.ages(ctx),
	}
	var (
		mu       sync.Mutex
		wg       sync.WaitGroup
		firstErr error
		sem      = make(chan struct{}, snapshotBuildConcurrency)
	)
	for _, roomID := range overrideIDs {
		roomID := roomID
		wg.Add(1)
		sem <- struct{}{}
		go safego.Run("spaces", func() {
			defer wg.Done()
			defer func() { <-sem }()
			complete := false
			defer func() {
				// safego recovers a failed reader; that must not leave a
				// successful snapshot with the missing denies treated as empty.
				if !complete {
					mu.Lock()
					if firstErr == nil {
						firstErr = errSnapshotReadInterrupted
					}
					mu.Unlock()
				}
			}()
			ro, err1 := s.repo.ListRoomRoleOverrides(ctx, spaceID, roomID)
			uo, err2 := s.repo.ListRoomUserOverrides(ctx, spaceID, roomID)
			mu.Lock()
			defer mu.Unlock()
			if err1 != nil || err2 != nil {
				if firstErr == nil {
					if err1 != nil {
						firstErr = err1
					} else {
						firstErr = err2
					}
				}
				return
			}
			if len(ro) > 0 || len(uo) > 0 {
				snap.Overrides[roomID] = RoomOverrides{Roles: ro, Users: uo}
			}
			complete = true
		})
	}
	wg.Wait()
	if firstErr != nil {
		return nil, firstErr
	}
	return snap, nil
}

func sortRoles(roles []SpaceRole) {
	sort.Slice(roles, func(i, j int) bool {
		if roles[i].Position != roles[j].Position {
			return roles[i].Position < roles[j].Position
		}
		return roles[i].ID < roles[j].ID
	})
}

// SpaceRoles returns a space's roles sorted by position, from the snapshot.
func (s *Service) SpaceRoles(ctx context.Context, spaceID int64) ([]SpaceRole, error) {
	snap, err := s.permissionSnapshot(ctx, spaceID, 0)
	if err != nil {
		return nil, err
	}
	return snap.Roles, nil
}

// RoleMap is the wire form of a role, shared by REST responses, gateway events and the
// READY payload so every path agrees on the shape.
func RoleMap(r *SpaceRole) map[string]interface{} {
	m := map[string]interface{}{
		"id":          id.Format(r.ID),
		"name":        r.Name,
		"permissions": r.Permissions,
		"position":    r.Position,
		"color":       r.Color,
		"hoist":       r.Hoist,
		"mentionable": r.Mentionable,
		"created_at":  r.CreatedAt,
		"updated_at":  r.UpdatedAt,
	}
	if r.BotID != 0 {
		m["bot_id"] = id.Format(r.BotID)
	}
	return m
}

// RoleMaps converts a role list for a payload.
func RoleMaps(roles []SpaceRole) []map[string]interface{} {
	out := make([]map[string]interface{}, 0, len(roles))
	for i := range roles {
		out = append(out, RoleMap(&roles[i]))
	}
	return out
}

// OverrideMaps is the wire form of a room's overrides: role overrides then user
// overrides, always non-nil so clients can tell "no overrides" from "not included".
func OverrideMaps(o RoomOverrides) (roles []map[string]interface{}, users []map[string]interface{}) {
	roles = make([]map[string]interface{}, 0, len(o.Roles))
	for i := range o.Roles {
		r := &o.Roles[i]
		roles = append(roles, map[string]interface{}{
			"role_id":    id.Format(r.RoleID),
			"allow":      r.Allow & permissions.AllRoom,
			"deny":       r.Deny & permissions.AllRoom,
			"created_at": r.CreatedAt,
			"updated_at": r.UpdatedAt,
		})
	}
	users = make([]map[string]interface{}, 0, len(o.Users))
	for i := range o.Users {
		u := &o.Users[i]
		users = append(users, map[string]interface{}{
			"user_id":    id.Format(u.UserID),
			"allow":      u.Allow & permissions.AllRoom,
			"deny":       u.Deny & permissions.AllRoom,
			"created_at": u.CreatedAt,
			"updated_at": u.UpdatedAt,
		})
	}
	return roles, users
}

// AttachOverrides adds a room's overrides to its wire map under the keys the client reads.
func AttachOverrides(m map[string]interface{}, o RoomOverrides) map[string]interface{} {
	roles, users := OverrideMaps(o)
	m["permission_overrides"] = roles
	m["user_overrides"] = users
	return m
}
