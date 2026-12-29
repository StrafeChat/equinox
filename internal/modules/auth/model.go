package auth

import (
	"fmt"
	"slices"
	"time"

	"github.com/gocql/gocql"
)

type UserPresence struct {
	// AutomaticIdle is read from live gateway state; never marshalled to Scylla or JSON.
	AutomaticIdle bool   `db:"-" json:"-"`
	Online        bool   `db:"online" json:"-"`
	Status        string `db:"status" json:"status"`
	CustomStatus  string `db:"custom_status" json:"custom_status"`
}

func (u UserPresence) MarshalUDT(name string, info gocql.TypeInfo) ([]byte, error) {
	switch name {
	case "online":
		return gocql.Marshal(info, u.Online)
	case "status":
		return gocql.Marshal(info, u.Status)
	case "custom_status":
		return gocql.Marshal(info, u.CustomStatus)
	default:
		return nil, nil
	}
}

func (u *UserPresence) UnmarshalUDT(name string, info gocql.TypeInfo, data []byte) error {
	switch name {
	case "online":
		return gocql.Unmarshal(info, data, &u.Online)
	case "status":
		return gocql.Unmarshal(info, data, &u.Status)
	case "custom_status":
		return gocql.Unmarshal(info, data, &u.CustomStatus)
	default:
		return nil
	}
}

type User struct {
	ID            int64    `db:"id" json:"id"`
	Email         string   `db:"email" json:"email"`
	PasswordHash  string   `db:"password" json:"-"`
	Username      string   `db:"username" json:"username"`
	DisplayName   string   `db:"display_name" json:"display_name"`
	Avatar        string   `db:"avatar" json:"avatar"`
	Banner        string   `db:"banner" json:"banner"`
	Bot           bool     `db:"bot" json:"bot"`
	Bots          []string `db:"bots" json:"bots"`
	System        bool     `db:"system" json:"system"`
	Bio           string   `db:"bio" json:"bio"`
	Pronouns      string   `db:"pronouns" json:"pronouns"`
	BirthdayOptIn bool     `db:"birthday_opt_in" json:"birthday_opt_in"`
	// BlockBotPMs refuses new PMs that a bot starts with this account (Discord's "Allow
	// direct messages from apps" turned off). A PM the person opened themselves is unaffected.
	BlockBotPMs   bool    `db:"block_bot_pms" json:"block_bot_pms"`
	Flags         int     `db:"flags" json:"flags"`
	Relationships []int64 `db:"relationships" json:"relationships"`
	Spaces        []int64 `db:"spaces" json:"spaces"`
	Blocks        []int64 `db:"blocks" json:"blocks,omitempty"`
	// Ignores is who this account ignores (relationships.Service.Ignore). Never serialized:
	// only the owner may learn of it, through their relationships.
	Ignores       []int64      `db:"ignores" json:"-"`
	DateOfBirth   time.Time    `db:"date_of_birth" json:"date_of_birth"`
	VerifiedEmail bool         `db:"verified_email" json:"verified_email"`
	AboutMe       string       `db:"about_me" json:"about_me"`
	AccentColor   string       `db:"accent_color" json:"accent_color"`
	Locale        string       `db:"locale" json:"locale"`
	Presence      UserPresence `db:"presence" json:"presence"`
	CreatedAt     time.Time    `db:"created_at" json:"created_at"`
	UpdatedAt     time.Time    `db:"updated_at" json:"updated_at"`
	// Federation: set only on "shadow" rows - local copies of users whose home is another
	// instance. HomeDomain is that instance and RemoteID the id it knows them by; every
	// other column is a cached copy of their profile. Shadows have no email/password and
	// are absent from the email/username lookup tables (they can't log in here).
	HomeDomain string `db:"home_domain" json:"home_domain,omitempty"`
	RemoteID   *int64 `db:"remote_id" json:"-"`
	// Two-factor auth. TOTPSecret is AES-256-GCM ciphertext (see totp.go), never the raw
	// base32 secret - it must never reach a JSON response, hence "-".
	TOTPEnabled bool   `db:"totp_enabled" json:"totp_enabled"`
	TOTPSecret  string `db:"totp_secret" json:"-"`
	// DeletedAt is set only on a shadow whose home instance deleted the account
	// (federation POST /users/delete): the row stays so history naming it still resolves,
	// with every profile field blanked. A local account is deleted outright (no row at
	// all), so it never carries this. See TombstoneShadow.
	DeletedAt *time.Time `db:"deleted_at" json:"-"`
}

// IsDeleted reports whether this row is a tombstoned shadow (see DeletedAt). A deleted
// local account has no row, so callers also treat a nil user as deleted where it matters.
func (u *User) IsDeleted() bool {
	return u != nil && u.DeletedAt != nil
}

// HasTwoFactor reports whether a second factor is required at login: TOTP, or a WebAuthn
// credential passed in separately since it lives in its own table.
func (u *User) HasTwoFactor(hasWebAuthn bool) bool {
	return u != nil && (u.TOTPEnabled || hasWebAuthn)
}

