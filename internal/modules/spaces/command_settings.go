package spaces

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"maps"
	"slices"
	"sync"
	"time"

	"github.com/gocql/gocql"

	"github.com/StrafeChat/equinox/internal/id"
	"github.com/StrafeChat/equinox/internal/logger"
	"github.com/StrafeChat/equinox/internal/modules/permissions"
	"github.com/StrafeChat/equinox/internal/modules/rooms"
)

// Who may use a bot's commands in a space, and where (issue #70). The space's origin decides
// and relays the settings to its mirrors, which judge their own members by the copy. They hold
// each room as a RoomTag: a mirror needs to know that a room of its own is on the list, not
// that a room it was never told about exists.

// Room modes of a CommandRule; "" is every room.
const (
	CommandRoomsExcept = "except"
	CommandRoomsOnly   = "only"
)

const (
	maxCommandRuleRoles = 100
	maxCommandRuleRooms = 200
	maxCommandRules     = 200
)

var ErrInvalidCommandRule = errors.New("invalid command settings")

// CommandRule limits the whole bot or one of its commands.
type CommandRule struct {
	Disabled bool `json:"disabled,omitempty"`
	// Roles: holding one of them is required, when there are any.
	Roles    []string `json:"roles,omitempty"`
	RoomMode string   `json:"room_mode,omitempty"`
	Rooms    []string `json:"rooms,omitempty"` // RoomTag
}

func (r *CommandRule) empty() bool {
	return !r.Disabled && len(r.Roles) == 0 && r.RoomMode == ""
}

func (r *CommandRule) valid() bool {
	if len(r.Roles) > maxCommandRuleRoles || len(r.Rooms) > maxCommandRuleRooms {
		return false
	}
	return r.RoomMode == CommandRoomsExcept || r.RoomMode == CommandRoomsOnly || (r.RoomMode == "" && len(r.Rooms) == 0)
}

// Allows says whether the rule lets someone with these roles use the command in a room;
// parentTag is a thread's room. bypass is for administrators, whom only Disabled stops.
func (r *CommandRule) Allows(roleIDs []int64, roomTag, parentTag string, bypass bool) bool {
	if r.Disabled {
		return false
	}
	if bypass {
		return true
	}
	if r.RoomMode != "" {
		listed := slices.Contains(r.Rooms, roomTag) || (parentTag != "" && slices.Contains(r.Rooms, parentTag))
		if listed != (r.RoomMode == CommandRoomsOnly) {
			return false
		}
	}
	return len(r.Roles) == 0 || slices.ContainsFunc(roleIDs, func(rid int64) bool { return slices.Contains(r.Roles, id.Format(rid)) })
}

// CommandSettings is a space's settings for one bot. Both the rule for all of it and the
// command's own must allow a use.
type CommandSettings struct {
	BotID    int64                  `json:"-"`
	All      CommandRule            `json:"all"`
	Commands map[string]CommandRule `json:"commands,omitempty"` // by command id
}

// Clean drops rules that limit nothing, or says the settings are not valid.
func (c *CommandSettings) Clean() error {
	if !c.All.valid() || len(c.Commands) > maxCommandRules {
		return ErrInvalidCommandRule
	}
	for key, r := range c.Commands {
		if _, err := id.Parse(key); err != nil || !r.valid() {
			return ErrInvalidCommandRule
		}
		if r.empty() {
			delete(c.Commands, key)
		}
	}
	return nil
}

func (c *CommandSettings) empty() bool { return c.All.empty() && len(c.Commands) == 0 }

// RoomTag stands for a room in command settings; the id is the one the space's origin uses.
func RoomTag(originRoomID string) string {
	sum := sha256.Sum256([]byte("strafe-command-room\n" + originRoomID))
	return hex.EncodeToString(sum[:12])
}

