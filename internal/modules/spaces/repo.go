package spaces

import (
	"context"
	"sort"
	"strconv"
	"strings"
	"time"

	"github.com/gocql/gocql"
	"github.com/scylladb/gocqlx/v3"
	"github.com/scylladb/gocqlx/v3/table"

	"github.com/StrafeChat/equinox/internal/cluster"
	"github.com/StrafeChat/equinox/internal/db"
)

var spacesTable = table.New(table.Metadata{
	Name: "spaces",
	Columns: []string{
		"id", "name", "name_acronym", "description", "icon", "banner", "owner_id",
		"verification_level", "default_message_notifications", "explicit_content_filter", "official",
		"features", "afk_room_id", "afk_timeout", "system_room_id", "system_room_flags",
		"rules_room_id", "max_presences", "max_members", "vanity_url_code",
		"birthday_channel_id", "birthday_message",
		"preferred_locale", "public_updates_room_id", "max_video_room_users",
		"everyone_role_id", "widget_enabled", "widget_room_id", "widget_invite_code",
		"automod_flags", "automod_mention_limit", "automod_rules_rev",
		"federation_policy", "federation_instances", "age_restricted", "edit_history", "retention_days", "retention_at",
		"created_at", "updated_at",
	},
	PartKey: []string{"id"},
})

var spaceAuditLogTable = table.New(table.Metadata{
	Name:    "space_audit_log",
	Columns: []string{"space_id", "id", "action_type", "user_id", "target_id", "changes", "reason", "created_at"},
	PartKey: []string{"space_id"},
	SortKey: []string{"id"},
})

// space_members carries the membership (roles, joined_at) and the member's space profile
// (nickname through pronouns; see member_profile.go). Two statements below spell the columns
// out instead of going through this metadata - the INSERT and ListMembersPage's SELECT - and
// repo_columns_test.go keeps all three in step, since a mismatch only fails at runtime.
var spaceMembersTable = table.New(table.Metadata{
	Name:    "space_members",
	Columns: []string{"space_id", "user_id", "role_ids", "nickname", "avatar", "banner", "about_me", "bio", "pronouns", "joined_at"},
	PartKey: []string{"space_id"},
	SortKey: []string{"user_id"},
})

// insertMemberStmt writes every column of a membership, so a join (or a mirror's copy of one)
// always starts from exactly what it binds - nil profile columns become NULL and clear
// anything a removed membership left behind. The values come from memberRowValues.
const insertMemberStmt = "INSERT INTO space_members (space_id, user_id, role_ids, nickname, avatar, banner, about_me, bio, pronouns, joined_at) VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?)"

// listMembersPageStmt is ListMembersPage's range read; same columns as spaceMembersTable.
const listMembersPageStmt = "SELECT space_id, user_id, role_ids, nickname, avatar, banner, about_me, bio, pronouns, joined_at FROM space_members WHERE space_id = ? AND user_id > ? LIMIT ?"

// memberRowValues is insertMemberStmt's bind list, in its column order.
func memberRowValues(spaceID, userID int64, roleIDs []int64, p MemberProfile, joinedAt time.Time) []interface{} {
	return []interface{}{
		spaceID, userID, roleIDs,
		nilIfEmpty(p.Nick), nilIfEmpty(p.Avatar), nilIfEmpty(p.Banner),
		nilIfEmpty(p.AboutMe), nilIfEmpty(p.Bio), nilIfEmpty(p.Pronouns),
		joinedAt,
	}
}

// liveMember is the test every member read applies: a row without joined_at is not a
// member. Such a "ghost" row can appear when a profile or role write races the member's
// removal - Scylla does not order a lightweight transaction against a plain delete, so the
// written cells can outlive the row's tombstone, leaving a row with no joined_at and no
// roles. Read as a member, it would hand a kicked or banned user @everyone's access again
// (every permission check starts from @everyone). This filter, not the conditional writes,
// is what keeps a removed member removed; AddMember overwrites such a row cleanly on a rejoin.
func liveMember(m *SpaceMember) bool {
	return m != nil && !m.JoinedAt.IsZero()
}

// liveMembers drops ghost rows (see liveMember), reusing rows' backing array.
func liveMembers(rows []SpaceMember) []SpaceMember {
	out := rows[:0]
	for i := range rows {
		if liveMember(&rows[i]) {
			out = append(out, rows[i])
		}
	}
	return out
}

var spacesByUserTable = table.New(table.Metadata{
	Name:    "spaces_by_user",
	Columns: []string{"user_id", "space_id", "joined_at"},
	PartKey: []string{"user_id"},
	SortKey: []string{"space_id"},
})

// Invites live in two tables kept in step: space_invite_by_code (PRIMARY KEY (code)) is
// the join lookup, space_invites ((space_id, code)) is the per-space listing for the
// settings UI. Both carry the same columns.
var spaceInviteByCodeTable = table.New(table.Metadata{
	Name:    "space_invite_by_code",
	Columns: []string{"code", "space_id", "inviter_id", "max_uses", "current_uses", "expires_at", "created_at"},
	PartKey: []string{"code"},
})

var spaceInvitesBySpaceTable = table.New(table.Metadata{
	Name:    "space_invites",
	Columns: []string{"space_id", "code", "inviter_id", "max_uses", "current_uses", "expires_at", "created_at"},
	PartKey: []string{"space_id"},
	SortKey: []string{"code"},
})

// space_vanity_by_code is the unique claim behind /invite/<code> for official spaces with a
// vanity link: the code maps to one space and no two spaces can claim the same code. The
// space row carries the same value for display and federation; this table is the lookup.
var spaceVanityByCodeTable = table.New(table.Metadata{
	Name:    "space_vanity_by_code",
	Columns: []string{"code", "space_id", "created_at"},
	PartKey: []string{"code"},
})

var spaceBansTable = table.New(table.Metadata{
	Name:    "space_bans",
	Columns: []string{"space_id", "user_id", "reason", "banned_by", "created_at", "expires_at", "appeal_text", "appeal_status", "appeal_at", "appeal_decided_by", "appeal_decided_at"},
	PartKey: []string{"space_id"},
	SortKey: []string{"user_id"},
})

