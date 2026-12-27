package commands

import (
	"context"
	"errors"
	"net/http"
	"testing"

	"github.com/StrafeChat/equinox/internal/modules/applications"
	"github.com/StrafeChat/equinox/internal/modules/auth"
)

type memApps struct {
	applications.Repository
	apps []applications.Application
}

func (m memApps) GetByID(_ context.Context, id int64) (*applications.Application, error) {
	for i := range m.apps {
		if m.apps[i].ID == id {
			return &m.apps[i], nil
		}
	}
	return nil, nil
}

func (m memApps) FindByBotUser(_ context.Context, bot int64) (*applications.Application, error) {
	for i := range m.apps {
		if m.apps[i].BotUserID == bot {
			return &m.apps[i], nil
		}
	}
	return nil, nil
}

type memCommands struct {
	Store
	rows map[int64][]Command
}

func (m memCommands) ListCommands(_ context.Context, app int64) ([]Command, error) {
	return append([]Command(nil), m.rows[app]...), nil
}

func (m memCommands) PutCommand(_ context.Context, c *Command) error {
	m.rows[c.ApplicationID] = append(m.rows[c.ApplicationID], *c)
	return nil
}

func (m memCommands) DeleteCommand(_ context.Context, app, command int64) error {
	var kept []Command
	for _, c := range m.rows[app] {
		if c.ID != command {
			kept = append(kept, c)
		}
	}
	m.rows[app] = kept
	return nil
}

// The oldest bots have a user id that is not their application's. Libraries know a bot only by its
// user id, so it must do in the path, and the commands must still land under the application.
func TestABotNamesItsApplicationByEitherID(t *testing.T) {
	ctx := context.Background()
	const oldApp, oldBot, newBot = int64(10), int64(11), int64(20)
	for name, c := range map[string]struct {
		bot, path, app int64 // app 0 is refused
	}{
		"new bot":                         {newBot, newBot, newBot},
		"old bot by its application's id": {oldBot, oldApp, oldApp},
		"old bot by its user id":          {oldBot, oldBot, oldApp},
		"old bot naming another":          {oldBot, newBot, 0},
		"new bot naming an old one's app": {newBot, oldApp, 0},
		"new bot naming an old one":       {newBot, oldBot, 0},
		"a bot without an application":    {30, 30, 0},
	} {
		t.Run(name, func(t *testing.T) {
			store := memCommands{rows: map[int64][]Command{}}
			apps := memApps{apps: []applications.Application{{ID: oldApp, BotUserID: oldBot}, {ID: newBot, BotUserID: newBot}}}
			s := &Service{store: store, apps: applications.NewService(apps, nil)}
			bot := &auth.User{ID: c.bot, Bot: true}
			ping, err := parse(t, `{"name":"ping","description":"d"}`)
			if err != nil {
				t.Fatal(err)
			}
			_, err = s.Declare(ctx, bot, c.path, []Input{*ping}, true)
			if c.app == 0 {
				var r *Error
				if !errors.As(err, &r) {
					t.Fatalf("got %v, want a refusal", err)
				}
				if status, _ := Refusal(err); status != http.StatusForbidden || len(store.rows) != 0 {
					t.Fatalf("status %d, stored %v", status, store.rows)
				}
				return
			}
			if err != nil {
				t.Fatal(err)
			}
			if len(store.rows) != 1 || len(store.rows[c.app]) != 1 {
				t.Fatalf("stored under %v, want %d", store.rows, c.app)
			}
			found, err := s.LocalCommands(ctx, c.bot)
			if err != nil || len(found) != 1 {
				t.Fatalf("people would find %v, %v", found, err)
			}
			if list, err := s.Commands(ctx, bot, c.path); err != nil || len(list) != 1 {
				t.Fatalf("the bot reads %v, %v", list, err)
			}
			if err := s.Remove(ctx, bot, c.path, found[0].ID); err != nil || len(store.rows[c.app]) != 0 {
				t.Fatalf("removing: %v, left %v", err, store.rows)
			}
		})
	}
}
