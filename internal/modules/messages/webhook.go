package messages

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"slices"
	"strings"

	"github.com/StrafeChat/equinox/internal/id"
	"github.com/StrafeChat/equinox/internal/modules/rooms"
)

// Messages posted through a webhook (internal/modules/webhooks owns the webhooks; this file is
// what they write). A webhook message is an ordinary message row with WebhookID set, SenderID
// equal to it, and a Masquerade: the name and avatar it was posted as. Nothing here checks a
// token or a permission - the webhooks service has done that - but every rule about the room
// is applied here: a space text room (or its voice room's text, or a thread of it), never an
// end-to-end encrypted one, never a channel hosted on another instance.

// Masquerade kinds.
const (
	MasqueradeWebhook = "webhook"
	MasqueradeBridge  = "bridge"
)

// Masquerade is the identity a message was posted as, in its stored form (source URLs, never
// proxy URLs). Webhooks fill Kind/Name/Avatar/WebhookName; bridges (P2) add the rest.
type Masquerade struct {
	Kind   string `json:"k"`
	Name   string `json:"name"`
	Avatar string `json:"avatar,omitempty"`
	Colour *int   `json:"colour,omitempty"`
	// WebhookName is the webhook's (or bridge's) own name when the message was posted: the
	// card's "via".
	WebhookName string `json:"wn,omitempty"`
	// Bridge fields: the bridge, the puppet and its platform (with the bridge's own name for
	// "other"), whether the bridged person is a bot on their platform, their profile link
	// (kept only while the bridge shows profile links) and the space member whose name theirs
	// matches. Never the external user id.
	Bridge       string     `json:"bridge,omitempty"`
	Puppet       string     `json:"puppet,omitempty"`
	Platform     string     `json:"platform,omitempty"`
	PlatformName string     `json:"pn,omitempty"`
	ExternalBot  bool       `json:"xb,omitempty"`
	ProfileURL   string     `json:"pu,omitempty"`
	Lookalike    *Lookalike `json:"la,omitempty"`
}

// Masquerade decodes the message's posted-as identity (nil for an ordinary message).
func (m *Message) Masquerade() *Masquerade {
	if m == nil || strings.TrimSpace(m.MasqueradeJSON) == "" {
		return nil
	}
	var q Masquerade
	if err := json.Unmarshal([]byte(m.MasqueradeJSON), &q); err != nil || q.Kind == "" {
		return nil
	}
	return &q
}

// SetMasquerade stores the identity ("" for none).
func (m *Message) SetMasquerade(q *Masquerade) {
	if q == nil {
		m.MasqueradeJSON = ""
		return
	}
	b, err := json.Marshal(q)
	if err != nil {
		m.MasqueradeJSON = ""
		return
	}
	m.MasqueradeJSON = string(b)
}

// IsWebhookMessage reports whether the message's sender is a webhook rather than a user.
func (m *Message) IsWebhookMessage() bool {
	return m != nil && m.WebhookID != nil && *m.WebhookID == m.SenderID
}

// Silent: the message notifies nobody, whomever it mentions. Only a webhook can ask for that.
func (m *Message) Silent() bool { return m.IsWebhookMessage() && m.Flags&FlagSilent != 0 }

// senderUserID is the user who sent the message, 0 when it was a webhook (or the system).
func senderUserID(m *Message) int64 {
	if m.IsWebhookMessage() {
		return 0
	}
	return m.SenderID
}

// Errors of webhook sends.
var (
	// ErrWebhookEncrypted: the room is end-to-end encrypted. The server never writes
	// plaintext there, so a webhook cannot post into it (403 room_encrypted).
	ErrWebhookEncrypted = errors.New("this room is end-to-end encrypted; webhooks cannot post in it")
	// ErrWebhookRoom: not a room a webhook can live in or post to.
	ErrWebhookRoom = errors.New("webhooks only post in a space's text rooms")
	// ErrInvalidAllowedMentions: a malformed allowed_mentions object.
	ErrInvalidAllowedMentions = errors.New("invalid allowed_mentions")
	// ErrEmptyMessage: none of content, embeds, files.
	ErrEmptyMessage = errors.New("a message needs content, embeds or files")
)

// MaxAllowedMentionIDs caps allowed_mentions.users and .roles (Discord's 100).
const MaxAllowedMentionIDs = 100

