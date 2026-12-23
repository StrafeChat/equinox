package messages

import (
	"bytes"
	"encoding/json"
	"errors"
	"net/url"
	"strconv"
	"strings"
	"unicode/utf8"

	"github.com/StrafeChat/equinox/internal/modules/rooms"
)

// Components are what a bot lets people press on its messages (Discord's model): rows of
// buttons, or a select menu to a row. Like embeds they are for bots, in rooms the server can
// read, and are checked once, on the way in. A press goes to the bot through the commands
// module; a link button is only a link.
//
// Nothing in them is an id of this instance's own (a custom emoji's id is the same everywhere),
// so they cross instances as they are.

// Component types, numbered like Discord's.
const (
	ComponentRow               = 1
	ComponentButton            = 2
	ComponentStringSelect      = 3
	ComponentTextInput         = 4 // in a form only
	ComponentUserSelect        = 5
	ComponentRoleSelect        = 6
	ComponentMentionableSelect = 7
	ComponentRoomSelect        = 8
)

// Button styles.
const (
	ButtonPrimary   = 1
	ButtonSecondary = 2
	ButtonSuccess   = 3
	ButtonDanger    = 4
	ButtonLink      = 5
)

const (
	MaxComponentRows    = 5
	MaxRowButtons       = 5
	MaxSelectOptions    = 25
	MaxCustomID         = 100
	MaxButtonLabel      = 80
	MaxSelectText       = 100
	MaxPlaceholder      = 150
	MaxFormLabel        = 45
	MaxFieldPlaceholder = 100
	MaxFieldRunes       = 4000
)

var (
	// ErrInvalidComponent is what a *ComponentError matches with errors.Is.
	ErrInvalidComponent     = errors.New("invalid component")
	ErrComponentsForBots    = errors.New("components are for bots")
	ErrComponentsEncrypted  = errors.New("components cannot be sent in an end-to-end encrypted room")
	errComponentsWrongShape = &ComponentError{Path: "components", Reason: "must be an array of rows"}
)

// ComponentError names the first field that was refused ("components[0].components[1].label").
type ComponentError struct {
	Path   string
	Reason string
}

func (e *ComponentError) Error() string        { return e.Path + ": " + e.Reason }
func (e *ComponentError) Is(target error) bool { return target == ErrInvalidComponent }

// Component is a row or something in one. Which fields it has depends on its type.
type Component struct {
	Type       int         `json:"type"`
	Components []Component `json:"components,omitempty"` // a row's

	CustomID string `json:"custom_id,omitempty"`
	Disabled bool   `json:"disabled,omitempty"`
	Style    int    `json:"style,omitempty"` // a button's, or 1 one line / 2 several of a text input
	Label    string `json:"label,omitempty"`
	Emoji    string `json:"emoji,omitempty"` // as in a reaction: the emoji, or custom:<id>
	URL      string `json:"url,omitempty"`

	Placeholder string         `json:"placeholder,omitempty"`
	MinValues   *int           `json:"min_values,omitempty"`
	MaxValues   *int           `json:"max_values,omitempty"`
	Options     []SelectOption `json:"options,omitempty"`
	RoomTypes   []int          `json:"room_types,omitempty"`

	MinLength *int   `json:"min_length,omitempty"`
	MaxLength *int   `json:"max_length,omitempty"`
	Required  *bool  `json:"required,omitempty"` // yes unless it says no
	Value     string `json:"value,omitempty"`
}

// SelectOption is a choice of a string select.
type SelectOption struct {
	Label       string `json:"label"`
	Value       string `json:"value"`
	Description string `json:"description,omitempty"`
	Emoji       string `json:"emoji,omitempty"`
	Default     bool   `json:"default,omitempty"`
}

// IsSelect reports whether it is a menu.
func (c *Component) IsSelect() bool {
	return c.Type == ComponentStringSelect || (c.Type >= ComponentUserSelect && c.Type <= ComponentRoomSelect)
}

