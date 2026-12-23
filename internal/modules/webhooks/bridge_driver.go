package webhooks

import (
	"context"
	"errors"
	"sort"
	"strings"
	"time"

	"github.com/StrafeChat/equinox/internal/id"
	"github.com/StrafeChat/equinox/internal/logger"
	"github.com/StrafeChat/equinox/internal/modules/auth"
	"github.com/StrafeChat/equinox/internal/modules/messages"
	"github.com/StrafeChat/equinox/internal/modules/permissions"
	"github.com/StrafeChat/equinox/internal/modules/rooms"
)

// Driving a bridge: the bot that drives it posts as puppets (stable identities for the people
// on the other platform), edits, deletes and reacts by the other platform's ids, tells the
// server where it copied Strafe messages, and catches up after downtime. Every request is
// checked live: the caller is the bridge's bot, which still holds View, Send and Masquerade in
// the room (losing them pauses the bridge until it has them again), and a puppet is held to
// what a member with no roles may do there, as well as to the moderators' blocks.

// driven is a driver request's bridge after the checks every one makes.
type driven struct {
	b        *Webhook
	room     *rooms.Room
	driver   *auth.User
	perms    int64 // the driver's
	everyone int64 // a member with no roles': what a puppet may do
}

// drive authenticates a driver request. active: the request needs the bridge active (sends,
// edits, reactions); lookups, deletes and puppet management work on a paused one too.
func (s *Service) drive(ctx context.Context, actor *auth.User, bridgeID int64, active bool) (*driven, error) {
	if err := s.bridgesReady(); err != nil || s.bmsgs == nil {
		return nil, ErrBridgesUnavailable
	}
	b, room, err := s.loadBridge(ctx, bridgeID)
	if err != nil {
		return nil, err
	}
	if !isDriver(actor, b) {
		return nil, ErrNotDriver
	}
	if room.E2EEOn() {
		return nil, messages.ErrWebhookEncrypted
	}
	perms, err := s.has(ctx, actor.ID, room, permissions.PermViewRoom, permissions.PermSendMessages, permissions.PermMasquerade)
	if err != nil {
		var pe *PermissionError
		if errors.As(err, &pe) && b.State == StateActive {
			s.setState(ctx, b, StatePaused, ReasonDriverLost)
		}
		return nil, err
	}
	if b.State == StatePaused && b.StateReason == ReasonDriverLost {
		// It holds them again: back to work, unless the room meanwhile became private.
		if open, _ := s.bsp.RoomAudience(ctx, b.SpaceID, b.RoomID); !open && !b.BridgeSettings().PrivateAck {
			s.setState(ctx, b, StatePaused, ReasonBecamePrivate)
		} else {
			s.setState(ctx, b, StateActive, "")
		}
	}
	if active && b.State != StateActive {
		return nil, &InactiveError{State: b.State, Reason: b.StateReason}
	}
	everyone, err := s.bsp.EveryoneRoomPermissions(ctx, b.SpaceID, b.RoomID)
	if err != nil {
		return nil, err
	}
	return &driven{b: b, room: room, driver: actor, perms: perms, everyone: everyone}, nil
}

// puppetMay: both a member with no roles and the driver hold bit (a puppet can do no more
// than either).
func (d *driven) puppetMay(bit int64) error {
	if !permissions.Has(d.everyone, bit) || !permissions.Has(d.perms, bit) {
		return &PermissionError{Permission: permName(bit)}
	}
	return nil
}

// ---- budgets ------------------------------------------------------------------------------

func (s *Service) sendBudget(ctx context.Context, b *Webhook) error {
	if ok, _, retry := s.lim.hit(ctx, "br:s:"+id.Format(b.ID), s.cfg.BridgeRate); !ok {
		return &RateLimitError{RetryAfter: retry, Scope: "bridge", Limit: s.cfg.BridgeRate.Max}
	}
	if ok, _, retry := s.lim.hit(ctx, "wh:room:"+id.Format(b.RoomID), s.cfg.RoomRate); !ok {
		return &RateLimitError{RetryAfter: retry, Scope: "room", Limit: s.cfg.RoomRate.Max}
	}
	return nil
}

