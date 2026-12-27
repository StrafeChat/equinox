package stargate

import (
	"context"
	"encoding/json"
	"testing"
)

// In an end-to-end encrypted room a bot hears that a message was sent, and of its own answers
// what they say; what another bot answered, and what a message quotes of it, is left out.
func TestABotDoesNotHearWhatOthersSayInTheClear(t *testing.T) {
	h, _, rdb, pubs := grantHub(t, newFake(nil))
	person, author, other := addSocket(h, 8, "300"), addSocket(h, 21, "300"), addSocket(h, 22, "300")
	author.bot, other.bot = true, true
	space := int64(100)
	hear := func(blind bool, event string) map[*Client]map[string]any {
		t.Helper()
		if err := PublishToRoom(context.Background(), rdb, InRoom(&space, 300).HidingText(blind), event, map[string]interface{}{
			"id": "2", "sender_id": "21", "plaintext": "42", "ciphertext": "", "embeds": []any{map[string]any{"title": "t"}}, "components": []any{},
			"referenced_message": map[string]interface{}{"id": "1", "sender_id": "8", "plaintext": "from before"},
		}, ""); err != nil {
			t.Fatal(err)
		}
		for _, m := range pubs.take() {
			h.handleRedisMessage(m)
		}
		out := map[*Client]map[string]any{}
		for _, c := range []*Client{person, author, other} {
			var f struct {
				D struct {
					Data map[string]any `json:"d"`
				} `json:"d"`
			}
			if err := json.Unmarshal(<-c.send, &f); err != nil {
				t.Fatal(err)
			}
			out[c] = f.D.Data
		}
		return out
	}
	quoted := func(d map[string]any) any { return d["referenced_message"].(map[string]any)["plaintext"] }

	for _, event := range []string{"MESSAGE_CREATE", "MESSAGE_UPDATE"} {
		got := hear(true, event)
		if d := got[person]; d["plaintext"] != "42" || quoted(d) != "from before" {
			t.Errorf("%s: a person hears %v", event, d)
		}
		if d := got[author]; d["plaintext"] != "42" || quoted(d) != nil {
			t.Errorf("%s: the bot hears %v", event, d)
		}
		if d := got[other]; d["id"] != "2" || d["plaintext"] != nil || len(d["embeds"].([]any)) != 0 || quoted(d) != nil {
			t.Errorf("%s: another bot hears %v", event, d)
		}
	}
	if d := hear(false, "MESSAGE_CREATE")[other]; d["plaintext"] != "42" || quoted(d) != "from before" {
		t.Errorf("without encryption a bot hears %v", d)
	}
}