// Picks is how many a menu takes.
func (c *Component) Picks() (least, most int) {
	least, most = 1, 1
	if c.MinValues != nil {
		least = *c.MinValues
	}
	if c.MaxValues != nil {
		most = *c.MaxValues
	}
	return least, max(least, most)
}

// ComponentList is the `components` field of a body: Set says it was there at all, so that an
// edit without it keeps what the message has and null or [] clears it.
type ComponentList struct {
	Set  bool
	List []Component
}

func (l *ComponentList) UnmarshalJSON(b []byte) error {
	l.Set, l.List = true, nil
	if isJSONNull(bytes.TrimSpace(b)) {
		return nil
	}
	err := json.Unmarshal(b, &l.List)
	var bad *json.UnmarshalTypeError
	if errors.As(err, &bad) && bad.Field != "" {
		return &ComponentError{Path: "components." + bad.Field, Reason: "must be a " + strings.TrimPrefix(bad.Type.String(), "*")}
	}
	if err != nil {
		return errComponentsWrongShape
	}
	if len(l.List) > MaxComponentRows {
		return tooManyRows()
	}
	return nil
}

func (l ComponentList) MarshalJSON() ([]byte, error) {
	return json.Marshal(append([]Component{}, l.List...))
}

func tooManyRows() *ComponentError {
	return &ComponentError{Path: "components", Reason: "at most 5 rows"}
}

type componentChecker struct {
	ids map[string]bool
	err error
}

func (k *componentChecker) fail(path, reason string) {
	if k.err == nil {
		k.err = &ComponentError{Path: path, Reason: reason}
	}
}

func (k *componentChecker) text(s, path string, least, most int) string {
	s = strings.TrimSpace(s)
	switch n := utf8.RuneCountInString(s); {
	case !utf8.ValidString(s):
		k.fail(path, "must be valid text")
	case n == 0 && least > 0:
		k.fail(path, "is required")
	case n < least || n > most:
		k.fail(path, "must be at most "+strconv.Itoa(most)+" characters")
	}
	return s
}

func (k *componentChecker) id(s, path string) string {
	if n := utf8.RuneCountInString(s); n < 1 || n > MaxCustomID || !utf8.ValidString(s) {
		k.fail(path+".custom_id", "must be 1 to 100 characters")
	} else if k.ids[s] {
		k.fail(path+".custom_id", "is used twice")
	}
	k.ids[s] = true
	return s
}

func (k *componentChecker) emoji(s, path string) string {
	if s == "" {
		return ""
	}
	e, err := ValidateReactionEmoji(s)
	if err != nil {
		k.fail(path+".emoji", "must be an emoji or custom:<id>")
	}
	return e
}

func (k *componentChecker) between(v *int, least, most int, path string) {
	if v != nil && (*v < least || *v > most) {
		k.fail(path, "must be "+strconv.Itoa(least)+" to "+strconv.Itoa(most))
	}
}

// NormalizeComponents checks a message's components and brings them to their stored form: each
// has the fields of its type and no others. Doing it again changes nothing.
func NormalizeComponents(list []Component) ([]Component, error) {
	return normalizeRows(list, func(k *componentChecker, in *Component, path string) Component {
		if in.Type == ComponentButton {
			return k.button(in, path)
		}
		return k.menu(in, path)
	})
}

// NormalizeForm does the same for what a form asks: a text input to a row.
func NormalizeForm(list []Component) ([]Component, error) {
	if len(list) == 0 {
		return nil, &ComponentError{Path: "components", Reason: "a form asks for something"}
	}
	return normalizeRows(list, (*componentChecker).field)
}