func (s *Service) actionBudget(ctx context.Context, b *Webhook) error {
	if ok, _, retry := s.lim.hit(ctx, "br:a:"+id.Format(b.ID), s.cfg.BridgeActionRate); !ok {
		return &RateLimitError{RetryAfter: retry, Scope: "bridge", Limit: s.cfg.BridgeActionRate.Max}
	}
	return nil
}

func (s *Service) puppetBudget(ctx context.Context, puppetID int64) error {
	if ok, _, retry := s.lim.hit(ctx, "br:p:"+id.Format(puppetID), s.cfg.PuppetRate); !ok {
		return &RateLimitError{RetryAfter: retry, Scope: "puppet", Limit: s.cfg.PuppetRate.Max}
	}
	return nil
}

// ---- ids ------------------------------------------------------------------------------------

// validExternalID: 1-max printable ASCII characters, no spaces.
func validExternalID(v string, max int) bool {
	if v == "" || len(v) > max {
		return false
	}
	for i := 0; i < len(v); i++ {
		if v[i] < 0x21 || v[i] > 0x7e {
			return false
		}
	}
	return true
}

func checkExternalMessage(ext string, part int) error {
	if !validExternalID(ext, MaxExternalMessageID) {
		return ErrInvalidExternalID
	}
	if part < 0 || part >= MaxParts {
		return ErrInvalidPart
	}
	return nil
}

// snowflakeAge is how long ago a snowflake id was minted.
func snowflakeAge(v int64, now time.Time) time.Duration {
	const epoch = 1288834974657 // bwmarrin/snowflake's default epoch (ms)
	ms := (v >> 22) + epoch
	return now.Sub(time.UnixMilli(ms))
}

// ---- puppets ---------------------------------------------------------------------------------

// ExternalUser is the person on the other platform a send (or a reaction) is from. Name may
// be left out for a puppet the bridge already has (its last-known name is used); AvatarURL nil
// keeps the last-known avatar, "" clears it.
type ExternalUser struct {
	ID         string  `json:"id"`
	Name       string  `json:"name"`
	AvatarURL  *string `json:"avatar_url"`
	Colour     *int    `json:"colour"`
	Bot        *bool   `json:"bot"`
	ProfileURL *string `json:"profile_url"`
}

// puppetFor is the puppet a send speaks as: minted on first sight of an external user, its
// last-known identity updated on later sends (renewing how long it is remembered). The name is
// held to the masquerade rules with a puppet's length; a name matching an ordinary member's
// records that member, for "Not the Strafe account @x".
func (s *Service) puppetFor(ctx context.Context, b *Webhook, xu *ExternalUser, attachment func(string) (string, bool)) (*Puppet, error) {
	if xu == nil || !validExternalID(xu.ID, MaxExternalUserID) {
		return nil, ErrInvalidExternalUser
	}
	p, err := s.store.GetPuppet(ctx, b.ID, xu.ID)
	if err != nil {
		return nil, err
	}
	now := s.now()
	fresh := p == nil
	if fresh {
		if strings.TrimSpace(xu.Name) == "" {
			return nil, ErrInvalidExternalUser
		}
		p = &Puppet{BridgeID: b.ID, ExternalUserID: xu.ID, PuppetID: id.Next()}
	}
	changed := fresh
	if strings.TrimSpace(xu.Name) != "" {
		name, err := s.checkNameMax(ctx, b.SpaceID, xu.Name, MaxPuppetNameRunes)
		if err != nil {
			return nil, err
		}
		if name != p.Name {
			p.Name, changed = name, true
			p.LookalikeID, p.LookalikeName = 0, ""
			if uid, handle, ok := s.bsp.MemberNamed(ctx, b.SpaceID, name); ok {
				p.LookalikeID, p.LookalikeName = uid, handle
			}
		}
	}
	if xu.AvatarURL != nil {
		avatar := strings.TrimSpace(*xu.AvatarURL)
		switch {
		case avatar == "":
		case strings.HasPrefix(avatar, "attachment://"):
			url, ok := attachment(strings.TrimPrefix(avatar, "attachment://"))
			if !ok {
				return nil, ErrInvalidAvatar
			}
			avatar = url
		case !validAvatarURL(avatar):
			return nil, ErrInvalidAvatar
		}
		if avatar != p.Avatar {
			p.Avatar, changed = avatar, true
		}
	}
	if xu.ProfileURL != nil {
		pu := strings.TrimSpace(*xu.ProfileURL)
		if pu != "" && !validHTTPSURL(pu, MaxProfileURL) {
			return nil, ErrInvalidProfileURL
		}
		if pu != p.ProfileURL {
			p.ProfileURL, changed = pu, true
		}
	}
	if xu.Bot != nil && *xu.Bot != p.Bot {
		p.Bot, changed = *xu.Bot, true
	}
	// Rewrite on a change, and at most daily otherwise: the write renews the row's TTL.
	if changed || now.Sub(p.LastSeenAt) > 24*time.Hour {
		p.LastSeenAt = now
		if err := s.store.PutPuppet(ctx, p, s.cfg.PuppetTTL); err != nil {
			return nil, err
		}
	}
	return p, nil
}