// AllowedMentions is Discord's allowed_mentions: which mentions in a message's text notify.
// parse lists the kinds that do ("users", "roles", "everyone"); users and roles whitelist
// ids of a kind not in parse. An absent object is Discord's default (every kind); {} means
// nothing notifies. Used by webhook (and bridge) sends; a member's send keeps its own rules.
type AllowedMentions struct {
	Parse       []string `json:"parse"`
	Users       []string `json:"users,omitempty"`
	Roles       []string `json:"roles,omitempty"`
	RepliedUser bool     `json:"replied_user,omitempty"`
}

// ParseAllowedMentions decodes and validates an allowed_mentions value (nil raw = absent).
func ParseAllowedMentions(raw json.RawMessage) (*AllowedMentions, error) {
	if len(bytes.TrimSpace(raw)) == 0 || bytes.Equal(bytes.TrimSpace(raw), []byte("null")) {
		return nil, nil
	}
	var a AllowedMentions
	if err := json.Unmarshal(raw, &a); err != nil {
		return nil, ErrInvalidAllowedMentions
	}
	if err := a.Validate(); err != nil {
		return nil, err
	}
	return &a, nil
}

// Validate applies Discord's rules: known kinds only, a kind never both parsed and listed,
// at most 100 ids of each.
func (a *AllowedMentions) Validate() error {
	if a == nil {
		return nil
	}
	for _, p := range a.Parse {
		switch p {
		case "users", "roles", "everyone":
		default:
			return ErrInvalidAllowedMentions
		}
	}
	if len(a.Users) > MaxAllowedMentionIDs || len(a.Roles) > MaxAllowedMentionIDs {
		return ErrInvalidAllowedMentions
	}
	if (slices.Contains(a.Parse, "users") && len(a.Users) > 0) || (slices.Contains(a.Parse, "roles") && len(a.Roles) > 0) {
		return ErrInvalidAllowedMentions
	}
	for _, list := range [][]string{a.Users, a.Roles} {
		for _, raw := range list {
			if _, err := id.Parse(raw); err != nil {
				return ErrInvalidAllowedMentions
			}
		}
	}
	return nil
}

// Filter narrows the mentions parsed from a message's text to those that notify. mass is
// Strafe's cap on top of Discord's rules: @everyone/@here and role mentions notify only when
// the webhook was allowed them (its mass_mentions, set by someone holding Mention Everyone).
func (a *AllowedMentions) Filter(users, roles []int64, everyone, mass bool) ([]int64, []int64, bool) {
	parseAll := a == nil
	has := func(kind string) bool { return parseAll || slices.Contains(a.Parse, kind) }
	listed := func(list []string, v int64) bool {
		return a != nil && slices.Contains(list, id.Format(v))
	}
	var outU, outR []int64
	for _, u := range users {
		if has("users") || listed(a.Users, u) {
			outU = append(outU, u)
		}
	}
	if mass {
		for _, r := range roles {
			if has("roles") || listed(a.Roles, r) {
				outR = append(outR, r)
			}
		}
	}
	return dedupeIDs(outU), dedupeIDs(outR), everyone && mass && has("everyone")
}

func dedupeIDs(in []int64) []int64 {
	if len(in) == 0 {
		return nil
	}
	seen := make(map[int64]struct{}, len(in))
	out := in[:0:0]
	for _, v := range in {
		if _, ok := seen[v]; ok {
			continue
		}
		seen[v] = struct{}{}
		out = append(out, v)
	}
	return out
}

// WebhookRoom reports whether a webhook can post in a room: a space's text room, a voice
// room's text chat, or a public thread of either. Never a PM, a group PM or a Section.
func WebhookRoom(room *rooms.Room) bool {
	if room == nil || room.SpaceID == nil {
		return false
	}
	switch room.Type {
	case rooms.TypeSpaceText, rooms.TypeSpaceVoice:
		return true
	case rooms.TypeThread:
		return !room.ThreadIsPrivate()
	}
	return false
}

// WebhookRoomOK is the room check of a webhook send, for the webhooks service to answer
// before it stores anything (files): the room exists, takes webhooks, is plaintext and hosted
// here.
func (s *Service) WebhookRoomOK(ctx context.Context, roomID int64) (*rooms.Room, error) {
	room, err := s.rooms.GetByID(ctx, roomID)
	if err != nil {
		return nil, err
	}
	if room == nil {
		return nil, ErrRoomNotFound
	}
	if !WebhookRoom(room) || s.remoteOrigin(ctx, room) != "" {
		return nil, ErrWebhookRoom
	}
	if !roomE2EEOff(room) {
		return nil, ErrWebhookEncrypted
	}
	return room, nil
}