type Repository interface {
	Create(ctx context.Context, s *Space) error
	GetByID(ctx context.Context, id int64) (*Space, error)
	// GetByIDs fetches several spaces in one query; the result is in input order with
	// nil for ids that do not exist.
	GetByIDs(ctx context.Context, ids []int64) ([]*Space, error)

	// Custom emoji (space_emoji + the by-id lookup table, kept in step).
	// WithEmojiWrite checks the current names and limit under the origin's per-space lease.
	WithEmojiWrite(ctx context.Context, spaceID int64, write func(context.Context, []SpaceEmoji) error) error
	ListEmojis(ctx context.Context, spaceID int64) ([]SpaceEmoji, error)
	GetEmoji(ctx context.Context, spaceID, emojiID int64) (*SpaceEmoji, error)
	GetEmojiByID(ctx context.Context, emojiID int64) (*SpaceEmojiRef, error)
	// InsertEmojiRefIfAbsent writes a by-id ref only when the id is unknown (LWT).
	InsertEmojiRefIfAbsent(ctx context.Context, ref *SpaceEmojiRef) error
	CreateEmoji(ctx context.Context, e *SpaceEmoji) error
	UpdateEmojiName(ctx context.Context, spaceID, emojiID int64, name string, now time.Time) error
	DeleteEmoji(ctx context.Context, spaceID, emojiID int64) error
	// AddMember writes the whole member row (every column, so nothing from an earlier
	// membership survives) and the spaces_by_user row. A local join passes MemberProfile{};
	// a mirror copying the origin's member passes their space profile.
	AddMember(ctx context.Context, spaceID, userID int64, roleIDs []int64, p MemberProfile) error
	// AddMemberAt is AddMember with a join date of the caller's, for a mirror's copy of a
	// membership that began on the origin.
	AddMemberAt(ctx context.Context, spaceID, userID int64, roleIDs []int64, p MemberProfile, joinedAt time.Time) error
	ListSpacesByUser(ctx context.Context, userID int64) ([]SpaceMemberRow, error)
	AddSpaceToUserSet(ctx context.Context, userID int64, spaceID int64) error
	// IsMember, MemberRoleIDs, GetMember, ListMemberIDs, ListMembers and ListMembersPage all treat a row
	// without joined_at as absent (see liveMember).
	IsMember(ctx context.Context, spaceID, userID int64) (bool, error)
	// MemberRoleIDs is the narrow read permission checks use: only role_ids and joined_at,
	// not the profile text. ok is false when userID is not a member.
	MemberRoleIDs(ctx context.Context, spaceID, userID int64) (roleIDs []int64, ok bool, err error)
	// ListMemberIDs returns live members with any of the given roles, or all members for nil.
	ListMemberIDs(ctx context.Context, spaceID int64, roles map[int64]struct{}) ([]int64, error)
	ListMembers(ctx context.Context, spaceID int64) ([]SpaceMember, error)
	ListMembersPage(ctx context.Context, spaceID, after int64, limit int) ([]SpaceMember, error)
	CountMembers(ctx context.Context, spaceID int64) (int, error)
	CreateInvite(ctx context.Context, inv *SpaceInvite) error
	GetInviteByCode(ctx context.Context, code string) (*SpaceInvite, error)
	ListInvites(ctx context.Context, spaceID int64) ([]SpaceInvite, error)
	// TakeInviteUse succeeds only if this invite still has the observed use count.
	TakeInviteUse(ctx context.Context, inv *SpaceInvite) (bool, error)
	DeleteInvite(ctx context.Context, spaceID int64, code string) error
	// ClaimVanityCode claims a vanity code for a space with a lightweight transaction;
	// applied is false when another space already owns it.
	ClaimVanityCode(ctx context.Context, code string, spaceID int64, createdAt time.Time) (bool, error)
	// GetVanitySpaceID resolves a vanity code to the space that claimed it.
	GetVanitySpaceID(ctx context.Context, code string) (spaceID int64, ok bool, err error)
	// ReleaseVanityCode deletes a claim only if it still belongs to spaceID.
	ReleaseVanityCode(ctx context.Context, code string, spaceID int64) error

	// UpdateSpaceFields writes the given spaces columns (column name -> value; nil = null).
	// Column names come from code, never from a request.
	UpdateSpaceFields(ctx context.Context, spaceID int64, set map[string]interface{}) error

	InsertAuditEntry(ctx context.Context, e *SpaceAuditEntry) error
	// ListAuditEntries returns up to limit entries newer-first, older than beforeID when
	// beforeID > 0, and only those of one action when action is set. Fewer than limit means
	// there are no more.
	ListAuditEntries(ctx context.Context, spaceID, beforeID int64, limit int, action string) ([]SpaceAuditEntry, error)

	UpdateEveryoneRoleID(ctx context.Context, spaceID, roleID int64) error
	GetMember(ctx context.Context, spaceID, userID int64) (*SpaceMember, error)
	SetMemberRoleIDs(ctx context.Context, spaceID, userID int64, roleIDs []int64) error
	// AddMemberRoleID / RemoveMemberRoleID add or take away one role with a set operation on
	// role_ids instead of rewriting the whole set, so two single-role changes to one member at
	// once (two bots handing out roles) both land rather than the later overwriting the earlier.
	AddMemberRoleID(ctx context.Context, spaceID, userID, roleID int64) error
	RemoveMemberRoleID(ctx context.Context, spaceID, userID, roleID int64) error
	// UpdateMemberProfile sets the profile columns named in p on the member row prev (as
	// read just before; nil field = leave alone, "" = clear to NULL). It is a lightweight
	// transaction tied to that membership - IF joined_at = prev.JoinedAt - so it can never
	// land on a row the member has since left (or left and rejoined); and when it sets the
	// avatar or banner it also compares that column with prev's value, so two concurrent
	// uploads cannot both believe they replaced the same image. false = nothing written:
	// re-read and decide (the member is gone, or the image changed underneath).
	UpdateMemberProfile(ctx context.Context, spaceID, userID int64, prev *SpaceMember, p MemberProfilePatch) (bool, error)
	// RemoveMember deletes the space_members row and the matching spaces_by_user row (kick, ban, leave).
	// Call it through Service.removeMemberRow, which also releases the member's space images.
	RemoveMember(ctx context.Context, spaceID, userID int64) error

	noteRepository

	CreateBan(ctx context.Context, ban *SpaceBan) error
	GetBan(ctx context.Context, spaceID, userID int64) (*SpaceBan, error)
	DeleteBan(ctx context.Context, spaceID, userID int64) error
	// OpenBanAppeal records the one appeal a ban may have; false when there is no such ban or
	// it has been appealed already. DenyBanAppeal closes an open one; false when there is none.
	OpenBanAppeal(ctx context.Context, ban *SpaceBan, text string, at time.Time) (bool, error)
	DenyBanAppeal(ctx context.Context, ban *SpaceBan, actorID int64, at time.Time) (bool, error)
	ListBans(ctx context.Context, spaceID int64) ([]SpaceBan, error)

	InsertSpaceRole(ctx context.Context, r *SpaceRole) error
	GetSpaceRole(ctx context.Context, spaceID, roleID int64) (*SpaceRole, error)
	ListSpaceRoles(ctx context.Context, spaceID int64) ([]SpaceRole, error)
	UpdateSpaceRole(ctx context.Context, r *SpaceRole) error
	// Data-migration support (see backfill.go). ForEachSpaceRole scans every role in
	// the keyspace (botID is non-zero for a bot's managed role); ClaimDataMigration records
	// name and reports whether this call was the one that claimed it.
	ForEachSpaceRole(ctx context.Context, fn func(spaceID, roleID int64, name string, permissions, botID int64) error) error
	UpdateSpaceRolePermissions(ctx context.Context, spaceID, roleID int64, permissions int64, updatedAt time.Time) error
	ClaimDataMigration(ctx context.Context, name string) (bool, error)
	ReleaseDataMigration(ctx context.Context, name string) error
	DeleteSpaceRole(ctx context.Context, spaceID, roleID int64) error

	UpsertRoomRoleOverride(ctx context.Context, o *SpaceRoomRoleOverride) error
	ListRoomRoleOverrides(ctx context.Context, spaceID, roomID int64) ([]SpaceRoomRoleOverride, error)
	DeleteRoomRoleOverride(ctx context.Context, spaceID, roomID, roleID int64) error

	UpsertRoomUserOverride(ctx context.Context, o *SpaceRoomUserOverride) error
	ListRoomUserOverrides(ctx context.Context, spaceID, roomID int64) ([]SpaceRoomUserOverride, error)
	DeleteRoomUserOverride(ctx context.Context, spaceID, roomID, userID int64) error

	// ReplaceSpaceImage returns the URL displaced by this specific write.
	ReplaceSpaceImage(ctx context.Context, spaceID int64, kind, url string, updatedAt time.Time) (string, error)
	UpdateSpaceName(ctx context.Context, spaceID int64, name, nameAcronym string, updatedAt time.Time) error

	// DeleteSpace removes the space row and every table keyed only by space_id: roles,
	// bans, the per-space invite listing and the audit log. Rows that live in another
	// partition (each member's spaces_by_user, invites by code, emoji by id) and the
	// space's rooms belong to other repositories or other partitions, so the service
	// clears those first - see Service.DeleteSpace.
	DeleteSpace(ctx context.Context, spaceID int64) error
}

