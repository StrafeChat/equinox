package commands

import (
	"context"
	"errors"
	"slices"
	"strconv"
	"time"
	"unicode/utf8"

	"github.com/StrafeChat/equinox/internal/id"
	"github.com/StrafeChat/equinox/internal/logger"
	"github.com/StrafeChat/equinox/internal/modules/auth"
	"github.com/StrafeChat/equinox/internal/modules/botstats"
	"github.com/StrafeChat/equinox/internal/modules/messages"
	"github.com/StrafeChat/equinox/internal/modules/permissions"
	"github.com/StrafeChat/equinox/internal/modules/rooms"
	"github.com/StrafeChat/equinox/internal/modules/spaces"
	"github.com/StrafeChat/equinox/internal/stargate"
)

// Use is one use of a command, checked, on its way to the bot. Options and Target hold ids.
type Use struct {
	InteractionID int64
	Kind          int
	User          *auth.User
	Room          *rooms.Room
	Command       *Command
	Options       []Given
	Target        int64  // the person or message of a menu command
	Press         *Press // instead of a command
	// Peer, PeerID and Ticket are set on a use another instance passed on (Interaction).
	Peer   string
	PeerID int64
	Ticket string
	// Opened is the interaction a form for another instance's bot was the answer to.
	Opened *Interaction
}

// Request is what a client asks for.
type Request struct {
	Kind      int     `json:"type"`
	BotID     string  `json:"bot_id"`
	CommandID string  `json:"command_id"`
	Version   string  `json:"version"`
	Options   []Given `json:"options"`
	TargetID  string  `json:"target_id"`

	// Of a press (Press). Token is the seal the message or form was shown with.
	MessageID     string            `json:"message_id"`
	CustomID      string            `json:"custom_id"`
	ComponentType int               `json:"component_type"`
	Values        []string          `json:"values"`
	Token         string            `json:"token"`
	Fields        map[string]string `json:"fields"`
	OpenedBy      string            `json:"interaction_id"`
}

// Invoke is a person using a command. The answer is the interaction; what the bot says comes as
// messages in the room and INTERACTION_RESPONSE events to the person.
func (s *Service) Invoke(ctx context.Context, user *auth.User, roomID int64, in *Request) (int64, error) {
	botID, err := id.Parse(in.BotID)
	if err != nil {
		return 0, ErrUnknownCommand
	}
	u := &Use{InteractionID: id.Next(), Kind: in.Kind, User: user, Options: in.Options}
	if in.TargetID != "" {
		if u.Target, err = id.Parse(in.TargetID); err != nil {
			return 0, badOption("target_id", "invalid id")
		}
	}
	if pressKind(u.Kind) {
		if u.Press, err = in.press(); err != nil {
			return 0, err
		}
	}
	bot, err := s.check(ctx, u, roomID, botID, in.CommandID, in.Version)
	if err != nil {
		return 0, err
	}
	if !bot.IsRemote() {
		return u.InteractionID, s.deliver(ctx, bot, u)
	}
	// Written first: the bot may answer before its instance has.
	rec := u.record(bot.ID)
	if u.Kind == KindForm {
		// The command the form came from, as this instance saw it used: the seal, which also
		// says, is not this instance's to read.
		opened, err := s.store.GetInteraction(ctx, u.Press.OpenedBy)
		if err != nil {
			return 0, err
		}
		if opened != nil && opened.UserID == user.ID && opened.BotID == bot.ID && opened.RoomID == roomID {
			rec.CommandType, rec.CommandName = opened.CommandType, opened.CommandName
			u.Opened = opened
		}
	}
	if err := s.store.PutInteraction(ctx, rec); err != nil {
		return 0, err
	}
	if err := s.fed.RemoteInvoke(ctx, bot, u); err != nil {
		if errors.Is(err, ErrChanged) || errors.Is(err, ErrUnknownCommand) {
			s.forgetRemote(ctx, bot.ID)
		}
		return 0, err
	}
	return u.InteractionID, nil
}

// InvokeFromPeer is a use of a command of a bot here by another instance's user, checked again
// by this instance's own copy of the space.
func (s *Service) InvokeFromPeer(ctx context.Context, u *Use, roomID, botID int64, commandID, version string) error {
	u.InteractionID = id.Next()
	bot, err := s.check(ctx, u, roomID, botID, commandID, version)
	if err != nil {
		return err
	}
	if bot.IsRemote() {
		return ErrUnknownCommand
	}
	return s.deliver(ctx, bot, u)
}