// blocked reports whether moderators blocked an external user from the bridge.
func (s *Service) blocked(ctx context.Context, bridgeID int64, externalUserID string) (bool, error) {
	bl, err := s.store.GetBlock(ctx, bridgeID, externalUserID)
	return bl != nil, err
}

// puppetBlocked is blocked for a puppet known by id (a bridged message's), falling back to the
// block list when the puppet itself has been forgotten.
func (s *Service) puppetBlocked(ctx context.Context, bridgeID, puppetID int64) bool {
	if puppetID == 0 {
		return false
	}
	if p, err := s.store.GetPuppetByID(ctx, puppetID); err == nil && p != nil {
		ok, _ := s.blocked(ctx, bridgeID, p.ExternalUserID)
		return ok
	}
	list, err := s.store.ListBlocks(ctx, bridgeID, maxBlocksListed)
	if err != nil {
		return false
	}
	for _, bl := range list {
		if bl.PuppetID == puppetID {
			return true
		}
	}
	return false
}

// ---- sending -----------------------------------------------------------------------------------

// ReplyRef is what a bridged message replies to: a message this bridge posted or copied (by
// the other platform's id), or any message of the room (by its Strafe id).
type ReplyRef struct {
	ExternalMessageID string `json:"external_message_id"`
	Part              *int   `json:"part"`
	MessageID         string `json:"message_id"`
}

// BridgeSendInput is POST /bridges/:id/messages.
type BridgeSendInput struct {
	ExternalUser      ExternalUser
	ExternalMessageID string
	Part              int
	Content           string
	Embeds            []messages.Embed
	ReplyTo           *ReplyRef
	// RepliedUser is allowed_mentions.replied_user: nil (no allowed_mentions) pings the
	// replied-to person, as a reply does; false does not. Only with the bridge's reply_pings.
	RepliedUser *bool
	Files       []File
}

// BridgeSendResult is a send's answer.
type BridgeSendResult struct {
	Message      *messages.Message
	PuppetID     int64
	Duplicate    bool
	Deleted      bool // a duplicate whose message has since been deleted
	ReplyDropped bool
}

// sendInProgressWindow is how long an unfinished claim of an external id blocks a retry;
// after it, the claim is taken to be a send that failed half way.
const sendInProgressWindow = time.Minute

// claim takes (bridge, external id, part) for a new message, or finds what already holds it.
func (s *Service) claim(ctx context.Context, e *MapEntry) (dup *messages.Message, deleted bool, err error) {
	for attempt := 0; attempt < 2; attempt++ {
		existing, ok, err := s.store.ClaimMap(ctx, e, s.cfg.MapTTL)
		if err != nil {
			return nil, false, err
		}
		if ok {
			return nil, false, nil
		}
		if existing.Direction == DirectionOutbound {
			return nil, false, ErrExternalConflict
		}
		m, gone, err := s.bmsgs.MessageState(ctx, existing.RoomID, existing.MessageID)
		if err != nil {
			return nil, false, err
		}
		if m != nil {
			return m, gone, nil
		}
		if snowflakeAge(existing.MessageID, s.now()) < sendInProgressWindow {
			return nil, false, ErrSendInProgress
		}
		// A claim whose message never got written (the send failed half way): take it over.
		if err := s.store.ReleaseMap(ctx, e.BridgeID, e.ExternalMessageID, e.Part); err != nil {
			return nil, false, err
		}
	}
	return nil, false, ErrSendInProgress
}

