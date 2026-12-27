package commands

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"reflect"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/redis/go-redis/v9"

	"github.com/StrafeChat/equinox/internal/id"
	"github.com/StrafeChat/equinox/internal/logger"
	"github.com/StrafeChat/equinox/internal/modules/applications"
	"github.com/StrafeChat/equinox/internal/modules/auth"
	"github.com/StrafeChat/equinox/internal/modules/botstats"
	"github.com/StrafeChat/equinox/internal/modules/endpoints"
	"github.com/StrafeChat/equinox/internal/modules/messages"
	"github.com/StrafeChat/equinox/internal/modules/permissions"
	"github.com/StrafeChat/equinox/internal/modules/rooms"
	"github.com/StrafeChat/equinox/internal/modules/spaces"
	"github.com/StrafeChat/equinox/internal/safego"
)

// Messages is what this module needs of the messages service.
type Messages interface {
	CheckCommandRoom(ctx context.Context, userID, roomID int64, press bool) (*rooms.Room, []int64, error)
	CheckAnswer(ctx context.Context, botID, roomID int64, in *messages.CreateMessageInput, partial bool) (*messages.Message, error)
	Create(ctx context.Context, userID, roomID int64, in *messages.CreateMessageInput) (*messages.Message, error)
	Get(ctx context.Context, userID, roomID, msgID int64) (*messages.Message, []messages.ReactionSummary, error)
	Edit(ctx context.Context, userID, roomID, msgID int64, in *messages.EditMessageInput) (*messages.Message, error)
	Delete(ctx context.Context, userID, roomID, msgID int64) error
	MessageJSON(ctx context.Context, m *messages.Message, reactions []messages.ReactionSummary) map[string]interface{}
	UserObjects(ctx context.Context, ids []int64) map[int64]map[string]interface{}
	HideFromBot(ctx context.Context, reader *auth.User, roomID int64, rows ...map[string]interface{}) error
}

// Spaces is what this module needs of the spaces service.
type Spaces interface {
	SpaceBots(ctx context.Context, spaceID int64) ([]int64, error)
	IsMember(ctx context.Context, spaceID, userID int64) (bool, error)
	SpaceRoles(ctx context.Context, spaceID int64) ([]spaces.SpaceRole, error)
	EffectiveChannelPermissions(ctx context.Context, userID, spaceID, roomID int64) (int64, error)
	CommandScopeOf(ctx context.Context, userID, spaceID int64, room *rooms.Room) (*spaces.CommandScope, error)
	CommandSettings(ctx context.Context, spaceID, botID int64) (*spaces.CommandSettings, error)
	CanManageCommands(ctx context.Context, actorID, spaceID int64) (int64, error)
	RemoteSpaceFor(ctx context.Context, actorID, spaceID int64) (string, error)
	SaveCommandSettings(ctx context.Context, actorID, spaceID int64, set *spaces.CommandSettings) error
	RoomTags(ctx context.Context, spaceID int64, roomIDs []int64) map[int64]string
	VisibleSpaceRooms(ctx context.Context, userID, spaceID int64) ([]*rooms.Room, *spaces.Snapshot, error)
}

// Place is where a bot is met: a space, or a PM.
type Place struct{ SpaceID, RoomID int64 }

// Federator asks other instances. Every id is this instance's.
type Federator interface {
	// RemoteCommands is the commands of another instance's bot, which it tells an instance
	// the bot has a space or PM with.
	RemoteCommands(ctx context.Context, bot *auth.User, at Place) ([]Command, error)
	// RemoteInvoke hands a use of a command to the bot's instance.
	RemoteInvoke(ctx context.Context, bot *auth.User, u *Use) error
	// RemoteAnswer hands what a bot answered to the instance of the person it is for.
	RemoteAnswer(ctx context.Context, i *Interaction, a *Answer) error
	RemoteSetCommandSettings(ctx context.Context, origin string, actorID, spaceID int64, set *spaces.CommandSettings) error
}

type Service struct {
	store Store
	apps  *applications.Service
	users auth.UserRepository
	rooms rooms.Repository
	msgs  Messages
	space Spaces
	fed   Federator // nil without federation
	stats *botstats.Recorder
	// endpoints is nil where every bot is reached on the gateway.
	endpoints *endpoints.Service
	// origin is the instance a space lives on, "" for this one.
	origin func(ctx context.Context, spaceID int64) string

	redis  *redis.Client
	prefix string
	region string

	keyMu sync.Mutex
	key   []byte // sealKey
}

