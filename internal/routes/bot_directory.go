package routes

import (
	"context"
	"errors"

	"github.com/StrafeChat/equinox/internal/modules/applications"
	"github.com/StrafeChat/equinox/internal/modules/auth"
	"github.com/StrafeChat/equinox/internal/modules/spaces"
)

// botDirectory is spaces.BotDirectory: what a bot asks for, from its application here or from
// the instance it lives on.
type botDirectory struct {
	d     Deps
	apps  *applications.Service
	users auth.UserRepository
}

func newBotDirectory(d Deps, users auth.UserRepository) spaces.BotDirectory {
	return botDirectory{d: d, apps: applications.NewService(applications.NewRepository(d.Scylla), users), users: users}
}

func (b botDirectory) BotAsks(ctx context.Context, bot *auth.User) (*spaces.BotAsks, error) {
	if bot.IsRemote() {
		if b.d.Federation == nil {
			return nil, errors.New("federation is off")
		}
		return b.d.Federation.BotAsks(ctx, bot)
	}
	app, err := b.apps.AppForBot(ctx, bot.ID)
	if err != nil {
		return nil, err
	}
	if app == nil {
		return nil, errors.New("this bot has no application")
	}
	return &spaces.BotAsks{Permissions: app.InstallPermissions, About: applications.AboutOf(ctx, b.users, app, bot)}, nil
}
