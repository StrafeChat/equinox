package webhooks

import (
	"encoding/json"
	"errors"
	"strings"
	"time"
)

// Bridges are type 4 webhooks: a room integration declared for one external platform, driven
// by a bot that holds Manage Webhooks and Masquerade, through which that bot posts as
// puppets - stable identities for the people on the other platform - and receives the room's
// messages back on a filtered feed (BRIDGE_* events on its own gateway channel). Masquerade
// exists only here. Token-driven bridges (sbr_ tokens, their own gateway login) come later;
// the columns are there.

// Bridge drivers and states.
const (
	DriverBot   = "bot"
	DriverToken = "token"

	StateActive   = "active"
	StatePaused   = "paused"
	StateDisabled = "disabled"

	ReasonPausedByManager = "paused_by_manager"
	// ReasonPausedByDriver: the driving bot paused its own bridge (it may resume that one; a
	// manager's pause, or a room turned private, only a manager lifts).
	ReasonPausedByDriver = "paused_by_driver"
	ReasonBecamePrivate  = "became_private"
	ReasonDriverLost     = "driver_lost_permission"
	ReasonEncrypted      = "encrypted"
)

// Platforms a bridge may declare.
var Platforms = map[string]bool{
	"discord": true, "matrix": true, "irc": true, "telegram": true,
	"slack": true, "xmpp": true, "revolt": true, "other": true,
}

// Limits of bridge fields (spec 13).
const (
	MaxBridgeNameRunes   = 80
	MaxRemoteNameRunes   = 100
	MaxPlatformNameRunes = 32
	MaxPuppetNameRunes   = 32
	MaxExternalUserID    = 128
	MaxExternalMessageID = 256
	MaxParts             = 10
	MaxProfileURL        = 512
	maxBacklog           = 100
	maxBlocksListed      = 1000
)

// BridgeSettings are a bridge's switches, stored as JSON in webhooks.settings.
type BridgeSettings struct {
	// RelayBots: bots' and webhooks' messages go on the feed (off: Strife's default).
	RelayBots bool `json:"relay_bots"`
	// RelayOtherBridges: other bridges' messages go on the feed (off: no cross-feeding).
	RelayOtherBridges bool `json:"relay_other_bridges"`
	// ReplyPings: a reply to a person's message notifies them (on by default, D-5).
	ReplyPings bool `json:"reply_pings"`
	// AllowColour: puppets may carry a name colour; turned on only by someone with Manage
	// Roles (D-11).
	AllowColour bool `json:"allow_colour"`
	// ShowProfileLinks: the card offers the bridged person's profile on their platform.
	ShowProfileLinks bool `json:"show_profile_links"`
	// PrivateAck is set when the bridge was created or resumed in a room not open to
	// everyone, with the audience acknowledged; a room that narrows later pauses bridges
	// without it.
	PrivateAck bool `json:"private_ack,omitempty"`
}

// DefaultBridgeSettings are a new bridge's.
func DefaultBridgeSettings() BridgeSettings { return BridgeSettings{ReplyPings: true} }

// Remote is what the room is bridged with, as the driver declares it.
type Remote struct {
	Name string `json:"name"`
	URL  string `json:"url,omitempty"`
}

// IsBridge reports whether a webhooks row is a bridge.
func (w *Webhook) IsBridge() bool { return w != nil && w.Type == TypeBridge }

// BridgeSettings decodes the stored settings (the defaults when there are none).
func (w *Webhook) BridgeSettings() BridgeSettings {
	st := DefaultBridgeSettings()
	if strings.TrimSpace(w.Settings) != "" {
		_ = json.Unmarshal([]byte(w.Settings), &st)
	}
	return st
}

// SetBridgeSettings stores settings.
func (w *Webhook) SetBridgeSettings(st BridgeSettings) {
	b, _ := json.Marshal(st)
	w.Settings = string(b)
}

// RemoteInfo decodes the stored remote (nil when none).
func (w *Webhook) RemoteInfo() *Remote {
	if strings.TrimSpace(w.Remote) == "" {
		return nil
	}
	var r Remote
	if json.Unmarshal([]byte(w.Remote), &r) != nil || r.Name == "" {
		return nil
	}
	return &r
}

// DriverID is the bot user that drives a bot bridge (its application's id), 0 otherwise.
func (w *Webhook) DriverID() int64 {
	if w == nil || w.Driver != DriverBot || w.ApplicationID == nil {
		return 0
	}
	return *w.ApplicationID
}