func NewService(store Store, apps *applications.Service, users auth.UserRepository, roomRepo rooms.Repository, msgs Messages, space Spaces, rdb *redis.Client, cachePrefix, region string) *Service {
	return &Service{store: store, apps: apps, users: users, rooms: roomRepo, msgs: msgs, space: space, redis: rdb, prefix: cachePrefix, region: region}
}

func (s *Service) SetFederator(f Federator) { s.fed = f }

// SetStats counts the uses of this instance's bots for their owners.
func (s *Service) SetStats(r *botstats.Recorder, origin func(ctx context.Context, spaceID int64) string) {
	s.stats, s.origin = r, origin
}

// ---- declaring -------------------------------------------------------------------------------

// ownApp is the application whose commands the caller may change: a bot its own, a person one
// they own. The oldest bots have a user id of their own; one of those may name its application by
// either id, so callers go on with the id of the application returned.
func (s *Service) ownApp(ctx context.Context, caller *auth.User, appID int64) (*applications.Application, error) {
	if caller.Bot {
		app, err := s.apps.AppForBot(ctx, caller.ID)
		if err != nil {
			return nil, err
		}
		if app == nil || (appID != app.ID && appID != caller.ID) {
			return nil, refusal(http.StatusForbidden, "not_yours", "a bot may only change its own commands")
		}
		return app, nil
	}
	app, err := s.apps.Get(ctx, caller.ID, appID)
	if errors.Is(err, applications.ErrNotFound) || errors.Is(err, applications.ErrNotOwner) {
		return nil, refusal(http.StatusNotFound, "unknown_application", "that application does not exist, or it is not yours")
	}
	return app, err
}

func sortCommands(list []Command) {
	slices.SortFunc(list, func(a, b Command) int {
		if a.Type != b.Type {
			return a.Type - b.Type
		}
		return strings.Compare(a.Name, b.Name)
	})
}

// Commands is an application's commands, for the application.
func (s *Service) Commands(ctx context.Context, caller *auth.User, appID int64) ([]Command, error) {
	app, err := s.ownApp(ctx, caller, appID)
	if err != nil {
		return nil, err
	}
	list, err := s.store.ListCommands(ctx, app.ID)
	sortCommands(list)
	return list, err
}

type commandKey struct {
	kind int
	name string
}

func checkCounts(byKey map[commandKey]bool) error {
	n := map[int]int{}
	for k := range byKey {
		n[k.kind]++
	}
	if n[TypeSlash] > MaxSlashCommands || n[TypeUser] > MaxContextCommands || n[TypeMessage] > MaxContextCommands {
		return &Error{Status: http.StatusBadRequest, Code: "too_many_commands", Message: "at most 100 slash commands, 5 commands for people and 5 for messages"}
	}
	return nil
}

// Declare adds commands, replacing those with the same type and name. With all set the list is
// everything the application has: what is not in it goes. A command that did not change keeps
// its version.
func (s *Service) Declare(ctx context.Context, caller *auth.User, appID int64, list []Input, all bool) ([]Command, error) {
	app, err := s.ownApp(ctx, caller, appID)
	if err != nil {
		return nil, err
	}
	keys := map[commandKey]bool{}
	for i := range list {
		if err := list[i].clean(); err != nil {
			return nil, err
		}
		k := commandKey{list[i].Type, list[i].Name}
		if keys[k] {
			return nil, invalid("name", "two commands have the name "+k.name)
		}
		keys[k] = true
	}
	have, err := s.store.ListCommands(ctx, app.ID)
	if err != nil {
		return nil, err
	}
	old := map[commandKey]*Command{}
	for i := range have {
		k := commandKey{have[i].Type, have[i].Name}
		old[k] = &have[i]
		if !all {
			keys[k] = true
		}
	}
	if err := checkCounts(keys); err != nil {
		return nil, err
	}
	now := time.Now().UTC().Truncate(time.Millisecond)
	out := make([]Command, 0, len(list))
	for i := range list {
		in := &list[i]
		k := commandKey{in.Type, in.Name}
		c := Command{ID: id.Next(), ApplicationID: app.ID, Type: in.Type, Name: in.Name, Definition: in.Definition, CreatedAt: now, UpdatedAt: now}
		c.Version = c.ID
		if was := old[k]; was != nil {
			delete(old, k)
			if sameDefinition(&was.Definition, &c.Definition) {
				out = append(out, *was)
				continue
			}
			c.ID, c.CreatedAt = was.ID, was.CreatedAt
		}
		if err := s.store.PutCommand(ctx, &c); err != nil {
			return nil, err
		}
		out = append(out, c)
	}
	if all {
		for _, gone := range old {
			if err := s.store.DeleteCommand(ctx, app.ID, gone.ID); err != nil {
				return nil, err
			}
		}
	}
	sortCommands(out)
	return out, nil
}

