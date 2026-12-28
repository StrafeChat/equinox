package messages

import (
	"context"
	"errors"
	"github.com/gocql/gocql"
	"github.com/scylladb/gocqlx/v3"
	"testing"
	"time"
)

func TestGatewayRecoveryKeepsMarkersOnPublicationFailure(t *testing.T) {
	revision := gocql.TimeUUID()
	called := false
	_, err := reconcileGatewayMarkers([]gatewayMarker{{1, revision}}, func() error { return errors.New("offline") }, func(gatewayMarker) (bool, error) { called = true; return true, nil })
	if err == nil || called {
		t.Fatal("publication failure cleared durable marker")
	}
}
func TestGatewayRecoveryConcurrentRevisionAndRetry(t *testing.T) {
	original := gocql.TimeUUID()
	newer := gocql.TimeUUID()
	stored := newer
	publishes := 0
	clear := func(m gatewayMarker) (bool, error) {
		if stored != m.revision {
			return false, nil
		}
		stored = gocql.UUID{}
		return true, nil
	}
	n, err := reconcileGatewayMarkers([]gatewayMarker{{1, original}}, func() error { publishes++; return nil }, clear)
	if err != nil || n != 0 || stored != newer {
		t.Fatal("older pass cleared newer write")
	}
	n, err = reconcileGatewayMarkers([]gatewayMarker{{1, newer}}, func() error { publishes++; return nil }, clear)
	if err != nil || n != 1 || stored != (gocql.UUID{}) || publishes != 2 {
		t.Fatal("retry did not reconcile latest revision")
	}
	n, err = reconcileGatewayMarkers(nil, func() error { t.Fatal("empty pass published"); return nil }, clear)
	if err != nil || n != 0 {
		t.Fatal(err)
	}
}
func TestGatewayRecoveryClearFailureRemainsRetryable(t *testing.T) {
	n, err := reconcileGatewayMarkers([]gatewayMarker{{1, gocql.TimeUUID()}, {2, gocql.TimeUUID()}}, func() error { return nil }, func(m gatewayMarker) (bool, error) {
		if m.id == 2 {
			return false, errors.New("unavailable")
		}
		return true, nil
	})
	if n != 1 || err == nil {
		t.Fatal("partial failure hidden")
	}
}

func TestLiveGatewayRecoveryAtomicMarkersAndCAS(t *testing.T) {
	r, session := liveMessages(t)
	if err := session.ExecStmt("ALTER TABLE messages ADD gateway_dirty uuid"); err != nil {
		t.Fatal(err)
	}
	r.gatewayRecovery = true
	ctx := context.Background()
	message := &Message{RoomID: 900, ID: 901, SenderID: 1, Plaintext: "first"}
	if err := r.Create(ctx, message); err != nil {
		t.Fatal(err)
	}
	marker := func() *gocql.UUID {
		var revision *gocql.UUID
		if err := session.Session.Query("SELECT gateway_dirty FROM messages WHERE room_id = ? AND id = ?", int64(900), int64(901)).Scan(&revision); err != nil {
			t.Fatal(err)
		}
		return revision
	}
	first := marker()
	if first == nil {
		t.Fatal("create lacked same-row marker")
	}
	if _, err := ReconcileGatewayRoom(ctx, session, 900, 10, func() error { return errors.New("offline") }); err == nil || marker() == nil {
		t.Fatal("failed publication lost marker")
	}
	n, err := ReconcileGatewayRoom(ctx, session, 900, 10, func() error { _, err := r.Update(ctx, 900, 901, "", "newer", nil, nil, nil); return err })
	newer := marker()
	if err != nil || n != 0 || newer == nil || *newer == *first {
		t.Fatalf("concurrent edit marker lost: cleared=%d err=%v", n, err)
	}
	n, err = ReconcileGatewayRoom(ctx, session, 900, 10, func() error { return nil })
	if err != nil || n != 1 || marker() != nil {
		t.Fatalf("retry: %d %v", n, err)
	}
	if err := r.Create(ctx, &Message{RoomID: 900, ID: 902, SenderID: 1, Plaintext: "second"}); err != nil {
		t.Fatal(err)
	}
	if _, err := ReconcileGatewayRoom(ctx, session, 900, 1, func() error { t.Fatal("over-bound scan published"); return nil }); err == nil {
		t.Fatal("scan limit ignored")
	}
	if _, err := r.SoftDelete(ctx, 900, 901); err != nil {
		t.Fatal(err)
	}
	deleted, err := r.GetByID(ctx, 900, 901)
	if err != nil || deleted.Plaintext != "" || marker() == nil {
		t.Fatal("delete did not scrub content and retain marker")
	}
	n, err = ReconcileGatewayRoom(ctx, session, 900, 10, func() error { return nil })
	if err != nil || n != 2 || marker() != nil {
		t.Fatalf("deleted row was not reconciled: %d %v", n, err)
	}
}

