package messages

import (
	"context"
	"errors"
	"testing"

	"github.com/StrafeChat/equinox/internal/id"
	"github.com/StrafeChat/equinox/internal/modules/auth"
)

const otherBot = int64(5202)

func encryptedWorld() *embedWorld {
	w := newEmbedWorld()
	on := true
	w.rooms.room.E2EEEnabled = &on
	w.auth.perms[otherBot] = w.auth.perms[embedBot]
	w.svc.userRepo = botUsers{bots: map[int64]bool{embedBot: true, otherBot: true}}
	return w
}

func TestABotOnlyAnswersInAnEncryptedRoom(t *testing.T) {
	ctx := context.Background()
	used := &Interaction{ID: 7, Type: 1, Name: "poll", UserID: alice}
	button := ComponentList{Set: true, List: []Component{{Type: ComponentRow, Components: []Component{{Type: ComponentButton, Style: 1, Label: "Yes", CustomID: "yes"}}}}}

	for name, in := range map[string]*CreateMessageInput{
		"text":               {Plaintext: "hello"},
		"an embed":           {Embeds: embedsIn(Embed{Title: "t"})},
		"what looks sealed":  {Ciphertext: "PLAIN:hello"},
		"buttons":            {Components: button},
		"text and a cipher":  {Plaintext: "hello", Ciphertext: "sealed"},
		"files of an answer": {Plaintext: "hello", Interaction: used, Attachments: []string{id.Format(chartID)}},
	} {
		w := encryptedWorld()
		_, err := w.svc.Create(ctx, embedBot, mirrorRoom, in)
		want := ErrBotEncrypted
		if in.Interaction != nil {
			want = ErrAnswerFiles
		}
		if !errors.Is(err, want) || len(w.repo.stored) != 0 {
			t.Errorf("%s: %v, stored %d", name, err, len(w.repo.stored))
		}
	}

	w := encryptedWorld()
	m, err := w.svc.Create(ctx, embedBot, mirrorRoom, &CreateMessageInput{
		Plaintext: "Lunch?", Ciphertext: "sealed", Embeds: embedsIn(Embed{Title: "t"}), Components: button, Interaction: used,
	})
	if err != nil {
		t.Fatal(err)
	}
	got := w.repo.stored[m.ID]
	if got.Plaintext != "Lunch?" || got.Ciphertext != "" || !got.IsAnswer() || got.Interaction() == nil || len(got.Embeds()) != 1 || len(got.Components()) != 1 {
		t.Fatalf("stored %+v", got)
	}
	if _, shown := w.svc.MessageJSON(ctx, got, nil)["flags"]; shown {
		t.Error("the flag is the server's own")
	}

	// A press is answered the same way, and the message does not say who pressed.
	press, err := w.svc.Create(ctx, embedBot, mirrorRoom, &CreateMessageInput{Plaintext: "Noted", Interaction: &Interaction{ID: 8, UserID: alice}})
	if err != nil {
		t.Fatal(err)
	}
	if got := w.repo.stored[press.ID]; !got.IsAnswer() || got.InteractionJSON != "" {
		t.Fatalf("stored %+v", got)
	}

	// What it said, it may change. Nothing else.
	if _, err := w.svc.Edit(ctx, embedBot, mirrorRoom, m.ID, &EditMessageInput{Plaintext: "Dinner?"}); err != nil || w.repo.stored[m.ID].Plaintext != "Dinner?" {
		t.Fatalf("its own answer: %v", err)
	}
	w.repo.stored[99] = &Message{RoomID: mirrorRoom, ID: 99, SenderID: embedBot, Ciphertext: "sealed"}
	if _, err := w.svc.Edit(ctx, embedBot, mirrorRoom, 99, &EditMessageInput{Plaintext: "x"}); !errors.Is(err, ErrBotEncrypted) {
		t.Errorf("an encrypted message: %v", err)
	}

	// A person's message stays encrypted, whatever comes with it.
	if _, err := w.svc.Create(ctx, alice, mirrorRoom, &CreateMessageInput{Plaintext: "hi"}); !errors.Is(err, ErrInvalidInput) {
		t.Errorf("a person's plaintext: %v", err)
	}
	own, err := w.svc.Create(ctx, alice, mirrorRoom, &CreateMessageInput{Plaintext: "hi", Ciphertext: "sealed"})
	if err != nil || w.repo.stored[own.ID].Plaintext != "" {
		t.Errorf("a person's message: %v, %+v", err, own)
	}
}