// sameDefinition compares the stored forms: a value read back from JSON has other Go types.
func sameDefinition(a, b *Definition) bool {
	var x, y any
	ra, _ := json.Marshal(a)
	rb, _ := json.Marshal(b)
	return json.Unmarshal(ra, &x) == nil && json.Unmarshal(rb, &y) == nil && reflect.DeepEqual(x, y)
}

// Remove deletes one command.
func (s *Service) Remove(ctx context.Context, caller *auth.User, appID, commandID int64) error {
	app, err := s.ownApp(ctx, caller, appID)
	if err != nil {
		return err
	}
	list, err := s.store.ListCommands(ctx, app.ID)
	if err != nil {
		return err
	}
	if !slices.ContainsFunc(list, func(c Command) bool { return c.ID == commandID }) {
		return ErrUnknownCommand
	}
	return s.store.DeleteCommand(ctx, app.ID, commandID)
}

// ---- finding ---------------------------------------------------------------------------------

const (
	remoteCommandsTTL  = 5 * time.Minute
	remoteFailureTTL   = 30 * time.Second
	remoteCommandsWait = 4 * time.Second
)

// LocalCommands is the commands of a bot of this instance.
func (s *Service) LocalCommands(ctx context.Context, botID int64) ([]Command, error) {
	app, err := s.apps.AppForBot(ctx, botID)
	if err != nil || app == nil {
		return nil, err
	}
	return s.store.ListCommands(ctx, app.ID)
}

func (s *Service) remoteKey(botID int64) string {
	prefix := s.prefix
	if prefix != "" && !strings.HasSuffix(prefix, ":") {
		prefix += ":"
	}
	return prefix + "commands:remote:v1:" + id.Format(botID)
}

// commandsOf is a bot's commands wherever it runs. Another instance's are kept for a few
// minutes (fresh asks again), and a use made with an older copy is refused there.
func (s *Service) commandsOf(ctx context.Context, bot *auth.User, at Place, fresh bool) ([]Command, error) {
	if !bot.IsRemote() {
		return s.LocalCommands(ctx, bot.ID)
	}
	if s.fed == nil {
		return nil, ErrUnavailable
	}
	key := s.remoteKey(bot.ID)
	if !fresh && s.redis != nil {
		if raw, err := s.redis.Get(ctx, key).Bytes(); err == nil {
			if len(raw) == 0 {
				return nil, ErrUnavailable // it failed a moment ago
			}
			var list []Command
			if json.Unmarshal(raw, &list) == nil {
				return list, nil
			}
		}
	}
	ask, cancel := context.WithTimeout(ctx, remoteCommandsWait)
	defer cancel()
	list, err := s.fed.RemoteCommands(ask, bot, at)
	raw, ttl := []byte{}, remoteFailureTTL
	if err == nil {
		if raw, err = json.Marshal(list); err != nil {
			return nil, err
		}
		ttl = remoteCommandsTTL
	}
	// A home that has not heard yet that its bot was added answers at once, and is asked again:
	// what is remembered is one that does not answer.
	if s.redis != nil && ctx.Err() == nil && !errors.Is(err, ErrUnknownCommand) {
		if serr := s.redis.Set(ctx, key, raw, ttl).Err(); serr != nil {
			logger.Warn("commands", "could not keep the commands of bot %d: %v", bot.ID, serr)
		}
	}
	return list, err
}

