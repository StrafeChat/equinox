package applications

import (
	"context"
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"net/url"
	"regexp"
	"strconv"
	"strings"
	"time"

	"github.com/StrafeChat/equinox/internal/id"
	"github.com/StrafeChat/equinox/internal/modules/auth"
	"github.com/StrafeChat/equinox/internal/modules/permissions"
	"github.com/StrafeChat/equinox/internal/stargate"
	"github.com/redis/go-redis/v9"
)

// usernameRe mirrors auth's username grammar; a bot's username is derived from the app name.
var usernameRe = regexp.MustCompile(`^[A-Za-z0-9_.\-]{2,32}$`)

type Service struct {
	repo  Repository
	users auth.UserRepository
	// redis is optional; when set, a bot token reset tells the gateway to drop the bot's
	// live sockets (the same SESSION_REVOKED path an account ban uses).
	redis  *redis.Client
	region string
	// bans is the instance module's ban lookup. A bot token belongs to an account like a
	// session does, so an instance ban has to stop it too - and the person who owns the
	// application does not get to keep acting through their bots once banned.
	bans auth.BanChecker
	// iconOK accepts an application icon URL. Everyone who sees the consent page or the
	// bot's profile loads it, so - as with a person's avatar - it must be an upload on this
	// instance, never an arbitrary address that would report each viewer to its owner.
	iconOK func(url string) bool
	// botDeleter purges an application's bot account when the application is deleted;
	// afterDelete removes what else hangs off a deleted application. Both optional.
	botDeleter  BotAccountDeleter
	afterDelete func(ctx context.Context, a *Application)
}

// SetIconCheck installs the icon URL rule (see iconOK).
func (s *Service) SetIconCheck(f func(url string) bool) { s.iconOK = f }

func NewService(repo Repository, users auth.UserRepository) *Service {
	return &Service{repo: repo, users: users}
}

// SetBanChecker makes instance bans apply to bot tokens (see ResolveBotToken).
func (s *Service) SetBanChecker(b auth.BanChecker) { s.bans = b }

// credentialBanned reports whether a bot token must be refused: the bot account is banned,
// or the account owning its application is.
func (s *Service) credentialBanned(ctx context.Context, botUserID, appID int64) (bool, error) {
	if s.bans == nil {
		return false, nil
	}
	if banned, _, err := s.bans.BanReason(ctx, botUserID); err != nil || banned {
		return banned, err
	}
	app, err := s.repo.GetByID(ctx, appID)
	if err != nil || app == nil || app.OwnerID == 0 {
		return false, err
	}
	banned, _, err := s.bans.BanReason(ctx, app.OwnerID)
	return banned, err
}

// SetGateway wires the Redis client the gateway listens on, so a reset bot token also
// disconnects the bot; region is the STARGATE_REGION the events are tagged with.
func (s *Service) SetGateway(r *redis.Client, region string) {
	s.redis = r
	s.region = region
	if s.region == "" {
		s.region = "default"
	}
}

// Secrets is the raw material returned once at creation and never stored: the client secret
// and, when a bot exists, its token.
type Secrets struct {
	ClientSecret string `json:"client_secret,omitempty"`
	BotToken     string `json:"bot_token,omitempty"`
}

func (s *Service) assertOwner(ctx context.Context, actorID, appID int64) (*Application, error) {
	a, err := s.repo.GetByID(ctx, appID)
	if err != nil {
		return nil, err
	}
	if a == nil {
		return nil, ErrNotFound
	}
	if a.OwnerID != actorID {
		return nil, ErrNotOwner
	}
	return a, nil
}

func (s *Service) Create(ctx context.Context, ownerID int64, name string) (*Application, string, error) {
	name = strings.TrimSpace(name)
	if name == "" || len([]rune(name)) > MaxName {
		return nil, "", ErrInvalidName
	}
	existing, err := s.repo.ListByOwner(ctx, ownerID)
	if err != nil {
		return nil, "", err
	}
	if len(existing) >= MaxAppsPerUser {
		return nil, "", ErrTooMany
	}
	secret, secretHash := newToken()
	now := time.Now().UTC()
	a := &Application{
		ID:           id.Next(),
		OwnerID:      ownerID,
		Name:         name,
		SecretHash:   secretHash,
		BotPublic:    true,
		RedirectURIs: []string{},
		CreatedAt:    now,
		UpdatedAt:    now,
	}
	if err := s.repo.Create(ctx, a); err != nil {
		return nil, "", err
	}
	return a, secret, nil
}