func TestLiveGatewayReceiptExactPublicationCompletion(t *testing.T) {
	r, session := liveMessages(t)
	if err := session.ExecStmt("ALTER TABLE messages ADD gateway_dirty uuid"); err != nil {
		t.Fatal(err)
	}
	r.gatewayRecovery = true
	ctx, receipt := beginGatewayMutation(context.Background(), r)
	if err := r.Create(ctx, &Message{RoomID: 910, ID: 911, SenderID: 1, Plaintext: "first"}); err != nil {
		t.Fatal(err)
	}
	read := func() *gocql.UUID {
		var revision *gocql.UUID
		if err := session.Session.Query("SELECT gateway_dirty FROM messages WHERE room_id = ? AND id = ?", int64(910), int64(911)).Scan(&revision); err != nil {
			t.Fatal(err)
		}
		return revision
	}
	receipt.complete(ctx, 910, 911, errors.New("publication refused"))
	if current := read(); current == nil || *current != receipt.revision {
		t.Fatal("failed publication cleared marker")
	}
	newerCtx, newerReceipt := beginGatewayMutation(context.Background(), r)
	if _, err := r.Update(newerCtx, 910, 911, "", "newer", nil, nil, nil); err != nil {
		t.Fatal(err)
	}
	receipt.complete(ctx, 910, 911, nil)
	if current := read(); current == nil || *current != newerReceipt.revision {
		t.Fatal("old publication cleared a newer mutation")
	}
	newerReceipt.complete(newerCtx, 910, 911, nil)
	if read() != nil {
		t.Fatal("successful exact publication left marker")
	}
}