// resolveReply finds the message a bridged message replies to, in the bridge's room.
func (s *Service) resolveReply(ctx context.Context, d *driven, r *ReplyRef) *int64 {
	if r == nil {
		return nil
	}
	var target int64
	switch {
	case strings.TrimSpace(r.MessageID) != "":
		v, err := id.Parse(strings.TrimSpace(r.MessageID))
		if err != nil {
			return nil
		}
		target = v
	case r.ExternalMessageID != "":
		entries, err := s.store.LookupExternal(ctx, d.b.ID, r.ExternalMessageID)
		if err != nil || len(entries) == 0 {
			return nil
		}
		sort.Slice(entries, func(i, j int) bool { return entries[i].Part < entries[j].Part })
		pick := entries[0]
		if r.Part != nil {
			found := false
			for _, e := range entries {
				if e.Part == *r.Part {
					pick, found = e, true
				}
			}
			if !found {
				return nil
			}
		}
		if pick.RoomID != d.b.RoomID {
			return nil
		}
		target = pick.MessageID
	default:
		return nil
	}
	if m, err := s.bmsgs.GetRoomMessage(ctx, d.b.RoomID, target); err != nil || m == nil {
		return nil
	}
	return &target
}

// Send posts a puppet's message (idempotent on the external message id and part).
func (s *Service) Send(ctx context.Context, actor *auth.User, bridgeID int64, in BridgeSendInput) (*BridgeSendResult, error) {
	d, err := s.drive(ctx, actor, bridgeID, true)
	if err != nil {
		return nil, err
	}
	b := d.b
	if err := checkExternalMessage(in.ExternalMessageID, in.Part); err != nil {
		return nil, err
	}
	if !validExternalID(in.ExternalUser.ID, MaxExternalUserID) {
		return nil, ErrInvalidExternalUser
	}
	if !permissions.Has(d.everyone, permissions.PermSendMessages) {
		return nil, ErrPuppetCannotSend
	}
	if len(in.Files) > 0 {
		if err := d.puppetMay(permissions.PermAttachFiles); err != nil {
			return nil, err
		}
	}
	if len(in.Embeds) > 0 {
		if err := d.puppetMay(permissions.PermEmbedLinks); err != nil {
			return nil, err
		}
	}
	if strings.TrimSpace(in.Content) == "" && len(in.Embeds) == 0 && len(in.Files) == 0 {
		return nil, messages.ErrEmptyMessage
	}
	if len(in.Files) > MaxFiles {
		return nil, messages.ErrTooManyAttachments
	}
	if blocked, err := s.blocked(ctx, b.ID, in.ExternalUser.ID); err != nil {
		return nil, err
	} else if blocked {
		return nil, ErrPuppetBlocked
	}
	// A retry of something already posted answers with it before any budget is spent.
	if entries, err := s.store.LookupExternal(ctx, b.ID, in.ExternalMessageID); err == nil {
		for _, e := range entries {
			if e.Part != in.Part || e.Direction != DirectionInbound {
				continue
			}
			if m, gone, err := s.bmsgs.MessageState(ctx, e.RoomID, e.MessageID); err == nil && m != nil {
				return &BridgeSendResult{Message: m, PuppetID: e.PuppetID, Duplicate: true, Deleted: gone}, nil
			}
		}
	}
	if err := s.sendBudget(ctx, b); err != nil {
		return nil, err
	}
	// Files are stored before the puppet is resolved: an avatar may be attachment://.
	var uploaded []*messages.Attachment
	if len(in.Files) > 0 {
		for _, f := range in.Files {
			r, err := f.Open()
			if err != nil {
				return nil, messages.ErrInvalidInput
			}
			att, err := s.bmsgs.UploadBridgeFile(ctx, b.ID, b.RoomID, &messages.UploadAttachmentInput{
				Filename: f.Filename, ContentType: f.ContentType, Size: f.Size, Width: f.Width, Height: f.Height, Body: r,
			})
			_ = r.Close()
			if err != nil {
				return nil, err
			}
			uploaded = append(uploaded, att)
		}
	}
	byName := func(name string) (string, bool) {
		for _, a := range uploaded {
			if a.Filename == name && a.URL != "" {
				return a.URL, true
			}
		}
		return "", false
	}
	p, err := s.puppetFor(ctx, b, &in.ExternalUser, byName)
	if err != nil {
		return nil, err
	}
	if err := s.puppetBudget(ctx, p.PuppetID); err != nil {
		return nil, err
	}
	msgID := id.Next()
	entry := &MapEntry{BridgeID: b.ID, ExternalMessageID: in.ExternalMessageID, Part: in.Part, RoomID: b.RoomID,
		MessageID: msgID, Direction: DirectionInbound, PuppetID: p.PuppetID}
	dup, gone, err := s.claim(ctx, entry)
	if err != nil {
		return nil, err
	}
	if dup != nil {
		return &BridgeSendResult{Message: dup, PuppetID: p.PuppetID, Duplicate: true, Deleted: gone}, nil
	}
	res := &BridgeSendResult{PuppetID: p.PuppetID}
	replyID := s.resolveReply(ctx, d, in.ReplyTo)
	res.ReplyDropped = in.ReplyTo != nil && replyID == nil
	st := b.BridgeSettings()
	mq := messages.Masquerade{
		Name: p.Name, Avatar: p.Avatar, WebhookName: b.Name, Platform: b.Platform, PlatformName: b.PlatformName,
		ExternalBot: p.Bot,
	}
	if st.AllowColour && in.ExternalUser.Colour != nil && *in.ExternalUser.Colour >= 0 && *in.ExternalUser.Colour <= 0xFFFFFF {
		c := *in.ExternalUser.Colour
		mq.Colour = &c
	}
	if st.ShowProfileLinks && p.ProfileURL != "" {
		mq.ProfileURL = p.ProfileURL
	}
	if p.LookalikeID != 0 {
		mq.Lookalike = &messages.Lookalike{ID: id.Format(p.LookalikeID), Username: p.LookalikeName}
	}
	ids := make([]string, 0, len(uploaded))
	for _, a := range uploaded {
		ids = append(ids, a.ID)
	}
	m, err := s.bmsgs.CreateFromBridge(ctx, &messages.BridgeSend{
		BridgeID: b.ID, DriverID: d.driver.ID, RoomID: b.RoomID, MessageID: msgID, PuppetID: p.PuppetID,
		Content: in.Content, Embeds: in.Embeds, Attachments: ids, Masquerade: mq, ReplyToID: replyID,
		ReplyPing: st.ReplyPings && (in.RepliedUser == nil || *in.RepliedUser),
	})
	if err != nil {
		_ = s.store.ReleaseMap(ctx, b.ID, in.ExternalMessageID, in.Part)
		return nil, err
	}
	if err := s.store.IndexMap(ctx, entry, s.cfg.MapTTL); err != nil {
		// The message is posted and the claim holds; only the reverse lookups are missing.
		logger.Err("webhooks", err, map[string]any{"bridge_id": b.ID, "step": "index map"})
	}
	s.touch(ctx, b)
	res.Message = m
	return res, nil
}

