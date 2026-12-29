package messages

import (
	"context"
	"errors"
	"fmt"
	"testing"
	"time"

	"github.com/StrafeChat/equinox/internal/modules/permissions"
	"github.com/StrafeChat/equinox/internal/modules/spaces"
)

// versioned is a repository whose edits are told apart by their time, and which keeps versions.
type versioned struct {
	editableMessages
	kept    map[int64][]Version
	saveErr error
}

func (f *versioned) Update(ctx context.Context, roomID, msgID int64, ciphertext, plaintext string, embeds, components *string, mentions *MentionWrite) (*Message, error) {
	m, err := f.editableMessages.Update(ctx, roomID, msgID, ciphertext, plaintext, embeds, components, mentions)
	if m != nil {
		m.UpdatedAt = m.UpdatedAt.Add(time.Second)
	}
	return m, err
}

func (f *versioned) SaveVersion(_ context.Context, m *Message) error {
	if f.saveErr != nil {
		return f.saveErr
	}
	f.kept[m.ID] = append(f.kept[m.ID], Version{MessageID: m.ID, WrittenAt: m.UpdatedAt, Plaintext: m.Plaintext})
	return nil
}

func (f *versioned) Versions(_ context.Context, _, msgID int64) ([]Version, error) {
	return f.kept[msgID], nil
}

func (f *versioned) DropVersions(_ context.Context, _, msgID int64) error {
	delete(f.kept, msgID)
	return nil
}

func TestEditHistory(t *testing.T) {
	ctx := t.Context()
	w, _ := editWorld(spaces.SendPolicy{})
	repo := &versioned{editableMessages: editableMessages{w.repo}, kept: map[int64][]Version{}}
	w.svc.repo, w.svc.userRepo = repo, deletionUsers{rows: hereUsers()}
	at := time.Now().UTC().Truncate(time.Millisecond).Add(-time.Hour)
	w.repo.stored[901] = &Message{ID: 901, RoomID: mirrorRoom, SenderID: alice, Plaintext: "one", CreatedAt: at, UpdatedAt: at}
	edit := func(text string) error {
		_, err := w.svc.Edit(ctx, alice, mirrorRoom, 901, &EditMessageInput{Plaintext: text})
		return err
	}
	read := func(who int64) ([]Version, error) { return w.svc.EditHistory(ctx, who, mirrorRoom, 901) }

	if err := edit("two"); err != nil || len(repo.kept) != 0 {
		t.Fatalf("a space that did not ask for it: %v, %v", repo.kept, err)
	}
	if _, err := read(alice); !errors.Is(err, ErrNoEditHistory) {
		t.Fatalf("reading while off: %v", err)
	}
	w.auth.keepsEdits = true
	for _, text := range []string{"three", "three", "four"} { // the same text again is no new version
		if err := edit(text); err != nil {
			t.Fatal(err)
		}
	}
	got, err := read(alice)
	if err != nil || len(got) != 2 || got[0].Plaintext != "three" || got[1].Plaintext != "two" {
		t.Fatalf("the author reads %+v, %v", got, err)
	}
	// A version saved for an edit that then failed is what the message says now.
	_ = repo.SaveVersion(ctx, w.repo.stored[901])
	if got, _ = read(alice); len(got) != 2 {
		t.Errorf("the current text is listed as an earlier one: %+v", got)
	}
	if _, err = read(bob); !errors.Is(err, ErrForbidden) {
		t.Errorf("somebody else: %v", err)
	}
	w.auth.perms[bob] |= permissions.PermManageMessages
	if got, err = read(bob); err != nil || len(got) != 2 {
		t.Errorf("a moderator: %+v, %v", got, err)
	}
	// An edit nobody could look up later is not made.
	repo.saveErr = errors.New("scylla: timeout")
	if err := edit("five"); err == nil || w.repo.stored[901].Plaintext != "four" {
		t.Errorf("edited to %q without its version: %v", w.repo.stored[901].Plaintext, err)
	}
	repo.saveErr = nil
	if err := w.svc.Delete(ctx, alice, mirrorRoom, 901); err != nil || len(repo.kept) != 0 {
		t.Errorf("after a delete %v, %v", repo.kept, err)
	}
	on := true
	w.rooms.room.E2EEEnabled = &on
	if _, err = read(alice); !errors.Is(err, ErrNoEditHistory) {
		t.Errorf("in an encrypted room: %v", err)
	}
}

func TestLiveVersions(t *testing.T) {
	r, session := liveMessages(t)
	ctx := t.Context()
	at := time.Now().UTC().Truncate(time.Millisecond).Add(-time.Hour)
	save := func(room, msg, sender int64, n int) {
		t.Helper()
		if err := r.SaveVersion(ctx, &Message{RoomID: room, ID: msg, SenderID: sender, Plaintext: fmt.Sprint(n), UpdatedAt: at.Add(time.Duration(n) * time.Second)}); err != nil {
			t.Fatal(err)
		}
	}
	for n := range maxVersions + 5 {
		save(7, 1, alice, n)
		save(7, 1, alice, n) // twice is once
	}
	save(7, 2, bob, 0)
	save(8, 1, alice, 0)
	got, err := r.Versions(ctx, 7, 1)
	if err != nil || len(got) != maxVersions || got[0].Plaintext != "0" || got[1].Plaintext != "6" || got[maxVersions-1].Plaintext != fmt.Sprint(maxVersions+4) {
		t.Fatalf("kept %+v, %v", got, err)
	}
	var ttl int
	if err := session.Session.Query("SELECT TTL(plaintext) FROM message_edits WHERE room_id = 7 AND message_id = 2").Scan(&ttl); err != nil ||
		ttl > EditHistoryDays*86400 || ttl < EditHistoryDays*86400-600 {
		t.Errorf("expires in %d s, %v", ttl, err)
	}
	mine, err := NewAuthoredReader(session).Versions(ctx, 7, alice)
	if err != nil || len(mine) != 1 || len(mine[1]) != maxVersions || mine[1][0].Plaintext != "0" {
		t.Errorf("alice's own: %d messages, %v", len(mine), err)
	}
	if err := r.DropVersions(ctx, 7, 1); err != nil {
		t.Fatal(err)
	}
	if got, _ := r.Versions(ctx, 7, 1); len(got) != 0 {
		t.Errorf("after dropping %+v", got)
	}
	if got, _ := r.Versions(ctx, 7, 2); len(got) != 1 {
		t.Error("dropping one message's took another's")
	}
}
