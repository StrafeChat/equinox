package federation

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/gofiber/fiber/v3"

	"github.com/StrafeChat/equinox/internal/id"
	"github.com/StrafeChat/equinox/internal/logger"
	"github.com/StrafeChat/equinox/internal/modules/auth"
	"github.com/StrafeChat/equinox/internal/modules/commands"
	"github.com/StrafeChat/equinox/internal/modules/messages"
	"github.com/StrafeChat/equinox/internal/modules/rooms"
	"github.com/StrafeChat/equinox/internal/modules/spaces"
)

// Commands across instances (internal/modules/commands). Up to three instances take part:
//
//	person's  where whoever uses the command lives: checks the use, passes it on, shows answers
//	bot's     where the bot runs: keeps its commands, checks the use again, answers
//	origin    where the space lives: keeps who may use what there, and stores public answers
//
// The first two talk directly (POST /bots/commands, /interactions, /interactions/reply); the
// space's settings are relayed by the origin (POST /spaces/commands) and changed through the
// commands.set operation. That a public answer says "used by Alice" is the word of Alice's
// instance: it signs a ticket with the use, which the bot's instance hands to the origin with
// the message.

// Commands is what the engine needs of the commands module.
type Commands interface {
	LocalCommands(ctx context.Context, botID int64) ([]commands.Command, error)
	InvokeFromPeer(ctx context.Context, u *commands.Use, roomID, botID int64, commandID, version string) error
	AnswerFromPeer(ctx context.Context, home string, interactionID int64, read func(i *commands.Interaction) (*commands.Answer, error)) error
	SetSettings(ctx context.Context, actorID, spaceID int64, set *spaces.CommandSettings) error
}

func (s *Service) SetCommands(c Commands) { s.commands = c }

// BotCommandsRequest: POST /bots/commands - the commands of a bot of the receiving instance,
// which shares the space, or the PM, with someone of the asking one.
type BotCommandsRequest struct {
	Bot   string    `json:"bot"` // FID
	Space *SpaceRef `json:"space,omitempty"`
	Room  *RoomRef  `json:"room,omitempty"`
}

type BotCommandsReply struct {
	Commands []commands.Wire `json:"commands"`
}

// InteractionRequest: POST /interactions - User, of the requesting instance, uses a command of
// Bot, of the receiving one. In the options accounts are FIDs, roles and rooms the origin's ids.
type InteractionRequest struct {
	ID            string           `json:"id"` // what the requesting instance calls it
	Kind          int              `json:"type"`
	Room          RoomRef          `json:"room"`
	User          string           `json:"user"` // FID
	Bot           string           `json:"bot"`
	CommandID     string           `json:"command_id"`
	Version       string           `json:"version"`
	Options       []commands.Given `json:"options,omitempty"`
	TargetUser    string           `json:"target_user,omitempty"`
	TargetMessage *MessageRef      `json:"target_message,omitempty"`
	Ticket        string           `json:"ticket,omitempty"`
	Press         *PressWire       `json:"press,omitempty"` // instead of a command
}

// PressWire is commands.Press between instances: Values name accounts and rooms as Options do.
// Seal was made by the receiving instance (commands/seal.go) and means nothing to any other.
type PressWire struct {
	Message       *MessageRef       `json:"message,omitempty"`
	Seal          string            `json:"seal,omitempty"`
	CustomID      string            `json:"custom_id,omitempty"`
	ComponentType int               `json:"component_type,omitempty"`
	Values        []string          `json:"values,omitempty"`
	Fields        map[string]string `json:"fields,omitempty"`
}

// InteractionReply: POST /interactions/reply - what the bot has to say to the person.
type InteractionReply struct {
	ID        string            `json:"id"` // as in InteractionRequest
	Kind      string            `json:"kind"`
	Ephemeral bool              `json:"ephemeral,omitempty"`
	Message   *MessageEvent     `json:"message,omitempty"` // for the person only, never stored
	MessageID string            `json:"message_id,omitempty"`
	Choices   []commands.Choice `json:"choices,omitempty"`
	Keep      []string          `json:"keep,omitempty"`
	Form      *commands.Form    `json:"form,omitempty"`
	Seal      string            `json:"seal,omitempty"` // of Message's components, or Form
}