// Puppet is a bridged person: one row of bridge_puppets.
type Puppet struct {
	BridgeID       int64     `db:"bridge_id"`
	ExternalUserID string    `db:"external_user_id"`
	PuppetID       int64     `db:"puppet_id"`
	Name           string    `db:"name"`
	Avatar         string    `db:"avatar"`
	Bot            bool      `db:"bot"`
	ProfileURL     string    `db:"profile_url"`
	LastSeenAt     time.Time `db:"last_seen_at"`
	LookalikeID    int64     `db:"lookalike_id"`
	LookalikeName  string    `db:"lookalike_name"`
}

// Block is a moderator's block of a bridged person (bridge_blocks).
type Block struct {
	BridgeID       int64     `db:"bridge_id"`
	ExternalUserID string    `db:"external_user_id"`
	PuppetID       int64     `db:"puppet_id"`
	Name           string    `db:"name"`
	BlockedAt      time.Time `db:"blocked_at"`
	BlockedBy      int64     `db:"blocked_by"`
	Reason         string    `db:"reason"`
}

// Map directions.
const (
	DirectionInbound  = "inbound"  // posted here by the bridge
	DirectionOutbound = "outbound" // a Strafe message the driver copied out
)

// MapEntry is one external <-> Strafe message id pair.
type MapEntry struct {
	BridgeID          int64
	ExternalMessageID string
	Part              int
	RoomID            int64
	MessageID         int64
	Direction         string
	PuppetID          int64
	// UserID is the author of an outbound entry (for BRIDGE_OPTOUT).
	UserID int64
}

// Bridge errors (the handler maps each to a status and code).
var (
	ErrUnknownBridge         = errors.New("unknown bridge")
	ErrInvalidPlatform       = errors.New("platform must be one of discord, matrix, irc, telegram, slack, xmpp, revolt, other (with platform_name)")
	ErrInvalidRemote         = errors.New("remote must be {name (1-100), url (https, optional)}")
	ErrDriverUnsupported     = errors.New("bridges are created by the bot that drives them; token-driven bridges are not available yet")
	ErrNotDriver             = errors.New("only the bot driving this bridge may do that")
	ErrUnknownPuppet         = errors.New("unknown bridged user")
	ErrPuppetBlocked         = errors.New("this bridged user is blocked from this bridge")
	ErrPuppetCannotSend      = errors.New("members with no role cannot send messages in this room, so neither can bridged users")
	ErrUnknownExternal       = errors.New("unknown external message")
	ErrExternalConflict      = errors.New("that external message id already maps to another message")
	ErrInvalidExternalUser   = errors.New("external_user needs an id (1-128 printable characters) and a name")
	ErrInvalidExternalID     = errors.New("external_message_id must be 1-256 printable ASCII characters")
	ErrInvalidPart           = errors.New("part must be 0-9")
	ErrColourNotAllowed      = errors.New("this bridge does not allow name colours")
	ErrInvalidProfileURL     = errors.New("profile_url must be an https URL of at most 512 characters")
	ErrExternalEmoji         = errors.New("bridged users may only react with this space's own emoji")
	ErrBridgeRoomOnly        = errors.New("bridges live in a space's text rooms")
	ErrInvalidConsent        = errors.New("invalid consent value")
	ErrSendInProgress        = errors.New("a send with this external message id is still in progress; retry shortly")
	ErrBridgeNotMessage      = errors.New("that message was not posted by this bridge")
	ErrInvalidState          = errors.New("state must be active or paused")
	ErrBridgeNotManagedHere  = errors.New("this room's bridges are managed on the instance hosting its space")
	ErrPuppetNotFoundOnBlock = errors.New("unknown bridged user")
)

// InactiveError is a send to a paused or disabled bridge (403 bridge_inactive).
type InactiveError struct{ State, Reason string }

func (e *InactiveError) Error() string { return "this bridge is " + e.State }

// PrivateRoomError asks for the private-room acknowledgement (409 private_room_ack_required).
type PrivateRoomError struct{ Audience int }

func (e *PrivateRoomError) Error() string {
	return "this room is not open to everyone in the space; set acknowledge_private to bridge it"
}

// BridgeLimitError is a full room or space (409 bridge_limit).
type BridgeLimitError struct {
	Max   int
	Scope string
}

func (e *BridgeLimitError) Error() string {
	return "this " + e.Scope + " has as many bridges as it may"
}
