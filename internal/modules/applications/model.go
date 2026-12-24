// Package applications is the developer platform: OAuth2 client applications, the bot
// account each may own, and the tokens both use. OAuth2 grant flows live in the sibling
// oauth package, which shares this package's repository.
package applications

import (
	"errors"
	"time"

	"github.com/StrafeChat/equinox/internal/modules/permissions"
)

const (
	MaxName        = 80
	MaxDescription = 400
	MaxRedirects   = 10
	MaxAppsPerUser = 25
)

var (
	ErrNotFound        = errors.New("application not found")
	ErrNotOwner        = errors.New("you do not own this application")
	ErrTooMany         = errors.New("you have reached the application limit")
	ErrInvalidName     = errors.New("name must be 1-80 characters")
	ErrInvalidIcon     = errors.New("icon must be an image uploaded to this instance")
	ErrInvalidRedirect = errors.New("a redirect uri must be an absolute http(s) url, at most 10 of them")
	ErrHasBot          = errors.New("this application already has a bot")
	ErrNoBot           = errors.New("this application has no bot")
	ErrInvalidField    = errors.New("invalid field")
	// Deleting an application deletes its bot account (Delete, botDeleter); these say why
	// that could not happen right now. Both are conflicts the developer can resolve.
	ErrBotOwnsSpace    = errors.New("this application's bot owns a space - transfer the space to someone else first")
	ErrBotBeingDeleted = errors.New("this application's bot is already being deleted - try again shortly")
)

// Application is an OAuth2 client owned by a user. Secret and bot token are never stored in
// the clear; only their sha-256 hashes are kept, and the raw values are returned once.
//
// A bot's user id is the application's id (its client_id), the way Discord does it: anyone
// who sees the bot in a member list can build its install link without a lookup.
type Application struct {
	ID           int64    `db:"id" json:"id,string"`
	OwnerID      int64    `db:"owner_id" json:"owner_id,string"`
	Name         string   `db:"name" json:"name"`
	Description  string   `db:"description" json:"description"`
	Icon         string   `db:"icon" json:"icon"`
	SecretHash   string   `db:"secret_hash" json:"-"`
	BotUserID    int64    `db:"bot_user_id" json:"bot_user_id,omitempty,string"`
	BotPublic    bool     `db:"bot_public" json:"bot_public"`
	RedirectURIs []string `db:"redirect_uris" json:"redirect_uris"`
	// InstallPermissions is what the bot asks for when someone adds it from inside the app
	// (the developer's default install link); the consent screen still lets them uncheck any.
	InstallPermissions int64     `db:"install_permissions" json:"install_permissions"`
	CreatedAt          time.Time `db:"created_at" json:"created_at"`
	UpdatedAt          time.Time `db:"updated_at" json:"updated_at"`
	// DisclosureJSON and AsksChangedAt: about.go.
	DisclosureJSON string     `db:"disclosure" json:"-"`
	AsksChangedAt  *time.Time `db:"asks_changed_at" json:"-"`
	// About is filled for whoever is shown the application; never stored.
	About *About `db:"-" json:"-"`
}

func (a *Application) HasBot() bool { return a.BotUserID != 0 }

// UpdateInput is a partial update; a nil field is left unchanged.
type UpdateInput struct {
	Name         *string   `json:"name"`
	Description  *string   `json:"description"`
	Icon         *string   `json:"icon"`
	RedirectURIs *[]string `json:"redirect_uris"`
	BotPublic    *bool     `json:"bot_public"`
	// Written as a decimal string (bits 31 and up); a JSON number is the legacy 31-bit form.
	InstallPermissions *permissions.Input `json:"install_permissions"`
	Disclosure         *Disclosure        `json:"disclosure"`
}
