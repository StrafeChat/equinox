package spaces

import (
	"context"
	"encoding/json"
	"strings"
	"time"

	"github.com/StrafeChat/equinox/internal/id"
	"github.com/StrafeChat/equinox/internal/logger"
	"github.com/StrafeChat/equinox/internal/modules/auth"
	"github.com/StrafeChat/equinox/internal/modules/permissions"
)

// Audit log action types (space_audit_log.action_type). Discord-style naming; the client
// maps each to a sentence. Targets: member_* -> user id, role_* -> role id, room_* ->
// room id, invite_* -> invite code, emoji_* -> emoji id, override_* -> "room:subject".
const (
	AuditSpaceUpdate       = "space_update"
	AuditRoomCreate        = "room_create"
	AuditRoomUpdate        = "room_update"
	AuditRoomDelete        = "room_delete"
	AuditRoleCreate        = "role_create"
	AuditRoleUpdate        = "role_update"
	AuditRoleDelete        = "role_delete"
	AuditMemberKick        = "member_kick"
	AuditMemberBanAdd      = "member_ban_add"
	AuditMemberBanRemove   = "member_ban_remove"
	AuditMemberRolesUpdate = "member_roles_update"
	AuditInviteCreate      = "invite_create"
	AuditInviteDelete      = "invite_delete"
	AuditVanityUpdate      = "vanity_update"
	AuditEmojiCreate       = "emoji_create"
	AuditEmojiUpdate       = "emoji_update"
	AuditEmojiDelete       = "emoji_delete"
	AuditOverrideUpdate    = "override_update"
	AuditOverrideDelete    = "override_delete"
	// A bot installed through an application's `bot` OAuth2 scope: target is the bot's
	// user id, changes carry the permissions its role was created with.
	AuditBotAdd = "bot_add"
	// Voice moderation (internal/modules/voice): target is the member acted on.
	AuditOwnershipTransfer = "ownership_transfer"

	AuditMemberVoiceMute       = "member_voice_mute"
	AuditMemberVoiceDeafen     = "member_voice_deafen"
	AuditMemberVoiceMove       = "member_voice_move"
	AuditMemberVoiceDisconnect = "member_voice_disconnect"
	// A moderator brought a member on stage in a stage room, invited them up, or moved them
	// back to the audience: changes are {"speaker": {"old", "new"}} or, for an invitation,
	// {"invited": {"old": false, "new": true}}, and always {"room_id": {"new"}}.
	AuditMemberStage = "member_stage"
)

// Ban appeals (service_appeals.go); the target is the banned user. Only a refusal has an
// entry of its own: an accepted appeal is the AuditMemberBanRemove that lifted the ban, with
// changes {"appeal": {"old": "open", "new": "accepted"}}.
const AuditMemberBanAppealDeny = "member_ban_appeal_deny"

// Timeouts (service_timeouts.go); the target is the member. Changes are {"until": {"old", "new"}}:
// when it would have ended, if there was one, and when it does. A ban that lifts itself has
// {"until": {"new"}} too. Nothing is logged when either runs out.
const (
	AuditMemberTimeout    = "member_timeout"
	AuditMemberTimeoutEnd = "member_timeout_end"
)

// The space's own automod rules (service_automod.go). A change to a rule has the rule's id as its
// target, always the name in its changes, and how many entries it had and has, not which. What
// automod did has no actor and the sender as its target; changes are the rule's name, the entry it
// matched (never the message), the room and, for a timeout, until when. For a bridged person
// there is no target but "puppet", their name. One person breaking one rule is logged once a minute.
const (
	AuditAutomodRuleCreate = "automod_rule_create"
	AuditAutomodRuleUpdate = "automod_rule_update"
	AuditAutomodRuleDelete = "automod_rule_delete"
	AuditAutomodWarn       = "automod_warn"
	AuditAutomodBlock      = "automod_block"
	AuditAutomodTimeout    = "automod_timeout"
)

// Moderator notes (service_notes.go); the target is the person the note is on. The text is
// never logged: the audit log is read by people the notes are not for.
const (
	AuditMemberNoteAdd    = "member_note_add"
	AuditMemberNoteDelete = "member_note_delete"
)

