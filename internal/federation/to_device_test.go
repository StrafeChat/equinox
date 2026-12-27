package federation

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/StrafeChat/equinox/internal/config"
	"github.com/StrafeChat/equinox/internal/modules/auth"
	"github.com/StrafeChat/equinox/internal/redistest"
)

type tdUsers struct{ auth.UserRepository }

func (tdUsers) GetByID(_ context.Context, id int64) (*auth.User, error) {
	return &auth.User{ID: id, Username: "alice"}, nil
}

type tdFullStore struct{ *fakeOutboxRepo }

func (tdFullStore) PutOutbox(context.Context, *OutboxEntry, time.Duration) error {
	return errors.New("database down")
}

func tdSend(s *Service) error {
	return s.SendToDeviceRemote(context.Background(), "b.example", 1, 2, "m.room.encrypted",
		map[string]map[string]json.RawMessage{"@3:b.example": {"30": json.RawMessage(`{"ciphertext":"x"}`)}})
}

func tdService(repo Repository, rec *recorder) *Service {
	s := newOutboxService(repo, rec)
	s.users = tdUsers{}
	s.fcfg = config.FederationConfig{Enabled: true, Domain: "a.example"}
	return s
}

func tdQueued(t *testing.T, repo *fakeOutboxRepo) []OutboxEntry {
	t.Helper()
	list, err := repo.ListOutbox(context.Background(), "b.example", 10)
	if err != nil {
		t.Fatal(err)
	}
	return list
}

var tdDown = fmt.Errorf("%w: connection refused", ErrRemoteUnavailable)

// A room key is sent once and then counted as shared, so an instance that is down when it is
// sent must get it later, and before the message it opens.
func TestAKeyForAnUnreachablePeerIsQueued(t *testing.T) {
	repo := newFakeOutboxRepo()
	rec := &recorder{failures: map[string]error{"/to_device": tdDown}}
	s := tdService(repo, rec)
	if err := tdSend(s); err != nil {
		t.Fatal(err)
	}
	queued := tdQueued(t, repo)
	if len(queued) != 1 || queued[0].Path != "/to_device" {
		t.Fatalf("queued %+v", queued)
	}
	var body ToDevice
	if err := json.Unmarshal([]byte(queued[0].Body), &body); err != nil {
		t.Fatal(err)
	}
	if body.RelayID == "" || body.SenderDeviceID != "2" || body.EventType != "m.room.encrypted" || string(body.Messages["@3:b.example"]["30"]) != `{"ciphertext":"x"}` {
		t.Fatalf("queued body %+v", body)
	}
	s.send("b.example", http.MethodPost, "/rooms/messages", map[string]string{"message": "1"})
	s.startOutbox(context.Background())
	waitUntil(t, "the key and the message", func() bool { return len(rec.paths()) == 2 })
	if got := strings.Join(rec.paths(), " "); got != "/to_device /rooms/messages" {
		t.Fatalf("delivered in order %s", got)
	}
}

// Delivered at once, or refused by a peer that answered: nothing waits.
func TestAKeyThePeerAnsweredIsNotQueued(t *testing.T) {
	for name, failure := range map[string]error{"taken": nil, "refused": &StatusError{Status: http.StatusForbidden}} {
		repo := newFakeOutboxRepo()
		rec := &recorder{failures: map[string]error{}}
		if failure != nil {
			rec.failures["/to_device"] = failure
		}
		if err := tdSend(tdService(repo, rec)); err != nil {
			t.Errorf("%s: %v", name, err)
		}
		if n := len(tdQueued(t, repo)); n != 0 || rec.calls != 1 {
			t.Errorf("%s: %d queued after %d tries", name, n, rec.calls)
		}
	}
}

// A peer that is catching up may not know the room yet, and would drop a key for it.
func TestAKeyWaitsBehindABacklog(t *testing.T) {
	for age, wantQueued := range map[time.Duration]int{time.Minute: 2, 0: 1} {
		repo := newFakeOutboxRepo()
		_ = repo.PutOutbox(context.Background(), &OutboxEntry{Domain: "b.example", Seq: 1, Method: http.MethodPost, Path: "/rooms", Body: `{}`, CreatedAt: time.Now().Add(-age)}, outboxTTL)
		rec := &recorder{}
		if err := tdSend(tdService(repo, rec)); err != nil {
			t.Fatal(err)
		}
		queued := tdQueued(t, repo)
		if len(queued) != wantQueued || queued[0].Path != "/rooms" || rec.calls != 2-wantQueued {
			t.Errorf("backlog of %v: %d queued, %d sent at once", age, len(queued), rec.calls)
		}
	}
}

// Not delivered and not saved: the sender's client must hear of it and keep the key unsent.
func TestAKeyThatCannotBeSavedIsAnError(t *testing.T) {
	rec := &recorder{failures: map[string]error{"/to_device": tdDown}}
	if err := tdSend(tdService(tdFullStore{newFakeOutboxRepo()}, rec)); err == nil {
		t.Fatal("a lost key was reported as sent")
	}
}

// A relay that was stored but whose answer got lost comes again under the same id.
func TestARepeatedKeyRelayIsKnown(t *testing.T) {
	s := &Service{}
	s.redis, _ = redistest.New()
	ctx := context.Background()
	if s.seenToDevice(ctx, "b.example", "7") {
		t.Fatal("seen before it arrived")
	}
	s.noteToDevice(ctx, "b.example", "7")
	s.noteToDevice(ctx, "b.example", "")
	for _, c := range []struct {
		domain, id string
		seen       bool
	}{{"b.example", "7", true}, {"b.example", "8", false}, {"c.example", "7", false}, {"b.example", "", false}} {
		if got := s.seenToDevice(ctx, c.domain, c.id); got != c.seen {
			t.Errorf("%s from %s seen: %v", c.id, c.domain, got)
		}
	}
}
