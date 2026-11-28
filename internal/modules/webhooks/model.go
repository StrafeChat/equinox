// Package webhooks is room webhooks: Discord-compatible incoming webhooks a person with Manage
// Webhooks makes for a space room, which anything holding the secret token can post into
// (POST /webhooks/:id with `Authorization: Webhook <token>`, or the token in the URL as
// Discord has it). It is also the home bridges (masquerade, type 4) will share: the same
// table, the same management routes' shape, the same message columns.
//
// What lives where: the webhooks and their tokens (hashed) here; the messages a webhook posts
// in the messages module (messages/webhook.go: CreateFromWebhook and friends, the masquerade
// columns, the WEBHOOK author); the name rules in internal/masquerade. A webhook lives on the
// space's origin; mirrors receive its messages through the federation relay.
package webhooks

import (
	"errors"
	"time"
)

// Webhook types: Discord's numbering (3, application, reserved).
const (
	TypeIncoming = 1
	// TypeFollower is a room following an announcement room (follower.go): it has no token and
	// posts only what that room publishes.
	TypeFollower = 2
	TypeBridge   = 4
)

// Webhook is one row of `webhooks` (migration 055). The bridge columns are unused by type 1.
type Webhook struct {
	ID            int64      `db:"id"`
	Type          int        `db:"type"`
	SpaceID       int64      `db:"space_id"`
	RoomID        int64      `db:"room_id"`
	Name          string     `db:"name"`
	Avatar        string     `db:"avatar"`
	TokenHash     string     `db:"token_hash"`
	CreatorID     int64      `db:"creator_id"`
	ApplicationID *int64     `db:"application_id"`
	MassMentions  bool       `db:"mass_mentions"`
	Platform      string     `db:"platform"`
	PlatformName  string     `db:"platform_name"`
	Remote        string     `db:"remote"`
	Driver        string     `db:"driver"`
	Settings      string     `db:"settings"`
	State         string     `db:"state"`
	StateReason   string     `db:"state_reason"`
	CreatedAt     time.Time  `db:"created_at"`
	UpdatedAt     time.Time  `db:"updated_at"`
	LastUsedAt    *time.Time `db:"last_used_at"`
	// The announcement room a follower webhook follows: its space and room as the instance
	// hosting it names them (SourceDomain, "" for this one). Type 2 only.
	SourceSpaceID *int64 `db:"source_space_id"`
	SourceRoomID  *int64 `db:"source_room_id"`
	SourceDomain  string `db:"source_domain"`
}

// IsFollower reports whether the webhook follows an announcement room.
func (w *Webhook) IsFollower() bool { return w != nil && w.Type == TypeFollower }

// OwnedBy reports whether a bot (its user id is its application's id) created the webhook,
// which lets that bot execute it with its bot token instead of the webhook's while it still
// holds Manage Webhooks in the room, and takes the webhook with the bot when it leaves the
// space (MemberRemoved).
func (w *Webhook) OwnedBy(botUserID int64) bool {
	return w != nil && w.ApplicationID != nil && *w.ApplicationID == botUserID
}

// Limits on what a request may set.
const (
	MaxNameRunes      = 80
	MaxAvatarURL      = 512
	MaxFiles          = 10
	TokenPrefix       = "swh_"
	BridgeTokenPrefix = "sbr_"
)

// Errors. The handler maps each to a status and a stable code (handler.go, webhookError).
var (
	ErrUnknownWebhook = errors.New("unknown webhook")
	ErrInvalidToken   = errors.New("invalid webhook token")
	// ErrRoomEncrypted: creating a webhook in, or moving one to, an end-to-end encrypted
	// room (409). Executing in one is messages.ErrWebhookEncrypted (403).
	ErrRoomEncrypted   = errors.New("this room is end-to-end encrypted; webhooks cannot post in it")
	ErrInvalidRoom     = errors.New("webhooks live in a space's text rooms")
	ErrInvalidAvatar   = errors.New("the avatar must be a PNG, JPEG, GIF or WebP image within the size limit")
	ErrThreadNotInRoom = errors.New("thread_id is not a thread of this webhook's room")
	ErrUploadsOff      = errors.New("file uploads are not configured on this instance")
	ErrNotManaged      = errors.New("this room's webhooks are managed on the instance hosting its space")
)

// PermissionError is a missing permission (403 missing_permissions, with its name).
type PermissionError struct{ Permission string }

func (e *PermissionError) Error() string { return "missing permission: " + e.Permission }

// LimitError is a full room or space (409 webhook_limit).
type LimitError struct {
	Max   int
	Scope string // room | space
}

func (e *LimitError) Error() string { return "this " + e.Scope + " has as many webhooks as it may" }

// UnsupportedFieldError is a field Strafe does not take (400 unsupported_field).
type UnsupportedFieldError struct{ Field string }

func (e *UnsupportedFieldError) Error() string { return e.Field + " is not supported" }

// RateLimitError is a spent budget (429 rate_limited).
type RateLimitError struct {
	RetryAfter time.Duration
	Scope      string // webhook | room | token
	Limit      int
}

func (e *RateLimitError) Error() string { return "rate limited" }

// Flags a webhook execute may carry.
const (
	FlagSuppressEmbeds        = 1 << 2
	FlagSuppressNotifications = 1 << 12
)
