package federation

import (
	"context"
	"errors"
	"fmt"
	"net"
	"os"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/StrafeChat/equinox/internal/config"
	"github.com/StrafeChat/equinox/internal/modules/messages"
	"github.com/gocql/gocql"
	"github.com/gofiber/fiber/v3"
	"github.com/scylladb/gocqlx/v3"
)

// Two independent clients against a disposable keyspace, not a local mutex or
// shared in-memory state. Use MESSAGES_TEST_SCYLLA=host:port to opt in.
func TestLiveMessageDeletionSurvivesWriterAndFencesOtherClient(t *testing.T) {
	addr := os.Getenv("MESSAGES_TEST_SCYLLA")
	if addr == "" {
		t.Skip("set MESSAGES_TEST_SCYLLA=host:port")
	}
	host, portText, err := net.SplitHostPort(addr)
	if err != nil {
		t.Fatal(err)
	}
	cfg := gocql.NewCluster(host)
	cfg.Port, err = strconv.Atoi(portText)
	if err != nil {
		t.Fatal(err)
	}
	cfg.Timeout = 10 * time.Second
	connect := func() gocqlx.Session {
		t.Helper()
		db, err := gocqlx.WrapSession(cfg.CreateSession())
		if err != nil {
			t.Fatal(err)
		}
		return db
	}
	admin := connect()
	t.Cleanup(admin.Close)
	keyspace := fmt.Sprintf("equinox_test_msg_del_%d", time.Now().UnixNano())
	create := "CREATE KEYSPACE " + keyspace + " WITH replication = {'class':'NetworkTopologyStrategy','replication_factor':1}"
	if err := admin.ExecStmt(create + " AND tablets = {'enabled':false}"); err != nil {
		if !strings.Contains(err.Error(), "Unknown property 'tablets'") {
			t.Fatal(err)
		}
		if err := admin.ExecStmt(create); err != nil {
			t.Fatal(err)
		}
	}
	t.Cleanup(func() {
		if err := admin.ExecStmt("DROP KEYSPACE " + keyspace); err != nil {
			t.Error(err)
		}
	})
	cfg.Keyspace = keyspace
	writer := connect()
	defer writer.Close()
	reader := connect()
	defer reader.Close()
	migration, err := os.ReadFile("../../migrations/090_federated_message_deletions.cql")
	if err != nil {
		t.Fatal(err)
	}
	for _, stmt := range []string{
		"CREATE TABLE cluster_leases (name text PRIMARY KEY, owner_token text, generation bigint, lease_expires_at timestamp, updated_at timestamp)",
		string(migration),
		`CREATE TABLE messages (
			room_id bigint, id bigint, sender_id bigint, sender_device_id bigint, ciphertext text,
			plaintext text, reply_to_id bigint, mentions set<bigint>, mention_everyone boolean,
			mention_roles set<bigint>, system_type text, system_payload text, attachments text,
			embeds text, created_at timestamp, updated_at timestamp, deleted_at timestamp,
			pinned_at timestamp, pinned_by bigint, thread_id bigint, webhook_id bigint, masquerade text,
			flags int, reference text, snapshot text, interaction text, components text,
			PRIMARY KEY (room_id, id)) WITH CLUSTERING ORDER BY (id DESC)`,
		"CREATE TABLE federated_messages (room_id bigint, message_id bigint, origin_domain text, origin_message_id bigint, PRIMARY KEY (room_id, message_id))",
		"CREATE TABLE federated_messages_by_origin (origin_domain text, origin_message_id bigint, room_id bigint, message_id bigint, PRIMARY KEY (origin_domain, origin_message_id))",
	} {
		if err := writer.ExecStmt(stmt); err != nil {
			t.Fatal(err)
		}
	}
	ctx := context.Background()
	k := messageKey{roomDomain: "home.example", roomID: 1, domain: "a.example", originID: 42}
	a, b := &repo{session: writer}, &repo{session: reader}
	work, release, err := a.beginMessageWrite(ctx, k)
	if err != nil {
		t.Fatal(err)
	}
	release = sync.OnceFunc(release)
	defer release()
	if err := a.rememberMessageDeletion(work, k); err != nil {
		t.Fatal(err)
	}
	// The second client may not write from a check made before this marker.
	wait, cancel := context.WithTimeout(ctx, 200*time.Millisecond)
	defer cancel()
	if _, unlock, err := b.beginMessageWrite(wait, k); err == nil {
		unlock()
		t.Fatal("second client acquired an owned write lease")
	} else if !errors.Is(wait.Err(), context.DeadlineExceeded) {
		t.Fatalf("unexpected contention error: %v", err)
	}
	release()
	write2, unlock, err := b.beginMessageWrite(ctx, k)
	if err != nil {
		t.Fatal(err)
	}
	defer unlock()
	if deleted, err := b.hasMessageDeletion(write2, k); !deleted || err != nil {
		t.Fatalf("second client did not see committed deletion: %v, %v", deleted, err)
	}
	if err := b.rememberMessageDeletion(write2, k); err != nil {
		t.Fatal(err)
	}
	k.roomID++
	if deleted, err := b.hasMessageDeletion(write2, k); deleted || err != nil {
		t.Fatalf("unrelated room: %v, %v", deleted, err)
	}
	// A PM's local id is durable in both directions before the body is stored.
	want := &MessageMapping{RoomID: 2, MessageID: 90, OriginDomain: "a.example", OriginMessageID: 72}
	if err := b.PutMessageMapping(write2, want); err != nil {
		t.Fatal(err)
	}
	if got, err := a.GetMessageByOrigin(ctx, want.OriginDomain, want.OriginMessageID); err != nil || got == nil || *got != *want {
		t.Fatalf("reverse mapping: %+v, %v", got, err)
	}
	if got, err := a.GetMessageMapping(ctx, want.RoomID, want.MessageID); err != nil || got == nil || *got != *want {
		t.Fatalf("forward mapping: %+v, %v", got, err)
	}

	// Recreated mirrors can write a new forward reference without overwriting
	// an existing global origin mapping.
	rejoined := *want
	rejoined.RoomID++
	if err := b.putForwardMessageMapping(ctx, &rejoined); err != nil {
		t.Fatal(err)
	}
	if got, err := a.GetMessageByOrigin(ctx, want.OriginDomain, want.OriginMessageID); err != nil || got == nil || *got != *want {
		t.Fatalf("rebound another room's reverse mapping: %+v, %v", got, err)
	}
	if got, err := a.GetMessageMapping(ctx, rejoined.RoomID, rejoined.MessageID); err != nil || got == nil || *got != rejoined {
		t.Fatalf("missing new forward mapping: %+v, %v", got, err)
	}

	// Run both delivery orders through independent service and storage clients,
	// then inspect the actual message row (not just the deletion ledger).
	copyService := func(db gocqlx.Session) *mirrorMsgs {
		m := msgMirror(t, fiber.New())
		m.s.repo = &repo{session: db}
		m.s.msgRepo = messages.NewRepository(db)
		m.s.msgSvc = messages.NewService(m.s.msgRepo, m.s.roomRepo, m.s.users, nil, &config.Config{}, m.s.spaceSvc)
		return m
	}
	cache, del := copyService(writer), copyService(reader)
	for i, seeded := range []bool{false, true} {
		key := cache.sc.messageKey(cache.sc.mapping.OriginDomain, int64(8100+i))
		msg := &messages.Message{ID: key.originID, RoomID: cache.sc.room.ID, SenderID: rpMemberB, Plaintext: "do not replay"}
		if seeded {
			if err := cache.s.storeHistory(ctx, cache.sc, msg); err != nil {
				t.Fatal(err)
			}
		}
		if err := del.s.deleteMessageCopy(ctx, del.sc, key); err != nil {
			t.Fatal(err)
		}
		if err := cache.s.storeHistory(ctx, cache.sc, msg); !errors.Is(err, messages.ErrMessageNotFound) {
			t.Fatalf("seeded=%t: late history returned %v", seeded, err)
		}
		stored, err := cache.s.msgRepo.GetByID(ctx, cache.sc.room.ID, key.originID)
		if err != nil || (!seeded && stored != nil) || (seeded && (stored == nil || stored.DeletedAt == nil || stored.DeletedAt.IsZero() || stored.Plaintext != "")) {
			t.Fatalf("seeded=%t: persisted row %+v, %v", seeded, stored, err)
		}
	}

	cache.sc.room.ID++
	cache.sc.mapping.RoomID = cache.sc.room.ID
	for _, msgID := range []int64{8100, 8101} {
		stale := &messages.Message{ID: msgID, RoomID: cache.sc.room.ID, Plaintext: "from before rejoin"}
		if err := cache.s.storeHistory(ctx, cache.sc, stale); !errors.Is(err, messages.ErrMessageNotFound) {
			t.Fatalf("message %d returned after remirroring the room: %v", msgID, err)
		}
	}
}