// InteractionWire is the command a message answers.
type InteractionWire struct {
	ID     string `json:"id"`
	Type   int    `json:"type"`
	Name   string `json:"name"`
	User   string `json:"user"` // FID
	Ticket string `json:"ticket,omitempty"`
}

// CommandSettingsWire is a space's settings for one bot, rooms as spaces.RoomTag.
type CommandSettingsWire struct {
	Bot string `json:"bot"` // FID
	spaces.CommandSettings
}

// SpaceCommandsEvent: POST /spaces/commands - the origin reports the settings for one bot.
type SpaceCommandsEvent struct {
	Space    SpaceRef            `json:"space"`
	Settings CommandSettingsWire `json:"settings"`
}

// ---- tickets -----------------------------------------------------------------------------------

const commandTicketPrefix = "strafe-command-ticket-v1"

func commandTicketPayload(room RoomRef, bot, user, name string, kind int, expires int64) []byte {
	return []byte(strings.Join([]string{commandTicketPrefix, room.OriginDomain, room.OriginRoomID, bot, user, strconv.Itoa(kind), name, strconv.FormatInt(expires, 10)}, "\n"))
}

// commandTicket is this instance's word that its user used a command of the bot in the room; kind
// 0, without a name, that they pressed something of it.
func (s *Signer) commandTicket(room RoomRef, bot, user, name string, kind int, now time.Time) string {
	exp := now.Add(commands.Lifetime + time.Minute).Unix()
	return strconv.FormatInt(exp, 10) + "." + s.Sign(commandTicketPayload(room, bot, user, name, kind, exp))
}

func validCommandTicket(ticket, publicKey string, room RoomRef, bot, user, name string, kind int, now time.Time) bool {
	rawExp, sig, ok := strings.Cut(ticket, ".")
	exp, err := strconv.ParseInt(rawExp, 10, 64)
	if !ok || err != nil || now.Unix() > exp {
		return false
	}
	return VerifySignature(publicKey, commandTicketPayload(room, bot, user, name, kind, exp), sig)
}

// ---- asking (commands.Federator) ------------------------------------------------------------------

// Codes of the commands module a peer's refusal is recognized by.
var commandRefusals = []*commands.Error{
	commands.ErrUnknownCommand, commands.ErrNotAllowed, commands.ErrChanged, commands.ErrBotOffline, commands.ErrEncrypted,
	commands.ErrUnknownInteraction, commands.ErrUnknownComponent, commands.ErrFormOver,
}

// commandError turns the bot's instance's refusal into the one a local bot's command would get.
func commandError(err error, peer, path string) error {
	var se *StatusError
	if errors.As(err, &se) && se.Status < http.StatusInternalServerError {
		var body struct {
			Error, Code, Path string
		}
		_ = json.Unmarshal([]byte(se.Body), &body)
		for _, known := range commandRefusals {
			if body.Code == known.Code {
				return known
			}
		}
		switch {
		case body.Code == "invalid_option":
			return &commands.Error{Status: http.StatusBadRequest, Code: body.Code, Message: clampText(body.Error, 200), Path: clampText(body.Path, 100)}
		case body.Code == "" && (se.Status == http.StatusNotFound || se.Status == http.StatusMethodNotAllowed):
			return commands.ErrTooOld
		case se.Status == http.StatusTooManyRequests:
			return &commands.Error{Status: se.Status, Code: "busy", Message: "the instance this bot runs on is busy - try again later"}
		case se.Status == http.StatusForbidden || se.Status == http.StatusNotFound:
			return commands.ErrNotAllowed
		}
	}
	logger.Err("federation", err, map[string]any{"peer": peer, "path": path})
	return commands.ErrUnavailable
}