// Events (service_events.go); targets are event ids. Changes always carry the title, which an
// entry about a deleted event could not show otherwise.
const (
	AuditEventCreate = "event_create"
	AuditEventUpdate = "event_update"
	AuditEventDelete = "event_delete"
)

// Who may use a bot's commands (command_settings.go); the target is the bot. changes only
// carries "enabled", when the bot's commands were turned on or off as a whole.
const AuditCommandSettingsUpdate = "command_settings_update"

// Space profiles (member_profile.go); targets are user ids.
const (
	// A moderator changed or cleared another member's nickname: changes are
	// {"nick": {"old", "new"}}, a side left out when empty. A member's own changes are
	// never logged (the server keeps no nickname history).
	AuditMemberNickUpdate = "member_nick_update"
	// A moderator reset another member's space profile: changes are {"fields": [...]}, the
	// profile fields (avatar, banner, about_me, bio, pronouns) that were set and are now
	// cleared. The values themselves are not kept.
	AuditMemberProfileReset = "member_profile_reset"
)

// Webhooks (internal/modules/webhooks); targets are webhook ids. A change made with the
// webhook's own token is logged with actor 0 and changes {"via": {"new": "token"}}.
const (
	// changes: name, room_id, mass_mentions (and avatar when it changed, without the URL).
	AuditWebhookCreate     = "webhook_create"
	AuditWebhookUpdate     = "webhook_update"
	AuditWebhookDelete     = "webhook_delete"
	AuditWebhookTokenReset = "webhook_token_reset"
	// Bridges (masquerade), reserved for the bridge build: targets are bridge ids, puppet ids
	// for blocks.
	AuditBridgeCreate        = "bridge_create"
	AuditBridgeUpdate        = "bridge_update"
	AuditBridgeDelete        = "bridge_delete"
	AuditBridgeTokenReset    = "bridge_token_reset"
	AuditBridgePuppetBlock   = "bridge_puppet_block"
	AuditBridgePuppetUnblock = "bridge_puppet_unblock"
	AuditBridgeConsentUpdate = "bridge_consent_update"

	// Reports of a bot dealt with, and a bot, or a member who lives on another instance, the
	// instance's administrators took out (no actor).
	AuditBotReportsDismiss = "bot_reports_dismiss"
	AuditBotBlocked        = "bot_blocked"
	AuditMemberBlocked     = "member_blocked"
)

// userTargetActions are the actions whose target_id is a user id (hydrated on read).
var userTargetActions = map[string]bool{
	AuditMemberKick:            true,
	AuditMemberBlocked:         true,
	AuditBotBlocked:            true,
	AuditBotReportsDismiss:     true,
	AuditMemberBanAdd:          true,
	AuditMemberBanRemove:       true,
	AuditMemberBanAppealDeny:   true,
	AuditMemberTimeout:         true,
	AuditMemberTimeoutEnd:      true,
	AuditAutomodWarn:           true,
	AuditAutomodBlock:          true,
	AuditAutomodTimeout:        true,
	AuditMemberNoteAdd:         true,
	AuditMemberNoteDelete:      true,
	AuditMemberRolesUpdate:     true,
	AuditMemberNickUpdate:      true,
	AuditMemberProfileReset:    true,
	AuditBotAdd:                true,
	AuditCommandSettingsUpdate: true,
	AuditMemberVoiceMute:       true,
	AuditMemberVoiceDeafen:     true,
	AuditMemberVoiceMove:       true,
	AuditMemberVoiceDisconnect: true,
	AuditMemberStage:           true,
}

// AuditChange is one before/after pair for RecordAudit. Either side may be nil.
type AuditChange struct {
	Old interface{}
	New interface{}
}

// RecordAudit lets other modules (voice moderation) write to the space's audit log with
// the same shape as the space's own actions. Best-effort like audit().
func (s *Service) RecordAudit(ctx context.Context, spaceID, actorID int64, action, targetID string, changes map[string]AuditChange, reason string) {
	conv := make(map[string]change, len(changes))
	for k, v := range changes {
		conv[k] = change(v)
	}
	s.audit(ctx, spaceID, actorID, action, targetID, conv, reason)
}

const (
	auditDefaultLimit = 50
	auditMaxLimit     = 100
)

// change is one before/after pair inside an audit entry's Changes object.
type change struct {
	Old interface{} `json:"old,omitempty"`
	New interface{} `json:"new,omitempty"`
}