// meet fills in the use's room and finds the bot there.
func (s *Service) meet(ctx context.Context, u *Use, roomID, botID int64, press bool) (*auth.User, error) {
	if u.User.Bot {
		return nil, ErrBots
	}
	room, participants, err := s.room(ctx, u.User.ID, roomID, press)
	if err != nil {
		return nil, err
	}
	u.Room = room
	bots, err := s.botsAt(ctx, u.User.ID, room, participants)
	if err != nil {
		return nil, err
	}
	i := slices.IndexFunc(bots, func(b *auth.User) bool { return b.ID == botID })
	if i < 0 || !s.botSees(ctx, botID, room) {
		return nil, ErrUnknownCommand
	}
	return bots[i], nil
}

// check fills in the use's room, command and options, or refuses it.
func (s *Service) check(ctx context.Context, u *Use, roomID, botID int64, commandID, version string) (*auth.User, error) {
	if u.Press != nil && pressKind(u.Kind) {
		return s.checkPress(ctx, u, roomID, botID)
	}
	if u.Kind != KindCommand && u.Kind != KindAutocomplete {
		return nil, badOption("type", "unknown interaction type")
	}
	bot, err := s.meet(ctx, u, roomID, botID, false)
	if err != nil {
		return nil, err
	}
	room := u.Room
	list, err := s.commandsOf(ctx, bot, placeOf(room), false)
	if err != nil {
		return nil, err
	}
	i := slices.IndexFunc(list, func(c Command) bool { return id.Format(c.ID) == commandID })
	if i < 0 {
		return nil, ErrUnknownCommand
	}
	u.Command = &list[i]
	if !u.Command.fits(room) {
		return nil, ErrEncrypted
	}
	if id.Format(u.Command.Version) != version {
		s.forgetRemote(ctx, botID)
		return nil, ErrChanged
	}
	scope, err := s.scopeIn(ctx, u.User.ID, room)
	if err != nil {
		return nil, err
	}
	set, err := s.settingsIn(ctx, room, botID)
	if err != nil {
		return nil, err
	}
	if !usable(u.Command, set, scope) {
		return nil, ErrNotAllowed
	}
	switch {
	case u.Command.Type == TypeSlash:
		if u.Target != 0 {
			return nil, badOption("target_id", "a slash command has no target")
		}
		if u.Options, err = fill(u.Command.Options, u.Options, u.Kind == KindAutocomplete); err != nil {
			return nil, err
		}
	case u.Kind != KindCommand || len(u.Options) > 0 || u.Target == 0:
		return nil, badOption("target_id", "this command is used on a person or a message")
	}
	return bot, nil
}

func (u *Use) record(botID int64) *Interaction {
	i := &Interaction{
		ID: u.InteractionID, Kind: u.Kind, BotID: botID, UserID: u.User.ID, RoomID: u.Room.ID,
		Peer: u.Peer, PeerID: u.PeerID, Ticket: u.Ticket, CreatedAt: time.Now().UTC().Truncate(time.Millisecond),
	}
	if u.Command != nil {
		i.CommandType, i.CommandName = u.Command.Type, u.Command.fullName(u.Options)
	}
	if u.Press != nil {
		i.SourceID = u.Press.MessageID
		if v := u.Press.sealed; v != nil {
			i.SourceID, i.SourceEphemeral = v.SourceID, v.Kind == sealMessage || v.SourceEphemeral
			i.CommandType, i.CommandName = v.CommandType, v.CommandName
		}
	}
	return i
}

// fullName is the command with the subcommand used, as people type it.
func (c *Command) fullName(options []Given) string {
	name := c.Name
	for len(options) == 1 && (options[0].Type == OptSubcommand || options[0].Type == OptGroup) {
		name += " " + options[0].Name
		options = options[0].Options
	}
	return name
}

// deliver gives a use to a bot of this instance.
func (s *Service) deliver(ctx context.Context, bot *auth.User, u *Use) error {
	over, err := s.endpoints.Of(ctx, bot.ID)
	if err != nil {
		return err
	}
	if over == nil && !bot.Presence.Online {
		if u.Kind == KindCommand {
			s.stats.Add(bot.ID, botstats.KindMissed, u.FullName())
		}
		return ErrBotOffline
	}
	event, err := s.event(ctx, bot, u)
	if err != nil {
		return err
	}
	if err := s.store.PutInteraction(ctx, u.record(bot.ID)); err != nil {
		return err
	}
	if over != nil {
		s.postTo(over, bot, u, event)
		return nil
	}
	if err := stargate.PublishToUserIn(ctx, s.redis, bot.ID, stargate.InRoom(u.Room.SpaceID, u.Room.ID), "INTERACTION_CREATE", event, s.region); err != nil {
		return err
	}
	s.countUse(ctx, bot, u)
	return nil
}