func (s *Service) RemoteCommands(ctx context.Context, bot *auth.User, at commands.Place) ([]commands.Command, error) {
	if s.botBlocked(ctx, bot) {
		return nil, commands.ErrNotAllowed
	}
	req := BotCommandsRequest{Bot: s.FIDOf(bot)}
	if at.SpaceID != 0 {
		ref := s.spaceRef(ctx, at.SpaceID)
		req.Space = &ref
	} else {
		ref, err := s.roomRef(ctx, at.RoomID)
		if err != nil {
			return nil, err
		}
		req.Room = &ref
	}
	var reply BotCommandsReply
	if _, err := s.client.Do(ctx, bot.HomeDomain, http.MethodPost, "/bots/commands", req, &reply); err != nil {
		return nil, commandError(err, bot.HomeDomain, "/bots/commands")
	}
	if len(reply.Commands) > commands.MaxSlashCommands+2*commands.MaxContextCommands {
		return nil, commands.ErrUnavailable
	}
	out := make([]commands.Command, 0, len(reply.Commands))
	for i := range reply.Commands {
		// One this instance cannot read (from a newer version, say) leaves the others usable.
		if c, err := reply.Commands[i].Command(); err == nil {
			out = append(out, *c)
		}
	}
	return out, nil
}

func (s *Service) RemoteInvoke(ctx context.Context, bot *auth.User, u *commands.Use) error {
	if s.botBlocked(ctx, bot) {
		return commands.ErrNotAllowed
	}
	ref, err := s.roomRef(ctx, u.Room.ID)
	if err != nil {
		return err
	}
	req := InteractionRequest{
		ID: id.Format(u.InteractionID), Kind: u.Kind, Room: ref, User: s.FIDOf(u.User), Bot: s.FIDOf(bot),
	}
	idToWire := func(optType int, raw string) (string, error) {
		n, err := id.Parse(raw)
		if err != nil {
			return "", err
		}
		switch optType {
		case commands.OptRole:
			return raw, nil
		case commands.OptRoom:
			r, err := s.roomRef(ctx, n)
			return r.OriginRoomID, err
		}
		who, err := s.users.GetByID(ctx, n)
		if err != nil {
			return "", err
		}
		if who == nil { // the role half of a mentionable
			return raw, nil
		}
		return s.FIDOf(who), nil
	}
	if u.Press != nil {
		return s.remotePress(ctx, bot, u, &req, idToWire)
	}
	req.CommandID, req.Version = id.Format(u.Command.ID), id.Format(u.Command.Version)
	if req.Options, err = commands.MapIDs(u.Options, idToWire); err != nil {
		return err
	}
	switch u.Command.Type {
	case commands.TypeUser:
		if req.TargetUser, err = s.fidOfLocal(ctx, u.Target); err != nil {
			return err
		}
	case commands.TypeMessage:
		// That they can read it is this instance's to check: only it can ask the origin as them.
		if _, _, err := s.msgSvc.Get(ctx, u.User.ID, u.Room.ID, u.Target); err != nil {
			return err
		}
		req.TargetMessage = s.usedOn(ctx, u, ref, u.Target)
	}
	if u.Kind == commands.KindCommand {
		req.Ticket = s.signer.commandTicket(ref, req.Bot, req.User, u.FullName(), u.Command.Type, time.Now())
	}
	return s.sendInteraction(ctx, bot, &req)
}

func (s *Service) sendInteraction(ctx context.Context, bot *auth.User, req *InteractionRequest) error {
	if _, err := s.client.Do(ctx, bot.HomeDomain, http.MethodPost, "/interactions", req, nil); err != nil {
		return commandError(err, bot.HomeDomain, "/interactions")
	}
	return nil
}

// usedOn names a message of the use's room for the bot's instance.
func (s *Service) usedOn(ctx context.Context, u *commands.Use, room RoomRef, messageID int64) *MessageRef {
	m := s.messageRef(ctx, u.Room.ID, messageID)
	if u.Room.SpaceID != nil && m.OriginDomain == s.fcfg.Domain {
		m.OriginDomain = room.OriginDomain // a message from before this instance was here
	}
	return &m
}

