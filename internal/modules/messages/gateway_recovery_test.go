package messages

import (
	"context"
	"errors"
	"github.com/gocql/gocql"
	"testing"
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
	n, err := ReconcileGatewayRoom(ctx, session, 900, 10, func() error { _, err := r.Update(ctx, 900, 901, "", "newer", nil); return err })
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
	if err := r.SoftDelete(ctx, 900, 901); err != nil {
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