type repo struct {
	session gocqlx.Session
}

func NewRepository(session gocqlx.Session) Repository {
	return &repo{session: session}
}

func (r *repo) Create(ctx context.Context, s *Space) error {
	stmt, names := spacesTable.Insert()
	q := r.session.Query(stmt, names).WithContext(ctx)
	return q.BindStruct(s).ExecRelease()
}

func (r *repo) GetByID(ctx context.Context, id int64) (*Space, error) {
	var s Space
	stmt, names := spacesTable.Get()
	q := r.session.Query(stmt, names).WithContext(ctx)
	defer q.Release()
	if err := q.Bind(id).Get(&s); err != nil {
		if err == gocql.ErrNotFound {
			return nil, nil
		}
		return nil, err
	}
	return &s, nil
}

func (r *repo) GetByIDs(ctx context.Context, ids []int64) ([]*Space, error) {
	if len(ids) == 0 {
		return nil, nil
	}
	seen := make(map[int64]struct{}, len(ids))
	unique := make([]int64, 0, len(ids))
	for _, sid := range ids {
		if _, ok := seen[sid]; !ok {
			seen[sid] = struct{}{}
			unique = append(unique, sid)
		}
	}
	stmt := "SELECT " + strings.Join(spacesTable.Metadata().Columns, ", ") + " FROM spaces WHERE id IN ?"
	var rows []Space
	for _, chunk := range db.Chunks(unique) {
		var part []Space
		if err := r.session.Query(stmt, nil).WithContext(ctx).Bind(chunk).SelectRelease(&part); err != nil {
			return nil, err
		}
		rows = append(rows, part...)
	}
	byID := make(map[int64]*Space, len(rows))
	for i := range rows {
		byID[rows[i].ID] = &rows[i]
	}
	out := make([]*Space, len(ids))
	for i, sid := range ids {
		out[i] = byID[sid]
	}
	return out, nil
}

func (r *repo) AddMember(ctx context.Context, spaceID, userID int64, roleIDs []int64, p MemberProfile) error {
	return r.AddMemberAt(ctx, spaceID, userID, roleIDs, p, time.Now().UTC())
}

func (r *repo) AddMemberAt(ctx context.Context, spaceID, userID int64, roleIDs []int64, p MemberProfile, joinedAt time.Time) error {
	b := r.session.Batch(gocql.LoggedBatch).WithContext(ctx)
	b.Query(insertMemberStmt, memberRowValues(spaceID, userID, roleIDs, p, joinedAt)...)
	stmt, _ := spacesByUserTable.Insert()
	b.Query(stmt, userID, spaceID, joinedAt)
	return r.session.ExecuteBatch(b)
}

// RemoveMember deletes the member's space_members row and matching spaces_by_user row
// (used by kick, ban, and leave - all three are "this user is no longer a member"), and
// takes the space out of the users.spaces set that AddSpaceToUserSet maintains.
func (r *repo) RemoveMember(ctx context.Context, spaceID, userID int64) error {
	b := r.session.Batch(gocql.LoggedBatch).WithContext(ctx)
	stmt, _ := spaceMembersTable.Delete()
	b.Query(stmt, spaceID, userID)
	stmt, _ = spacesByUserTable.Delete()
	b.Query(stmt, userID, spaceID)
	b.Query("UPDATE users SET spaces = spaces - ? WHERE id = ?", []int64{spaceID}, userID)
	return r.session.ExecuteBatch(b)
}

func (r *repo) ListSpacesByUser(ctx context.Context, userID int64) ([]SpaceMemberRow, error) {
	stmt, names := spacesByUserTable.Select()
	q := r.session.Query(stmt, names).WithContext(ctx)
	defer q.Release()
	iter := q.Bind(userID).Iter()
	defer iter.Close()
	var out []SpaceMemberRow
	var row SpaceMemberRow
	for iter.StructScan(&row) {
		out = append(out, row)
	}
	if err := iter.Close(); err != nil {
		return nil, err
	}
	return out, nil
}

// AddSpaceToUserSet adds spaceID to the user's spaces set (users table).
func (r *repo) AddSpaceToUserSet(ctx context.Context, userID int64, spaceID int64) error {
	q := r.session.Session.Query(
		"UPDATE users SET spaces = spaces + ? WHERE id = ?",
		[]int64{spaceID}, userID,
	).WithContext(ctx)
	err := q.Exec()
	q.Release()
	return err
}

// IsMember reads only joined_at: it runs on every gateway subscribe, message send and thread
// check, none of which need the rest of the row.
func (r *repo) IsMember(ctx context.Context, spaceID, userID int64) (bool, error) {
	q := r.session.Session.Query(
		"SELECT joined_at FROM space_members WHERE space_id = ? AND user_id = ?",
		spaceID, userID,
	).WithContext(ctx)
	defer q.Release()
	var joinedAt time.Time
	if err := q.Scan(&joinedAt); err != nil {
		if err == gocql.ErrNotFound {
			return false, nil
		}
		return false, err
	}
	return !joinedAt.IsZero(), nil
}

func (r *repo) MemberRoleIDs(ctx context.Context, spaceID, userID int64) ([]int64, bool, error) {
	q := r.session.Session.Query(
		"SELECT role_ids, joined_at FROM space_members WHERE space_id = ? AND user_id = ?",
		spaceID, userID,
	).WithContext(ctx)
	defer q.Release()
	var roleIDs []int64
	var joinedAt time.Time
	if err := q.Scan(&roleIDs, &joinedAt); err != nil {
		if err == gocql.ErrNotFound {
			return nil, false, nil
		}
		return nil, false, err
	}
	if joinedAt.IsZero() {
		return nil, false, nil
	}
	return roleIDs, true, nil
}

