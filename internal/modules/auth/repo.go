package auth

import (
	"context"
	"errors"
	"strconv"
	"strings"
	"time"

	"github.com/gocql/gocql"
	"github.com/scylladb/gocqlx/v3"
	"github.com/scylladb/gocqlx/v3/table"

	"github.com/StrafeChat/equinox/internal/cluster"
	"github.com/StrafeChat/equinox/internal/db"
	"github.com/StrafeChat/equinox/internal/logger"
)

// ProfileUpdate holds optional fields for PATCH /users/@me.
type ProfileUpdate struct {
	DisplayName *string `json:"display_name,omitempty"`
	Bio         *string `json:"bio,omitempty"`
	AboutMe     *string `json:"about_me,omitempty"`
	Avatar      *string `json:"avatar,omitempty"`
	Banner      *string `json:"banner,omitempty"`
	AccentColor *string `json:"accent_color,omitempty"`
	Pronouns    *string `json:"pronouns,omitempty"`
	// BirthdayOptIn toggles whether birthday fields appear on the profile and the user is
	// announced in spaces. The handler maintains the birthdays_by_day index when it changes.
	BirthdayOptIn *bool `json:"birthday_opt_in,omitempty"`
	// BlockBotPMs: see User.BlockBotPMs. A private setting, never sent to anyone else.
	BlockBotPMs *bool           `json:"block_bot_pms,omitempty"`
	Presence    *PresenceUpdate `json:"presence,omitempty"`
	// Flags is the profile-badge bitfield (see badges.go). Set only by the instance
	// module's admin badge assignment; a nil pointer leaves it unchanged.
	Flags *int `json:"flags,omitempty"`
}

// PresenceUpdate holds optional presence fields (status: online, offline, dnd, idle).
type PresenceUpdate struct {
	Online       *bool   `json:"online,omitempty"`
	Status       *string `json:"status,omitempty"`
	CustomStatus *string `json:"custom_status,omitempty"`
}

type ProfileImages struct{ Avatar, Banner string }

type UserRepository interface {
	Create(ctx context.Context, u *User) error
	GetByID(ctx context.Context, id int64) (*User, error)
	GetByIDs(ctx context.Context, ids []int64) ([]*User, error)
	GetByEmail(ctx context.Context, email string) (*User, error)
	// GetByUsername looks a local user up by username, case-insensitively.
	GetByUsername(ctx context.Context, username string) (*User, error)
	EmailExists(ctx context.Context, email string) (bool, error)
	// UsernameTaken reports whether a username is already claimed (case-insensitively).
	UsernameTaken(ctx context.Context, username string) (bool, error)
	UpdateRelationships(ctx context.Context, userID int64, add, remove []int64) error
	UpdateBlocks(ctx context.Context, userID int64, add, remove []int64) error
	UpdateIgnores(ctx context.Context, userID int64, add, remove []int64) error
	UpdateProfile(ctx context.Context, userID int64, upd *ProfileUpdate) (*User, error)
	// ReplaceProfileImages applies a local profile patch and reports the images it replaced.
	ReplaceProfileImages(ctx context.Context, userID int64, upd *ProfileUpdate) (*User, ProfileImages, error)
	SetBirthdayIndex(ctx context.Context, userID int64, month, day int, present bool) error
	ListBirthdaysOn(ctx context.Context, month, day int) ([]int64, error)
	// SetTOTP writes the encrypted TOTP secret and enabled flag together, since they only
	// ever change as a pair (setup/enable writes both, disable clears both).
	SetTOTP(ctx context.Context, userID int64, secret string, enabled bool) error
	// SetEmailVerified records that the account's address was confirmed through a link
	// sent to it (or disproved - a future address change clears it).
	SetEmailVerified(ctx context.Context, userID int64, verified bool) error
	// ChangeEmail moves the account from oldEmail to newEmail and writes verified with it,
	// in one statement. It claims the new address the way Create does (ErrEmailInUse when
	// another account holds it), moves the row only while it still holds oldEmail
	// (ErrEmailChangeConflict otherwise) and then releases the old claim - only if that
	// claim is still this account's. ErrEmailUnchanged for a case-only difference.
	//
	// Nothing calls this directly but ApplyEmailChange (email_change.go), which adds the
	// per-user lock, the token-revival marker and the gateway event.
	ChangeEmail(ctx context.Context, userID int64, oldEmail, newEmail string, verified bool) error
	// SetPassword replaces the bcrypt hash. Sessions are the caller's business: a reset
	// revokes them, a routine change may not.
	SetPassword(ctx context.Context, userID int64, hash string) error

	// Federation shadows (see User.HomeDomain). UpsertShadow writes the users row and the
	// users_by_remote lookup; it never touches the email/username lookup tables.
	UpsertShadow(ctx context.Context, u *User) error
	GetByRemote(ctx context.Context, homeDomain string, remoteID int64) (*User, error)

	// DeleteAccount removes a local account's users row and its username/email claims in
	// one logged batch (account_delete.go). Only the instance's account-deletion pipeline
	// calls it, after everything else the account had is gone.
	DeleteAccount(ctx context.Context, u *User) error
	// TombstoneShadow blanks a shadow whose home deleted the account and sets deleted_at;
	// the row and its users_by_remote mapping stay (account_delete.go).
	TombstoneShadow(ctx context.Context, userID int64) error
}

