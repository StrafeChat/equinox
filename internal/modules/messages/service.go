package messages

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"errors"
	"mime"
	"net/http"
	"path"
	"regexp"
	"slices"
	"strings"
	"sync"
	"time"
	"unicode/utf8"

	"github.com/redis/go-redis/v9"

	"github.com/StrafeChat/equinox/internal/automod"
	"github.com/StrafeChat/equinox/internal/config"
	"github.com/StrafeChat/equinox/internal/id"
	"github.com/StrafeChat/equinox/internal/logger"
	"github.com/StrafeChat/equinox/internal/modules/auth"
	"github.com/StrafeChat/equinox/internal/modules/permissions"
	"github.com/StrafeChat/equinox/internal/modules/rooms"
	"github.com/StrafeChat/equinox/internal/modules/spaces"
	"github.com/StrafeChat/equinox/internal/nebula"
	"github.com/StrafeChat/equinox/internal/safego"
	"github.com/StrafeChat/equinox/internal/stargate"
	"github.com/StrafeChat/equinox/internal/timing"
)

var (
	mentionUserRe     = regexp.MustCompile(`<@!?(\d+)>`)
	mentionRoleRe     = regexp.MustCompile(`<@&(\d+)>`)
	mentionEveryoneRe = regexp.MustCompile(`(^|\W)@(everyone|here)(\W|$)`)
)

// parseMentions extracts direct user mentions (<@id>/<@!id>), role mentions (<@&id>), and
// @everyone/@here from plaintext. Only meaningful for non-E2EE rooms - it's the server's
// one chance to read the content at all. @here counts as everyone too (both gated by
// PermMentionEveryone, matching Discord's single permission bit for both); onlyHere tells
// the two apart.
func parseMentions(text string) (userIDs, roleIDs []int64, everyone bool) {
	for _, m := range mentionUserRe.FindAllStringSubmatch(text, -1) {
		if uid, err := id.Parse(m[1]); err == nil {
			userIDs = append(userIDs, uid)
		}
	}
	for _, m := range mentionRoleRe.FindAllStringSubmatch(text, -1) {
		if rid, err := id.Parse(m[1]); err == nil {
			roleIDs = append(roleIDs, rid)
		}
	}
	// Word-boundary aware, not a bare substring check: "check my email at bob@everyone.works"
	// (or any text that merely contains the substring) must not silently trigger a
	// permission-gated mass-notify to the whole room.
	everyone = mentionEveryoneRe.MatchString(text)
	return
}

// resolveMentionNotifySet unions direct mentions with an @everyone/@here expansion to every
// participant, deduped, excluding the sender (never notify yourself).
func resolveMentionNotifySet(senderID int64, participants, mentionUserIDs []int64, everyone bool) []int64 {
	seen := make(map[int64]struct{}, len(mentionUserIDs))
	var out []int64
	add := func(uid int64) {
		if uid == senderID {
			return
		}
		if _, ok := seen[uid]; ok {
			return
		}
		seen[uid] = struct{}{}
		out = append(out, uid)
	}
	for _, uid := range mentionUserIDs {
		add(uid)
	}
	if everyone {
		for _, pid := range participants {
			add(pid)
		}
	}
	return out
}

var (
	ErrRoomNotFound = errors.New("room not found")
	// ErrNoMessagesInRoom: a section, a forum (its posts take messages) or a link room.
	ErrNoMessagesInRoom = errors.New("this room has no messages of its own")
	ErrNotParticipant   = errors.New("not a participant")
	ErrMessageNotFound  = errors.New("message not found")
	ErrForbidden        = errors.New("forbidden")
	ErrAttachForbidden  = errors.New("missing permission to attach files in this channel")
	ErrBlocked          = errors.New("you cannot message this user")
	ErrSystemReadOnly   = errors.New("this is an official conversation and cannot be replied to")
	// ErrRecipientDeleted refuses a PM to an account that no longer exists.
	ErrRecipientDeleted = errors.New("this account no longer exists")
	// ErrRecipientSuspended refuses a PM to an account of another instance this one blocks:
	// nothing it answers would arrive.
	ErrRecipientSuspended = errors.New("this instance has blocked that account")
	ErrInvalidInput       = errors.New("invalid message input")
	ErrContentTooLong     = errors.New("message is too long")
	ErrTooManyMentions    = errors.New("too many mentions")
	// ErrSlowmode is what a *SlowmodeError matches with errors.Is.
	ErrSlowmode = errors.New("slowmode: wait before sending again")

	ErrUploadsDisabled     = errors.New("file uploads are not configured")
	ErrAttachmentTooLarge  = errors.New("attachment is too large")
	ErrTooManyAttachments  = errors.New("too many attachments")
	ErrAttachmentNotFound  = errors.New("attachment not found or already used")
	ErrAttachmentBadUpload = errors.New("could not store attachment")
)

const (
	// MaxAttachmentsPerMessage caps how many uploads one message may reference.
	MaxAttachmentsPerMessage = 10
	// MaxPlaintextRunes caps a plaintext message body.
	MaxPlaintextRunes = 4000
	// MaxCiphertextBytes caps an E2EE message: a Megolm event carrying a 4000-character
	// body plus ten attachments' metadata and keys fits comfortably; anything bigger is
	// someone using the messages table as blob storage.
	MaxCiphertextBytes = 64 * 1024
	// MaxMentionsPerMessage caps the client-declared mention lists of an E2EE message.
	MaxMentionsPerMessage = 100
)

// SlowmodeError reports how long the sender must wait; errors.Is(err, ErrSlowmode) holds.
type SlowmodeError struct {
	RetryAfter time.Duration
}

func (e *SlowmodeError) Error() string        { return ErrSlowmode.Error() }
func (e *SlowmodeError) Is(target error) bool { return target == ErrSlowmode }

// validateContent enforces the size caps on whichever body a message carries.
func validateContent(plaintext, ciphertext string) error {
	if utf8.RuneCountInString(plaintext) > MaxPlaintextRunes || len(ciphertext) > MaxCiphertextBytes {
		return ErrContentTooLong
	}
	return nil
}

var unsafeFilenameChars = regexp.MustCompile(`[^A-Za-z0-9._-]+`)

// safeFilename reduces an uploaded name to something that's a valid, unambiguous object
// key segment and safe to echo back into a URL/Content-Disposition: base name only, a
// conservative character set (spaces become underscores, like Discord), capped length,
// extension preserved.
func safeFilename(name string) string {
	name = strings.TrimSpace(path.Base(strings.ReplaceAll(name, "\\", "/")))
	name = unsafeFilenameChars.ReplaceAllString(name, "_")
	name = strings.Trim(name, "._ ")
	if name == "" || name == "." || name == ".." {
		name = "file"
	}
	if len(name) > 180 {
		ext := path.Ext(name)
		if len(ext) > 16 {
			ext = ""
		}
		name = name[:180-len(ext)] + ext
	}
	return name
}

// safeContentType keeps a client-declared type only if it's a plausible media type, else
// derives one from the extension, else falls back to octet-stream.
func safeContentType(declared, filename string) string {
	declared = strings.TrimSpace(strings.ToLower(declared))
	if i := strings.IndexByte(declared, ';'); i >= 0 {
		declared = strings.TrimSpace(declared[:i])
	}
	if declared != "" && declared != "application/octet-stream" && strings.Count(declared, "/") == 1 && len(declared) <= 120 {
		return declared
	}
	if t := mime.TypeByExtension(strings.ToLower(path.Ext(filename))); t != "" {
		if i := strings.IndexByte(t, ';'); i >= 0 {
			t = strings.TrimSpace(t[:i])
		}
		return t
	}
	return "application/octet-stream"
}

// SpaceChannelAuth resolves membership and effective channel permission bits for space text channels.
type SpaceChannelAuth interface {
	IsMember(ctx context.Context, spaceID, userID int64) (bool, error)
	EffectiveChannelPermissions(ctx context.Context, userID, spaceID, roomID int64) (int64, error)
	// ListSpaceMemberUserIDs lists all members for fan-out of rooms_by_user.last_message_id on new messages.
	ListSpaceMemberUserIDs(ctx context.Context, spaceID int64) ([]int64, error)
	// ListSpaceMemberUserIDsByRoles expands a role mention (<@&roleId>) into the member
	// user IDs holding any of the given roles, for the mention-count notify set. Roles that
	// are not mentionable are skipped unless includeUnmentionable (the sender holds Mention
	// @everyone, which on Discord also licenses pinging any role).
	ListSpaceMemberUserIDsByRoles(ctx context.Context, spaceID int64, roleIDs []int64, includeUnmentionable bool) ([]int64, error)
	// PingableRoles keeps the roles a mention can reach: the space's own, never @everyone's, and
	// only mentionable ones unless includeUnmentionable (as above).
	PingableRoles(ctx context.Context, spaceID int64, roleIDs []int64, includeUnmentionable bool) ([]int64, error)
	// SendPolicy is the space's verification level and automod settings plus the sender's
	// standing in it, for the gates in automod.go.
	SendPolicy(ctx context.Context, spaceID, userID int64) (*spaces.SendPolicy, error)
	// InviteBelongsToSpace: whether an invite code is one of this space's own (the automod
	// invite-link rule blocks every other).
	InviteBelongsToSpace(ctx context.Context, code string, spaceID int64) (bool, error)
	// KeepsEdits: whether the space keeps what its messages said before an edit (edit_history.go).
	KeepsEdits(ctx context.Context, spaceID int64) (bool, error)
	// RetentionRooms are a space's rooms whose old messages are to go, RoomRetention is one room's rule
	// as it stands now (retention.go).
	RetentionRooms(ctx context.Context, spaceID int64) ([]*rooms.Room, error)
	RoomRetention(ctx context.Context, roomID int64) (*rooms.Room, rooms.Retention, error)
}

// ThreadHooks is what a message in a thread tells the threads module: it is active again,
// its count changed, its sender and the people they mentioned are members now. Set by the
// routes; nil when threads are not wired (tests).
type ThreadHooks interface {
	OnThreadMessage(ctx context.Context, room *rooms.Room, senderID int64, mentioned []int64)
	// OnThreadMentions: an edit named people who were not named before.
	OnThreadMentions(ctx context.Context, room *rooms.Room, senderID int64, mentioned []int64)
	OnThreadMessageDeleted(ctx context.Context, room *rooms.Room)
}

var (
	ErrThreadLocked   = errors.New("this thread is locked")
	ErrThreadArchived = errors.New("this thread is archived")
)

