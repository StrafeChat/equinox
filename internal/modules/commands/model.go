// Package commands is what a bot can be asked to do without reading a room (issue #70): the
// commands an application declares, who may use them in a space, and the interaction that
// carries one use to the bot and its answer back.
//
// The person's instance and the bot's deal with each other directly when they are not the same
// one; each checks the use by its own copy of the space. The space's origin keeps the settings
// (spaces/command_settings.go).
package commands

import (
	"encoding/json"
	"math"
	"net/http"
	"regexp"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/StrafeChat/equinox/internal/id"
	"github.com/StrafeChat/equinox/internal/modules/permissions"
)

// Command types, numbered like Discord's.
const (
	TypeSlash   = 1 // typed: /name
	TypeUser    = 2 // in a person's menu
	TypeMessage = 3 // in a message's menu
)

// Option types, numbered like Discord's.
const (
	OptSubcommand  = 1
	OptGroup       = 2
	OptString      = 3
	OptInteger     = 4
	OptBoolean     = 5
	OptUser        = 6
	OptRoom        = 7
	OptRole        = 8
	OptMentionable = 9 // a person or a role
	OptNumber      = 10
)

const (
	MaxSlashCommands   = 100
	MaxContextCommands = 5 // of each kind
	MaxOptions         = 25
	MaxChoices         = 25
	MaxDescription     = 100
	MaxChoiceLen       = 100
	MaxStringValue     = 6000
	maxCommandRunes    = 8000
	maxSafeInt         = 1<<53 - 1
)

// Error is a refusal, phrased for whoever asked. Code is stable; Path names the bad field.
type Error struct {
	Status  int
	Code    string
	Message string
	Path    string
}

func (e *Error) Error() string { return e.Message }

func refusal(status int, code, msg string) *Error {
	return &Error{Status: status, Code: code, Message: msg}
}

func invalid(path, msg string) *Error {
	return &Error{Status: http.StatusBadRequest, Code: "invalid_command", Message: msg, Path: path}
}

var (
	ErrUnknownCommand     = refusal(http.StatusNotFound, "unknown_command", "that command does not exist")
	ErrNotAllowed         = refusal(http.StatusForbidden, "command_not_allowed", "you may not use that command here")
	ErrChanged            = refusal(http.StatusConflict, "command_changed", "that command was changed - try again")
	ErrBotOffline         = refusal(http.StatusConflict, "bot_offline", "that bot is offline")
	ErrEncrypted          = refusal(http.StatusConflict, "room_encrypted", "this does not work in an end-to-end encrypted room: a bot may not read messages there")
	ErrBots               = refusal(http.StatusForbidden, "bots_cannot_use_commands", "bots cannot use commands")
	ErrUnknownInteraction = refusal(http.StatusNotFound, "unknown_interaction", "that interaction does not exist, or it is over")
	ErrAlreadyAnswered    = refusal(http.StatusConflict, "already_answered", "that interaction was answered already")
	ErrNotAnswered        = refusal(http.StatusConflict, "not_answered", "answer the interaction first")
	ErrInvalidAnswer      = refusal(http.StatusBadRequest, "invalid_answer", "that is not an answer to this interaction")
	ErrEphemeralFiles     = refusal(http.StatusBadRequest, "ephemeral_attachments", "an answer only one person sees cannot have attachments")
	ErrUnknownComponent   = refusal(http.StatusNotFound, "unknown_component", "that button or menu is not there any more")
	ErrFormOver           = refusal(http.StatusGone, "form_expired", "that form is not open any more")
	ErrUnavailable        = refusal(http.StatusBadGateway, "instance_unreachable", "the instance this bot runs on could not be reached")
	ErrTooOld             = refusal(http.StatusBadGateway, "instance_too_old", "the instance this bot runs on does not support commands from other instances yet")
)

// Choice is one of the values an option can take.
type Choice struct {
	Name  string `json:"name"`
	Value any    `json:"value"`
}

// Option is one argument of a slash command, or a subcommand holding its own.
type Option struct {
	Type         int      `json:"type"`
	Name         string   `json:"name"`
	Description  string   `json:"description"`
	Required     bool     `json:"required,omitempty"`
	Choices      []Choice `json:"choices,omitempty"`
	Options      []Option `json:"options,omitempty"`
	MinValue     *float64 `json:"min_value,omitempty"`
	MaxValue     *float64 `json:"max_value,omitempty"`
	MinLength    *int     `json:"min_length,omitempty"`
	MaxLength    *int     `json:"max_length,omitempty"`
	Autocomplete bool     `json:"autocomplete,omitempty"`
	RoomTypes    []int    `json:"room_types,omitempty"`
}

// Definition is what a command is, apart from its identity.
type Definition struct {
	Description string   `json:"description"`
	Options     []Option `json:"options,omitempty"`
	// DefaultMemberPermissions is what a member needs until the space says otherwise, a decimal
	// string: null is everyone, "0" administrators only.
	DefaultMemberPermissions *string `json:"default_member_permissions"`
	// PMPermission: it also works in a PM with the bot.
	PMPermission *bool `json:"pm_permission"`
}