// ListMemberIDs streams only the fields needed for notification recipients.
// Each membership has a unique (space_id, user_id), so a role match can stop
// at the first hit without keeping a second copy of the IDs for deduplication.
func (r *repo) ListMemberIDs(ctx context.Context, spaceID int64, roles map[int64]struct{}) ([]int64, error) {
	cols := []string{"user_id", "joined_at"}
	if roles != nil {
		if len(roles) == 0 {
			return nil, nil
		}
		cols = append(cols, "role_ids")
	}
	q := spaceMembersTable.SelectQuery(r.session, cols...).WithContext(ctx)
	defer q.Release()
	iter := q.Bind(spaceID).Iter()
	var ids []int64
	var row SpaceMember
	for iter.StructScan(&row) {
		if liveMember(&row) && matchesMemberRoles(row.RoleIDs, roles) {
			ids = append(ids, row.UserID)
		}
		row = SpaceMember{}
	}
	if err := iter.Close(); err != nil {
		return nil, err
	}
	return ids, nil
}

func matchesMemberRoles(held []int64, roles map[int64]struct{}) bool {
	if roles == nil {
		return true
	}
	for _, rid := range held {
		if _, ok := roles[rid]; ok {
			return true
		}
	}
	return false
}

// ListMembers returns all members for a space.
func (r *repo) ListMembers(ctx context.Context, spaceID int64) ([]SpaceMember, error) {
	stmt, names := spaceMembersTable.Select()
	q := r.session.Query(stmt, names).WithContext(ctx)
	defer q.Release()
	iter := q.Bind(spaceID).Iter()
	defer iter.Close()
	var out []SpaceMember
	var row SpaceMember
	for iter.StructScan(&row) {
		if liveMember(&row) {
			out = append(out, row)
		}
		// A fresh struct per row, so a ghost row can never pass the filter on the previous
		// row's joined_at.
		row = SpaceMember{}
	}
	if err := iter.Close(); err != nil {
		return nil, err
	}
	return out, nil
}

// ListMembersPage returns up to limit members whose user id is above after, in user id
// order - the clustering order, so a page is one range read. Ghost rows are skipped without
// shortening the page (a short page reads as the last one to the caller): when some were
// dropped, the read continues past them.
func (r *repo) ListMembersPage(ctx context.Context, spaceID, after int64, limit int) ([]SpaceMember, error) {
	var out []SpaceMember
	for len(out) < limit {
		want := limit - len(out)
		var rows []SpaceMember
		q := r.session.Query(listMembersPageStmt, nil).WithContext(ctx).Bind(spaceID, after, want)
		if err := q.SelectRelease(&rows); err != nil {
			return nil, err
		}
		n := len(rows)
		if n > 0 {
			after = rows[n-1].UserID
		}
		out = append(out, liveMembers(rows)...)
		if n < want {
			break
		}
	}
	return out, nil
}

// CountMembers counts a space's members without loading them.
func (r *repo) CountMembers(ctx context.Context, spaceID int64) (int, error) {
	q := r.session.Query("SELECT COUNT(*) FROM space_members WHERE space_id = ?", nil).WithContext(ctx).Bind(spaceID)
	defer q.Release()
	iter := q.Iter()
	var n int64
	iter.Scan(&n)
	if err := iter.Close(); err != nil {
		return 0, err
	}
	return int(n), nil
}

func (r *repo) CreateInvite(ctx context.Context, inv *SpaceInvite) error {
	b := r.session.Batch(gocql.LoggedBatch).WithContext(ctx)
	stmt, _ := spaceInviteByCodeTable.Insert()
	b.Query(stmt, inv.Code, inv.SpaceID, inv.InviterID, inv.MaxUses, inv.CurrentUses, inv.ExpiresAt, inv.CreatedAt)
	stmt, _ = spaceInvitesBySpaceTable.Insert()
	b.Query(stmt, inv.SpaceID, inv.Code, inv.InviterID, inv.MaxUses, inv.CurrentUses, inv.ExpiresAt, inv.CreatedAt)
	return r.session.ExecuteBatch(b)
}

func (r *repo) GetInviteByCode(ctx context.Context, code string) (*SpaceInvite, error) {
	stmt, names := spaceInviteByCodeTable.Get()
	q := r.session.Query(stmt, names).WithContext(ctx)
	defer q.Release()
	var inv SpaceInvite
	if err := q.Bind(code).Get(&inv); err != nil {
		if err == gocql.ErrNotFound {
			return nil, nil
		}
		return nil, err
	}
	return &inv, nil
}

func (r *repo) ListInvites(ctx context.Context, spaceID int64) ([]SpaceInvite, error) {
	stmt, names := spaceInvitesBySpaceTable.Select()
	q := r.session.Query(stmt, names).WithContext(ctx)
	defer q.Release()
	iter := q.Bind(spaceID).Iter()
	defer iter.Close()
	var out []SpaceInvite
	var row SpaceInvite
	for iter.StructScan(&row) {
		out = append(out, row)
	}
	if err := iter.Close(); err != nil {
		return nil, err
	}
	return out, nil
}

// The code row decides admission. A delayed write to the listing must
// neither lower its count nor recreate a revoked invite.
func (r *repo) TakeInviteUse(ctx context.Context, inv *SpaceInvite) (bool, error) {
	next := inv.CurrentUses + 1
	applied, err := r.session.Query(`UPDATE space_invite_by_code SET current_uses = ? WHERE code = ?
    IF space_id = ? AND created_at = ? AND current_uses = ?`, nil).
		WithContext(ctx).Bind(next, inv.Code, inv.SpaceID, inv.CreatedAt, inv.CurrentUses).ExecCASRelease()
	if err != nil || !applied {
		return false, err
	}
	if inv.MaxUses > 0 && next >= inv.MaxUses {
		// The conditional increment already exhausted it, even if cleanup fails.
		_ = r.DeleteInvite(ctx, inv.SpaceID, inv.Code)
	} else {
		_, _ = r.session.Query(`UPDATE space_invites SET current_uses = ? WHERE space_id = ? AND code = ?
        IF created_at = ? AND current_uses < ?`, nil).
			WithContext(ctx).Bind(next, inv.SpaceID, inv.Code, inv.CreatedAt, next).ExecCASRelease()
	}
	return true, nil
}

func (r *repo) DeleteInvite(ctx context.Context, spaceID int64, code string) error {
	b := r.session.Batch(gocql.LoggedBatch).WithContext(ctx)
	stmt, _ := spaceInviteByCodeTable.Delete()
	b.Query(stmt, code)
	stmt, _ = spaceInvitesBySpaceTable.Delete()
	b.Query(stmt, spaceID, code)
	return r.session.ExecuteBatch(b)
}