// UploadWebhookFile stores one file of a webhook execute (a multipart files[n] part) for the
// webhook, to be claimed by the message the same request creates.
func (s *Service) UploadWebhookFile(ctx context.Context, webhookID, roomID int64, in *UploadAttachmentInput) (*Attachment, error) {
	if !s.UploadsConfigured() {
		return nil, ErrUploadsDisabled
	}
	if in == nil || in.Body == nil || in.Size <= 0 {
		return nil, ErrInvalidInput
	}
	if in.Size > s.MaxAttachmentBytes() {
		return nil, ErrAttachmentTooLarge
	}
	in.Encrypted = false
	return s.storeUpload(ctx, webhookID, roomID, in)
}

// WebhookSend is one message a webhook posts.
type WebhookSend struct {
	WebhookID int64
	// RoomID is where it goes: the webhook's room, or a thread of it (the webhooks service
	// checked which).
	RoomID  int64
	Content string
	Embeds  []Embed
	// Attachments are ids of files UploadWebhookFile stored for this webhook in RoomID.
	Attachments     []string
	Masquerade      Masquerade
	AllowedMentions *AllowedMentions
	// MassMentions: the webhook may notify @everyone/@here and roles (AllowedMentions.Filter).
	MassMentions bool
	// Silent is Discord's SUPPRESS_NOTIFICATIONS: no mention badges, no push.
	Silent bool
}

// CreateFromWebhook posts a webhook's message. Membership, slowmode, the verification level
// and automod do not apply (Discord's rule: a webhook is the room managers' own integration);
// the room rules, mention gating, push, MESSAGE_CREATE, federation and thread hooks do. There
// is no read state to advance and no MESSAGE_ACK: nobody wrote it.
func (s *Service) CreateFromWebhook(ctx context.Context, in *WebhookSend) (*Message, error) {
	if in == nil || in.WebhookID == 0 {
		return nil, ErrInvalidInput
	}
	if err := validateContent(in.Content, ""); err != nil {
		return nil, err
	}
	room, err := s.WebhookRoomOK(ctx, in.RoomID)
	if err != nil {
		return nil, err
	}
	// A locked thread takes nothing from anyone without Manage Threads, and a webhook holds no
	// permissions. An archived one is unarchived by the message (OnThreadMessage).
	if room.Type == rooms.TypeThread && room.ThreadIsLocked() {
		return nil, ErrThreadLocked
	}
	attachments, err := s.claimAttachments(ctx, in.WebhookID, room.ID, in.Attachments, false)
	if err != nil {
		return nil, err
	}
	var embeds []Embed
	if len(in.Embeds) > 0 {
		if embeds, err = NormalizeEmbeds(in.Embeds, attachments); err != nil {
			return nil, err
		}
	}
	if strings.TrimSpace(in.Content) == "" && len(attachments) == 0 && len(embeds) == 0 {
		return nil, ErrEmptyMessage
	}
	users, roles, everyone := parseMentions(in.Content)
	users, roles, everyone = in.AllowedMentions.Filter(users, roles, everyone, in.MassMentions)
	if len(users) > MaxMentionsPerMessage || len(roles) > MaxMentionsPerMessage {
		return nil, ErrTooManyMentions
	}
	webhookID := in.WebhookID
	m := &Message{
		RoomID:          room.ID,
		ID:              id.Next(),
		SenderID:        webhookID,
		WebhookID:       &webhookID,
		Plaintext:       in.Content,
		Mentions:        users,
		MentionEveryone: everyone,
		MentionRoles:    roles,
	}
	m.setMentionsHere(onlyHere(in.Content))
	if in.Silent {
		m.Flags |= FlagSilent
	}
	mq := in.Masquerade
	mq.Kind = MasqueradeWebhook
	m.SetMasquerade(&mq)
	m.SetAttachments(attachments)
	m.SetEmbeds(embeds)
	if err := s.repo.Create(ctx, m); err != nil {
		return nil, err
	}
	s.warmEmbeds(m)
	if room.Type == rooms.TypeThread && s.threads != nil {
		// Active again, unarchived; the people it mentions join. The webhook does not.
		s.threads.OnThreadMessage(ctx, room, 0, users)
	}
	s.claimUploads(ctx, room.ID, m.ID, attachments)
	participants := s.notificationParticipants(ctx, room, m, nil)
	_ = s.rooms.UpdateLastMessageID(ctx, room.ID, nil, m.ID)
	notifyUserIDs := users
	var fromRoles []int64
	if !in.Silent && len(roles) > 0 && s.spaceAuth != nil {
		if held, err := s.spaceAuth.ListSpaceMemberUserIDsByRoles(ctx, *room.SpaceID, roles, true); err == nil {
			fromRoles = held
			notifyUserIDs = append(append([]int64{}, users...), held...)
		}
	}
	var roleMentioned []int64
	if !in.Silent {
		notify := s.mentionNotifySet(ctx, m, participants, notifyUserIDs)
		if len(notify) > 0 {
			if err := s.rooms.IncrementMentionCounts(ctx, room.ID, notify); err == nil {
				roleMentioned = roleMentionRecipients(notify, fromRoles)
			}
		}
		pushTo, pushAll := pushMentioned(m, notifyUserIDs, notify)
		s.pushMessage(ctx, room, m, participants, pushTo, pushAll, len(attachments))
	}
	if s.redis != nil && s.cfg != nil {
		s.publishRoom(ctx, room, room.ID, "MESSAGE_CREATE", s.messageEventPayloadEnriched(ctx, m))
	}
	s.publishRoleMentionCounts(room, m.ID, roleMentioned)
	if s.federator != nil {
		s.federator.AfterMessageCreated(ctx, room.ID, nil, m)
	}
	if s.bridgeFeed != nil {
		s.bridgeFeed.MessageCreated(ctx, room, m)
	}
	return m, nil
}