// Command is a declared command.
type Command struct {
	ID            int64
	ApplicationID int64
	Type          int
	Name          string
	Definition
	// Version changes with the definition: a client that uses an older one is told to look again.
	Version   int64
	CreatedAt time.Time
	UpdatedAt time.Time
}

// Input is a command as an application declares it.
type Input struct {
	Type int    `json:"type"`
	Name string `json:"name"`
	Definition
}

// Wire is a command as clients and other instances get it.
type Wire struct {
	ID            string `json:"id"`
	ApplicationID string `json:"application_id"`
	Type          int    `json:"type"`
	Name          string `json:"name"`
	Definition
	Version string `json:"version"`
}

func (c *Command) Wire() Wire {
	return Wire{ID: id.Format(c.ID), ApplicationID: id.Format(c.ApplicationID), Type: c.Type, Name: c.Name, Definition: c.Definition, Version: id.Format(c.Version)}
}

// Command reads a command another instance describes, held to the rules it would be here.
func (w *Wire) Command() (*Command, error) {
	cid, err := id.Parse(w.ID)
	if err != nil {
		return nil, invalid("id", "invalid id")
	}
	aid, err := id.Parse(w.ApplicationID)
	if err != nil {
		return nil, invalid("application_id", "invalid id")
	}
	version, err := id.Parse(w.Version)
	if err != nil {
		return nil, invalid("version", "invalid version")
	}
	in := Input{Type: w.Type, Name: w.Name, Definition: w.Definition}
	if err := in.clean(); err != nil {
		return nil, err
	}
	return &Command{ID: cid, ApplicationID: aid, Type: in.Type, Name: in.Name, Definition: in.Definition, Version: version}, nil
}

func (c *Command) worksInPMs() bool { return c.PMPermission == nil || *c.PMPermission }

// needs is the default permissions: set says there are any, and bits 0 is administrators only.
func (c *Command) needs() (bits int64, set bool) {
	if c.DefaultMemberPermissions == nil {
		return 0, false
	}
	v, err := permissions.ParseFull(*c.DefaultMemberPermissions)
	if err != nil {
		return 0, true // a bit this instance does not know: nobody but administrators has it
	}
	return v, true
}

// slashName is a command's or option's name: letters of any script, digits, - and _.
var slashName = regexp.MustCompile(`^[-_'\p{L}\p{M}\p{N}]{1,32}$`)

// clean checks a declared command and brings it to its stored form.
func (in *Input) clean() error {
	if in.Type == 0 {
		in.Type = TypeSlash
	}
	in.Name = strings.TrimSpace(in.Name)
	in.Description = strings.TrimSpace(in.Description)
	switch in.Type {
	case TypeSlash:
		in.Name = strings.ToLower(in.Name)
		if !slashName.MatchString(in.Name) {
			return invalid("name", "a command's name is 1 to 32 letters, digits, - or _")
		}
		if err := cleanDescription(in.Description, "description"); err != nil {
			return err
		}
	case TypeUser, TypeMessage:
		if n := utf8.RuneCountInString(in.Name); n < 1 || n > 32 || strings.ContainsFunc(in.Name, func(r rune) bool { return r < ' ' }) {
			return invalid("name", "a command's name is 1 to 32 characters")
		}
		if in.Description != "" || len(in.Options) > 0 {
			return invalid("options", "only slash commands have a description and options")
		}
	default:
		return invalid("type", "unknown command type")
	}
	if p := in.DefaultMemberPermissions; p != nil {
		if _, err := permissions.ParseFull(*p); err != nil {
			return invalid("default_member_permissions", "not a permission value: a decimal string of known bits")
		}
	}
	if in.PMPermission == nil {
		yes := true
		in.PMPermission = &yes
	}
	if err := cleanOptions(in.Options, "options", 0); err != nil {
		return err
	}
	if raw, err := json.Marshal(in); err != nil || utf8.RuneCount(raw) > 4*maxCommandRunes || textLen(in) > maxCommandRunes {
		return invalid("", "that command is too large")
	}
	return nil
}

func cleanDescription(s, path string) error {
	if n := utf8.RuneCountInString(s); n < 1 || n > MaxDescription {
		return invalid(path, "a description is 1 to 100 characters")
	}
	return nil
}

func textLen(in *Input) int {
	n := utf8.RuneCountInString(in.Name + in.Description)
	var walk func([]Option)
	walk = func(list []Option) {
		for _, o := range list {
			n += utf8.RuneCountInString(o.Name + o.Description)
			for _, c := range o.Choices {
				n += utf8.RuneCountInString(c.Name)
				if s, ok := c.Value.(string); ok {
					n += utf8.RuneCountInString(s)
				}
			}
			walk(o.Options)
		}
	}
	walk(in.Options)
	return n
}

