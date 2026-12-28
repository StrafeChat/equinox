package messages

import (
	"context"
	"errors"
	"slices"
	"testing"

	"github.com/StrafeChat/equinox/internal/config"
	"github.com/StrafeChat/equinox/internal/modules/permissions"
	"github.com/StrafeChat/equinox/internal/modules/rooms"
	"github.com/StrafeChat/equinox/internal/modules/spaces"
	"github.com/StrafeChat/equinox/internal/redistest"
)

// badgeRooms counts badges as the counters do, and knows how far each person has read.
type badgeRooms struct {
	*fakeRooms
	read map[int64]int64
}

func (f badgeRooms) GetRoomRow(_ context.Context, userID, roomID int64) (*rooms.RoomRow, error) {
	b, last := f.baselines[userID], f.read[userID]
	return &rooms.RoomRow{UserID: userID, RoomID: roomID, MentionCountBaseline: &b, LastReadMessageID: &last}, nil
}

func (f badgeRooms) DecrementMentionCounts(_ context.Context, _ int64, userIDs []int64) error {
	for _, uid := range userIDs {
		f.totals[uid]--
	}
	return nil
}

func (f badgeRooms) with(want map[int64]int) bool {
	for _, uid := range append(slices.Clone(hereMembers), alice, bob, carol) {
		if f.totals[uid] != want[uid] {
			return false
		}
	}
	return true
}

func badgeWorld() (*Service, badgeRooms, map[int64]int64) {
	rdb, _ := redistest.New()
	fr := badgeRooms{&fakeRooms{totals: map[int64]int{}, baselines: map[int64]int64{}, readTo: map[int64]int64{}}, map[int64]int64{}}
	return &Service{userRepo: deletionUsers{rows: hereUsers()}, rooms: fr, redis: rdb, cfg: &config.Config{}}, fr, fr.read
}

// Each case sends a message, edits it, then deletes it: the badges after each, all of them
// back where they were at the end.
func TestAnEditMovesTheBadges(t *testing.T) {
	const x, y = hereOnline, hereIdle
	names := func(ids ...int64) Mentioned { return Mentioned{Users: ids} }
	everyone, here := Mentioned{Everyone: true}, Mentioned{Everyone: true, Here: true}
	all := map[int64]int{hereOnline: 1, hereIdle: 1, hereBusy: 1, hereInvisible: 1, hereOffline: 1, hereAway: 1}
	online := map[int64]int{hereOnline: 1, hereIdle: 1, hereBusy: 1}
	for _, tc := range []struct {
		name          string
		sent, edited  Mentioned
		after, edits  map[int64]int
		readByX, away bool
	}{
		{name: "somebody else", sent: names(x), edited: names(y), after: map[int64]int{x: 1}, edits: map[int64]int{y: 1}},
		{name: "one more", sent: names(x), edited: names(x, y), after: map[int64]int{x: 1}, edits: map[int64]int{x: 1, y: 1}},
		{name: "nobody", sent: names(x, y), after: map[int64]int{x: 1, y: 1}, edits: map[int64]int{}},
		{name: "already read", sent: names(x), edited: names(y), after: map[int64]int{x: 1}, edits: map[int64]int{x: 1, y: 1}, readByX: true},
		{name: "somebody who ignores the sender", edited: names(hereIgnorer, x), after: map[int64]int{}, edits: map[int64]int{x: 1}},
		{name: "the sender", edited: names(hereSender), after: map[int64]int{}, edits: map[int64]int{}},
		{name: "everyone", sent: names(x), edited: everyone, after: map[int64]int{x: 1}, edits: all},
		{name: "everyone no more", sent: everyone, edited: names(x), after: all, edits: map[int64]int{x: 1}},
		{name: "here", edited: here, after: map[int64]int{}, edits: online},
		{name: "everyone to here", sent: everyone, edited: here, after: all, edits: online},
		{name: "here to everyone", sent: here, edited: everyone, after: online, edits: all},
		{name: "the same here with others there", sent: here, edited: Mentioned{Users: []int64{hereOffline}, Everyone: true, Here: true}, after: online,
			edits: map[int64]int{hereOnline: 1, hereIdle: 1, hereBusy: 1, hereOffline: 1}, away: true},
		{name: "here to a name", sent: here, edited: names(hereOffline), after: online, edits: map[int64]int{hereOffline: 1}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ctx := context.Background()
			s, fr, read := badgeWorld()
			users := s.userRepo.(deletionUsers).rows
			room := &rooms.Room{ID: 10, Type: rooms.TypeGroupPM}
			was := &Message{ID: 500, RoomID: 10, SenderID: hereSender}
			was.setMentioned(tc.sent)
			if n := s.mentionNotifySet(ctx, was, hereMembers, was.Mentions); len(n) > 0 {
				_ = fr.IncrementMentionCounts(ctx, 10, n)
			}
			if !fr.with(tc.after) {
				t.Fatalf("sent: badges %v, want %v", fr.totals, tc.after)
			}
			if tc.readByX {
				read[x] = 500
			}
			if tc.away {
				for _, u := range users {
					u.Presence.Online = !u.Presence.Online
				}
			}
			m := *was
			m.setMentioned(tc.edited)
			s.reconcileMentions(ctx, room, hereMembers, was, &m, false)
			if !fr.with(tc.edits) {
				t.Fatalf("edited: badges %v, want %v", fr.totals, tc.edits)
			}
			// The same edit again (a typo) moves nothing.
			again := m
			s.reconcileMentions(ctx, room, hereMembers, &m, &again, false)
			if !fr.with(tc.edits) {
				t.Fatalf("edited again: badges %v", fr.totals)
			}
			s.rollbackDeletedMentionsSync(ctx, room, hereMembers, &m)
			left := map[int64]int{}
			if tc.readByX {
				left[x] = 1
			}
			if !fr.with(left) {
				t.Errorf("deleted: badges %v, want %v", fr.totals, left)
			}
		})
	}
}