// Federator relays message events to the other instances whose users share the room.
// Implemented by internal/federation; nil when this instance doesn't federate. The After*
// hooks are best-effort and must not block the request.
//
// The *Remote methods serve a channel of a space another instance hosts (RemoteOrigin
// names it): every write is made there, on behalf of the local user, and applied here
// from the origin's answer; history is read there too, so a member sees the whole
// channel and not just what arrived since they joined. They are synchronous: the
// origin's refusal (an *OriginError) or absence (ErrOriginUnavailable) is the answer.
type Federator interface {
	AfterMessageCreated(ctx context.Context, roomID int64, participants []int64, m *Message)
	AfterMessageEdited(ctx context.Context, roomID int64, participants []int64, m *Message)
	AfterMessageDeleted(ctx context.Context, roomID int64, participants []int64, msgID int64)
	AfterReactionAdded(ctx context.Context, roomID int64, participants []int64, msgID, userID int64, emoji string)
	AfterReactionRemoved(ctx context.Context, roomID int64, participants []int64, msgID, userID int64, emoji string)
	// AfterMessagePinned relays a pin (remove=false) or an unpin to the room's other instances.
	AfterMessagePinned(ctx context.Context, roomID int64, participants []int64, msgID, userID int64, at time.Time, remove bool)
	// AfterPuppetReaction relays a bridged person's reaction (or its withdrawal) to the
	// channel's mirrors.
	AfterPuppetReaction(ctx context.Context, roomID int64, participants []int64, msgID int64, p PuppetRef, emoji string, remove bool)

	RemoteOrigin(ctx context.Context, room *rooms.Room) string
	CreateRemote(ctx context.Context, origin string, room *rooms.Room, userID int64, in *CreateMessageInput, attachments []Attachment) (*Message, error)
	EditRemote(ctx context.Context, origin string, room *rooms.Room, userID, msgID int64, in *EditMessageInput) (*Message, error)
	DeleteRemote(ctx context.Context, origin string, room *rooms.Room, userID, msgID int64) error
	EditHistoryRemote(ctx context.Context, origin string, room *rooms.Room, userID, msgID int64) ([]Version, error)
	ReactRemote(ctx context.Context, origin string, room *rooms.Room, userID, msgID int64, emoji string, remove bool) ([]ReactionSummary, error)
	PinRemote(ctx context.Context, origin string, room *rooms.Room, userID, msgID int64, remove bool) error
	ListPinsRemote(ctx context.Context, origin string, room *rooms.Room, userID int64) ([]PinnedMessage, error)
	ListRemote(ctx context.Context, origin string, room *rooms.Room, userID int64, beforeID *int64, limit int) ([]Message, map[int64][]ReactionSummary, error)
	ListAfterRemote(ctx context.Context, origin string, room *rooms.Room, userID, afterID int64, limit int) ([]Message, map[int64][]ReactionSummary, error)
	ListAroundRemote(ctx context.Context, origin string, room *rooms.Room, userID, aroundID int64, limit int) ([]Message, map[int64][]ReactionSummary, error)
	GetRemote(ctx context.Context, origin string, room *rooms.Room, userID, msgID int64) (*Message, []ReactionSummary, error)
	// SearchRemote / SearchSpaceRemote run a search on the origin as the local member: a
	// mirror only holds what was relayed since one of its members joined, so searching
	// its own copy would silently miss everything older.
	SearchRemote(ctx context.Context, origin string, room *rooms.Room, userID int64, opts *SearchOptions) (*SearchResult, error)
	SearchSpaceRemote(ctx context.Context, origin string, spaceID, userID int64, opts *SpaceSearchOptions) (*SpaceSearchResult, error)
	// RemoteSpaceOrigin names the instance hosting a space when it is not this one.
	RemoteSpaceOrigin(ctx context.Context, spaceID int64) string
}

// OriginError is the hosting instance's refusal of a forwarded write, passed through to
// the user with the origin's status and message. Body holds what else the refusal said
// that a client phrases it from (the fields HTTPError adds), when it said any.
type OriginError struct {
	Status  int
	Message string
	Body    map[string]any
}

func (e *OriginError) Error() string { return e.Message }

// ErrOriginUnavailable: the instance hosting the channel's space did not answer.
var ErrOriginUnavailable = errors.New("the instance hosting this space could not be reached")

// originDown reports whether a read may fall back to the local copy: the origin did not
// answer, or answered for itself rather than about the request - a rate limit, a timeout, or
// a signature it could not check (a clock out of step). Any other refusal is its decision.
func originDown(err error) bool {
	if errors.Is(err, ErrOriginUnavailable) {
		return true
	}
	var oe *OriginError
	if !errors.As(err, &oe) {
		return false
	}
	switch oe.Status {
	case http.StatusUnauthorized, http.StatusRequestTimeout, http.StatusTooEarly, http.StatusTooManyRequests:
		return true
	}
	return false
}

type Service struct {
	repo      Repository
	rooms     rooms.Repository
	userRepo  auth.UserRepository
	redis     *redis.Client
	cfg       *config.Config
	spaceAuth SpaceChannelAuth
	federator Federator
	threads   ThreadHooks
	// media signs embed images' proxy URLs (embeds.go); nil without an image proxy.
	media MediaSigner
	// bridgeFeed tells the room's bridges about message events (bridge.go); nil without.
	bridgeFeed BridgeFeed
	// puppets names bridged people in reactor lists (bridge.go); nil without.
	puppets PuppetDirectory
	// roleNamer names roles in text flattened for a forward or a published copy (forward.go).
	roleNamer RoleNamer
	// announce carries a published message's edits and deletes to its copies (crosspost.go).
	announce AnnouncementHooks
}

func NewService(repo Repository, roomsRepo rooms.Repository, userRepo auth.UserRepository, redis *redis.Client, cfg *config.Config, spaceAuth SpaceChannelAuth) *Service {
	return &Service{repo: repo, rooms: roomsRepo, userRepo: userRepo, redis: redis, cfg: cfg, spaceAuth: spaceAuth}
}

// SetThreadHooks wires the threads module in.
func (s *Service) SetThreadHooks(h ThreadHooks) { s.threads = h }

// SetFederator wires outbound federation for messages.
func (s *Service) SetFederator(f Federator) {
	s.federator = f
}

func (s *Service) region() string {
	if s.cfg == nil || s.cfg.Stargate.Region == "" {
		return "default"
	}
	return s.cfg.Stargate.Region
}

// publishRoom sends an event on a room's channel, scoped to the room and its space: a space
// room's (or thread's) message events carry space_id, Discord's guild_id; a PM's do not.
func (s *Service) publishRoom(ctx context.Context, room *rooms.Room, roomID int64, eventType string, data map[string]interface{}) error {
	return stargate.PublishToRoom(ctx, s.redis, s.roomScope(ctx, room, roomID), eventType, data, s.region())
}

// roomScope is what an event about roomID is scoped to. A caller without the room loaded
// passes nil and it is read here (one primary-key read); a failed read scopes the event to
// the room alone, so it still goes out rather than being lost.
func (s *Service) roomScope(ctx context.Context, room *rooms.Room, roomID int64) stargate.Scope {
	if room == nil || room.ID != roomID {
		room = nil
		if r, err := s.rooms.GetByID(ctx, roomID); err == nil {
			room = r
		}
	}
	if room == nil {
		return stargate.InRoom(nil, roomID).HidingText(true)
	}
	return stargate.InRoom(room.SpaceID, roomID).HidingText(!roomE2EEOff(room))
}

// CreateFederated stores a message relayed by another instance. `m` arrives with a local
// id, sender (a shadow user or 0 for system messages), already-mapped mentions and the
// origin's created_at; this does the same bookkeeping as Create (last message, mention
// counts, gateway event) without the authorization and relay steps.
func (s *Service) CreateFederated(ctx context.Context, roomID int64, participants []int64, m *Message) error {
	if err := validateContent(m.Plaintext, m.Ciphertext); err != nil {
		return err
	}
	room, err := s.federatedRoom(ctx, roomID)
	if err != nil {
		return err
	}
	if err := ValidateFederatedMessage(room, m); err != nil {
		return err
	}
	if len(m.Mentions) > MaxMentionsPerMessage {
		m.Mentions = m.Mentions[:MaxMentionsPerMessage]
	}
	s.filterRelayMentions(ctx, room, m)
	m.RoomID = roomID
	m.SetAttachments(s.dropOwnCDN(m.Attachments(), func(a Attachment) bool { return s.senderUpload(ctx, roomID, m, a) }))
	if err := relayedEmbeds(room, m); err != nil {
		return err
	}
	if err := relayedComponents(room, m); err != nil {
		return err
	}
	// A relayed PM crosses a block exactly where a local send would be refused. The
	// sending instance never learns of the block (FEDERATION.md), so it is dropped here.
	if m.SenderID != 0 && len(participants) == 2 {
		if room != nil && room.Type == rooms.TypePM {
			other := participants[0]
			if other == m.SenderID {
				other = participants[1]
			}
			if other != m.SenderID {
				if blocked, _ := s.blockedBetween(ctx, m.SenderID, other); blocked {
					return nil
				}
			}
		}
	}
	if err := s.repo.Insert(ctx, m); err != nil {
		return err
	}
	// This instance's proxy serves the copy's images to its readers, so it fetches them too.
	s.warmEmbeds(m)
	_ = s.rooms.UpdateLastMessageID(ctx, roomID, lastMessageParticipants(room, participants), m.ID)
	if senderUserID(m) != 0 {
		// Advance the sender's own read cursor like Create does, in case the sender's
		// shadow ever gets a rooms_by_user row read back (harmless otherwise). Clear any
		// regional gateway marker immediately because federated relay publishes no ACK.
		rctx, readReceipt := rooms.BeginReadMutation(ctx, s.rooms, room)
		if err := s.rooms.UpdateReadState(rctx, m.SenderID, roomID, m.ID); err == nil {
			readReceipt.Complete(ctx, m.SenderID, roomID, nil)
		}
	}
	participants = s.notificationParticipants(ctx, room, m, participants)
	// Role mentions count here as they do in create: the relay carries the role ids, and the
	// members holding them are this instance's to work out.
	notifyUserIDs := m.Mentions
	var fromRoles []int64
	if len(m.MentionRoles) > 0 && room != nil {
		fromRoles = s.roleMentionHolders(ctx, room, m)
		notifyUserIDs = append(append([]int64{}, m.Mentions...), fromRoles...)
	}
	var roleMentioned []int64
	notify := s.mentionNotifySet(ctx, m, participants, notifyUserIDs)
	if len(notify) > 0 {
		if err := s.rooms.IncrementMentionCounts(ctx, roomID, notify); err == nil {
			roleMentioned = roleMentionRecipients(notify, fromRoles)
			s.markMentionsCounted(ctx, m.ID)
		}
	}
	if !m.Silent() {
		pushTo, pushAll := pushMentioned(m, notifyUserIDs, notify)
		s.pushFederated(ctx, room, participants, m, pushTo, pushAll)
	}
	if s.redis != nil && s.cfg != nil {
		s.publishRoom(ctx, room, roomID, "MESSAGE_CREATE", s.messageEventPayloadEnriched(ctx, m))
	}
	s.publishRoleMentionCounts(room, m.ID, roleMentioned)
	return nil
}

// EditFederated applies an edit relayed by another instance. embeds, when not nil, replaces
// the message's embeds (empty clears them), held to the rules a relayed create is
// (relayedEmbeds); nil leaves them as they are. components likewise. mentions, when not nil,
// is who the message mentions now; an instance from before it leaves that out.
func (s *Service) EditFederated(ctx context.Context, roomID, msgID int64, ciphertext, plaintext string, embeds *[]Embed, components *[]Component, mentions *Mentioned) (*Message, error) {
	if ciphertext == "" && plaintext == "" && embeds == nil && components == nil {
		return nil, ErrInvalidInput
	}
	if err := validateContent(plaintext, ciphertext); err != nil {
		return nil, err
	}
	room, err := s.federatedRoom(ctx, roomID)
	if err != nil {
		return nil, err
	}
	flags := 0
	if !roomE2EEOff(room) && ciphertext == "" {
		if m, err := s.repo.GetByID(ctx, roomID, msgID); err != nil {
			return nil, err
		} else if m == nil {
			return nil, ErrMessageNotFound
		} else if s.ClearEdit(ctx, room, m) {
			flags = FlagAnswer
		}
	}
	if err := ValidateFederatedBody(room, plaintext, ciphertext, "", flags != 0); err != nil {
		return nil, err
	}
	var stored *string
	if embeds != nil {
		m := &Message{Flags: flags}
		m.SetEmbeds(*embeds)
		if err := relayedEmbeds(room, m); err != nil {
			return nil, err
		}
		stored = &m.EmbedsJSON
	}
	var storedComponents *string
	if components != nil {
		m := &Message{RoomID: roomID, Ciphertext: ciphertext, Flags: flags}
		m.SetComponents(*components)
		if err := relayedComponents(room, m); err != nil {
			return nil, err
		}
		storedComponents = &m.ComponentsJSON
	}
	var was *Message
	var updated *Message
	for attempt := 1; ; attempt++ {
		var write *MentionWrite
		if mentions != nil {
			if was, err = s.repo.GetByID(ctx, roomID, msgID); err != nil {
				return nil, err
			}
			if was == nil {
				return nil, ErrMessageNotFound
			}
			to := *mentions
			to.Users = to.Users[:min(len(to.Users), MaxMentionsPerMessage)]
			write = &MentionWrite{From: was, To: s.allowedMentions(ctx, room, was, to)}
		}
		updated, err = s.repo.Update(ctx, roomID, msgID, ciphertext, plaintext, stored, storedComponents, write)
		if !errors.Is(err, errEditRaced) || attempt == editAttempts {
			break
		}
	}
	if err != nil {
		return nil, err
	}
	if updated == nil {
		return nil, ErrMessageNotFound
	}
	if stored != nil {
		s.warmEmbeds(updated)
	}
	if s.redis != nil && s.cfg != nil {
		s.publishRoom(ctx, room, roomID, "MESSAGE_UPDATE", s.messageUpdatePayload(ctx, updated))
	}
	if was != nil {
		var participants []int64
		if room.SpaceID == nil {
			participants, _ = s.rooms.GetParticipants(ctx, roomID)
		}
		s.reconcileMentions(ctx, room, participants, was, updated, true)
	}
	return updated, nil
}

