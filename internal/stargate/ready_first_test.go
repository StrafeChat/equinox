package stargate

import (
	"encoding/json"
	"testing"
)

// READY is the first frame a socket gets, though it joins its user channel before READY is
// built: the account's own PRESENCE_UPDATE (its first connect announces it online) used to
// overtake READY. Events delivered meanwhile follow READY, in order, none lost.
func TestReadyIsTheFirstFrame(t *testing.T) {
	c := newClient(nil, nil, 7, 1)
	c.holdUntilReady()
	c.deliver([]byte(`{"op":3,"t":"PRESENCE_UPDATE"}`))
	c.deliver([]byte(`{"op":3,"t":"MESSAGE_CREATE"}`))
	if len(c.send) != 0 {
		t.Fatalf("%d frame(s) went out before READY", len(c.send))
	}
	c.sendReady(map[string]any{"user": "x"})
	c.deliver([]byte(`{"op":3,"t":"TYPING_START"}`))

	var ops []string
	for len(c.send) > 0 {
		var f struct {
			Op int    `json:"op"`
			T  string `json:"t"`
		}
		if err := json.Unmarshal(<-c.send, &f); err != nil {
			t.Fatal(err)
		}
		if f.Op == OpReady {
			ops = append(ops, "READY")
		} else {
			ops = append(ops, f.T)
		}
	}
	want := []string{"READY", "PRESENCE_UPDATE", "MESSAGE_CREATE", "TYPING_START"}
	if len(ops) != len(want) {
		t.Fatalf("frames %v, want %v", ops, want)
	}
	for i := range want {
		if ops[i] != want[i] {
			t.Fatalf("frames %v, want %v", ops, want)
		}
	}
}
