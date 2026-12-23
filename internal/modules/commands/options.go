package commands

import (
	"net/http"
	"strings"
	"unicode/utf8"

	"github.com/StrafeChat/equinox/internal/id"
)

// Given is one option as a person filled it in. Accounts, rooms and roles are ids.
type Given struct {
	Name    string  `json:"name"`
	Type    int     `json:"type"`
	Value   any     `json:"value,omitempty"`
	Options []Given `json:"options,omitempty"`
	Focused bool    `json:"focused,omitempty"`
}

func badOption(name, msg string) *Error {
	return &Error{Status: http.StatusBadRequest, Code: "invalid_option", Message: msg, Path: name}
}

// fill checks what a person gave against the command's options and returns it in the bot's
// form: known options only, each with its type. While they are still typing (typing) nothing is
// missing yet, what does not fit is left out, and exactly one option with autocomplete is focused.
func fill(defs []Option, given []Given, typing bool) ([]Given, error) {
	out, focused, err := fillLevel(defs, given, typing)
	if err != nil {
		return nil, err
	}
	if typing && focused != 1 {
		return nil, badOption("", "no option is being completed")
	}
	return out, nil
}

func fillLevel(defs []Option, given []Given, typing bool) ([]Given, int, error) {
	if len(given) > MaxOptions {
		return nil, 0, badOption("", "too many options")
	}
	byName := make(map[string]*Given, len(given))
	for i := range given {
		if byName[given[i].Name] != nil {
			return nil, 0, badOption(given[i].Name, "an option was given twice")
		}
		byName[given[i].Name] = &given[i]
	}
	if len(defs) > 0 && (defs[0].Type == OptSubcommand || defs[0].Type == OptGroup) {
		if len(given) != 1 {
			return nil, 0, badOption("", "choose one subcommand")
		}
		for i := range defs {
			d := &defs[i]
			if g := byName[d.Name]; g != nil {
				inner, focused, err := fillLevel(d.Options, g.Options, typing)
				return []Given{{Name: d.Name, Type: d.Type, Options: inner}}, focused, err
			}
		}
		return nil, 0, badOption(given[0].Name, "that subcommand does not exist")
	}
	out := make([]Given, 0, len(given))
	used, focused := 0, 0
	for i := range defs {
		d := &defs[i]
		g := byName[d.Name]
		if g == nil {
			if d.Required && !typing {
				return nil, 0, badOption(d.Name, "this option is required")
			}
			continue
		}
		used++
		if typing && g.Focused {
			// Half-typed, so not a value of its type yet: the text goes as it is.
			text, ok := g.Value.(string)
			if !d.Autocomplete || !ok || utf8.RuneCountInString(text) > MaxStringValue {
				return nil, 0, badOption(d.Name, "this option does not complete")
			}
			out = append(out, Given{Name: d.Name, Type: d.Type, Value: text, Focused: true})
			focused++
			continue
		}
		v, err := d.value(g.Value)
		if err != nil {
			if typing {
				continue
			}
			return nil, 0, err
		}
		out = append(out, Given{Name: d.Name, Type: d.Type, Value: v})
	}
	if used != len(given) {
		return nil, 0, badOption("", "that command has no such option")
	}
	return out, focused, nil
}

func (o *Option) value(v any) (any, error) {
	switch o.Type {
	case OptBoolean:
		if b, ok := v.(bool); ok {
			return b, nil
		}
		return nil, badOption(o.Name, "this option is true or false")
	case OptUser, OptRoom, OptRole, OptMentionable:
		s, ok := v.(string)
		if n, err := id.Parse(s); ok && err == nil && n > 0 {
			return id.Format(n), nil
		}
		return nil, badOption(o.Name, "this option is an id")
	}
	x, ok := scalar(o.Type, v)
	if !ok {
		return nil, badOption(o.Name, "this value does not fit the option")
	}
	if len(o.Choices) > 0 {
		for _, c := range o.Choices {
			if want, ok := scalar(o.Type, c.Value); ok && want == x {
				return x, nil
			}
		}
		return nil, badOption(o.Name, "this value is not one of the choices")
	}
	if s, isText := x.(string); isText {
		n := utf8.RuneCountInString(s)
		if (o.Required && strings.TrimSpace(s) == "") || n > MaxStringValue || (o.MinLength != nil && n < *o.MinLength) || (o.MaxLength != nil && n > *o.MaxLength) {
			return nil, badOption(o.Name, "this text is too short or too long")
		}
		return s, nil
	}
	f := asFloat(x)
	if (o.MinValue != nil && f < *o.MinValue) || (o.MaxValue != nil && f > *o.MaxValue) {
		return nil, badOption(o.Name, "this number is too small or too large")
	}
	return x, nil
}

func asFloat(v any) float64 {
	if n, ok := v.(int64); ok {
		return float64(n)
	}
	f, _ := v.(float64)
	return f
}

// MapIDs is a copy of filled options with every id replaced by what f makes of it.
func MapIDs(list []Given, f func(optType int, raw string) (string, error)) ([]Given, error) {
	if list == nil {
		return nil, nil
	}
	out := make([]Given, len(list))
	for i, g := range list {
		var err error
		if g.Options, err = MapIDs(g.Options, f); err != nil {
			return nil, err
		}
		if g.Type >= OptUser && g.Type <= OptMentionable && !g.Focused {
			raw, _ := g.Value.(string)
			if g.Value, err = f(g.Type, raw); err != nil {
				return nil, err
			}
		}
		out[i] = g
	}
	return out, nil
}