func (s *Service) remotePress(ctx context.Context, bot *auth.User, u *commands.Use, req *InteractionRequest, idToWire func(int, string) (string, error)) error {
	p := u.Press
	w := &PressWire{Seal: p.Seal, CustomID: p.CustomID, ComponentType: p.ComponentType, Fields: p.Fields}
	var err error
	if w.Values, err = mapPicks(p, idToWire); err != nil {
		return commands.ErrUnknownComponent
	}
	if p.MessageID != 0 {
		w.Message = s.usedOn(ctx, u, req.Room, p.MessageID)
	}
	name, kind := "", 0
	if o := u.Opened; o != nil && o.CommandType != 0 {
		name, kind = o.CommandName, o.CommandType
	}
	req.Ticket = s.signer.commandTicket(req.Room, req.Bot, req.User, name, kind, time.Now())
	req.Press = w
	return s.sendInteraction(ctx, bot, req)
}

// mapPicks is a menu's picks with every id replaced by what f makes of it.
func mapPicks(p *commands.Press, f func(optType int, raw string) (string, error)) ([]string, error) {
	kind := commands.OptionType(p.ComponentType)
	if kind == 0 || len(p.Values) == 0 {
		return p.Values, nil
	}
	out := make([]string, len(p.Values))
	for i, v := range p.Values {
		var err error
		if out[i], err = f(kind, v); err != nil {
			return nil, err
		}
	}
	return out, nil
}

func (s *Service) RemoteAnswer(ctx context.Context, i *commands.Interaction, a *commands.Answer) error {
	req := InteractionReply{ID: id.Format(i.PeerID), Kind: a.Kind, Ephemeral: a.Ephemeral, Choices: a.Choices, Keep: a.Keep, Form: a.Form, Seal: a.Seal}
	if a.MessageID != 0 {
		req.MessageID = id.Format(a.MessageID)
	}
	if a.Message != nil {
		ref, err := s.roomRef(ctx, i.RoomID)
		if err != nil {
			return err
		}
		ev := s.messageEvent(ctx, ref, a.Message, nil)
		req.Message = &ev
	}
	if _, err := s.client.Do(ctx, i.Peer, http.MethodPost, "/interactions/reply", req, nil); err != nil {
		return commandError(err, i.Peer, "/interactions/reply")
	}
	return nil
}

func (s *Service) RemoteSetCommandSettings(ctx context.Context, origin string, actorID, spaceID int64, set *spaces.CommandSettings) error {
	user, err := s.users.GetByID(ctx, actorID)
	if err != nil {
		return err
	}
	bot, err := s.fidOfLocal(ctx, set.BotID)
	if err != nil {
		return err
	}
	err = s.manage(ctx, origin, spaceID, user, "commands.set", CommandSettingsWire{Bot: bot, CommandSettings: *set}, nil)
	if isUnknownAction(err) {
		return spaces.ErrOriginLacksOperation
	}
	return err
}

// ---- answering --------------------------------------------------------------------------------------

func commandFail(c fiber.Ctx, err error) error {
	var ce *commands.Error
	if !errors.As(err, &ce) {
		return spaceFail(c, err, nil)
	}
	body := fiber.Map{"error": ce.Message, "code": ce.Code}
	if ce.Path != "" {
		body["path"] = ce.Path
	}
	return c.Status(ce.Status).JSON(body)
}

// ownBot is the bot of this instance an FID names.
func (s *Service) ownBot(ctx context.Context, fid string) (*auth.User, error) {
	botID, domain, err := ParseFID(fid)
	if err != nil || !s.IsLocalServer(domain) || s.commands == nil {
		return nil, commands.ErrUnknownCommand
	}
	bot, err := s.users.GetByID(ctx, botID)
	if err != nil {
		return nil, err
	}
	if bot == nil || !bot.Bot || bot.IsRemote() || bot.IsDeleted() {
		return nil, commands.ErrUnknownCommand
	}
	return bot, nil
}

