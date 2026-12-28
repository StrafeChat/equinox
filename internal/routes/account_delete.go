package routes

import (
	"context"
	"github.com/StrafeChat/equinox/internal/modules/sso"

	"github.com/StrafeChat/equinox/internal/logger"
	"github.com/StrafeChat/equinox/internal/modules/applications"
	"github.com/StrafeChat/equinox/internal/modules/auth"
	"github.com/StrafeChat/equinox/internal/modules/devices"
	"github.com/StrafeChat/equinox/internal/modules/discover"
	"github.com/StrafeChat/equinox/internal/modules/instance"
	"github.com/StrafeChat/equinox/internal/modules/messages"
	"github.com/StrafeChat/equinox/internal/modules/oauth"
	"github.com/StrafeChat/equinox/internal/modules/push"
	"github.com/StrafeChat/equinox/internal/modules/relationships"
	"github.com/StrafeChat/equinox/internal/modules/rooms"
	"github.com/StrafeChat/equinox/internal/modules/spaces"
	"github.com/StrafeChat/equinox/internal/modules/users"
)

// wireAccountDeletion gives an instance service the account-deletion pipeline
// (instance/account_delete.go). Every module is reached through services wired the way
// their own routes wire them, so a deletion's leaves, unfriends and revocations post the
// same system lines, end the same calls and relay to the same peers a person's own would.
func wireAccountDeletion(d Deps, svc *instance.Service, userRepo auth.UserRepository) {
	region := "default"
	if d.Config.Stargate.Region != "" {
		region = d.Config.Stargate.Region
	}
	roomRepo := rooms.NewRepository(d.Scylla, rooms.WithMessagePreviewRecovery(d.Config.Stargate.RoomPreviewRecovery))
	msgRepo := messages.NewRepository(d.Scylla)
	onSystemEvent := newSystemMessenger(d, roomRepo, msgRepo)

	spaceSvc := spaces.NewService(spaces.NewRepository(d.Scylla), roomRepo, userRepo, d.Redis, d.Config)
	spaceSvc.SetSystemMessenger(spaces.SystemMessenger(onSystemEvent))
	spaceSvc.SetWebhookHooks(newWebhookHooks(d, roomRepo, spaceSvc, userRepo))
	roomSvc := rooms.NewService(roomRepo, userRepo, d.Redis, d.Config, onSystemEvent, spaceSvc)
	if d.Federation != nil {
		spaceSvc.SetFederator(d.Federation)
		roomSvc.SetFederator(d.Federation)
	}
	ev := newVoiceEvictor(d, roomSvc, spaceSvc, userRepo, onSystemEvent)
	if ev != nil {
		spaceSvc.SetMemberRemovedHook(ev.OnSpaceMemberRemoved)
		spaceSvc.SetRoomRemovedHook(ev.OnSpaceRoomRemoved)
		roomSvc.SetParticipantRemovedHook(ev.OnRoomParticipantRemoved)
	}

	relSvc := relationships.NewService(relationships.NewRepository(d.Scylla), userRepo, d.Redis, d.Config)
	if d.Federation != nil {
		relSvc.SetFederator(d.Federation)
	}
	appRepo := applications.NewRepository(d.Scylla)
	apps := newApplicationsService(d, appRepo, userRepo)

	deps := instance.AccountDeletionDeps{
		Spaces:        spaceSvc,
		Rooms:         roomRepo,
		Groups:        roomSvc,
		Relationships: relSvc,
		Devices:       devices.NewService(devices.NewRepository(d.Scylla), d.Redis, d.Config),
		Scheduled:     newScheduledService(d, messages.NewService(messages.NewRepository(d.Scylla), roomRepo, userRepo, d.Redis, d.Config, spaceSvc)),
		OAuth:         oauth.NewService(oauth.NewRepository(d.Scylla), appRepo, userRepo),
		Push:          push.NewPurger(push.NewRepository(d.Scylla), d.Redis),
		Connections:   newConnectionsService(d, userRepo),
		// Published themes go with their author; the purge needs no administrator.
		Themes:     discover.NewService(discover.NewRepository(d.Scylla), spaceSvc, appRepo, userRepo, nil, d.Redis, d.Config),
		Apps:       apps,
		Partitions: instance.NewAccountPartitions(d.Scylla),
		Broadcast: func(ctx context.Context, u *auth.User) {
			users.BroadcastDeleted(ctx, d.Redis, roomRepo, region, u)
		},
		DeleteProfileImages: func(ctx context.Context, u *auth.User) { deleteProfileImages(ctx, d, u) },
	}
	if ev != nil {
		deps.Voice = ev
	}
	if d.Config.SSO.Enabled() {
		deps.SSO = sso.NewService(d.Config, sso.NewRepository(d.Scylla), nil, nil, nil, nil)
	}
	if d.Federation != nil {
		deps.Federation = d.Federation
	}
	svc.SetAccountDeletion(deps)
}

// newApplicationsService is an applications service as the developer routes build it, with
// the after-delete hook that takes a deleted application's Discover listing with it.
func newApplicationsService(d Deps, repo applications.Repository, userRepo auth.UserRepository) *applications.Service {
	svc := applications.NewService(repo, userRepo)
	if d.Redis != nil {
		svc.SetGateway(d.Redis, d.Config.Stargate.Region)
	}
	svc.SetAfterDelete(removeBotListing(d))
	return svc
}

// removeBotListing is the applications after-delete hook: a deleted application's Discover
// listing goes with it (the directory would otherwise drop it lazily on its next read).
func removeBotListing(d Deps) func(ctx context.Context, a *applications.Application) {
	discoverRepo := discover.NewRepository(d.Scylla)
	return func(ctx context.Context, a *applications.Application) {
		if err := discover.RemoveListing(ctx, discoverRepo, d.Redis, d.Config.Database.Redis.CachePrefix, discover.KindBot, a.ID); err != nil {
			logger.Err("applications", err, map[string]any{"stage": "discover_listing", "application_id": a.ID})
		}
	}
}

func deleteProfileImages(ctx context.Context, d Deps, u *auth.User) {
	if u != nil {
		users.ReleaseProfileImages(ctx, d.Config.Nebula, u.ID, auth.ProfileImages{Avatar: u.Avatar, Banner: u.Banner}, auth.ProfileImages{})
	}
}
