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