var userTable = table.New(table.Metadata{
	Name: "users",
	Columns: []string{
		"id",
		"email",
		"password",
		"username",
		"display_name",
		"avatar",
		"banner",
		"bot",
		"bots",
		"system",
		"bio",
		"pronouns",
		"birthday_opt_in",
		"block_bot_pms",
		"flags",
		"relationships",
		"spaces",
		"blocks",
		"ignores",
		"date_of_birth",
		"verified_email",
		"about_me",
		"accent_color",
		"locale",
		"presence",
		"created_at",
		"updated_at",
		"home_domain",
		"remote_id",
		"totp_enabled",
		"totp_secret",
		"deleted_at",
	},
	PartKey: []string{"id"},
})

var usersByRemoteTable = table.New(table.Metadata{
	Name:    "users_by_remote",
	Columns: []string{"home_domain", "remote_id", "user_id"},
	PartKey: []string{"home_domain"},
	SortKey: []string{"remote_id"},
})

var usersByEmailTable = table.New(table.Metadata{
	Name:    "users_by_email",
	Columns: []string{"email", "user_id"},
	PartKey: []string{"email"},
})

var usersByUsernameTable = table.New(table.Metadata{
	Name:    "users_by_username",
	Columns: []string{"username", "user_id"},
	PartKey: []string{"username"},
})

// usernameKey is how a username is claimed and looked up: trimmed and lowercased, so
// "Alice" and "alice" are one name.
func usernameKey(username string) string {
	return strings.ToLower(strings.TrimSpace(username))
}

type scyllaUserRepo struct {
	session gocqlx.Session
}

func NewUserRepository(session gocqlx.Session) UserRepository {
	return &scyllaUserRepo{session: session}
}

// Create registers a user. The email and username lookup rows are claimed
// first with lightweight transactions (IF NOT EXISTS), so two registrations racing on the
// same address or tag cannot both succeed - the service's EmailExists check is only a
// fast path. Claims are released again if a later step fails.
func (r *scyllaUserRepo) Create(ctx context.Context, u *User) error {
	u.CreatedAt = time.Now().UTC()
	u.UpdatedAt = u.CreatedAt

	applied, err := r.claim(ctx,
		"INSERT INTO users_by_email (email, user_id) VALUES (?, ?) IF NOT EXISTS",
		u.Email, u.ID)
	if err != nil {
		return err
	}
	if !applied {
		return ErrEmailInUse
	}

	applied, err = r.claim(ctx,
		"INSERT INTO users_by_username (username, user_id) VALUES (?, ?) IF NOT EXISTS",
		usernameKey(u.Username), u.ID)
	if err != nil {
		r.release(ctx, "DELETE FROM users_by_email WHERE email = ?", u.Email)
		return err
	}
	if !applied {
		r.release(ctx, "DELETE FROM users_by_email WHERE email = ?", u.Email)
		return ErrUsernameTaken
	}

	stmt, names := userTable.Insert()
	q := r.session.Query(stmt, names).WithContext(ctx)
	if err := q.BindStruct(u).ExecRelease(); err != nil {
		r.release(ctx, "DELETE FROM users_by_email WHERE email = ?", u.Email)
		r.release(ctx, "DELETE FROM users_by_username WHERE username = ?", usernameKey(u.Username))
		return err
	}
	return nil
}

