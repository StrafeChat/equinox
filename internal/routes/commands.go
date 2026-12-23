package routes

import (
	"encoding/json"
	"strconv"
	"time"

	"github.com/gofiber/fiber/v3"
	"github.com/gofiber/fiber/v3/middleware/limiter"

	"github.com/StrafeChat/equinox/internal/modules/applications"
	"github.com/StrafeChat/equinox/internal/modules/auth"
	"github.com/StrafeChat/equinox/internal/modules/commands"
	"github.com/StrafeChat/equinox/internal/modules/messages"
	"github.com/StrafeChat/equinox/internal/modules/rooms"
	"github.com/StrafeChat/equinox/internal/modules/spaces"
)

// registerCommandDeclareRoutes mounts what declares an application's commands: the one thing
// under /applications a bot does itself, so it goes ahead of that group, which refuses bots.
func registerCommandDeclareRoutes(d Deps, requireAuth fiber.Handler, apps *applications.Service, users auth.UserRepository) {
	h := commands.NewHandler(commands.NewService(commands.NewStore(d.Scylla), apps, users, nil, nil, nil, d.Redis, "", ""))
	const base = "/applications/:id/commands"
	write := perUserLimiter(30, time.Minute)
	d.App.Get(base, requireAuth, perUserLimiter(60, time.Minute), h.List)
	d.App.Put(base, requireAuth, write, h.Put)
	d.App.Post(base, requireAuth, write, h.Post)
	d.App.Delete(base+"/:commandId", requireAuth, write, h.Delete)
}

// invokeLimiter is perUserLimiter for one kind of interaction: a person typing asks for
// completions far more often than anyone uses a command.
func invokeLimiter(kind, most int) fiber.Handler {
	return limiter.New(limiter.Config{
		Max: most, Expiration: 10 * time.Second, Storage: nextLimiterStorage(), LimitReached: rateLimited,
		KeyGenerator: func(c fiber.Ctx) string { return "u:" + strconv.FormatInt(auth.GetUser(c).ID, 10) },
		Next: func(c fiber.Ctx) bool {
			var body struct {
				Type int `json:"type"`
			}
			_ = json.Unmarshal(c.Body(), &body)
			return (body.Type == commands.KindAutocomplete) != (kind == commands.KindAutocomplete)
		},
	})
}

// registerCommandRoutes mounts using commands, answering them, and a space's settings for them.
// msgSvc is the messages service of the messages routes: a bot's answer in a room is a message
// like any other.
func registerCommandRoutes(d Deps, requireAuth fiber.Handler, msgSvc *messages.Service, roomRepo rooms.Repository, spaceSvc *spaces.Service, userRepo auth.UserRepository) {
	apps := applications.NewService(applications.NewRepository(d.Scylla), userRepo)
	svc := commands.NewService(commands.NewStore(d.Scylla), apps, userRepo, roomRepo, msgSvc, spaceSvc, d.Redis, d.Config.Database.Redis.CachePrefix, d.Config.Stargate.Region)
	if d.Federation != nil {
		svc.SetFederator(d.Federation)
		d.Federation.SetCommands(svc)
	}
	h := commands.NewHandler(svc)
	d.App.Get("/rooms/:id/commands", requireAuth, perUserLimiter(60, time.Minute), h.Usable)
	d.App.Post("/rooms/:id/interactions", requireAuth, invokeLimiter(commands.KindCommand, 10), invokeLimiter(commands.KindAutocomplete, 40), h.Invoke)

	const one = "/interactions/:id"
	answers := perUserLimiter(100, 10*time.Second)
	d.App.Post(one+"/callback", requireAuth, answers, h.Callback)
	d.App.Post(one+"/messages", requireAuth, answers, h.FollowUp)
	d.App.Patch(one+"/messages/@original", requireAuth, answers, h.EditOriginal)
	d.App.Delete(one+"/messages/@original", requireAuth, answers, h.DeleteOriginal)

	const settings = "/spaces/:id/bots/:botId/commands"
	d.App.Get(settings, requireAuth, perUserLimiter(60, time.Minute), h.Settings)
	d.App.Put(settings, requireAuth, perUserLimiter(30, time.Minute), h.PutSettings)
}
