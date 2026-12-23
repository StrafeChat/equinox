package messages

import (
	"context"
	"encoding/json"
	"errors"
	"strconv"
	"strings"
	"time"

	"github.com/StrafeChat/equinox/internal/id"
	"github.com/StrafeChat/equinox/internal/logger"
	"github.com/StrafeChat/equinox/internal/modules/auth"
	"github.com/StrafeChat/equinox/internal/modules/rooms"
	"github.com/StrafeChat/equinox/internal/modules/spaces"
)

// Messages posted through a bridge (internal/modules/webhooks owns the bridges, their puppets
// and the external-id map; this file is what they write). A bridge is driven by a bot: its
// message's SenderID is the bot's user id (a real member), WebhookID the bridge, and the
// Masquerade the bridged person (a puppet) it relays - so `sender_id` is a user here and the
// invariant "sender_id is a user id unless it equals webhook_id" holds. The webhooks service
// has checked the driver and the room's rules for a member with no roles; what needs this
// service's stores - the per-puppet slowmode and automod - is applied here.

// BridgeFeed hears every message event in a space text room so the bridges there can be told
// (BRIDGE_* on their drivers' feeds). Implemented by the webhooks module; nil when bridges are
// not wired. Every call is best-effort and must not fail or noticeably slow the request.
type BridgeFeed interface {
	MessageCreated(ctx context.Context, room *rooms.Room, m *Message)
	MessageUpdated(ctx context.Context, room *rooms.Room, m *Message)
	// MessageDeleted: actorID is who deleted it (0 for a webhook through its token).
	MessageDeleted(ctx context.Context, room *rooms.Room, m *Message, actorID int64)
	// ReactionChanged: a reaction was added or withdrawn, by a person (userID) or a puppet
	// (puppet set, userID its puppet id).
	ReactionChanged(ctx context.Context, room *rooms.Room, msgID, userID int64, emoji string, puppet *PuppetRef, added bool)
}

// SetBridgeFeed wires the bridges' feed in.
func (s *Service) SetBridgeFeed(f BridgeFeed) { s.bridgeFeed = f }

// PuppetDirectory names puppets for the places a reactor id is turned into a user (ListReactors).
type PuppetDirectory interface {
	Puppets(ctx context.Context, ids []int64) map[int64]PuppetRef
}

// SetPuppetDirectory wires the bridges' puppets in.
func (s *Service) SetPuppetDirectory(d PuppetDirectory) { s.puppets = d }

// PuppetRef is a bridged person as a reaction (or a reactor list) names them.
type PuppetRef struct {
	BridgeID int64
	PuppetID int64
	Name     string
	Avatar   string // source URL; served through the media proxy
	Platform string
	// PlatformName names an "other" platform ("Mastodon"); empty for the known ones.
	PlatformName string `json:",omitempty"`
}

// Lookalike is the space member whose name a puppet's matches: clients say "Not the Strafe
// account @username".
type Lookalike struct {
	ID       string `json:"id"`
	Username string `json:"username"`
}

// IsBridgeMessage reports whether a message was posted through a bridge.
func (m *Message) IsBridgeMessage() bool {
	if m == nil || m.WebhookID == nil {
		return false
	}
	q := m.Masquerade()
	return q != nil && q.Kind == MasqueradeBridge
}

// Errors of bridge sends.
var (
	// ErrBridgeRoom: bridges post only in a space's text rooms (not threads, not voice rooms'
	// text, never encrypted ones).
	ErrBridgeRoom = errors.New("bridges only post in a space's text rooms")
	// ErrNotBridgeMessage: the message was not posted by this bridge.
	ErrNotBridgeMessage = errors.New("that message was not posted by this bridge")
)

// PlatformLabel is how a platform is named in text (push titles): "Discord", or the bridge's
// own platform_name for "other".
func PlatformLabel(platform, platformName string) string {
	switch platform {
	case "discord":
		return "Discord"
	case "matrix":
		return "Matrix"
	case "irc":
		return "IRC"
	case "telegram":
		return "Telegram"
	case "slack":
		return "Slack"
	case "xmpp":
		return "XMPP"
	case "revolt":
		return "Revolt"
	}
	if strings.TrimSpace(platformName) != "" {
		return platformName
	}
	return "bridge"
}