// diff records a change only when the value actually changed.
func diff(changes map[string]change, key string, oldV, newV interface{}) {
	if oldV == newV {
		return
	}
	changes[key] = change{Old: oldV, New: newV}
}

// audit appends one entry to the space's log. Best-effort: a failure is logged, never
// surfaced - the action it describes has already happened.
func (s *Service) audit(ctx context.Context, spaceID, actorID int64, action, targetID string, changes map[string]change, reason string) {
	var enc string
	if len(changes) > 0 {
		if raw, err := json.Marshal(changes); err == nil {
			enc = string(raw)
		}
	}
	s.auditEncoded(ctx, spaceID, actorID, action, targetID, enc, reason)
}

// auditFields is audit for an entry whose changes are a list of field names rather than
// before/after pairs (member_profile_reset: {"fields": [...]}).
func (s *Service) auditFields(ctx context.Context, spaceID, actorID int64, action, targetID string, fields []string, reason string) {
	var enc string
	if len(fields) > 0 {
		if raw, err := json.Marshal(map[string][]string{"fields": fields}); err == nil {
			enc = string(raw)
		}
	}
	s.auditEncoded(ctx, spaceID, actorID, action, targetID, enc, reason)
}

func (s *Service) auditEncoded(ctx context.Context, spaceID, actorID int64, action, targetID, enc, reason string) {
	e := &SpaceAuditEntry{
		SpaceID:    spaceID,
		ID:         id.Next(),
		ActionType: action,
		UserID:     actorID,
		TargetID:   targetID,
		Changes:    enc,
		Reason:     strings.TrimSpace(reason),
		CreatedAt:  time.Now().UTC(),
	}
	if err := s.repo.InsertAuditEntry(ctx, e); err != nil {
		logger.Err("spaces", err, map[string]any{"space_id": spaceID, "audit_action": action})
	}
}

// ListAuditLog returns a page of the space's audit log (newest first) plus every user it
// refers to (actors and user targets). Requires Manage space, Administrator, or owner. A page
// shorter than the limit is the last one, filtered or not: clients stop there.
func (s *Service) ListAuditLog(ctx context.Context, actorID, spaceID, beforeID int64, limit int, action string) ([]SpaceAuditEntry, map[int64]*auth.User, error) {
	if origin, actor, err := s.remoteSpace(ctx, actorID, spaceID); err != nil {
		return nil, nil, err
	} else if origin != "" {
		return s.fed.RemoteListAuditLog(ctx, origin, spaceID, actor, beforeID, limit, action)
	}
	sp, err := s.repo.GetByID(ctx, spaceID)
	if err != nil {
		return nil, nil, err
	}
	if sp == nil {
		return nil, nil, ErrSpaceNotFound
	}
	if sp.OwnerID != actorID {
		base, err := s.SpacePermissionBase(ctx, actorID, spaceID)
		if err != nil {
			return nil, nil, err
		}
		if !permissions.Has(base, permissions.PermManageSpace) && !permissions.Has(base, permissions.PermAdministrator) {
			return nil, nil, ErrMissingPerm
		}
	}
	if limit <= 0 {
		limit = auditDefaultLimit
	}
	if limit > auditMaxLimit {
		limit = auditMaxLimit
	}
	rows, err := s.repo.ListAuditEntries(ctx, spaceID, beforeID, limit, action)
	if err != nil {
		return nil, nil, err
	}
	userIDs := make([]int64, 0, len(rows)*2)
	seen := make(map[int64]struct{}, len(rows)*2)
	add := func(uid int64) {
		if uid == 0 {
			return
		}
		if _, ok := seen[uid]; ok {
			return
		}
		seen[uid] = struct{}{}
		userIDs = append(userIDs, uid)
	}
	for _, r := range rows {
		add(r.UserID)
		if userTargetActions[r.ActionType] {
			if uid, err := id.Parse(r.TargetID); err == nil {
				add(uid)
			}
		}
	}
	users := make(map[int64]*auth.User, len(userIDs))
	if len(userIDs) > 0 {
		list, err := s.userRepo.GetByIDs(ctx, userIDs)
		if err == nil {
			for _, u := range list {
				if u != nil {
					users[u.ID] = u
				}
			}
		}
	}
	return rows, users, nil
}
