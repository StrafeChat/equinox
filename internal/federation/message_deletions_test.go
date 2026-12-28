package federation

import (
	"context"
	"errors"
	"net/http"
	"testing"
	"time"

	"github.com/StrafeChat/equinox/internal/modules/messages"
	"github.com/StrafeChat/equinox/internal/modules/rooms"
	"github.com/gofiber/fiber/v3"
)

func (r *msgFedRepo) beginMessageWrite(ctx context.Context, k messageKey) (context.Context, func(), error) {
	r.messageWrite.Lock()
	return ctx, r.messageWrite.Unlock, nil
}
func (r *msgFedRepo) hasMessageDeletion(_ context.Context, k messageKey) (bool, error) {
	r.deletionMu.RLock()
	defer r.deletionMu.RUnlock()
	return r.deletions[k], r.deletionErr
}
func (r *msgFedRepo) rememberMessageDeletion(_ context.Context, k messageKey) error {
	r.deletionMu.Lock()
	defer r.deletionMu.Unlock()
	if r.deletionErr != nil {
		return r.deletionErr
	}
	if r.deletions == nil {
		r.deletions = make(map[messageKey]bool)
	}
	r.deletions[k] = true
	return nil
}

// An origin may return history that it read before the delete (and live relays
// can be retried after it). Neither may leave a readable row or a client event.
func TestEarlyMessageDeleteWinsOverLiveAndHistory(t *testing.T) {
	ctx := context.Background()
	var ev MessageEvent
	app := fiber.New()
	app.Post(BasePath+"/spaces/messages/list", func(c fiber.Ctx) error { return c.JSON(SpaceMessagesReply{Messages: []MessageEvent{ev}}) })
	app.Post(BasePath+"/spaces/messages/search", func(c fiber.Ctx) error { return c.JSON(SpaceSearchReply{Messages: []MessageEvent{ev}}) })
	app.Post(BasePath+"/spaces/pins/list", func(c fiber.Ctx) error { return c.JSON(PinsReply{Items: []PinItem{{Message: ev}}}) })
	app.Post(BasePath+"/spaces/messages/get", func(c fiber.Ctx) error { return c.JSON(ev) })
	m := msgMirror(t, app)
	ev = m.event(901, rpMemberB, "stale")
	h := NewHandler(m.s)
	del := MessageDelete{Room: ev.Room, Message: ev.Message}
	deleteApp := voiceRoute("a.example", h.MessageDelete)
	for i := 0; i < 2; i++ {
		if got := post(t, deleteApp, del); got != http.StatusNoContent {
			t.Fatalf("delete #%d: %d", i, got)
		}
	}
	if status := post(t, voiceRoute("a.example", h.MessageCreate), ev); status != http.StatusNoContent {
		t.Fatalf("late create: %d", status)
	}
	got, _, err := m.s.ListRemote(ctx, "a.example", m.sc.room, rpMemberB, nil, 50)
	if err != nil || len(got) != 0 {
		t.Fatalf("late history: %v, %v", got, err)
	}
	if _, _, err = m.s.GetRemote(ctx, "a.example", m.sc.room, rpMemberB, 901); !errors.Is(err, messages.ErrMessageNotFound) {
		t.Fatalf("get: %v", err)
	}
	pins, err := m.s.ListPinsRemote(ctx, "a.example", m.sc.room, rpMemberB)
	if err != nil || len(pins) != 0 {
		t.Fatalf("late pins: %v, %v", pins, err)
	}
	hits, err := m.s.SearchRemote(ctx, "a.example", m.sc.room, rpMemberB, &messages.SearchOptions{Query: "stale"})
	if err != nil || len(hits.Messages) != 0 {
		t.Fatalf("late search: %v, %v", hits, err)
	}
	if len(m.store.stored) != 0 || len(m.s.repo.(*msgFedRepo).mapped) != 0 {
		t.Fatalf("recreated or mapped stale message: %v", m.store.stored)
	}
	// Simulate a backend read/write error and ensure it is not acknowledged as a
	// successful deletion or silently treated as a missing tombstone.
	m.s.repo.(*msgFedRepo).deletionErr = errors.New("store unavailable")
	if status := post(t, deleteApp, del); status != http.StatusInternalServerError {
		t.Fatalf("failed persistence: %d", status)
	}
	if _, _, err = m.s.ListRemote(ctx, "a.example", m.sc.room, rpMemberB, nil, 50); err == nil {
		t.Fatal("returned history on tombstone store failure")
	}
}