// BridgeRoomOK is the room check of a bridge: a space text room, plaintext, hosted here.
func (s *Service) BridgeRoomOK(ctx context.Context, roomID int64) (*rooms.Room, error) {
	room, err := s.WebhookRoomOK(ctx, roomID)
	if err != nil {
		if errors.Is(err, ErrWebhookRoom) {
			return nil, ErrBridgeRoom
		}
		return nil, err
	}
	if room.Type != rooms.TypeSpaceText {
		return nil, ErrBridgeRoom
	}
	return room, nil
}

// UploadBridgeFile stores one file of a bridge send for the bridge (the uploader is the
// bridge's id), to be claimed by the message the same request creates.
func (s *Service) UploadBridgeFile(ctx context.Context, bridgeID, roomID int64, in *UploadAttachmentInput) (*Attachment, error) {
	return s.UploadWebhookFile(ctx, bridgeID, roomID, in)
}

// BridgeSend is one message a bridge's driver posts as a puppet.
type BridgeSend struct {
	BridgeID int64
	// DriverID is the bot driving the bridge: the message's sender.
	DriverID int64
	RoomID   int64
	// MessageID is assigned before the send: the external-id claim already names it.
	MessageID int64
	PuppetID  int64
	Content   string
	Embeds    []Embed
	// Attachments are ids of files UploadBridgeFile stored for this bridge in RoomID.
	Attachments []string
	Masquerade  Masquerade
	ReplyToID   *int64
	// ReplyPing notifies the replied-to message's author (reply_pings on, and the driver
	// asked for it). Nothing else a bridged message says ever notifies anyone.
	ReplyPing bool
}

// puppetSlowmode applies the room's slowmode to a puppet: no exemption (a puppet holds no
// role), its own window keyed by the puppet.
func (s *Service) puppetSlowmode(ctx context.Context, room *rooms.Room, puppetID int64) error {
	if room.SlowmodeSeconds <= 0 || s.redis == nil {
		return nil
	}
	key := "slow:" + strconv.FormatInt(room.ID, 10) + ":p" + strconv.FormatInt(puppetID, 10)
	window := time.Duration(room.SlowmodeSeconds) * time.Second
	set, err := s.redis.SetNX(ctx, key, "1", window).Result()
	if err != nil || set {
		return nil
	}
	retry, _ := s.redis.TTL(ctx, key).Result()
	if retry <= 0 {
		retry = window
	}
	return &SlowmodeError{RetryAfter: retry}
}

// puppetAutomod runs the space's content rules on what a puppet says, as for a member with no
// role: foreign invite links and repeated text (per puppet). The verification level does not
// apply (a puppet has no Strafe account to be young) and the mention cap cannot fire (a
// bridged message notifies nobody but a replied-to author).
func (s *Service) puppetAutomod(ctx context.Context, room *rooms.Room, puppetID int64, text string, countRepeat bool) error {
	if s.spaceAuth == nil || room.SpaceID == nil || strings.TrimSpace(text) == "" {
		return nil
	}
	p, err := s.spaceAuth.SendPolicy(ctx, *room.SpaceID, puppetID)
	if err != nil {
		logger.Err("messages", err, map[string]any{"stage": "puppet_policy", "space_id": *room.SpaceID})
		return nil
	}
	if p == nil || p.AutomodFlags == 0 {
		return nil
	}
	if err := s.enforceAutomodContent(ctx, room, p, text); err != nil {
		return err
	}
	if countRepeat && p.AutomodFlags&spaces.AutomodRepeatedMessages != 0 && s.repeatedMessage(ctx, puppetID, *room.SpaceID, text) {
		return &AutomodError{Rule: AutomodRuleRepeated}
	}
	return nil
}

// replyPingTarget is who a reply notifies: the parent's author when that is a person (not a
// webhook, a bridge or the system) and the parent is live in the same room.
func (s *Service) replyPingTarget(ctx context.Context, roomID int64, parentID *int64) int64 {
	if parentID == nil {
		return 0
	}
	p, err := s.repo.GetByID(ctx, roomID, *parentID)
	if err != nil || p == nil || (p.DeletedAt != nil && !p.DeletedAt.IsZero()) {
		return 0
	}
	if p.WebhookID != nil || p.SystemType != "" || p.SenderID == 0 {
		return 0
	}
	return p.SenderID
}