// BotCommands POST /bots/commands. A bot may be private, so this answers only an instance it is
// in a space or PM with.
func (h *Handler) BotCommands(c fiber.Ctx) error {
	var body BotCommandsRequest
	if json.Unmarshal(c.Body(), &body) != nil {
		return c.Status(http.StatusBadRequest).JSON(fiber.Map{"error": "invalid JSON"})
	}
	ctx, s, requester := c.Context(), h.svc, RequesterDomain(c)
	bot, err := s.ownBot(ctx, body.Bot)
	if err != nil {
		return commandFail(c, err)
	}
	meets, err := h.meets(c, bot, &body, requester)
	if err != nil {
		return commandFail(c, err)
	}
	if !meets {
		return commandFail(c, commands.ErrUnknownCommand)
	}
	list, err := s.commands.LocalCommands(ctx, bot.ID)
	if err != nil {
		return commandFail(c, err)
	}
	out := BotCommandsReply{Commands: make([]commands.Wire, len(list))}
	for i := range list {
		out.Commands[i] = list[i].Wire()
	}
	return c.JSON(out)
}

func (h *Handler) meets(c fiber.Ctx, bot *auth.User, body *BotCommandsRequest, requester string) (bool, error) {
	ctx, s := c.Context(), h.svc
	if body.Room != nil {
		sc, err := h.commandRoom(c, *body.Room)
		if err != nil {
			return false, err
		}
		return s.inRoom(ctx, sc, bot.ID), nil
	}
	if body.Space == nil {
		return false, nil
	}
	oid, err := id.Parse(body.Space.OriginSpaceID)
	if err != nil {
		return false, ErrInvalidFID
	}
	spaceID := oid
	if !s.IsLocalServer(body.Space.OriginDomain) {
		m, err := s.repo.GetSpaceByOrigin(ctx, body.Space.OriginDomain, oid)
		if err != nil || m == nil {
			return false, err
		}
		spaceID = m.SpaceID
	}
	if in, err := s.inSpace(ctx, spaceID, body.Space.OriginDomain, requester); err != nil || !in {
		return false, err
	}
	return s.spaceSvc.IsMember(ctx, spaceID, bot.ID)
}

// inSpace reports whether an instance hosts a space or mirrors it. A mirror goes by what the
// origin told it about the others.
func (s *Service) inSpace(ctx context.Context, spaceID int64, origin, domain string) (bool, error) {
	if domain == origin {
		return true, nil
	}
	return s.repo.IsSpacePeer(ctx, spaceID, domain)
}

// commandRoom is roomFor, but takes a room of a space hosted elsewhere from another mirror of
// it: two mirrors deal with each other here, without the origin between them.
func (h *Handler) commandRoom(c fiber.Ctx, ref RoomRef) (*roomScope, error) {
	s, requester := h.svc, RequesterDomain(c)
	if s.IsLocalServer(ref.OriginDomain) || ref.OriginDomain == requester {
		return h.roomFor(c, ref)
	}
	oid, err := id.Parse(ref.OriginRoomID)
	if err != nil {
		return nil, ErrInvalidFID
	}
	m, err := s.repo.GetRoomByOrigin(c.Context(), ref.OriginDomain, oid)
	if err != nil {
		return nil, err
	}
	if m == nil {
		return nil, rooms.ErrRoomNotFound
	}
	sc, err := s.roomScope(c.Context(), m)
	if err != nil {
		return nil, err
	}
	if sc.spaceID == 0 {
		return nil, ErrPeerNotAllowed // a PM is between two instances, one of which named it
	}
	in, err := s.inSpace(c.Context(), sc.spaceID, ref.OriginDomain, requester)
	if err != nil {
		return nil, err
	}
	if !in {
		return nil, ErrPeerNotAllowed
	}
	return sc, nil
}

