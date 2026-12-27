package messages

import (
	"context"
	"encoding/json"
	"errors"
	"regexp"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/StrafeChat/equinox/internal/id"
	"github.com/StrafeChat/equinox/internal/modules/permissions"
	"github.com/StrafeChat/equinox/internal/modules/rooms"
)

// Forwarding (Discord's message forwarding) and the reference a published copy carries.
//
// A forward is a message whose content is an immutable copy of another message - the
// snapshot - and nothing of its own: the text, files and embeds as they were, when it was
// written and last edited, never who wrote it (Discord leaves the author out too). A comment
// goes in a separate message. Into a plaintext room the server builds the snapshot from the
// source the sender can read, so nobody can put words in a message that never said them; an
// end-to-end encrypted source can only go into an encrypted room, where the client carries the
// snapshot inside the ciphertext and the server sees nothing. Files are not copied: the
// snapshot names the source's, so deleting the source deletes them (deleted uploads are gone).

// Message flags (Discord's numbering).
const (
	// FlagPublished: an announcement room's message that was published to its followers.
	FlagPublished = 1 << 0
	// FlagIsCrosspost: a published copy, posted in a following room.
	FlagIsCrosspost = 1 << 1
	// FlagSilent: a webhook posted it without notifying anyone (Discord's
	// SUPPRESS_NOTIFICATIONS): no mention badges, no push. See Message.Silent.
	FlagSilent = 1 << 12
	// FlagHasSnapshot: a forward.
	FlagHasSnapshot = 1 << 14
	// FlagWithheld: written by a bot of another instance that this one's administrators
	// blocked, and shown without its content. Never stored and never taken from a peer.
	FlagWithheld = 1 << 20
	// FlagAnswer: a bot's answer to an interaction, the one message an end-to-end encrypted
	// room keeps in the clear (answer.go). Set by the server only, and not shown to clients.
	FlagAnswer = 1 << 21
	// FlagMentionHere: the message's mention_everyone is an @here (mention_here.go). Clients
	// get it as mention_here.
	FlagMentionHere = 1 << 22
	// storedFlags are the flags a message may carry; anything else on the wire is dropped.
	storedFlags = FlagPublished | FlagIsCrosspost | FlagSilent | FlagHasSnapshot | FlagAnswer | FlagMentionHere
)

// Reference types (Discord's message_reference.type).
const (
	RefTypeDefault = 0 // a published copy's original
	RefTypeForward = 1
)

// Reference is a message_reference in its stored form: the original of a published copy, or
// the source of a forward, as this instance names it. Domain is set when the original lives in
// a space hosted on another instance and the ids are that instance's own (a published copy
// delivered from there); ids may then mean nothing here.
type Reference struct {
	Type      int    `json:"type"`
	SpaceID   int64  `json:"space_id,omitempty"`
	RoomID    int64  `json:"room_id,omitempty"`
	MessageID int64  `json:"message_id,omitempty"`
	Domain    string `json:"domain,omitempty"`
}

// ReferenceInput is message_reference on POST /rooms/:id/messages. channel_id is taken as
// Discord spells it.
type ReferenceInput struct {
	Type      int          `json:"type"`
	RoomID    *SnowflakeID `json:"room_id,omitempty"`
	ChannelID *SnowflakeID `json:"channel_id,omitempty"`
	MessageID *SnowflakeID `json:"message_id,omitempty"`
}

// Snapshot is a forward's copy of its source (Discord's message_snapshots[0].message, minus
// what Strafe does not have).
type Snapshot struct {
	Content     string       `json:"content"`
	Attachments []Attachment `json:"attachments,omitempty"`
	Embeds      []Embed      `json:"embeds,omitempty"`
	CreatedAt   time.Time    `json:"timestamp"`
	EditedAt    *time.Time   `json:"edited_timestamp,omitempty"`
	Flags       int          `json:"flags,omitempty"`
}

// Empty reports whether the snapshot carries nothing to show.
func (s *Snapshot) Empty() bool {
	return s == nil || (strings.TrimSpace(s.Content) == "" && len(s.Attachments) == 0 && len(s.Embeds) == 0)
}

