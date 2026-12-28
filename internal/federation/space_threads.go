package federation

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"slices"
	"time"

	"github.com/gofiber/fiber/v3"

	"github.com/StrafeChat/equinox/internal/id"
	"github.com/StrafeChat/equinox/internal/logger"
	"github.com/StrafeChat/equinox/internal/modules/auth"
	"github.com/StrafeChat/equinox/internal/modules/rooms"
	"github.com/StrafeChat/equinox/internal/modules/spaces"
	"github.com/StrafeChat/equinox/internal/modules/threads"
)

// Who is in a thread, across instances (threads/members.go). The origin relays each change with
// POST /spaces/threads/members to the instances with someone who may view the thread, puts the
// whole lists in the snapshot, and does what a mirror's members ask through the thread.*
// operations of /spaces/manage.

// ThreadMemberWire is someone in a thread, by FID.
type ThreadMemberWire struct {
	User     string    `json:"user"`
	JoinedAt time.Time `json:"joined_at"`
}

// SpaceThreadMembersEvent: POST /spaces/threads/members - the origin reports who came to a
// thread and who went. Room is the origin's id. Added may name people who were in it already.
type SpaceThreadMembersEvent struct {
	Space   SpaceRef           `json:"space"`
	Room    string             `json:"room"`
	Added   []ThreadMemberWire `json:"added,omitempty"`
	Removed []string           `json:"removed,omitempty"`
}

// SpaceThreadMembers is everyone in one thread, in a snapshot.
type SpaceThreadMembers struct {
	Room    string             `json:"room"`
	Members []ThreadMemberWire `json:"members"`
}

type manageThreadMember struct {
	Room string `json:"room"`
	User string `json:"user,omitempty"` // whom, for add and remove
}

const (
	// maxThreadMembersEvent bounds what one relay is taken to say.
	maxThreadMembersEvent = 5000
	// maxSnapshotPublicMembers is where a snapshot stops listing the members of public threads:
	// they are a convenience there, while a private thread's decide who sees it.
	maxSnapshotPublicMembers = 5000
	// maxSnapshotPrivateMembers keeps the snapshot within what a peer reads.
	maxSnapshotPrivateMembers = 20000
)

// ---- origin side ----------------------------------------------------------------------------

func (s *Service) threadMembersWire(ctx context.Context, list []rooms.ThreadMember) []ThreadMemberWire {
	ids := make([]int64, 0, len(list))
	for _, m := range list {
		ids = append(ids, m.UserID)
	}
	users, _ := s.users.GetByIDs(ctx, ids)
	out := make([]ThreadMemberWire, 0, len(list))
	for i, m := range list {
		if i < len(users) && users[i] != nil {
			out = append(out, ThreadMemberWire{User: s.FIDOf(users[i]), JoinedAt: m.JoinedAt})
		}
	}
	return out
}

// homesOf is the instances among peers where these people live.
func (s *Service) homesOf(ctx context.Context, userIDs []int64, peers map[string]struct{}) map[string]struct{} {
	out := map[string]struct{}{}
	users, _ := s.users.GetByIDs(ctx, userIDs)
	for _, u := range users {
		if u != nil && u.IsRemote() {
			if _, ok := peers[u.HomeDomain]; ok {
				out[u.HomeDomain] = struct{}{}
			}
		}
	}
	return out
}

func (s *Service) AfterThreadMembersChanged(ctx context.Context, room *rooms.Room, added []rooms.ThreadMember, removed []int64) {
	if s.threads == nil || room.SpaceID == nil {
		return
	}
	all := s.spacePeers(ctx, *room.SpaceID)
	if len(all) == 0 {
		return
	}
	s.sendThreadMembers(ctx, room, all, added, removed)
	// Two changes of one person can be written in one order and queued in the other, which would
	// leave the mirrors with the wrong one: what was said is compared with what is, and whoever
	// wrote last says it again.
	now, err := s.threads.MembersOf(ctx, room.ID)
	if err != nil {
		logger.Err("federation", err, map[string]any{"room_id": room.ID, "stage": "thread members"})
		return
	}
	in := make(map[int64]rooms.ThreadMember, len(now))
	for _, m := range now {
		in[m.UserID] = m
	}
	var back []rooms.ThreadMember
	var gone []int64
	for _, m := range added {
		if _, ok := in[m.UserID]; !ok {
			gone = append(gone, m.UserID)
		}
	}
	for _, uid := range removed {
		if m, ok := in[uid]; ok {
			back = append(back, m)
		}
	}
	if len(back)+len(gone) > 0 {
		s.sendThreadMembers(ctx, room, all, back, gone)
	}
}

