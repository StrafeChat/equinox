package rooms

import (
	"context"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/gofiber/fiber/v3"

	"github.com/StrafeChat/equinox/internal/config"
	"github.com/StrafeChat/equinox/internal/modules/auth"
	"github.com/StrafeChat/equinox/internal/redistest"
)

type typingRepo struct {
	Repository
	reads, participantReads int
}

func (r *typingRepo) GetByID(_ context.Context, id int64) (*Room, error) {
	r.reads++
	switch id {
	case 1:
		return &Room{ID: id, Type: TypeSpaceText, SpaceID: int64ptr(42)}, nil
	case 2:
		return &Room{ID: id, Type: TypePM}, nil
	default:
		return nil, nil
	}
}

func (r *typingRepo) GetParticipants(_ context.Context, id int64) ([]int64, error) {
	r.participantReads++
	return []int64{8, 9}, nil
}

func TestTypingThrottlesBeforeRoomReads(t *testing.T) {
	rdb, cache := redistest.New()
	defer rdb.Close()
	repo := &typingRepo{}
	h := NewHandler(NewService(repo, nil, rdb, &config.Config{}, nil, allowSpaceChecker{}))
	app := fiber.New()
	app.Post("/rooms/:id/typing", func(c fiber.Ctx) error {
		c.Locals(auth.LocalsKeyUser, &auth.User{ID: 7})
		return h.Typing(c)
	})
	check := func(id string, want int) {
		t.Helper()
		res, err := app.Test(httptest.NewRequest("POST", "/rooms/"+id+"/typing", nil))
		if err != nil {
			t.Fatal(err)
		}
		res.Body.Close()
		if res.StatusCode != want {
			t.Fatalf("room %s: HTTP %d, want %d", id, res.StatusCode, want)
		}
	}
	check("1", 204)
	check("1", 204)
	if repo.reads != 1 || repo.participantReads != 0 || cache.TTL("typing:7:1") != 5*time.Second {
		t.Fatalf("room reads %d, participant reads %d, throttle TTL %s", repo.reads, repo.participantReads, cache.TTL("typing:7:1"))
	}
	cache.DeleteString("typing:7:1")
	check("1", 204)
	check("2", 403)
	if repo.reads != 3 || repo.participantReads != 1 {
		t.Fatalf("room reads %d, participant reads %d", repo.reads, repo.participantReads)
	}
	events := cache.Published()
	if len(events) != 2 {
		t.Fatalf("got %d publications, want two allowed events", len(events))
	}
	for _, e := range events {
		if e.Type != "TYPING_START" || e.ScopeRoomID != "1" || e.ScopeSpaceID != "42" {
			t.Fatalf("unexpected publication: %+v", e)
		}
	}
}