// webhookMessage loads a live message the webhook posted in roomID (ErrMessageNotFound for
// anything else: another sender's, a deleted one, one in another room).
func (s *Service) webhookMessage(ctx context.Context, webhookID, roomID, msgID int64) (*rooms.Room, *Message, error) {
	room, err := s.WebhookRoomOK(ctx, roomID)
	if err != nil {
		if errors.Is(err, ErrWebhookEncrypted) {
			return nil, nil, err
		}
		return nil, nil, ErrMessageNotFound
	}
	m, err := s.repo.GetByID(ctx, roomID, msgID)
	if err != nil {
		return nil, nil, err
	}
	if m == nil || m.WebhookID == nil || *m.WebhookID != webhookID || (m.DeletedAt != nil && !m.DeletedAt.IsZero()) {
		return nil, nil, ErrMessageNotFound
	}
	return room, m, nil
}

// GetWebhookMessage is one message the webhook posted.
func (s *Service) GetWebhookMessage(ctx context.Context, webhookID, roomID, msgID int64) (*Message, error) {
	_, m, err := s.webhookMessage(ctx, webhookID, roomID, msgID)
	return m, err
}

// WebhookEdit is an edit through a webhook: nil fields are left as they are.
type WebhookEdit struct {
	WebhookID int64
	RoomID    int64
	MessageID int64
	Content   *string
	// Embeds replaces the embeds when Set (an empty list clears them).
	Embeds EmbedList
	// Keep, when not nil, is the list of the message's files to keep, by id (Discord v10's
	// attachments array); the rest are deleted. NewFiles are uploads to add.
	Keep            *[]string
	NewFiles        []string
	AllowedMentions *AllowedMentions
	MassMentions    bool
}

