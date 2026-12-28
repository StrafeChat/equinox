package messages

import (
	"encoding/json"
	"io"
	"strings"
	"time"

	"github.com/StrafeChat/equinox/internal/id"
)

// SnowflakeID is a request-body id that decodes from either a JSON string ("2102…") or a
// bare number. Clients written in JavaScript must send the string form: snowflakes exceed
// 2^53, so a JSON number has already been rounded (to the nearest 8) by the time it is
// serialized - which is exactly how every reply used to point at a message that didn't exist.
type SnowflakeID int64

func (s *SnowflakeID) UnmarshalJSON(b []byte) error {
	t := strings.TrimSpace(string(b))
	if t == "" || t == "null" {
		return nil
	}
	t = strings.Trim(t, `"`)
	v, err := id.Parse(t)
	if err != nil {
		return err
	}
	*s = SnowflakeID(v)
	return nil
}

func (s SnowflakeID) MarshalJSON() ([]byte, error) {
	return json.Marshal(id.Format(int64(s)))
}

// Int64Ptr returns the id as the *int64 the storage layer uses (nil for a nil receiver).
func (s *SnowflakeID) Int64Ptr() *int64 {
	if s == nil {
		return nil
	}
	v := int64(*s)
	return &v
}

// Message is an E2EE message: server stores ciphertext; when room has E2EE disabled, Plaintext is set instead.
// For system messages (e.g. member added/removed, room renamed), SenderID is 0 and SystemType/SystemPayload are set.
//
// Mentions/MentionEveryone/MentionRoles: for E2EE rooms these are trusted client-declared
// metadata (the server never sees the plaintext to verify them - same tradeoff Matrix/Signal
// make). For non-E2EE rooms they're parsed server-side from Plaintext and are authoritative;
// see messages.Service.Create.
type Message struct {
	RoomID          int64   `db:"room_id" json:"room_id"`
	ID              int64   `db:"id" json:"id"`
	SenderID        int64   `db:"sender_id" json:"sender_id"`
	SenderDeviceID  int64   `db:"sender_device_id" json:"sender_device_id"`
	Ciphertext      string  `db:"ciphertext" json:"ciphertext"`
	Plaintext       string  `db:"plaintext" json:"plaintext,omitempty"`
	ReplyToID       *int64  `db:"reply_to_id" json:"reply_to_id,omitempty"`
	Mentions        []int64 `db:"mentions" json:"mentions,omitempty"`
	MentionEveryone bool    `db:"mention_everyone" json:"mention_everyone,omitempty"`
	MentionRoles    []int64 `db:"mention_roles" json:"mention_roles,omitempty"`
	SystemType      string  `db:"system_type" json:"system_type,omitempty"`
	SystemPayload   string  `db:"system_payload" json:"system_payload,omitempty"`
	// AttachmentsJSON is the denormalised []Attachment for this message (see
	// Attachments()/SetAttachments) - stored as opaque JSON so listing history stays a
	// single partition read with no per-message registry lookup.
	AttachmentsJSON string `db:"attachments" json:"-"`
	// EmbedsJSON is the message's rich embeds in their stored form (see Embeds()/SetEmbeds
	// and embeds.go): plaintext rooms only, never proxy URLs.
	EmbedsJSON string     `db:"embeds" json:"-"`
	CreatedAt  time.Time  `db:"created_at" json:"created_at"`
	UpdatedAt  time.Time  `db:"updated_at" json:"updated_at"`
	DeletedAt  *time.Time `db:"deleted_at" json:"deleted_at,omitempty"`
	// PinnedAt/PinnedBy are set while the message is pinned in its room (service_pins.go):
	// room_pins keeps the room\'s ordered list, these make `pinned` free on every read.
	PinnedAt *time.Time `db:"pinned_at" json:"pinned_at,omitempty"`
	PinnedBy int64      `db:"pinned_by" json:"pinned_by,omitempty"`
	// ThreadID is the thread started from this message - the thread\'s own id (see threads).
	ThreadID *int64 `db:"thread_id" json:"thread_id,omitempty"`
	// WebhookID is the webhook (or, later, bridge) that posted the message; nil for every
	// other message. For a webhook message SenderID is the webhook's id too: SenderID is a
	// user id unless it equals WebhookID (IsWebhookMessage), and everything that turns a
	// sender into a user checks that first.
	WebhookID *int64 `db:"webhook_id" json:"webhook_id,omitempty"`
	// MasqueradeJSON is the identity the message was posted as (Masquerade, stored form:
	// source URLs, never proxy URLs). Snapshotted per message, so renaming the webhook does
	// not rewrite history.
	MasqueradeJSON string `db:"masquerade" json:"-"`
	// Flags are Discord's message flags that Strafe uses (FlagPublished, FlagIsCrosspost,
	// FlagHasSnapshot, ...; forward.go).
	Flags int `db:"flags" json:"flags,omitempty"`
	// ReferenceJSON is the message_reference of a published copy (its original) or a forward
	// (its source), stored form (Reference). SnapshotJSON is a forward's copy of its source
	// (Snapshot). Both "" on every other message.
	ReferenceJSON string `db:"reference" json:"-"`
	SnapshotJSON  string `db:"snapshot" json:"-"`
	// InteractionJSON is the command a bot's message answers (Interaction), "" otherwise.
	InteractionJSON string `db:"interaction" json:"-"`
	// ComponentsJSON is a bot's buttons and menus (components.go), "" for none.
	ComponentsJSON string `db:"components" json:"-"`
	// AutomodWarning is set on the answer to a send or an edit, for the sender alone; never stored.
	AutomodWarning *AutomodWarning `db:"-" json:"-"`
}

