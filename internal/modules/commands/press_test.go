package commands

import (
	"testing"
	"time"

	"github.com/StrafeChat/equinox/internal/modules/messages"
)

func TestSealOpensOnlyAsItWasMade(t *testing.T) {
	key, now := []byte("0123456789abcdef0123456789abcdef"), time.Unix(1_800_000_000, 0)
	seal, err := sealWith(key, &sealed{Kind: sealMessage, Expires: now.Add(time.Hour).Unix(), BotID: 1, UserID: 2, RoomID: 3, SourceID: 1 << 62})
	if err != nil {
		t.Fatal(err)
	}
	if v := openSeal(key, seal, sealMessage, now); v == nil || v.UserID != 2 || v.SourceID != 1<<62 {
		t.Fatalf("opened as %+v", v)
	}
	flipped := []byte(seal)
	flipped[10] ^= 1
	for what, v := range map[string]*sealed{
		"changed":          openSeal(key, string(flipped), sealMessage, now),
		"by another key":   openSeal([]byte("another"), seal, sealMessage, now),
		"without a key":    openSeal(nil, seal, sealMessage, now),
		"as a form":        openSeal(key, seal, sealForm, now),
		"late":             openSeal(key, seal, sealMessage, now.Add(2*time.Hour)),
		"garbage":          openSeal(key, "x", sealMessage, now),
		"without its mark": openSeal(key, seal[:len(seal)-43], sealMessage, now),
	} {
		if v != nil {
			t.Errorf("opened %s", what)
		}
	}
}

func TestCheckPicks(t *testing.T) {
	two := 2
	menu := &messages.Component{Type: messages.ComponentStringSelect, CustomID: "m", MaxValues: &two, Options: []messages.SelectOption{{Value: "a"}, {Value: "b"}, {Value: "c"}}}
	people := &messages.Component{Type: messages.ComponentUserSelect, CustomID: "p"}
	button := &messages.Component{Type: messages.ComponentButton, CustomID: "b"}
	for _, c := range []struct {
		in     *messages.Component
		values []string
		ok     bool
	}{
		{menu, []string{"a"}, true},
		{menu, []string{"a", "b"}, true},
		{menu, []string{"a", "b", "c"}, false},
		{menu, []string{"a", "a"}, false},
		{menu, []string{"z"}, false},
		{menu, nil, false},
		{people, []string{"123"}, true},
		{people, []string{"0123"}, false},
		{people, []string{"@everyone"}, false},
		{button, nil, true},
		{button, []string{"a"}, false},
	} {
		if err := checkPicks(c.in, c.values); (err == nil) != c.ok {
			t.Errorf("%s %v: %v", c.in.CustomID, c.values, err)
		}
	}
}

func TestFillForm(t *testing.T) {
	no, three := false, 3
	f := &Form{Components: []messages.Component{
		{Type: 1, Components: []messages.Component{{Type: 4, CustomID: "name", MaxLength: &three}}},
		{Type: 1, Components: []messages.Component{{Type: 4, CustomID: "note", MinLength: &three, Required: &no}}},
	}}
	for _, c := range []struct {
		given map[string]string
		ok    bool
	}{
		{map[string]string{"name": "Ann"}, true},
		{map[string]string{"name": "Ann", "note": "hello"}, true},
		{map[string]string{"name": "Ann", "note": "hi"}, false},
		{map[string]string{"name": "Anna"}, false},
		{map[string]string{"name": "  "}, false},
		{map[string]string{"note": "hello"}, false},
		{map[string]string{"name": "Ann", "other": "x"}, false},
	} {
		got, err := fillForm(f, c.given)
		if (err == nil) != c.ok {
			t.Errorf("%v: %v", c.given, err)
		}
		if err == nil && len(got) != 2 {
			t.Errorf("%v: the bot hears of %v", c.given, got)
		}
	}
}