// RoomTags is the tag of each room of a space, by the id it has here.
func (s *Service) RoomTags(ctx context.Context, spaceID int64, roomIDs []int64) map[int64]string {
	out := make(map[int64]string, len(roomIDs))
	if s.mirrorOrigin(ctx, spaceID) == "" {
		for _, rid := range roomIDs {
			out[rid] = RoomTag(id.Format(rid))
		}
		return out
	}
	for rid, f := range s.fedInfo.RoomFederations(ctx, roomIDs) {
		if f != nil {
			out[rid] = RoomTag(f.OriginID)
		}
	}
	return out
}

// CommandStore keeps the settings. Putting empty ones deletes them.
type CommandStore interface {
	GetCommandSettings(ctx context.Context, spaceID, botID int64) (*CommandSettings, error)
	ListCommandSettings(ctx context.Context, spaceID int64) ([]CommandSettings, error)
	PutCommandSettings(ctx context.Context, spaceID int64, set *CommandSettings) error
	DeleteSpaceCommandSettings(ctx context.Context, spaceID int64) error
}

func decodeCommandSettings(botID int64, raw string) (*CommandSettings, error) {
	set := &CommandSettings{BotID: botID}
	if raw == "" {
		return set, nil
	}
	return set, json.Unmarshal([]byte(raw), set)
}

func (r *repo) GetCommandSettings(ctx context.Context, spaceID, botID int64) (*CommandSettings, error) {
	var raw string
	err := r.cql(ctx, "SELECT settings FROM space_command_settings WHERE space_id = ? AND bot_id = ?", spaceID, botID).Scan(&raw)
	if err != nil && !errors.Is(err, gocql.ErrNotFound) {
		return nil, err
	}
	return decodeCommandSettings(botID, raw)
}

func (r *repo) ListCommandSettings(ctx context.Context, spaceID int64) ([]CommandSettings, error) {
	iter := r.cql(ctx, "SELECT bot_id, settings FROM space_command_settings WHERE space_id = ?", spaceID).Iter()
	var out []CommandSettings
	var botID int64
	var raw string
	var bad error
	for iter.Scan(&botID, &raw) {
		set, err := decodeCommandSettings(botID, raw)
		if err != nil {
			bad = err
			continue
		}
		out = append(out, *set)
	}
	return out, errors.Join(iter.Close(), bad)
}

func (r *repo) PutCommandSettings(ctx context.Context, spaceID int64, set *CommandSettings) error {
	if set.empty() {
		return r.cql(ctx, "DELETE FROM space_command_settings WHERE space_id = ? AND bot_id = ?", spaceID, set.BotID).Exec()
	}
	raw, err := json.Marshal(set)
	if err != nil {
		return err
	}
	return r.cql(ctx, "INSERT INTO space_command_settings (space_id, bot_id, settings) VALUES (?, ?, ?)", spaceID, set.BotID, string(raw)).Exec()
}

func (r *repo) DeleteSpaceCommandSettings(ctx context.Context, spaceID int64) error {
	return r.cql(ctx, "DELETE FROM space_command_settings WHERE space_id = ?", spaceID).Exec()
}

// commandFederator is the command settings' half of the Federator.
type commandFederator interface {
	AfterCommandSettingsChanged(ctx context.Context, spaceID int64, set *CommandSettings)
}

// CommandSettings is a space's settings for a bot, empty when there are none.
func (s *Service) CommandSettings(ctx context.Context, spaceID, botID int64) (*CommandSettings, error) {
	if s.commands == nil {
		return &CommandSettings{BotID: botID}, nil
	}
	return s.commands.GetCommandSettings(ctx, spaceID, botID)
}

// AllCommandSettings is a space's settings for every bot that has any (federation).
func (s *Service) AllCommandSettings(ctx context.Context, spaceID int64) ([]CommandSettings, error) {
	if s.commands == nil {
		return nil, nil
	}
	return s.commands.ListCommandSettings(ctx, spaceID)
}

// CanManageCommands is ErrMissingPerm unless the person may set who uses bots' commands. base is
// what they hold in the space.
func (s *Service) CanManageCommands(ctx context.Context, actorID, spaceID int64) (base int64, err error) {
	if base, err = s.SpacePermissionBase(ctx, actorID, spaceID); err != nil {
		return 0, err
	}
	if !permissions.Has(base, permissions.PermManageSpace) {
		return 0, ErrMissingPerm
	}
	return base, nil
}