// Attachments decodes the message's attachment list (nil when there are none).
func (m *Message) Attachments() []Attachment {
	if m == nil || strings.TrimSpace(m.AttachmentsJSON) == "" {
		return nil
	}
	var out []Attachment
	if err := json.Unmarshal([]byte(m.AttachmentsJSON), &out); err != nil {
		return nil
	}
	return out
}

// SetAttachments stores the attachment list ("" for none).
func (m *Message) SetAttachments(list []Attachment) {
	if len(list) == 0 {
		m.AttachmentsJSON = ""
		return
	}
	b, err := json.Marshal(list)
	if err != nil {
		m.AttachmentsJSON = ""
		return
	}
	m.AttachmentsJSON = string(b)
}

// Embeds decodes the message's embeds in their stored form (nil when there are none).
func (m *Message) Embeds() []Embed {
	if m == nil || strings.TrimSpace(m.EmbedsJSON) == "" {
		return nil
	}
	var out []Embed
	if err := json.Unmarshal([]byte(m.EmbedsJSON), &out); err != nil {
		return nil
	}
	return out
}

// SetEmbeds stores the embeds ("" for none). Whatever is served rather than stored - the
// type, proxy URLs - is dropped here, so the column only ever holds the stored form.
func (m *Message) SetEmbeds(list []Embed) {
	m.EmbedsJSON = encodeEmbeds(list)
}

// Attachment is the wire/stored form of a file attached to a message. In E2EE rooms only
// ID/URL/Size/Encrypted are populated - the rest (and the decryption key) is inside the
// message ciphertext, which is why the server never needs to know a file's real name.
type Attachment struct {
	ID          string `json:"id"`
	Filename    string `json:"filename,omitempty"`
	ContentType string `json:"content_type,omitempty"`
	Size        int64  `json:"size"`
	URL         string `json:"url"`
	Width       int    `json:"width,omitempty"`
	Height      int    `json:"height,omitempty"`
	Encrypted   bool   `json:"encrypted,omitempty"`
}

// AttachmentRow is the message_attachments registry row: one per upload, so that a
// message can only reference uploads its own sender made into the same room, and so a
// deleted message's blobs can be cleaned up.
type AttachmentRow struct {
	RoomID      int64     `db:"room_id"`
	ID          int64     `db:"id"`
	UploaderID  int64     `db:"uploader_id"`
	MessageID   *int64    `db:"message_id"`
	Filename    string    `db:"filename"`
	ContentType string    `db:"content_type"`
	Size        int64     `db:"size"`
	URL         string    `db:"url"`
	Width       int       `db:"width"`
	Height      int       `db:"height"`
	Encrypted   bool      `db:"encrypted"`
	CreatedAt   time.Time `db:"created_at"`
}

// ToAttachment is the wire form of a registry row. Encrypted uploads deliberately drop
// everything but id/url/size - the uploader never told us the rest, and the copy inside
// the ciphertext is the authoritative one anyway.
func (r *AttachmentRow) ToAttachment() Attachment {
	a := Attachment{ID: id.Format(r.ID), Size: r.Size, URL: r.URL, Encrypted: r.Encrypted}
	if !r.Encrypted {
		a.Filename = r.Filename
		a.ContentType = r.ContentType
		a.Width = r.Width
		a.Height = r.Height
	}
	return a
}