func (s *Service) forgetRemote(ctx context.Context, botID int64) {
	if s.redis != nil {
		s.redis.Del(ctx, s.remoteKey(botID))
	}
}

// botsAt is the bots a room's members can meet there, before anyone's permissions.
func (s *Service) botsAt(ctx context.Context, userID int64, room *rooms.Room, participants []int64) ([]*auth.User, error) {
	ids := participants
	if room.SpaceID != nil {
		var err error
		if ids, err = s.space.SpaceBots(ctx, *room.SpaceID); err != nil {
			return nil, err
		}
	} else if room.Type != rooms.TypePM {
		return nil, nil
	}
	users, err := s.users.GetByIDs(ctx, ids)
	if err != nil {
		return nil, err
	}
	out := make([]*auth.User, 0, len(users))
	for _, u := range users {
		if u != nil && u.ID != userID && u.Bot && !u.System && !u.IsDeleted() {
			out = append(out, u)
		}
	}
	return out, nil
}

func placeOf(room *rooms.Room) Place {
	if room.SpaceID != nil {
		return Place{SpaceID: *room.SpaceID}
	}
	return Place{RoomID: room.ID}
}

// botSees: the bot is in the space and can view the room.
func (s *Service) botSees(ctx context.Context, botID int64, room *rooms.Room) bool {
	if room.SpaceID == nil {
		return true
	}
	perms, err := s.space.EffectiveChannelPermissions(ctx, botID, *room.SpaceID, room.ID)
	return err == nil && permissions.Has(perms, permissions.PermViewRoom)
}

// usable is the rule for who may use a command: the space's settings for the whole bot and for
// the command, then the command's default permissions unless the space chose roles for it.
// scope and set are nil in a PM.
func usable(c *Command, set *spaces.CommandSettings, scope *spaces.CommandScope) bool {
	if scope == nil {
		return c.worksInPMs()
	}
	rule := set.Commands[id.Format(c.ID)]
	if !set.All.Allows(scope.Roles, scope.RoomTag, scope.Parent, scope.Admin) || !rule.Allows(scope.Roles, scope.RoomTag, scope.Parent, scope.Admin) {
		return false
	}
	if scope.Admin || len(rule.Roles) > 0 {
		return true
	}
	bits, some := c.needs()
	return !some || (bits != 0 && scope.Perms&bits == bits)
}

func (s *Service) scopeIn(ctx context.Context, userID int64, room *rooms.Room) (*spaces.CommandScope, error) {
	if room.SpaceID == nil {
		return nil, nil
	}
	return s.space.CommandScopeOf(ctx, userID, *room.SpaceID, room)
}

func (s *Service) settingsIn(ctx context.Context, room *rooms.Room, botID int64) (*spaces.CommandSettings, error) {
	if room.SpaceID == nil {
		return nil, nil
	}
	return s.space.CommandSettings(ctx, *room.SpaceID, botID)
}

// BotCommands is one bot and those of its commands someone may use.
type BotCommands struct {
	Bot      *auth.User
	Commands []Command
}

// fits: a bot reads no message of an end-to-end encrypted room, so none is handed to it either.
func (c *Command) fits(room *rooms.Room) bool {
	return c.Type != TypeMessage || !messages.Encrypted(room)
}

// room is where a person wants to use a command, or what a bot's message offers (press).
func (s *Service) room(ctx context.Context, userID, roomID int64, press bool) (*rooms.Room, []int64, error) {
	room, participants, err := s.msgs.CheckCommandRoom(ctx, userID, roomID, press)
	if errors.Is(err, messages.ErrEncryptionChanged) {
		err = ErrEncrypted
	}
	return room, participants, err
}

