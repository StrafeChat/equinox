package voice

import (
	"net/http/httptest"
	"slices"
	"strings"
	"testing"

	"github.com/gofiber/fiber/v3"

	"github.com/StrafeChat/equinox/internal/modules/auth"
	"github.com/StrafeChat/equinox/internal/modules/permissions"
	"github.com/StrafeChat/equinox/internal/modules/spaces"
)

func (w *world) patchVoice(t *testing.T, body string) int {
	t.Helper()
	app := fiber.New()
	app.Patch("/spaces/:id/members/:userId/voice", func(c fiber.Ctx) error {
		c.Locals(auth.LocalsKeyUser, w.users.byID[wAlice])
		return NewHandler(w.svc).Moderate(c)
	})
	resp, err := app.Test(httptest.NewRequest("PATCH", "/spaces/500/members/3/voice", strings.NewReader(body)))
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	return resp.StatusCode
}

func TestModerationValidatesWholePatch(t *testing.T) {
	for _, tc := range []struct {
		name, body string
		status     int
	}{
		{"no deafen", `{"mute":true,"deaf":true}`, 403},
		{"malformed move", `{"mute":true,"room_id":"invalid"}`, 400},
		{"not visible to member", `{"mute":true,"room_id":"12"}`, 400},
		{"cannot connect", `{"mute":true,"room_id":"11"}`, 400},
	} {
		t.Run(tc.name, func(t *testing.T) {
			w := newWorld(t)
			w.repo.roles[1].Permissions = permissions.PermMuteMembers | permissions.PermMoveMembers
			w.repo.overs[wStage] = []spaces.SpaceRoomRoleOverride{{SpaceID: wSpace, RoomID: wStage, RoleID: wEveryone, Deny: permissions.PermConnect}}
			w.put(w.state(wLounge, wCarol, "c1"))
			if status := w.patchVoice(t, tc.body); status != tc.status {
				t.Errorf("HTTP %d, want %d", status, tc.status)
			}
			if st, err := w.store.GetState(t.Context(), wLounge, wCarol); err != nil || st == nil || st.Mute || st.Deaf {
				t.Errorf("state %+v: %v", st, err)
			}
			if mute, deaf, err := w.store.ModFlags(t.Context(), wSpace, wCarol); err != nil || mute || deaf {
				t.Errorf("flags %t %t: %v", mute, deaf, err)
			}
			if len(w.events())+len(w.repo.audits)+len(w.fed.relays)+w.lk.requests != 0 {
				t.Errorf("rejected request produced %d events, audits %v, relays %v and %d LiveKit calls", len(w.events()), w.repo.audits, w.fed.relays, w.lk.requests)
			}
		})
	}
}

func TestModerationCombinedPatch(t *testing.T) {
	w := newWorld(t)
	w.repo.roles[1].Permissions = permissions.PermMuteMembers | permissions.PermDeafenMembers | permissions.PermMoveMembers
	w.put(w.state(wLounge, wCarol, "c1"))
	if status := w.patchVoice(t, `{"mute":true,"deaf":true,"room_id":"11"}`); status != 204 {
		t.Fatalf("HTTP %d", status)
	}
	st, err := w.store.GetState(t.Context(), wStage, wCarol)
	if err != nil || st == nil || !st.Mute || !st.Deaf {
		t.Fatalf("state %+v: %v", st, err)
	}
	if !slices.Equal(w.repo.audits, []string{spaces.AuditMemberVoiceMute, spaces.AuditMemberVoiceDeafen, spaces.AuditMemberVoiceMove}) {
		t.Errorf("audits %v", w.repo.audits)
	}
}

func TestMoveChecksCapacityBeforeMute(t *testing.T) {
	w := newWorld(t)
	w.repo.roles[1].Permissions = permissions.PermMuteMembers | permissions.PermMoveMembers
	w.rooms.byID[wStage].UserLimit = 1
	w.put(w.state(wStage, wOwner, "o1"))
	w.put(w.state(wLounge, wCarol, "c1"))
	if status := w.patchVoice(t, `{"mute":true,"room_id":"11"}`); status != 409 {
		t.Fatalf("HTTP %d", status)
	}
	if st, err := w.store.GetState(t.Context(), wLounge, wCarol); err != nil || st == nil || st.Mute || len(w.repo.audits) != 0 {
		t.Fatalf("state %+v audits %v: %v", st, w.repo.audits, err)
	}
}