// relayedEmbeds holds the embeds on a message another instance relayed to the rules a local
// send is held to - the same validator, with no attachment:// (a peer only ever sends
// resolved URLs) - and drops them in an end-to-end encrypted room, where the server stores
// none whatever a peer says. Every image keeps its source URL: this instance's own proxy
// serves the ones not on its CDN when the message is read.
func relayedEmbeds(room *rooms.Room, m *Message) error {
	list, err := NormalizeEmbeds(m.Embeds(), nil)
	if err != nil {
		return err
	}
	if m.Ciphertext != "" || !inClear(room, m) {
		list = nil
	}
	m.SetEmbeds(list)
	return nil
}

// relayedComponents is relayedEmbeds for components.
func relayedComponents(room *rooms.Room, m *Message) error {
	list, err := NormalizeComponents(m.Components())
	if err != nil {
		return err
	}
	if !inClear(room, m) {
		list = nil
	}
	m.SetComponents(list)
	return nil
}

// checkComponents is a bot's components in their stored form; nobody else may send any.
func (s *Service) checkComponents(ctx context.Context, userID int64, list []Component) ([]Component, error) {
	if err := s.requireBot(ctx, userID); errors.Is(err, ErrEmbedsForBots) {
		return nil, ErrComponentsForBots
	} else if err != nil {
		return nil, err
	}
	return NormalizeComponents(list)
}

// mentionsCountedFor is how long a mirror remembers that a relayed message's mentions were
// counted. Past it, deleting the message leaves the badges alone, as for a copy it only read.
const mentionsCountedFor = 30 * 24 * time.Hour

func (s *Service) mentionsCountedKey(msgID int64) string {
	prefix := ""
	if s.cfg != nil {
		prefix = s.cfg.Database.Redis.CachePrefix
	}
	return prefix + "msg:mentions_counted:" + id.Format(msgID)
}

// markMentionsCounted records that a relayed message's mentions went into the badges here, so
// its delete takes back exactly that. A copy stored from history was never counted, and
// rolling one back would eat someone's real mention in the room.
func (s *Service) markMentionsCounted(ctx context.Context, msgID int64) {
	if s.redis != nil {
		_ = s.redis.Set(ctx, s.mentionsCountedKey(msgID), "1", mentionsCountedFor).Err()
	}
}

// takeMentionsCounted reports, once, whether a message's mentions were counted here. Without
// Redis nothing was recorded, and the rollback runs as it always has.
func (s *Service) takeMentionsCounted(ctx context.Context, msgID int64) bool {
	if s.redis == nil {
		return true
	}
	n, err := s.redis.Del(ctx, s.mentionsCountedKey(msgID)).Result()
	return err == nil && n > 0
}

// DeleteFederated applies a delete relayed by another instance. A message's files live on
// its sender's instance, so the only ones to clean up here are those a member of this
// instance uploaded for a message they wrote into a space hosted elsewhere.
func (s *Service) DeleteFederated(ctx context.Context, roomID, msgID int64) error {
	// Load the room and the message before scrubbing it so the same ghost-unread bookkeeping the
	// local Delete does (mention rollback + last_message_id heal, fanned out to the space's
	// members) also runs on the mirror - otherwise a federated space channel keeps the phantom
	// unread / mention badge that the local path was just fixed to avoid.
	room, rerr := s.rooms.GetByID(ctx, roomID)
	msg, merr := s.repo.GetByID(ctx, roomID, msgID)
	if merr == nil && msg == nil {
		// Never stored here: a channel's delete goes to every mirror, viewers or not. There is
		// nothing to scrub, so skip the conditional write.
		return nil
	}
	if deleted, err := s.repo.SoftDelete(ctx, roomID, msgID); err != nil || !deleted {
		return err
	}
	if merr == nil {
		s.dropPinOnDelete(ctx, room, roomID, msg, 0)
		s.cleanupSenderUploads(ctx, roomID, msg)
	}
	// No thread hook here: a thread's count lives on its origin, which runs Delete. This is a
	// mirror's copy, and a mirror never counted the message in (CreateFederated runs no hook).
	var newLast *int64
	lastChanged := false
	if rerr == nil && room != nil {
		fanout := s.spaceParticipants(ctx, room, nil)
		if merr == nil && msg != nil && s.takeMentionsCounted(ctx, msgID) {
			s.rollbackDeletedMentions(ctx, room, fanout, msg)
		}
		if room.LastMessageID != nil && *room.LastMessageID == msgID {
			if prev, perr := s.repo.List(ctx, roomID, &msgID, 1); perr == nil {
				lastChanged = true
				if len(prev) > 0 {
					newLast = &prev[0].ID
					_ = s.rooms.UpdateLastMessageID(ctx, roomID, lastMessageParticipants(room, fanout), prev[0].ID)
				} else {
					_ = s.rooms.ClearLastMessageID(ctx, roomID, lastMessageParticipants(room, fanout))
				}
			}
		}
	}
	if s.redis != nil && s.cfg != nil {
		payload := map[string]interface{}{
			"room_id":    id.Format(roomID),
			"message_id": id.Format(msgID),
		}
		if lastChanged {
			if newLast != nil {
				payload["last_message_id"] = id.Format(*newLast)
			} else {
				payload["last_message_id"] = nil
			}
		}
		s.publishRoom(ctx, room, roomID, "MESSAGE_DELETE", payload)
	}
	return nil
}

// checkChannelPerms resolves effective channel permissions in a single round trip
// and verifies every bit in need is present. No-op for PMs/group PMs. A space voice room's
// text chat is held to exactly the rules of a text room: View Room and Read Message History
// to read it, Send Messages to write, Manage Messages to moderate. (It used to check only the
// writing bits, which let any member of the space read a private voice room's chat.)
func (s *Service) checkChannelPerms(ctx context.Context, userID, roomID int64, room *rooms.Room, need ...int64) error {
	if room.SpaceID == nil || s.spaceAuth == nil {
		return nil
	}
	switch room.Type {
	case rooms.TypeSpaceText, rooms.TypeSpaceVoice, rooms.TypeThread:
	default:
		return nil
	}
	if len(need) == 0 {
		return nil
	}
	perms, err := s.spaceAuth.EffectiveChannelPermissions(ctx, userID, *room.SpaceID, roomID)
	if err != nil {
		return err
	}
	if room.Type == rooms.TypeThread {
		need = threadNeeds(need)
		if err := checkThreadState(room, perms, need); err != nil {
			return err
		}
	}
	for _, n := range need {
		// Implicit rule: if user cannot view the channel, all other room permissions are irrelevant.
		if n != permissions.PermViewRoom && !permissions.Has(perms, permissions.PermViewRoom) {
			return ErrForbidden
		}
		if !permissions.Has(perms, n) {
			if n == permissions.PermAttachFiles {
				return ErrAttachForbidden
			}
			if n == permissions.PermEmbedLinks {
				return ErrEmbedForbidden
			}
			return ErrForbidden
		}
	}
	return nil
}

// timeoutReader is the spaces service's answer to whether a member may only read for now.
type timeoutReader interface {
	IsTimedOut(ctx context.Context, spaceID, userID int64) (bool, error)
}

// refuseTimedOut is for what a person may do with no more than View Room, such as editing their
// own message: a timeout takes every permission to write, but there is none here to take.
func (s *Service) refuseTimedOut(ctx context.Context, userID int64, room *rooms.Room) error {
	if room.SpaceID == nil {
		return nil
	}
	t, ok := s.spaceAuth.(timeoutReader)
	if !ok {
		return nil
	}
	if out, err := t.IsTimedOut(ctx, *room.SpaceID, userID); err != nil {
		return err
	} else if out {
		return ErrForbidden
	}
	return nil
}

// threadNeeds translates a channel permission list for a thread: sending there is Send
// Messages In Threads, not Send Messages (Discord's rule); everything else is the same bit.
func threadNeeds(need []int64) []int64 {
	out := make([]int64, 0, len(need))
	for _, n := range need {
		if n == permissions.PermSendMessages {
			n = permissions.PermSendMessagesInThreads
		}
		out = append(out, n)
	}
	return out
}

// checkThreadState applies a thread's archive and lock to a write: a locked thread takes
// nothing from members without Manage Threads; an archived (unlocked) one takes a plain
// message - which unarchives it - but no edits, reactions or pins until it is active again.
func checkThreadState(room *rooms.Room, perms int64, need []int64) error {
	write, plainSend := false, true
	for _, n := range need {
		switch n {
		case permissions.PermViewRoom, permissions.PermReadMessageHistory:
		case permissions.PermSendMessagesInThreads, permissions.PermAttachFiles, permissions.PermMentionEveryone, permissions.PermEmbedLinks:
			write = true
		default:
			write = true
			plainSend = false
		}
	}
	if !write || permissions.Has(perms, permissions.PermManageThreads) {
		return nil
	}
	if room.ThreadIsLocked() {
		return ErrThreadLocked
	}
	if room.ThreadIsArchived() && !plainSend {
		return ErrThreadArchived
	}
	return nil
}

// authorize loads the room once, checks the user can access it (participant, or
// space member for space channels), and checks every permission bit in need -
// all in a single pass. Replaces what used to be 2-4 redundant room fetches and
// up to two full EffectiveChannelPermissions resolutions per request.
func (s *Service) authorize(ctx context.Context, userID, roomID int64, need ...int64) (*rooms.Room, []int64, error) {
	room, err := s.rooms.GetByID(ctx, roomID)
	if err != nil {
		return nil, nil, err
	}
	if room == nil {
		return nil, nil, ErrRoomNotFound
	}
	if room.HasNoMessages() {
		return nil, nil, ErrNoMessagesInRoom
	}

	var participants []int64
	isSpaceMember := false
	if room.SpaceID != nil && s.spaceAuth != nil {
		isSpaceMember, _ = s.spaceAuth.IsMember(ctx, *room.SpaceID, userID)
	}
	if !isSpaceMember {
		participants, err = s.rooms.GetParticipants(ctx, roomID)
		if err != nil {
			return nil, nil, err
		}
		ok := false
		for _, p := range participants {
			if p == userID {
				ok = true
				break
			}
		}
		if !ok {
			return nil, nil, ErrNotParticipant
		}
	}

	if err := s.checkChannelPerms(ctx, userID, roomID, room, need...); err != nil {
		return nil, nil, err
	}
	return room, participants, nil
}

// roomE2EEOff reports whether a room's content should be stored as plaintext: group PMs
// default to E2EE on (must be explicitly turned off); space text/voice rooms default to
// E2EE off (must be explicitly turned on). Shared by Create and Edit so the two can't
// drift out of sync on what "this room's content is plaintext" means.
func roomE2EEOff(room *rooms.Room) bool {
	return (room.Type == rooms.TypePM && room.E2EEEnabled != nil && !*room.E2EEEnabled) ||
		(room.Type == rooms.TypeGroupPM && room.E2EEEnabled != nil && !*room.E2EEEnabled) ||
		((room.Type == rooms.TypeSpaceText || room.Type == rooms.TypeSpaceVoice || room.Type == rooms.TypeThread) && (room.E2EEEnabled == nil || !*room.E2EEEnabled))
}