// UploadAttachmentInput describes one multipart upload into a room.
type UploadAttachmentInput struct {
	Filename    string
	ContentType string
	Size        int64
	Width       int
	Height      int
	// Encrypted uploads are opaque blobs: no name/type is recorded and the stored
	// content type is application/octet-stream regardless of what the client sent.
	Encrypted bool
	Body      io.Reader
}

// CreateMessageInput is the payload for POST. When room has E2EE disabled, Plaintext is sent and Ciphertext may be empty.
// Mentions/MentionEveryone/MentionRoles are only used as-is for E2EE rooms (see Message doc); non-E2EE rooms ignore
// whatever the client sends here and derive mentions from Plaintext instead. Mentions/MentionRoles are snowflake
// strings (like every other id in this API, e.g. rooms.CreatePM's RecipientID) - unparseable entries are dropped.
type CreateMessageInput struct {
	// Accepts "123" (preferred) or 123 - device ids are snowflakes, so a JSON number from a
	// JS client arrives rounded to the nearest 2^53 multiple.
	SenderDeviceID SnowflakeID `json:"sender_device_id"`
	Ciphertext     string      `json:"ciphertext"`
	Plaintext      string      `json:"plaintext,omitempty"`
	// Accepts "123" (preferred) or 123 - see SnowflakeID.
	ReplyToID *SnowflakeID `json:"reply_to_id,omitempty"`
	// ReplyMention also mentions the author of the message ReplyToID names, in either kind of
	// room: the server knows who wrote it without reading either message. Left out, a reply
	// notifies nobody by itself.
	ReplyMention    bool     `json:"reply_mention,omitempty"`
	Mentions        []string `json:"mentions,omitempty"`
	MentionEveryone bool     `json:"mention_everyone,omitempty"`
	// MentionHere says the mention is an @here: only those online now (mention_here.go).
	MentionHere  bool     `json:"mention_here,omitempty"`
	MentionRoles []string `json:"mention_roles,omitempty"`
	// Attachments are ids returned by POST /rooms/:id/attachments, uploaded by this same
	// user into this same room and not yet used by another message.
	Attachments []string `json:"attachments,omitempty"`
	// Embeds are a bot's rich embeds (embeds.go): plaintext rooms only, Embed Links in a
	// space room. An image may name one of Attachments as attachment://<filename or id>.
	Embeds EmbedList `json:"embeds,omitzero"`
	// Components are a bot's buttons and select menus (components.go): plaintext rooms only.
	Components ComponentList `json:"components,omitzero"`
	// MessageReference with type 1 (RefTypeForward) makes this message a forward of the
	// message it names (forward.go): no text, files or embeds of its own. A reply keeps
	// using ReplyToID.
	MessageReference *ReferenceInput `json:"message_reference,omitempty"`
	// Snapshot is a forward's copy as the sender's home instance built it, when the message
	// is relayed to the instance hosting the room (federation only; never from a client).
	Snapshot *Snapshot `json:"-"`
	// Reference is the forward's source as that home instance names it (federation only).
	Reference *Reference `json:"-"`
	// Interaction is the command this message answers (commands module; never from a client).
	Interaction *Interaction `json:"-"`
}

// EditMessageInput is the payload for PATCH. Exactly one of Ciphertext/Plaintext is used,
// matching whichever the room's E2EE setting dictates - same rule Create already applies.
// An empty body field keeps the text, so a bot may edit only its embeds.
type EditMessageInput struct {
	Ciphertext string `json:"ciphertext,omitempty"`
	Plaintext  string `json:"plaintext,omitempty"`
	// Embeds replaces the message's embeds when present; null or [] clears them, absent
	// leaves them as they are (Discord's rule).
	Embeds EmbedList `json:"embeds,omitzero"`
	// Components, by the same rule.
	Components ComponentList `json:"components,omitzero"`
	// Who the new text mentions, as in CreateMessageInput: read only for an end-to-end encrypted
	// message, whose text the server cannot. Without Mentions (an older client) they stay as
	// they are; [] says there are none.
	Mentions        *[]string `json:"mentions,omitempty"`
	MentionRoles    []string  `json:"mention_roles,omitempty"`
	MentionEveryone bool      `json:"mention_everyone,omitempty"`
	MentionHere     bool      `json:"mention_here,omitempty"`
}

// Pin is one row of room_pins: a room's pinned messages, newest pin first.
type Pin struct {
	RoomID    int64     `db:"room_id"`
	MessageID int64     `db:"message_id"`
	PinnedBy  int64     `db:"pinned_by"`
	PinnedAt  time.Time `db:"pinned_at"`
}