func TestASilentMessageMovesNoBadgeWhenEdited(t *testing.T) {
	s, fr, _ := badgeWorld()
	hook := int64(77)
	was := &Message{ID: 500, SenderID: hook, WebhookID: &hook, Flags: FlagSilent}
	m := *was
	m.Mentions = []int64{hereOnline}
	s.reconcileMentions(context.Background(), &rooms.Room{ID: 10, Type: rooms.TypeGroupPM}, hereMembers, was, &m, false)
	if !fr.with(nil) {
		t.Errorf("badges %v", fr.totals)
	}
}

// A copy read from history was never counted: an edit counts who it adds, and nobody loses or
// gains a badge for having been in it all along.
func TestAnEditOfACopyThatWasOnlyRead(t *testing.T) {
	ctx := context.Background()
	s, fr, _ := badgeWorld()
	fr.totals[hereOnline] = 1 // another message's
	room := &rooms.Room{ID: 10, Type: rooms.TypeGroupPM}
	was := &Message{ID: 500, SenderID: hereSender, Mentions: []int64{hereOnline, hereIdle}}
	m := *was
	m.Mentions = []int64{hereIdle, hereBusy}
	s.reconcileMentions(ctx, room, hereMembers, was, &m, true)
	if want := map[int64]int{hereOnline: 1, hereBusy: 1}; !fr.with(want) {
		t.Fatalf("badges %v, want %v", fr.totals, want)
	}
	if !s.takeMentionsCounted(ctx, 500) {
		t.Fatal("the delete would not take the new mention back")
	}
	s.rollbackDeletedMentionsSync(ctx, room, hereMembers, &m)
	if want := map[int64]int{hereOnline: 1}; !fr.with(want) {
		t.Errorf("deleted: badges %v, want %v", fr.totals, want)
	}
}

// wideAuth lets nobody but those in perms ping roles that are not mentionable.
type wideAuth struct{ *brPolicyAuth }

func (f wideAuth) PingableRoles(_ context.Context, _ int64, roleIDs []int64, wide bool) ([]int64, error) {
	if wide {
		return roleIDs, nil
	}
	return nil, nil
}

func editWorld(policy spaces.SendPolicy) (*mirrorWorld, *brPolicyAuth) {
	w := newMirrorWorld()
	w.svc.federator = nil
	rdb, _ := redistest.New()
	w.svc.redis = rdb
	w.svc.repo = editableMessages{w.repo}
	auth := &brPolicyAuth{fakeAuth: w.auth, policy: policy}
	w.svc.spaceAuth = wideAuth{auth}
	return w, auth
}