// CreateFromBridge posts a puppet's message. The bridge's driver, its permissions and the
// room's rules for a member with no roles (Send, Attach Files, Embed Links, the moderator
// block, rates) were checked by the webhooks service; slowmode and automod per puppet are
// applied here. Mentions never notify, except the replied-to author when ReplyPing is set.
func (s *Service) CreateFromBridge(ctx context.Context, in *BridgeSend) (*Message, error) {
	if in == nil || in.BridgeID == 0 || in.DriverID == 0 || in.PuppetID == 0 {
		return nil, ErrInvalidInput
	}
	if err := validateContent(in.Content, ""); err != nil {
		return nil, err
	}
	room, err := s.BridgeRoomOK(ctx, in.RoomID)
	if err != nil {
		return nil, err
	}
	if err := s.puppetSlowmode(ctx, room, in.PuppetID); err != nil {
		return nil, err
	}
	attachments, err := s.claimAttachments(ctx, in.BridgeID, room.ID, in.Attachments, false)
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
	if err := s.puppetAutomod(ctx, room, in.PuppetID, withEmbedsText(in.Content, embeds), true); err != nil {
		return nil, err
	}
	var mentions []int64
	if in.ReplyPing {
		if target := s.replyPingTarget(ctx, room.ID, in.ReplyToID); target != 0 && target != in.DriverID {
			mentions = []int64{target}
		}
	}
	participants := s.spaceParticipants(ctx, room, nil)
	bridgeID := in.BridgeID
	msgID := in.MessageID
	if msgID == 0 {
		msgID = id.Next()
	}
	m := &Message{
		RoomID:    room.ID,
		ID:        msgID,
		SenderID:  in.DriverID,
		WebhookID: &bridgeID,
		Plaintext: in.Content,
		ReplyToID: in.ReplyToID,
		Mentions:  mentions,
	}
	mq := in.Masquerade
	mq.Kind = MasqueradeBridge
	mq.Bridge = id.Format(in.BridgeID)
	mq.Puppet = id.Format(in.PuppetID)
	m.SetMasquerade(&mq)
	m.SetAttachments(attachments)
	m.SetEmbeds(embeds)
	if err := s.repo.Create(ctx, m); err != nil {
		return nil, err
	}
	s.warmEmbeds(m)
	s.claimUploads(ctx, room.ID, m.ID, attachments)
	_ = s.rooms.UpdateLastMessageID(ctx, room.ID, lastMessageParticipants(room, participants), m.ID)
	if notify := s.withoutIgnorers(ctx, in.DriverID, m.ID, resolveMentionNotifySet(in.DriverID, participants, mentions, false)); len(notify) > 0 {
		_ = s.rooms.IncrementMentionCounts(ctx, room.ID, notify)
	}
	s.pushMessage(ctx, room, m, participants, mentions, false, len(attachments))
	if s.redis != nil && s.cfg != nil {
		s.publishRoom(ctx, room, room.ID, "MESSAGE_CREATE", s.messageEventPayloadEnriched(ctx, m))
	}
	if s.federator != nil {
		s.federator.AfterMessageCreated(ctx, room.ID, participants, m)
	}
	if s.bridgeFeed != nil {
		s.bridgeFeed.MessageCreated(ctx, room, m)
	}
	return m, nil
}

// bridgeMessage loads a live message this bridge posted in roomID.
func (s *Service) bridgeMessage(ctx context.Context, bridgeID, roomID, msgID int64) (*rooms.Room, *Message, error) {
	room, err := s.BridgeRoomOK(ctx, roomID)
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
	if m == nil || (m.DeletedAt != nil && !m.DeletedAt.IsZero()) {
		return nil, nil, ErrMessageNotFound
	}
	if m.WebhookID == nil || *m.WebhookID != bridgeID {
		return nil, nil, ErrNotBridgeMessage
	}
	return room, m, nil
}

// GetBridgeMessage is a live message the bridge posted.
func (s *Service) GetBridgeMessage(ctx context.Context, bridgeID, roomID, msgID int64) (*Message, error) {
	_, m, err := s.bridgeMessage(ctx, bridgeID, roomID, msgID)
	return m, err
}

// GetRoomMessage is any live message of a room (a reply target, a reaction target, a message
// whose copy the driver reports), with no permission check: the caller has done that.
func (s *Service) GetRoomMessage(ctx context.Context, roomID, msgID int64) (*Message, error) {
	return s.getLiveMessage(ctx, roomID, msgID)
}

// MessageState is a message row whether or not it has been deleted (nil, false when there is
// none): what an idempotent bridge send needs to tell "already posted" from "never written".
func (s *Service) MessageState(ctx context.Context, roomID, msgID int64) (*Message, bool, error) {
	m, err := s.repo.GetByID(ctx, roomID, msgID)
	if err != nil || m == nil {
		return nil, false, err
	}
	return m, m.DeletedAt != nil && !m.DeletedAt.IsZero(), nil
}

