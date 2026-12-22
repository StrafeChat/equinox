package messages

import (
	"context"
	"slices"
	"testing"
	"time"

	"github.com/StrafeChat/equinox/internal/modules/rooms"
)

// A reply notifies the author it answers only when it asks to, and only a person who is not
// the sender - in an encrypted room too, where the server reads neither message.
func TestReplyMention(t *testing.T) {
	const own, theirs, hook, gone, elsewhere = 11, 12, 13, 14, 15
	space, on := int64(mirrorSpace), true
	hookIDv, deleted := int64(hookID), time.Now()
	for name, room := range map[string]*rooms.Room{
		"plaintext": nil,
		"encrypted": {ID: mirrorRoom, Type: rooms.TypeSpaceText, SpaceID: &space, E2EEEnabled: &on},
	} {
		cases := []struct {
			name    string
			parent  int64
			mention bool
			text    string
			want    []int64
		}{
			{"asked", theirs, true, "yes", []int64{bob}},
			{"not asked", theirs, false, "yes", nil},
			{"already mentioned", theirs, true, "<@3> yes", []int64{bob}},
			{"own message", own, true, "yes", nil},
			{"webhook", hook, true, "yes", nil},
			{"deleted", gone, true, "yes", nil},
			{"message of another room", elsewhere, true, "yes", nil},
			{"no parent", 0, true, "yes", nil},
		}
		for _, tc := range cases {
			w := fwdWorld(room)
			for _, m := range []*Message{
				{ID: own, RoomID: mirrorRoom, SenderID: alice},
				{ID: theirs, RoomID: mirrorRoom, SenderID: bob},
				{ID: hook, RoomID: mirrorRoom, SenderID: hookID, WebhookID: &hookIDv},
				{ID: gone, RoomID: mirrorRoom, SenderID: bob, DeletedAt: &deleted},
			} {
				w.repo.stored[m.ID] = m
			}
			in := &CreateMessageInput{ReplyMention: tc.mention}
			if room == nil {
				in.Plaintext = tc.text
			} else {
				in.Ciphertext = "opaque"
				if tc.name == "already mentioned" {
					in.Mentions = []string{"3"}
				}
			}
			if tc.parent != 0 {
				p := SnowflakeID(tc.parent)
				in.ReplyToID = &p
			}
			m, err := w.svc.Create(context.Background(), alice, mirrorRoom, in)
			if err != nil {
				t.Fatalf("%s/%s: %v", name, tc.name, err)
			}
			if got := w.repo.stored[m.ID].Mentions; !slices.Equal(got, tc.want) {
				t.Errorf("%s/%s: mentions %v, want %v", name, tc.name, got, tc.want)
			}
			if !slices.Equal(w.rooms.incremented, tc.want) {
				t.Errorf("%s/%s: badges %v, want %v", name, tc.name, w.rooms.incremented, tc.want)
			}
		}
	}
}
