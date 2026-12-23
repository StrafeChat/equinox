package commands

import (
	"context"
	"errors"
	"slices"
	"strings"
	"unicode/utf8"

	"github.com/StrafeChat/equinox/internal/id"
	"github.com/StrafeChat/equinox/internal/modules/auth"
	"github.com/StrafeChat/equinox/internal/modules/messages"
	"github.com/StrafeChat/equinox/internal/modules/spaces"
)

// Form is a window a bot asks someone to fill in (Discord's modal).
type Form struct {
	CustomID   string               `json:"custom_id"`
	Title      string               `json:"title"`
	Components []messages.Component `json:"components"`
}

const MaxFormTitle = 45

// Clean checks a form and brings it to the shape clients get.
func (f *Form) Clean() error {
	f.Title = strings.TrimSpace(f.Title)
	if n := utf8.RuneCountInString(f.Title); n < 1 || n > MaxFormTitle {
		return &messages.ComponentError{Path: "title", Reason: "must be 1 to 45 characters"}
	}
	if n := utf8.RuneCountInString(f.CustomID); n < 1 || n > messages.MaxCustomID {
		return &messages.ComponentError{Path: "custom_id", Reason: "must be 1 to 100 characters"}
	}
	var err error
	f.Components, err = messages.NormalizeForm(f.Components)
	return err
}

// Press is a button pressed, a menu used, or a form sent. A message everyone sees is named by
// MessageID; one only the person sees, and a form, come as the Seal they were shown with.
type Press struct {
	MessageID     int64
	Seal          string
	CustomID      string
	ComponentType int
	Values        []string
	Fields        map[string]string
	// OpenedBy is the interaction a form was the answer to, as the person's instance names it.
	OpenedBy int64

	component *messages.Component
	source    *messages.Message // nil for one only the person sees
	sealed    *sealed
}

func pressKind(kind int) bool { return kind == KindComponent || kind == KindForm }

// OptionType is the command option a menu's picks are like, which is how ids in them are
// carried across instances; 0 for plain values.
func OptionType(componentType int) int {
	switch componentType {
	case messages.ComponentUserSelect:
		return OptUser
	case messages.ComponentRoleSelect:
		return OptRole
	case messages.ComponentMentionableSelect:
		return OptMentionable
	case messages.ComponentRoomSelect:
		return OptRoom
	}
	return 0
}

func (r *Request) press() (*Press, error) {
	p := &Press{Seal: r.Token, CustomID: r.CustomID, ComponentType: r.ComponentType, Values: r.Values, Fields: r.Fields}
	var err error
	if r.MessageID != "" {
		if p.MessageID, err = id.Parse(r.MessageID); err != nil {
			return nil, badOption("message_id", "invalid id")
		}
	}
	if r.OpenedBy != "" {
		if p.OpenedBy, err = id.Parse(r.OpenedBy); err != nil {
			return nil, badOption("interaction_id", "invalid id")
		}
	}
	return p, p.sane(r.Kind)
}

// sane bounds what comes in before anything is looked up or passed on.
func (p *Press) sane(kind int) error {
	if len(p.Seal) > MaxSeal || len(p.Values) > messages.MaxSelectOptions || len(p.Fields) > messages.MaxComponentRows {
		return ErrUnknownComponent
	}
	for name, text := range p.Fields {
		if utf8.RuneCountInString(text) > messages.MaxFieldRunes || !utf8.ValidString(text) {
			return badOption(name, "this text is too short or too long")
		}
	}
	if kind == KindForm && p.Seal == "" {
		return ErrFormOver
	}
	if kind == KindComponent && (p.CustomID == "" || (p.MessageID == 0) == (p.Seal == "")) {
		return ErrUnknownComponent
	}
	return nil
}

// checkPress is check for a press: the room, the bot, and what was pressed as the bot last had
// it. A seal is read only by the bot's own instance.
func (s *Service) checkPress(ctx context.Context, u *Use, roomID, botID int64) (*auth.User, error) {
	p := u.Press
	if err := p.sane(u.Kind); err != nil {
		return nil, err
	}
	bot, err := s.meet(ctx, u, roomID, botID, true)
	if err != nil {
		return nil, err
	}
	if u.Kind == KindForm {
		if bot.IsRemote() {
			return bot, nil
		}
		if p.sealed, err = s.unseal(ctx, u, botID, p.Seal, sealForm); err != nil {
			return nil, err
		}
		if p.sealed == nil || p.sealed.Form == nil {
			return nil, ErrFormOver
		}
		p.Fields, err = fillForm(p.sealed.Form, p.Fields)
		return bot, err
	}
	var shown []messages.Component
	if p.Seal != "" {
		if bot.IsRemote() {
			return bot, nil
		}
		if p.sealed, err = s.unseal(ctx, u, botID, p.Seal, sealMessage); err != nil {
			return nil, err
		}
		if p.sealed == nil {
			return nil, ErrUnknownComponent
		}
		shown = p.sealed.Components
	} else {
		// As in resolve: their own instance has checked that they can read it.
		reader := u.User.ID
		if u.Peer != "" {
			reader = botID
		}
		m, _, err := s.msgs.Get(ctx, reader, u.Room.ID, p.MessageID)
		if errors.Is(err, messages.ErrMessageNotFound) {
			return nil, ErrUnknownComponent
		}
		if err != nil {
			return nil, err
		}
		if m.SenderID != botID || m.WebhookID != nil {
			return nil, ErrUnknownComponent
		}
		p.source, shown = m, m.Components()
	}
	c := messages.FindComponent(shown, p.CustomID)
	if c == nil || c.Disabled || c.Type != p.ComponentType {
		return nil, ErrUnknownComponent
	}
	p.component = c
	return bot, checkPicks(c, p.Values)
}