// cleanOptions: a level holds either subcommands (and groups of them) or arguments, a group only
// subcommands, and required arguments come first. depth is 0 for the command itself, 1 in a
// group, 2 in a subcommand.
func cleanOptions(list []Option, path string, depth int) error {
	if len(list) > MaxOptions {
		return invalid(path, "too many options")
	}
	names := map[string]bool{}
	subs, optional := 0, false
	for i := range list {
		o, at := &list[i], path+"."+list[i].Name
		o.Name = strings.ToLower(strings.TrimSpace(o.Name))
		o.Description = strings.TrimSpace(o.Description)
		if !slashName.MatchString(o.Name) {
			return invalid(at, "an option's name is 1 to 32 letters, digits, - or _")
		}
		if names[o.Name] {
			return invalid(at, "two options have the same name")
		}
		names[o.Name] = true
		if err := cleanDescription(o.Description, at+".description"); err != nil {
			return err
		}
		if o.Type == OptSubcommand || o.Type == OptGroup {
			subs++
			next := 2
			if o.Type == OptGroup {
				next = 1
				if len(o.Options) == 0 {
					return invalid(at, "a group needs a subcommand")
				}
			}
			if depth == 2 || (depth == 1 && o.Type == OptGroup) {
				return invalid(at, "subcommands cannot be nested this deep")
			}
			o.Required, o.Autocomplete, o.Choices, o.RoomTypes = false, false, nil, nil
			o.MinValue, o.MaxValue, o.MinLength, o.MaxLength = nil, nil, nil, nil
			if err := cleanOptions(o.Options, at, next); err != nil {
				return err
			}
			continue
		}
		if depth == 1 {
			return invalid(at, "a group holds only subcommands")
		}
		if o.Type < OptString || o.Type > OptNumber {
			return invalid(at, "unknown option type")
		}
		if o.Required && optional {
			return invalid(at, "required options come before optional ones")
		}
		optional = optional || !o.Required
		if err := o.cleanArgument(at); err != nil {
			return err
		}
	}
	if subs != 0 && subs != len(list) {
		return invalid(path, "a command has subcommands or arguments, not both")
	}
	return nil
}

func (o *Option) cleanArgument(at string) error {
	if len(o.Options) > 0 {
		return invalid(at, "only subcommands and groups hold options")
	}
	numeric := o.Type == OptInteger || o.Type == OptNumber
	if (len(o.Choices) > 0 || o.Autocomplete) && o.Type != OptString && !numeric {
		return invalid(at, "only text and number options have choices or autocomplete")
	}
	if len(o.Choices) > 0 && o.Autocomplete {
		return invalid(at, "an option has choices or autocomplete, not both")
	}
	if (o.MinValue != nil || o.MaxValue != nil) && !numeric {
		return invalid(at, "only number options have a smallest and largest value")
	}
	if (o.MinLength != nil || o.MaxLength != nil) && o.Type != OptString {
		return invalid(at, "only text options have a length")
	}
	if o.MinValue != nil && o.MaxValue != nil && *o.MinValue > *o.MaxValue {
		return invalid(at, "min_value is above max_value")
	}
	for _, n := range []*int{o.MinLength, o.MaxLength} {
		if n != nil && (*n < 0 || *n > MaxStringValue) {
			return invalid(at, "a length is 0 to 6000")
		}
	}
	if o.MinLength != nil && o.MaxLength != nil && *o.MinLength > *o.MaxLength {
		return invalid(at, "min_length is above max_length")
	}
	if len(o.RoomTypes) > 0 && o.Type != OptRoom || len(o.RoomTypes) > 10 {
		return invalid(at, "only room options have room_types")
	}
	return cleanChoices(o.Type, o.Choices, at+".choices")
}

func cleanChoices(optType int, list []Choice, at string) error {
	if len(list) > MaxChoices {
		return invalid(at, "at most 25 choices")
	}
	for i := range list {
		c := &list[i]
		c.Name = strings.TrimSpace(c.Name)
		if n := utf8.RuneCountInString(c.Name); n < 1 || n > MaxChoiceLen {
			return invalid(at, "a choice's name is 1 to 100 characters")
		}
		v, ok := scalar(optType, c.Value)
		if s, isText := v.(string); !ok || (isText && utf8.RuneCountInString(s) > MaxChoiceLen) {
			return invalid(at, "a choice's value does not fit its option")
		}
		c.Value = v
	}
	return nil
}

// scalar reads a text or number value as the option's type; JSON numbers arrive as float64.
func scalar(optType int, v any) (any, bool) {
	switch optType {
	case OptString:
		s, ok := v.(string)
		return s, ok && utf8.ValidString(s)
	case OptInteger, OptNumber:
		var f float64
		switch n := v.(type) {
		case float64:
			f = n
		case int64:
			f = float64(n)
		default:
			return nil, false
		}
		if math.IsNaN(f) || math.Abs(f) > maxSafeInt {
			return nil, false
		}
		if optType == OptNumber {
			return f, true
		}
		if f != math.Trunc(f) {
			return nil, false
		}
		return int64(f), true
	}
	return nil, false
}