// claim runs a lightweight transaction (INSERT ... IF NOT EXISTS, or an UPDATE/DELETE ... IF)
// and reports whether it was applied.
func (r *scyllaUserRepo) claim(ctx context.Context, stmt string, args ...interface{}) (bool, error) {
	q := r.session.Session.Query(stmt, args...).WithContext(ctx)
	defer q.Release()
	return q.MapScanCAS(map[string]interface{}{})
}

// release best-effort deletes a lookup row claimed by a registration that then failed.
func (r *scyllaUserRepo) release(ctx context.Context, stmt string, args ...interface{}) {
	q := r.session.Session.Query(stmt, args...).WithContext(ctx)
	_ = q.Exec()
	q.Release()
}

func (r *scyllaUserRepo) UpsertShadow(ctx context.Context, u *User) error {
	if u == nil || u.HomeDomain == "" || u.RemoteID == nil {
		return errors.New("shadow user needs home_domain and remote_id")
	}
	now := time.Now().UTC()
	if u.CreatedAt.IsZero() {
		u.CreatedAt = now
	}
	u.UpdatedAt = now
	stmt, names := userTable.Insert()
	if err := r.session.Query(stmt, names).WithContext(ctx).BindStruct(u).ExecRelease(); err != nil {
		return err
	}
	ref := UserByRemote{HomeDomain: u.HomeDomain, RemoteID: *u.RemoteID, UserID: u.ID}
	stmt, names = usersByRemoteTable.Insert()
	return r.session.Query(stmt, names).WithContext(ctx).BindStruct(&ref).ExecRelease()
}

func (r *scyllaUserRepo) GetByRemote(ctx context.Context, homeDomain string, remoteID int64) (*User, error) {
	var row UserByRemote
	stmt, names := usersByRemoteTable.Get()
	q := r.session.Query(stmt, names).WithContext(ctx)
	defer q.Release()
	if err := q.Bind(homeDomain, remoteID).Get(&row); err != nil {
		if err == gocql.ErrNotFound {
			return nil, nil
		}
		return nil, err
	}
	return r.GetByID(ctx, row.UserID)
}

func (r *scyllaUserRepo) GetByID(ctx context.Context, id int64) (*User, error) {
	return r.getByID(ctx, id, false)
}

func (r *scyllaUserRepo) getByID(ctx context.Context, id int64, quorum bool) (*User, error) {
	var u User
	stmt, names := userTable.Get()
	q := r.session.Query(stmt, names).WithContext(ctx)
	defer q.Release()
	if quorum {
		q.Consistency(gocql.Quorum)
	}
	if err := q.Bind(id).Get(&u); err != nil {
		if err == gocql.ErrNotFound {
			return nil, nil
		}
		return nil, err
	}
	return withAutomaticIdle(ctx, &u), nil
}

// GetByIDs fetches multiple users by ID in a single query. Returns a slice ordered by input; nil for missing users.
func (r *scyllaUserRepo) GetByIDs(ctx context.Context, ids []int64) ([]*User, error) {
	if len(ids) == 0 {
		return nil, nil
	}
	seen := make(map[int64]bool, len(ids))
	unique := make([]int64, 0, len(ids))
	for _, id := range ids {
		if !seen[id] {
			seen[id] = true
			unique = append(unique, id)
		}
	}
	stmt := "SELECT " + strings.Join(userTable.Metadata().Columns, ", ") + " FROM users WHERE id IN ?"
	var rows []User
	for _, chunk := range db.Chunks(unique) {
		var part []User
		if err := r.session.Query(stmt, nil).WithContext(ctx).Bind(chunk).SelectRelease(&part); err != nil {
			return nil, err
		}
		rows = append(rows, part...)
	}
	// Build id->user map and reorder to match input (nil for missing users)
	byID := make(map[int64]*User, len(rows))
	for i := range rows {
		byID[rows[i].ID] = &rows[i]
	}
	result := make([]*User, len(ids))
	for i, id := range ids {
		result[i] = byID[id]
	}
	refreshAutomaticIdle(ctx, result)
	return result, nil
}