func (r *repo) ClaimVanityCode(ctx context.Context, code string, spaceID int64, createdAt time.Time) (bool, error) {
	q := r.session.Session.Query(
		"INSERT INTO space_vanity_by_code (code, space_id, created_at) VALUES (?, ?, ?) IF NOT EXISTS",
		code, spaceID, createdAt,
	).WithContext(ctx)
	defer q.Release()
	applied, err := q.MapScanCAS(map[string]interface{}{})
	if err != nil {
		return false, err
	}
	return applied, nil
}

func (r *repo) GetVanitySpaceID(ctx context.Context, code string) (int64, bool, error) {
	q := r.session.Session.Query(
		"SELECT space_id FROM space_vanity_by_code WHERE code = ?",
		code,
	).WithContext(ctx)
	defer q.Release()
	var spaceID int64
	if err := q.Scan(&spaceID); err != nil {
		if err == gocql.ErrNotFound {
			return 0, false, nil
		}
		return 0, false, err
	}
	return spaceID, true, nil
}

func (r *repo) ReleaseVanityCode(ctx context.Context, code string, spaceID int64) error {
	q := r.session.Session.Query(
		"DELETE FROM space_vanity_by_code WHERE code = ? IF space_id = ?",
		code, spaceID,
	).WithContext(ctx)
	defer q.Release()
	// MapScanCAS, like the other conditional deletes: Scylla returns [applied] with a body
	// that has no destinations, so ScanCAS would report an error on success.
	_, err := q.MapScanCAS(map[string]interface{}{})
	return err
}

func (r *repo) UpdateSpaceFields(ctx context.Context, spaceID int64, set map[string]interface{}) error {
	if len(set) == 0 {
		return nil
	}
	cols := make([]string, 0, len(set))
	for c := range set {
		cols = append(cols, c)
	}
	sort.Strings(cols)
	args := make([]interface{}, 0, len(cols)+1)
	var b strings.Builder
	b.WriteString("UPDATE spaces SET ")
	for i, c := range cols {
		if i > 0 {
			b.WriteString(", ")
		}
		b.WriteString(c)
		b.WriteString(" = ?")
		args = append(args, set[c])
	}
	b.WriteString(" WHERE id = ?")
	args = append(args, spaceID)
	q := r.session.Session.Query(b.String(), args...).WithContext(ctx)
	err := q.Exec()
	q.Release()
	return err
}

func (r *repo) InsertAuditEntry(ctx context.Context, e *SpaceAuditEntry) error {
	stmt, names := spaceAuditLogTable.Insert()
	q := r.session.Query(stmt, names).WithContext(ctx)
	return q.BindStruct(e).ExecRelease()
}

func (r *repo) ListAuditEntries(ctx context.Context, spaceID, beforeID int64, limit int, action string) ([]SpaceAuditEntry, error) {
	stmt := "SELECT " + strings.Join(spaceAuditLogTable.Metadata().Columns, ", ") + " FROM space_audit_log WHERE space_id = ?"
	args := []any{spaceID}
	if beforeID > 0 {
		stmt += " AND id < ?"
		args = append(args, beforeID)
	}
	filter := ""
	if action != "" {
		// Reads on through this one space's log until the page is full or the log ends. The
		// driver fetches it in pages, so a rare action in a long log is many short reads.
		stmt += " AND action_type = ?"
		args = append(args, action)
		filter = " ALLOW FILTERING"
	}
	stmt += " LIMIT ?" + filter
	args = append(args, limit)
	var out []SpaceAuditEntry
	if err := r.session.Query(stmt, nil).WithContext(ctx).Bind(args...).SelectRelease(&out); err != nil {
		return nil, err
	}
	return out, nil
}

var spaceRolesTable = table.New(table.Metadata{
	Name: "space_roles",
	Columns: []string{
		"space_id", "id", "name", "permissions", "position", "color", "hoist", "mentionable", "bot_id", "created_at", "updated_at",
	},
	PartKey: []string{"space_id"},
	SortKey: []string{"id"},
})

var spaceRoomRoleOverridesTable = table.New(table.Metadata{
	Name:    "space_room_role_overrides",
	Columns: []string{"space_id", "room_id", "role_id", "allow_mask", "deny_mask", "created_at", "updated_at"},
	PartKey: []string{"space_id", "room_id"},
	SortKey: []string{"role_id"},
})

var spaceRoomUserOverridesTable = table.New(table.Metadata{
	Name:    "space_room_user_overrides",
	Columns: []string{"space_id", "room_id", "user_id", "allow_mask", "deny_mask", "created_at", "updated_at"},
	PartKey: []string{"space_id", "room_id"},
	SortKey: []string{"user_id"},
})

func (r *repo) UpdateEveryoneRoleID(ctx context.Context, spaceID, roleID int64) error {
	q := r.session.Session.Query(
		"UPDATE spaces SET everyone_role_id = ? WHERE id = ?",
		roleID, spaceID,
	).WithContext(ctx)
	err := q.Exec()
	q.Release()
	return err
}

func (r *repo) ReplaceSpaceImage(ctx context.Context, spaceID int64, kind, url string, updatedAt time.Time) (string, error) {
	if kind != "icon" && kind != "banner" {
		return "", ErrSpaceNotFound
	}
	// Two uploads on different replicas must not both displace the same file.
	ctx, release, err := cluster.BeginListWrite(ctx, r.session, "space-images:"+strconv.FormatInt(spaceID, 10))
	if err != nil {
		return "", err
	}
	defer release()
	var old string
	read := r.session.Session.Query("SELECT "+kind+" FROM spaces WHERE id = ?", spaceID).WithContext(ctx).Consistency(gocql.Quorum)
	defer read.Release()
	if err := read.Scan(&old); err != nil {
		if err == gocql.ErrNotFound {
			return "", ErrSpaceNotFound
		}
		return "", err
	}
	q := r.session.Session.Query("UPDATE spaces SET "+kind+" = ?, updated_at = ? WHERE id = ? IF EXISTS", url, updatedAt, spaceID).WithContext(ctx).Consistency(gocql.Quorum)
	defer q.Release()
	applied, err := q.MapScanCAS(map[string]any{})
	if err != nil {
		return "", err
	}
	if !applied {
		return "", ErrSpaceNotFound
	}
	return old, nil
}

func (r *repo) UpdateSpaceName(ctx context.Context, spaceID int64, name, nameAcronym string, updatedAt time.Time) error {
	q := r.session.Session.Query(
		"UPDATE spaces SET name = ?, name_acronym = ?, updated_at = ? WHERE id = ?",
		name, nameAcronym, updatedAt, spaceID,
	).WithContext(ctx)
	err := q.Exec()
	q.Release()
	return err
}

func (r *repo) GetMember(ctx context.Context, spaceID, userID int64) (*SpaceMember, error) {
	stmt, names := spaceMembersTable.Get()
	q := r.session.Query(stmt, names).WithContext(ctx)
	defer q.Release()
	var m SpaceMember
	if err := q.Bind(spaceID, userID).Get(&m); err != nil {
		if err == gocql.ErrNotFound {
			return nil, nil
		}
		return nil, err
	}
	if !liveMember(&m) {
		return nil, nil
	}
	return &m, nil
}