// roomBody is the one body a room keeps: the ciphertext in an end-to-end encrypted room,
// the plaintext otherwise. A write to a room hosted elsewhere forwards only that, as a local
// write stores only that: a client that also sent the plaintext into an encrypted room must
// not have it carried to another operator's server, which would never store it anyway. clear is
// whether the message is plaintext: the room's are, or it is a bot's answer (answer.go).
func roomBody(clear bool, plaintext, ciphertext string) (string, string) {
	if clear {
		return plaintext, ""
	}
	return "", ciphertext
}

// strayBody reports whether a write carries a body its room does not keep (roomBody).
func strayBody(clear bool, plaintext, ciphertext string) bool {
	p, c := roomBody(clear, plaintext, ciphertext)
	return p != plaintext || c != ciphertext
}

// createWithSlowmode reserves a window only after verification, content checks
// and automod have accepted the send. SET NX still admits just one concurrent
// send. A failed insert may only release the window that it reserved.
func (s *Service) createWithSlowmode(ctx context.Context, room *rooms.Room, m *Message, puppetID int64) error {
	if room.SlowmodeSeconds <= 0 || room.SpaceID == nil || (room.Type != rooms.TypeSpaceText && room.Type != rooms.TypeThread) || s.redis == nil {
		return s.repo.Create(ctx, m)
	}
	var key string
	if puppetID != 0 {
		// A puppet has its own window and never inherits the driver's exemptions.
		key = "slow:" + id.Format(room.ID) + ":p" + id.Format(puppetID)
	} else {
		if s.spaceAuth != nil {
			if perms, err := s.spaceAuth.EffectiveChannelPermissions(ctx, m.SenderID, *room.SpaceID, room.ID); err == nil &&
				(permissions.Has(perms, permissions.PermManageMessages) || permissions.Has(perms, permissions.PermManageRooms)) {
				return s.repo.Create(ctx, m)
			}
		}
		key = "slowmode:" + id.Format(m.SenderID) + ":" + id.Format(room.ID)
	}
	window := time.Duration(room.SlowmodeSeconds) * time.Second
	owner := rand.Text()
	set, err := s.redis.SetNX(ctx, key, owner, window).Result()
	if err != nil {
		// As before, a Redis outage alone should not block chat.
		return s.repo.Create(ctx, m)
	}
	if !set {
		retry, _ := s.redis.TTL(ctx, key).Result()
		if retry <= 0 {
			retry = window
		}
		return &SlowmodeError{RetryAfter: retry}
	}
	if err := s.repo.Create(ctx, m); err != nil {
		cleanup, cancel := context.WithTimeout(context.WithoutCancel(ctx), 2*time.Second)
		defer cancel()
		_ = s.redis.Eval(cleanup, `if redis.call('GET', KEYS[1]) == ARGV[1] then return redis.call('DEL', KEYS[1]) end return 0`, []string{key}, owner).Err()
		return err
	}
	return nil
}

// remoteOrigin names the instance hosting a space channel when it is not this one.
func (s *Service) remoteOrigin(ctx context.Context, room *rooms.Room) string {
	if s.federator == nil || room == nil || room.SpaceID == nil {
		return ""
	}
	return s.federator.RemoteOrigin(ctx, room)
}

// spaceParticipants is the member set a space channel fans out to (space channels have
// no room_participants rows).
func (s *Service) spaceParticipants(ctx context.Context, room *rooms.Room, participants []int64) []int64 {
	if room.SpaceID != nil && len(participants) == 0 && s.spaceAuth != nil {
		// A thread fans out to its members only - the people Discord notifies.
		if room.Type == rooms.TypeThread {
			if ids, err := s.rooms.ListThreadMemberIDs(ctx, room.ID); err == nil {
				return ids
			}
			return participants
		}
		if room.Type == rooms.TypeSpaceText || room.Type == rooms.TypeSpaceVoice {
			ids, err := s.spaceAuth.ListSpaceMemberUserIDs(ctx, *room.SpaceID)
			if err == nil && len(ids) > 0 {
				return ids
			}
		}
	}
	return participants
}

func (s *Service) Create(ctx context.Context, userID, roomID int64, in *CreateMessageInput) (*Message, error) {
	return s.create(ctx, userID, roomID, in, nil, 0)
}

// CreateSystemDM posts a message from the instance's official account into its one-way DM
// with a user and delivers the MESSAGE_CREATE on that user's own channel rather than the
// room channel. The room was just created, so the recipient has not finished subscribing to
// the room channel yet; their user channel is always subscribed, so this avoids losing the
// event (which is what left the notice unordered and silent). The official account never
// connects, so no one else needs the room-channel copy.
func (s *Service) CreateSystemDM(ctx context.Context, systemID, roomID int64, text string, recipientID int64) (*Message, error) {
	return s.create(ctx, systemID, roomID, &CreateMessageInput{Plaintext: text}, nil, recipientID)
}

// CreateFromRemote stores a message a member on another instance sent into a channel of
// a space this instance hosts: the same checks and bookkeeping as Create, with the
// attachments already resolved (they were uploaded to the sender's own instance, so
// there is nothing here to claim).
func (s *Service) CreateFromRemote(ctx context.Context, userID, roomID int64, in *CreateMessageInput, attachments []Attachment) (*Message, error) {
	attachments = s.dropOwnCDN(attachments, nil)
	if attachments == nil {
		attachments = []Attachment{}
	}
	return s.create(ctx, userID, roomID, in, attachments, 0)
}

// dropOwnCDN removes, from attachments another instance relayed, any URL that points into
// this instance's own object store. A remote sender's files live on their instance, so such
// a URL can only be a copy of some local object's address - and must not become a reference
// this instance later treats as that message's own (see cleanupAttachments). keep, when
// given, names the exceptions.
func (s *Service) dropOwnCDN(list []Attachment, keep func(Attachment) bool) []Attachment {
	if len(list) == 0 {
		return list
	}
	out := list[:0:0]
	for _, a := range list {
		if s.ownsAttachment(a.URL) && (keep == nil || !keep(a)) {
			logger.Warn("messages", "dropping relayed attachment %q: it points into this instance's own store", a.URL)
			continue
		}
		out = append(out, a)
	}
	return out
}

// senderUpload reports whether an attachment on a relayed message is its sender's own upload
// to this instance. One of our members writing into a space hosted elsewhere keeps their file
// on our CDN, and the origin's copy of the message comes back naming it; the registry row
// tells that apart from a URL merely copied: same room, same URL, same uploader, and not
// claimed by another message.
func (s *Service) senderUpload(ctx context.Context, roomID int64, m *Message, a Attachment) bool {
	aid, err := id.Parse(a.ID)
	if err != nil {
		return false
	}
	row, err := s.repo.GetAttachment(ctx, roomID, aid)
	if err != nil || row == nil {
		return false
	}
	return row.URL == a.URL && row.Encrypted == a.Encrypted && row.UploaderID == m.SenderID && (row.MessageID == nil || *row.MessageID == m.ID)
}

// claimUploads links uploads to the message that uses them, which is what keeps the orphan
// sweep off them.
func (s *Service) claimUploads(ctx context.Context, roomID, msgID int64, list []Attachment) {
	for _, a := range list {
		if aid, perr := id.Parse(a.ID); perr == nil {
			_ = s.repo.SetAttachmentMessage(ctx, roomID, aid, msgID)
			s.untrackPendingUpload(ctx, roomID, aid)
		}
	}
}

// cleanupSenderUploads is cleanupAttachments for a relayed delete, limited to files this
// instance holds for that message's sender. A relayed message names whatever it likes, so
// nothing else on it may touch the registry.
func (s *Service) cleanupSenderUploads(ctx context.Context, roomID int64, m *Message) {
	if m == nil {
		return
	}
	var own []Attachment
	for _, a := range m.Attachments() {
		if s.senderUpload(ctx, roomID, m, a) {
			own = append(own, a)
		}
	}
	s.cleanupAttachments(ctx, roomID, own)
}

