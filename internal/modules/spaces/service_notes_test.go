package spaces

import (
	"context"
	"errors"
	"reflect"
	"strings"
	"testing"
	"time"

	"github.com/StrafeChat/equinox/internal/config"
	"github.com/StrafeChat/equinox/internal/modules/auth"
	"github.com/StrafeChat/equinox/internal/modules/permissions"
)

const (
	noOwner, noSenior, noMod, noManager, noPlain, noGone int64 = 1, 2, 3, 4, 5, 6
)

type noteRepo struct {
	*orderRepo
	notes []MemberNote
}

func (r *noteRepo) ListMemberNotes(_ context.Context, _, userID int64) ([]MemberNote, error) {
	var out []MemberNote
	for _, n := range r.notes {
		if n.UserID == userID {
			out = append(out, n)
		}
	}
	return out, nil
}

func (r *noteRepo) InsertMemberNote(_ context.Context, n *MemberNote) error {
	notes, _ := r.ListMemberNotes(context.Background(), n.SpaceID, n.UserID)
	if len(notes) >= MaxMemberNotes {
		return ErrTooManyMemberNotes
	}
	r.notes = append(r.notes, *n)
	return nil
}

func (r *noteRepo) DeleteMemberNote(_ context.Context, _, _, noteID int64) error {
	for i, n := range r.notes {
		if n.ID == noteID {
			r.notes = append(r.notes[:i], r.notes[i+1:]...)
			break
		}
	}
	return nil
}

func (r *noteRepo) CountMemberNotes(context.Context, int64) (map[int64]int, error) {
	out := map[int64]int{}
	for _, n := range r.notes {
		out[n.UserID]++
	}
	return out, nil
}

func (r *noteRepo) ListMembers(_ context.Context, spaceID int64) ([]SpaceMember, error) {
	var out []SpaceMember
	for _, m := range r.members[spaceID] {
		out = append(out, *m)
	}
	return out, nil
}

// noteWorld: the owner; a senior moderator (Ban Members + Manage Space) above a moderator
// (Kick Members); someone with only Manage Space; a plain member; and someone who has left.
func noteWorld() (*Service, *noteRepo) {
	const space, everyone, senior, mod, manager = apSpace, apEveryone, 201, 202, 203
	member := func(uid int64, roles ...int64) *SpaceMember {
		return &SpaceMember{SpaceID: space, UserID: uid, RoleIDs: roles, JoinedAt: time.Now()}
	}
	users := map[int64]*auth.User{}
	for uid := noOwner; uid <= noGone; uid++ {
		users[uid] = &auth.User{ID: uid, Username: "u"}
	}
	r := &noteRepo{orderRepo: &orderRepo{
		spaces: map[int64]*Space{space: {ID: space, OwnerID: noOwner, EveryoneRoleID: everyone}},
		roles: map[int64]map[int64]SpaceRole{space: {
			everyone: {SpaceID: space, ID: everyone},
			senior:   {SpaceID: space, ID: senior, Position: 3, Permissions: permissions.PermBanMembers | permissions.PermManageSpace},
			mod:      {SpaceID: space, ID: mod, Position: 2, Permissions: permissions.PermKickMembers},
			manager:  {SpaceID: space, ID: manager, Position: 1, Permissions: permissions.PermManageSpace},
		}},
		members: map[int64]map[int64]*SpaceMember{space: {
			noOwner: member(noOwner), noSenior: member(noSenior, senior), noMod: member(noMod, mod),
			noManager: member(noManager, manager), noPlain: member(noPlain),
		}},
		claimed: map[string]bool{},
	}}
	return NewService(r, noRooms{}, &profileUsers{users: users}, nil, &config.Config{}), r
}