func normalizeRows(list []Component, one func(*componentChecker, *Component, string) Component) ([]Component, error) {
	if len(list) == 0 {
		return nil, nil
	}
	if len(list) > MaxComponentRows {
		return nil, tooManyRows()
	}
	k := &componentChecker{ids: map[string]bool{}}
	out := make([]Component, 0, len(list))
	for i, row := range list {
		path := "components[" + strconv.Itoa(i) + "]"
		if row.Type != ComponentRow {
			k.fail(path+".type", "must be 1, a row")
		}
		most := 1
		if len(row.Components) > 0 && row.Components[0].Type == ComponentButton {
			most = MaxRowButtons
		}
		if n := len(row.Components); n < 1 || n > most {
			k.fail(path+".components", "a row holds 1 to 5 buttons, or one of anything else")
		}
		r := Component{Type: ComponentRow}
		for j := range row.Components {
			at := path + ".components[" + strconv.Itoa(j) + "]"
			if j > 0 && row.Components[j].Type != ComponentButton {
				k.fail(at, "shares its row only with buttons")
			}
			if k.err != nil {
				return nil, k.err
			}
			r.Components = append(r.Components, one(k, &row.Components[j], at))
		}
		if k.err != nil {
			return nil, k.err
		}
		out = append(out, r)
	}
	return out, nil
}

func (k *componentChecker) button(in *Component, path string) Component {
	c := Component{Type: ComponentButton, Style: in.Style, Disabled: in.Disabled}
	if c.Style == 0 {
		c.Style = ButtonSecondary
	}
	c.Label = k.text(in.Label, path+".label", 0, MaxButtonLabel)
	c.Emoji = k.emoji(in.Emoji, path)
	if c.Label == "" && c.Emoji == "" {
		k.fail(path+".label", "a button needs a label or an emoji")
	}
	switch {
	case c.Style < ButtonPrimary || c.Style > ButtonLink:
		k.fail(path+".style", "must be 1 to 5")
	case c.Style == ButtonLink:
		c.URL = strings.TrimSpace(in.URL)
		u, err := url.Parse(c.URL)
		if err != nil || (u.Scheme != "http" && u.Scheme != "https") || u.Host == "" || len(c.URL) > MaxEmbedURLBytes {
			k.fail(path+".url", "must be an http or https address")
		}
		if in.CustomID != "" {
			k.fail(path+".custom_id", "a link button has none")
		}
	default:
		if in.URL != "" {
			k.fail(path+".url", "only a link button has one")
		}
		c.CustomID = k.id(in.CustomID, path)
	}
	return c
}

func (k *componentChecker) menu(in *Component, path string) Component {
	if !in.IsSelect() {
		k.fail(path+".type", "unknown component type")
		return Component{}
	}
	c := Component{Type: in.Type, Disabled: in.Disabled, MinValues: in.MinValues, MaxValues: in.MaxValues}
	c.CustomID = k.id(in.CustomID, path)
	c.Placeholder = k.text(in.Placeholder, path+".placeholder", 0, MaxPlaceholder)
	most := MaxSelectOptions
	if in.Type == ComponentStringSelect {
		if len(in.Options) < 1 || len(in.Options) > MaxSelectOptions {
			k.fail(path+".options", "must be 1 to 25 options")
		}
		most = max(1, len(in.Options))
		values := map[string]bool{}
		for i, o := range in.Options {
			at := path + ".options[" + strconv.Itoa(i) + "]"
			out := SelectOption{Value: o.Value, Default: o.Default, Emoji: k.emoji(o.Emoji, at)}
			out.Label = k.text(o.Label, at+".label", 1, MaxSelectText)
			out.Description = k.text(o.Description, at+".description", 0, MaxSelectText)
			if n := utf8.RuneCountInString(o.Value); n < 1 || n > MaxSelectText || !utf8.ValidString(o.Value) {
				k.fail(at+".value", "must be 1 to 100 characters")
			}
			if values[o.Value] {
				k.fail(at+".value", "is used twice")
			}
			values[o.Value] = true
			c.Options = append(c.Options, out)
		}
	}
	k.between(in.MinValues, 0, most, path+".min_values")
	k.between(in.MaxValues, 1, most, path+".max_values")
	if in.MaxValues != nil && in.MinValues != nil && *in.MinValues > *in.MaxValues {
		k.fail(path+".min_values", "is above max_values")
	}
	if in.Type == ComponentRoomSelect {
		if len(in.RoomTypes) > 10 {
			k.fail(path+".room_types", "at most 10")
		}
		c.RoomTypes = in.RoomTypes
	}
	return c
}