// ---- by external id --------------------------------------------------------------------------

// MessageRef names a message a driver acts on: by the other platform's id (and part), or by
// its Strafe id.
type MessageRef struct {
	External  string
	Part      *int
	MessageID int64
}

// ownTargets is the messages a ref names that this bridge posted (every part of an external
// id unless one is named).
func (s *Service) ownTargets(ctx context.Context, d *driven, ref MessageRef) ([]int64, error) {
	if ref.External == "" {
		if _, err := s.bmsgs.GetBridgeMessage(ctx, d.b.ID, d.b.RoomID, ref.MessageID); err != nil {
			return nil, err
		}
		return []int64{ref.MessageID}, nil
	}
	if !validExternalID(ref.External, MaxExternalMessageID) {
		return nil, ErrUnknownExternal
	}
	entries, err := s.store.LookupExternal(ctx, d.b.ID, ref.External)
	if err != nil {
		return nil, err
	}
	sort.Slice(entries, func(i, j int) bool { return entries[i].Part < entries[j].Part })
	var out []int64
	for _, e := range entries {
		if e.Direction != DirectionInbound || e.RoomID != d.b.RoomID || (ref.Part != nil && e.Part != *ref.Part) {
			continue
		}
		out = append(out, e.MessageID)
	}
	if len(out) == 0 {
		return nil, ErrUnknownExternal
	}
	return out, nil
}