func (s *Service) List(ctx context.Context, ownerID int64) ([]Application, error) {
	return s.repo.ListByOwner(ctx, ownerID)
}

func (s *Service) Get(ctx context.Context, actorID, appID int64) (*Application, error) {
	return s.assertOwner(ctx, actorID, appID)
}

// GetPublic returns an application by id with no ownership check, for the surfaces that
// show an app to people other than its owner (the consent screen, a bot's profile). The
// caller must only expose public fields.
func (s *Service) GetPublic(ctx context.Context, appID int64) (*Application, error) {
	a, err := s.repo.GetByID(ctx, appID)
	if err != nil {
		return nil, err
	}
	if a == nil {
		return nil, ErrNotFound
	}
	return a, nil
}

// BotUser loads the application's bot account, or nil when it has none.
func (s *Service) BotUser(ctx context.Context, a *Application) (*auth.User, error) {
	if a == nil || !a.HasBot() {
		return nil, nil
	}
	return s.users.GetByID(ctx, a.BotUserID)
}

func (s *Service) Update(ctx context.Context, actorID, appID int64, in UpdateInput) (*Application, error) {
	a, err := s.assertOwner(ctx, actorID, appID)
	if err != nil {
		return nil, err
	}
	if in.Name != nil {
		n := strings.TrimSpace(*in.Name)
		if n == "" || len([]rune(n)) > MaxName {
			return nil, ErrInvalidName
		}
		a.Name = n
	}
	if in.Description != nil {
		if len([]rune(*in.Description)) > MaxDescription {
			return nil, ErrInvalidField
		}
		a.Description = strings.TrimSpace(*in.Description)
	}
	if in.Icon != nil {
		if *in.Icon != "" && s.iconOK != nil && !s.iconOK(*in.Icon) {
			return nil, ErrInvalidIcon
		}
		a.Icon = *in.Icon
	}
	if in.RedirectURIs != nil {
		clean, err := cleanRedirects(*in.RedirectURIs)
		if err != nil {
			return nil, err
		}
		a.RedirectURIs = clean
	}
	if in.BotPublic != nil {
		a.BotPublic = *in.BotPublic
	}
	asked, said := a.InstallPermissions, a.DisclosureJSON
	if in.InstallPermissions != nil {
		v := in.InstallPermissions.Resolve(a.InstallPermissions)
		if err := permissions.CheckKnown(v); err != nil {
			return nil, err
		}
		a.InstallPermissions = v & permissions.AllSpace
	}
	if in.Disclosure != nil {
		if err := in.Disclosure.Clean(); err != nil {
			return nil, err
		}
		raw, err := json.Marshal(in.Disclosure)
		if err != nil {
			return nil, err
		}
		a.DisclosureJSON = string(raw)
	}
	a.UpdatedAt = time.Now().UTC()
	if a.InstallPermissions != asked || a.DisclosureJSON != said {
		at := a.UpdatedAt
		a.AsksChangedAt = &at
	}
	if err := s.repo.Update(ctx, a); err != nil {
		return nil, err
	}
	return a, nil
}

// Describe fills in what people are shown about an application's bot (About).
func (s *Service) Describe(ctx context.Context, a *Application, bot *auth.User) {
	if a.HasBot() {
		a.About = AboutOf(ctx, s.users, a, bot)
	}
}

// Delete is the developer deleting their own application. Its bot account goes with it,
// through the same pipeline an instance administrator's deletion uses (botDeleter, wired to
// the instance module): its token and sessions are cut, it leaves every space it was
// installed in (its managed roles with it), and its users row and username claim are
// removed - so the bot's name is free again, as on Discord. The application row goes last,
// so a failed bot purge leaves the application in place to delete again.
func (s *Service) Delete(ctx context.Context, actorID, appID int64) error {
	a, err := s.assertOwner(ctx, actorID, appID)
	if err != nil {
		return err
	}
	if a.HasBot() && s.botDeleter != nil {
		if err := s.botDeleter(ctx, actorID, a.BotUserID); err != nil {
			return err
		}
	}
	return s.deleteApplication(ctx, a)
}

// BotAccountDeleter deletes a bot account (the instance module's account-deletion pipeline,
// kind bot). actorID is who asked: the application's owner here.
type BotAccountDeleter func(ctx context.Context, actorID, botUserID int64) error