func (s *Service) sendThreadMembers(ctx context.Context, room *rooms.Room, all map[string]struct{}, added []rooms.ThreadMember, removed []int64) {
	to := s.channelPeers(ctx, *room.SpaceID, room.ID)
	if to == nil {
		to = map[string]struct{}{}
	}
	ev := SpaceThreadMembersEvent{Space: s.spaceRef(ctx, *room.SpaceID), Room: id.Format(room.ID), Added: s.threadMembersWire(ctx, added)}
	// Instances whose last viewer this took away.
	blind := map[string]struct{}{}
	if len(removed) > 0 {
		for d := range s.homesOf(ctx, removed, all) {
			if _, ok := to[d]; !ok {
				blind[d] = struct{}{}
			}
		}
		for _, uid := range removed {
			if fid, err := s.fidOfLocal(ctx, uid); err == nil {
				ev.Removed = append(ev.Removed, fid)
			}
		}
	}
	if len(ev.Added)+len(ev.Removed) == 0 {
		return
	}
	if room.ThreadIsPrivate() && len(added) > 0 {
		// An instance whose first member just came to a private thread has not heard who else
		// is in it.
		ids := make([]int64, 0, len(added))
		for _, m := range added {
			ids = append(ids, m.UserID)
		}
		homes := s.homesOf(ctx, ids, to)
		if list, err := s.threads.MembersOf(ctx, room.ID); err == nil && len(homes) > 0 && len(list) <= maxThreadMembersEvent {
			whole := ev
			whole.Added = s.threadMembersWire(ctx, list)
			s.fanOut(ctx, homes, http.MethodPost, "/spaces/threads/members", whole)
			for d := range homes {
				delete(to, d)
			}
		}
	}
	s.fanOut(ctx, to, http.MethodPost, "/spaces/threads/members", ev)
	if len(blind) > 0 {
		// Nobody there may see the thread now, so who else is in it is not theirs to keep.
		// Their own people who are in it without seeing it stay: a role may show it to them.
		var left []ThreadMemberWire
		if list, err := s.threads.MembersOf(ctx, room.ID); err == nil && len(list) <= maxThreadMembersEvent {
			left = s.threadMembersWire(ctx, list)
		}
		for d := range blind {
			gone := SpaceThreadMembersEvent{Space: ev.Space, Room: ev.Room, Removed: slices.Clone(ev.Removed)}
			for _, w := range left {
				if _, home, err := ParseFID(w.User); err == nil && home != d {
					gone.Removed = append(gone.Removed, w.User)
				}
			}
			s.fanOut(ctx, map[string]struct{}{d: {}}, http.MethodPost, "/spaces/threads/members", gone)
		}
	}
}

