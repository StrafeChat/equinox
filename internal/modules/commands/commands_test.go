package commands

import (
	"encoding/json"
	"errors"
	"strings"
	"testing"

	"github.com/StrafeChat/equinox/internal/modules/permissions"
	"github.com/StrafeChat/equinox/internal/modules/spaces"
)

func parse(t *testing.T, raw string) (*Input, error) {
	t.Helper()
	var in Input
	if err := json.Unmarshal([]byte(raw), &in); err != nil {
		t.Fatal(err)
	}
	return &in, in.clean()
}

func TestDeclaringCommands(t *testing.T) {
	many := strings.Repeat(`{"type":3,"name":"x","description":"d"},`, 26)
	for name, c := range map[string]struct {
		raw, path string // path "-" is accepted
	}{
		"plain":                  {`{"name":"Ping","description":"d"}`, "-"},
		"other scripts":          {`{"name":"мир","description":"d"}`, "-"},
		"a space in the name":    {`{"name":"a b","description":"d"}`, "name"},
		"no description":         {`{"name":"a"}`, "description"},
		"unknown type":           {`{"type":9,"name":"a","description":"d"}`, "type"},
		"menu name":              {`{"type":2,"name":"Look up"}`, "-"},
		"menu with options":      {`{"type":3,"name":"Quote","options":[{"type":3,"name":"a","description":"d"}]}`, "options"},
		"unknown permission":     {`{"name":"a","description":"d","default_member_permissions":"4503599627370496"}`, "default_member_permissions"},
		"required last":          {`{"name":"a","description":"d","options":[{"type":3,"name":"x","description":"d"},{"type":3,"name":"y","description":"d","required":true}]}`, "options.y"},
		"twice":                  {`{"name":"a","description":"d","options":[{"type":3,"name":"x","description":"d"},{"type":3,"name":"X","description":"d"}]}`, "options.X"},
		"too many":               {`{"name":"a","description":"d","options":[` + strings.TrimSuffix(many, ",") + `]}`, "options"},
		"mixed":                  {`{"name":"a","description":"d","options":[{"type":1,"name":"x","description":"d"},{"type":3,"name":"y","description":"d"}]}`, "options"},
		"group in a subcommand":  {`{"name":"a","description":"d","options":[{"type":1,"name":"x","description":"d","options":[{"type":2,"name":"y","description":"d"}]}]}`, "options.x.y"},
		"subcommand in a group":  {`{"name":"a","description":"d","options":[{"type":2,"name":"x","description":"d","options":[{"type":1,"name":"y","description":"d","options":[{"type":5,"name":"z","description":"d"}]}]}]}`, "-"},
		"choice of a wrong type": {`{"name":"a","description":"d","options":[{"type":4,"name":"x","description":"d","choices":[{"name":"one","value":"1"}]}]}`, "options.x.choices"},
		"choices and complete":   {`{"name":"a","description":"d","options":[{"type":3,"name":"x","description":"d","autocomplete":true,"choices":[{"name":"one","value":"1"}]}]}`, "options.x"},
		"min above max":          {`{"name":"a","description":"d","options":[{"type":10,"name":"x","description":"d","min_value":2,"max_value":1}]}`, "options.x"},
	} {
		in, err := parse(t, c.raw)
		if c.path == "-" {
			if err != nil {
				t.Errorf("%s: %v", name, err)
			}
			continue
		}
		var ce *Error
		if !errors.As(err, &ce) || ce.Path != c.path {
			t.Errorf("%s: %+v, want a refusal of %s", name, err, c.path)
		}
		_ = in
	}
	in, _ := parse(t, `{"name":" PING ","description":"d"}`)
	if in.Name != "ping" || in.Type != TypeSlash || !*in.PMPermission {
		t.Errorf("stored as %+v", in)
	}
}

func TestSameDefinitionSurvivesStorage(t *testing.T) {
	in, err := parse(t, `{"name":"a","description":"d","options":[{"type":4,"name":"x","description":"d","min_value":1,"choices":[{"name":"one","value":1}]}]}`)
	if err != nil {
		t.Fatal(err)
	}
	raw, _ := json.Marshal(in.Definition)
	var back Definition
	if err := json.Unmarshal(raw, &back); err != nil {
		t.Fatal(err)
	}
	if !sameDefinition(&in.Definition, &back) {
		t.Error("a stored command reads as changed")
	}
	back.Options[0].Required = true
	if sameDefinition(&in.Definition, &back) {
		t.Error("a change was missed")
	}
}