// anyTarget is the one message a ref names, posted by this bridge or not (reactions, copies).
func (s *Service) anyTarget(ctx context.Context, d *driven, ref MessageRef) (int64, error) {
	if ref.External == "" {
		if _, err := s.bmsgs.GetRoomMessage(ctx, d.b.RoomID, ref.MessageID); err != nil {
			return 0, err
		}
		return ref.MessageID, nil
	}
	entries, err := s.store.LookupExternal(ctx, d.b.ID, ref.External)
	if err != nil {
		return 0, err
	}
	sort.Slice(entries, func(i, j int) bool { return entries[i].Part < entries[j].Part })
	for _, e := range entries {
		if e.RoomID == d.b.RoomID && (ref.Part == nil || e.Part == *ref.Part) {
			return e.MessageID, nil
		}
	}
	return 0, ErrUnknownExternal
}

// BridgeEditInput is PATCH /bridges/:id/messages/{external/:ext | :message_id}.
type BridgeEditInput struct {
	Content *string
	Embeds  messages.EmbedList
}

// Edit edits a message the bridge posted (one part: part 0 unless the ref names one).
func (s *Service) Edit(ctx context.Context, actor *auth.User, bridgeID int64, ref MessageRef, in BridgeEditInput) (*messages.Message, error) {
	d, err := s.drive(ctx, actor, bridgeID, true)
	if err != nil {
		return nil, err
	}
	if in.Embeds.Set && len(in.Embeds.List) > 0 {
		if err := d.puppetMay(permissions.PermEmbedLinks); err != nil {
			return nil, err
		}
	}
	if ref.External != "" && ref.Part == nil {
		zero := 0
		ref.Part = &zero
	}
	targets, err := s.ownTargets(ctx, d, ref)
	if err != nil {
		return nil, err
	}
	m, err := s.bmsgs.GetBridgeMessage(ctx, d.b.ID, d.b.RoomID, targets[0])
	if err != nil {
		return nil, err
	}
	if q := m.Masquerade(); q != nil {
		if pid, _ := id.Parse(q.Puppet); s.puppetBlocked(ctx, d.b.ID, pid) {
			return nil, ErrPuppetBlocked
		}
	}
	if err := s.actionBudget(ctx, d.b); err != nil {
		return nil, err
	}
	return s.bmsgs.EditBridgeMessage(ctx, &messages.BridgeEdit{BridgeID: d.b.ID, RoomID: d.b.RoomID, MessageID: targets[0], Content: in.Content, Embeds: in.Embeds})
}

// DeleteBridged deletes messages the bridge posted (every part unless the ref names one).
func (s *Service) DeleteBridged(ctx context.Context, actor *auth.User, bridgeID int64, ref MessageRef) error {
	d, err := s.drive(ctx, actor, bridgeID, false)
	if err != nil {
		return err
	}
	targets, err := s.ownTargets(ctx, d, ref)
	if err != nil {
		return err
	}
	if err := s.actionBudget(ctx, d.b); err != nil {
		return err
	}
	deleted := 0
	for _, mid := range targets {
		err := s.bmsgs.DeleteBridgeMessage(ctx, d.b.ID, d.driver.ID, d.b.RoomID, mid)
		switch {
		case err == nil:
			deleted++
		case errors.Is(err, messages.ErrMessageNotFound):
		default:
			return err
		}
	}
	if deleted == 0 {
		return messages.ErrMessageNotFound
	}
	return nil
}

// ReactInput is a puppet's reaction: the emoji, the external user reacting, and (for one the
// bridge has not seen yet) who they are.
type ReactInput struct {
	Emoji          string
	ExternalUserID string
	ExternalUser   *ExternalUser
	Remove         bool
}