// SetBotAccountDeleter wires the bot purge Delete runs. Unset (tests, a process without the
// instance module) Delete leaves the bot row as before and only drops its token.
func (s *Service) SetBotAccountDeleter(f BotAccountDeleter) { s.botDeleter = f }

// SetAfterDelete wires what else goes with a deleted application (its Discover listing).
func (s *Service) SetAfterDelete(f func(ctx context.Context, a *Application)) { s.afterDelete = f }

// deleteApplication removes the application row, its owner index and its bot token, then
// disconnects a bot still connected with that token and runs the after-delete hook.
func (s *Service) deleteApplication(ctx context.Context, a *Application) error {
	if err := s.repo.Delete(ctx, a.ID, a.OwnerID); err != nil {
		return err
	}
	if a.HasBot() {
		s.disconnectBot(ctx, a.BotUserID)
	}
	if s.afterDelete != nil {
		s.afterDelete(ctx, a)
	}
	return nil
}

// AdminDelete deletes an application without the owner check - the instance's account
// deletion, after it has deleted the application's bot account. Missing is not an error.
func (s *Service) AdminDelete(ctx context.Context, appID int64) error {
	a, err := s.repo.GetByID(ctx, appID)
	if err != nil || a == nil {
		return err
	}
	return s.deleteApplication(ctx, a)
}

// ListByOwner is every application an account owns (the deletion preview's blockers).
func (s *Service) ListByOwner(ctx context.Context, ownerID int64) ([]Application, error) {
	return s.repo.ListByOwner(ctx, ownerID)
}

// AppForBot is the application a bot account belongs to, nil for an orphan (its application
// already deleted). Every bot made since 2026-09-29 has its application's id as its user id;
// the two legacy bots that do not are found by a scan.
func (s *Service) AppForBot(ctx context.Context, botUserID int64) (*Application, error) {
	a, err := s.repo.GetByID(ctx, botUserID)
	if err != nil {
		return nil, err
	}
	if a != nil && a.BotUserID == botUserID {
		return a, nil
	}
	return s.repo.FindByBotUser(ctx, botUserID)
}

// RevokeBotToken drops a bot's live token so it cannot authenticate any more.
func (s *Service) RevokeBotToken(ctx context.Context, appID int64) error {
	return s.repo.DeleteBotToken(ctx, appID)
}

func (s *Service) ResetSecret(ctx context.Context, actorID, appID int64) (string, error) {
	a, err := s.assertOwner(ctx, actorID, appID)
	if err != nil {
		return "", err
	}
	secret, secretHash := newToken()
	a.SecretHash = secretHash
	a.UpdatedAt = time.Now().UTC()
	if err := s.repo.Update(ctx, a); err != nil {
		return "", err
	}
	return secret, nil
}

// AddBot creates the application's bot account (a real user with bot = true) and its first
// token. One bot per application. The bot's user id is the application's id, so the id a
// bot shows up with everywhere is also the client_id its install link needs.
func (s *Service) AddBot(ctx context.Context, actorID, appID int64) (*auth.User, string, error) {
	a, err := s.assertOwner(ctx, actorID, appID)
	if err != nil {
		return nil, "", err
	}
	if a.HasBot() {
		return nil, "", ErrHasBot
	}
	botUsername, err := s.pickBotUsername(ctx, sanitizeUsername(a.Name))
	if err != nil {
		return nil, "", err
	}
	now := time.Now().UTC()
	botID := a.ID
	bot := &auth.User{
		ID: botID,
		// A synthetic, unique, non-login email: the account create path claims an
		// email-lookup row, and every bot sharing "" would collide on the first one. A bot
		// never signs in with it (it has no password), and it is not exposed.
		Email:       fmt.Sprintf("bot+%d@bots.invalid", botID),
		Username:    botUsername,
		DisplayName: a.Name,
		Avatar:      a.Icon,
		Bot:         true,
		Locale:      "en-US",
		Presence:    auth.UserPresence{Online: false, Status: "online"},
		CreatedAt:   now,
		UpdatedAt:   now,
	}
	if err := s.users.Create(ctx, bot); err != nil {
		return nil, "", err
	}
	if err := s.repo.AttachBot(ctx, a.ID, bot.ID, now); err != nil {
		return nil, "", err
	}
	token, tokenHash := newToken()
	if err := s.repo.SetBotToken(ctx, a.ID, bot.ID, tokenHash); err != nil {
		return nil, "", err
	}
	return bot, token, nil
}

