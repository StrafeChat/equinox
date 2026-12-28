package auth

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/redis/go-redis/v9"

	"github.com/StrafeChat/equinox/internal/config"
	"github.com/StrafeChat/equinox/internal/safego"
)

const userCacheTTL = 10 * time.Minute

// cachedPresence stores presence for Redis; includes Online so initial load shows correct status.
type cachedPresence struct {
	Online       bool   `json:"online"`
	Status       string `json:"status"`
	CustomStatus string `json:"custom_status"`
}

// cachedUser is User without PasswordHash, for safe Redis storage.
type cachedUser struct {
	ID            int64          `json:"id"`
	Email         string         `json:"email"`
	Username      string         `json:"username"`
	DisplayName   string         `json:"display_name"`
	Avatar        string         `json:"avatar"`
	Banner        string         `json:"banner"`
	Bot           bool           `json:"bot"`
	Bots          []string       `json:"bots"`
	System        bool           `json:"system"`
	Bio           string         `json:"bio"`
	Pronouns      string         `json:"pronouns"`
	BirthdayOptIn bool           `json:"birthday_opt_in"`
	BlockBotPMs   bool           `json:"block_bot_pms"`
	Flags         int            `json:"flags"`
	Relationships []int64        `json:"relationships"`
	Spaces        []int64        `json:"spaces"`
	Blocks        []int64        `json:"blocks,omitempty"`
	Ignores       []int64        `json:"ignores,omitempty"`
	DateOfBirth   time.Time      `json:"date_of_birth"`
	VerifiedEmail bool           `json:"verified_email"`
	AboutMe       string         `json:"about_me"`
	AccentColor   string         `json:"accent_color"`
	Locale        string         `json:"locale"`
	Presence      cachedPresence `json:"presence"`
	CreatedAt     time.Time      `json:"created_at"`
	UpdatedAt     time.Time      `json:"updated_at"`
	HomeDomain    string         `json:"home_domain,omitempty"`
	RemoteID      *int64         `json:"remote_id,omitempty"`
	DeletedAt     *time.Time     `json:"deleted_at,omitempty"`
	// TOTPEnabled/TOTPSecret are deliberately excluded, like PasswordHash: a cache-aside
	// GetByID racing a concurrent SetTOTP write can re-populate the cache with the
	// pre-write snapshot *after* SetTOTP's own invalidation runs, serving stale 2FA state
	// for up to the full cache TTL. Reads that must be correct now use
	// TwoFactorRepository.GetTOTPState instead, which never goes through this cache.
}

func userToCached(u *User) *cachedUser {
	if u == nil {
		return nil
	}
	return &cachedUser{
		ID:            u.ID,
		Email:         u.Email,
		Username:      u.Username,
		DisplayName:   u.DisplayName,
		Avatar:        u.Avatar,
		Banner:        u.Banner,
		Bot:           u.Bot,
		Bots:          u.Bots,
		System:        u.System,
		Bio:           u.Bio,
		Pronouns:      u.Pronouns,
		BirthdayOptIn: u.BirthdayOptIn,
		BlockBotPMs:   u.BlockBotPMs,
		Flags:         u.Flags,
		Relationships: u.Relationships,
		Spaces:        u.Spaces,
		Blocks:        u.Blocks,
		Ignores:       u.Ignores,
		DateOfBirth:   u.DateOfBirth,
		VerifiedEmail: u.VerifiedEmail,
		AboutMe:       u.AboutMe,
		AccentColor:   u.AccentColor,
		Locale:        u.Locale,
		Presence: cachedPresence{
			Online:       u.Presence.Online,
			Status:       u.Presence.Status,
			CustomStatus: u.Presence.CustomStatus,
		},
		CreatedAt:  u.CreatedAt,
		UpdatedAt:  u.UpdatedAt,
		HomeDomain: u.HomeDomain,
		RemoteID:   u.RemoteID,
		DeletedAt:  u.DeletedAt,
	}
}

