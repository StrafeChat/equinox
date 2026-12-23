package permissions

import (
	"encoding/json"
	"errors"
	"testing"
)

func decodeInput(t *testing.T, raw string) (Input, error) {
	t.Helper()
	var body struct {
		P Input `json:"p"`
	}
	err := json.Unmarshal([]byte(`{"p":`+raw+`}`), &body)
	return body.P, err
}

func TestInputStringIsFull(t *testing.T) {
	in, err := decodeInput(t, `"6442450944"`) // bits 31 + 32
	if err != nil {
		t.Fatal(err)
	}
	if in.Legacy || in.Value != PermManageWebhooks|PermMasquerade {
		t.Fatalf("got %+v", in)
	}
	// A full value replaces the stored one entirely: bits can be cleared.
	if got := in.Resolve(PermViewRoom | PermManageWebhooks); got != PermManageWebhooks|PermMasquerade {
		t.Errorf("Resolve = %d", got)
	}
	if got := Full(PermViewRoom).Resolve(PermManageWebhooks | PermMasquerade); got != PermViewRoom {
		t.Errorf("a full value kept stored bits: %d", got)
	}
}

func TestInputNumberIsLegacy(t *testing.T) {
	stored := PermViewRoom | PermSendMessages | PermManageWebhooks | PermMasquerade
	in, err := decodeInput(t, `3`) // View + Send, from a client that cannot see bit 31/32
	if err != nil {
		t.Fatal(err)
	}
	if !in.Legacy || in.Value != 3 {
		t.Fatalf("got %+v", in)
	}
	if got := in.Resolve(stored); got != stored {
		t.Errorf("legacy write dropped the stored high bits: %d, want %d", got, stored)
	}
	// Clearing a low bit still works through the legacy form.
	in, _ = decodeInput(t, `1`)
	if got := in.Resolve(stored); got != PermViewRoom|PermManageWebhooks|PermMasquerade {
		t.Errorf("Resolve = %d", got)
	}
	// On a create nothing is stored: only the low 31 bits.
	if got := in.Resolve(0); got != PermViewRoom {
		t.Errorf("create Resolve = %d", got)
	}
}

func TestInputNegativeInt32Repaired(t *testing.T) {
	// An old web client toggling bit 31 with `1 << 31` wrote -2147483648, or a mask with bit
	// 31 as a sign bit (-2147483645 = bit 31 + View + Send as int32).
	in, err := decodeInput(t, `-2147483648`)
	if err != nil {
		t.Fatal(err)
	}
	if got := in.Resolve(0); got != 0 {
		t.Errorf("-2^31 resolved to %d, want 0", got)
	}
	in, _ = decodeInput(t, `-2147483645`)
	if got := in.Resolve(PermManageWebhooks); got != PermViewRoom|PermSendMessages|PermManageWebhooks {
		t.Errorf("Resolve = %d", got)
	}
	// A number above bit 30 (a JS client sending a safe integer) is still the legacy form.
	in, _ = decodeInput(t, `6442450947`)
	if got := in.Resolve(0); got != 3 {
		t.Errorf("number with high bits resolved to %d, want 3", got)
	}
	in, _ = decodeInput(t, `3.0`)
	if in.Value != 3 || !in.Legacy {
		t.Errorf("3.0 = %+v", in)
	}
}

func TestInputStringRules(t *testing.T) {
	for _, raw := range []string{`"-1"`, `"9007199254740992"`, `"17179869184"` /* 1<<34 */, `"99999999999999999999"`} {
		if _, err := decodeInput(t, raw); !errors.Is(err, ErrUnknownBits) {
			t.Errorf("%s: err = %v, want ErrUnknownBits", raw, err)
		}
	}
	for _, raw := range []string{`"abc"`, `""`, `"1.5"`, `true`, `1.5`, `{}`} {
		if _, err := decodeInput(t, raw); err == nil || !IsInputError(err) {
			t.Errorf("%s: err = %v, want an input error", raw, err)
		}
	}
	if in, err := decodeInput(t, `null`); err != nil || in.Value != 0 || in.Legacy {
		t.Errorf("null = %+v, %v", in, err)
	}
	if in, err := decodeInput(t, `" 1024 "`); err != nil || in.Value != 1024 {
		t.Errorf("padded string = %+v, %v", in, err)
	}
}

func TestInputMarshalKeepsForm(t *testing.T) {
	b, _ := json.Marshal(Full(PermMasquerade | PermViewRoom))
	if string(b) != `"4294967297"` {
		t.Errorf("full marshals as %s", b)
	}
	b, _ = json.Marshal(Legacy(PermMasquerade | PermViewRoom))
	if string(b) != `1` {
		t.Errorf("legacy marshals as %s", b)
	}
	// Round trip.
	var back Input
	_ = json.Unmarshal([]byte(`"4294967297"`), &back)
	if back != Full(PermMasquerade|PermViewRoom) {
		t.Errorf("round trip = %+v", back)
	}
}