// Interaction POST /interactions.
func (h *Handler) Interaction(c fiber.Ctx) error {
	var body InteractionRequest
	if json.Unmarshal(c.Body(), &body) != nil {
		return c.Status(http.StatusBadRequest).JSON(fiber.Map{"error": "invalid JSON"})
	}
	ctx, s, requester := c.Context(), h.svc, RequesterDomain(c)
	peerID, err := id.Parse(body.ID)
	if err != nil || len(body.Ticket) > 200 {
		return c.Status(http.StatusBadRequest).JSON(fiber.Map{"error": "invalid id"})
	}
	bot, err := s.ownBot(ctx, body.Bot)
	if err != nil {
		return commandFail(c, err)
	}
	sc, err := h.commandRoom(c, body.Room)
	if err != nil {
		return commandFail(c, err)
	}
	user, err := h.spaceActor(c, body.User)
	if err != nil {
		return commandFail(c, err)
	}
	u := &commands.Use{Kind: body.Kind, User: user, Peer: requester, PeerID: peerID, Ticket: body.Ticket}
	idFromWire := func(optType int, raw string) (string, error) {
		switch {
		case strings.HasPrefix(raw, "@"):
			uid, err := s.ResolveLocalID(ctx, raw)
			return id.Format(uid), err
		case optType == commands.OptRoom:
			n, err := id.Parse(raw)
			if err != nil {
				return "", err
			}
			if s.IsLocalServer(body.Room.OriginDomain) {
				return raw, nil
			}
			local, err := s.localRoomID(ctx, body.Room.OriginDomain, n, false)
			return id.Format(local), err
		}
		return raw, nil
	}
	if w := body.Press; w != nil {
		p := &commands.Press{Seal: w.Seal, CustomID: w.CustomID, ComponentType: w.ComponentType, Values: w.Values, Fields: w.Fields}
		u.Press = p
		if len(p.Values) > messages.MaxSelectOptions {
			return commandFail(c, commands.ErrUnknownComponent)
		}
		p.Values, err = mapPicks(p, idFromWire)
		if w.Message != nil && err == nil {
			if sc.spaceID != 0 {
				p.MessageID, err = id.Parse(w.Message.OriginMessageID)
			} else {
				p.MessageID = h.localMessageID(c, sc, *w.Message)
			}
		}
	} else {
		u.Options, err = commands.MapIDs(body.Options, idFromWire)
	}
	if err != nil {
		return commandFail(c, &commands.Error{Status: http.StatusBadRequest, Code: "invalid_option", Message: "something the command names is not known where the bot runs"})
	}
	switch {
	case body.TargetUser != "":
		if u.Target, err = s.ResolveLocalID(ctx, body.TargetUser); err != nil {
			return commandFail(c, err)
		}
	case body.TargetMessage != nil:
		if sc.spaceID != 0 {
			u.Target, err = id.Parse(body.TargetMessage.OriginMessageID) // the origin's ids everywhere
		} else if u.Target = h.localMessageID(c, sc, *body.TargetMessage); u.Target == 0 {
			err = messages.ErrMessageNotFound
		}
		if err != nil {
			return commandFail(c, err)
		}
	}
	if err := s.commands.InvokeFromPeer(ctx, u, sc.room.ID, bot.ID, body.CommandID, body.Version); err != nil {
		return commandFail(c, err)
	}
	return c.SendStatus(http.StatusAccepted)
}

// InteractionReply POST /interactions/reply.
func (h *Handler) InteractionReply(c fiber.Ctx) error {
	var body InteractionReply
	if json.Unmarshal(c.Body(), &body) != nil {
		return c.Status(http.StatusBadRequest).JSON(fiber.Map{"error": "invalid JSON"})
	}
	ctx, s, requester := c.Context(), h.svc, RequesterDomain(c)
	iid, err := id.Parse(body.ID)
	if err != nil || s.commands == nil {
		return commandFail(c, commands.ErrUnknownInteraction)
	}
	err = s.commands.AnswerFromPeer(ctx, requester, iid, func(i *commands.Interaction) (*commands.Answer, error) {
		a := &commands.Answer{Kind: body.Kind, Ephemeral: body.Ephemeral, Choices: body.Choices, Keep: body.Keep, Form: body.Form, Seal: body.Seal}
		if body.MessageID != "" {
			if a.MessageID, err = id.Parse(body.MessageID); err != nil {
				return nil, commands.ErrInvalidAnswer
			}
		}
		if body.Message == nil {
			return a, nil
		}
		m, err := s.repo.GetRoomMapping(ctx, i.RoomID)
		if err != nil || m == nil {
			return nil, commands.ErrInvalidAnswer
		}
		sc, err := s.roomScope(ctx, m)
		if err != nil {
			return nil, err
		}
		if a.Message, err = s.readMessage(ctx, requester, sc, *body.Message, true); err != nil {
			return nil, err
		}
		if a.Message.Flags&messages.FlagWithheld != 0 {
			return nil, commands.ErrUnknownInteraction
		}
		a.Message.ID = a.MessageID // the bot's instance names it; it is in no history
		return a, nil
	})
	if err != nil {
		return commandFail(c, err)
	}
	return c.SendStatus(http.StatusNoContent)
}