// countUse adds a use to the bot's statistics: the command and the instance it came from,
// nothing else about it.
func (s *Service) countUse(ctx context.Context, bot *auth.User, u *Use) {
	switch {
	case s.stats == nil || u.Kind == KindAutocomplete:
		return
	case u.Press != nil:
		s.stats.Add(bot.ID, botstats.KindPress, "")
	default:
		s.stats.Add(bot.ID, botstats.KindCommand, u.FullName())
	}
	from := u.User.HomeDomain
	if u.Room.SpaceID != nil {
		from = s.origin(ctx, *u.Room.SpaceID)
	}
	s.stats.Add(bot.ID, botstats.KindFrom, from)
}

// event is INTERACTION_CREATE: the use, who made it with what they may do in the room, and the
// accounts, roles, rooms and message it names. Nothing about the person beyond what the bot
// would see on a message of theirs.
func (s *Service) event(ctx context.Context, bot *auth.User, u *Use) (map[string]any, error) {
	if u.Press != nil {
		app, err := s.apps.AppForBot(ctx, bot.ID)
		if err != nil {
			return nil, err
		}
		if app == nil {
			return nil, ErrUnknownCommand
		}
		data, message, err := s.pressEvent(ctx, u)
		if err != nil {
			return nil, err
		}
		out, err := s.envelope(ctx, bot, u, app.ID, data)
		if err == nil && message != nil {
			out["message"] = message
			err = s.msgs.HideFromBot(ctx, bot, u.Room.ID, message)
		}
		return out, err
	}
	data := map[string]any{"id": id.Format(u.Command.ID), "name": u.Command.Name, "type": u.Command.Type}
	if len(u.Options) > 0 {
		data["options"] = u.Options
	}
	resolved, err := s.resolve(ctx, bot, u)
	if err != nil {
		return nil, err
	}
	if len(resolved) > 0 {
		data["resolved"] = resolved
	}
	if u.Target != 0 {
		data["target_id"] = id.Format(u.Target)
	}
	return s.envelope(ctx, bot, u, u.Command.ApplicationID, data)
}

func (s *Service) envelope(ctx context.Context, bot *auth.User, u *Use, appID int64, data map[string]any) (map[string]any, error) {
	out := map[string]any{
		"id": id.Format(u.InteractionID), "type": u.Kind, "application_id": id.Format(appID),
		"room_id": id.Format(u.Room.ID), "user": s.msgs.UserObjects(ctx, []int64{u.User.ID})[u.User.ID], "data": data,
	}
	if u.Room.SpaceID != nil {
		out["space_id"] = id.Format(*u.Room.SpaceID)
		scope, err := s.scopeIn(ctx, u.User.ID, u.Room)
		if err != nil {
			return nil, err
		}
		out["member"] = memberJSON(scope)
		perms, err := s.space.EffectiveChannelPermissions(ctx, bot.ID, *u.Room.SpaceID, u.Room.ID)
		if err != nil {
			return nil, err
		}
		out["app_permissions"] = strconv.FormatInt(perms, 10)
	}
	return out, nil
}

func memberJSON(scope *spaces.CommandScope) map[string]any {
	roles := make([]string, len(scope.Roles))
	for i, r := range scope.Roles {
		roles[i] = id.Format(r)
	}
	return map[string]any{"role_ids": roles, "nickname": scope.Nick, "permissions": strconv.FormatInt(scope.Perms, 10)}
}

// resolve looks up what the use names, and refuses what the person could not have picked: an
// account not in the room, a room they cannot see. In an autocomplete nothing is looked up.
func (s *Service) resolve(ctx context.Context, bot *auth.User, u *Use) (map[string]any, error) {
	if u.Kind == KindAutocomplete {
		return nil, nil
	}
	n := named{}
	if u.Room.SpaceID != nil {
		var err error
		if n.roles, err = s.space.SpaceRoles(ctx, *u.Room.SpaceID); err != nil {
			return nil, err
		}
	}
	var walk func(defs []Option, given []Given) error
	walk = func(defs []Option, given []Given) error {
		for _, g := range given {
			i := slices.IndexFunc(defs, func(o Option) bool { return o.Name == g.Name })
			if i < 0 {
				continue
			}
			if len(g.Options) > 0 {
				if err := walk(defs[i].Options, g.Options); err != nil {
					return err
				}
				continue
			}
			raw, _ := g.Value.(string)
			if err := n.add(g.Name, g.Type, raw, defs[i].RoomTypes); err != nil {
				return err
			}
		}
		return nil
	}
	if err := walk(u.Command.Options, u.Options); err != nil {
		return nil, err
	}
	if u.Command.Type == TypeUser {
		n.people = append(n.people, u.Target)
	}
	out, err := s.lookUp(ctx, u, &n)
	if err != nil {
		return nil, err
	}
	if u.Command.Type == TypeMessage {
		// Read as the person here, and as the bot when they are elsewhere: their own instance
		// has checked that they can read it, and only it can ask the space's origin for them.
		reader := u.User.ID
		if u.Peer != "" {
			reader = bot.ID
		}
		m, _, err := s.msgs.Get(ctx, reader, u.Room.ID, u.Target)
		if err != nil {
			return nil, err
		}
		if m.SystemType != "" {
			return nil, badOption("target_id", "a command cannot be used on this message")
		}
		out["messages"] = map[string]any{id.Format(m.ID): s.msgs.MessageJSON(ctx, m, nil)}
	}
	return out, nil
}