// Errors of forwards.
var (
	// ErrForwardWithContent: a forward carries the snapshot and nothing else (400).
	ErrForwardWithContent = errors.New("a forward has no text, files or embeds of its own; send a comment as its own message")
	// ErrForwardFromEncrypted: the source is end-to-end encrypted and the target is not (403).
	ErrForwardFromEncrypted = errors.New("an end-to-end encrypted message can only be forwarded to an encrypted conversation")
	// ErrForwardEncryptedTarget: into an encrypted room the forward travels inside the ciphertext (400).
	ErrForwardEncryptedTarget = errors.New("this room is end-to-end encrypted; put the forwarded message inside the ciphertext")
	// ErrForwardSource: nothing that can be forwarded (a system notice, a deleted or empty message) (400).
	ErrForwardSource = errors.New("that message cannot be forwarded")
	// ErrBadReference: message_reference is only for forwards here; a reply uses reply_to_id (400).
	ErrBadReference = errors.New("message_reference must be a forward (type 1) naming room_id and message_id")
	// ErrForwardEdit: a forward's snapshot is immutable (400).
	ErrForwardEdit = errors.New("a forwarded message cannot be edited")
)

// Reference decodes the message's reference (nil when it has none).
func (m *Message) Reference() *Reference {
	if m == nil || strings.TrimSpace(m.ReferenceJSON) == "" {
		return nil
	}
	var r Reference
	if err := json.Unmarshal([]byte(m.ReferenceJSON), &r); err != nil {
		return nil
	}
	return &r
}

// SetReference stores the reference ("" for none).
func (m *Message) SetReference(r *Reference) {
	m.ReferenceJSON = ""
	if r != nil {
		if b, err := json.Marshal(r); err == nil {
			m.ReferenceJSON = string(b)
		}
	}
}

// Snapshot decodes the forward's snapshot (nil when the message is not a forward).
func (m *Message) Snapshot() *Snapshot {
	if m == nil || strings.TrimSpace(m.SnapshotJSON) == "" {
		return nil
	}
	var s Snapshot
	if err := json.Unmarshal([]byte(m.SnapshotJSON), &s); err != nil {
		return nil
	}
	return &s
}

// SetSnapshot stores the snapshot, its embeds in their stored form ("" for none).
func (m *Message) SetSnapshot(s *Snapshot) {
	m.SnapshotJSON = ""
	if s == nil {
		return
	}
	cp := *s
	if len(cp.Embeds) > 0 {
		var stored []Embed
		_ = json.Unmarshal([]byte(encodeEmbeds(cp.Embeds)), &stored)
		cp.Embeds = stored
	}
	if b, err := json.Marshal(cp); err == nil {
		m.SnapshotJSON = string(b)
	}
}

// CleanFlags keeps the flags a message may carry.
func CleanFlags(f int) int { return f & storedFlags }

// RoleNamer names a space's roles, for mentions flattened into text that leaves the space.
type RoleNamer interface {
	RoleNames(ctx context.Context, spaceID int64, ids []int64) map[int64]string
}

// SetRoleNamer wires the spaces module's role names in.
func (s *Service) SetRoleNamer(n RoleNamer) { s.roleNamer = n }

var (
	userMentionRe    = regexp.MustCompile(`<@!?(\d+)>`)
	roleMentionRe    = regexp.MustCompile(`<@&(\d+)>`)
	channelMentionRe = regexp.MustCompile(`<#(\d+)>`)
)

// FlattenMentions writes a message's mentions out as the names they stand for (`@name`,
// `@role`, `#room`): text copied somewhere else - a forward, a published copy in another space
// - keeps reading the same there, and no id in it resolves to, or notifies, anyone. spaceID is
// the source's space (0 for a PM, whose text has no role or room mentions to name). The result
// is held to the plaintext limit.
func (s *Service) FlattenMentions(ctx context.Context, spaceID int64, text string) string {
	return s.flattenMentionsFor(ctx, spaceID, 0, text)
}