// BridgeEdit is an edit by a bridge's driver of a message the bridge posted.
type BridgeEdit struct {
	BridgeID  int64
	RoomID    int64
	MessageID int64
	Content   *string
	Embeds    EmbedList
}

// EditBridgeMessage edits a bridged message. The identity (masquerade) never changes; the
// text is held to the automod content rules again; mentions stay as they were sent (an edit
// notifies nobody).
func (s *Service) EditBridgeMessage(ctx context.Context, in *BridgeEdit) (*Message, error) {
	room, m, err := s.bridgeMessage(ctx, in.BridgeID, in.RoomID, in.MessageID)
	if err != nil {
		return nil, err
	}
	updated := *m
	if in.Content != nil {
		if err := validateContent(*in.Content, ""); err != nil {
			return nil, err
		}
		updated.Plaintext = *in.Content
	}
	if in.Embeds.Set {
		embeds, err := NormalizeEmbeds(in.Embeds.List, m.Attachments())
		if err != nil {
			return nil, err
		}
		updated.SetEmbeds(embeds)
	}
	if strings.TrimSpace(updated.Plaintext) == "" && len(updated.Attachments()) == 0 && len(updated.Embeds()) == 0 {
		return nil, ErrEmptyMessage
	}
	puppet := int64(0)
	if q := m.Masquerade(); q != nil {
		puppet, _ = id.Parse(q.Puppet)
	}
	if err := s.puppetAutomod(ctx, room, puppet, withEmbedsText(updated.Plaintext, updated.Embeds()), false); err != nil {
		return nil, err
	}
	if err := s.repo.UpdateWebhookMessage(ctx, &updated); err != nil {
		return nil, err
	}
	if in.Embeds.Set {
		s.warmEmbeds(&updated)
	}
	if s.redis != nil && s.cfg != nil {
		s.publishRoom(ctx, room, room.ID, "MESSAGE_UPDATE", s.messageEventPayloadEnriched(ctx, &updated))
	}
	if s.federator != nil {
		s.federator.AfterMessageEdited(ctx, room.ID, nil, &updated)
	}
	if s.bridgeFeed != nil {
		s.bridgeFeed.MessageUpdated(ctx, room, &updated)
	}
	return &updated, nil
}

// DeleteBridgeMessage deletes a message the bridge posted, as its driver.
func (s *Service) DeleteBridgeMessage(ctx context.Context, bridgeID, driverID, roomID, msgID int64) error {
	room, m, err := s.bridgeMessage(ctx, bridgeID, roomID, msgID)
	if err != nil {
		return err
	}
	return s.removeMessage(ctx, room, roomID, nil, m, driverID)
}

// ReactAsPuppet adds (or, with remove, withdraws) a puppet's reaction. The reactor is the
// puppet's id. The webhooks service checked @everyone's Add Reactions and the emoji's
// origin.
func (s *Service) ReactAsPuppet(ctx context.Context, roomID, msgID int64, p PuppetRef, rawEmoji string, remove bool) ([]ReactionSummary, error) {
	emoji, err := ValidateReactionEmoji(rawEmoji)
	if err != nil {
		return nil, err
	}
	room, err := s.BridgeRoomOK(ctx, roomID)
	if err != nil {
		return nil, err
	}
	if _, err := s.getLiveMessage(ctx, roomID, msgID); err != nil {
		return nil, err
	}
	event := "MESSAGE_REACTION_ADD"
	if remove {
		event = "MESSAGE_REACTION_REMOVE"
		if err := s.repo.RemoveReaction(ctx, roomID, msgID, p.PuppetID, emoji); err != nil {
			return nil, err
		}
	} else {
		existing, added, err := s.addReactionRow(ctx, roomID, msgID, p.PuppetID, emoji, nil)
		if err != nil {
			return nil, err
		}
		if !added {
			return summarize(existing, p.PuppetID), nil
		}
	}
	s.publishPuppetReaction(ctx, room, event, roomID, msgID, p, emoji)
	if s.federator != nil {
		s.federator.AfterPuppetReaction(ctx, roomID, nil, msgID, p, emoji, remove)
	}
	if s.bridgeFeed != nil {
		s.bridgeFeed.ReactionChanged(ctx, room, msgID, p.PuppetID, emoji, &p, !remove)
	}
	rows, err := s.repo.ListReactions(ctx, roomID, msgID)
	if err != nil {
		return nil, err
	}
	return summarize(rows, p.PuppetID), nil
}

