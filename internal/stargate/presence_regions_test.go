package stargate

import (
	"context"
	"encoding/json"
	"errors"
	"sync/atomic"
	"testing"
	"time"

	"github.com/redis/go-redis/v9"

	"github.com/StrafeChat/equinox/internal/modules/auth"
)

// Regions with a Redis each: what one knows of a user ends at its own gateways, while the
// online flag is everyone's.

type fakeLeases struct {
	held atomic.Bool
	fail atomic.Bool
}

func (f *fakeLeases) HeldElsewhere(context.Context, int64, string) (bool, error) {
	if f.fail.Load() {
		return false, errors.New("timed out")
	}
	return f.held.Load(), nil
}

func regionNotifier(t *testing.T, online bool) (*DefaultPresenceNotifier, *fakeUsers, *fakeLeases, *atomic.Int32) {
	t.Helper()
	node, _ := testNode(t, false)
	users := &fakeUsers{byID: map[int64]*auth.User{1: {ID: 1, Presence: auth.UserPresence{Online: online, Status: "online"}}}}
	rdb, _ := recordingRedis(t)
	p := NewDefaultPresenceNotifier(users, rdb, "us")
	p.SetNodes(node)
	leases, settles := &fakeLeases{}, &atomic.Int32{}
	p.leases = leases
	p.settle = func(context.Context, int64) { settles.Add(1) }
	p.leaseRecheck = 20 * time.Millisecond
	return p, users, leases, settles
}

func isOnline(u *fakeUsers) bool {
	got, _ := u.GetByID(context.Background(), 1)
	return got.Presence.Online
}

func TestLeavingARegionKeepsThoseConnectedToAnother(t *testing.T) {
	p, users, leases, settles := regionNotifier(t, false)
	ctx := context.Background()
	p.OnConnect(ctx, 1)
	leases.held.Store(true)
	p.OnDisconnect(ctx, 1)
	time.Sleep(60 * time.Millisecond) // past the second look
	if !isOnline(users) {
		t.Fatal("changing region left the user offline")
	}
	if settles.Load() != 1 {
		t.Fatalf("settles = %d, want 1", settles.Load())
	}
}

func TestStaleLeaseOnlyDelaysOffline(t *testing.T) {
	p, users, leases, _ := regionNotifier(t, false)
	ctx := context.Background()
	p.OnConnect(ctx, 1)
	leases.held.Store(true)
	p.OnDisconnect(ctx, 1)
	leases.held.Store(false) // the lease lapsed; nobody was there
	waitFor(t, "offline once the lease lapsed", func() bool { return !isOnline(users) })
}

func TestUnreadableLeasesGoOffline(t *testing.T) {
	p, users, leases, _ := regionNotifier(t, false)
	ctx := context.Background()
	p.OnConnect(ctx, 1)
	leases.held.Store(true)
	leases.fail.Store(true)
	p.OnDisconnect(ctx, 1)
	if isOnline(users) {
		t.Fatal("a failed check kept the user online")
	}
}

// A user the registry still has as online (a gateway restart, a quick reconnect) but another
// region recorded offline is put right by connecting.
func TestConnectingRepairsAWrongOffline(t *testing.T) {
	p, users, _, _ := regionNotifier(t, false)
	ctx := context.Background()
	if _, err := p.nodes.Join(ctx, 1); err != nil {
		t.Fatal(err)
	}
	p.OnConnect(ctx, 1)
	if !isOnline(users) {
		t.Fatal("still offline after connecting")
	}
}

func remoteEvent(typ, channelUser, about, status string) *redis.Message {
	raw, _ := json.Marshal(RedisEnvelope{Type: typ, UserID: channelUser, Region: "eu", Data: map[string]any{
		"user_id": about, "presence": map[string]any{"status": status},
	}})
	return &redis.Message{Channel: redisChannel("user", channelUser), Payload: string(raw)}
}

func TestAnotherRegionsOfflineIsCorrected(t *testing.T) {
	users := &fakeUsers{byID: map[int64]*auth.User{1: {ID: 1, Presence: auth.UserPresence{Status: "dnd"}}}}
	rdb, _ := recordingRedis(t)
	h := newActivityHub(t, NewDefaultPresenceNotifier(users, rdb, "us"))

	// Not connected here: the other region's word stands.
	if h.remotePresence(remoteEvent(presenceUpdateEvent, "1", "1", "offline")) {
		t.Fatal("swallowed an offline for a user who is not here")
	}
	c := &Client{userID: 1}
	h.byUser[1] = map[*Client]struct{}{c: {}}
	// A friend's offline on their channel, and their own other statuses, are delivered.
	for _, m := range []*redis.Message{
		remoteEvent(presenceUpdateEvent, "1", "2", "offline"),
		remoteEvent(presenceUpdateEvent, "1", "1", "invisible"),
		remoteEvent("ROOM_CREATE", "1", "1", "offline"),
	} {
		if h.remotePresence(m) {
			t.Fatalf("swallowed %s", m.Payload)
		}
	}
	if isOnline(users) {
		t.Fatal("online too early")
	}
	if !h.remotePresence(remoteEvent(presenceUpdateEvent, "1", "1", "offline")) {
		t.Fatal("told a connected client it is offline")
	}
	waitFor(t, "the user to be online again", func() bool { return isOnline(users) })
	if !h.remotePresence(remoteEvent(presenceSettle, "1", "", "")) {
		t.Fatal("delivered a settle to clients")
	}
}