// checkPicks: a button has no values, a menu as many as it asks for, each once and of its kind.
func checkPicks(c *messages.Component, values []string) error {
	if !c.IsSelect() {
		if len(values) > 0 {
			return badOption(c.CustomID, "a button has no values")
		}
		return nil
	}
	least, most := c.Picks()
	if len(values) < least || len(values) > most {
		return badOption(c.CustomID, "too few or too many were chosen")
	}
	for i, v := range values {
		if slices.Contains(values[:i], v) {
			return badOption(c.CustomID, "one was chosen twice")
		}
		if c.Type == messages.ComponentStringSelect {
			if !slices.ContainsFunc(c.Options, func(o messages.SelectOption) bool { return o.Value == v }) {
				return badOption(c.CustomID, "this value is not one of the choices")
			}
		} else if n, err := id.Parse(v); err != nil || n <= 0 || id.Format(n) != v {
			return badOption(c.CustomID, "this value is an id")
		}
	}
	return nil
}

// fillForm is what was written for each of a form's inputs, "" for one left empty.
func fillForm(f *Form, given map[string]string) (map[string]string, error) {
	out := map[string]string{}
	for i := range f.Components {
		for j := range f.Components[i].Components {
			c := &f.Components[i].Components[j]
			text := given[c.CustomID]
			least, most := c.Lengths()
			switch n := utf8.RuneCountInString(text); {
			case strings.TrimSpace(text) == "" && (c.Required == nil || *c.Required):
				return nil, badOption(c.CustomID, "this is required")
			case n > 0 && (n < least || n > most):
				return nil, badOption(c.CustomID, "this text is too short or too long")
			}
			out[c.CustomID] = text
		}
	}
	for name := range given {
		if _, asked := out[name]; !asked {
			return nil, badOption(name, "the form does not ask for this")
		}
	}
	return out, nil
}

// pressEvent is the data and message of INTERACTION_CREATE for a press.
func (s *Service) pressEvent(ctx context.Context, u *Use) (data, message map[string]any, err error) {
	p := u.Press
	if u.Kind == KindForm {
		rows := make([]map[string]any, 0, len(p.sealed.Form.Components))
		for _, row := range p.sealed.Form.Components {
			for _, c := range row.Components {
				rows = append(rows, map[string]any{"type": messages.ComponentRow, "components": []map[string]any{
					{"type": c.Type, "custom_id": c.CustomID, "value": p.Fields[c.CustomID]},
				}})
			}
		}
		data = map[string]any{"custom_id": p.sealed.Form.CustomID, "components": rows}
		if p.sealed.SourceID != 0 {
			message = map[string]any{"id": id.Format(p.sealed.SourceID), "room_id": id.Format(u.Room.ID)}
			if p.sealed.SourceEphemeral {
				message["ephemeral"] = true
			}
		}
		return data, message, nil
	}
	data = map[string]any{"custom_id": p.CustomID, "component_type": p.component.Type}
	if p.component.IsSelect() {
		data["values"] = append([]string{}, p.Values...)
		resolved, err := s.resolvePicks(ctx, u)
		if err != nil {
			return nil, nil, err
		}
		if len(resolved) > 0 {
			data["resolved"] = resolved
		}
	}
	if p.source != nil {
		return data, s.msgs.MessageJSON(ctx, p.source, nil), nil
	}
	// The bot knows what it said; the server does not.
	return data, map[string]any{
		"id": id.Format(p.sealed.SourceID), "room_id": id.Format(u.Room.ID), "ephemeral": true, "components": p.sealed.Components,
	}, nil
}

func (s *Service) resolvePicks(ctx context.Context, u *Use) (map[string]any, error) {
	c := u.Press.component
	kind := OptionType(c.Type)
	if kind == 0 {
		return nil, nil
	}
	var roles []spaces.SpaceRole
	var err error
	if u.Room.SpaceID != nil {
		if roles, err = s.space.SpaceRoles(ctx, *u.Room.SpaceID); err != nil {
			return nil, err
		}
	}
	n := named{roles: roles}
	for _, v := range u.Press.Values {
		if err := n.add(c.CustomID, kind, v, c.RoomTypes); err != nil {
			return nil, err
		}
	}
	return s.lookUp(ctx, u, &n)
}
