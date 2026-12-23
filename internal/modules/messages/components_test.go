package messages

import (
	"encoding/json"
	"errors"
	"reflect"
	"strings"
	"testing"
)

func readComponents(t *testing.T, raw string, form bool) ([]Component, error) {
	t.Helper()
	var l ComponentList
	if err := json.Unmarshal([]byte(raw), &l); err != nil {
		var ce *ComponentError
		if !errors.As(err, &ce) {
			t.Fatalf("%s: %v", raw, err)
		}
		return nil, ce
	}
	if form {
		return NormalizeForm(l.List)
	}
	return NormalizeComponents(l.List)
}

func TestNormalizeComponents(t *testing.T) {
	row := func(in string) string { return `[{"type":1,"components":[` + in + `]}]` }
	button := `{"type":2,"custom_id":"a","label":"Go"}`
	six := strings.TrimSuffix(strings.Repeat(`{"type":2,"custom_id":"a","label":"Go"},`, 6), ",")
	for name, c := range map[string]struct {
		raw  string
		path string // "" is accepted
		form bool
	}{
		"button":               {raw: row(button)},
		"emoji only":           {raw: row(`{"type":2,"custom_id":"a","emoji":"🎉"}`)},
		"custom emoji":         {raw: row(`{"type":2,"custom_id":"a","emoji":"custom:123"}`)},
		"bad emoji":            {raw: row(`{"type":2,"custom_id":"a","emoji":"party"}`), path: "components[0].components[0].emoji"},
		"link":                 {raw: row(`{"type":2,"style":5,"label":"Open","url":"https://example.com"}`)},
		"link to a script":     {raw: row(`{"type":2,"style":5,"label":"Open","url":"javascript:alert(1)"}`), path: "components[0].components[0].url"},
		"link with an id":      {raw: row(`{"type":2,"style":5,"label":"Open","url":"https://example.com","custom_id":"a"}`), path: "components[0].components[0].custom_id"},
		"url on a button":      {raw: row(`{"type":2,"custom_id":"a","label":"Go","url":"https://example.com"}`), path: "components[0].components[0].url"},
		"no label":             {raw: row(`{"type":2,"custom_id":"a"}`), path: "components[0].components[0].label"},
		"no id":                {raw: row(`{"type":2,"label":"Go"}`), path: "components[0].components[0].custom_id"},
		"an id twice":          {raw: row(button + "," + button), path: "components[0].components[1].custom_id"},
		"too many in a row":    {raw: row(six), path: "components[0].components"},
		"not in a row":         {raw: `[` + button + `]`, path: "components[0].type"},
		"empty row":            {raw: row(``), path: "components[0].components"},
		"unknown type":         {raw: row(`{"type":17,"custom_id":"a"}`), path: "components[0].components[0].type"},
		"text input":           {raw: row(`{"type":4,"custom_id":"a","label":"Name"}`), path: "components[0].components[0].type"},
		"menu":                 {raw: row(`{"type":3,"custom_id":"a","options":[{"label":"One","value":"1"}]}`)},
		"menu beside a button": {raw: row(button + `,{"type":5,"custom_id":"b"}`), path: "components[0].components[1]"},
		"no options":           {raw: row(`{"type":3,"custom_id":"a"}`), path: "components[0].components[0].options"},
		"same value":           {raw: row(`{"type":3,"custom_id":"a","options":[{"label":"One","value":"1"},{"label":"Two","value":"1"}]}`), path: "components[0].components[0].options[1].value"},
		"more than there are":  {raw: row(`{"type":3,"custom_id":"a","max_values":2,"options":[{"label":"One","value":"1"}]}`), path: "components[0].components[0].max_values"},
		"room menu":            {raw: row(`{"type":8,"custom_id":"a","room_types":[3],"min_values":0,"max_values":25}`)},
		"wrong shape":          {raw: `"x"`, path: "components"},
		"form":                 {raw: row(`{"type":4,"custom_id":"a","label":"Name"}`), form: true},
		"form with a button":   {raw: row(button), form: true, path: "components[0].components[0].type"},
		"empty form":           {raw: `[]`, form: true, path: "components"},
		"value too long":       {raw: row(`{"type":4,"custom_id":"a","label":"Name","max_length":2,"value":"abc"}`), form: true, path: "components[0].components[0].value"},
		"lengths crossed":      {raw: row(`{"type":4,"custom_id":"a","label":"Name","min_length":5,"max_length":2}`), form: true, path: "components[0].components[0].min_length"},
	} {
		got, err := readComponents(t, c.raw, c.form)
		if c.path == "" {
			if err != nil {
				t.Errorf("%s: %v", name, err)
				continue
			}
			again := NormalizeComponents
			if c.form {
				again = NormalizeForm
			}
			if twice, err := again(got); err != nil || !reflect.DeepEqual(twice, got) {
				t.Errorf("%s: a second look changed it: %+v, %v", name, twice, err)
			}
			continue
		}
		var ce *ComponentError
		if !errors.As(err, &ce) || ce.Path != c.path {
			t.Errorf("%s: %v, want a refusal of %s", name, err, c.path)
		}
	}
}

func TestComponentsWrongTypeNamesTheField(t *testing.T) {
	_, err := readComponents(t, `[{"type":1,"components":[{"type":2,"label":5}]}]`, false)
	if !errors.Is(err, ErrInvalidComponent) || !strings.Contains(err.Error(), "label") {
		t.Fatalf("got %v", err)
	}
}

func TestComponentsNeverOnCiphertext(t *testing.T) {
	m := &Message{Ciphertext: "x", ComponentsJSON: `[{"type":1}]`}
	if m.Components() != nil {
		t.Fatal("an encrypted message showed components")
	}
}

func TestComponentsTextReachesAutomod(t *testing.T) {
	list, err := readComponents(t, `[{"type":1,"components":[{"type":2,"style":5,"label":"Join","url":"https://strafe.chat/invite/abc"}]}]`, false)
	if err != nil {
		t.Fatal(err)
	}
	if got := withComponentsText("hi", list); got != "hi\nJoin\nhttps://strafe.chat/invite/abc" {
		t.Fatalf("got %q", got)
	}
}