func (r *repo) SetMemberRoleIDs(ctx context.Context, spaceID, userID int64, roleIDs []int64) error {
	q := r.session.Session.Query(
		"UPDATE space_members SET role_ids = ? WHERE space_id = ? AND user_id = ?",
		roleIDs, spaceID, userID,
	).WithContext(ctx)
	err := q.Exec()
	q.Release()
	return err
}

// The single-role set operations (role_ids is a set<bigint>, so + is a union and - a
// difference; neither reads the row).
const (
	addMemberRoleStmt    = "UPDATE space_members SET role_ids = role_ids + ? WHERE space_id = ? AND user_id = ?"
	removeMemberRoleStmt = "UPDATE space_members SET role_ids = role_ids - ? WHERE space_id = ? AND user_id = ?"
)

func (r *repo) AddMemberRoleID(ctx context.Context, spaceID, userID, roleID int64) error {
	return r.memberRoleSetOp(ctx, addMemberRoleStmt, spaceID, userID, roleID)
}

func (r *repo) RemoveMemberRoleID(ctx context.Context, spaceID, userID, roleID int64) error {
	return r.memberRoleSetOp(ctx, removeMemberRoleStmt, spaceID, userID, roleID)
}

// memberRoleSetOp runs one of the set statements above. Like SetMemberRoleIDs it is a plain
// write: racing the member's removal it can leave a row without joined_at, which every member
// read already treats as absent (see liveMember).
func (r *repo) memberRoleSetOp(ctx context.Context, stmt string, spaceID, userID, roleID int64) error {
	q := r.session.Session.Query(stmt, []int64{roleID}, spaceID, userID).WithContext(ctx)
	defer q.Release()
	return q.Exec()
}

func (r *repo) UpdateMemberProfile(ctx context.Context, spaceID, userID int64, prev *SpaceMember, p MemberProfilePatch) (bool, error) {
	if !liveMember(prev) {
		return false, nil
	}
	stmt, args := memberProfileUpdate(spaceID, userID, prev, p)
	if stmt == "" {
		return true, nil
	}
	q := r.session.Session.Query(stmt, args...).WithContext(ctx)
	defer q.Release()
	// MapScanCAS for the same reason as ClaimDataMigration: a CAS that loses hands back the
	// current values of the condition columns, which have to be scanned somewhere.
	return q.MapScanCAS(map[string]interface{}{})
}

// memberProfileUpdate builds UpdateMemberProfile's statement: only the columns p sets, in
// column order, conditioned on prev's membership and, for an image it replaces, on prev's
// image. "" for no column set.
func memberProfileUpdate(spaceID, userID int64, prev *SpaceMember, p MemberProfilePatch) (string, []interface{}) {
	fields := []struct {
		col string
		val *string
	}{
		{"nickname", p.Nick}, {"avatar", p.Avatar}, {"banner", p.Banner},
		{"about_me", p.AboutMe}, {"bio", p.Bio}, {"pronouns", p.Pronouns},
	}
	var b strings.Builder
	args := make([]interface{}, 0, len(fields)+5)
	for _, f := range fields {
		if f.val == nil {
			continue
		}
		if len(args) == 0 {
			b.WriteString("UPDATE space_members SET ")
		} else {
			b.WriteString(", ")
		}
		b.WriteString(f.col)
		b.WriteString(" = ?")
		args = append(args, nilIfEmpty(*f.val))
	}
	if len(args) == 0 {
		return "", nil
	}
	b.WriteString(" WHERE space_id = ? AND user_id = ? IF joined_at = ?")
	args = append(args, spaceID, userID, prev.JoinedAt)
	// prev's "" is a NULL column (empty values are always written as NULL), and "= null" is
	// how a condition asks for that.
	if p.Avatar != nil {
		b.WriteString(" AND avatar = ?")
		args = append(args, nilIfEmpty(prev.Avatar))
	}
	if p.Banner != nil {
		b.WriteString(" AND banner = ?")
		args = append(args, nilIfEmpty(prev.Banner))
	}
	return b.String(), args
}

func (r *repo) InsertSpaceRole(ctx context.Context, role *SpaceRole) error {
	stmt, names := spaceRolesTable.Insert()
	q := r.session.Query(stmt, names).WithContext(ctx)
	return q.BindStruct(role).ExecRelease()
}

func (r *repo) GetSpaceRole(ctx context.Context, spaceID, roleID int64) (*SpaceRole, error) {
	stmt, names := spaceRolesTable.Get()
	q := r.session.Query(stmt, names).WithContext(ctx)
	defer q.Release()
	var row SpaceRole
	if err := q.Bind(spaceID, roleID).Get(&row); err != nil {
		if err == gocql.ErrNotFound {
			return nil, nil
		}
		return nil, err
	}
	return &row, nil
}

func (r *repo) ListSpaceRoles(ctx context.Context, spaceID int64) ([]SpaceRole, error) {
	stmt, names := spaceRolesTable.Select()
	q := r.session.Query(stmt, names).WithContext(ctx)
	defer q.Release()
	iter := q.Bind(spaceID).Iter()
	defer iter.Close()
	var out []SpaceRole
	var row SpaceRole
	for iter.StructScan(&row) {
		out = append(out, row)
	}
	if err := iter.Close(); err != nil {
		return nil, err
	}
	return out, nil
}

func (r *repo) UpdateSpaceRole(ctx context.Context, role *SpaceRole) error {
	stmt, names := spaceRolesTable.Update(
		"name", "permissions", "position", "color", "hoist", "mentionable", "updated_at",
	)
	q := r.session.Query(stmt, names).WithContext(ctx)
	return q.BindStruct(role).ExecRelease()
}

func (r *repo) ForEachSpaceRole(ctx context.Context, fn func(spaceID, roleID int64, name string, permissions, botID int64) error) error {
	q := r.session.Session.Query("SELECT space_id, id, name, permissions, bot_id FROM space_roles").WithContext(ctx)
	defer q.Release()
	iter := q.Iter()
	var spaceID, roleID, perms, botID int64
	var name string
	for iter.Scan(&spaceID, &roleID, &name, &perms, &botID) {
		if err := fn(spaceID, roleID, name, perms, botID); err != nil {
			_ = iter.Close()
			return err
		}
	}
	return iter.Close()
}

func (r *repo) UpdateSpaceRolePermissions(ctx context.Context, spaceID, roleID int64, permissions int64, updatedAt time.Time) error {
	q := r.session.Session.Query(
		"UPDATE space_roles SET permissions = ?, updated_at = ? WHERE space_id = ? AND id = ?",
		permissions, updatedAt, spaceID, roleID,
	).WithContext(ctx)
	defer q.Release()
	return q.Exec()
}