func TestMemberNotesWhoMay(t *testing.T) {
	ctx := context.Background()
	for _, tc := range []struct {
		name          string
		actor, target int64
		want          error
	}{
		{"moderator on a member", noMod, noPlain, nil},
		{"moderator on someone who left", noMod, noGone, nil},
		{"moderator on themself", noMod, noMod, ErrRoleHierarchy},
		{"moderator on a senior", noMod, noSenior, ErrRoleHierarchy},
		{"senior on the owner", noSenior, noOwner, ErrCannotModerateOwner},
		{"owner on a senior", noOwner, noSenior, nil},
		{"owner on themself", noOwner, noOwner, ErrCannotModerateOwner},
		{"Manage Space alone", noManager, noPlain, ErrMissingPerm},
		{"plain member", noPlain, noGone, ErrMissingPerm},
		{"not a member", noGone, noPlain, ErrNotMember},
	} {
		s, _ := noteWorld()
		if _, err := s.AddMemberNote(ctx, tc.actor, apSpace, tc.target, "x"); !errors.Is(err, tc.want) {
			t.Errorf("%s, add: %v, want %v", tc.name, err, tc.want)
		}
		if _, _, err := s.ListMemberNotes(ctx, tc.actor, apSpace, tc.target); !errors.Is(err, tc.want) {
			t.Errorf("%s, list: %v, want %v", tc.name, err, tc.want)
		}
	}
}

func TestMemberNoteLimitsAndDelete(t *testing.T) {
	ctx := context.Background()
	s, r := noteWorld()
	for _, text := range []string{" ", strings.Repeat("é", MaxMemberNoteRunes+1)} {
		if _, err := s.AddMemberNote(ctx, noMod, apSpace, noPlain, text); !errors.Is(err, ErrInvalidMemberNote) {
			t.Errorf("%d bytes: %v", len(text), err)
		}
	}
	bySenior, err := s.AddMemberNote(ctx, noSenior, apSpace, noPlain, "PRIVATE senior")
	if err != nil {
		t.Fatal(err)
	}
	byMod, err := s.AddMemberNote(ctx, noMod, apSpace, noPlain, "PRIVATE mod")
	if err != nil {
		t.Fatal(err)
	}
	if err := s.DeleteMemberNote(ctx, noMod, apSpace, noPlain, bySenior.ID); !errors.Is(err, ErrNotNoteAuthor) {
		t.Errorf("deleting another's note: %v", err)
	}
	if err := s.DeleteMemberNote(ctx, noSenior, apSpace, noPlain, byMod.ID); err != nil {
		t.Errorf("Manage Space deleting another's: %v", err)
	}
	if err := s.DeleteMemberNote(ctx, noSenior, apSpace, noPlain, byMod.ID); !errors.Is(err, ErrMemberNoteNotFound) {
		t.Errorf("deleting twice: %v", err)
	}
	if len(r.audits) != 3 || r.audits[2].ActionType != AuditMemberNoteDelete {
		t.Errorf("audit = %+v", r.audits)
	}
	for _, a := range r.audits {
		if strings.Contains(a.Changes+a.Reason, "PRIVATE") {
			t.Errorf("the audit log holds a note's text: %+v", a)
		}
	}
	for len(r.notes) < MaxMemberNotes {
		r.notes = append(r.notes, MemberNote{UserID: noPlain})
	}
	if _, err := s.AddMemberNote(ctx, noMod, apSpace, noPlain, "one more"); !errors.Is(err, ErrTooManyMemberNotes) {
		t.Errorf("past the cap: %v", err)
	}
}

func TestMemberNoteCountsHideWhatCannotBeRead(t *testing.T) {
	ctx := context.Background()
	s, r := noteWorld()
	for _, uid := range []int64{noSenior, noMod, noPlain, noPlain, noGone} {
		r.notes = append(r.notes, MemberNote{UserID: uid})
	}
	for actor, want := range map[int64]map[int64]int{
		noOwner:  {noSenior: 1, noMod: 1, noPlain: 2, noGone: 1},
		noSenior: {noMod: 1, noPlain: 2, noGone: 1},
		noMod:    {noPlain: 2, noGone: 1},
	} {
		if got, err := s.MemberNoteCounts(ctx, actor, apSpace); err != nil || !reflect.DeepEqual(got, want) {
			t.Errorf("actor %d: %v, %v, want %v", actor, got, err, want)
		}
	}
	if _, err := s.MemberNoteCounts(ctx, noManager, apSpace); !errors.Is(err, ErrMissingPerm) {
		t.Errorf("Manage Space alone: %v", err)
	}
}