// React adds or withdraws a puppet's reaction to a message of the bridge's room. It follows a
// member with no roles' Add Reactions; custom emoji must be the space's own.
func (s *Service) React(ctx context.Context, actor *auth.User, bridgeID int64, ref MessageRef, in ReactInput) ([]messages.ReactionSummary, error) {
	d, err := s.drive(ctx, actor, bridgeID, true)
	if err != nil {
		return nil, err
	}
	if !in.Remove {
		if err := d.puppetMay(permissions.PermAddReactions); err != nil {
			return nil, err
		}
	}
	emoji, err := messages.ValidateReactionEmoji(in.Emoji)
	if err != nil {
		return nil, err
	}
	if strings.HasPrefix(emoji, "custom:") {
		eid, err := id.Parse(strings.TrimPrefix(emoji, "custom:"))
		if err != nil {
			return nil, messages.ErrInvalidReaction
		}
		ref, err := s.bsp.EmojiRefByID(ctx, eid)
		if err != nil || ref == nil || ref.SpaceID != d.b.SpaceID {
			return nil, ErrExternalEmoji
		}
	}
	if !validExternalID(in.ExternalUserID, MaxExternalUserID) {
		return nil, ErrInvalidExternalUser
	}
	if blocked, err := s.blocked(ctx, d.b.ID, in.ExternalUserID); err != nil {
		return nil, err
	} else if blocked {
		return nil, ErrPuppetBlocked
	}
	msgID, err := s.anyTarget(ctx, d, ref)
	if err != nil {
		return nil, err
	}
	var p *Puppet
	if in.ExternalUser != nil {
		xu := *in.ExternalUser
		xu.ID = in.ExternalUserID
		if p, err = s.puppetFor(ctx, d.b, &xu, func(string) (string, bool) { return "", false }); err != nil {
			return nil, err
		}
	} else if p, err = s.store.GetPuppet(ctx, d.b.ID, in.ExternalUserID); err != nil {
		return nil, err
	}
	if p == nil {
		return nil, ErrUnknownPuppet
	}
	if err := s.actionBudget(ctx, d.b); err != nil {
		return nil, err
	}
	return s.bmsgs.ReactAsPuppet(ctx, d.b.RoomID, msgID, messages.PuppetRef{
		BridgeID: d.b.ID, PuppetID: p.PuppetID, Name: p.Name, Avatar: p.Avatar, Platform: d.b.Platform, PlatformName: d.b.PlatformName,
	}, emoji, in.Remove)
}

// LinkCopy records where the driver copied a Strafe message on its platform (PUT
// /bridges/:id/messages/:message_id/external): replies there to the copy resolve, and the
// message's edits, deletions and reactions reach the feed with the external id.
func (s *Service) LinkCopy(ctx context.Context, actor *auth.User, bridgeID, msgID int64, ext string, part int) error {
	d, err := s.drive(ctx, actor, bridgeID, false)
	if err != nil {
		return err
	}
	if err := checkExternalMessage(ext, part); err != nil {
		return err
	}
	m, err := s.bmsgs.GetRoomMessage(ctx, d.b.RoomID, msgID)
	if err != nil {
		return err
	}
	if m.WebhookID != nil && *m.WebhookID == d.b.ID {
		return ErrExternalConflict // the bridge's own message already maps to its source
	}
	author := m.SenderID
	if m.IsWebhookMessage() || m.SystemType != "" {
		author = 0
	}
	entry := &MapEntry{BridgeID: d.b.ID, ExternalMessageID: ext, Part: part, RoomID: d.b.RoomID, MessageID: msgID,
		Direction: DirectionOutbound, UserID: author}
	existing, ok, err := s.store.ClaimMap(ctx, entry, s.cfg.MapTTL)
	if err != nil {
		return err
	}
	if !ok {
		if existing.MessageID == msgID && existing.Direction == DirectionOutbound {
			return nil // said twice
		}
		return ErrExternalConflict
	}
	return s.store.IndexMap(ctx, entry, s.cfg.MapTTL)
}

// ExternalLookup is GET /bridges/:id/messages/external/:ext: the Strafe message(s) an
// external id maps to.
func (s *Service) ExternalLookup(ctx context.Context, actor *auth.User, bridgeID int64, ext string) ([]MapEntry, error) {
	d, err := s.drive(ctx, actor, bridgeID, false)
	if err != nil {
		return nil, err
	}
	if !validExternalID(ext, MaxExternalMessageID) {
		return nil, ErrUnknownExternal
	}
	entries, err := s.store.LookupExternal(ctx, d.b.ID, ext)
	if err != nil {
		return nil, err
	}
	if len(entries) == 0 {
		return nil, ErrUnknownExternal
	}
	sort.Slice(entries, func(i, j int) bool { return entries[i].Part < entries[j].Part })
	return entries, nil
}