// named is the accounts, roles and rooms a use names.
type named struct {
	people, roleIDs, roomIDs []int64
	limits                   map[int64][]int // room -> the types its option takes
	roles                    []spaces.SpaceRole
}

func (n *named) isRole(rid int64) bool {
	return slices.ContainsFunc(n.roles, func(r spaces.SpaceRole) bool { return r.ID == rid })
}

// add files raw, a value of a command option's type, under what it is; anything that is not an
// id names nothing.
func (n *named) add(name string, optType int, raw string, roomTypes []int) error {
	v, _ := id.Parse(raw)
	switch {
	case optType == OptUser || (optType == OptMentionable && !n.isRole(v)):
		n.people = append(n.people, v)
	case optType == OptRole || optType == OptMentionable:
		if !n.isRole(v) {
			return badOption(name, "that role is not in this space")
		}
		n.roleIDs = append(n.roleIDs, v)
	case optType == OptRoom:
		n.roomIDs = append(n.roomIDs, v)
		if n.limits == nil {
			n.limits = map[int64][]int{}
		}
		n.limits[v] = roomTypes
	}
	return nil
}

// lookUp is what the bot gets to know of what a use names, or a refusal when the person could
// not have picked it.
func (s *Service) lookUp(ctx context.Context, u *Use, n *named) (map[string]any, error) {
	out := map[string]any{}
	if len(n.people) > 0 {
		if err := s.resolvePeople(ctx, u, n.people, out); err != nil {
			return nil, err
		}
	}
	if len(n.roleIDs) > 0 {
		m := map[string]any{}
		for i := range n.roles {
			if slices.Contains(n.roleIDs, n.roles[i].ID) {
				m[id.Format(n.roles[i].ID)] = spaces.RoleMap(&n.roles[i])
			}
		}
		out["roles"] = m
	}
	if len(n.roomIDs) > 0 {
		m := map[string]any{}
		for _, rid := range n.roomIDs {
			r, err := s.visibleRoom(ctx, u, rid)
			if err != nil {
				return nil, err
			}
			if t := n.limits[rid]; len(t) > 0 && !slices.Contains(t, r.Type) {
				return nil, badOption("", "that kind of room does not fit the option")
			}
			row := map[string]any{"id": id.Format(r.ID), "name": r.Name, "type": r.Type}
			if r.ParentID != nil {
				row["parent_id"] = id.Format(*r.ParentID)
			}
			m[id.Format(rid)] = row
		}
		out["rooms"] = m
	}
	return out, nil
}

func (s *Service) resolvePeople(ctx context.Context, u *Use, people []int64, out map[string]any) error {
	var participants []int64
	if u.Room.SpaceID == nil {
		var err error
		if participants, err = s.rooms.GetParticipants(ctx, u.Room.ID); err != nil {
			return err
		}
	}
	members := map[string]any{}
	for _, uid := range people {
		if u.Room.SpaceID == nil {
			if !slices.Contains(participants, uid) {
				return badOption("", "that person is not here")
			}
			continue
		}
		in, err := s.space.IsMember(ctx, *u.Room.SpaceID, uid)
		if err != nil {
			return err
		}
		if !in {
			return badOption("", "that person is not in this space")
		}
		scope, err := s.scopeIn(ctx, uid, u.Room)
		if err != nil {
			return err
		}
		members[id.Format(uid)] = memberJSON(scope)
	}
	users := map[string]any{}
	for uid, obj := range s.msgs.UserObjects(ctx, people) {
		users[id.Format(uid)] = obj
	}
	out["users"] = users
	if len(members) > 0 {
		out["members"] = members
	}
	return nil
}

func (s *Service) visibleRoom(ctx context.Context, u *Use, roomID int64) (*rooms.Room, error) {
	r, err := s.rooms.GetByID(ctx, roomID)
	if err != nil {
		return nil, err
	}
	bad := badOption("", "that room is not in this space")
	if r == nil || r.SpaceID == nil || u.Room.SpaceID == nil || *r.SpaceID != *u.Room.SpaceID {
		return nil, bad
	}
	perms, err := s.space.EffectiveChannelPermissions(ctx, u.User.ID, *r.SpaceID, roomID)
	if err != nil {
		return nil, err
	}
	if !permissions.Has(perms, permissions.PermViewRoom) {
		return nil, bad
	}
	return r, nil
}

