package stargate

import (
	"context"
	"encoding/json"
	"github.com/redis/go-redis/v9"
	"testing"
)

type recoveryConn struct {
	Conn
	closed bool
}

func (c *recoveryConn) Close() error { c.closed = true; return nil }

func TestRoomInvalidationIsInternalAndScoped(t *testing.T) {
	rdb, pubs := rawRedis(t)
	h, a := scopeHub(t, rdb, nil, "300")
	b := newClient(h, nil, 8, 1)
	h.subscribe(b, "space", "400")
	ac, bc := &recoveryConn{}, &recoveryConn{}
	a.conn = ac
	b.conn = bc
	if err := InvalidateRoomState(context.Background(), rdb, InRoom(nil, 300), "test"); err != nil {
		t.Fatal(err)
	}
	published := pubs.take()
	if len(published) != 1 {
		t.Fatal("missing control")
	}
	valid := envelope(t, published[0])
	for _, change := range []func(*RedisEnvelope){
		func(e *RedisEnvelope) { e.From = 7 },
		func(e *RedisEnvelope) { e.Scoped = false },
		func(e *RedisEnvelope) { e.ScopeRoomID = "400" },
		func(e *RedisEnvelope) { e.UserID = "7" },
	} {
		e := valid
		change(&e)
		raw, _ := json.Marshal(e)
		h.handleRedisMessage(&redis.Message{Channel: published[0].Channel, Payload: string(raw)})
		if ac.closed || bc.closed || len(a.send) > 0 || len(b.send) > 0 {
			t.Fatal("invalid control closed or reached a client")
		}
	}
	h.handleRedisMessage(published[0])
	if !ac.closed || bc.closed || len(a.send) > 0 || len(b.send) > 0 {
		t.Fatal("invalidation escaped its room or became a content frame")
	}
}
func TestRoomInvalidationRequiresPublisherAndRoom(t *testing.T) {
	if InvalidateRoomState(context.Background(), nil, InRoom(nil, 300), "") == nil {
		t.Fatal("nil publisher accepted")
	}
	rdb, pubs := rawRedis(t)
	if InvalidateRoomState(context.Background(), rdb, Scope{}, "") == nil || len(pubs.take()) != 0 {
		t.Fatal("missing room accepted")
	}
}

func TestPersonalRoomInvalidationStaysOnOwnAccount(t *testing.T) {
	rdb, pubs := rawRedis(t)
	h, a := scopeHub(t, rdb, nil, "300")
	same := newClient(h, nil, 7, 2)
	other := newClient(h, nil, 8, 1)
	h.subscribe(same, "user", "7")
	h.subscribe(other, "user", "8")
	h.subscribe(other, "space", "300")
	ac, sc, oc := &recoveryConn{}, &recoveryConn{}, &recoveryConn{}
	a.conn = ac
	same.conn = sc
	other.conn = oc
	if err := InvalidateUserRoomState(context.Background(), rdb, 7, InRoom(nil, 300), "test"); err != nil {
		t.Fatal(err)
	}
	messages := pubs.take()
	if len(messages) != 1 {
		t.Fatal("missing personal control")
	}
	valid := envelope(t, messages[0])
	for _, change := range []func(*RedisEnvelope){
		func(e *RedisEnvelope) { e.UserID = "8" },
		func(e *RedisEnvelope) { e.SpaceID = "300" },
		func(e *RedisEnvelope) { e.From = 7 },
		func(e *RedisEnvelope) { e.Scoped = false },
		func(e *RedisEnvelope) { e.ScopeRoomID = "" },
		func(e *RedisEnvelope) { e.Subscribe = []string{"300"} },
	} {
		e := valid
		change(&e)
		raw, _ := json.Marshal(e)
		h.handleRedisMessage(&redis.Message{Channel: messages[0].Channel, Payload: string(raw)})
		if ac.closed || sc.closed || oc.closed || len(a.send) > 0 || len(same.send) > 0 || len(other.send) > 0 {
			t.Fatal("invalid personal control reached a client")
		}
	}
	h.handleRedisMessage(messages[0])
	if !ac.closed || !sc.closed || oc.closed || len(a.send) > 0 || len(same.send) > 0 || len(other.send) > 0 {
		t.Fatal("personal reload escaped account or became content")
	}
	if InvalidateUserRoomState(context.Background(), nil, 7, InRoom(nil, 300), "") == nil || InvalidateUserRoomState(context.Background(), rdb, 0, InRoom(nil, 300), "") == nil {
		t.Fatal("invalid publisher or account accepted")
	}
}