func TestEditingAPlainMessageReadsItsMentionsAgain(t *testing.T) {
	w, _ := editWorld(spaces.SendPolicy{})
	parent := int64(800)
	w.repo.stored[800] = &Message{ID: 800, RoomID: mirrorRoom, SenderID: carol, Plaintext: "hi"}
	w.repo.stored[901] = &Message{ID: 901, RoomID: mirrorRoom, SenderID: alice, Plaintext: "yes", ReplyToID: &parent, Mentions: []int64{carol}}
	edit := func(text string) *Message {
		t.Helper()
		m, err := w.svc.Edit(t.Context(), alice, mirrorRoom, 901, &EditMessageInput{Plaintext: text})
		if err != nil {
			t.Fatal(err)
		}
		return m
	}
	// The reply's ping, never written, stays; what is written is added.
	if m := edit("yes <@3>"); !slices.Equal(sorted(m.Mentions), []int64{bob, carol}) || w.rooms.totals[bob] != 1 {
		t.Fatalf("mentions %v, badges %v", m.Mentions, w.rooms.totals)
	}
	// Without Mention Everyone, neither @everyone nor a role that is not mentionable counts.
	if m := edit("yes @everyone <@&50>"); m.MentionEveryone || len(m.MentionRoles) != 0 || !slices.Equal(m.Mentions, []int64{carol}) {
		t.Fatalf("mentions %+v", m.mentioned())
	}
	w.auth.perms[alice] |= permissions.PermMentionEveryone
	if m := edit("yes @everyone <@&50>"); !m.MentionEveryone || !slices.Equal(m.MentionRoles, []int64{mods}) {
		t.Fatalf("mentions %+v", m.mentioned())
	}
	// What was allowed stays when the permission is gone, and is not widened.
	w.auth.perms[alice] &^= permissions.PermMentionEveryone
	if m := edit("yes! @everyone <@&50>"); !m.MentionEveryone || !slices.Equal(m.MentionRoles, []int64{mods}) {
		t.Fatalf("mentions %+v", m.mentioned())
	}
	w.repo.stored[901].setMentionsHere(true)
	if m := edit("@everyone"); !m.MentionsHere() {
		t.Error("an @here became an @everyone without the permission")
	}
}

func TestEditingAnEncryptedMessageTakesTheClientsWord(t *testing.T) {
	w, _ := editWorld(spaces.SendPolicy{})
	on := true
	w.rooms.room.E2EEEnabled = &on
	w.repo.stored[901] = &Message{ID: 901, RoomID: mirrorRoom, SenderID: alice, Ciphertext: "a", Mentions: []int64{carol}}
	w.svc.repo = embedMessages{w.repo}
	w.svc.userRepo = deletionUsers{rows: hereUsers()}
	// An older client says nothing: nothing changes.
	m, err := w.svc.Edit(t.Context(), alice, mirrorRoom, 901, &EditMessageInput{Ciphertext: "b"})
	if err != nil || !slices.Equal(m.Mentions, []int64{carol}) {
		t.Fatalf("mentions %v, %v", m, err)
	}
	said := []string{"3"}
	if m, err = w.svc.Edit(t.Context(), alice, mirrorRoom, 901, &EditMessageInput{Ciphertext: "c", Mentions: &said, MentionEveryone: true}); err != nil ||
		!slices.Equal(m.Mentions, []int64{bob}) || m.MentionEveryone {
		t.Fatalf("mentions %+v, %v", m, err)
	}
	said = nil
	if m, err = w.svc.Edit(t.Context(), alice, mirrorRoom, 901, &EditMessageInput{Ciphertext: "d", Mentions: &said}); err != nil || len(m.Mentions) != 0 {
		t.Fatalf("mentions %+v, %v", m, err)
	}
	said = make([]string, MaxMentionsPerMessage+1)
	if _, err = w.svc.Edit(t.Context(), alice, mirrorRoom, 901, &EditMessageInput{Ciphertext: "e", Mentions: &said}); !errors.Is(err, ErrTooManyMentions) {
		t.Errorf("too many: %v", err)
	}
}