// RemoteSpaceFor names the instance hosting a space and the local account a change to it is
// asked for as; "" when the space is hosted here.
func (s *Service) RemoteSpaceFor(ctx context.Context, actorID, spaceID int64) (origin string, err error) {
	origin, _, err = s.remoteSpace(ctx, actorID, spaceID)
	return origin, err
}

// SaveCommandSettings stores settings at the space's origin; the caller checked the actor. Roles
// and rooms that are not the space's are dropped, and rooms the actor cannot see stay as they
// were: they could not have been shown to them.
func (s *Service) SaveCommandSettings(ctx context.Context, actorID, spaceID int64, set *CommandSettings) error {
	if s.commands == nil {
		return ErrInvalidCommandRule
	}
	if ok, err := s.repo.IsMember(ctx, spaceID, set.BotID); err != nil {
		return err
	} else if !ok {
		return ErrNotMember
	}
	old, err := s.commands.GetCommandSettings(ctx, spaceID, set.BotID)
	if err != nil {
		return err
	}
	v, err := s.eventViewer(ctx, actorID, spaceID)
	if err != nil {
		return err
	}
	roomIDs := slices.Collect(maps.Keys(v.snap.Meta))
	seen := map[string]bool{} // tag -> the actor sees it
	for rid, tag := range s.RoomTags(ctx, spaceID, roomIDs) {
		seen[tag] = v.sees(rid)
	}
	fix := func(r, was CommandRule) CommandRule {
		r.Roles = slices.DeleteFunc(slices.Compact(slices.Sorted(slices.Values(r.Roles))), func(raw string) bool {
			rid, err := id.Parse(raw)
			return err != nil || findRole(v.snap.Roles, rid) == nil
		})
		if r.RoomMode == "" {
			r.Rooms = nil
			return r
		}
		keep := slices.DeleteFunc(slices.Clone(r.Rooms), func(tag string) bool { return !seen[tag] })
		if was.RoomMode == r.RoomMode {
			for _, tag := range was.Rooms {
				if visible, known := seen[tag]; known && !visible {
					keep = append(keep, tag)
				}
			}
		}
		slices.Sort(keep)
		r.Rooms = slices.Compact(keep)
		return r
	}
	set.All = fix(set.All, old.All)
	for key, r := range set.Commands {
		set.Commands[key] = fix(r, old.Commands[key])
	}
	if err := set.Clean(); err != nil {
		return err
	}
	if err := s.commands.PutCommandSettings(ctx, spaceID, set); err != nil {
		return err
	}
	changes := map[string]change{}
	if old.All.Disabled != set.All.Disabled {
		changes["enabled"] = change{Old: !old.All.Disabled, New: !set.All.Disabled}
	}
	before, _ := json.Marshal(old)
	after, _ := json.Marshal(set)
	if string(before) == string(after) {
		return nil
	}
	s.audit(ctx, spaceID, actorID, AuditCommandSettingsUpdate, id.Format(set.BotID), changes, "")
	s.announceCommandSettings(ctx, spaceID, set.BotID)
	if s.fed != nil {
		s.fed.AfterCommandSettingsChanged(ctx, spaceID, set)
	}
	return nil
}

// announceCommandSettings tells the space only that a bot's settings changed: what they are is
// for those who manage it, and each client asks again what its person may use.
func (s *Service) announceCommandSettings(ctx context.Context, spaceID, botID int64) {
	s.publishSpaceEvent(ctx, spaceID, "SPACE_COMMANDS_UPDATE", map[string]interface{}{"space_id": id.Format(spaceID), "bot_id": id.Format(botID)})
}

