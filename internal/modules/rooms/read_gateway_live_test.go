package rooms

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/gocql/gocql"
)

func TestLiveRoomPreviewReadGatewayRecovery(t *testing.T) {
	session := livePreview(t)
	ctx := context.Background()
	for _, q := range []string{
		"UPDATE rooms SET type=2,space_id=null WHERE id=1",
		"CREATE TABLE rooms_by_user (user_id bigint,room_id bigint,last_read_message_id bigint,joined_at timestamp,read_membership_revision uuid,read_gateway_dirty uuid,mention_count int,mention_count_baseline bigint,muted boolean,notify_mode int,PRIMARY KEY(user_id,room_id))",
		"CREATE TABLE room_mention_counts (user_id bigint,room_id bigint,count counter,PRIMARY KEY(user_id,room_id))",
	} {
		if err := session.ExecStmt(q); err != nil {
			t.Fatal(err)
		}
	}
	joined := time.Now().UTC().Truncate(time.Millisecond)
	if err := session.Session.Query("INSERT INTO rooms_by_user (user_id,room_id,last_read_message_id,joined_at,read_membership_revision,mention_count_baseline,muted,notify_mode) VALUES (7,1,10,?,?,4,true,2)", joined, gocql.TimeUUID()).Exec(); err != nil {
		t.Fatal(err)
	}
	repository := NewRepository(session, WithMessagePreviewRecovery(true))
	room := &Room{ID: 1, Type: TypeGroupPM}
	mutation, receipt := BeginReadMutation(ctx, repository, room)
	if err := repository.UpdateReadState(mutation, 7, 1, 20); err != nil {
		t.Fatal(err)
	}
	marker := func() *gocql.UUID {
		t.Helper()
		var revision *gocql.UUID
		if err := session.Session.Query("SELECT read_gateway_dirty FROM rooms_by_user WHERE user_id=7 AND room_id=1").Scan(&revision); err != nil {
			t.Fatal(err)
		}
		return revision
	}
	if got := marker(); got == nil || *got != receipt.revision {
		t.Fatal("cursor commit did not capture its own durable revision")
	}
	receipt.Complete(ctx, 7, 1, errors.New("publication failed"))
	if marker() == nil {
		t.Fatal("publication error cleared marker")
	}
	if next, _, _, err := ReadGatewayRecoveryPage(ctx, session, nil, 1, 0, time.Now(), func(context.Context, int64, int64) error { return errors.New("offline") }); err == nil || len(next) != 0 || marker() == nil {
		t.Fatal("failed page lost cursor or marker")
	}
	// A newer cursor arrives while recovering the older publication. Neither old
	// recovery nor old normal completion may erase the new revision.
	_, _, cleared, err := ReadGatewayRecoveryPage(ctx, session, nil, 1, 0, time.Now(), func(_ context.Context, userID, roomID int64) error {
		if userID != 7 || roomID != 1 {
			t.Fatal("wrong personal routing")
		}
		return advancePrivateReadCursor(ctx, session, 7, 1, 30, nil, nil)
	})
	if err != nil || cleared != 0 || marker() == nil {
		t.Fatalf("concurrent ACK lost: %d %v", cleared, err)
	}
	receipt.Complete(ctx, 7, 1, nil)
	if marker() == nil {
		t.Fatal("old receipt cleared concurrent revision")
	}
	calls := 0
	_, _, cleared, err = ReadGatewayRecoveryPage(ctx, session, nil, 1, 0, time.Now(), func(context.Context, int64, int64) error { calls++; return nil })
	if err != nil || cleared != 1 || calls != 1 || marker() != nil {
		t.Fatalf("recovery: %d %d %v", cleared, calls, err)
	}
	var read, baseline int64
	var muted bool
	var mode int
	if err := session.Session.Query("SELECT last_read_message_id,mention_count_baseline,muted,notify_mode FROM rooms_by_user WHERE user_id=7 AND room_id=1").Scan(&read, &baseline, &muted, &mode); err != nil || read != 30 || baseline != 4 || !muted || mode != 2 {
		t.Fatal("publication recovery changed personal state", err)
	}
	_, _, cleared, err = ReadGatewayRecoveryPage(ctx, session, nil, 1, 0, time.Now(), func(context.Context, int64, int64) error { t.Fatal("clean row invalidated"); return nil })
	if err != nil || cleared != 0 {
		t.Fatal("retry was not a no-op")
	}
	// Normal successful ACKs clear their own markers; no recovery churn.
	mutation, receipt = BeginReadMutation(ctx, repository, room)
	if err := repository.UpdateReadState(mutation, 7, 1, 40); err != nil {
		t.Fatal(err)
	}
	receipt.Complete(ctx, 7, 1, nil)
	if marker() != nil {
		t.Fatal("healthy ACK left marker")
	}
	if err := advancePrivateReadCursor(ctx, session, 7, 1, 50, nil, nil); err != nil {
		t.Fatal(err)
	}
	_, _, cleared, err = ReadGatewayRecoveryPage(ctx, session, nil, 1, 0, time.Now(), func(context.Context, int64, int64) error {
		return session.ExecStmt("DELETE FROM rooms_by_user WHERE user_id=7 AND room_id=1")
	})
	if err != nil || cleared != 0 {
		t.Fatal("removed row completion", err)
	}
	if err := session.Session.Query("SELECT room_id FROM rooms_by_user WHERE user_id=7 AND room_id=1").Scan(&read); err != gocql.ErrNotFound {
		t.Fatal("completion recreated removed membership", err)
	}
}

