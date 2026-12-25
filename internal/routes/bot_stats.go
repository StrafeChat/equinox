package routes

import (
	"context"

	"github.com/StrafeChat/equinox/internal/modules/applications"
	"github.com/StrafeChat/equinox/internal/modules/auth"
	"github.com/StrafeChat/equinox/internal/modules/botstats"
	"github.com/StrafeChat/equinox/internal/modules/spaces"
)

// spaceOrigin is the instance a space lives on, "" for this one.
func spaceOrigin(d Deps) func(ctx context.Context, spaceID int64) string {
	return func(ctx context.Context, spaceID int64) string {
		if d.Federation == nil {
			return ""
		}
		if f := d.Federation.SpaceFederation(ctx, spaceID); f != nil {
			return f.OriginDomain
		}
		return ""
	}
}

type botStatsSpaces struct {
	spaces.Repository
	origin func(ctx context.Context, spaceID int64) string
}

func (b botStatsSpaces) Origin(ctx context.Context, spaceID int64) string {
	return b.origin(ctx, spaceID)
}

func newBotStats(d Deps, apps *applications.Service, users auth.UserRepository) *botstats.Handler {
	svc := botstats.NewService(botstats.NewStore(d.Scylla), apps, users, botStatsSpaces{spaces.NewRepository(d.Scylla), spaceOrigin(d)},
		d.Redis, d.Config.Database.Redis.CachePrefix)
	svc.Start(context.Background())
	return botstats.NewHandler(svc)
}