// EditWebhookMessage edits a message the webhook posted. The mentions are parsed again from
// the new text and gated as a send's are; badges follow, and nobody gets a notification.
func (s *Service) EditWebhookMessage(ctx context.Context, in *WebhookEdit) (*Message, error) {
	room, m, err := s.webhookMessage(ctx, in.WebhookID, in.RoomID, in.MessageID)
	if err != nil {
		return nil, err
	}
	if room.Type == rooms.TypeThread && (room.ThreadIsLocked() || room.ThreadIsArchived()) {
		if room.ThreadIsLocked() {
			return nil, ErrThreadLocked
		}
		return nil, ErrThreadArchived
	}
	updated := *m
	if in.Content != nil {
		if err := validateContent(*in.Content, ""); err != nil {
			return nil, err
		}
		updated.Plaintext = *in.Content
	}
	files := m.Attachments()
	var dropped []Attachment
	if in.Keep != nil {
		var kept []Attachment
		for _, a := range files {
			if slices.Contains(*in.Keep, a.ID) {
				kept = append(kept, a)
			} else {
				dropped = append(dropped, a)
			}
		}
		files = kept
	}
	if len(in.NewFiles) > 0 {
		added, err := s.claimAttachments(ctx, in.WebhookID, room.ID, in.NewFiles, false)
		if err != nil {
			return nil, err
		}
		files = append(files, added...)
	}
	if len(files) > MaxAttachmentsPerMessage {
		return nil, ErrTooManyAttachments
	}
	updated.SetAttachments(files)
	if in.Embeds.Set {
		embeds, err := NormalizeEmbeds(in.Embeds.List, files)
		if err != nil {
			return nil, err
		}
		updated.SetEmbeds(embeds)
	}
	if strings.TrimSpace(updated.Plaintext) == "" && len(files) == 0 && len(updated.Embeds()) == 0 {
		return nil, ErrEmptyMessage
	}
	users, roles, everyone := parseMentions(updated.Plaintext)
	updated.Mentions, updated.MentionRoles, updated.MentionEveryone = in.AllowedMentions.Filter(users, roles, everyone, in.MassMentions)
	if err := s.keepVersion(ctx, room, m, updated.Plaintext); err != nil {
		return nil, err
	}
	if err := s.repo.UpdateWebhookMessage(ctx, &updated); err != nil {
		return nil, err
	}
	s.claimUploads(ctx, room.ID, updated.ID, files)
	s.cleanupAttachments(ctx, room.ID, dropped)
	if in.Embeds.Set {
		s.warmEmbeds(&updated)
	}
	if s.redis != nil && s.cfg != nil {
		s.publishRoom(ctx, room, room.ID, "MESSAGE_UPDATE", s.messageUpdatePayload(ctx, &updated))
	}
	s.reconcileMentions(ctx, room, nil, m, &updated, false)
	if s.federator != nil {
		s.federator.AfterMessageEdited(ctx, room.ID, nil, &updated)
	}
	if s.bridgeFeed != nil {
		s.bridgeFeed.MessageUpdated(ctx, room, &updated)
	}
	s.publishedEdited(ctx, room, &updated)
	return &updated, nil
}

// DeleteWebhookMessage deletes a message the webhook posted (moderators use the ordinary
// delete, with Manage Messages).
func (s *Service) DeleteWebhookMessage(ctx context.Context, webhookID, roomID, msgID int64) error {
	room, m, err := s.webhookMessage(ctx, webhookID, roomID, msgID)
	if err != nil {
		return err
	}
	return s.removeMessage(ctx, room, roomID, nil, m, 0, false)
}

// webhookAuthorJSON is the `author` of a webhook message, Discord's shape: the webhook's id,
// the name it posted as, bot: true (so a client that knows nothing of webhooks shows a BOT
// tag, never an untagged person) and webhook: true. A client must not fold it into any user
// cache: one webhook posts under many names.
func (s *Service) webhookAuthorJSON(m *Message) map[string]interface{} {
	q := m.Masquerade()
	name := "Webhook"
	avatar := ""
	if q != nil {
		if q.Name != "" {
			name = q.Name
		}
		avatar = s.mediaURL(q.Avatar)
	}
	return map[string]interface{}{
		"id":           id.Format(m.SenderID),
		"username":     name,
		"display_name": name,
		"avatar":       avatar,
		"bot":          true,
		"system":       false,
		"webhook":      true,
		"public_flags": 0,
	}
}

// masqueradeJSON is a message's `masquerade` as clients get it: the avatar through this
// instance's media proxy, and `via` - who really posted it.
func (s *Service) masqueradeJSON(m *Message) map[string]interface{} {
	q := m.Masquerade()
	if q == nil {
		return nil
	}
	out := map[string]interface{}{
		"kind":   q.Kind,
		"name":   q.Name,
		"avatar": nil,
	}
	if a := s.mediaURL(q.Avatar); a != "" {
		out["avatar"] = a
	}
	if q.Colour != nil {
		out["colour"] = *q.Colour
	}
	if m.WebhookID != nil && (q.Kind == MasqueradeWebhook || q.Kind == MasqueradeFollow) {
		out["via"] = map[string]interface{}{
			"webhook": map[string]interface{}{"id": id.Format(*m.WebhookID), "name": q.WebhookName},
		}
	}
	if q.Kind == MasqueradeBridge {
		// `via` (the driving bot's user object) is added with the authors (embedUsers).
		bridgeMasqueradeJSON(out, q)
	}
	return out
}

// addWebhookFields puts webhook_id and masquerade on a serialized message.
func (s *Service) addWebhookFields(out map[string]interface{}, m *Message) {
	if m.WebhookID == nil {
		return
	}
	out["webhook_id"] = id.Format(*m.WebhookID)
	if q := s.masqueradeJSON(m); q != nil {
		out["masquerade"] = q
	}
}