func cachedToUser(c *cachedUser, passwordHash string) *User {
	if c == nil {
		return nil
	}
	return &User{
		ID:            c.ID,
		Email:         c.Email,
		PasswordHash:  passwordHash,
		Username:      c.Username,
		DisplayName:   c.DisplayName,
		Avatar:        c.Avatar,
		Banner:        c.Banner,
		Bot:           c.Bot,
		Bots:          c.Bots,
		System:        c.System,
		Bio:           c.Bio,
		Pronouns:      c.Pronouns,
		BirthdayOptIn: c.BirthdayOptIn,
		BlockBotPMs:   c.BlockBotPMs,
		Flags:         c.Flags,
		Relationships: c.Relationships,
		Spaces:        c.Spaces,
		Blocks:        c.Blocks,
		Ignores:       c.Ignores,
		DateOfBirth:   c.DateOfBirth,
		VerifiedEmail: c.VerifiedEmail,
		AboutMe:       c.AboutMe,
		AccentColor:   c.AccentColor,
		Locale:        c.Locale,
		Presence: UserPresence{
			Online:       c.Presence.Online,
			Status:       c.Presence.Status,
			CustomStatus: c.Presence.CustomStatus,
		},
		CreatedAt:  c.CreatedAt,
		UpdatedAt:  c.UpdatedAt,
		HomeDomain: c.HomeDomain,
		RemoteID:   c.RemoteID,
		DeletedAt:  c.DeletedAt,
	}
}

// CachedUserRepository wraps a UserRepository with Redis cache-aside for GetByID and GetByUsername.
type CachedUserRepository struct {
	repo   UserRepository
	redis  *redis.Client
	prefix string
}

// NewCachedUserRepository returns a user repo that caches GetByID and GetByUsername.
func NewCachedUserRepository(repo UserRepository, redis *redis.Client, cfg *config.Config) UserRepository {
	if redis == nil || !cfg.Database.Redis.CacheEnabled {
		return repo
	}
	prefix := cfg.Database.Redis.CachePrefix
	if prefix != "" && !strings.HasSuffix(prefix, ":") {
		prefix += ":"
	}
	return &CachedUserRepository{
		repo:   repo,
		redis:  redis,
		prefix: prefix,
	}
}

func (r *CachedUserRepository) invalidateUser(ctx context.Context, id int64) {
	_ = r.redis.Del(ctx, r.userKey(id))
}

func (r *CachedUserRepository) userKey(id int64) string {
	return r.prefix + "user:" + fmt.Sprintf("%d", id)
}

func (r *CachedUserRepository) userNameKey(username string) string {
	return r.prefix + "user:name:" + usernameKey(username)
}

// InvalidateUser drops a user's cached profile and the lookup entry of a username they no
// longer have - for writers outside this repository (the username migration renames rows).
func (r *CachedUserRepository) InvalidateUser(ctx context.Context, id int64, oldUsername string) {
	r.invalidateUser(ctx, id)
	if oldUsername != "" {
		_ = r.redis.Del(ctx, r.userNameKey(oldUsername))
	}
}

// Create claims the name, then drops any user:name:<key> entry left over from an account
// that held the name before it was deleted, so the new holder is never answered with the
// old account (DeleteAccount purges it too; this is the belt to that's braces).
func (r *CachedUserRepository) Create(ctx context.Context, u *User) error {
	if err := r.repo.Create(ctx, u); err != nil {
		return err
	}
	_ = r.redis.Del(ctx, r.userNameKey(u.Username))
	return nil
}

func (r *CachedUserRepository) UpsertShadow(ctx context.Context, u *User) error {
	if err := r.repo.UpsertShadow(ctx, u); err != nil {
		return err
	}
	r.invalidateUser(ctx, u.ID)
	return nil
}

func (r *CachedUserRepository) GetByRemote(ctx context.Context, homeDomain string, remoteID int64) (*User, error) {
	return r.repo.GetByRemote(ctx, homeDomain, remoteID)
}