func (r *scyllaUserRepo) GetByEmail(ctx context.Context, email string) (*User, error) {
	var row UserByEmail
	stmt, names := usersByEmailTable.Get()
	q := r.session.Query(stmt, names).WithContext(ctx)
	defer q.Release()
	if err := q.Bind(email).Get(&row); err != nil {
		if err == gocql.ErrNotFound {
			return nil, nil
		}
		return nil, err
	}
	return r.GetByID(ctx, row.UserID)
}

func (r *scyllaUserRepo) GetByUsername(ctx context.Context, username string) (*User, error) {
	var row UserByUsername
	stmt, names := usersByUsernameTable.Get()
	q := r.session.Query(stmt, names).WithContext(ctx)
	defer q.Release()
	if err := q.Bind(usernameKey(username)).Get(&row); err != nil {
		if err == gocql.ErrNotFound {
			return nil, nil
		}
		return nil, err
	}
	return r.GetByID(ctx, row.UserID)
}

func (r *scyllaUserRepo) EmailExists(ctx context.Context, email string) (bool, error) {
	var row UserByEmail
	stmt, names := usersByEmailTable.Get()
	q := r.session.Query(stmt, names).WithContext(ctx)
	defer q.Release()
	if err := q.Bind(email).Get(&row); err != nil {
		if err == gocql.ErrNotFound {
			return false, nil
		}
		return false, err
	}
	return true, nil
}

func (r *scyllaUserRepo) UsernameTaken(ctx context.Context, username string) (bool, error) {
	var row UserByUsername
	stmt, names := usersByUsernameTable.Get()
	q := r.session.Query(stmt, names).WithContext(ctx)
	defer q.Release()
	if err := q.Bind(usernameKey(username)).Get(&row); err != nil {
		if err == gocql.ErrNotFound {
			return false, nil
		}
		return false, err
	}
	return true, nil
}

func (r *scyllaUserRepo) UpdateBlocks(ctx context.Context, userID int64, add, remove []int64) error {
	for _, blockedID := range add {
		q := r.session.Session.Query(
			"UPDATE users SET blocks = blocks + ? WHERE id = ?",
			[]int64{blockedID}, userID,
		).WithContext(ctx)
		err := q.Exec()
		q.Release()
		if err != nil {
			return err
		}
	}
	for _, blockedID := range remove {
		q := r.session.Session.Query(
			"UPDATE users SET blocks = blocks - ? WHERE id = ?",
			[]int64{blockedID}, userID,
		).WithContext(ctx)
		err := q.Exec()
		q.Release()
		if err != nil {
			return err
		}
	}
	return nil
}

func (r *scyllaUserRepo) UpdateIgnores(ctx context.Context, userID int64, add, remove []int64) error {
	if len(add) > 0 {
		q := r.session.Session.Query("UPDATE users SET ignores = ignores + ? WHERE id = ?", add, userID).WithContext(ctx)
		err := q.Exec()
		q.Release()
		if err != nil {
			return err
		}
	}
	if len(remove) > 0 {
		q := r.session.Session.Query("UPDATE users SET ignores = ignores - ? WHERE id = ?", remove, userID).WithContext(ctx)
		err := q.Exec()
		q.Release()
		if err != nil {
			return err
		}
	}
	return nil
}

func (r *scyllaUserRepo) UpdateRelationships(ctx context.Context, userID int64, add, remove []int64) error {
	for _, friendID := range add {
		q := r.session.Session.Query(
			"UPDATE users SET relationships = relationships + ? WHERE id = ?",
			[]int64{friendID}, userID,
		).WithContext(ctx)
		err := q.Exec()
		q.Release()
		if err != nil {
			return err
		}
	}
	for _, friendID := range remove {
		q := r.session.Session.Query(
			"UPDATE users SET relationships = relationships - ? WHERE id = ?",
			[]int64{friendID}, userID,
		).WithContext(ctx)
		err := q.Exec()
		q.Release()
		if err != nil {
			return err
		}
	}
	return nil
}