// ReactAsPuppetFederated applies a puppet's reaction relayed by the space's origin (the
// federation handler checked who sent it).
func (s *Service) ReactAsPuppetFederated(ctx context.Context, roomID, msgID int64, p PuppetRef, rawEmoji string, remove bool) error {
	emoji, err := ValidateReactionEmoji(rawEmoji)
	if err != nil {
		return err
	}
	if _, err := s.getLiveMessage(ctx, roomID, msgID); err != nil {
		return err
	}
	event := "MESSAGE_REACTION_ADD"
	if remove {
		event = "MESSAGE_REACTION_REMOVE"
		if err := s.repo.RemoveReaction(ctx, roomID, msgID, p.PuppetID, emoji); err != nil {
			return err
		}
	} else {
		_, added, err := s.addReactionRow(ctx, roomID, msgID, p.PuppetID, emoji, nil)
		if err != nil || !added {
			return err
		}
	}
	s.RememberPuppet(ctx, p)
	s.publishPuppetReaction(ctx, nil, event, roomID, msgID, p, emoji)
	return nil
}

// publishPuppetReaction is publishReaction with the puppet named, so a client renders the
// reactor without a user to look up.
func (s *Service) publishPuppetReaction(ctx context.Context, room *rooms.Room, event string, roomID, msgID int64, p PuppetRef, emoji string) {
	if s.redis == nil || s.cfg == nil {
		return
	}
	puppet := map[string]interface{}{
		"bridge_id": id.Format(p.BridgeID),
		"puppet_id": id.Format(p.PuppetID),
		"name":      p.Name,
		"avatar":    nil,
	}
	if a := s.mediaURL(p.Avatar); a != "" {
		puppet["avatar"] = a
	}
	if p.Platform != "" {
		puppet["platform"] = p.Platform
	}
	puppet["platform_name"] = PlatformLabel(p.Platform, p.PlatformName)
	s.publishRoom(ctx, room, roomID, event, map[string]interface{}{
		"room_id":    id.Format(roomID),
		"message_id": id.Format(msgID),
		"user_id":    id.Format(p.PuppetID),
		"emoji":      emoji,
		"puppet":     puppet,
	})
}

// remotePuppetTTL is how long a mirror remembers a bridged person of another instance's bridge
// (their name in its reactor lists): the origin forgets an idle one after the same time.
const remotePuppetTTL = 90 * 24 * time.Hour

func (s *Service) remotePuppetKey(puppetID int64) string {
	prefix := ""
	if s.cfg != nil {
		prefix = s.cfg.Database.Redis.CachePrefix
	}
	return prefix + "bridge:puppet:" + id.Format(puppetID)
}

// RememberPuppet records a bridged person this instance knows only from the relay (a mirror
// of a space whose bridges are on its origin), so a reactor list names them.
func (s *Service) RememberPuppet(ctx context.Context, p PuppetRef) {
	if s.redis == nil || p.PuppetID == 0 {
		return
	}
	if raw, err := json.Marshal(p); err == nil {
		_ = s.redis.Set(ctx, s.remotePuppetKey(p.PuppetID), string(raw), remotePuppetTTL).Err()
	}
}

// lookupPuppets names puppet ids: this instance's bridges' puppets, else the ones the relay
// told it about.
func (s *Service) lookupPuppets(ctx context.Context, ids []int64) map[int64]PuppetRef {
	found := map[int64]PuppetRef{}
	if s.puppets != nil {
		for k, v := range s.puppets.Puppets(ctx, ids) {
			found[k] = v
		}
	}
	if s.redis == nil {
		return found
	}
	for _, pid := range ids {
		if _, ok := found[pid]; ok {
			continue
		}
		raw, err := s.redis.Get(ctx, s.remotePuppetKey(pid)).Result()
		if err != nil {
			continue
		}
		var p PuppetRef
		if json.Unmarshal([]byte(raw), &p) == nil && p.PuppetID == pid {
			found[pid] = p
		}
	}
	return found
}

