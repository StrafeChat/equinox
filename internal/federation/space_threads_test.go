package federation

import (
	"context"
	"encoding/json"
	"slices"
	"testing"
	"time"

	"github.com/StrafeChat/equinox/internal/modules/rooms"
	"github.com/StrafeChat/equinox/internal/modules/spaces"
	"github.com/StrafeChat/equinox/internal/modules/threads"
)

const (
	stSecret = 9101 // a private thread under vsText
	stOpen   = 9102 // a public one
	stC      = 9110 // a member from c.example
)

// stRooms is vsRooms with thread members.
type stRooms struct {
	*vsRooms
	in map[int64][]int64
}

func (r *stRooms) ListThreadMemberIDs(_ context.Context, roomID int64) ([]int64, error) {
	return r.in[roomID], nil
}

func (r *stRooms) ListThreadMembers(_ context.Context, roomID int64) ([]rooms.ThreadMember, error) {
	out := make([]rooms.ThreadMember, 0, len(r.in[roomID]))
	for _, uid := range r.in[roomID] {
		out = append(out, rooms.ThreadMember{RoomID: roomID, UserID: uid, JoinedAt: time.Unix(1, 0)})
	}
	return out, nil
}

func (r *stRooms) IsThreadMember(_ context.Context, roomID, uid int64) (bool, error) {
	return slices.Contains(r.in[roomID], uid), nil
}

// stOutbox keeps what was queued for each peer.
type stOutbox struct {
	*vsFedRepo
	sent map[string][]string
}

func (r *stOutbox) PutOutbox(_ context.Context, e *OutboxEntry, _ time.Duration) error {
	r.sent[e.Domain] = append(r.sent[e.Domain], e.Body)
	return nil
}

// stWorld is a.example hosting the space, with rpMember of b.example and stC of c.example.
func stWorld(t *testing.T) (*Service, *stRooms, *stOutbox) {
	t.Helper()
	w := vsOrigin(t)
	space, parent := int64(rpSpace), int64(vsText)
	private := true
	base := &vsRooms{byID: map[int64]*rooms.Room{
		vsText:   {ID: vsText, Type: rooms.TypeSpaceText, SpaceID: &space},
		stSecret: {ID: stSecret, Type: rooms.TypeThread, SpaceID: &space, ParentID: &parent, ThreadPrivate: &private},
		stOpen:   {ID: stOpen, Type: rooms.TypeThread, SpaceID: &space, ParentID: &parent},
	}}
	repo := &stRooms{vsRooms: base, in: map[int64][]int64{}}
	w.space.members[stC] = rpMemberRow(rpSpace, stC)
	w.users.byID[stC] = shadowUser(stC, 77, "c.example")
	w.s.roomRepo = repo
	w.s.spaceSvc = spaces.NewService(w.space, repo, w.users, nil, nil)
	w.s.threads = threads.NewService(repo, nil, w.s.spaceSvc, w.users, nil, nil, nil)
	out := &stOutbox{vsFedRepo: w.s.repo.(*vsFedRepo), sent: map[string][]string{}}
	w.s.repo = out
	return w.s, repo, out
}

// said is what a peer was told: who came, who went.
func said(t *testing.T, l *stOutbox, domain string) (added, removed []string) {
	t.Helper()
	for _, body := range l.sent[domain] {
		var ev SpaceThreadMembersEvent
		if err := json.Unmarshal([]byte(body), &ev); err != nil {
			t.Fatal(err)
		}
		for _, m := range ev.Added {
			added = append(added, m.User)
		}
		removed = append(removed, ev.Removed...)
	}
	slices.Sort(added)
	slices.Sort(removed)
	return added, removed
}

func at(room int64, uid int64) []rooms.ThreadMember {
	return []rooms.ThreadMember{{RoomID: room, UserID: uid, JoinedAt: time.Unix(1, 0)}}
}

func TestAPrivateThreadsMembersAreToldOnlyToInstancesWithAViewer(t *testing.T) {
	s, repo, l := stWorld(t)
	repo.in[stSecret] = []int64{rpOwner, rpMember}
	s.AfterThreadMembersChanged(context.Background(), repo.byID[stSecret], at(stSecret, rpMember), nil)
	// b's first member there: it hears who else is in it.
	if added, removed := said(t, l, "b.example"); len(added) != 2 || len(removed) != 0 {
		t.Errorf("b was told %v came and %v went", added, removed)
	}
	if added, removed := said(t, l, "c.example"); len(added)+len(removed) != 0 {
		t.Errorf("c, with nobody in it, was told %v and %v", added, removed)
	}
}

func TestAnInstanceThatLosesItsLastViewerForgetsTheRest(t *testing.T) {
	s, repo, l := stWorld(t)
	repo.in[stSecret] = []int64{rpOwner, rpMember}
	s.AfterThreadMembersChanged(context.Background(), repo.byID[stSecret], nil, []int64{stC})
	if added, removed := said(t, l, "c.example"); len(added) != 0 || len(removed) != 3 {
		t.Errorf("c was told %v came and %v went", added, removed)
	}
	if added, removed := said(t, l, "b.example"); len(added) != 0 || len(removed) != 1 {
		t.Errorf("b was told %v came and %v went", added, removed)
	}
}

// Two changes of one person written in one order and relayed in the other.
func TestWhatWasSaidIsCorrectedByWhatIs(t *testing.T) {
	s, repo, l := stWorld(t)
	repo.in[stOpen] = []int64{rpOwner}
	s.AfterThreadMembersChanged(context.Background(), repo.byID[stOpen], at(stOpen, rpMember), nil)
	if added, removed := said(t, l, "c.example"); len(added) != 1 || len(removed) != 1 {
		t.Errorf("came %v, went %v: the newcomer is gone already", added, removed)
	}
}

func TestASnapshotListsTheThreadsAPeerCanSee(t *testing.T) {
	s, repo, _ := stWorld(t)
	repo.in[stSecret] = []int64{rpOwner, rpMember, 424242} // the last one left the space
	repo.in[stOpen] = []int64{rpOwner, stC}
	list := []*rooms.Room{repo.byID[vsText], repo.byID[stSecret], repo.byID[stOpen]}
	count := func(peer string) map[string]int {
		got := s.snapshotThreadMembers(context.Background(), rpSpace, peer, list)
		if got == nil {
			t.Fatalf("nothing told to %s", peer)
		}
		out := map[string]int{}
		for _, e := range *got {
			out[e.Room] = len(e.Members)
		}
		return out
	}
	if got := count("b.example"); got["9101"] != 2 || got["9102"] != 2 {
		t.Errorf("b got %v", got)
	}
	if got := count("c.example"); len(got) != 1 || got["9102"] != 2 {
		t.Errorf("c got %v", got)
	}
}

// An empty list would clear every private thread on the mirror, so a failed read says nothing.
func TestASnapshotSaysNothingOfThreadsItCouldNotRead(t *testing.T) {
	s, repo, _ := stWorld(t)
	gone := &rooms.Room{ID: 9199, Type: rooms.TypeThread, SpaceID: repo.byID[stOpen].SpaceID}
	if got := s.snapshotThreadMembers(context.Background(), rpSpace, "b.example", []*rooms.Room{gone}); got != nil {
		t.Errorf("told %v of a thread the space does not know", *got)
	}
}