func TestLiveRoomPreviewReadGatewaySweepRestarts(t *testing.T) {
	session := livePreview(t)
	ctx := context.Background()
	if err := session.ExecStmt("CREATE TABLE rooms_by_user (user_id bigint,room_id bigint,read_gateway_dirty uuid,PRIMARY KEY(user_id,room_id))"); err != nil {
		t.Fatal(err)
	}
	for _, roomID := range []int64{1, 2, 3} {
		if err := session.Session.Query("INSERT INTO rooms_by_user (user_id,room_id) VALUES (7,?)", roomID).Exec(); err != nil {
			t.Fatal(err)
		}
	}
	noInvalidation := func(context.Context, int64, int64) error {
		t.Fatal("unexpected invalidation before full scan restart")
		return nil
	}
	cursor, _, _, err := ReadGatewayRecoveryPage(ctx, session, nil, 1, 0, time.Now(), noInvalidation)
	if err != nil || len(cursor) == 0 {
		t.Fatal("missing native page boundary", err)
	}
	if err := session.Session.Query("UPDATE rooms_by_user SET read_gateway_dirty=? WHERE user_id=7 AND room_id=1", gocql.TimeUUID()).Exec(); err != nil {
		t.Fatal(err)
	}
	for len(cursor) > 0 {
		cursor, _, _, err = ReadGatewayRecoveryPage(ctx, session, cursor, 1, 0, time.Now(), noInvalidation)
		if err != nil {
			t.Fatal(err)
		}
	}
	calls := 0
	_, _, cleared, err := ReadGatewayRecoveryPage(ctx, session, nil, 1, 0, time.Now(), func(_ context.Context, userID, roomID int64) error {
		if userID != 7 || roomID != 1 {
			t.Fatal("wrong updated row")
		}
		calls++
		return nil
	})
	if err != nil || calls != 1 || cleared != 1 {
		t.Fatal("fresh pass missed update behind earlier cursor", err)
	}
	// Fresh markers wait for grace; unsupported marker versions fail closed.
	if err := session.Session.Query("UPDATE rooms_by_user SET read_gateway_dirty=? WHERE user_id=7 AND room_id=1", gocql.TimeUUID()).Exec(); err != nil {
		t.Fatal(err)
	}
	if _, _, c, err := ReadGatewayRecoveryPage(ctx, session, nil, 1, time.Hour, time.Now(), noInvalidation); err != nil || c != 0 {
		t.Fatal("grace ignored", err)
	}
	bad, err := gocql.RandomUUID()
	if err != nil {
		t.Fatal(err)
	}
	if err := session.Session.Query("UPDATE rooms_by_user SET read_gateway_dirty=? WHERE user_id=7 AND room_id=1", bad).Exec(); err != nil {
		t.Fatal(err)
	}
	if next, _, c, err := ReadGatewayRecoveryPage(ctx, session, nil, 1, 0, time.Now(), noInvalidation); err == nil || c != 0 || len(next) != 0 {
		t.Fatal("unsupported revision accepted")
	}
}