// ---- answers ---------------------------------------------------------------------------------

// Answer kinds, as INTERACTION_RESPONSE names them.
const (
	AnswerDeferred = "deferred" // the bot is working on it
	AnswerMessage  = "message"  // Message, for the person only
	AnswerUpdate   = "update"   // Message replaces the one with its id
	AnswerDelete   = "delete"   // the message MessageID is gone, or the work is over without one
	AnswerChoices  = "choices"
	AnswerDone     = "done"   // the bot answered in the room
	AnswerForm     = "form"   // Form is to be filled in
	AnswerFailed   = "failed" // the bot could not be reached, or what it said was no answer
)

// Answer is what the person who used a command is told.
type Answer struct {
	Kind      string
	Ephemeral bool // a deferred answer will be for them only
	Message   *messages.Message
	MessageID int64
	Choices   []Choice
	// Keep is the parts an update leaves as they are: "plaintext", "embeds", "components".
	Keep []string
	Form *Form
	// Seal comes with a message's components, or a form (seal.go).
	Seal string
}

// AnswerData is the message a bot answers with, or its choices.
type AnswerData struct {
	messages.CreateMessageInput
	Ephemeral bool     `json:"ephemeral"`
	Choices   []Choice `json:"choices"`
	// Of a form, whose inputs are the components.
	CustomID string `json:"custom_id"`
	Title    string `json:"title"`
}

// Callback types, numbered like Discord's.
const (
	CallbackMessage        = 4
	CallbackDeferred       = 5
	CallbackDeferredUpdate = 6 // a press was seen; the message may change later
	CallbackUpdate         = 7 // change the message that was pressed
	CallbackChoices        = 8
	CallbackForm           = 9
)

// Callback is a bot's first answer.
type Callback struct {
	Type int        `json:"type"`
	Data AnswerData `json:"data"`
}

// tell gives an answer to the person, here or through their instance.
func (s *Service) tell(ctx context.Context, i *Interaction, a *Answer) error {
	if i.Peer != "" {
		if s.fed == nil {
			return ErrUnavailable
		}
		return s.fed.RemoteAnswer(ctx, i, a)
	}
	room, err := s.rooms.GetByID(ctx, i.RoomID)
	if err != nil || room == nil {
		return err
	}
	event := map[string]any{"interaction_id": id.Format(i.ID), "room_id": id.Format(i.RoomID), "bot_id": id.Format(i.BotID), "kind": a.Kind}
	if a.Ephemeral {
		event["ephemeral"] = true
	}
	if a.Message != nil {
		m := s.msgs.MessageJSON(ctx, a.Message, nil)
		m["ephemeral"] = true
		if a.Seal != "" {
			m["component_token"] = a.Seal
		}
		event["message"] = m
	}
	if len(a.Keep) > 0 {
		event["keep"] = a.Keep
	}
	if a.Form != nil {
		event["form"] = map[string]any{"custom_id": a.Form.CustomID, "title": a.Form.Title, "components": a.Form.Components, "token": a.Seal}
	}
	if a.MessageID != 0 {
		event["message_id"] = id.Format(a.MessageID)
	}
	if a.Kind == AnswerChoices {
		event["choices"] = append([]Choice{}, a.Choices...)
	}
	return stargate.PublishToUserIn(ctx, s.redis, i.UserID, stargate.InRoom(room.SpaceID, i.RoomID), "INTERACTION_RESPONSE", event, s.region)
}

// AnswerFromPeer is an answer of another instance's bot to a person here. home is the instance
// it came from, which must be the bot's.
func (s *Service) AnswerFromPeer(ctx context.Context, home string, interactionID int64, read func(i *Interaction) (*Answer, error)) error {
	i, err := s.store.GetInteraction(ctx, interactionID)
	if err != nil {
		return err
	}
	if i == nil || i.Peer != "" || i.over() {
		return ErrUnknownInteraction
	}
	bot, err := s.users.GetByID(ctx, i.BotID)
	if err != nil {
		return err
	}
	if bot == nil || !bot.IsRemote() || bot.HomeDomain != home {
		return ErrUnknownInteraction
	}
	a, err := read(i)
	if err != nil {
		return err
	}
	switch a.Kind {
	case AnswerDeferred, AnswerDelete, AnswerDone, AnswerFailed:
	case AnswerMessage, AnswerUpdate:
		if a.Message == nil || a.Message.SenderID != i.BotID || a.Message.RoomID != i.RoomID {
			return ErrInvalidAnswer
		}
		a.Message.SetInteraction(i.metadata())
	case AnswerForm:
		if a.Form == nil || a.Seal == "" || i.Kind == KindForm {
			return ErrInvalidAnswer
		}
		if a.Form.Clean() != nil {
			return ErrInvalidAnswer
		}
	case AnswerChoices:
		for _, c := range a.Choices {
			if _, text := c.Value.(string); cleanChoices(choiceType(text), []Choice{c}, "choices") != nil {
				return ErrInvalidAnswer
			}
		}
	default:
		return ErrInvalidAnswer
	}
	if len(a.Seal) > MaxSeal || (a.Kind == AnswerChoices) != (i.Kind == KindAutocomplete) || len(a.Choices) > MaxChoices {
		return ErrInvalidAnswer
	}
	return s.tell(ctx, i, a)
}