type tombstonePMRooms struct{ msgRooms }

func (tombstonePMRooms) GetParticipants(context.Context, int64) ([]int64, error) {
	return []int64{rpMemberB, mmShadow}, nil
}

func TestEarlyPMDeleteDoesNotNeedMappingAndIsRoomScoped(t *testing.T) {
	ctx := context.Background()
	m := msgMirror(t, fiber.New())
	room := m.sc.room
	room.SpaceID = nil
	room.Type = rooms.TypePM
	m.s.roomRepo = tombstonePMRooms{m.s.roomRepo.(msgRooms)}
	ev := m.event(902, mmShadow, "")
	ev.Ciphertext = "late PM ciphertext"
	h := NewHandler(m.s)
	del := MessageDelete{Room: ev.Room, Message: ev.Message}
	if status := post(t, voiceRoute("a.example", h.MessageDelete), del); status != http.StatusNoContent {
		t.Fatalf("unknown PM delete: %d", status)
	}
	if status := post(t, voiceRoute("a.example", h.MessageCreate), ev); status != http.StatusNoContent {
		t.Fatalf("late PM create: %d", status)
	}
	if len(m.store.stored) != 0 {
		t.Fatal("late PM was stored")
	}
	k := m.sc.messageKey("a.example", 902)
	if err := m.s.checkMessageDeletion(ctx, k); !errors.Is(err, messages.ErrMessageNotFound) {
		t.Fatalf("marker missing: %v", err)
	}
	k.roomID++
	if err := m.s.checkMessageDeletion(ctx, k); err != nil {
		t.Fatalf("another room suppressed: %v", err)
	}
	k.roomID--
	k.domain = "b.example"
	if err := m.s.checkMessageDeletion(ctx, k); err != nil {
		t.Fatalf("another peer suppressed: %v", err)
	}
}

// Simulate the delete committing after an uncached history read but before its
// writer acquires the claim. A preflight-only check would now insert stale data.
type historyWaits struct {
	*msgFedRepo
	deleted chan struct{}
	waiting chan struct{}
}

func (r *historyWaits) beginMessageWrite(ctx context.Context, k messageKey) (context.Context, func(), error) {
	close(r.waiting)
	<-r.deleted
	return r.msgFedRepo.beginMessageWrite(ctx, k)
}

func TestDeleteCommitsWhileHistoryWaitsToStore(t *testing.T) {
	m := msgMirror(t, fiber.New())
	base := m.s.repo.(*msgFedRepo)
	r := &historyWaits{msgFedRepo: base, waiting: make(chan struct{}), deleted: make(chan struct{})}
	m.s.repo = r
	ctx := context.Background()
	k := m.sc.messageKey(m.sc.mapping.OriginDomain, 903)
	done := make(chan error, 1)
	go func() {
		done <- m.s.storeHistory(ctx, m.sc, &messages.Message{ID: k.originID, RoomID: m.sc.room.ID, Plaintext: "stale"})
	}()
	<-r.waiting
	if err := base.rememberMessageDeletion(ctx, k); err != nil {
		t.Fatal(err)
	}
	close(r.deleted)
	if err := <-done; !errors.Is(err, messages.ErrMessageNotFound) || len(m.store.stored) != 0 {
		t.Fatalf("concurrent delete lost: stored=%v error=%v", m.store.stored, err)
	}
}