// ---- who used it, on messages ------------------------------------------------------------------------

func (s *Service) interactionWire(ctx context.Context, in *messages.Interaction) *InteractionWire {
	if in == nil {
		return nil
	}
	fid, err := s.fidOfLocal(ctx, in.UserID)
	if err != nil {
		return nil
	}
	return &InteractionWire{ID: id.Format(in.ID), Type: in.Type, Name: in.Name, User: fid, Ticket: in.Ticket}
}

// interactionFromWire reads what a message answers; whether to believe it is the caller's.
func (s *Service) interactionFromWire(ctx context.Context, w *InteractionWire) *messages.Interaction {
	if w == nil || w.Type < 0 || w.Type > commands.TypeMessage || (w.Type == 0) != (w.Name == "") || (w.Type != 0 && !commands.NameLen(w.Name)) {
		return nil
	}
	iid, err := id.Parse(w.ID)
	if err != nil {
		return nil
	}
	uid, err := s.ResolveLocalID(ctx, w.User)
	if err != nil {
		return nil
	}
	return &messages.Interaction{ID: iid, Type: w.Type, Name: w.Name, UserID: uid}
}

// relayedInteraction is the command a relayed message answers. In a space the origin has checked
// it. In a PM it is between the two in it, one of whom is the bot.
func (s *Service) relayedInteraction(ctx context.Context, from string, sc *roomScope, sender *auth.User, w *InteractionWire) *messages.Interaction {
	if w == nil || sender == nil || !sender.Bot {
		return nil
	}
	in := s.interactionFromWire(ctx, w)
	if in == nil || (sc.spaceID != 0 && from != sc.mapping.OriginDomain) || (sc.spaceID == 0 && !slices.Contains(sc.participants, in.UserID)) {
		return nil
	}
	return in
}

// vouchedInteraction is the command a bot of requester answers in a room hosted here, when the
// person's instance vouches that they used it: by being requester, or by its ticket. A ticket for
// a press alone leaves the command out; without a good one the message answers nothing.
func (s *Service) vouchedInteraction(ctx context.Context, requester string, room RoomRef, bot *auth.User, w *InteractionWire) *messages.Interaction {
	if w == nil || !bot.Bot {
		return nil
	}
	_, home, err := ParseFID(w.User)
	if err != nil {
		return nil
	}
	if home != requester {
		key := s.signer.PublicKeyBase64()
		if !s.IsLocalServer(home) {
			info, err := s.discovery.Lookup(ctx, home, false)
			if err != nil {
				return nil
			}
			key = info.PublicKey
		}
		valid := func(name string, kind int) bool {
			return validCommandTicket(w.Ticket, key, room, s.FIDOf(bot), w.User, name, kind, time.Now())
		}
		if !valid(w.Name, w.Type) && valid("", 0) {
			press := *w
			press.Name, press.Type = "", 0
			w = &press
		} else if !valid(w.Name, w.Type) {
			logger.Warn("federation", "%s sent an answer to a command its user's instance did not vouch for", requester)
			return nil
		}
	}
	return s.interactionFromWire(ctx, w)
}

// ---- a space's settings --------------------------------------------------------------------------------

func (s *Service) commandSettingsWire(ctx context.Context, set *spaces.CommandSettings) (CommandSettingsWire, error) {
	fid, err := s.fidOfLocal(ctx, set.BotID)
	return CommandSettingsWire{Bot: fid, CommandSettings: *set}, err
}