// MessageLookup is GET /bridges/:id/messages/:message_id/external: where a message's copies
// (or sources) are on the platform.
func (s *Service) MessageLookup(ctx context.Context, actor *auth.User, bridgeID, msgID int64) ([]MapEntry, error) {
	d, err := s.drive(ctx, actor, bridgeID, false)
	if err != nil {
		return nil, err
	}
	all, err := s.store.LookupMessage(ctx, d.b.RoomID, msgID)
	if err != nil {
		return nil, err
	}
	mine := entriesFor(all, d.b.ID)
	for i := range mine {
		if full, err := s.store.LookupExternal(ctx, d.b.ID, mine[i].ExternalMessageID); err == nil {
			for _, e := range full {
				if e.Part == mine[i].Part && e.MessageID == msgID {
					mine[i].Direction = e.Direction
				}
			}
		}
	}
	return mine, nil
}

// ---- puppets as the driver manages them -------------------------------------------------------

// GetPuppet is a puppet of the bridge, by external user id.
func (s *Service) GetPuppet(ctx context.Context, actor *auth.User, bridgeID int64, ext string) (*Puppet, bool, error) {
	d, err := s.drive(ctx, actor, bridgeID, false)
	if err != nil {
		return nil, false, err
	}
	p, err := s.store.GetPuppet(ctx, d.b.ID, ext)
	if err != nil {
		return nil, false, err
	}
	if p == nil {
		return nil, false, ErrUnknownPuppet
	}
	blocked, _ := s.blocked(ctx, d.b.ID, ext)
	return p, blocked, nil
}

// PatchPuppet updates a puppet's identity without a message (future messages only).
func (s *Service) PatchPuppet(ctx context.Context, actor *auth.User, bridgeID int64, ext string, xu ExternalUser) (*Puppet, bool, error) {
	d, err := s.drive(ctx, actor, bridgeID, false)
	if err != nil {
		return nil, false, err
	}
	cur, err := s.store.GetPuppet(ctx, d.b.ID, ext)
	if err != nil {
		return nil, false, err
	}
	if cur == nil {
		return nil, false, ErrUnknownPuppet
	}
	xu.ID = ext
	p, err := s.puppetFor(ctx, d.b, &xu, func(string) (string, bool) { return "", false })
	if err != nil {
		return nil, false, err
	}
	blocked, _ := s.blocked(ctx, d.b.ID, ext)
	return p, blocked, nil
}

// ForgetPuppet forgets a bridged person now (a privacy request on their platform): the puppet
// and its map entries go; its messages stay with the name they were posted under. A block
// stays (it is by external id).
func (s *Service) ForgetPuppet(ctx context.Context, actor *auth.User, bridgeID int64, ext string) error {
	d, err := s.drive(ctx, actor, bridgeID, false)
	if err != nil {
		return err
	}
	p, err := s.store.GetPuppet(ctx, d.b.ID, ext)
	if err != nil {
		return err
	}
	if p == nil {
		return ErrUnknownPuppet
	}
	if err := s.store.DeletePuppetMap(ctx, d.b.ID, p.PuppetID); err != nil {
		return err
	}
	return s.store.DeletePuppet(ctx, p)
}

// ---- catching up -------------------------------------------------------------------------------

// Backlog is GET /bridges/:id/messages: the feed's BRIDGE_MESSAGE_CREATE payloads after a
// message, oldest first, never from before the bridge existed, as the driving bot may read
// the room (Read Message History). A full page advances to the last scanned
// message even when consent filtering removes every payload.
func (s *Service) Backlog(ctx context.Context, actor *auth.User, bridgeID, after int64, limit int) ([]map[string]interface{}, int64, error) {
	d, err := s.drive(ctx, actor, bridgeID, true)
	if err != nil {
		return nil, 0, err
	}
	if limit <= 0 || limit > maxBacklog {
		limit = maxBacklog
	}
	if after < d.b.ID {
		after = d.b.ID
	}
	msgs, err := s.bmsgs.BridgeBacklog(ctx, d.driver.ID, d.b.RoomID, after, limit)
	if err != nil {
		return nil, 0, err
	}
	c := newFeedCache()
	out := make([]map[string]interface{}, 0, len(msgs))
	for i := range msgs {
		m := &msgs[i]
		if !s.feedable(ctx, c, d.b, m) {
			continue
		}
		out = append(out, s.messagePayload(ctx, c, d.b, m, s.bmsgs.MessageJSON(ctx, m, nil)))
	}
	var next int64
	if len(msgs) == limit {
		next = msgs[len(msgs)-1].ID
	}
	return out, next, nil
}