func TestFillingOptions(t *testing.T) {
	in, err := parse(t, `{"name":"a","description":"d","options":[
		{"type":4,"name":"n","description":"d","required":true,"min_value":1,"max_value":10},
		{"type":3,"name":"s","description":"d","autocomplete":true,"max_length":3},
		{"type":3,"name":"c","description":"d","choices":[{"name":"One","value":"one"}]},
		{"type":6,"name":"u","description":"d"},{"type":5,"name":"b","description":"d"}]}`)
	if err != nil {
		t.Fatal(err)
	}
	for raw, bad := range map[string]string{
		`[{"name":"n","value":5},{"name":"s","value":"abc"},{"name":"c","value":"one"},{"name":"u","value":"123"},{"name":"b","value":false}]`: "-",
		`[]`:                         "n",
		`[{"name":"n","value":1.5}]`: "n",
		`[{"name":"n","value":11}]`:  "n",
		`[{"name":"n","value":"5"}]`: "n",
		`[{"name":"n","value":5},{"name":"s","value":"abcd"}]`: "s",
		`[{"name":"n","value":5},{"name":"c","value":"two"}]`:  "c",
		`[{"name":"n","value":5},{"name":"u","value":"@x"}]`:   "u",
		`[{"name":"n","value":5},{"name":"u","value":7}]`:      "u",
		`[{"name":"n","value":5},{"name":"zz","value":7}]`:     "",
		`[{"name":"n","value":5},{"name":"n","value":7}]`:      "n",
	} {
		var given []Given
		if err := json.Unmarshal([]byte(raw), &given); err != nil {
			t.Fatal(err)
		}
		out, err := fill(in.Options, given, false)
		if bad == "-" {
			if err != nil || len(out) != 5 || out[0].Value != int64(5) || out[0].Type != OptInteger || out[4].Value != false {
				t.Errorf("%s: %v %v", raw, out, err)
			}
			// What one instance checked, the next reads the same.
			sent, _ := json.Marshal(out)
			var again []Given
			_ = json.Unmarshal(sent, &again)
			if twice, err := fill(in.Options, again, false); err != nil || twice[0].Value != int64(5) {
				t.Errorf("checked twice: %v %v", twice, err)
			}
			continue
		}
		var ce *Error
		if !errors.As(err, &ce) || ce.Code != "invalid_option" || ce.Path != bad {
			t.Errorf("%s: %+v, want a refusal of %q", raw, err, bad)
		}
	}
	// While typing.
	out, err := fill(in.Options, []Given{{Name: "n", Value: "not yet"}, {Name: "s", Value: "far too long", Focused: true}}, true)
	if err != nil || len(out) != 1 || !out[0].Focused || out[0].Value != "far too long" {
		t.Errorf("typing: %v %v", out, err)
	}
	if _, err := fill(in.Options, []Given{{Name: "c", Value: "o", Focused: true}}, true); err == nil {
		t.Error("completed an option that does not complete")
	}
	if _, err := fill(in.Options, nil, true); err == nil {
		t.Error("completed nothing")
	}
}

func TestSubcommands(t *testing.T) {
	in, err := parse(t, `{"name":"tag","description":"d","options":[{"type":1,"name":"add","description":"d","options":[{"type":3,"name":"text","description":"d","required":true}]},
		{"type":2,"name":"more","description":"d","options":[{"type":1,"name":"clear","description":"d"}]}]}`)
	if err != nil {
		t.Fatal(err)
	}
	c := Command{Name: in.Name, Definition: in.Definition}
	out, err := fill(in.Options, []Given{{Name: "more", Options: []Given{{Name: "clear"}}}}, false)
	if err != nil || c.fullName(out) != "tag more clear" {
		t.Errorf("%v %v", out, err)
	}
	for _, given := range [][]Given{nil, {{Name: "add"}}, {{Name: "more"}}, {{Name: "nope"}}, {{Name: "add"}, {Name: "more"}}} {
		if _, err := fill(in.Options, given, false); err == nil {
			t.Errorf("accepted %v", given)
		}
	}
}

func TestWhoMayUseACommand(t *testing.T) {
	ban, nobody := "1024", "0"
	plain := &Command{ID: 1}
	mods := &Command{ID: 2, Definition: Definition{DefaultMemberPermissions: &ban}}
	admins := &Command{ID: 3, Definition: Definition{DefaultMemberPermissions: &nobody}}
	member := &spaces.CommandScope{Roles: []int64{50}, RoomTag: "here"}
	mod := &spaces.CommandScope{Roles: []int64{51}, RoomTag: "here", Perms: permissions.PermBanMembers}
	admin := &spaces.CommandScope{RoomTag: "here", Admin: true}
	thread := &spaces.CommandScope{RoomTag: "thread", Parent: "here"}
	none := &spaces.CommandSettings{}
	off := &spaces.CommandSettings{All: spaces.CommandRule{Disabled: true}}
	here := &spaces.CommandSettings{All: spaces.CommandRule{RoomMode: spaces.CommandRoomsOnly, Rooms: []string{"here"}}}
	notHere := &spaces.CommandSettings{All: spaces.CommandRule{RoomMode: spaces.CommandRoomsExcept, Rooms: []string{"here"}}}
	roles := &spaces.CommandSettings{Commands: map[string]spaces.CommandRule{"2": {Roles: []string{"50"}}}}
	both := &spaces.CommandSettings{All: spaces.CommandRule{Roles: []string{"51"}}, Commands: roles.Commands}
	for i, c := range []struct {
		cmd   *Command
		set   *spaces.CommandSettings
		scope *spaces.CommandScope
		want  bool
	}{
		{plain, none, member, true}, {mods, none, member, false}, {mods, none, mod, true}, {admins, none, mod, false}, {admins, none, admin, true},
		{plain, off, member, false}, {plain, off, admin, false},
		{plain, here, member, true}, {plain, here, thread, true}, {plain, notHere, member, false}, {plain, notHere, thread, false}, {plain, notHere, admin, true},
		{plain, here, &spaces.CommandScope{RoomTag: "other"}, false}, {plain, notHere, &spaces.CommandScope{RoomTag: "other"}, true},
		{mods, roles, member, true}, {mods, roles, mod, false}, {plain, roles, mod, true},
		{mods, both, member, false},
		{plain, nil, nil, true},
	} {
		if got := usable(c.cmd, c.set, c.scope); got != c.want {
			t.Errorf("case %d: %v", i, got)
		}
	}
	no := false
	if usable(&Command{Definition: Definition{PMPermission: &no}}, nil, nil) {
		t.Error("a command for spaces was offered in a PM")
	}
}