func (r *CachedUserRepository) GetByID(ctx context.Context, id int64) (*User, error) {
	key := r.userKey(id)
	val, err := r.redis.Get(ctx, key).Bytes()
	if err == nil {
		var c cachedUser
		if json.Unmarshal(val, &c) == nil {
			return withAutomaticIdle(ctx, cachedToUser(&c, "")), nil
		}
	}

	u, err := r.repo.GetByID(ctx, id)
	if err != nil || u == nil {
		return u, err
	}

	b, _ := json.Marshal(userToCached(u))
	_ = r.redis.Set(ctx, key, b, userCacheTTL)
	return u, nil
}

func (r *CachedUserRepository) GetByIDs(ctx context.Context, ids []int64) ([]*User, error) {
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

	// Pipeline the cache reads instead of one Redis round trip per user.
	byID := make(map[int64]*User, len(unique))
	cmds := make(map[int64]*redis.StringCmd, len(unique))
	pipe := r.redis.Pipeline()
	for _, id := range unique {
		cmds[id] = pipe.Get(ctx, r.userKey(id))
	}
	_, _ = pipe.Exec(ctx) // per-key misses surface as errors on the individual cmds below

	var missing []int64
	for _, id := range unique {
		val, err := cmds[id].Bytes()
		if err != nil {
			missing = append(missing, id)
			continue
		}
		var c cachedUser
		if json.Unmarshal(val, &c) != nil {
			missing = append(missing, id)
			continue
		}
		byID[id] = cachedToUser(&c, "")
	}

	if len(missing) > 0 {
		users, err := r.repo.GetByIDs(ctx, missing)
		if err != nil {
			return nil, err
		}
		setPipe := r.redis.Pipeline()
		for i, u := range users {
			if u == nil {
				continue
			}
			byID[missing[i]] = u
			b, _ := json.Marshal(userToCached(u))
			setPipe.Set(ctx, r.userKey(u.ID), b, userCacheTTL)
		}
		_, _ = setPipe.Exec(ctx)
	}

	result := make([]*User, len(ids))
	for i, id := range ids {
		result[i] = byID[id]
	}
	refreshAutomaticIdle(ctx, result)
	return result, nil
}

func (r *CachedUserRepository) GetByEmail(ctx context.Context, email string) (*User, error) {
	return r.repo.GetByEmail(ctx, email)
}

func (r *CachedUserRepository) GetByUsername(ctx context.Context, username string) (*User, error) {
	key := r.userNameKey(username)
	val, err := r.redis.Get(ctx, key).Bytes()
	if err == nil {
		var c cachedUser
		// Trust a hit only when it is still about this name: an entry that names someone
		// else (a stale lookup from before a rename or a deletion) is ignored and refreshed.
		if json.Unmarshal(val, &c) == nil && usernameKey(c.Username) == usernameKey(username) {
			return withAutomaticIdle(ctx, cachedToUser(&c, "")), nil
		}
	}

	u, err := r.repo.GetByUsername(ctx, username)
	if err != nil || u == nil {
		return u, err
	}

	b, _ := json.Marshal(userToCached(u))
	_ = r.redis.Set(ctx, key, b, userCacheTTL)
	_ = r.redis.Set(ctx, r.userKey(u.ID), b, userCacheTTL)
	return u, nil
}

func (r *CachedUserRepository) EmailExists(ctx context.Context, email string) (bool, error) {
	return r.repo.EmailExists(ctx, email)
}

func (r *CachedUserRepository) UsernameTaken(ctx context.Context, username string) (bool, error) {
	return r.repo.UsernameTaken(ctx, username)
}

func (r *CachedUserRepository) UpdateBlocks(ctx context.Context, userID int64, add, remove []int64) error {
	if err := r.repo.UpdateBlocks(ctx, userID, add, remove); err != nil {
		return err
	}
	r.invalidateUser(context.Background(), userID)
	return nil
}

