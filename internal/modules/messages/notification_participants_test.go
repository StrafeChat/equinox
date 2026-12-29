package messages

import (
	"context"
	"encoding/json"
	"net/http/httptest"
	"slices"
	"strings"
	"testing"

	"github.com/gofiber/fiber/v3"

	"github.com/StrafeChat/equinox/internal/id"
	"github.com/StrafeChat/equinox/internal/modules/auth"
	"github.com/StrafeChat/equinox/internal/modules/permissions"
	"github.com/StrafeChat/equinox/internal/modules/push"
	"github.com/StrafeChat/equinox/internal/modules/rooms"
	"github.com/StrafeChat/equinox/internal/redistest"
)

type countingAudience struct {
	*policyAuth
	scans int
}

func (a *countingAudience) ListSpaceMemberUserIDs(ctx context.Context, spaceID int64) ([]int64, error) {
	a.scans++
	return a.policyAuth.ListSpaceMemberUserIDs(ctx, spaceID)
}

func TestNotificationAudienceHTTP(t *testing.T) {
	w := fwdWorld(nil)
	a := &countingAudience{policyAuth: w.svc.spaceAuth.(*policyAuth)}
	w.svc.spaceAuth = a
	rdb, mem := redistest.New()
	defer rdb.Close()
	w.svc.redis = rdb
	app := fiber.New()
	app.Post("/rooms/:id/messages", func(c fiber.Ctx) error {
		c.Locals(auth.LocalsKeyUser, &auth.User{ID: alice})
		return NewHandler(w.svc).Create(c)
	})
	send := func() {
		t.Helper()
		resp, err := app.Test(httptest.NewRequest("POST", "/rooms/"+id.Format(mirrorRoom)+"/messages", strings.NewReader(`{"plaintext":"hello"}`)))
		if err != nil {
			t.Fatal(err)
		}
		defer resp.Body.Close()
		if resp.StatusCode != 201 {
			t.Fatalf("status %d", resp.StatusCode)
		}
	}
	send()
	if a.scans != 0 {
		t.Errorf("push disabled: %d scans", a.scans)
	}
	push.SetProducing(true)
	defer push.SetProducing(false)
	mem.AddToSet("push:users", id.Format(bob))
	send()
	if a.scans != 1 || len(mem.Stream("push:jobs")) != 1 {
		t.Fatalf("scans %d, jobs %v", a.scans, mem.Stream("push:jobs"))
	}
	w.send(t, WebhookSend{Content: "@everyone", MassMentions: true, Silent: true, Masquerade: Masquerade{Name: "CI"}})
	if a.scans != 1 {
		t.Errorf("silent webhook scanned members")
	}
}

type threadAudience struct {
	*fakeRooms
	hooks *countingHooks
	scans int
}

func (r *threadAudience) ListThreadMemberIDs(context.Context, int64) ([]int64, error) {
	r.scans++
	if r.hooks.created == 0 {
		return nil, nil
	}
	return []int64{bob}, nil
}

func TestThreadAudienceAfterMembershipChange(t *testing.T) {
	w := newWhWorld(nil)
	w.rooms.room.Type = rooms.TypeThread
	hooks := &countingHooks{}
	r := &threadAudience{fakeRooms: w.rooms, hooks: hooks}
	w.svc.rooms = r
	w.svc.threads = hooks
	w.send(t, WebhookSend{Content: "@everyone", MassMentions: true, Masquerade: Masquerade{Name: "CI"}})
	if r.scans != 1 || len(w.rooms.incremented) != 1 || w.rooms.incremented[0] != bob {
		t.Errorf("scans %d, notified %v", r.scans, w.rooms.incremented)
	}
}

func TestMirroredThreadAudience(t *testing.T) {
	push.SetProducing(true)
	defer push.SetProducing(false)
	w := newMirrorWorld()
	w.rooms.room.Type = rooms.TypeThread
	r := &threadAudience{fakeRooms: w.rooms, hooks: &countingHooks{created: 1}}
	w.svc.rooms = r
	rdb, mem := redistest.New()
	defer rdb.Close()
	w.svc.redis = rdb
	mem.AddToSet("push:users", id.Format(alice), id.Format(bob))
	w.auth.perms[carol] |= permissions.PermMentionEveryone
	m := &Message{ID: 901, RoomID: mirrorRoom, SenderID: carol, Plaintext: "@everyone", MentionEveryone: true}
	if err := w.svc.CreateFederated(t.Context(), mirrorRoom, []int64{alice, bob, carol}, m); err != nil {
		t.Fatal(err)
	}
	if r.scans != 1 || !slices.Equal(w.rooms.incremented, []int64{bob}) {
		t.Fatalf("scans %d, badges %v", r.scans, w.rooms.incremented)
	}
	jobs := mem.Stream("push:jobs")
	var job struct {
		Users []int64 `json:"u"`
	}
	if len(jobs) != 1 || json.Unmarshal([]byte(jobs[0]), &job) != nil || !slices.Equal(job.Users, []int64{bob}) {
		t.Fatalf("push jobs %v", jobs)
	}
}

func TestMirroredDeleteAudience(t *testing.T) {
	for _, tc := range []struct {
		name                      string
		counted, everyone, silent bool
		wantScans                 int
	}{
		{"history copy", false, true, false, 0},
		{"plain after edit", true, false, false, 0},
		{"silent webhook", true, true, true, 0},
		{"counted mass mention", true, true, false, 1},
	} {
		t.Run(tc.name, func(t *testing.T) {
			w := newMirrorWorld()
			a := &countingAudience{policyAuth: &policyAuth{fakeAuth: w.auth}}
			w.svc.spaceAuth = a
			rdb, _ := redistest.New()
			defer rdb.Close()
			w.svc.redis = rdb
			msg := &Message{ID: 902, RoomID: mirrorRoom, SenderID: carol, MentionEveryone: tc.everyone}
			if tc.silent {
				msg.WebhookID = &msg.SenderID
				msg.Flags = FlagSilent
			}
			w.repo.stored[msg.ID] = msg
			w.rooms.totals[alice], w.rooms.totals[bob] = 1, 1
			if tc.counted {
				w.svc.markMentionsCounted(t.Context(), msg.ID)
			}
			if err := w.svc.DeleteFederated(t.Context(), mirrorRoom, msg.ID); err != nil {
				t.Fatal(err)
			}
			if a.scans != tc.wantScans {
				t.Errorf("member scans %d, want %d", a.scans, tc.wantScans)
			}
			var want []int64
			if tc.wantScans == 1 {
				want = []int64{alice, bob}
			}
			if !slices.Equal(w.rooms.decremented, want) {
				t.Fatalf("badges %v", w.rooms.decremented)
			}
		})
	}
}