// Usable is every command the person may use in the room now.
func (s *Service) Usable(ctx context.Context, user *auth.User, roomID int64) ([]BotCommands, error) {
	if user.Bot {
		return nil, ErrBots
	}
	room, participants, err := s.room(ctx, user.ID, roomID, false)
	if err != nil {
		return nil, err
	}
	scope, err := s.scopeIn(ctx, user.ID, room)
	if err != nil {
		return nil, err
	}
	bots, err := s.botsAt(ctx, user.ID, room, participants)
	if err != nil {
		return nil, err
	}
	found := make([]BotCommands, len(bots))
	var wg sync.WaitGroup
	slots := make(chan struct{}, 8)
	for i, bot := range bots {
		wg.Add(1)
		slots <- struct{}{}
		go safego.Run("commands", func() {
			defer wg.Done()
			defer func() { <-slots }()
			if !s.botSees(ctx, bot.ID, room) {
				return
			}
			set, err := s.settingsIn(ctx, room, bot.ID)
			if err != nil {
				logger.Err("commands", err, map[string]any{"bot": bot.ID, "stage": "settings"})
				return
			}
			list, err := s.commandsOf(ctx, bot, placeOf(room), false)
			if err != nil {
				return // unreachable: its commands come back with it
			}
			list = slices.DeleteFunc(list, func(c Command) bool { return !c.fits(room) || !usable(&c, set, scope) })
			sortCommands(list)
			found[i] = BotCommands{Bot: bot, Commands: list}
		})
	}
	wg.Wait()
	return slices.DeleteFunc(found, func(b BotCommands) bool { return len(b.Commands) == 0 }), nil
}

// ---- a space's settings ------------------------------------------------------------------------

// Managed is a bot's commands and a space's settings for them, for whoever sets those.
func (s *Service) Managed(ctx context.Context, actor *auth.User, spaceID, botID int64) ([]Command, *spaces.CommandSettings, error) {
	if _, err := s.space.CanManageCommands(ctx, actor.ID, spaceID); err != nil {
		return nil, nil, err
	}
	bot, err := s.spaceBot(ctx, spaceID, botID)
	if err != nil {
		return nil, nil, err
	}
	list, err := s.commandsOf(ctx, bot, Place{SpaceID: spaceID}, false)
	if err != nil {
		return nil, nil, err
	}
	sortCommands(list)
	set, err := s.space.CommandSettings(ctx, spaceID, botID)
	return list, set, err
}

func (s *Service) spaceBot(ctx context.Context, spaceID, botID int64) (*auth.User, error) {
	bot, err := s.users.GetByID(ctx, botID)
	if err != nil {
		return nil, err
	}
	in, err := s.space.IsMember(ctx, spaceID, botID)
	if err != nil {
		return nil, err
	}
	if bot == nil || !bot.Bot || !in {
		return nil, refusal(http.StatusNotFound, "unknown_bot", "that bot is not in this space")
	}
	return bot, nil
}

// SetSettings changes who may use a bot's commands in a space, at the space's origin. Choosing
// roles for a command replaces the permissions its developer asked for, so it takes someone who
// holds those: with Manage Space alone nobody can give themselves a bot's ban command.
func (s *Service) SetSettings(ctx context.Context, actorID, spaceID int64, set *spaces.CommandSettings) error {
	if err := set.Clean(); err != nil {
		return err
	}
	origin, err := s.space.RemoteSpaceFor(ctx, actorID, spaceID)
	if err != nil {
		return err
	}
	if origin != "" {
		if s.fed == nil {
			return ErrUnavailable
		}
		return s.fed.RemoteSetCommandSettings(ctx, origin, actorID, spaceID, set)
	}
	base, err := s.space.CanManageCommands(ctx, actorID, spaceID)
	if err != nil {
		return err
	}
	bot, err := s.spaceBot(ctx, spaceID, set.BotID)
	if err != nil {
		return err
	}
	if base != permissions.AllSpace {
		old, err := s.space.CommandSettings(ctx, spaceID, set.BotID)
		if err != nil {
			return err
		}
		var list []Command
		for key, rule := range set.Commands {
			if len(rule.Roles) == 0 || slices.Equal(slices.Sorted(slices.Values(rule.Roles)), slices.Sorted(slices.Values(old.Commands[key].Roles))) {
				continue
			}
			if list == nil {
				if list, err = s.commandsOf(ctx, bot, Place{SpaceID: spaceID}, true); err != nil {
					return err
				}
			}
			i := slices.IndexFunc(list, func(c Command) bool { return id.Format(c.ID) == key })
			if i < 0 {
				return ErrUnknownCommand
			}
			if bits, some := list[i].needs(); some && (bits == 0 || base&bits != bits) {
				return refusal(http.StatusForbidden, "command_needs_more", "you can only choose who uses a command whose permissions you hold yourself")
			}
		}
	}
	return s.space.SaveCommandSettings(ctx, actorID, spaceID, set)
}
