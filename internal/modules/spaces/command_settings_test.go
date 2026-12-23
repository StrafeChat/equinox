package spaces

import (
	"context"
	"encoding/json"
	"errors"
	"slices"
	"testing"

	"github.com/StrafeChat/equinox/internal/id"
)

type memCommandSettings map[int64]string // bot -> settings, for the one space of the fixture

func (m memCommandSettings) GetCommandSettings(_ context.Context, _, botID int64) (*CommandSettings, error) {
	return decodeCommandSettings(botID, m[botID])
}

func (m memCommandSettings) ListCommandSettings(context.Context, int64) (out []CommandSettings, _ error) {
	for botID, raw := range m {
		set, _ := decodeCommandSettings(botID, raw)
		out = append(out, *set)
	}
	return out, nil
}

func (m memCommandSettings) PutCommandSettings(_ context.Context, _ int64, set *CommandSettings) error {
	if set.empty() {
		delete(m, set.BotID)
		return nil
	}
	raw, err := json.Marshal(set)
	m[set.BotID] = string(raw)
	return err
}

func (m memCommandSettings) DeleteSpaceCommandSettings(context.Context, int64) error {
	clear(m)
	return nil
}

func TestCommandSettingsKeepRoomsTheActorCannotSee(t *testing.T) {
	w := newEventWorld(t)
	kept := memCommandSettings{}
	w.svc.commands = kept
	ctx := context.Background()
	const bot = rfPlainID
	open, hidden := RoomTag(id.Format(evOpen)), RoomTag(id.Format(evHidden))

	save := func(actor int64, rule CommandRule) CommandRule {
		t.Helper()
		if err := w.svc.SaveCommandSettings(ctx, actor, rfSpace, &CommandSettings{BotID: bot, Commands: map[string]CommandRule{"9": rule}}); err != nil {
			t.Fatal(err)
		}
		set, _ := kept.GetCommandSettings(ctx, rfSpace, bot)
		return set.Commands["9"]
	}
	got := save(rfOwnerID, CommandRule{RoomMode: CommandRoomsExcept, Rooms: []string{hidden, open, "elsewhere"}, Roles: []string{id.Format(rfMod), id.Format(rfMod), "777", "x"}})
	if !slices.Contains(got.Rooms, hidden) || len(got.Rooms) != 2 || !slices.Equal(got.Roles, []string{id.Format(rfMod)}) {
		t.Fatalf("saved %+v", got)
	}
	// Someone who cannot see the council takes the open room off: the council stays.
	if got = save(rfMemberID, CommandRule{RoomMode: CommandRoomsExcept}); !slices.Equal(got.Rooms, []string{hidden}) {
		t.Errorf("saved %+v", got)
	}
	// Nor can they add it.
	save(rfOwnerID, CommandRule{Disabled: true})
	if got = save(rfMemberID, CommandRule{RoomMode: CommandRoomsOnly, Rooms: []string{hidden, open}}); !slices.Equal(got.Rooms, []string{open}) {
		t.Errorf("saved %+v", got)
	}
	if save(rfOwnerID, CommandRule{}); len(kept) != 0 {
		t.Errorf("settings that limit nothing are stored: %v", kept)
	}
	if err := w.svc.SaveCommandSettings(ctx, rfOwnerID, rfSpace, &CommandSettings{BotID: 99999}); !errors.Is(err, ErrNotMember) {
		t.Errorf("a bot that is not here: %v", err)
	}
	if err := w.svc.SaveCommandSettings(ctx, rfOwnerID, rfSpace, &CommandSettings{BotID: bot, All: CommandRule{RoomMode: "some"}}); !errors.Is(err, ErrInvalidCommandRule) {
		t.Errorf("an unknown room mode: %v", err)
	}
}

func TestOnlyManagersSetCommands(t *testing.T) {
	w := newEventWorld(t)
	for uid, want := range map[int64]error{rfOwnerID: nil, rfAdminID: nil, rfModID: ErrMissingPerm, rfPlainID: ErrMissingPerm} {
		if _, err := w.svc.CanManageCommands(context.Background(), uid, rfSpace); !errors.Is(err, want) {
			t.Errorf("%d: %v", uid, err)
		}
	}
}