func (s *Service) ResetBotToken(ctx context.Context, actorID, appID int64) (string, error) {
	a, err := s.assertOwner(ctx, actorID, appID)
	if err != nil {
		return "", err
	}
	if !a.HasBot() {
		return "", ErrNoBot
	}
	token, tokenHash := newToken()
	if err := s.repo.SetBotToken(ctx, a.ID, a.BotUserID, tokenHash); err != nil {
		return "", err
	}
	// The old token is dead; a bot still connected with it must not keep its socket.
	s.disconnectBot(ctx, a.BotUserID)
	return token, nil
}

// disconnectBot asks the gateway to close the bot's sockets, best-effort.
func (s *Service) disconnectBot(ctx context.Context, botUserID int64) {
	if s.redis == nil {
		return
	}
	stargate.PublishToUser(ctx, s.redis, botUserID, "SESSION_REVOKED", map[string]interface{}{
		"reason": "bot token reset",
	}, s.region)
}

// ResolveBotToken is what the auth middleware calls for `Authorization: Bot <token>`: it
// returns the bot user for a valid token, or nil.
func (s *Service) ResolveBotToken(ctx context.Context, rawToken string) (*auth.User, error) {
	h := hashToken(rawToken)
	if h == "" {
		return nil, nil
	}
	botUserID, appID, err := s.repo.ResolveBotToken(ctx, h)
	if err != nil || botUserID == 0 {
		return nil, err
	}
	if banned, err := s.credentialBanned(ctx, botUserID, appID); err != nil || banned {
		return nil, err
	}
	return s.users.GetByID(ctx, botUserID)
}

// pickBotUsername returns base if nobody holds it, else the first free "base2", "base3", …
// (usernames are unique and case-insensitive, and a bot is a user). Kept within 32 characters.
func (s *Service) pickBotUsername(ctx context.Context, base string) (string, error) {
	for i := 1; i <= 1000; i++ {
		cand := base
		if i > 1 {
			suffix := strconv.Itoa(i)
			if n := 32 - len(suffix); len(cand) > n {
				cand = cand[:n]
			}
			cand += suffix
		}
		taken, err := s.users.UsernameTaken(ctx, cand)
		if err != nil {
			return "", err
		}
		if !taken {
			return cand, nil
		}
	}
	return "", ErrInvalidField
}

// ---- helpers ----

// newToken returns a random token (hex) and its sha-256 hash (hex). Only the hash is stored.
func newToken() (raw, hash string) {
	b := make([]byte, 32)
	_, _ = rand.Read(b)
	raw = hex.EncodeToString(b)
	return raw, hashToken(raw)
}

func hashToken(raw string) string {
	b, err := hex.DecodeString(raw)
	if err != nil || len(b) == 0 {
		return ""
	}
	sum := sha256.Sum256(b)
	return hex.EncodeToString(sum[:])
}

func sanitizeUsername(name string) string {
	var b strings.Builder
	for _, r := range name {
		if (r >= 'A' && r <= 'Z') || (r >= 'a' && r <= 'z') || (r >= '0' && r <= '9') || r == '_' || r == '.' || r == '-' {
			b.WriteRune(r)
		} else if r == ' ' {
			b.WriteByte('_')
		}
	}
	u := b.String()
	if len(u) < 2 {
		u = "bot"
	}
	if len(u) > 32 {
		u = u[:32]
	}
	if !usernameRe.MatchString(u) {
		u = "bot"
	}
	return u
}

func cleanRedirects(uris []string) ([]string, error) {
	if len(uris) > MaxRedirects {
		return nil, ErrInvalidRedirect
	}
	out := make([]string, 0, len(uris))
	seen := map[string]struct{}{}
	for _, raw := range uris {
		raw = strings.TrimSpace(raw)
		if raw == "" {
			continue
		}
		u, err := url.Parse(raw)
		if err != nil || (u.Scheme != "http" && u.Scheme != "https") || u.Host == "" {
			return nil, ErrInvalidRedirect
		}
		if _, ok := seen[raw]; ok {
			continue
		}
		seen[raw] = struct{}{}
		out = append(out, raw)
	}
	return out, nil
}