// create is Create with the attachments either still to be claimed (nil) or given.
func (s *Service) create(ctx context.Context, userID, roomID int64, in *CreateMessageInput, given []Attachment, deliverToUser int64) (*Message, error) {
	if err := validateContent(in.Plaintext, in.Ciphertext); err != nil {
		return nil, err
	}
	if len(in.Mentions) > MaxMentionsPerMessage || len(in.MentionRoles) > MaxMentionsPerMessage {
		return nil, ErrTooManyMentions
	}
	// A forward (forward.go) carries a copy of another message and nothing of its own. The copy
	// is built here, from the source as the sender may read it, unless the sender's home
	// instance built it and relayed the message here (federation).
	isForward, err := forwardRequested(in)
	if err != nil {
		return nil, err
	}
	var snap *Snapshot
	var fref *Reference
	if isForward {
		if in.Snapshot != nil {
			snap, fref = in.Snapshot, in.Reference
			if snap.Empty() {
				return nil, ErrForwardSource
			}
		} else if snap, fref, err = s.buildForward(ctx, userID, in.MessageReference); err != nil {
			return nil, err
		}
	}
	hasEmbeds := len(in.Embeds.List) > 0
	if hasEmbeds {
		if err := s.requireBot(ctx, userID); err != nil {
			return nil, err
		}
	}
	hasComponents := len(in.Components.List) > 0
	var components []Component
	if hasComponents {
		if components, err = s.checkComponents(ctx, userID, in.Components.List); err != nil {
			return nil, err
		}
	}
	// Attaching files is its own permission (Discord's "Attach Files"): a message that
	// carries attachments needs it on top of Send Messages. Embeds likewise need Embed Links.
	need := []int64{permissions.PermSendMessages}
	if snap != nil {
		need = append(need, forwardNeeds(snap)...)
	}
	if len(in.Attachments) > 0 || len(given) > 0 {
		need = append(need, permissions.PermAttachFiles)
	}
	if hasEmbeds {
		need = append(need, permissions.PermEmbedLinks)
	}
	room, participants, err := s.authorize(ctx, userID, roomID, need...)
	timing.Mark(ctx, "msg_authorize")
	if err != nil {
		return nil, err
	}
	// clear: the message is plaintext. In an end-to-end encrypted room only a bot's answer to an
	// interaction is (answer.go), and a bot, which has no keys, sends nothing else there.
	clear := roomE2EEOff(room)
	if !clear {
		if in.Interaction != nil && room.SpaceID != nil {
			if len(in.Attachments) > 0 || len(given) > 0 {
				return nil, ErrAnswerFiles
			}
			clear = true
		} else if err := s.requireBot(ctx, userID); err == nil {
			return nil, ErrBotEncrypted
		} else if !errors.Is(err, ErrEmbedsForBots) {
			return nil, err
		}
	}
	if snap != nil {
		if err := forwardRoomOK(room); err != nil {
			return nil, err
		}
	}
	if err := s.checkPMRecipient(ctx, userID, room, participants); err != nil {
		return nil, err
	}
	// Attachments are claimed before content validation so an attachment-only message
	// (no text) is valid in a plaintext room; E2EE rooms always carry ciphertext because
	// the attachment metadata itself lives inside it.
	timing.Mark(ctx, "msg_pm_checks")
	attachments := given
	if given != nil && !clear {
		if err := validateEncryptedFiles(given); err != nil {
			return nil, err
		}
	}
	if attachments == nil {
		attachments, err = s.claimAttachments(ctx, userID, roomID, in.Attachments, !clear)
		if err != nil {
			return nil, err
		}
	}
	// An embed image may name one of the files just claimed (attachment://); files another
	// instance relayed were never claimed here, and its embeds arrive with URLs resolved.
	var embeds []Embed
	if hasEmbeds {
		var own []Attachment
		if given == nil {
			own = attachments
		}
		if embeds, err = NormalizeEmbeds(in.Embeds.List, own); err != nil {
			return nil, err
		}
	}
	timing.Mark(ctx, "msg_attachments")
	if origin := s.remoteOrigin(ctx, room); origin != "" {
		// A channel of a space hosted elsewhere: the origin applies the write with its own
		// checks (slowmode, @everyone, bans) and tells every instance, this one included. It
		// gets the embeds in their stored form: an attachment:// means nothing over there.
		fwd := in
		if hasEmbeds || hasComponents || snap != nil || strayBody(clear, in.Plaintext, in.Ciphertext) {
			cp := *in
			if hasEmbeds {
				cp.Embeds = EmbedList{Set: true, List: embeds}
			}
			cp.Components = ComponentList{Set: hasComponents, List: components}
			cp.Snapshot, cp.Reference = snap, fref
			cp.Plaintext, cp.Ciphertext = roomBody(clear, in.Plaintext, in.Ciphertext)
			fwd = &cp
		}
		m, err := s.federator.CreateRemote(ctx, origin, room, userID, fwd, attachments)
		timing.Mark(ctx, "msg_origin_create")
		if err != nil {
			return nil, err
		}
		// What the origin cannot do for us: the files are on this instance's CDN, and so is
		// the sender's read state. Refused, the uploads stay unclaimed for another try.
		s.claimUploads(ctx, roomID, m.ID, attachments)
		if s.markOwnMessageRead(ctx, userID, room, roomID, m.ID) {
			s.pushRead(ctx, userID, room, m.ID)
		}
		return m, nil
	}
	// Raid protection and automod for a space channel: what the space asks of members
	// its moderators have not vouched for. Both live in automod.go.
	policy := s.sendPolicy(ctx, userID, roomID, room)
	if err := s.enforceVerificationLevel(ctx, userID, policy); err != nil {
		return nil, err
	}
	var ciphertext, plaintext string
	if clear {
		plaintext = in.Plaintext
		if plaintext == "" && len(attachments) == 0 && len(embeds) == 0 && snap == nil {
			return nil, ErrInvalidInput
		}
	} else {
		ciphertext = in.Ciphertext
		if ciphertext == "" {
			return nil, ErrInvalidInput
		}
	}

	// Non-E2EE rooms: server can read the content, so it's authoritative over the client
	// on mentions (client-declared values are ignored). E2EE rooms: server never sees
	// plaintext, so the client's declaration is the only signal - trusted as-is.
	var mentionUserIDs, mentionRoleIDs []int64
	var mentionEveryone, mentionHere bool
	if clear {
		mentionUserIDs, mentionRoleIDs, mentionEveryone = parseMentions(plaintext)
		mentionHere = onlyHere(plaintext)
	} else {
		mentionUserIDs = parseIDStrings(in.Mentions)
		mentionRoleIDs = parseIDStrings(in.MentionRoles)
		mentionEveryone = in.MentionEveryone || in.MentionHere
		mentionHere = in.MentionHere
	}
	// The @everyone permission gate applies regardless of where the flag came from: in an
	// E2EE space room the client's declaration is all the server has, and without this
	// check any member could mass-notify the whole space just by setting the flag. The same
	// bit is Discord's licence to ping any role: with it a role mention notifies the role's
	// holders even when the role is not marked mentionable.
	canMassMention := (mentionEveryone || len(mentionRoleIDs) > 0) && s.canMassMention(ctx, room, userID)
	if mentionEveryone && room.SpaceID != nil && s.spaceAuth != nil && !canMassMention {
		// Sender lacks the permission: the literal "@everyone"/"@here" text is still
		// sent as content, it just doesn't notify anyone - matches Discord.
		mentionEveryone = false
	}
	// After the mentions are known (parsed or declared), before anything is written. The
	// content rules read the embeds' text too, or an invite link would only need an embed to
	// get past them; mentions written in an embed are not mentions, so the cap ignores them.
	content := withComponentsText(withEmbedsText(plaintext, embeds), components)
	if snap != nil {
		// A forward's words are held to the room's rules as if the sender had written them.
		content = withEmbedsText(snap.Content, snap.Embeds)
	}
	var broke *automod.Hit
	if clear {
		broke = s.automodHit(room, policy, content)
		if err := s.refuseAutomod(ctx, room, userID, "", broke); err != nil {
			return nil, err
		}
	}
	if err := s.enforceAutomod(ctx, userID, room, policy, content, clear, mentionUserIDs, mentionRoleIDs); err != nil {
		return nil, err
	}

	// After automod, whose limit counts what was written. A role the sender may not ping stays in
	// the text as a name and is no mention, as on Discord: clients highlight the message for a
	// role's holders by this list, bots act on it, and nobody was notified.
	if len(mentionRoleIDs) > 0 && room.SpaceID != nil && s.spaceAuth != nil {
		if pingable, err := s.spaceAuth.PingableRoles(ctx, *room.SpaceID, mentionRoleIDs, canMassMention); err == nil {
			mentionRoleIDs = pingable
		}
	}

	// After automod: answering someone is not the mention spam its limit is about.
	if in.ReplyMention {
		target := s.replyPingTarget(ctx, roomID, in.ReplyToID.Int64Ptr())
		if target != 0 && target != userID && !slices.Contains(mentionUserIDs, target) {
			mentionUserIDs = append(mentionUserIDs, target)
		}
	}

	timing.Mark(ctx, "msg_policy")
	msgID := id.Next()
	m := &Message{
		RoomID:          roomID,
		ID:              msgID,
		SenderID:        userID,
		SenderDeviceID:  int64(in.SenderDeviceID),
		Ciphertext:      ciphertext,
		Plaintext:       plaintext,
		ReplyToID:       in.ReplyToID.Int64Ptr(),
		Mentions:        mentionUserIDs,
		MentionEveryone: mentionEveryone,
		MentionRoles:    mentionRoleIDs,
	}
	m.setMentionsHere(mentionHere)
	m.SetAttachments(attachments)
	m.SetEmbeds(embeds)
	m.SetInteraction(in.Interaction)
	m.SetComponents(components)
	if snap != nil {
		m.Flags |= FlagHasSnapshot
		m.SetSnapshot(snap)
		m.SetReference(fref)
	}
	ctx, gatewayReceipt := beginGatewayMutation(ctx, s.repo)
	if err := s.createWithSlowmode(ctx, room, m, 0); err != nil {
		return nil, err
	}
	timing.Mark(ctx, "msg_db_insert")
	s.warmEmbeds(m)
	s.warnAutomod(ctx, room, m, broke)
	if room.Type == rooms.TypeThread && s.threads != nil {
		// The thread is active again (unarchived if need be), the sender and the people they
		// mentioned are in it now, and the fan-out below reaches the new members too.
		s.threads.OnThreadMessage(ctx, room, userID, mentionUserIDs)
	}
	audience := s.notificationParticipants(ctx, room, m, participants)
	s.claimUploads(ctx, roomID, msgID, attachments)
	timing.Mark(ctx, "msg_threads_uploads")
	if err := s.rooms.UpdateLastMessageID(ctx, roomID, lastMessageParticipants(room, participants), msgID); err != nil {
		// non-fatal: message is stored
	}
	timing.Mark(ctx, "msg_last_message")
	if s.markOwnMessageRead(ctx, userID, room, roomID, msgID) {
		s.pushRead(ctx, userID, room, msgID)
	}
	timing.Mark(ctx, "msg_read_state")
	// Role mentions (<@&roleId>) were parsed into mentionRoleIDs above but, until this
	// expansion, were never turned into anyone's mention count - the message rendered the
	// role as a highlighted mention, but nobody holding that role ever got a badge for it.
	notifyUserIDs := mentionUserIDs
	var fromRoles []int64
	if len(mentionRoleIDs) > 0 && room.SpaceID != nil && s.spaceAuth != nil {
		if held, err := s.spaceAuth.ListSpaceMemberUserIDsByRoles(ctx, *room.SpaceID, mentionRoleIDs, canMassMention); err == nil {
			fromRoles = held
			notifyUserIDs = append(append([]int64{}, mentionUserIDs...), held...)
		}
	}
	var roleMentioned []int64
	notify := s.mentionNotifySet(ctx, m, audience, notifyUserIDs)
	if len(notify) > 0 {
		if err := s.rooms.IncrementMentionCounts(ctx, roomID, notify); err != nil {
			// non-fatal: message is stored, mention badges just won't reflect this one
		} else {
			roleMentioned = roleMentionRecipients(notify, fromRoles)
		}
	}
	timing.Mark(ctx, "msg_mentions")
	pushTo, pushAll := pushMentioned(m, notifyUserIDs, notify)
	s.pushMessage(ctx, room, m, audience, pushTo, pushAll, len(attachments))
	timing.Mark(ctx, "msg_push")
	if s.redis != nil && s.cfg != nil {
		if deliverToUser != 0 {
			stargate.PublishToUserIn(ctx, s.redis, deliverToUser, s.roomScope(ctx, room, roomID), "MESSAGE_CREATE", s.messageEventPayloadEnriched(ctx, m), s.region())
		} else {
			gatewayReceipt.complete(ctx, roomID, m.ID, s.publishRoom(ctx, room, roomID, "MESSAGE_CREATE", s.messageEventPayloadEnriched(ctx, m)))
		}
	}
	// Role holders' badges, which their clients cannot work out from MESSAGE_CREATE alone.
	s.publishRoleMentionCounts(room, msgID, roleMentioned)
	timing.Mark(ctx, "msg_publish")
	if s.federator != nil {
		s.federator.AfterMessageCreated(ctx, roomID, participants, m)
	}
	timing.Mark(ctx, "msg_federation")
	if s.bridgeFeed != nil {
		s.bridgeFeed.MessageCreated(ctx, room, m)
	}
	timing.Mark(ctx, "msg_bridges")
	return m, nil
}

// markOwnMessageRead advances the sender's read cursor to the message they just wrote and
// says whether it moved.
//
// Sending also marks the room read for the sender up to their own new message - otherwise
// the last_message_id bump makes the room look unread to the sender's own client(s) (and any
// other device they're signed into) until they re-open it, since nothing else ever advances
// *their* read cursor past a message they wrote themselves. MESSAGE_ACK is the same event
// multi-device read-sync already uses, so no separate client-side handling is needed for this.
func (s *Service) markOwnMessageRead(ctx context.Context, userID int64, room *rooms.Room, roomID, msgID int64) bool {
	ctx, readReceipt := rooms.BeginReadMutation(ctx, s.rooms, room)
	if err := s.rooms.UpdateReadState(ctx, userID, roomID, msgID); err != nil {
		return false
	}
	// Mirrors rooms.Service.Ack's baseline snapshot - without this, a user who was
	// ever @mentioned (or @everyone'd) in a space channel keeps showing that channel
	// as unread indefinitely, surviving even a reload, because the mention badge is
	// computed server-side as (room_mention_counts total - this baseline) and nothing
	// else ever advances the baseline. UpdateReadState above only clears the
	// (unused) legacy mention_count column, not the real baseline, except under
	// regional private-room recovery where UpdateReadState advances the baseline
	// atomically inside the cursor LWT.
	if !readReceipt.HandlesMentionBaseline() {
		if total, mcErr := s.rooms.GetMentionCount(ctx, userID, roomID); mcErr == nil {
			_ = s.rooms.SetMentionCountBaseline(ctx, userID, roomID, int64(total))
		}
	}
	if s.redis != nil && s.cfg != nil {
		publishErr := stargate.PublishToUserIn(ctx, s.redis, userID, s.roomScope(ctx, room, roomID), "MESSAGE_ACK", map[string]interface{}{
			"room_id":              id.Format(roomID),
			"message_id":           id.Format(msgID),
			"last_read_message_id": id.Format(msgID),
		}, s.region())
		readReceipt.Complete(ctx, userID, roomID, publishErr)
	}
	return true
}