// IsRemote reports whether this row is a shadow of a user on another instance.
func (u *User) IsRemote() bool {
	return u != nil && u.HomeDomain != "" && u.RemoteID != nil
}

// OriginID is the id the user's home instance knows them by (their own id for local users).
func (u *User) OriginID() int64 {
	if u.IsRemote() {
		return *u.RemoteID
	}
	return u.ID
}

// UserByRemote maps a federated identity (@remote_id:home_domain) to its local shadow row.
type UserByRemote struct {
	HomeDomain string `db:"home_domain"`
	RemoteID   int64  `db:"remote_id"`
	UserID     int64  `db:"user_id"`
}

type UserByEmail struct {
	Email  string `db:"email"`
	UserID int64  `db:"user_id"`
}

// UserByUsername claims a username. The key is the lowercased username, so uniqueness is
// case-insensitive, while the users row keeps the spelling the person chose.
type UserByUsername struct {
	Username string `db:"username"`
	UserID   int64  `db:"user_id"`
}

type RegisterInput struct {
	Email       string    `json:"email"`
	Username    string    `json:"username"`
	Password    string    `json:"password"`
	DateOfBirth time.Time `json:"date_of_birth"`
	// CaptchaToken is the challenge response from the client widget. Only looked at when
	// the instance has a captcha configured; ignored entirely otherwise.
	CaptchaToken string `json:"captcha_token"`
	// Invite is an instance invite code. Required only when the instance is invite-only
	// and this is not the very first account on it.
	Invite string `json:"invite"`
}

// Session is stored in sessions_by_user and sessions_by_token (token_hash is the raw hash).
type Session struct {
	UserID     int64     `db:"user_id"`
	SessionID  int64     `db:"session_id"`
	TokenHash  string    `db:"token_hash"`
	CreatedAt  time.Time `db:"created_at"`
	ExpiresAt  time.Time `db:"expires_at"`
	IPAddress  string    `db:"ip_address"`
	UserAgent  string    `db:"user_agent"`
	DeviceName string    `db:"device_name"`
	RevokedAt  time.Time `db:"revoked_at"`
}

// LoginInput is the request body for POST /auth/login.
type LoginInput struct {
	Email    string `json:"email"`
	Password string `json:"password"`
	// SSOLinkTicket is set when the person is signing in to link the SSO identity they just
	// proved (the 409 sso_link_required answer of /auth/sso/complete).
	SSOLinkTicket string `json:"sso_link_ticket"`
}

// ProfilePublicExtras are the profile fields to merge into any PUBLIC user object: pronouns
// (always, like the bio) and the birthday fields - which appear only when the user opted in and
// has a date of birth, and never expose the birth year. birthday is "MM-DD"; is_birthday is true
// on the day (UTC).
// BirthdayMMDD returns the user's birthday as "MM-DD" (empty when no date of birth). Used on
// the self view so the owner always sees their own birthday regardless of the opt-in setting.
func BirthdayMMDD(u *User) string {
	if u == nil || u.DateOfBirth.IsZero() {
		return ""
	}
	return fmt.Sprintf("%02d-%02d", int(u.DateOfBirth.Month()), u.DateOfBirth.Day())
}

// CelebrateLeapBirthdays reports whether February 29 birthdays fall on
// February 28 this year, and today is that day. The stored birthday stays 02-29.
func CelebrateLeapBirthdays(today time.Time) bool {
	return today.Month() == time.February && today.Day() == 28 && today.AddDate(0, 0, 1).Month() == time.March
}

func ProfilePublicExtras(u *User) map[string]interface{} {
	m := map[string]interface{}{"pronouns": u.Pronouns}
	if u.BirthdayOptIn && !u.DateOfBirth.IsZero() {
		mo, d := int(u.DateOfBirth.Month()), u.DateOfBirth.Day()
		m["birthday"] = fmt.Sprintf("%02d-%02d", mo, d)
		now := time.Now().UTC()
		m["is_birthday"] = (int(now.Month()) == mo && now.Day() == d) ||
			(mo == 2 && d == 29 && CelebrateLeapBirthdays(now))
	}
	return m
}

// MergeProfilePublicExtras writes ProfilePublicExtras into an existing user map in place.
func MergeProfilePublicExtras(dst map[string]interface{}, u *User) map[string]interface{} {
	for k, v := range ProfilePublicExtras(u) {
		dst[k] = v
	}
	return dst
}

// AdultAge is how old someone must be for an age-restricted room or space.
const AdultAge = 18

// Underage reports whether the account says it belongs to someone younger than AdultAge. Someone
// from another instance never is, here: only their own instance knows, and it keeps age-restricted
// rooms from them itself. Neither is an account from before dates of birth were asked for.
func (u *User) Underage() bool {
	if u == nil || u.Bot || u.System || u.IsRemote() || u.DateOfBirth.IsZero() {
		return false
	}
	return !reachedAge(u.DateOfBirth, AdultAge, time.Now())
}

// IgnoresUser reports whether this account ignores other.
func (u *User) IgnoresUser(other int64) bool {
	return u != nil && slices.Contains(u.Ignores, other)
}
