package messages

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/StrafeChat/equinox/internal/modules/auth"
	"github.com/StrafeChat/equinox/internal/modules/rooms"
	"github.com/StrafeChat/equinox/internal/modules/spaces"
)

// fwdWorld is a webhook test world whose sender has an (empty) space policy, as a member's
// send needs.
func fwdWorld(room *rooms.Room) *whWorld {
	w := newWhWorld(room)
	w.svc.spaceAuth = &policyAuth{fakeAuth: w.auth, policy: &spaces.SendPolicy{}}
	return w
}

func forwardOf(roomID, msgID int64) *CreateMessageInput {
	r, m := SnowflakeID(roomID), SnowflakeID(msgID)
	return &CreateMessageInput{MessageReference: &ReferenceInput{Type: RefTypeForward, RoomID: &r, MessageID: &m}}
}

func TestForwardBuildsSnapshot(t *testing.T) {
	w := fwdWorld(nil)
	w.svc.userRepo = deletionUsers{rows: map[int64]*auth.User{alice: {ID: alice, Username: "alice", DisplayName: "Alice"}}}
	ctx := context.Background()
	created := time.Now().UTC().Add(-time.Hour)
	src := &Message{RoomID: mirrorRoom, ID: 4242, SenderID: bob, Plaintext: "hey <@2>, look", CreatedAt: created, UpdatedAt: created}
	src.SetAttachments([]Attachment{{ID: "1", URL: "https://cdn.example/a.png", Filename: "a.png", Size: 3}})
	w.repo.stored[src.ID] = src

	m, err := w.svc.Create(ctx, alice, mirrorRoom, forwardOf(mirrorRoom, src.ID))
	if err != nil {
		t.Fatal(err)
	}
	stored := w.repo.stored[m.ID]
	snap := stored.Snapshot()
	if snap == nil || snap.Content != "hey @Alice, look" || len(snap.Attachments) != 1 || !snap.CreatedAt.Equal(created) {
		t.Fatalf("snapshot %+v", snap)
	}
	if stored.Plaintext != "" || len(stored.Mentions) != 0 || stored.Flags&FlagHasSnapshot == 0 {
		t.Fatalf("forward carries its own text or pings: %+v", stored)
	}
	if r := stored.Reference(); r == nil || r.Type != RefTypeForward || r.RoomID != mirrorRoom || r.MessageID != src.ID {
		t.Fatalf("reference %+v", r)
	}
	// The author is never in a snapshot.
	out := map[string]interface{}{}
	w.svc.addReferenceFields(out, stored)
	snaps, _ := out["message_snapshots"].([]map[string]interface{})
	if len(snaps) != 1 {
		t.Fatalf("serialized %+v", out)
	}
	if _, has := snaps[0]["message"].(map[string]interface{})["author"]; has {
		t.Fatal("snapshot names its author")
	}

	// A forward of that forward copies the snapshot and keeps pointing at the original.
	m2, err := w.svc.Create(ctx, alice, mirrorRoom, forwardOf(mirrorRoom, m.ID))
	if err != nil {
		t.Fatal(err)
	}
	again := w.repo.stored[m2.ID]
	if again.Snapshot().Content != snap.Content || again.Reference().MessageID != src.ID {
		t.Fatalf("nested forward %+v %+v", again.Snapshot(), again.Reference())
	}
	// A forward is immutable.
	if _, err := w.svc.Edit(ctx, alice, mirrorRoom, m.ID, &EditMessageInput{Plaintext: "changed"}); !errors.Is(err, ErrForwardEdit) {
		t.Fatalf("edit: %v", err)
	}
}

func TestForwardRefusals(t *testing.T) {
	ctx := context.Background()
	w := fwdWorld(nil)
	w.repo.stored[1] = &Message{RoomID: mirrorRoom, ID: 1, SenderID: bob, Plaintext: "x", CreatedAt: time.Now()}
	w.repo.stored[2] = &Message{RoomID: mirrorRoom, ID: 2, SystemType: SystemMessagePinned, CreatedAt: time.Now()}

	in := forwardOf(mirrorRoom, 1)
	in.Plaintext = "my comment"
	if _, err := w.svc.Create(ctx, alice, mirrorRoom, in); !errors.Is(err, ErrForwardWithContent) {
		t.Fatalf("with content: %v", err)
	}
	if _, err := w.svc.Create(ctx, alice, mirrorRoom, forwardOf(mirrorRoom, 2)); !errors.Is(err, ErrForwardSource) {
		t.Fatalf("system notice: %v", err)
	}
	bad := forwardOf(mirrorRoom, 1)
	bad.MessageReference.Type = RefTypeDefault
	if _, err := w.svc.Create(ctx, alice, mirrorRoom, bad); !errors.Is(err, ErrBadReference) {
		t.Fatalf("type 0: %v", err)
	}

	// An end-to-end encrypted source never becomes server-readable text.
	space, on := int64(mirrorSpace), true
	enc := fwdWorld(&rooms.Room{ID: mirrorRoom, Type: rooms.TypeSpaceText, SpaceID: &space, E2EEEnabled: &on})
	enc.repo.stored[1] = &Message{RoomID: mirrorRoom, ID: 1, SenderID: bob, Ciphertext: "opaque", CreatedAt: time.Now()}
	if _, err := enc.svc.Create(ctx, alice, mirrorRoom, forwardOf(mirrorRoom, 1)); !errors.Is(err, ErrForwardFromEncrypted) {
		t.Fatalf("encrypted source: %v", err)
	}
}

func TestFlattenMentions(t *testing.T) {
	w := newWhWorld(nil)
	w.svc.userRepo = deletionUsers{rows: map[int64]*auth.User{alice: {ID: alice, Username: "alice"}}}
	w.svc.roleNamer = roleNames{50: "mods"}
	w.rooms.room.Name = "general"
	got := w.svc.FlattenMentions(context.Background(), mirrorSpace, "<@2> <@!2> <@&50> <@&51> <@99> <#"+itoa(mirrorRoom)+">")
	want := "@alice @alice @mods @deleted-role @unknown-user #" + w.rooms.room.Name
	if got != want {
		t.Fatalf("got %q want %q", got, want)
	}
}

type roleNames map[int64]string

func (r roleNames) RoleNames(_ context.Context, _ int64, ids []int64) map[int64]string {
	out := map[int64]string{}
	for _, v := range ids {
		if n, ok := r[v]; ok {
			out[v] = n
		}
	}
	return out
}

func itoa(v int64) string {
	b := []byte{}
	if v == 0 {
		return "0"
	}
	for v > 0 {
		b = append([]byte{byte('0' + v%10)}, b...)
		v /= 10
	}
	return string(b)
}