func choiceType(text bool) int {
	if text {
		return OptString
	}
	return OptNumber
}

func (i *Interaction) over() bool { return time.Since(i.CreatedAt) > Lifetime }

// metadata is what an answer is to: the command used, which the message then names, or a press
// (type 0), which it does not.
func (i *Interaction) metadata() *messages.Interaction {
	return &messages.Interaction{ID: i.ID, Type: i.CommandType, Name: i.CommandName, UserID: i.UserID, Ticket: i.Ticket}
}

// own is an interaction the bot may answer. The event can outrun the row to a bot connected in
// another region, so a missing one is looked for again.
func (s *Service) own(ctx context.Context, bot *auth.User, interactionID int64) (*Interaction, error) {
	if !bot.Bot {
		return nil, ErrUnknownInteraction
	}
	for try := 0; ; try++ {
		i, err := s.store.GetInteraction(ctx, interactionID)
		if err != nil {
			return nil, err
		}
		if i != nil && i.BotID == bot.ID && !i.over() {
			return i, nil
		}
		if i != nil || try == 3 {
			return nil, ErrUnknownInteraction
		}
		select {
		case <-ctx.Done():
			return nil, ctx.Err()
		case <-time.After(200 * time.Millisecond):
		}
	}
}

// Respond is a bot's first answer; the message it makes, if it makes one now.
func (s *Service) Respond(ctx context.Context, bot *auth.User, interactionID int64, in *Callback) (map[string]any, error) {
	i, err := s.own(ctx, bot, interactionID)
	if err != nil {
		return nil, err
	}
	out, err := s.respond(ctx, i, in)
	if err == nil && i.Kind == KindCommand {
		s.stats.AddOn(i.CreatedAt, bot.ID, botstats.KindAnswered, i.CommandName)
	}
	return out, err
}

func (s *Service) respond(ctx context.Context, i *Interaction, in *Callback) (map[string]any, error) {
	if (in.Type == CallbackChoices) != (i.Kind == KindAutocomplete) {
		return nil, ErrInvalidAnswer
	}
	switch in.Type {
	case CallbackChoices:
		// Which type the option has was the bot's to know; every choice has the same one.
		text := len(in.Data.Choices) == 0
		if !text {
			_, text = in.Data.Choices[0].Value.(string)
		}
		if err := cleanChoices(choiceType(text), in.Data.Choices, "choices"); err != nil {
			return nil, err
		}
		if err := s.advance(ctx, i, stateOpen, stateAnswered, true); err != nil {
			return nil, err
		}
		return nil, s.tell(ctx, i, &Answer{Kind: AnswerChoices, Choices: in.Data.Choices})
	case CallbackDeferred:
		if err := s.advance(ctx, i, stateOpen, stateDeferred, in.Data.Ephemeral); err != nil {
			return nil, err
		}
		return nil, s.tell(ctx, i, &Answer{Kind: AnswerDeferred, Ephemeral: in.Data.Ephemeral})
	case CallbackMessage:
		return s.first(ctx, i, stateOpen, in.Data.Ephemeral, &in.Data)
	case CallbackDeferredUpdate, CallbackUpdate:
		return s.answerInPlace(ctx, i, in)
	case CallbackForm:
		return nil, s.openForm(ctx, i, &in.Data)
	}
	return nil, ErrInvalidAnswer
}

// answerInPlace answers a press with the message it was on: that becomes the original answer,
// changed now (CallbackUpdate) or later or never (CallbackDeferredUpdate).
func (s *Service) answerInPlace(ctx context.Context, i *Interaction, in *Callback) (map[string]any, error) {
	if i.SourceID == 0 {
		return nil, ErrInvalidAnswer
	}
	if err := s.advance(ctx, i, stateOpen, stateAnswered, i.SourceEphemeral); err != nil {
		return nil, err
	}
	i.MessageID = i.SourceID
	if err := s.store.SetMessage(ctx, i.ID, i.SourceID); err != nil {
		return nil, err
	}
	if in.Type == CallbackDeferredUpdate {
		return nil, s.tell(ctx, i, &Answer{Kind: AnswerDone})
	}
	out, err := s.change(ctx, i, &in.Data)
	if err != nil {
		s.reopen(ctx, i, stateOpen)
		return nil, err
	}
	if !i.SourceEphemeral {
		s.tellDone(ctx, i, i.SourceID)
	}
	return out, nil
}