func (r *CachedUserRepository) UpdateIgnores(ctx context.Context, userID int64, add, remove []int64) error {
	if err := r.repo.UpdateIgnores(ctx, userID, add, remove); err != nil {
		return err
	}
	r.invalidateUser(context.Background(), userID)
	return nil
}

func (r *CachedUserRepository) UpdateRelationships(ctx context.Context, userID int64, add, remove []int64) error {
	if err := r.repo.UpdateRelationships(ctx, userID, add, remove); err != nil {
		return err
	}
	r.invalidateUser(context.Background(), userID)
	for _, id := range add {
		r.invalidateUser(context.Background(), id)
	}
	for _, id := range remove {
		r.invalidateUser(context.Background(), id)
	}
	return nil
}

func (r *CachedUserRepository) ReplaceProfileImages(ctx context.Context, userID int64, upd *ProfileUpdate) (*User, ProfileImages, error) {
	u, old, err := r.repo.ReplaceProfileImages(ctx, userID, upd)
	if err == nil && u != nil {
		r.invalidateUser(context.Background(), userID)
	}
	return u, old, err
}

func (r *CachedUserRepository) UpdateProfile(ctx context.Context, userID int64, upd *ProfileUpdate) (*User, error) {
	u, err := r.repo.UpdateProfile(ctx, userID, upd)
	if err != nil {
		return u, err
	}
	if u != nil {
		r.invalidateUser(context.Background(), userID)
	}
	return u, nil
}

func (r *CachedUserRepository) SetTOTP(ctx context.Context, userID int64, secret string, enabled bool) error {
	if err := r.repo.SetTOTP(ctx, userID, secret, enabled); err != nil {
		return err
	}
	r.invalidateUser(context.Background(), userID)
	return nil
}

// ChangeEmail drops both cache entries that carry the address - user:<id> and
// user:name:<username>, which GetByUsername fills - on success and on a conflict (the row
// moved under us, so whatever is cached is stale either way). It drops them again two
// seconds later: a cache-aside GetByID that read the row before the write can re-populate
// user:<id> after the first invalidation (the race described on cachedUser), and the second
// pass shrinks that window from the cache TTL to a couple of seconds.
func (r *CachedUserRepository) ChangeEmail(ctx context.Context, userID int64, oldEmail, newEmail string, verified bool) error {
	err := r.repo.ChangeEmail(ctx, userID, oldEmail, newEmail, verified)
	if err != nil && !errors.Is(err, ErrEmailChangeConflict) {
		return err
	}
	invalidate := func(ctx context.Context) {
		username := ""
		if u, gerr := r.repo.GetByID(ctx, userID); gerr == nil && u != nil {
			username = u.Username
		}
		r.InvalidateUser(ctx, userID, username)
	}
	invalidate(context.Background())
	safego.Go("auth", func() {
		time.Sleep(2 * time.Second)
		invalidate(context.Background())
	})
	return err
}

func (r *CachedUserRepository) SetEmailVerified(ctx context.Context, userID int64, verified bool) error {
	if err := r.repo.SetEmailVerified(ctx, userID, verified); err != nil {
		return err
	}
	r.invalidateUser(context.Background(), userID)
	return nil
}

func (r *CachedUserRepository) SetPassword(ctx context.Context, userID int64, hash string) error {
	if err := r.repo.SetPassword(ctx, userID, hash); err != nil {
		return err
	}
	r.invalidateUser(context.Background(), userID)
	return nil
}

func (c *CachedUserRepository) SetBirthdayIndex(ctx context.Context, userID int64, month, day int, present bool) error {
	return c.repo.SetBirthdayIndex(ctx, userID, month, day, present)
}

func (c *CachedUserRepository) ListBirthdaysOn(ctx context.Context, month, day int) ([]int64, error) {
	return c.repo.ListBirthdaysOn(ctx, month, day)
}