func (k *componentChecker) field(in *Component, path string) Component {
	if in.Type != ComponentTextInput {
		k.fail(path+".type", "a form holds only text inputs")
		return Component{}
	}
	c := Component{Type: in.Type, Style: in.Style, MinLength: in.MinLength, MaxLength: in.MaxLength, Required: in.Required, Value: in.Value}
	if c.Style == 0 {
		c.Style = 1
	}
	k.between(&c.Style, 1, 2, path+".style")
	c.CustomID = k.id(in.CustomID, path)
	c.Label = k.text(in.Label, path+".label", 1, MaxFormLabel)
	c.Placeholder = k.text(in.Placeholder, path+".placeholder", 0, MaxFieldPlaceholder)
	k.between(in.MinLength, 0, MaxFieldRunes, path+".min_length")
	k.between(in.MaxLength, 1, MaxFieldRunes, path+".max_length")
	least, most := c.Lengths()
	if least > most {
		k.fail(path+".min_length", "is above max_length")
	}
	if utf8.RuneCountInString(in.Value) > most || !utf8.ValidString(in.Value) {
		k.fail(path+".value", "is longer than max_length")
	}
	return c
}

// Lengths is how short and long a text input's answer may be, when there is one.
func (c *Component) Lengths() (least, most int) {
	most = MaxFieldRunes
	if c.MinLength != nil {
		least = *c.MinLength
	}
	if c.MaxLength != nil {
		most = *c.MaxLength
	}
	return least, most
}

// FindComponent is the one with that custom id, nil when there is none.
func FindComponent(list []Component, customID string) *Component {
	for i := range list {
		for j := range list[i].Components {
			if c := &list[i].Components[j]; c.CustomID == customID && customID != "" {
				return c
			}
		}
	}
	return nil
}

// Components decodes the message's components.
func (m *Message) Components() []Component {
	if m == nil || m.ComponentsJSON == "" || m.Ciphertext != "" {
		return nil
	}
	var out []Component
	if json.Unmarshal([]byte(m.ComponentsJSON), &out) != nil {
		return nil
	}
	return out
}

// SetComponents stores them ("" for none).
func (m *Message) SetComponents(list []Component) { m.ComponentsJSON = encodeComponents(list) }

func encodeComponents(list []Component) string {
	if len(list) == 0 {
		return ""
	}
	b, err := json.Marshal(list)
	if err != nil {
		return ""
	}
	return string(b)
}

// ComponentsAllowedIn says whether a room can carry components: only one the server can read.
func ComponentsAllowedIn(room *rooms.Room) bool { return EmbedsAllowedIn(room) }

// ComponentEmojis is every emoji the components use, in a reaction's form.
func ComponentEmojis(list []Component) []string {
	var out []string
	eachComponent(list, func(c *Component) {
		if c.Emoji != "" {
			out = append(out, c.Emoji)
		}
		for _, o := range c.Options {
			if o.Emoji != "" {
				out = append(out, o.Emoji)
			}
		}
	})
	return out
}

func eachComponent(list []Component, f func(*Component)) {
	for i := range list {
		for j := range list[i].Components {
			f(&list[i].Components[j])
		}
	}
}

// withComponentsText is text followed by what the components say and link to, for automod.
func withComponentsText(text string, list []Component) string {
	parts := []string{text}
	eachComponent(list, func(c *Component) {
		parts = append(parts, c.Label, c.URL, c.Placeholder)
		for _, o := range c.Options {
			parts = append(parts, o.Label, o.Description)
		}
	})
	kept := parts[:0]
	for _, p := range parts {
		if p != "" {
			kept = append(kept, p)
		}
	}
	return strings.Join(kept, "\n")
}
