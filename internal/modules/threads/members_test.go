package threads

import (
	"context"
	"errors"
	"slices"
	"testing"
	"time"

	"github.com/StrafeChat/equinox/internal/modules/rooms"
	"github.com/StrafeChat/equinox/internal/modules/spaces"
)

// rosterRooms is fakeRooms that remembers who is in the thread.
type rosterRooms struct {
	*fakeRooms
	in []int64
}

func (r *rosterRooms) IsThreadMember(_ context.Context, _, uid int64) (bool, error) {
	return slices.Contains(r.in, uid), nil
}
func (r *rosterRooms) ListThreadMemberIDs(context.Context, int64) ([]int64, error) {
	return slices.Clone(r.in), nil
}
func (r *rosterRooms) AddThreadMember(_ context.Context, _, uid int64, _ time.Time) error {
	r.in = append(r.in, uid)
	return nil
}
func (r *rosterRooms) RemoveThreadMember(_ context.Context, _, uid int64) error {
	r.in = slices.DeleteFunc(r.in, func(v int64) bool { return v == uid })
	return nil
}

type fakeFed struct {
	origin  string
	refuse  error
	asked   []string
	relayed []int64
	gone    []int64
}

func (f *fakeFed) RemoteSpaceOrigin(context.Context, int64) string { return f.origin }
func (f *fakeFed) AfterThreadMembersChanged(_ context.Context, _ *rooms.Room, added []rooms.ThreadMember, removed []int64) {
	for _, m := range added {
		f.relayed = append(f.relayed, m.UserID)
	}
	f.gone = append(f.gone, removed...)
}
func (f *fakeFed) RemoteThreadMember(_ context.Context, _, op string, _ *rooms.Room, _, _ int64) error {
	f.asked = append(f.asked, op)
	return f.refuse
}

func rosterWorld(fed *fakeFed, in ...int64) (*Service, *rosterRooms) {
	s, base, _ := threadWorld(&rooms.Room{})
	r := &rosterRooms{fakeRooms: base, in: in}
	s.rooms = r
	s.fed = fed
	return s, r
}

func TestOnlyWhoCameOrWentIsRelayed(t *testing.T) {
	fed := &fakeFed{}
	s, r := rosterWorld(fed, 1)
	if err := s.addMembers(context.Background(), s.mustLoad(t), []int64{1, 2}); err != nil {
		t.Fatal(err)
	}
	if err := s.removeMember(context.Background(), s.mustLoad(t), 3); err != nil {
		t.Fatal(err)
	}
	if !slices.Equal(fed.relayed, []int64{2}) || len(fed.gone) != 0 || !slices.Equal(r.in, []int64{1, 2}) {
		t.Errorf("relayed %v and %v, in it now %v", fed.relayed, fed.gone, r.in)
	}
}

func TestAMirrorAsksTheOriginAndRelaysNothing(t *testing.T) {
	refused := errors.New("no")
	fed := &fakeFed{origin: "a.example", refuse: refused}
	s, r := rosterWorld(fed, 1)
	if err := s.Leave(context.Background(), 1, testThread); !errors.Is(err, refused) || !slices.Equal(r.in, []int64{1}) {
		t.Errorf("refused: %v, in it now %v", err, r.in)
	}
	// An origin from before this: the row here is all there is, as it was.
	fed.refuse = spaces.ErrOriginLacksOperation
	if err := s.Leave(context.Background(), 1, testThread); err != nil || len(r.in) != 0 {
		t.Errorf("old origin: %v, in it now %v", err, r.in)
	}
	if !slices.Equal(fed.asked, []string{OpLeave, OpLeave}) || len(fed.relayed)+len(fed.gone) != 0 {
		t.Errorf("asked %v, relayed %v %v", fed.asked, fed.relayed, fed.gone)
	}
}

func TestACompleteListDropsWhoeverIsNotOnIt(t *testing.T) {
	fed := &fakeFed{origin: "a.example"}
	s, r := rosterWorld(fed, 1, 2)
	add := []rooms.ThreadMember{{RoomID: testThread, UserID: 2}, {RoomID: testThread, UserID: 3}}
	if err := s.ApplyMirrorMembers(context.Background(), testSpace, testThread, add, nil, true); err != nil || !slices.Equal(r.in, []int64{2, 3}) {
		t.Errorf("%v, in it now %v", err, r.in)
	}
	if err := s.ApplyMirrorMembers(context.Background(), testSpace+1, testThread, nil, nil, true); !errors.Is(err, ErrNotFound) || len(r.in) != 2 {
		t.Errorf("another space's thread: %v, in it now %v", err, r.in)
	}
}