// puppetUsers replaces, in a reactor list, the placeholders of puppet ids (no user row) with
// the bridged person as a bot-flagged user, so the list never says "Deleted User" for them,
// and says which entries are puppets.
func (s *Service) puppetUsers(ctx context.Context, list []*auth.User) ([]*auth.User, map[int64]PuppetRef) {
	var ids []int64
	for _, u := range list {
		if u != nil && u.DeletedAt != nil && u.Username == "" {
			ids = append(ids, u.ID)
		}
	}
	if len(ids) == 0 {
		return list, nil
	}
	found := s.lookupPuppets(ctx, ids)
	for i, u := range list {
		if u == nil {
			continue
		}
		if p, ok := found[u.ID]; ok {
			list[i] = &auth.User{ID: p.PuppetID, Username: p.Name, DisplayName: p.Name, Avatar: s.mediaURL(p.Avatar), Bot: true}
		}
	}
	return list, found
}

// PuppetJSON is the `puppet` block a reactor entry for a bridged person carries.
func PuppetJSON(p PuppetRef) map[string]interface{} {
	out := map[string]interface{}{
		"bridge_id": id.Format(p.BridgeID),
		"puppet_id": id.Format(p.PuppetID),
		"platform":  p.Platform,
		// platform_name is the label a client shows ("Discord", "Mastodon").
		"platform_name": PlatformLabel(p.Platform, p.PlatformName),
	}
	return out
}

// PostBridgeNotice stores and announces a bridge notice in a room: a system message (no
// sender) of systemType ("bridge_created", "bridge_deleted") with payload, relayed like any.
func (s *Service) PostBridgeNotice(ctx context.Context, roomID int64, systemType string, payload map[string]string) (*Message, error) {
	room, err := s.rooms.GetByID(ctx, roomID)
	if err != nil {
		return nil, err
	}
	if room == nil {
		return nil, ErrRoomNotFound
	}
	raw, _ := json.Marshal(payload)
	notice := &Message{RoomID: room.ID, ID: id.Next(), SystemType: systemType, SystemPayload: string(raw)}
	if err := s.repo.Create(ctx, notice); err != nil {
		return nil, err
	}
	fanout := s.spaceParticipants(ctx, room, nil)
	_ = s.rooms.UpdateLastMessageID(ctx, room.ID, lastMessageParticipants(room, fanout), notice.ID)
	if s.redis != nil && s.cfg != nil {
		s.publishRoom(ctx, room, room.ID, "MESSAGE_CREATE", s.messageEventPayload(notice))
	}
	if s.federator != nil {
		s.federator.AfterMessageCreated(ctx, room.ID, nil, notice)
	}
	return notice, nil
}

// BridgeBacklog is the driver's catch-up read: up to limit messages after afterID, oldest
// first, as the driving bot may read them (View Room and Read Message History).
func (s *Service) BridgeBacklog(ctx context.Context, driverID, roomID, afterID int64, limit int) ([]Message, error) {
	msgs, _, err := s.ListAfterWithReactions(ctx, driverID, roomID, afterID, limit)
	return msgs, err
}

// bridgeAuthorJSON is the `author` of a bridged message, the shape old clients render: the
// puppet's id and name, bot: true and webhook: true. A client must not fold it into a user
// cache.
func (s *Service) bridgeAuthorJSON(m *Message, q *Masquerade) map[string]interface{} {
	name := q.Name
	if name == "" {
		name = "Bridged user"
	}
	pid := q.Puppet
	if pid == "" && m.WebhookID != nil {
		pid = id.Format(*m.WebhookID)
	}
	return map[string]interface{}{
		"id":           pid,
		"username":     name,
		"display_name": name,
		"avatar":       s.mediaURL(q.Avatar),
		"bot":          true,
		"system":       false,
		"webhook":      true,
		"public_flags": 0,
	}
}

// bridgeMasqueradeJSON adds the bridge block (and the lookalike) to a bridged message's
// masquerade. External user ids are never part of it.
func bridgeMasqueradeJSON(out map[string]interface{}, q *Masquerade) {
	b := map[string]interface{}{
		"id":            q.Bridge,
		"name":          q.WebhookName,
		"platform":      q.Platform,
		"platform_name": nil,
		"puppet_id":     q.Puppet,
		"external_bot":  q.ExternalBot,
		"profile_url":   nil,
	}
	if q.PlatformName != "" {
		b["platform_name"] = q.PlatformName
	}
	if q.ProfileURL != "" {
		b["profile_url"] = q.ProfileURL
	}
	out["bridge"] = b
	if q.Lookalike != nil && q.Lookalike.ID != "" {
		out["lookalike"] = map[string]interface{}{"id": q.Lookalike.ID, "username": q.Lookalike.Username}
	}
}