func (s *Service) AfterCommandSettingsChanged(ctx context.Context, spaceID int64, set *spaces.CommandSettings) {
	peers := s.spacePeers(ctx, spaceID)
	if len(peers) == 0 {
		return
	}
	w, err := s.commandSettingsWire(ctx, set)
	if err != nil {
		logger.Err("federation", err, map[string]any{"space_id": spaceID, "stage": "command settings"})
		return
	}
	s.fanOut(ctx, peers, http.MethodPost, "/spaces/commands", SpaceCommandsEvent{Space: s.spaceRef(ctx, spaceID), Settings: w})
}

// snapshotCommands is the settings for every bot that has any, nil when they could not be read.
func (s *Service) snapshotCommands(ctx context.Context, spaceID int64) *[]CommandSettingsWire {
	list, err := s.spaceSvc.AllCommandSettings(ctx, spaceID)
	if err != nil {
		logger.Err("federation", err, map[string]any{"space_id": spaceID, "stage": "snapshot command settings"})
		return nil
	}
	out := make([]CommandSettingsWire, 0, len(list))
	for i := range list {
		if w, err := s.commandSettingsWire(ctx, &list[i]); err == nil {
			out = append(out, w)
		}
	}
	return &out
}

func (s *Service) applyCommandSettings(ctx context.Context, spaceID int64, w CommandSettingsWire) (int64, error) {
	botID, err := s.ResolveLocalID(ctx, w.Bot)
	if err != nil {
		return 0, err
	}
	set := w.CommandSettings
	set.BotID = botID
	return botID, s.spaceSvc.ApplyMirrorCommandSettings(ctx, spaceID, &set)
}

// applySnapshotCommands makes a mirror's settings the snapshot's: a bot it does not name has
// none. An origin from before commands says nothing, and nothing changes.
func (s *Service) applySnapshotCommands(ctx context.Context, origin string, spaceID int64, list *[]CommandSettingsWire) {
	if list == nil {
		return
	}
	report := func(err error) {
		if err != nil {
			logger.Err("federation", err, map[string]any{"peer": origin, "space_id": spaceID, "stage": "apply command settings"})
		}
	}
	named := map[int64]bool{}
	for _, w := range *list {
		botID, err := s.applyCommandSettings(ctx, spaceID, w)
		report(err)
		named[botID] = true
	}
	have, err := s.spaceSvc.AllCommandSettings(ctx, spaceID)
	report(err)
	for i := range have {
		if !named[have[i].BotID] {
			report(s.spaceSvc.ApplyMirrorCommandSettings(ctx, spaceID, &spaces.CommandSettings{BotID: have[i].BotID}))
		}
	}
}

func (s *Service) runSetCommands(ctx context.Context, actor *auth.User, spaceID int64, params json.RawMessage) error {
	var p CommandSettingsWire
	if err := decodeParams(params, &p); err != nil {
		return err
	}
	if s.commands == nil {
		return errUnknownAction
	}
	botID, err := s.ResolveLocalID(ctx, p.Bot)
	if err != nil {
		return errBadParams
	}
	set := p.CommandSettings
	set.BotID = botID
	err = s.commands.SetSettings(ctx, actor.ID, spaceID, &set)
	var ce *commands.Error
	if errors.As(err, &ce) {
		return &spaces.OriginError{Status: ce.Status, Message: ce.Message}
	}
	return err
}

// SpaceCommands POST /spaces/commands.
func (h *Handler) SpaceCommands(c fiber.Ctx) error {
	var body SpaceCommandsEvent
	if json.Unmarshal(c.Body(), &body) != nil {
		return c.Status(http.StatusBadRequest).JSON(fiber.Map{"error": "invalid JSON"})
	}
	m, err := h.mirrorFor(c, body.Space)
	if err != nil {
		return spaceFail(c, err, nil)
	}
	_, err = h.svc.applyCommandSettings(c.Context(), m.SpaceID, body.Settings)
	return h.applied(c, m, err)
}