// A pre-migration channel may already have a scrubbed row but no origin map
// (older writers stored it best-effort after inserting the message).
func TestLegacyDeletedChannelRowWithoutMappingStaysDeleted(t *testing.T) {
	m := msgMirror(t, fiber.New())
	ev := m.event(904, rpMemberB, "stale")
	deleted := time.Now().UTC()
	m.store.stored[904] = &messages.Message{ID: 904, RoomID: m.sc.room.ID, DeletedAt: &deleted}
	if _, err := m.s.applyMessageEvent(context.Background(), "a.example", m.sc, ev); !errors.Is(err, messages.ErrMessageNotFound) {
		t.Fatalf("relayed create over a deleted row: %v", err)
	}
	if err := m.s.storeHistory(context.Background(), m.sc, &messages.Message{ID: 904, RoomID: m.sc.room.ID, Plaintext: "stale"}); !errors.Is(err, messages.ErrMessageNotFound) {
		t.Fatalf("history over a deleted row: %v", err)
	}
	if m.store.stored[904].Plaintext != "" || m.store.stored[904].DeletedAt == nil {
		t.Fatal("scrubbed legacy message was overwritten")
	}
}

type rejoinedMessages struct {
	*msgFedRepo
	oldRoom    int64
	oldMapping *RoomMapping
	forward    *MessageMapping
}

func (r *rejoinedMessages) GetRoomMapping(ctx context.Context, roomID int64) (*RoomMapping, error) {
	if roomID == r.oldRoom {
		return r.oldMapping, nil
	}
	return r.msgFedRepo.GetRoomMapping(ctx, roomID)
}
func (r *rejoinedMessages) putForwardMessageMapping(_ context.Context, m *MessageMapping) error {
	r.forward = m
	return nil
}

// Dropping a space mirror removes its room mappings; rejoining allocates a new
// local room. A marker must follow the wire room identity, not that allocation.
func TestRejoiningMirrorPreservesDeletionsAndCanCacheLiveHistory(t *testing.T) {
	m := msgMirror(t, fiber.New())
	ctx := context.Background()
	k := m.sc.messageKey("a.example", 905)
	if err := m.s.deleteMessageCopy(ctx, m.sc, k); err != nil {
		t.Fatal(err)
	}
	r := &rejoinedMessages{msgFedRepo: m.s.repo.(*msgFedRepo), oldRoom: m.sc.room.ID}
	m.s.repo = r
	m.sc.room.ID++
	m.sc.mapping.RoomID = m.sc.room.ID
	for _, msgID := range []int64{905, 906, 907} {
		key := m.sc.messageKey("a.example", msgID)
		if err := r.PutMessageMapping(ctx, key.mapping(r.oldRoom, msgID)); err != nil {
			t.Fatal(err)
		}
		if msgID == 907 {
			r.oldMapping = &RoomMapping{RoomID: r.oldRoom, OriginDomain: key.roomDomain, OriginRoomID: key.roomID + 1}
		}
		msg := &messages.Message{ID: msgID, RoomID: m.sc.room.ID, Plaintext: "from origin"}
		err := m.s.storeHistory(ctx, m.sc, msg)
		switch msgID {
		case 905:
			if !errors.Is(err, messages.ErrMessageNotFound) || m.store.stored[msgID] != nil {
				t.Fatalf("rejoin resurrected message: %v", err)
			}
		case 906:
			if err != nil || m.store.stored[msgID] == nil || r.forward == nil || r.forward.RoomID != m.sc.room.ID {
				t.Fatalf("rejoin could not recover live message: %v", err)
			}
		case 907:
			if !errors.Is(err, ErrInvalidFID) || m.store.stored[msgID] != nil {
				t.Fatalf("accepted id mapped to another active room: %v", err)
			}
		}
		if r.mapped[msgID].RoomID != r.oldRoom {
			t.Fatal("moved an old reverse mapping across local rooms")
		}
	}
}