func TestAnEditIsHeldToTheMentionLimit(t *testing.T) {
	w, _ := editWorld(spaces.SendPolicy{AutomodFlags: spaces.AutomodMassMentions, AutomodMentionLimit: 1})
	w.repo.stored[901] = &Message{ID: 901, RoomID: mirrorRoom, SenderID: alice, Plaintext: "<@3> <@4>", Mentions: []int64{bob, carol}}
	// Sent before the limit: it can still be corrected, but not grow.
	if _, err := w.svc.Edit(t.Context(), alice, mirrorRoom, 901, &EditMessageInput{Plaintext: "<@3> <@4>!"}); err != nil {
		t.Fatal(err)
	}
	if _, err := w.svc.Edit(t.Context(), alice, mirrorRoom, 901, &EditMessageInput{Plaintext: "<@3> <@4> <@5>"}); !errors.Is(err, ErrAutomod) {
		t.Errorf("past the limit: %v", err)
	}
	// Whom a reply pings is not counted.
	parent := int64(800)
	w.repo.stored[800] = &Message{ID: 800, RoomID: mirrorRoom, SenderID: carol, Plaintext: "hi"}
	w.repo.stored[902] = &Message{ID: 902, RoomID: mirrorRoom, SenderID: alice, Plaintext: "yes", ReplyToID: &parent, Mentions: []int64{carol}}
	if _, err := w.svc.Edit(t.Context(), alice, mirrorRoom, 902, &EditMessageInput{Plaintext: "yes <@3>"}); err != nil {
		t.Errorf("a reply: %v", err)
	}
}

// racingEdits loses the first edits to somebody else's.
type racingEdits struct {
	editableMessages
	lose *int
}

func (f racingEdits) Update(ctx context.Context, roomID, msgID int64, ciphertext, plaintext string, embeds, components *string, mentions *MentionWrite) (*Message, error) {
	if *f.lose > 0 {
		*f.lose--
		other := *f.stored[msgID]
		other.Plaintext, other.Mentions = "<@4>", []int64{carol}
		f.stored[msgID] = &other
		return nil, errEditRaced
	}
	return f.editableMessages.Update(ctx, roomID, msgID, ciphertext, plaintext, embeds, components, mentions)
}

func TestAnEditThatLostToAnotherStartsFromItsMentions(t *testing.T) {
	w, _ := editWorld(spaces.SendPolicy{})
	w.repo.stored[901] = &Message{ID: 901, RoomID: mirrorRoom, SenderID: alice, Plaintext: "hi"}
	w.rooms.totals[carol] = 1 // the other edit's
	lose := 1
	w.svc.repo = racingEdits{editableMessages{w.repo}, &lose}
	if m, err := w.svc.Edit(t.Context(), alice, mirrorRoom, 901, &EditMessageInput{Plaintext: "<@3>"}); err != nil || !slices.Equal(m.Mentions, []int64{bob}) {
		t.Fatalf("%+v, %v", m, err)
	}
	if !slices.Equal(w.rooms.incremented, []int64{bob}) || !slices.Equal(w.rooms.decremented, []int64{carol}) {
		t.Errorf("up %v, down %v", w.rooms.incremented, w.rooms.decremented)
	}
	lose = editAttempts
	if _, err := w.svc.Edit(t.Context(), alice, mirrorRoom, 901, &EditMessageInput{Plaintext: "x"}); !errors.Is(err, errEditRaced) {
		t.Errorf("gave up with %v", err)
	}
}

func TestAnEditBringsThoseItNamesIntoTheThread(t *testing.T) {
	w, _ := editWorld(spaces.SendPolicy{})
	w.rooms.room.Type = rooms.TypeThread
	hooks := &countingHooks{}
	w.svc.SetThreadHooks(hooks)
	w.repo.stored[901] = &Message{ID: 901, RoomID: mirrorRoom, SenderID: alice, Plaintext: "<@4>", Mentions: []int64{carol}}
	if _, err := w.svc.Edit(t.Context(), alice, mirrorRoom, 901, &EditMessageInput{Plaintext: "<@4> <@3>"}); err != nil {
		t.Fatal(err)
	}
	if !slices.Equal(hooks.named, []int64{bob}) || hooks.created != 0 {
		t.Errorf("joined %v, counted %d messages", hooks.named, hooks.created)
	}
}

func TestAnUpdateSaysWhatIsNotMentionedAnyMore(t *testing.T) {
	s := &Service{cfg: &config.Config{}}
	out := s.messageUpdatePayload(context.Background(), &Message{ID: 1, RoomID: 2, SenderID: 3})
	for _, key := range []string{"mentions", "mention_roles", "mention_users", "mention_everyone", "mention_here"} {
		if _, ok := out[key]; !ok {
			t.Errorf("%s is left out", key)
		}
	}
}