// ApplyMirrorCommandSettings stores what the origin says about one bot.
func (s *Service) ApplyMirrorCommandSettings(ctx context.Context, spaceID int64, set *CommandSettings) error {
	if s.commands == nil {
		return nil
	}
	if err := set.Clean(); err != nil {
		return err
	}
	old, err := s.commands.GetCommandSettings(ctx, spaceID, set.BotID)
	if err != nil {
		return err
	}
	before, _ := json.Marshal(old)
	after, _ := json.Marshal(set)
	if string(before) == string(after) {
		return nil
	}
	if err := s.commands.PutCommandSettings(ctx, spaceID, set); err != nil {
		return err
	}
	s.announceCommandSettings(ctx, spaceID, set.BotID)
	return nil
}

// forgetCommandSettings drops the settings of a bot that is leaving.
func (s *Service) forgetCommandSettings(ctx context.Context, spaceID, userID int64) {
	s.botCache.Delete(spaceID)
	if s.commands == nil {
		return
	}
	if err := s.commands.PutCommandSettings(ctx, spaceID, &CommandSettings{BotID: userID}); err != nil {
		logger.Err("spaces", err, map[string]any{"space_id": spaceID, "user_id": userID, "stage": "command settings"})
	}
}

// spaceBotsTTL is how long the list of a space's bots is kept in this process: finding them
// reads every member, and it is asked for by whoever types a "/".
const spaceBotsTTL = 20 * time.Second

type cachedBots struct {
	ids []int64
	at  time.Time
}

type botCache struct{ m sync.Map } // spaceID -> cachedBots

func (c *botCache) Delete(spaceID int64) { c.m.Delete(spaceID) }

// SpaceBots is the bots in a space.
func (s *Service) SpaceBots(ctx context.Context, spaceID int64) ([]int64, error) {
	if v, ok := s.botCache.m.Load(spaceID); ok {
		if c := v.(cachedBots); time.Since(c.at) < spaceBotsTTL {
			return c.ids, nil
		}
	}
	return s.readSpaceBots(ctx, spaceID)
}

func (s *Service) readSpaceBots(ctx context.Context, spaceID int64) ([]int64, error) {
	members, err := s.repo.ListMembers(ctx, spaceID)
	if err != nil {
		return nil, err
	}
	ids := make([]int64, 0, len(members))
	for i := range members {
		ids = append(ids, members[i].UserID)
	}
	users, err := s.userRepo.GetByIDs(ctx, ids)
	if err != nil {
		return nil, err
	}
	var bots []int64
	for _, u := range users {
		if u != nil && u.Bot && !u.System && !u.IsDeleted() {
			bots = append(bots, u.ID)
		}
	}
	slices.Sort(bots)
	s.botCache.m.Store(spaceID, cachedBots{ids: bots, at: time.Now()})
	return bots, nil
}

// CommandScope is what one person holds in one room, as the command rules read it.
type CommandScope struct {
	Perms   int64 // in the room, with the space's own bits
	Roles   []int64
	Nick    string
	Admin   bool // the owner or an administrator
	RoomTag string
	Parent  string // the tag of a thread's room
}

// CommandScopeOf reads a person's standing in a room of a space.
func (s *Service) CommandScopeOf(ctx context.Context, userID, spaceID int64, room *rooms.Room) (*CommandScope, error) {
	base, err := s.SpacePermissionBase(ctx, userID, spaceID)
	if err != nil {
		return nil, err
	}
	perms, err := s.EffectiveChannelPermissions(ctx, userID, spaceID, room.ID)
	if err != nil {
		return nil, err
	}
	out := &CommandScope{Perms: perms, Admin: base == permissions.AllSpace}
	if out.Admin {
		out.Perms |= base
	}
	m, err := s.repo.GetMember(ctx, spaceID, userID)
	if err != nil {
		return nil, err
	}
	if m == nil {
		return nil, ErrNotMember
	}
	out.Roles, out.Nick = m.RoleIDs, m.Nickname
	ids := []int64{room.ID}
	if room.Type == rooms.TypeThread && room.ParentID != nil {
		ids = append(ids, *room.ParentID)
	}
	tags := s.RoomTags(ctx, spaceID, ids)
	out.RoomTag = tags[room.ID]
	if len(ids) > 1 {
		out.Parent = tags[ids[1]]
	}
	return out, nil
}