func (r *scyllaUserRepo) ReplaceProfileImages(ctx context.Context, userID int64, upd *ProfileUpdate) (*User, ProfileImages, error) {
	ctx, release, err := cluster.BeginListWrite(ctx, r.session, "profile-images:"+strconv.FormatInt(userID, 10))
	if err != nil {
		return nil, ProfileImages{}, err
	}
	defer release()
	u, err := r.getByID(ctx, userID, true)
	if err != nil || u == nil {
		return nil, ProfileImages{}, err
	}
	old := ProfileImages{Avatar: u.Avatar, Banner: u.Banner}
	updated, err := r.writeProfile(ctx, u, upd, true)
	return updated, old, err
}

func (r *scyllaUserRepo) UpdateProfile(ctx context.Context, userID int64, upd *ProfileUpdate) (*User, error) {
	if upd == nil {
		return r.GetByID(ctx, userID)
	}
	u, err := r.GetByID(ctx, userID)
	if err != nil || u == nil {
		return u, err
	}
	return r.writeProfile(ctx, u, upd, false)
}

func (r *scyllaUserRepo) writeProfile(ctx context.Context, u *User, upd *ProfileUpdate, quorum bool) (*User, error) {
	u.UpdatedAt = time.Now().UTC()
	if upd.DisplayName != nil {
		u.DisplayName = *upd.DisplayName
	}
	if upd.Bio != nil {
		u.Bio = *upd.Bio
	}
	if upd.AboutMe != nil {
		u.AboutMe = *upd.AboutMe
	}
	if upd.Avatar != nil {
		u.Avatar = *upd.Avatar
	}
	if upd.Banner != nil {
		u.Banner = *upd.Banner
	}
	if upd.AccentColor != nil {
		u.AccentColor = *upd.AccentColor
	}
	if upd.Pronouns != nil {
		u.Pronouns = *upd.Pronouns
	}
	if upd.BirthdayOptIn != nil {
		u.BirthdayOptIn = *upd.BirthdayOptIn
	}
	if upd.BlockBotPMs != nil {
		u.BlockBotPMs = *upd.BlockBotPMs
	}
	if upd.Flags != nil {
		u.Flags = *upd.Flags
	}
	if upd.Presence != nil {
		if upd.Presence.Online != nil {
			u.Presence.Online = *upd.Presence.Online
		}
		if upd.Presence.Status != nil {
			u.Presence.Status = *upd.Presence.Status
		}
		if upd.Presence.CustomStatus != nil {
			u.Presence.CustomStatus = *upd.Presence.CustomStatus
		}
	}
	stmt, names := userTable.Update("display_name", "bio", "about_me", "avatar", "banner", "accent_color", "pronouns", "birthday_opt_in", "block_bot_pms", "flags", "presence", "updated_at")
	q := r.session.Query(stmt, names).WithContext(ctx)
	if quorum {
		q.Consistency(gocql.Quorum)
	}
	// A concurrent presence or bio update must not restore a retired image.
	var avatar, banner any = gocql.UnsetValue, gocql.UnsetValue
	if upd.Avatar != nil {
		avatar = u.Avatar
	}
	if upd.Banner != nil {
		banner = u.Banner
	}
	err := q.Bind(u.DisplayName, u.Bio, u.AboutMe, avatar, banner, u.AccentColor, u.Pronouns, u.BirthdayOptIn, u.BlockBotPMs, u.Flags, u.Presence, u.UpdatedAt, u.ID).ExecRelease()
	if err == nil {
		withAutomaticIdle(ctx, u)
	}
	return u, err
}

func (r *scyllaUserRepo) SetTOTP(ctx context.Context, userID int64, secret string, enabled bool) error {
	stmt, names := userTable.Update("totp_secret", "totp_enabled")
	q := r.session.Query(stmt, names).WithContext(ctx)
	return q.Bind(secret, enabled, userID).ExecRelease()
}

// SetBirthdayIndex adds or removes a user from the birthdays_by_day partition for (month, day),
// which the daily announcement job reads. Called when a user opts in/out (present=opt-in state).
func (r *scyllaUserRepo) SetBirthdayIndex(ctx context.Context, userID int64, month, day int, present bool) error {
	if month < 1 || month > 12 || day < 1 || day > 31 {
		return nil
	}
	if present {
		return r.session.Query("INSERT INTO birthdays_by_day (month, day, user_id) VALUES (?, ?, ?)", nil).
			WithContext(ctx).Bind(month, day, userID).ExecRelease()
	}
	return r.session.Query("DELETE FROM birthdays_by_day WHERE month = ? AND day = ? AND user_id = ?", nil).
		WithContext(ctx).Bind(month, day, userID).ExecRelease()
}

