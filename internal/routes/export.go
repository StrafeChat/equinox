package routes

import (
	"context"
	"io"
	"strings"
	"time"

	"github.com/gofiber/fiber/v3"

	"github.com/StrafeChat/equinox/internal/modules/applications"
	"github.com/StrafeChat/equinox/internal/modules/auth"
	"github.com/StrafeChat/equinox/internal/modules/connections"
	"github.com/StrafeChat/equinox/internal/modules/discover"
	"github.com/StrafeChat/equinox/internal/modules/export"
	"github.com/StrafeChat/equinox/internal/modules/games"
	"github.com/StrafeChat/equinox/internal/modules/instance"
	"github.com/StrafeChat/equinox/internal/modules/messages"
	"github.com/StrafeChat/equinox/internal/modules/oauth"
	"github.com/StrafeChat/equinox/internal/modules/push"
	"github.com/StrafeChat/equinox/internal/modules/relationships"
	"github.com/StrafeChat/equinox/internal/modules/rooms"
	"github.com/StrafeChat/equinox/internal/modules/saved"
	"github.com/StrafeChat/equinox/internal/modules/scheduled"
	"github.com/StrafeChat/equinox/internal/modules/spacelayout"
	"github.com/StrafeChat/equinox/internal/modules/spaces"
	"github.com/StrafeChat/equinox/internal/modules/sso"
	"github.com/StrafeChat/equinox/internal/nebula"
)

// registerExportRoutes mounts a person's export of their own account (internal/modules/export).
// It reads the account uncached: this is the one place that should show what is really stored.
func registerExportRoutes(d Deps, requireAuth fiber.Handler, stepUp instance.StepUpFunc, notify func(ctx context.Context, userID int64, text string) error) {
	userRepo := auth.NewUserRepository(d.Scylla)
	roomRepo := rooms.NewRepository(d.Scylla)
	spaceRepo := spaces.NewRepository(d.Scylla)
	appRepo := applications.NewRepository(d.Scylla)
	neb := d.Config.Nebula
	key := func(url string) string {
		return ownObjectKey([]string{nebula.PublicBase(neb.BaseURL, neb.PublicURL), strings.TrimRight(strings.TrimSpace(neb.BaseURL), "/")}, url)
	}
	src := export.Sources{
		Users:           userRepo,
		Sessions:        auth.NewSessionRepository(d.Scylla),
		Passkeys:        auth.NewTwoFactorRepository(d.Scylla),
		Relationships:   relationships.NewRepository(d.Scylla),
		Rooms:           roomRepo,
		Spaces:          spaces.NewService(spaceRepo, roomRepo, userRepo, d.Redis, d.Config),
		SpaceRows:       spaceRepo,
		Messages:        messages.NewAuthoredReader(d.Scylla),
		Connections:     connections.NewRepository(d.Scylla),
		Applications:    appRepo,
		ApplicationRows: appRepo,
		Grants:          oauth.NewRepository(d.Scylla),
		Push:            push.NewRepository(d.Scylla),
		SSO:             sso.NewRepository(d.Scylla),
		Themes:          discover.NewRepository(d.Scylla),
		Saved:           saved.NewStore(d.Scylla),
		Scheduled:       scheduled.NewStore(d.Scylla),
		Games:           games.NewStore(d.Scylla),
		SpaceLayout: func(ctx context.Context, userID int64) (any, error) {
			return spacelayout.Load(ctx, d.Scylla, userID)
		},
		Holds: func(url string) bool { return key(url) != "" },
		Open: func(ctx context.Context, url string) (io.ReadCloser, error) {
			return nebula.Get(ctx, neb.BaseURL, key(url))
		},
	}
	name := d.Config.Federation.Domain
	if name == "" {
		name = d.Config.Mail.InstanceName
	}
	h := export.NewHandler(export.NewService(src, export.NewTickets(d.Redis, d.Config.Database.Redis.CachePrefix), export.StepUpFunc(stepUp), notify), name)
	d.App.Post("/users/@me/export", requireAuth, perUserLimiter(10, time.Hour), h.Create)
	d.App.Get("/users/@me/export/rooms", requireAuth, perUserLimiter(10, time.Minute), h.ListRooms)
	d.App.Get("/users/@me/export/encrypted", requireAuth, perUserLimiter(120, time.Minute), h.ListEncrypted)
	// No session here: the one-time ticket in the address is the authorization.
	d.App.Get("/exports/:ticket", securityLimiter("export_download", 20, time.Minute, clientKey), h.Download)
}

// ownObjectKey is the object key of url when it is in this instance's own store, else "". Only
// a plain key: no dot segments, no escapes or query the store could decode into another path.
func ownObjectKey(bases []string, url string) string {
	for _, base := range bases {
		if rest, ok := strings.CutPrefix(url, base+"/v1/"); base != "" && ok && rest != "" && !strings.Contains(rest, "..") && !strings.ContainsAny(rest, "%\\?#") {
			return rest
		}
	}
	return ""
}