func (s *Service) openForm(ctx context.Context, i *Interaction, data *AnswerData) error {
	if i.Kind == KindForm {
		return ErrInvalidAnswer // one form does not open another
	}
	f := &Form{CustomID: data.CustomID, Title: data.Title, Components: data.Components.List}
	if err := f.Clean(); err != nil {
		return err
	}
	seal, err := s.seal(ctx, i, &sealed{
		Kind: sealForm, SourceID: i.SourceID, SourceEphemeral: i.SourceEphemeral,
		CommandType: i.CommandType, CommandName: i.CommandName, Form: f,
	}, formSealLife)
	if err != nil {
		return err
	}
	if err := s.advance(ctx, i, stateOpen, stateAnswered, true); err != nil {
		return err
	}
	if err := s.tell(ctx, i, &Answer{Kind: AnswerForm, Form: f, Seal: seal}); err != nil {
		s.reopen(ctx, i, stateOpen)
		return err
	}
	return nil
}

func (s *Service) reopen(ctx context.Context, i *Interaction, state int) {
	if _, err := s.store.Advance(context.WithoutCancel(ctx), i.ID, stateAnswered, state, i.Ephemeral); err != nil {
		logger.Err("commands", err, map[string]any{"interaction": i.ID, "stage": "reopen"})
	}
}

// tellDone says the answer is in the room. Failing is no failure of the answer: the person's
// client only learns of it a little later.
func (s *Service) tellDone(ctx context.Context, i *Interaction, messageID int64) {
	if err := s.tell(ctx, i, &Answer{Kind: AnswerDone, MessageID: messageID}); err != nil {
		logger.Err("commands", err, map[string]any{"interaction": i.ID, "stage": "done"})
	}
}

func (s *Service) advance(ctx context.Context, i *Interaction, from, to int, ephemeral bool) error {
	ok, err := s.store.Advance(ctx, i.ID, from, to, ephemeral)
	if err != nil {
		return err
	}
	if !ok {
		return ErrAlreadyAnswered
	}
	i.State, i.Ephemeral = to, ephemeral
	return nil
}

// first sends the original answer. A refused one leaves the interaction as it was, so the bot
// can say something else.
func (s *Service) first(ctx context.Context, i *Interaction, from int, ephemeral bool, data *AnswerData) (map[string]any, error) {
	if err := s.advance(ctx, i, from, stateAnswered, ephemeral); err != nil {
		return nil, err
	}
	m, err := s.send(ctx, i, ephemeral, data)
	if err != nil {
		s.reopen(ctx, i, from)
		return nil, err
	}
	if err := s.store.SetMessage(ctx, i.ID, m.ID); err != nil {
		return nil, err
	}
	return s.answerJSON(ctx, m, ephemeral), nil
}

func (s *Service) answerJSON(ctx context.Context, m *messages.Message, ephemeral bool) map[string]any {
	out := s.msgs.MessageJSON(ctx, m, nil)
	if err := s.msgs.HideFromBot(ctx, &auth.User{ID: m.SenderID, Bot: true}, m.RoomID, out); err != nil {
		delete(out, "referenced_message") // the rest is the bot's own
	}
	if ephemeral {
		out["ephemeral"] = true
	}
	return out
}

// send posts an answer: in the room as any message of the bot, or to the person alone, kept
// nowhere.
func (s *Service) send(ctx context.Context, i *Interaction, ephemeral bool, data *AnswerData) (*messages.Message, error) {
	in := data.CreateMessageInput
	in.Interaction = i.metadata()
	if !ephemeral {
		if i.SourceID != 0 && !i.SourceEphemeral && in.ReplyToID == nil {
			source := messages.SnowflakeID(i.SourceID)
			in.ReplyToID = &source // says what was pressed, and pings nobody
		}
		m, err := s.msgs.Create(ctx, i.BotID, i.RoomID, &in)
		if err != nil {
			return nil, err
		}
		s.tellDone(ctx, i, m.ID)
		return m, nil
	}
	if len(in.Attachments) > 0 {
		return nil, ErrEphemeralFiles
	}
	m, err := s.msgs.CheckAnswer(ctx, i.BotID, i.RoomID, &in, false)
	if err != nil {
		return nil, err
	}
	seal, err := s.sealMessage(ctx, i, m)
	if err != nil {
		return nil, err
	}
	return m, s.tell(ctx, i, &Answer{Kind: AnswerMessage, Message: m, MessageID: m.ID, Seal: seal})
}