// Get returns one message with its reactions as userID sees them. In a channel hosted
// elsewhere the origin answers, as it does for history: what it refuses is refused, whatever
// was relayed here. Only when it cannot be reached is the local copy read.
func (s *Service) Get(ctx context.Context, userID, roomID, msgID int64) (*Message, []ReactionSummary, error) {
	room, _, err := s.authorize(ctx, userID, roomID, permissions.PermViewRoom, permissions.PermReadMessageHistory)
	if err != nil {
		return nil, nil, err
	}
	var unreachable error
	if origin := s.remoteOrigin(ctx, room); origin != "" {
		msg, reactions, rerr := s.federator.GetRemote(ctx, origin, room, userID, msgID)
		if rerr == nil {
			return msg, reactions, nil
		}
		if !originDown(rerr) {
			return nil, nil, rerr
		}
		logger.Warn("messages", "message %d in room %d from %s: %v (serving the local copy)", msgID, roomID, origin, rerr)
		unreachable = rerr
	}
	msg, err := s.repo.GetByID(ctx, roomID, msgID)
	if err != nil {
		return nil, nil, err
	}
	if msg == nil || (msg.DeletedAt != nil && !msg.DeletedAt.IsZero()) {
		if unreachable != nil {
			return nil, nil, unreachable
		}
		return nil, nil, ErrMessageNotFound
	}
	reactions, err := s.Reactions(ctx, userID, roomID, msgID)
	if err != nil {
		return nil, nil, err
	}
	return msg, reactions, nil
}

func (s *Service) List(ctx context.Context, userID, roomID int64, beforeID *int64, limit int) ([]Message, error) {
	msgs, _, err := s.ListWithReactions(ctx, userID, roomID, beforeID, limit)
	return msgs, err
}

// ListWithReactions is a page of history with each message's reaction summary as
// userID sees it. A channel of a space hosted elsewhere is read from the origin, which
// has all of it (this instance only holds what was relayed since a local member
// joined); if the origin cannot be reached, that local copy is served instead. A refusal
// is not that: it stands, or the copy would show what the origin just said no to.
func (s *Service) ListWithReactions(ctx context.Context, userID, roomID int64, beforeID *int64, limit int) ([]Message, map[int64][]ReactionSummary, error) {
	room, _, err := s.authorize(ctx, userID, roomID, permissions.PermViewRoom, permissions.PermReadMessageHistory)
	if err != nil {
		return nil, nil, err
	}
	if origin := s.remoteOrigin(ctx, room); origin != "" {
		msgs, reactions, rerr := s.federator.ListRemote(ctx, origin, room, userID, beforeID, limit)
		if rerr == nil {
			return msgs, reactions, nil
		}
		if !originDown(rerr) {
			return nil, nil, rerr
		}
		logger.Warn("messages", "history for room %d from %s: %v (serving the local copy)", roomID, origin, rerr)
	}
	msgs, err := s.repo.List(ctx, roomID, beforeID, limit)
	if err != nil {
		return nil, nil, err
	}
	ids := make([]int64, len(msgs))
	for i := range msgs {
		ids[i] = msgs[i].ID
	}
	reactions, err := s.ReactionsForMessages(ctx, roomID, ids, userID)
	if err != nil {
		// Non-fatal: history is still useful without reaction counts.
		logger.Err("messages", err, map[string]any{"room_id": roomID})
		reactions = nil
	}
	return msgs, reactions, nil
}

// reactionsFor loads each message's reaction summary as userID sees it; a failure is
// non-fatal (history is still useful without counts), so it returns nil rather than erroring.
func (s *Service) reactionsFor(ctx context.Context, roomID int64, msgs []Message, userID int64) map[int64][]ReactionSummary {
	ids := make([]int64, len(msgs))
	for i := range msgs {
		ids[i] = msgs[i].ID
	}
	reactions, err := s.ReactionsForMessages(ctx, roomID, ids, userID)
	if err != nil {
		logger.Err("messages", err, map[string]any{"room_id": roomID})
		return nil
	}
	return reactions
}

// ListAfterWithReactions is a page of history immediately AFTER afterID, oldest-first - for
// resuming downward infinite scroll out of a jumped-to window.
func (s *Service) ListAfterWithReactions(ctx context.Context, userID, roomID, afterID int64, limit int) ([]Message, map[int64][]ReactionSummary, error) {
	room, _, err := s.authorize(ctx, userID, roomID, permissions.PermViewRoom, permissions.PermReadMessageHistory)
	if err != nil {
		return nil, nil, err
	}
	// A channel hosted elsewhere: the origin has the whole history, this copy only what
	// was relayed since a local member joined (same fallback rule as ListWithReactions).
	if origin := s.remoteOrigin(ctx, room); origin != "" {
		msgs, reactions, rerr := s.federator.ListAfterRemote(ctx, origin, room, userID, afterID, limit)
		if rerr == nil {
			return msgs, reactions, nil
		}
		if !originDown(rerr) {
			return nil, nil, rerr
		}
		logger.Warn("messages", "history after %d for room %d from %s: %v (serving the local copy)", afterID, roomID, origin, rerr)
	}
	msgs, err := s.repo.ListAfter(ctx, roomID, afterID, limit)
	if err != nil {
		return nil, nil, err
	}
	return msgs, s.reactionsFor(ctx, roomID, msgs, userID), nil
}

// ListAroundWithReactions returns a window of history centred on aroundID - about half the limit
// older, the message itself, then half newer, oldest-first - so the client can jump to a message
// that isn't loaded (a reply target, a search hit) and read outward in both directions. A
// deleted/absent target just yields the messages that surround where it was.
func (s *Service) ListAroundWithReactions(ctx context.Context, userID, roomID, aroundID int64, limit int) ([]Message, map[int64][]ReactionSummary, error) {
	room, _, err := s.authorize(ctx, userID, roomID, permissions.PermViewRoom, permissions.PermReadMessageHistory)
	if err != nil {
		return nil, nil, err
	}
	if limit <= 0 || limit > 100 {
		limit = 50
	}
	if origin := s.remoteOrigin(ctx, room); origin != "" {
		msgs, reactions, rerr := s.federator.ListAroundRemote(ctx, origin, room, userID, aroundID, limit)
		if rerr == nil {
			// Older origins can return 101 rows for limit=1. Keep the window
			// centred on the target even when it is missing or near an edge.
			if len(msgs) > limit {
				i := 0
				for i < len(msgs) && msgs[i].ID < aroundID {
					i++
				}
				start := min(max(i-limit/2, 0), len(msgs)-limit)
				msgs = msgs[start : start+limit]
			}
			return msgs, reactions, nil
		}
		if !originDown(rerr) {
			return nil, nil, rerr
		}
		logger.Warn("messages", "history around %d for room %d from %s: %v (serving the local copy)", aroundID, roomID, origin, rerr)
	}
	// Reserve a place for the target only if it exists. A zero repository limit
	// means "use the default page size", so skip empty sides entirely.
	target, err := s.repo.GetByID(ctx, roomID, aroundID)
	if err != nil {
		return nil, nil, err
	}
	combined := make([]Message, 0, limit)
	if half := limit / 2; half > 0 {
		older, err := s.repo.List(ctx, roomID, &aroundID, half)
		if err != nil {
			return nil, nil, err
		}
		for i := len(older) - 1; i >= 0; i-- {
			combined = append(combined, older[i])
		}
	}
	if target != nil && (target.DeletedAt == nil || target.DeletedAt.IsZero()) {
		combined = append(combined, *target)
	}
	if remaining := limit - len(combined); remaining > 0 {
		newer, err := s.repo.ListAfter(ctx, roomID, aroundID, remaining)
		if err != nil {
			return nil, nil, err
		}
		combined = append(combined, newer...)
	}
	return combined, s.reactionsFor(ctx, roomID, combined, userID), nil
}

func (s *Service) Edit(ctx context.Context, userID, roomID, msgID int64, in *EditMessageInput) (*Message, error) {
	if err := validateContent(in.Plaintext, in.Ciphertext); err != nil {
		return nil, err
	}
	if (in.Mentions != nil && len(*in.Mentions) > MaxMentionsPerMessage) || len(in.MentionRoles) > MaxMentionsPerMessage {
		return nil, ErrTooManyMentions
	}
	// Only a bot puts embeds on a message, and in a space room only with Embed Links; taking
	// them off (null or []) needs neither.
	hasEmbeds := len(in.Embeds.List) > 0
	need := []int64{permissions.PermViewRoom}
	if hasEmbeds {
		if err := s.requireBot(ctx, userID); err != nil {
			return nil, err
		}
		need = append(need, permissions.PermEmbedLinks)
	}
	var components []Component
	if len(in.Components.List) > 0 {
		var err error
		if components, err = s.checkComponents(ctx, userID, in.Components.List); err != nil {
			return nil, err
		}
	}
	room, participants, err := s.authorize(ctx, userID, roomID, need...)
	if err != nil {
		return nil, err
	}
	if err := s.refuseTimedOut(ctx, userID, room); err != nil {
		return nil, err
	}
	// What a bot edits is in the clear, in an encrypted room of a space too (answer.go).
	clear := roomE2EEOff(room)
	if !clear {
		if err := s.requireBot(ctx, userID); err == nil {
			if room.SpaceID == nil {
				return nil, ErrBotEncrypted
			}
			clear = true
		} else if !errors.Is(err, ErrEmbedsForBots) {
			return nil, err
		}
	}
	if origin := s.remoteOrigin(ctx, room); origin != "" {
		// The origin gets the embeds in their stored form. An attachment:// names one of the
		// message's files, which the copy relayed here lists as the origin does.
		fwd := in
		if strayBody(clear, in.Plaintext, in.Ciphertext) {
			cp := *in
			cp.Plaintext, cp.Ciphertext = roomBody(clear, in.Plaintext, in.Ciphertext)
			fwd = &cp
		}
		if hasEmbeds {
			var files []Attachment
			if local, gerr := s.repo.GetByID(ctx, roomID, msgID); gerr == nil && local != nil {
				files = local.Attachments()
			}
			embeds, nerr := NormalizeEmbeds(in.Embeds.List, files)
			if nerr != nil {
				return nil, nerr
			}
			cp := *fwd
			cp.Embeds = EmbedList{Set: true, List: embeds}
			fwd = &cp
		}
		if in.Components.Set {
			cp := *fwd
			cp.Components.List = components
			fwd = &cp
		}
		return s.federator.EditRemote(ctx, origin, room, userID, msgID, fwd)
	}
	msg, err := s.repo.GetByID(ctx, roomID, msgID)
	if err != nil || msg == nil {
		return nil, ErrMessageNotFound
	}
	if msg.SnapshotJSON != "" {
		return nil, ErrForwardEdit
	}
	if msg.SenderID != userID {
		return nil, ErrForbidden
	}
	// A bridged message's sender is the bot driving the bridge, but it is edited through the
	// bridge (by external id), where the puppet's identity and rules hold.
	if msg.WebhookID != nil {
		return nil, ErrForbidden
	}
	if msg.DeletedAt != nil && !msg.DeletedAt.IsZero() {
		return nil, ErrMessageNotFound
	}
	// An edit is a write for the thread's archive and lock rules (the bit itself is not what
	// is being checked here - own messages are always editable).
	if room.Type == rooms.TypeThread {
		if err := s.checkChannelPerms(ctx, userID, roomID, room, permissions.PermManageMessages); err == ErrThreadLocked || err == ErrThreadArchived {
			return nil, err
		}
	}
	// Write to whichever column this room actually uses for content - previously this
	// always wrote `ciphertext` regardless of the room's E2EE setting, so editing a
	// message was effectively broken in any plaintext (non-E2EE) room.
	var ciphertext, plaintext string
	var stored, storedComponents *string
	policy := s.sendPolicy(ctx, userID, roomID, room)
	var broke *automod.Hit
	if clear && !s.ClearEdit(ctx, room, msg) {
		return nil, ErrBotEncrypted
	}
	if clear {
		plaintext = in.Plaintext
		embeds := msg.Embeds()
		if in.Embeds.Set {
			// An embed image may name a file the message already carries (attachment://).
			if embeds, err = NormalizeEmbeds(in.Embeds.List, msg.Attachments()); err != nil {
				return nil, err
			}
			j := encodeEmbeds(embeds)
			stored = &j
		}
		if in.Components.Set {
			j := encodeComponents(components)
			storedComponents = &j
		} else {
			components = msg.Components()
		}
		// What the message will say is held to the space automod's content rules, as a send
		// is, or an edit would carry an invite link past them. Repeating oneself is a rule for
		// sends alone; the limit on mentions is held to below.
		text := plaintext
		if text == "" {
			text = msg.Plaintext
		}
		text = withComponentsText(withEmbedsText(text, embeds), components)
		broke = s.automodHit(room, policy, text)
		if err := s.refuseAutomod(ctx, room, userID, "", broke); err != nil {
			return nil, err
		}
		if err := s.enforceAutomodContent(ctx, room, policy, text); err != nil {
			return nil, err
		}
	} else {
		ciphertext = in.Ciphertext
	}
	// The column this room uses must actually be filled: a client that sent only the
	// other one would otherwise blank the message out. An edit of the embeds alone keeps
	// the text, but must not leave a message with nothing in it at all.
	if ciphertext == "" && plaintext == "" && stored == nil && storedComponents == nil {
		return nil, ErrInvalidInput
	}
	if stored != nil && *stored == "" && plaintext == "" && msg.Plaintext == "" && len(msg.Attachments()) == 0 {
		return nil, ErrInvalidInput
	}
	ctx, gatewayReceipt := beginGatewayMutation(ctx, s.repo)
	var updated *Message
	for attempt := 1; ; attempt++ {
		// Who the new text mentions: read from it, or in an encrypted room said by the client.
		// An edit of the embeds alone, or one that says nothing about it, changes nobody.
		var to *Mentioned
		if clear && plaintext != "" {
			q := s.editedMentions(ctx, msg, plaintext)
			to = &q
		} else if !clear {
			to = in.DeclaredMentions()
		}
		var write *MentionWrite
		if to != nil {
			if err := s.enforceAutomodEditedMentions(ctx, policy, msg, *to); err != nil {
				return nil, err
			}
			write = &MentionWrite{From: msg, To: s.allowedMentions(ctx, room, msg, *to)}
		}
		if plaintext != "" {
			if err := s.keepVersion(ctx, room, msg, plaintext); err != nil {
				return nil, err
			}
		}
		updated, err = s.repo.Update(ctx, roomID, msgID, ciphertext, plaintext, stored, storedComponents, write)
		if !errors.Is(err, errEditRaced) || attempt == editAttempts {
			break
		}
		if msg, err = s.repo.GetByID(ctx, roomID, msgID); err != nil {
			return nil, err
		} else if msg == nil || (msg.DeletedAt != nil && !msg.DeletedAt.IsZero()) {
			s.forgetVersions(ctx, room, msgID) // deleted between the version and the edit
			return nil, ErrMessageNotFound
		}
	}
	if err != nil {
		return nil, err
	}
	if updated == nil {
		return nil, ErrMessageNotFound
	}
	if stored != nil {
		s.warmEmbeds(updated)
	}
	s.warnAutomod(ctx, room, updated, broke)
	if s.redis != nil && s.cfg != nil {
		gatewayReceipt.complete(ctx, roomID, msgID, s.publishRoom(ctx, room, roomID, "MESSAGE_UPDATE", s.messageUpdatePayload(ctx, updated)))
	}
	s.reconcileMentions(ctx, room, participants, msg, updated, false)
	if s.federator != nil {
		s.federator.AfterMessageEdited(ctx, roomID, participants, updated)
	}
	if s.bridgeFeed != nil {
		s.bridgeFeed.MessageUpdated(ctx, room, updated)
	}
	s.publishedEdited(ctx, room, updated)
	return updated, nil
}