func TestABotIsNotShownWhatOthersSaidInTheClear(t *testing.T) {
	ctx := context.Background()
	show := func(w *embedWorld, reader *auth.User) map[string]interface{} {
		t.Helper()
		before := &Message{RoomID: mirrorRoom, ID: 1, SenderID: alice, Plaintext: "from before"}
		one := int64(1)
		answer := &Message{RoomID: mirrorRoom, ID: 2, SenderID: embedBot, Plaintext: "42", ReplyToID: &one, Flags: FlagAnswer}
		answer.SetEmbeds([]Embed{{Title: "secret"}})
		w.repo.stored[1], w.repo.stored[2] = before, answer
		row := w.svc.MessageJSON(ctx, answer, nil)
		if err := w.svc.HideFromBot(ctx, reader, mirrorRoom, row); err != nil {
			t.Fatal(err)
		}
		return row
	}
	quoted := func(row map[string]interface{}) interface{} {
		return row["referenced_message"].(map[string]interface{})["plaintext"]
	}

	if row := show(encryptedWorld(), &auth.User{ID: otherBot, Bot: true}); row["plaintext"] != nil || len(row["embeds"].([]interface{})) != 0 || quoted(row) != nil {
		t.Errorf("another bot reads %v", row)
	}
	if row := show(encryptedWorld(), &auth.User{ID: embedBot, Bot: true}); row["plaintext"] != "42" || quoted(row) != nil {
		t.Errorf("the bot reads %v", row)
	}
	if row := show(encryptedWorld(), &auth.User{ID: bob}); row["plaintext"] != "42" || quoted(row) != "from before" {
		t.Errorf("a person reads %v", row)
	}
	if row := show(newEmbedWorld(), &auth.User{ID: otherBot, Bot: true}); row["plaintext"] != "42" || quoted(row) != "from before" {
		t.Errorf("in a room without encryption a bot reads %v", row)
	}
}

func TestARelayedAnswerInAnEncryptedRoom(t *testing.T) {
	ctx := context.Background()
	for name, tc := range map[string]struct {
		m  Message
		ok bool
	}{
		"an answer":            {Message{SenderID: embedBot, Plaintext: "42", Flags: FlagAnswer}, true},
		"not marked as one":    {Message{SenderID: embedBot, Plaintext: "42"}, false},
		"with a file":          {Message{SenderID: embedBot, Plaintext: "42", Flags: FlagAnswer, AttachmentsJSON: `[{"url":"https://example.com/f","filename":"f"}]`}, false},
		"with a cipher":        {Message{SenderID: embedBot, Plaintext: "42", Ciphertext: "sealed", Flags: FlagAnswer}, false},
		"with someone's words": {Message{SenderID: embedBot, SnapshotJSON: `{"content":"x"}`, Flags: FlagAnswer}, false},
		"from nobody":          {Message{Plaintext: "42", Flags: FlagAnswer}, false},
	} {
		w := encryptedWorld()
		tc.m.ID = 901
		if err := w.svc.CreateFederated(ctx, mirrorRoom, nil, &tc.m); (err == nil) != tc.ok || (len(w.repo.stored) == 1) != tc.ok {
			t.Errorf("%s: %v", name, err)
		}
	}

	w := encryptedWorld()
	w.repo.stored[901] = &Message{RoomID: mirrorRoom, ID: 901, SenderID: embedBot, Plaintext: "42", Flags: FlagAnswer}
	embeds := embedsIn(Embed{Title: "t"}).List
	if _, err := w.svc.EditFederated(ctx, mirrorRoom, 901, "", "43", &embeds, nil, nil); err != nil || w.repo.stored[901].Plaintext != "43" || len(w.repo.stored[901].Embeds()) != 1 {
		t.Errorf("its edit: %v", err)
	}
	w.repo.stored[902] = &Message{RoomID: mirrorRoom, ID: 902, SenderID: carol, Ciphertext: "sealed"}
	if _, err := w.svc.EditFederated(ctx, mirrorRoom, 902, "", "plain", nil, nil, nil); !errors.Is(err, ErrInvalidInput) {
		t.Errorf("an edit that would decrypt: %v", err)
	}
}