// snapshotThreadMembers is who is in the threads peer has a viewer of, and which of peer's own
// people are in the others. Nil when that cannot be told, because a private thread left out
// means peer holds nobody in it.
func (s *Service) snapshotThreadMembers(ctx context.Context, spaceID int64, peer string, list []*rooms.Room) *[]SpaceThreadMembers {
	out := []SpaceThreadMembers{}
	if s.threads == nil {
		return nil
	}
	var private, public []int64
	for _, r := range list {
		switch {
		case r.Type != rooms.TypeThread:
		case r.ThreadIsPrivate():
			private = append(private, r.ID)
		case !r.ThreadIsArchived():
			public = append(public, r.ID)
		}
	}
	if len(private)+len(public) == 0 {
		return &out
	}
	failed := func(err error) *[]SpaceThreadMembers {
		logger.Err("federation", err, map[string]any{"space_id": spaceID, "stage": "snapshot thread members"})
		return nil
	}
	members, err := s.spaceSvc.Members(ctx, spaceID)
	if err != nil {
		return failed(err)
	}
	fids := make(map[int64]string, len(members))
	theirs := map[int64]struct{}{}
	for _, m := range members {
		if m.User == nil {
			continue
		}
		fids[m.User.ID] = s.FIDOf(m.User)
		if m.User.IsRemote() && m.User.HomeDomain == peer {
			theirs[m.User.ID] = struct{}{}
		}
	}
	seen, err := s.spaceSvc.RoomsSeenBy(ctx, spaceID, slices.Concat(private, public), theirs)
	if err != nil {
		return failed(err)
	}
	total := 0
	put := func(rid int64) error {
		rows, err := s.threads.MembersOf(ctx, rid)
		if err != nil {
			return err
		}
		e := SpaceThreadMembers{Room: id.Format(rid), Members: make([]ThreadMemberWire, 0, len(rows))}
		for _, m := range rows {
			// Without a viewer there, only their own people in it, whom a role may let in later.
			if _, own := theirs[m.UserID]; !seen[rid] && !own {
				continue
			}
			if fid := fids[m.UserID]; fid != "" {
				e.Members = append(e.Members, ThreadMemberWire{User: fid, JoinedAt: m.JoinedAt})
			}
		}
		if len(e.Members) > 0 {
			total += len(e.Members)
			out = append(out, e)
		}
		return nil
	}
	for _, rid := range private {
		if err := put(rid); err != nil {
			return failed(err)
		}
		if total > maxSnapshotPrivateMembers {
			return failed(errors.New("too many members of private threads"))
		}
	}
	total = 0
	for _, rid := range public {
		if total >= maxSnapshotPublicMembers {
			break
		}
		if err := put(rid); err != nil {
			return failed(err)
		}
	}
	return &out
}

// runThreadOp is runSpaceOp for thread.*, at the origin.
func (s *Service) runThreadOp(ctx context.Context, op string, actor *auth.User, spaceID int64, params json.RawMessage) error {
	var p manageThreadMember
	if err := decodeParams(params, &p); err != nil {
		return err
	}
	rid, err := id.Parse(p.Room)
	if err != nil {
		return errBadParams
	}
	if s.threads == nil {
		return errUnknownAction
	}
	var target int64
	if op == threads.OpAdd || op == threads.OpRemove {
		if target, err = s.ResolveLocalID(ctx, p.User); err != nil {
			return spaces.ErrMemberNotFound
		}
	}
	return s.threads.ChangeMember(ctx, op, actor, spaceID, rid, target)
}

// ---- mirror side ----------------------------------------------------------------------------

func (s *Service) RemoteThreadMember(ctx context.Context, origin, op string, room *rooms.Room, actorID, targetID int64) error {
	actor, err := s.users.GetByID(ctx, actorID)
	if err != nil {
		return err
	}
	if actor == nil {
		return threads.ErrNotFound
	}
	p := manageThreadMember{}
	if p.Room, err = s.originRoomID(ctx, origin, room.ID); err != nil {
		return err
	}
	if targetID != actorID {
		if p.User, err = s.fidOfLocal(ctx, targetID); err != nil {
			return err
		}
	}
	if (op == threads.OpAdd || op == threads.OpRemove) && p.User == "" {
		p.User = s.FIDOf(actor)
	}
	asked := time.Now().UTC()
	if err := s.manage(ctx, origin, *room.SpaceID, actor, op, p, nil); err != nil {
		if isUnknownAction(err) {
			return fmt.Errorf("%w: %s at %s", spaces.ErrOriginLacksOperation, op, origin)
		}
		return err
	}
	// The relays in the answer said it already, unless nothing changed at the origin: then only
	// the copy here was behind.
	var add []rooms.ThreadMember
	var remove []int64
	if op == threads.OpJoin || op == threads.OpAdd {
		add = []rooms.ThreadMember{{RoomID: room.ID, UserID: targetID, JoinedAt: asked}}
	} else {
		remove = []int64{targetID}
	}
	return s.threads.ApplyMirrorMembers(ctx, *room.SpaceID, room.ID, add, remove, false)
}