// ListBirthdaysOn returns the user ids with a birthday on (month, day), from the index.
func (r *scyllaUserRepo) ListBirthdaysOn(ctx context.Context, month, day int) ([]int64, error) {
	iter := r.session.Query("SELECT user_id FROM birthdays_by_day WHERE month = ? AND day = ?", nil).
		WithContext(ctx).Bind(month, day).Iter()
	var out []int64
	var uid int64
	for iter.Scan(&uid) {
		out = append(out, uid)
	}
	return out, iter.Close()
}

func (r *scyllaUserRepo) SetEmailVerified(ctx context.Context, userID int64, verified bool) error {
	stmt, names := userTable.Update("verified_email", "updated_at")
	q := r.session.Query(stmt, names).WithContext(ctx)
	return q.Bind(verified, time.Now().UTC(), userID).ExecRelease()
}

// ChangeEmail is the only statement sequence that moves an address (see the interface).
//
// The claim on the new address is an LWT, so two accounts can never both hold it. The row
// update is conditional on the old address (IF email = ?), so two concurrent changes on one
// account (A->B and A->C) cannot both land: the loser gives its claim back and reports a
// conflict instead of leaving an orphan index row that would work as a second login address.
// Every release is conditional on the claim still being this account's (IF user_id = ?): a
// stale old address that has since been released and claimed by someone else is never
// deleted from under them.
func (r *scyllaUserRepo) ChangeEmail(ctx context.Context, userID int64, oldEmail, newEmail string, verified bool) error {
	if strings.EqualFold(oldEmail, newEmail) {
		return ErrEmailUnchanged
	}
	applied, err := r.claim(ctx,
		"INSERT INTO users_by_email (email, user_id) VALUES (?, ?) IF NOT EXISTS",
		newEmail, userID)
	if err != nil {
		return err
	}
	if !applied {
		return ErrEmailInUse
	}
	applied, err = r.claim(ctx,
		"UPDATE users SET email = ?, verified_email = ?, updated_at = ? WHERE id = ? IF email = ?",
		newEmail, verified, time.Now().UTC(), userID, oldEmail)
	if err != nil {
		// An LWT timeout has an unknown outcome: ask the row what happened rather than
		// guess. A raw read, not GetByID, so it needs only the columns this method touches.
		var current string
		q := r.session.Session.Query("SELECT email FROM users WHERE id = ?", userID).WithContext(ctx)
		readErr := q.Scan(&current)
		q.Release()
		switch {
		case readErr == nil && current == newEmail:
			// It landed; carry on and release the old claim.
		case readErr == nil && current == oldEmail:
			r.releaseEmailClaim(ctx, newEmail, userID)
			return err
		default:
			// Unknown either way: keep the claim rather than risk freeing an address the
			// row now holds.
			return err
		}
	} else if !applied {
		r.releaseEmailClaim(ctx, newEmail, userID)
		return ErrEmailChangeConflict
	}
	if oldEmail != "" {
		if err := r.releaseEmailClaim(ctx, oldEmail, userID); err != nil {
			// The change itself already happened; the old address stays reserved until an
			// operator frees it, which is the safe direction.
			logger.Err("auth", err, map[string]any{"stage": "release_old_email", "user_id": userID})
		}
	}
	return nil
}

// releaseEmailClaim frees an address in users_by_email only while it still points at
// userID. Never an unconditional DELETE in the email-change path.
func (r *scyllaUserRepo) releaseEmailClaim(ctx context.Context, email string, userID int64) error {
	_, err := r.claim(ctx, "DELETE FROM users_by_email WHERE email = ? IF user_id = ?", email, userID)
	return err
}

func (r *scyllaUserRepo) SetPassword(ctx context.Context, userID int64, hash string) error {
	stmt, names := userTable.Update("password", "updated_at")
	q := r.session.Query(stmt, names).WithContext(ctx)
	return q.Bind(hash, time.Now().UTC(), userID).ExecRelease()
}