func (s *Service) flattenMentionsFor(ctx context.Context, spaceID, viewerID int64, text string) string {
	if !strings.Contains(text, "<@") && !strings.Contains(text, "<#") {
		return text
	}
	collect := func(re *regexp.Regexp) []int64 {
		var out []int64
		for _, m := range re.FindAllStringSubmatch(text, -1) {
			if v, err := id.Parse(m[1]); err == nil {
				out = append(out, v)
			}
		}
		return dedupeIDs(out)
	}
	userNames := map[int64]string{}
	if ids := collect(userMentionRe); len(ids) > 0 && s.userRepo != nil {
		if users, err := s.userRepo.GetByIDs(ctx, ids); err == nil {
			for _, u := range users {
				if u == nil {
					continue
				}
				name := u.Username
				if strings.TrimSpace(u.DisplayName) != "" {
					name = u.DisplayName
				}
				userNames[u.ID] = name
			}
		}
	}
	roleNames := map[int64]string{}
	if ids := collect(roleMentionRe); len(ids) > 0 && spaceID != 0 && s.roleNamer != nil {
		roleNames = s.roleNamer.RoleNames(ctx, spaceID, ids)
	}
	roomNames := map[int64]string{}
	type openChecker interface {
		OpenToEveryone(ctx context.Context, spaceID, roomID int64) bool
	}
	for _, rid := range collect(channelMentionRe) {
		r, err := s.rooms.GetByID(ctx, rid)
		if err != nil || r == nil || r.SpaceID == nil || *r.SpaceID != spaceID {
			continue
		}
		if s.spaceAuth != nil {
			if viewerID != 0 {
				perms, err := s.spaceAuth.EffectiveChannelPermissions(ctx, viewerID, spaceID, rid)
				if err != nil || !permissions.Has(perms, permissions.PermViewRoom) {
					continue
				}
			} else if oc, ok := s.spaceAuth.(openChecker); ok && !oc.OpenToEveryone(ctx, spaceID, rid) {
				continue
			}
		}
		roomNames[rid] = r.Name
	}
	replace := func(re *regexp.Regexp, prefix string, names map[int64]string, unknown string) {
		text = re.ReplaceAllStringFunc(text, func(m string) string {
			sub := re.FindStringSubmatch(m)
			v, _ := id.Parse(sub[1])
			if n, ok := names[v]; ok && n != "" {
				return prefix + n
			}
			return prefix + unknown
		})
	}
	replace(roleMentionRe, "@", roleNames, "deleted-role")
	replace(userMentionRe, "@", userNames, "unknown-user")
	replace(channelMentionRe, "#", roomNames, "unknown-room")
	return truncateRunes(text, MaxPlaintextRunes)
}

func truncateRunes(s string, max int) string {
	if utf8.RuneCountInString(s) <= max {
		return s
	}
	r := []rune(s)
	return string(r[:max-1]) + "…"
}

// forwardRequested reports whether a create is a forward, refusing a malformed one.
func forwardRequested(in *CreateMessageInput) (bool, error) {
	ref := in.MessageReference
	if ref == nil {
		return false, nil
	}
	if ref.Type != RefTypeForward || ref.MessageID == nil || (ref.RoomID == nil && ref.ChannelID == nil) {
		return false, ErrBadReference
	}
	if in.Plaintext != "" || in.Ciphertext != "" || len(in.Attachments) > 0 || len(in.Embeds.List) > 0 || len(in.Components.List) > 0 || in.ReplyToID != nil {
		return false, ErrForwardWithContent
	}
	return true, nil
}

// buildForward reads the message a forward names, as the sender, and copies it. A forward of
// a forward copies its snapshot and keeps pointing at the original (one level, Discord's rule).
func (s *Service) buildForward(ctx context.Context, userID int64, ref *ReferenceInput) (*Snapshot, *Reference, error) {
	roomRef := ref.RoomID
	if roomRef == nil {
		roomRef = ref.ChannelID
	}
	srcRoomID, srcMsgID := int64(*roomRef), int64(*ref.MessageID)
	src, err := s.rooms.GetByID(ctx, srcRoomID)
	if err != nil {
		return nil, nil, err
	}
	if src == nil {
		return nil, nil, ErrMessageNotFound
	}
	// Check read permission before disclosing whether the room is encrypted (no oracle).
	m, err := s.readableMessage(ctx, userID, src, srcMsgID)
	if err != nil {
		return nil, nil, err
	}
	// A bot's answer there is in the clear, for people (answer.go).
	if !inClear(src, m) || (!roomE2EEOff(src) && s.requireBot(ctx, userID) == nil) {
		return nil, nil, ErrForwardFromEncrypted
	}
	if m.SystemType != "" || m.Ciphertext != "" {
		return nil, nil, ErrForwardSource
	}
	if snap := m.Snapshot(); snap != nil {
		r := m.Reference()
		if r == nil {
			r = &Reference{}
		}
		r.Type = RefTypeForward
		return snap, r, nil
	}
	var spaceID int64
	if src.SpaceID != nil {
		spaceID = *src.SpaceID
	}
	snap := &Snapshot{
		Content:     s.flattenMentionsFor(ctx, spaceID, userID, m.Plaintext),
		Attachments: m.Attachments(),
		Embeds:      m.Embeds(),
		CreatedAt:   m.CreatedAt,
	}
	if !m.UpdatedAt.IsZero() && m.UpdatedAt.Sub(m.CreatedAt) > time.Second {
		at := m.UpdatedAt
		snap.EditedAt = &at
	}
	if snap.Empty() {
		return nil, nil, ErrForwardSource
	}
	return snap, &Reference{Type: RefTypeForward, SpaceID: spaceID, RoomID: srcRoomID, MessageID: srcMsgID}, nil
}