func (r *repo) ClaimDataMigration(ctx context.Context, name string) (bool, error) {
	q := r.session.Session.Query(
		"INSERT INTO data_migrations (name, applied_at) VALUES (?, ?) IF NOT EXISTS",
		name, time.Now().UTC(),
	).WithContext(ctx)
	defer q.Release()
	// MapScanCAS, not ScanCAS: on a losing race the existing row comes back and has to
	// be scanned somewhere; with no destinations ScanCAS fails *after* a winning insert,
	// which reported the claim as an error while leaving it in place.
	applied, err := q.MapScanCAS(map[string]interface{}{})
	if err != nil {
		return false, err
	}
	return applied, nil
}

func (r *repo) ReleaseDataMigration(ctx context.Context, name string) error {
	q := r.session.Session.Query("DELETE FROM data_migrations WHERE name = ?", name).WithContext(ctx)
	defer q.Release()
	return q.Exec()
}

func (r *repo) DeleteSpaceRole(ctx context.Context, spaceID, roleID int64) error {
	stmt, names := spaceRolesTable.Delete()
	q := r.session.Query(stmt, names).WithContext(ctx)
	defer q.Release()
	return q.Bind(spaceID, roleID).Exec()
}

func (r *repo) UpsertRoomRoleOverride(ctx context.Context, o *SpaceRoomRoleOverride) error {
	stmt, names := spaceRoomRoleOverridesTable.Insert()
	q := r.session.Query(stmt, names).WithContext(ctx)
	return q.BindStruct(o).ExecRelease()
}

func (r *repo) ListRoomRoleOverrides(ctx context.Context, spaceID, roomID int64) ([]SpaceRoomRoleOverride, error) {
	stmt, names := spaceRoomRoleOverridesTable.Select()
	q := r.session.Query(stmt, names).WithContext(ctx)
	defer q.Release()
	iter := q.Bind(spaceID, roomID).Iter()
	defer iter.Close()
	var out []SpaceRoomRoleOverride
	var row SpaceRoomRoleOverride
	for iter.StructScan(&row) {
		out = append(out, row)
	}
	if err := iter.Close(); err != nil {
		return nil, err
	}
	return out, nil
}

func (r *repo) DeleteRoomRoleOverride(ctx context.Context, spaceID, roomID, roleID int64) error {
	stmt, names := spaceRoomRoleOverridesTable.Delete()
	q := r.session.Query(stmt, names).WithContext(ctx)
	defer q.Release()
	return q.Bind(spaceID, roomID, roleID).Exec()
}

func (r *repo) UpsertRoomUserOverride(ctx context.Context, o *SpaceRoomUserOverride) error {
	stmt, names := spaceRoomUserOverridesTable.Insert()
	q := r.session.Query(stmt, names).WithContext(ctx)
	return q.BindStruct(o).ExecRelease()
}

func (r *repo) ListRoomUserOverrides(ctx context.Context, spaceID, roomID int64) ([]SpaceRoomUserOverride, error) {
	stmt, names := spaceRoomUserOverridesTable.Select()
	q := r.session.Query(stmt, names).WithContext(ctx)
	defer q.Release()
	iter := q.Bind(spaceID, roomID).Iter()
	defer iter.Close()
	var out []SpaceRoomUserOverride
	var row SpaceRoomUserOverride
	for iter.StructScan(&row) {
		out = append(out, row)
	}
	if err := iter.Close(); err != nil {
		return nil, err
	}
	return out, nil
}

func (r *repo) DeleteRoomUserOverride(ctx context.Context, spaceID, roomID, userID int64) error {
	stmt, names := spaceRoomUserOverridesTable.Delete()
	q := r.session.Query(stmt, names).WithContext(ctx)
	defer q.Release()
	return q.Bind(spaceID, roomID, userID).Exec()
}

// liveBan is whether a row counts: not one that has run out, nor the appeal a ban left behind
// when its own columns, which may go earlier, were already gone.
func liveBan(b *SpaceBan) bool {
	return !b.CreatedAt.IsZero() && (b.ExpiresAt == nil || b.ExpiresAt.After(time.Now()))
}

// banTTL is the TTL of what is written for a ban: 0, for good, unless it runs out.
func banTTL(b *SpaceBan) int {
	if b == nil || b.ExpiresAt == nil {
		return 0
	}
	return ttlUntil(*b.ExpiresAt)
}

// CreateBan writes the ban's own columns only when there is one already: banning someone who is
// banned changes the reason and how long it lasts but is still the same ban, so an appeal it has
// stands. A new ban starts without what an earlier one that ran out may have left.
func (r *repo) CreateBan(ctx context.Context, ban *SpaceBan) error {
	was, err := r.GetBan(ctx, ban.SpaceID, ban.UserID)
	if err != nil {
		return err
	}
	appeal := ""
	if was == nil {
		appeal = ", appeal_text = null, appeal_status = null, appeal_at = null, appeal_decided_by = null, appeal_decided_at = null"
	}
	return r.cql(ctx, "UPDATE space_bans USING TTL ? SET reason = ?, banned_by = ?, created_at = ?, expires_at = ?"+appeal+" WHERE space_id = ? AND user_id = ?",
		banTTL(ban), ban.Reason, ban.BannedBy, ban.CreatedAt, ban.ExpiresAt, ban.SpaceID, ban.UserID).Exec()
}

func (r *repo) GetBan(ctx context.Context, spaceID, userID int64) (*SpaceBan, error) {
	stmt, names := spaceBansTable.Get()
	q := r.session.Query(stmt, names).WithContext(ctx)
	defer q.Release()
	var ban SpaceBan
	if err := q.Bind(spaceID, userID).Get(&ban); err != nil {
		if err == gocql.ErrNotFound {
			return nil, nil
		}
		return nil, err
	}
	if !liveBan(&ban) {
		return nil, nil
	}
	return &ban, nil
}

// DeleteBan is conditional so that it is ordered against OpenBanAppeal: a plain delete racing
// an appeal could leave a row holding only the appeal, which would read as a ban.
func (r *repo) DeleteBan(ctx context.Context, spaceID, userID int64) error {
	_, err := r.session.Query("DELETE FROM space_bans WHERE space_id = ? AND user_id = ? IF EXISTS", nil).
		WithContext(ctx).Bind(spaceID, userID).ExecCASRelease()
	return err
}

func (r *repo) OpenBanAppeal(ctx context.Context, ban *SpaceBan, text string, at time.Time) (bool, error) {
	return r.session.Query("UPDATE space_bans USING TTL ? SET appeal_text = ?, appeal_status = ?, appeal_at = ? WHERE space_id = ? AND user_id = ? IF created_at != null AND appeal_status = null", nil).
		WithContext(ctx).Bind(banTTL(ban), text, BanAppealOpen, at, ban.SpaceID, ban.UserID).ExecCASRelease()
}