func TestLiveGatewaySweepRevisitsWritesBehindCursor(t *testing.T) {
	r, session := liveMessages(t)
	if err := session.ExecStmt("ALTER TABLE messages ADD gateway_dirty uuid"); err != nil {
		t.Fatal(err)
	}
	r.gatewayRecovery = true
	ctx := context.Background()
	for room := int64(1); room <= 3; room++ {
		for id := int64(1); id <= 4; id++ {
			if err := r.Create(ctx, &Message{RoomID: room, ID: id, SenderID: 1, Plaintext: "fixture"}); err != nil {
				t.Fatal(err)
			}
		}
	}
	// A future grace boundary defers all recent markers without advancing a durable
	// watermark: the following independent pass must still find them.
	cursor, n, c, err := GatewayRecoveryPage(ctx, session, nil, 1, time.Hour, time.Now(), func(context.Context, int64) error { t.Fatal("young marker published"); return nil })
	if err != nil || n != 1 || c != 0 || len(cursor) == 0 {
		t.Fatalf("age/bounds: %d %d %v", n, c, err)
	}
	var firstRoom int64
	cursor, n, c, err = GatewayRecoveryPage(ctx, session, nil, 1, 0, time.Now(), func(_ context.Context, roomID int64) error { firstRoom = roomID; return nil })
	if err != nil || n != 1 || c != 1 || len(cursor) == 0 || firstRoom == 0 {
		t.Fatalf("first native page: %d %d %v", n, c, err)
	}
	// id=4 is first in every room partition (native DESC). Mutate it only after its
	// page has been processed; a permanent id/time cursor would strand this edit.
	if _, err := r.Update(ctx, firstRoom, 4, "", "late edit behind cursor", nil, nil, nil); err != nil {
		t.Fatal(err)
	}
	totalRows, totalCleared := n, c
	for len(cursor) > 0 {
		cursor, n, c, err = GatewayRecoveryPage(ctx, session, cursor, 1, 0, time.Now(), func(context.Context, int64) error { return nil })
		if err != nil {
			t.Fatal(err)
		}
		if n > 1 {
			t.Fatal("driver fetched beyond one bounded page")
		}
		totalRows += n
		totalCleared += c
	}
	if totalRows != 12 || totalCleared != 12 {
		t.Fatalf("first pass: rows=%d cleared=%d", totalRows, totalCleared)
	}
	totalRows, totalCleared = 0, 0
	for {
		cursor, n, c, err = GatewayRecoveryPage(ctx, session, cursor, 2, 0, time.Now(), func(context.Context, int64) error { return nil })
		if err != nil {
			t.Fatal(err)
		}
		if n > 2 {
			t.Fatal("unbounded driver paging")
		}
		totalRows += n
		totalCleared += c
		if len(cursor) == 0 {
			break
		}
	}
	if totalRows != 12 || totalCleared != 1 {
		t.Fatalf("next complete pass missed late edit: rows=%d cleared=%d", totalRows, totalCleared)
	}
}

func TestGatewaySweepRejectsInvalidBounds(t *testing.T) {
	for _, size := range []int{0, 257} {
		if _, _, _, err := GatewayRecoveryPage(context.Background(), gocqlx.Session{}, nil, size, 0, time.Now(), nil); err == nil {
			t.Fatal("invalid page size accepted")
		}
	}
}

func TestLiveGatewayPreviewFailureRetainsCompletionMarker(t *testing.T) {
	r, session := liveMessages(t)
	if err := session.ExecStmt("ALTER TABLE messages ADD gateway_dirty uuid"); err != nil {
		t.Fatal(err)
	}
	r.gatewayRecovery = true
	r.previewRecovery = true
	ctx, receipt := beginGatewayMutation(context.Background(), r)
	if err := r.Create(ctx, &Message{RoomID: 920, ID: 921, SenderID: 1, Plaintext: "preview recovery"}); err != nil {
		t.Fatal(err)
	}
	receipt.complete(ctx, 920, 921, nil) // no rooms table: a failed repair must retain intent
	var marker *gocql.UUID
	if err := session.Session.Query("SELECT gateway_dirty FROM messages WHERE room_id=920 AND id=921").Scan(&marker); err != nil || marker == nil {
		t.Fatal("failed preview repair lost marker")
	}
	for _, statement := range []string{
		"CREATE TABLE rooms (id bigint PRIMARY KEY,type int,space_id bigint,last_message_id bigint,last_message_revision uuid,updated_at timestamp)",
		"CREATE TABLE federated_spaces (space_id bigint PRIMARY KEY)",
		"CREATE TABLE federated_rooms (room_id bigint PRIMARY KEY)",
		"INSERT INTO rooms (id,type,space_id) VALUES (920,3,100)",
	} {
		if err := session.ExecStmt(statement); err != nil {
			t.Fatal(err)
		}
	}
	receipt.complete(ctx, 920, 921, nil)
	if err := session.Session.Query("SELECT gateway_dirty FROM messages WHERE room_id=920 AND id=921").Scan(&marker); err != nil || marker != nil {
		t.Fatal("successful projection did not allow exact completion")
	}
	var last int64
	if err := session.Session.Query("SELECT last_message_id FROM rooms WHERE id=920").Scan(&last); err != nil || last != 921 {
		t.Fatal("preview was not repaired")
	}
}
