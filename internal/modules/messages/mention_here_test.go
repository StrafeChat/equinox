package messages

import (
	"context"
	"errors"
	"slices"
	"testing"

	"github.com/StrafeChat/equinox/internal/config"
	"github.com/StrafeChat/equinox/internal/modules/auth"
	"github.com/StrafeChat/equinox/internal/modules/rooms"
	"github.com/StrafeChat/equinox/internal/redistest"
)

func TestOnlyHere(t *testing.T) {
	for text, want := range map[string]bool{
		"@here":                              true,
		"lunch? @here!":                      true,
		"@here @everyone":                    false,
		"@everyone and @here":                false,
		"@here, not bob@everyone.works":      true,
		"@everyone":                          false,
		"(@everyone)":                        false,
		"@here and somebody called @everyon": true,
	} {
		if got := onlyHere(text); got != want {
			t.Errorf("onlyHere(%q) = %v, want %v", text, got, want)
		}
	}
}

// The people of these tests: who is there when the message is sent.
const (
	hereSender    = int64(1)
	hereOnline    = int64(2)
	hereIdle      = int64(3)
	hereBusy      = int64(4)
	hereInvisible = int64(5)
	hereOffline   = int64(6)
	hereAway      = int64(7) // offline, named in the message as well
	hereIgnorer   = int64(8) // online, ignores the sender
)

var hereMembers = []int64{hereSender, hereOnline, hereIdle, hereBusy, hereInvisible, hereOffline, hereAway, hereIgnorer}

func hereUsers() map[int64]*auth.User {
	on := func(id int64, status string) *auth.User {
		return &auth.User{ID: id, Presence: auth.UserPresence{Online: true, Status: status}}
	}
	rows := map[int64]*auth.User{
		hereSender: on(hereSender, "online"), hereOnline: on(hereOnline, ""), hereIdle: on(hereIdle, "idle"),
		hereBusy: on(hereBusy, "dnd"), hereInvisible: on(hereInvisible, "invisible"),
		// The status somebody picked is kept while they are away.
		hereOffline: {ID: hereOffline, Presence: auth.UserPresence{Status: "online"}},
		hereAway:    {ID: hereAway}, hereIgnorer: on(hereIgnorer, "online"),
	}
	rows[hereIgnorer].Ignores = []int64{hereSender}
	return rows
}

func sorted(ids []int64) []int64 { out := slices.Clone(ids); slices.Sort(out); return out }

func TestHereReachesThoseOnline(t *testing.T) {
	ctx := context.Background()
	rdb, _ := redistest.New()
	rows := hereUsers()
	totals := map[int64]int{}
	for _, uid := range hereMembers {
		totals[uid] = 1 // one unread mention each: this message's, or another's
	}
	fr := &fakeRooms{totals: totals, baselines: map[int64]int64{}, readTo: map[int64]int64{}}
	s := &Service{userRepo: deletionUsers{rows: rows}, rooms: fr, redis: rdb, cfg: &config.Config{}}

	msg := &Message{ID: 500, SenderID: hereSender, Mentions: []int64{hereAway}, MentionEveryone: true}
	msg.setMentionsHere(true)
	notify := s.mentionNotifySet(ctx, msg, hereMembers, msg.Mentions)
	want := []int64{hereOnline, hereIdle, hereBusy, hereAway}
	if !slices.Equal(sorted(notify), want) {
		t.Fatalf("@here reached %v, want %v", sorted(notify), want)
	}
	mentioned, everyone := pushMentioned(msg, msg.Mentions, notify)
	if everyone || slices.Contains(mentioned, hereOffline) || slices.Contains(mentioned, hereInvisible) || !slices.Contains(mentioned, hereOnline) || !slices.Contains(mentioned, hereAway) {
		t.Errorf("push: mentioned %v, everyone %v", mentioned, everyone)
	}

	// Everybody trades places before it is deleted; it takes back exactly what it gave.
	for _, u := range rows {
		u.Presence.Online = !u.Presence.Online
	}
	room := &rooms.Room{ID: 10, Type: rooms.TypeGroupPM}
	s.rollbackDeletedMentionsSync(ctx, room, hereMembers, msg)
	if !slices.Equal(sorted(fr.decremented), want) {
		t.Errorf("rolled back for %v, want %v", sorted(fr.decremented), want)
	}

	// Who it reached is no longer known: only those it names give theirs back.
	fr.decremented = nil
	forgotten := *msg
	forgotten.ID = 501
	s.rollbackDeletedMentionsSync(ctx, room, hereMembers, &forgotten)
	if !slices.Equal(fr.decremented, []int64{hereAway}) {
		t.Errorf("rolled back a forgotten @here for %v, want only %d", fr.decremented, hereAway)
	}
}