func (s *Service) Delete(ctx context.Context, userID, roomID, msgID int64) error {
	room, participants, err := s.authorize(ctx, userID, roomID, permissions.PermViewRoom)
	if err != nil {
		return err
	}
	if origin := s.remoteOrigin(ctx, room); origin != "" {
		return s.federator.DeleteRemote(ctx, origin, room, userID, msgID)
	}
	msg, err := s.repo.GetByID(ctx, roomID, msgID)
	if err != nil || msg == nil {
		return ErrMessageNotFound
	}
	if msg.SenderID != userID {
		if room.SpaceID != nil && (room.Type == rooms.TypeSpaceText || room.Type == rooms.TypeSpaceVoice || room.Type == rooms.TypeThread) {
			if err := s.checkChannelPerms(ctx, userID, roomID, room, permissions.PermManageMessages); err != nil {
				return err
			}
		} else {
			return ErrForbidden
		}
	}
	return s.removeMessage(ctx, room, roomID, participants, msg, userID, false)
}

// removeMessage soft-deletes a message whose deletion is authorized, with everything a delete
// sets right (pin, thread count, badges, read cursors, files) and tells the room and the
// federation. actorID is who deleted it (0 for a webhook deleting its own); expired says that nobody
// did, the room's retention rule ran out on it.
func (s *Service) removeMessage(ctx context.Context, room *rooms.Room, roomID int64, participants []int64, msg *Message, actorID int64, expired bool) error {
	msgID := msg.ID
	ctx, gatewayReceipt := beginGatewayMutation(ctx, s.repo)
	if deleted, err := s.repo.SoftDelete(ctx, roomID, msgID); err != nil || !deleted {
		return err
	}
	s.dropPinOnDelete(ctx, room, roomID, msg, actorID)
	s.dropVersions(ctx, room, msg)
	if room.Type == rooms.TypeThread && s.threads != nil {
		s.threads.OnThreadMessageDeleted(ctx, room)
	}
	// Space channels have no room_participants rows, so authorize() leaves `participants` empty
	// for them. Both the read-cursor heal and the mention rollback below fan out per user, so
	// resolve the real recipient set (the space's members) first - passing the empty slice left
	// every member's rooms_by_user row and mention counter untouched, which is exactly why a
	// deleted space-room message left a phantom unread / phantom mention badge that survived
	// reloads. For PMs this is the participant list unchanged. Only a mention needs the whole list.
	fanout := participants
	if len(msg.Mentions) > 0 || msg.MentionEveryone || len(msg.MentionRoles) > 0 {
		fanout = s.spaceParticipants(ctx, room, participants)
	}
	// A mention inside the deleted message would otherwise leave a red badge nothing can clear:
	// the read cursor (healed just below) can't advance past a message that no longer exists, so
	// opening the room never acks it away. Roll the mention counter back by one for everyone who
	// still has this mention outstanding.
	s.rollbackDeletedMentions(ctx, room, fanout, msg)
	// Deleting the room's newest message leaves last_message_id pointing at a row that no
	// longer exists. The per-user read cursor can never advance to it (there's nothing left to
	// read up to), so the room shows a permanent unread that only clears while you're actually
	// inside it. Advance last_message_id to the newest surviving message - or clear it if that
	// was the last message. Best-effort: a failure here must not fail the delete itself.
	// `lastChanged` records that this delete moved the room's newest message, so the event
	// below can carry the new last_message_id and clients heal their read cursor without a
	// reload (otherwise their cached last_message_id keeps a phantom unread alive).
	lastChanged := false
	var newLast *int64
	previewHandled := false
	if gatewayReceipt != nil && gatewayReceipt.repository.previewRecovery && ((room.Type == rooms.TypeSpaceText && room.SpaceID != nil) || ((room.Type == rooms.TypePM || room.Type == rooms.TypeGroupPM) && room.SpaceID == nil)) {
		latest, handled, err := rooms.RepairMessagePreview(ctx, gatewayReceipt.repository.session, roomID)
		previewHandled = handled || err != nil
		if err == nil && handled {
			newLast = latest
			lastChanged = true
		}
	}
	if !previewHandled && room.LastMessageID != nil && *room.LastMessageID == msgID {
		if prev, perr := s.repo.List(ctx, roomID, &msgID, 1); perr == nil {
			lastChanged = true
			if len(prev) > 0 {
				newLast = &prev[0].ID
				_ = s.rooms.UpdateLastMessageID(ctx, roomID, lastMessageParticipants(room, fanout), prev[0].ID)
			} else {
				_ = s.rooms.ClearLastMessageID(ctx, roomID, lastMessageParticipants(room, fanout))
			}
		}
	}
	s.cleanupAttachments(ctx, roomID, msg.Attachments())
	if s.redis != nil && s.cfg != nil {
		payload := map[string]interface{}{
			"room_id":    id.Format(roomID),
			"message_id": id.Format(msgID),
		}
		if expired {
			payload["expired"] = true
		}
		if lastChanged {
			if newLast != nil {
				payload["last_message_id"] = id.Format(*newLast)
			} else {
				payload["last_message_id"] = nil
			}
		}
		gatewayReceipt.complete(ctx, roomID, msgID, s.publishRoom(ctx, room, roomID, "MESSAGE_DELETE", payload))
	}
	if s.federator != nil {
		s.federator.AfterMessageDeleted(ctx, roomID, participants, msgID)
	}
	// How long the other side of a bridge keeps things is its own affair.
	if s.bridgeFeed != nil && !expired {
		s.bridgeFeed.MessageDeleted(ctx, room, msg, actorID)
	}
	s.publishedDeleted(ctx, room, msg)
	return nil
}

// rollbackDeletedMentions lowers the mention counter by one for everyone the deleted message
// mentioned who still has that mention outstanding, and tells each of them live so the red
// badge clears without a reload. Without this, a mention inside a deleted message is a badge
// that can never go away: the delete heals the read cursor down to a surviving message, so
// opening the room acks nothing and the counter is never reset. Best-effort; a space @everyone
// expands to the member set (fanout) exactly as message creation did when it incremented them.
// lastMessageParticipants returns the user IDs whose rooms_by_user.last_message_id row
// should be updated. PMs and group PMs sort their sidebar by rooms_by_user.last_message_id,
// whereas space rooms (and their threads) read rooms.last_message_id directly — skipping
// per-member fan-out turns O(members) ScyllaDB batches per space message into a single write.
func lastMessageParticipants(room *rooms.Room, participants []int64) []int64 {
	if room != nil && room.SpaceID != nil {
		return nil
	}
	return participants
}

var (
	rollbackPoolOnce sync.Once
	rollbackPoolCh   [4]chan func()
)

// enqueueRollback runs fn in the background. Jobs for one message share a worker, so an edit's
// badges are settled before those of the delete that follows it.
func enqueueRollback(msgID int64, fn func()) {
	rollbackPoolOnce.Do(func() {
		for i := range rollbackPoolCh {
			rollbackPoolCh[i] = make(chan func(), 64)
			safego.Go("messages-rollback", func() {
				for job := range rollbackPoolCh[i] {
					safego.Run("messages-rollback", job)
				}
			})
		}
	})
	select {
	case rollbackPoolCh[uint64(msgID)%uint64(len(rollbackPoolCh))] <- fn:
	default:
		fn()
	}
}

func (s *Service) rollbackDeletedMentions(ctx context.Context, room *rooms.Room, fanout []int64, msg *Message) {
	if msg == nil {
		return
	}
	s.badgeWork(ctx, msg.ID, len(fanout), func(ctx context.Context) {
		s.rollbackDeletedMentionsSync(ctx, room, fanout, msg)
	})
}

func (s *Service) rollbackDeletedMentionsSync(ctx context.Context, room *rooms.Room, fanout []int64, msg *Message) {
	if msg.Silent() {
		return // it moved no badge
	}
	notifyUserIDs := msg.Mentions
	if fromRoles := s.roleMentionHolders(ctx, room, msg); len(fromRoles) > 0 {
		notifyUserIDs = append(append([]int64{}, msg.Mentions...), fromRoles...)
	}
	everyone := msg.MentionEveryone && (!msg.MentionsHere() || s.hereRemembered(ctx, msg.ID))
	s.takeBackMentions(ctx, room, msg.ID, s.withoutUncounted(ctx, msg.ID, resolveMentionNotifySet(msg.SenderID, fanout, notifyUserIDs, everyone)))
}