func (s *Service) threadMembersFromWire(ctx context.Context, roomID int64, list []ThreadMemberWire) []rooms.ThreadMember {
	out := make([]rooms.ThreadMember, 0, len(list))
	for _, w := range list {
		// Someone this instance never heard of cannot be a member of the space here either.
		uid, err := s.ResolveLocalID(ctx, w.User)
		if err != nil {
			continue
		}
		at := w.JoinedAt
		if at.IsZero() {
			at = time.Now().UTC()
		}
		out = append(out, rooms.ThreadMember{RoomID: roomID, UserID: uid, JoinedAt: at})
	}
	return out
}

func (s *Service) applyThreadMembers(ctx context.Context, m *SpaceMapping, body SpaceThreadMembersEvent) error {
	if len(body.Added)+len(body.Removed) > maxThreadMembersEvent*2 {
		return ErrPayloadTooLarge
	}
	oid, err := id.Parse(body.Room)
	if err != nil {
		return ErrInvalidFID
	}
	rid, err := s.localRoomID(ctx, m.OriginDomain, oid, false)
	if err != nil {
		return err
	}
	if s.threads == nil {
		return errUnknownAction
	}
	var removed []int64
	for _, fid := range body.Removed {
		if uid, err := s.ResolveLocalID(ctx, fid); err == nil {
			removed = append(removed, uid)
		}
	}
	return s.threads.ApplyMirrorMembers(ctx, m.SpaceID, rid, s.threadMembersFromWire(ctx, rid, body.Added), removed, false)
}

// applySnapshotThreads brings the members of a mirror's threads in line with a snapshot. For a
// private thread it is the whole truth, and one that is not named has nobody to hold here.
// For a public one it only adds: people joined those here before the origin was told of it.
func (s *Service) applySnapshotThreads(ctx context.Context, origin string, spaceID int64, snap *SpaceSnapshot) {
	if snap.ThreadMembers == nil || s.threads == nil {
		return
	}
	report := func(err error) {
		if err != nil {
			logger.Err("federation", err, map[string]any{"peer": origin, "space_id": spaceID, "stage": "apply thread members"})
		}
	}
	list, _, err := s.spaceSvc.SpaceRoomsWithOverrides(ctx, spaceID)
	if err != nil {
		report(err)
		return
	}
	here := make(map[int64]*rooms.Room, len(list))
	for _, r := range list {
		if r.Type == rooms.TypeThread {
			here[r.ID] = r
		}
	}
	named := map[int64]bool{}
	for _, w := range *snap.ThreadMembers {
		oid, err := id.Parse(w.Room)
		if err != nil {
			continue
		}
		rid, err := s.localRoomID(ctx, origin, oid, false)
		if err != nil || here[rid] == nil {
			continue
		}
		named[rid] = true
		report(s.threads.ApplyMirrorMembers(ctx, spaceID, rid, s.threadMembersFromWire(ctx, rid, w.Members), nil, here[rid].ThreadIsPrivate()))
	}
	for rid, r := range here {
		if r.ThreadIsPrivate() && !named[rid] {
			report(s.threads.ApplyMirrorMembers(ctx, spaceID, rid, nil, nil, true))
		}
	}
}

// SpaceThreadMembers POST /spaces/threads/members.
func (h *Handler) SpaceThreadMembers(c fiber.Ctx) error {
	var body SpaceThreadMembersEvent
	if err := json.Unmarshal(c.Body(), &body); err != nil {
		return c.Status(http.StatusBadRequest).JSON(fiber.Map{"error": "invalid JSON"})
	}
	m, err := h.mirrorFor(c, body.Space)
	if err != nil {
		return spaceFail(c, err, nil)
	}
	return h.applied(c, m, h.svc.applyThreadMembers(c.Context(), m, body))
}