// Nobody left out still counts as known, so a delete takes the badges back.
func TestHereWithEverybodyOnlineRollsBack(t *testing.T) {
	ctx := context.Background()
	rdb, _ := redistest.New()
	fr := &fakeRooms{totals: map[int64]int{hereOnline: 1}, baselines: map[int64]int64{}, readTo: map[int64]int64{}}
	s := &Service{userRepo: deletionUsers{rows: hereUsers()}, rooms: fr, redis: rdb, cfg: &config.Config{}}
	msg := &Message{ID: 500, SenderID: hereSender, MentionEveryone: true, Flags: FlagMentionHere}
	members := []int64{hereSender, hereOnline}
	if got := s.mentionNotifySet(ctx, msg, members, nil); !slices.Equal(got, []int64{hereOnline}) {
		t.Fatalf("reached %v", got)
	}
	s.rollbackDeletedMentionsSync(ctx, &rooms.Room{ID: 10, Type: rooms.TypeGroupPM}, members, msg)
	if !slices.Equal(fr.decremented, []int64{hereOnline}) {
		t.Errorf("rolled back for %v", fr.decremented)
	}
}

func TestEveryoneStillReachesThoseOffline(t *testing.T) {
	ctx := context.Background()
	rdb, _ := redistest.New()
	s := &Service{userRepo: deletionUsers{rows: hereUsers()}, redis: rdb, cfg: &config.Config{}}
	msg := &Message{ID: 500, SenderID: hereSender, MentionEveryone: true}
	notify := s.mentionNotifySet(ctx, msg, hereMembers, nil)
	if want := []int64{hereOnline, hereIdle, hereBusy, hereInvisible, hereOffline, hereAway}; !slices.Equal(sorted(notify), want) {
		t.Errorf("@everyone reached %v, want %v", sorted(notify), want)
	}
	if _, everyone := pushMentioned(msg, nil, notify); !everyone {
		t.Error("an @everyone went to the push queue as something else")
	}
}

// Not knowing who is there is no reason to lose a mention.
func TestHereFailedLookupReachesEverybody(t *testing.T) {
	rdb, _ := redistest.New()
	s := &Service{userRepo: deletionUsers{err: errors.New("scylla down")}, redis: rdb, cfg: &config.Config{}}
	msg := &Message{ID: 500, SenderID: hereSender, MentionEveryone: true, Flags: FlagMentionHere}
	if got := s.mentionNotifySet(context.Background(), msg, hereMembers, nil); len(got) != len(hereMembers)-1 {
		t.Errorf("reached %v", got)
	}
}

func TestMentionHereOnTheWire(t *testing.T) {
	s := &Service{cfg: &config.Config{}}
	msg := &Message{ID: 1, RoomID: 2, SenderID: 3, MentionEveryone: true, Flags: FlagMentionHere | FlagPublished}
	for name, out := range map[string]map[string]interface{}{"event": s.messageEventPayload(msg), "REST": s.messageToJSON(msg, nil)} {
		if out["mention_everyone"] != true || out["mention_here"] != true || out["flags"] != FlagPublished {
			t.Errorf("%s: everyone %v, here %v, flags %v", name, out["mention_everyone"], out["mention_here"], out["flags"])
		}
	}
	if CleanFlags(msg.Flags) != msg.Flags {
		t.Error("the mark does not survive a relay")
	}
	// A relay whose sender may not mention everyone loses both.
	msg.MentionEveryone = false
	if out := s.messageEventPayload(msg); out["mention_here"] != nil {
		t.Error("mention_here without mention_everyone")
	}
}