// takeBackMentions lowers the badge of everyone in notify who still has msgID's mention
// outstanding, and tells them.
func (s *Service) takeBackMentions(ctx context.Context, room *rooms.Room, msgID int64, notify []int64) {
	if len(notify) == 0 {
		return
	}
	var toDecrement []int64
	newCounts := make(map[int64]int64, len(notify))
	for _, uid := range notify {
		total, err := s.rooms.GetMentionCount(ctx, uid, room.ID)
		if err != nil {
			continue
		}
		baseline := int64(0)
		row, rerr := s.rooms.GetRoomRow(ctx, uid, room.ID)
		if rerr != nil {
			continue // cannot safely decide whether this particular mention is unread
		}
		if row != nil {
			// A positive display count may belong entirely to newer messages.
			// Deleting a mention already behind the read cursor must not consume it.
			if row.LastReadMessageID != nil && msgID <= *row.LastReadMessageID {
				continue
			}
			if row.MentionCountBaseline != nil {
				baseline = *row.MentionCountBaseline
			}
		}
		// Already acked past this mention for this user - decrementing now would push the
		// counter under their baseline and swallow their next real mention.
		if int64(total) <= baseline {
			continue
		}
		toDecrement = append(toDecrement, uid)
		nd := int64(total) - 1 - baseline
		if nd < 0 {
			nd = 0
		}
		newCounts[uid] = nd
	}
	if len(toDecrement) == 0 {
		return
	}
	if err := s.rooms.DecrementMentionCounts(ctx, room.ID, toDecrement); err != nil {
		return
	}
	if s.redis == nil || s.cfg == nil {
		return
	}
	sc := s.roomScope(ctx, room, room.ID)
	for _, uid := range toDecrement {
		stargate.PublishToUserIn(ctx, s.redis, uid, sc, "MESSAGE_MENTION_UPDATE", map[string]interface{}{
			"room_id":       id.Format(room.ID),
			"mention_count": newCounts[uid],
		}, s.region())
	}
}

// UploadsConfigured reports whether Nebula is set up for attachment storage.
func (s *Service) UploadsConfigured() bool {
	return s.cfg != nil && strings.TrimSpace(s.cfg.Nebula.BaseURL) != "" && strings.TrimSpace(s.cfg.Nebula.UploadSecret) != ""
}

// MaxAttachmentBytes is the per-file cap (for client-facing error messages).
func (s *Service) MaxAttachmentBytes() int64 {
	if s.cfg == nil || s.cfg.Nebula.AttachmentMaxBytes <= 0 {
		return 25 * 1024 * 1024
	}
	return int64(s.cfg.Nebula.AttachmentMaxBytes)
}

// UploadAttachment stores one file on Nebula for later use by a message from the same
// user in the same room. Authorization is the same as sending a message. The registry
// row is what Create later validates against, so nobody can attach someone else's
// upload (or one from another room) to their message.
func (s *Service) UploadAttachment(ctx context.Context, userID, roomID int64, in *UploadAttachmentInput) (*Attachment, error) {
	if !s.UploadsConfigured() {
		return nil, ErrUploadsDisabled
	}
	if in == nil || in.Body == nil || in.Size <= 0 {
		return nil, ErrInvalidInput
	}
	if in.Size > s.MaxAttachmentBytes() {
		return nil, ErrAttachmentTooLarge
	}
	room, _, err := s.authorize(ctx, userID, roomID, permissions.PermSendMessages, permissions.PermAttachFiles)
	if err != nil {
		return nil, err
	}
	// The server, not the form field, decides which rooms are encrypted: a file in an
	// end-to-end encrypted room is uploaded as ciphertext (its key and name travel inside
	// the message), and a plaintext room's file is not.
	if in.Encrypted != !roomE2EEOff(room) {
		return nil, ErrInvalidInput
	}
	return s.storeUpload(ctx, userID, roomID, in)
}

// storeUpload puts one file on Nebula and registers it for uploaderID (a user, or a webhook
// for its own execute) in roomID, unclaimed until a message uses it. The caller has checked
// who may upload there.
func (s *Service) storeUpload(ctx context.Context, uploaderID, roomID int64, in *UploadAttachmentInput) (*Attachment, error) {
	attID := id.Next()
	row := &AttachmentRow{
		RoomID:     roomID,
		ID:         attID,
		UploaderID: uploaderID,
		Size:       in.Size,
		Encrypted:  in.Encrypted,
		CreatedAt:  time.Now().UTC(),
	}
	// Snowflakes are close to sequential, so a key built from ids alone could be guessed by
	// anyone who knows the room id (a former member, say) and walked to enumerate every
	// file ever posted. The random segment makes the CDN URL unguessable - the only
	// access control Nebula has, since it serves objects to anyone holding the URL.
	var nonce [12]byte
	if _, err := rand.Read(nonce[:]); err != nil {
		return nil, err
	}
	dir := "attachments/" + id.Format(roomID) + "/" + id.Format(attID) + "-" + hex.EncodeToString(nonce[:])
	var key, contentType string
	if in.Encrypted {
		// Opaque blob: the real name/type/dimensions are inside the message ciphertext.
		key = dir + "/blob"
		contentType = "application/octet-stream"
	} else {
		row.Filename = safeFilename(in.Filename)
		row.ContentType = safeContentType(in.ContentType, row.Filename)
		if in.Width > 0 && in.Height > 0 && in.Width <= 20000 && in.Height <= 20000 {
			row.Width, row.Height = in.Width, in.Height
		}
		key = dir + "/" + row.Filename
		contentType = row.ContentType
	}
	if err := nebula.Put(ctx, s.cfg.Nebula.BaseURL, s.cfg.Nebula.UploadSecret, key, in.Body, contentType, in.Size); err != nil {
		logger.Err("messages", err, map[string]any{"room_id": roomID, "key": key})
		return nil, ErrAttachmentBadUpload
	}
	row.URL = nebula.ObjectURL(s.cfg.Nebula.BaseURL, s.cfg.Nebula.PublicURL, key)
	if err := s.repo.CreateAttachment(ctx, row); err != nil {
		_ = nebula.Delete(ctx, s.cfg.Nebula.BaseURL, s.cfg.Nebula.UploadSecret, key)
		return nil, err
	}
	s.trackPendingUpload(ctx, roomID, attID)
	a := row.ToAttachment()
	return &a, nil
}

// claimAttachments validates that every referenced upload belongs to this sender in this
// room and hasn't been used by another message yet, returning their wire forms.
func (s *Service) claimAttachments(ctx context.Context, userID, roomID int64, ids []string, wantEncrypted bool) ([]Attachment, error) {
	if len(ids) == 0 {
		return nil, nil
	}
	if len(ids) > MaxAttachmentsPerMessage {
		return nil, ErrTooManyAttachments
	}
	seen := make(map[int64]struct{}, len(ids))
	out := make([]Attachment, 0, len(ids))
	for _, raw := range ids {
		aid, err := id.Parse(raw)
		if err != nil {
			return nil, ErrAttachmentNotFound
		}
		if _, dup := seen[aid]; dup {
			continue
		}
		seen[aid] = struct{}{}
		row, err := s.repo.GetAttachment(ctx, roomID, aid)
		if err != nil {
			return nil, err
		}
		if row == nil || row.UploaderID != userID || row.MessageID != nil || row.Encrypted != wantEncrypted {
			return nil, ErrAttachmentNotFound
		}
		out = append(out, row.ToAttachment())
	}
	return out, nil
}

// cleanupAttachments removes a deleted message's blobs and registry rows. Best-effort:
// the message is already gone from the room; a leftover blob is a storage leak, not a
// correctness problem, and gets logged.
func (s *Service) cleanupAttachments(ctx context.Context, roomID int64, list []Attachment) {
	if len(list) == 0 {
		return
	}
	for _, a := range list {
		aid, err := id.Parse(a.ID)
		if err != nil {
			continue
		}
		// Only a blob this instance registered for this very attachment is ours to delete.
		// The URL on the message is not enough: a message relayed from another instance
		// carries whatever URLs its sender's instance put there, and one that happened to
		// point into our own CDN would otherwise name somebody else's avatar or upload.
		row, rerr := s.repo.GetAttachment(ctx, roomID, aid)
		_ = s.repo.DeleteAttachment(ctx, roomID, aid)
		if rerr != nil || row == nil || row.URL != a.URL {
			continue
		}
		if !s.UploadsConfigured() || !s.ownsAttachment(a.URL) {
			continue
		}
		if key := nebula.KeyFromURL(a.URL); key != "" {
			if err := nebula.Delete(ctx, s.cfg.Nebula.BaseURL, s.cfg.Nebula.UploadSecret, key); err != nil {
				logger.Err("messages", err, map[string]any{"room_id": roomID, "attachment": a.ID})
			}
		}
	}
}

// ownsAttachment reports whether an attachment URL points at this instance's own CDN.
// A member of a space hosted here may have uploaded to their own instance; that blob is
// theirs to clean up, and a key derived from its URL would name nothing of ours.
func (s *Service) ownsAttachment(u string) bool {
	if s.cfg == nil {
		return false
	}
	for _, base := range []string{s.cfg.Nebula.PublicURL, s.cfg.Nebula.BaseURL} {
		base = strings.TrimRight(strings.TrimSpace(base), "/")
		if base != "" && strings.HasPrefix(u, base+"/") {
			return true
		}
	}
	return false
}

// messageEventPayload is the message object of MESSAGE_CREATE / MESSAGE_UPDATE (see
// messageToJSON for the REST one).
func (s *Service) messageEventPayload(m *Message) map[string]interface{} {
	out := map[string]interface{}{
		"room_id":          id.Format(m.RoomID),
		"id":               id.Format(m.ID),
		"sender_id":        id.Format(m.SenderID),
		"sender_device_id": id.Format(m.SenderDeviceID),
		"ciphertext":       m.Ciphertext,
		"created_at":       m.CreatedAt,
		"updated_at":       m.UpdatedAt,
	}
	if m.Plaintext != "" {
		out["plaintext"] = m.Plaintext
	}
	if m.ReplyToID != nil {
		out["reply_to_id"] = id.Format(*m.ReplyToID)
	}
	if len(m.Mentions) > 0 {
		out["mentions"] = formatIDs(m.Mentions)
	}
	if m.MentionEveryone {
		out["mention_everyone"] = true
	}
	if m.MentionsHere() {
		out["mention_here"] = true
	}
	if len(m.MentionRoles) > 0 {
		out["mention_roles"] = formatIDs(m.MentionRoles)
	}
	if atts := m.Attachments(); len(atts) > 0 {
		out["attachments"] = atts
	}
	out["embeds"] = s.embedsJSON(m)
	out["components"] = append([]Component{}, m.Components()...)
	if m.DeletedAt != nil && !m.DeletedAt.IsZero() {
		out["deleted_at"] = m.DeletedAt
	}
	if m.SystemType != "" {
		out["system_type"] = m.SystemType
		out["system_payload"] = m.SystemPayload
	}
	if m.PinnedAt != nil && !m.PinnedAt.IsZero() {
		out["pinned"] = true
		out["pinned_at"] = m.PinnedAt
		if m.PinnedBy != 0 {
			out["pinned_by"] = id.Format(m.PinnedBy)
		}
	}
	if m.ThreadID != nil {
		out["thread_id"] = id.Format(*m.ThreadID)
	}
	s.addWebhookFields(out, m)
	s.addReferenceFields(out, m)
	addInteractionFields(out, m)
	return out
}

func formatIDs(ids []int64) []string {
	out := make([]string, len(ids))
	for i, v := range ids {
		out[i] = id.Format(v)
	}
	return out
}

// parseIDStrings parses snowflake strings, silently dropping any that don't parse -
// matches parseMentions' own leniency for malformed ids in message content.
func parseIDStrings(ss []string) []int64 {
	var out []int64
	for _, s := range ss {
		if v, err := id.Parse(s); err == nil {
			out = append(out, v)
		}
	}
	return out
}

// blockedBetween reports whether either account has blocked the other, or this instance one of them.
func (s *Service) blockedBetween(ctx context.Context, a, b int64) (bool, error) {
	ua, err := s.userRepo.GetByID(ctx, a)
	if err != nil {
		return false, err
	}
	ub, err := s.userRepo.GetByID(ctx, b)
	if err != nil {
		return false, err
	}
	if ua == nil || ub == nil {
		return false, nil
	}
	if auth.Suspended(ctx, ua) || auth.Suspended(ctx, ub) {
		return true, nil
	}
	for _, v := range ua.Blocks {
		if v == b {
			return true, nil
		}
	}
	for _, v := range ub.Blocks {
		if v == a {
			return true, nil
		}
	}
	return false, nil
}