// sealMessage is the seal a private answer's components work by, "" when it has none.
func (s *Service) sealMessage(ctx context.Context, i *Interaction, m *messages.Message) (string, error) {
	list := m.Components()
	if len(list) == 0 {
		return "", nil
	}
	return s.seal(ctx, i, &sealed{Kind: sealMessage, SourceID: m.ID, Components: list}, messageSealLife)
}

// FollowUp is another message about the same interaction. After a deferral the first one is the
// answer that was waited for, seen by whom the deferral said.
func (s *Service) FollowUp(ctx context.Context, bot *auth.User, interactionID int64, data *AnswerData) (map[string]any, error) {
	i, err := s.own(ctx, bot, interactionID)
	if err != nil {
		return nil, err
	}
	switch {
	case i.Kind == KindAutocomplete:
		return nil, ErrInvalidAnswer
	case i.State == stateOpen:
		return nil, ErrNotAnswered
	case i.State == stateDeferred:
		return s.first(ctx, i, stateDeferred, i.Ephemeral, data)
	}
	m, err := s.send(ctx, i, data.Ephemeral, data)
	if err != nil {
		return nil, err
	}
	return s.answerJSON(ctx, m, data.Ephemeral), nil
}

// EditOriginal changes the first answer, or gives the one a deferral promised. After an answer
// in place that is the message that was pressed.
func (s *Service) EditOriginal(ctx context.Context, bot *auth.User, interactionID int64, data *AnswerData) (map[string]any, error) {
	i, err := s.own(ctx, bot, interactionID)
	if err != nil {
		return nil, err
	}
	if i.State == stateDeferred {
		return s.first(ctx, i, stateDeferred, i.Ephemeral, data)
	}
	if i.State != stateAnswered || i.MessageID == 0 {
		return nil, ErrNotAnswered
	}
	return s.change(ctx, i, data)
}

// change edits the answer. What data leaves out stays; one only the person sees is not kept
// here, so their client is told what stays.
func (s *Service) change(ctx context.Context, i *Interaction, data *AnswerData) (map[string]any, error) {
	if !i.Ephemeral {
		m, err := s.msgs.Edit(ctx, i.BotID, i.RoomID, i.MessageID, &messages.EditMessageInput{Plaintext: data.Plaintext, Embeds: data.Embeds, Components: data.Components})
		if err != nil {
			return nil, err
		}
		return s.answerJSON(ctx, m, false), nil
	}
	if len(data.Attachments) > 0 {
		return nil, ErrEphemeralFiles
	}
	in := data.CreateMessageInput
	in.Interaction = i.metadata()
	var keep []string
	if in.Plaintext == "" {
		keep = append(keep, "plaintext")
	}
	if !in.Embeds.Set {
		keep = append(keep, "embeds")
	}
	if !in.Components.Set {
		keep = append(keep, "components")
	}
	if len(keep) == 3 {
		return nil, messages.ErrInvalidInput
	}
	m, err := s.msgs.CheckAnswer(ctx, i.BotID, i.RoomID, &in, true)
	if err != nil {
		return nil, err
	}
	m.ID = i.MessageID
	seal, err := s.sealMessage(ctx, i, m)
	if err != nil {
		return nil, err
	}
	return s.answerJSON(ctx, m, true), s.tell(ctx, i, &Answer{Kind: AnswerUpdate, Message: m, MessageID: m.ID, Keep: keep, Seal: seal})
}

// DeleteOriginal takes the first answer back, or ends a deferral without one.
func (s *Service) DeleteOriginal(ctx context.Context, bot *auth.User, interactionID int64) error {
	i, err := s.own(ctx, bot, interactionID)
	if err != nil {
		return err
	}
	switch {
	case i.State == stateDeferred:
		if err := s.advance(ctx, i, stateDeferred, stateAnswered, i.Ephemeral); err != nil {
			return err
		}
	case i.State != stateAnswered || i.MessageID == 0:
		return ErrNotAnswered
	case !i.Ephemeral:
		return s.msgs.Delete(ctx, i.BotID, i.RoomID, i.MessageID)
	}
	return s.tell(ctx, i, &Answer{Kind: AnswerDelete, MessageID: i.MessageID})
}

// NameLen reports whether a relayed command name is one a command can have, subcommand included.
func NameLen(name string) bool {
	n := utf8.RuneCountInString(name)
	return n >= 1 && n <= 32*3+2
}

type messageCall = func(ctx context.Context, bot *auth.User, interactionID int64, data *AnswerData) (map[string]any, error)

// FullName is the command used, with its subcommand.
func (u *Use) FullName() string { return u.Command.fullName(u.Options) }