func (r *repo) DenyBanAppeal(ctx context.Context, ban *SpaceBan, actorID int64, at time.Time) (bool, error) {
	return r.session.Query("UPDATE space_bans USING TTL ? SET appeal_status = ?, appeal_decided_by = ?, appeal_decided_at = ? WHERE space_id = ? AND user_id = ? IF appeal_status = ?", nil).
		WithContext(ctx).Bind(banTTL(ban), BanAppealDenied, actorID, at, ban.SpaceID, ban.UserID, BanAppealOpen).ExecCASRelease()
}

func (r *repo) ListBans(ctx context.Context, spaceID int64) ([]SpaceBan, error) {
	stmt, names := spaceBansTable.Select()
	q := r.session.Query(stmt, names).WithContext(ctx)
	defer q.Release()
	iter := q.Bind(spaceID).Iter()
	defer iter.Close()
	var out []SpaceBan
	var row SpaceBan
	for iter.StructScan(&row) {
		if liveBan(&row) {
			out = append(out, row)
		}
	}
	if err := iter.Close(); err != nil {
		return nil, err
	}
	return out, nil
}

var spaceEmojiTable = table.New(table.Metadata{
	Name:    "space_emoji",
	Columns: []string{"space_id", "id", "name", "image_hash", "url", "animated", "creator_id", "created_at", "updated_at"},
	PartKey: []string{"space_id"},
	SortKey: []string{"id"},
})

var spaceEmojiByIDTable = table.New(table.Metadata{
	Name:    "space_emoji_by_id",
	Columns: []string{"id", "space_id", "name", "url", "animated"},
	PartKey: []string{"id"},
})

func (r *repo) WithEmojiWrite(ctx context.Context, spaceID int64, write func(context.Context, []SpaceEmoji) error) error {
	ctx, release, err := cluster.BeginListWrite(ctx, r.session, "emoji:"+strconv.FormatInt(spaceID, 10))
	if err != nil {
		return err
	}
	defer release()
	list, err := r.listEmojis(ctx, spaceID, true)
	if err != nil {
		return err
	}
	return write(ctx, list)
}

func (r *repo) ListEmojis(ctx context.Context, spaceID int64) ([]SpaceEmoji, error) {
	return r.listEmojis(ctx, spaceID, false)
}

func (r *repo) listEmojis(ctx context.Context, spaceID int64, forWrite bool) ([]SpaceEmoji, error) {
	stmt, names := spaceEmojiTable.Select()
	q := r.session.Query(stmt, names).WithContext(ctx)
	if forWrite {
		q.SetConsistency(gocql.Quorum)
	}
	var out []SpaceEmoji
	err := q.Bind(spaceID).SelectRelease(&out)
	return out, err
}

func (r *repo) GetEmoji(ctx context.Context, spaceID, emojiID int64) (*SpaceEmoji, error) {
	var e SpaceEmoji
	stmt, names := spaceEmojiTable.Get()
	q := r.session.Query(stmt, names).WithContext(ctx)
	defer q.Release()
	if err := q.Bind(spaceID, emojiID).Get(&e); err != nil {
		if err == gocql.ErrNotFound {
			return nil, nil
		}
		return nil, err
	}
	return &e, nil
}

func (r *repo) GetEmojiByID(ctx context.Context, emojiID int64) (*SpaceEmojiRef, error) {
	var e SpaceEmojiRef
	stmt, names := spaceEmojiByIDTable.Get()
	q := r.session.Query(stmt, names).WithContext(ctx)
	defer q.Release()
	if err := q.Bind(emojiID).Get(&e); err != nil {
		if err == gocql.ErrNotFound {
			return nil, nil
		}
		return nil, err
	}
	return &e, nil
}

func (r *repo) InsertEmojiRefIfAbsent(ctx context.Context, ref *SpaceEmojiRef) error {
	q := r.session.Session.Query(
		"INSERT INTO space_emoji_by_id (id, space_id, name, url, animated) VALUES (?, ?, ?, ?, ?) IF NOT EXISTS",
		ref.ID, ref.SpaceID, ref.Name, ref.URL, ref.Animated,
	).WithContext(ctx)
	defer q.Release()
	// The applied flag is not an error either way: a row that exists is the point.
	return q.Exec()
}

func (r *repo) CreateEmoji(ctx context.Context, e *SpaceEmoji) error {
	b := r.session.Batch(gocql.LoggedBatch).WithContext(ctx)
	b.SetConsistency(gocql.Quorum)
	stmt, _ := spaceEmojiTable.Insert()
	b.Query(stmt, e.SpaceID, e.ID, e.Name, e.ImageHash, e.URL, e.Animated, e.CreatorID, e.CreatedAt, e.UpdatedAt)
	stmt, _ = spaceEmojiByIDTable.Insert()
	b.Query(stmt, e.ID, e.SpaceID, e.Name, e.URL, e.Animated)
	return r.session.ExecuteBatch(b)
}

func (r *repo) UpdateEmojiName(ctx context.Context, spaceID, emojiID int64, name string, now time.Time) error {
	b := r.session.Batch(gocql.LoggedBatch).WithContext(ctx)
	b.SetConsistency(gocql.Quorum)
	stmt, _ := spaceEmojiTable.Update("name", "updated_at")
	b.Query(stmt, name, now, spaceID, emojiID)
	stmt, _ = spaceEmojiByIDTable.Update("name")
	b.Query(stmt, name, emojiID)
	return r.session.ExecuteBatch(b)
}

func (r *repo) DeleteEmoji(ctx context.Context, spaceID, emojiID int64) error {
	b := r.session.Batch(gocql.LoggedBatch).WithContext(ctx)
	b.SetConsistency(gocql.Quorum)
	stmt, _ := spaceEmojiTable.Delete()
	b.Query(stmt, spaceID, emojiID)
	stmt, _ = spaceEmojiByIDTable.Delete()
	b.Query(stmt, emojiID)
	return r.session.ExecuteBatch(b)
}

// DeleteSpace wipes the tables partitioned by space_id alone and then the space row
// itself. Partition-wide deletes, so the number of roles/bans/invites/audit entries does
// not matter; what lives in other partitions is cleared by the caller beforehand.
func (r *repo) DeleteSpace(ctx context.Context, spaceID int64) error {
	if err := r.DeleteNotesInSpace(ctx, spaceID); err != nil {
		return err
	}
	for _, cql := range []string{
		"DELETE FROM space_members WHERE space_id = ?",
		"DELETE FROM space_roles WHERE space_id = ?",
		"DELETE FROM space_bans WHERE space_id = ?",
		"DELETE FROM space_timeouts WHERE space_id = ?",
		"DELETE FROM space_automod WHERE space_id = ?",
		"DELETE FROM space_invites WHERE space_id = ?",
		"DELETE FROM space_emoji WHERE space_id = ?",
		"DELETE FROM space_audit_log WHERE space_id = ?",
	} {
		if err := r.session.Query(cql, nil).WithContext(ctx).Bind(spaceID).ExecRelease(); err != nil {
			return err
		}
	}
	stmt, names := spacesTable.Delete()
	return r.session.Query(stmt, names).WithContext(ctx).Bind(spaceID).ExecRelease()
}