// readableMessage is a live message of a room the user may read history in: Get without the
// reactions (a channel hosted elsewhere is read on its origin, as Get does).
func (s *Service) readableMessage(ctx context.Context, userID int64, room *rooms.Room, msgID int64) (*Message, error) {
	if _, _, err := s.authorize(ctx, userID, room.ID, permissions.PermViewRoom, permissions.PermReadMessageHistory); err != nil {
		return nil, err
	}
	if origin := s.remoteOrigin(ctx, room); origin != "" {
		m, _, err := s.federator.GetRemote(ctx, origin, room, userID, msgID)
		if err == nil || !originDown(err) {
			return m, err
		}
	}
	m, err := s.repo.GetByID(ctx, room.ID, msgID)
	if err != nil {
		return nil, err
	}
	if m == nil || (m.DeletedAt != nil && !m.DeletedAt.IsZero()) {
		return nil, ErrMessageNotFound
	}
	return m, nil
}

// forwardNeeds is what posting a snapshot takes beyond Send Messages: Attach Files for its
// files and Embed Links for its embeds, as if the sender had posted them.
func forwardNeeds(snap *Snapshot) []int64 {
	var need []int64
	if len(snap.Attachments) > 0 {
		need = append(need, permissions.PermAttachFiles)
	}
	if len(snap.Embeds) > 0 {
		need = append(need, permissions.PermEmbedLinks)
	}
	return need
}

// referenceJSON is message_reference on the wire: ids as strings, absent ones left out.
func referenceJSON(r *Reference) map[string]interface{} {
	out := map[string]interface{}{"type": r.Type}
	if r.SpaceID != 0 {
		out["space_id"] = id.Format(r.SpaceID)
	}
	if r.RoomID != 0 {
		out["room_id"] = id.Format(r.RoomID)
	}
	if r.MessageID != 0 {
		out["message_id"] = id.Format(r.MessageID)
	}
	if r.Domain != "" {
		out["domain"] = r.Domain
	}
	return out
}

// addReferenceFields puts flags, message_reference and message_snapshots on a serialized
// message. A snapshot's embed images go through this instance's proxy, as a message's do.
func (s *Service) addReferenceFields(out map[string]interface{}, m *Message) {
	if f := m.Flags & (storedFlags&^(FlagAnswer|FlagMentionHere) | FlagWithheld); f != 0 {
		out["flags"] = f
	}
	if r := m.Reference(); r != nil {
		out["message_reference"] = referenceJSON(r)
	}
	snap := m.Snapshot()
	if snap == nil {
		return
	}
	embeds := make([]Embed, 0, len(snap.Embeds))
	for _, e := range snap.Embeds {
		e = e.withProxies(s.mediaURL)
		e.Type = EmbedTypeRich
		embeds = append(embeds, e)
	}
	msg := map[string]interface{}{
		"content":          snap.Content,
		"attachments":      snap.Attachments,
		"embeds":           embeds,
		"timestamp":        snap.CreatedAt,
		"edited_timestamp": snap.EditedAt,
		"flags":            CleanFlags(snap.Flags) &^ (FlagAnswer | FlagMentionHere),
	}
	if snap.Attachments == nil {
		msg["attachments"] = []Attachment{}
	}
	out["message_snapshots"] = []map[string]interface{}{{"message": msg}}
}

// forwardRoomOK is the target side of a forward: the source's encryption against the room's.
func forwardRoomOK(target *rooms.Room) error {
	if !roomE2EEOff(target) {
		return ErrForwardEncryptedTarget
	}
	return nil
}
