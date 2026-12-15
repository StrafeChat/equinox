package messages

import (
	"context"
	"testing"

	"github.com/StrafeChat/equinox/internal/modules/rooms"
)

// editRecorder is the origin taking an edit, recording what it was handed.
type editRecorder struct {
	*fakeFederator
	edited []*EditMessageInput
}

func (f *editRecorder) EditRemote(_ context.Context, _ string, room *rooms.Room, _, msgID int64, in *EditMessageInput) (*Message, error) {
	f.edited = append(f.edited, in)
	return &Message{ID: msgID, RoomID: room.ID}, nil
}

func encryptedMirror(w *mirrorWorld, on bool) {
	w.rooms.room.E2EEEnabled = &on
}

// A write to an end-to-end encrypted room hosted elsewhere carries the ciphertext only: a
// client that also sent the plaintext must not have it forwarded to the origin's operator.
// A plaintext room's write likewise drops a stray ciphertext. Both are what a local write
// stores; the two-instance test caught the mirror forwarding both (e2e/federation).
func TestAMirrorForwardsOnlyTheBodyItsRoomKeeps(t *testing.T) {
	for _, tc := range []struct {
		name               string
		encrypted          bool
		wantPlain, wantCip string
	}{
		{"encrypted room", true, "", "CIPHERTEXT"},
		{"plaintext room", false, "hello", ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			w := newMirrorWorld()
			encryptedMirror(w, tc.encrypted)
			w.fed.create = func(*CreateMessageInput, []Attachment) (*Message, error) {
				return &Message{ID: 901, RoomID: mirrorRoom}, nil
			}
			in := &CreateMessageInput{Plaintext: "hello", Ciphertext: "CIPHERTEXT"}
			if _, err := w.svc.Create(context.Background(), bob, mirrorRoom, in); err != nil {
				t.Fatal(err)
			}
			if len(w.fed.created) != 1 {
				t.Fatalf("origin was asked %d times", len(w.fed.created))
			}
			got := w.fed.created[0]
			if got.Plaintext != tc.wantPlain || got.Ciphertext != tc.wantCip {
				t.Fatalf("forwarded plaintext %q ciphertext %q, want %q / %q", got.Plaintext, got.Ciphertext, tc.wantPlain, tc.wantCip)
			}
			if in.Plaintext != "hello" || in.Ciphertext != "CIPHERTEXT" {
				t.Fatal("the caller's input was modified")
			}

			rec := &editRecorder{fakeFederator: w.fed}
			w.svc.federator = rec
			w.repo.stored[901] = &Message{ID: 901, RoomID: mirrorRoom, SenderID: bob}
			if _, err := w.svc.Edit(context.Background(), bob, mirrorRoom, 901, &EditMessageInput{Plaintext: "hello again", Ciphertext: "CIPHERTEXT2"}); err != nil {
				t.Fatal(err)
			}
			if len(rec.edited) != 1 {
				t.Fatalf("origin was asked to edit %d times", len(rec.edited))
			}
			e := rec.edited[0]
			wantP, wantC := "", "CIPHERTEXT2"
			if !tc.encrypted {
				wantP, wantC = "hello again", ""
			}
			if e.Plaintext != wantP || e.Ciphertext != wantC {
				t.Fatalf("forwarded edit plaintext %q ciphertext %q, want %q / %q", e.Plaintext, e.Ciphertext, wantP, wantC)
			}
		})
	}
}
