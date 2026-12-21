package stargate

import (
	"context"
	"github.com/gorilla/websocket"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/StrafeChat/equinox/internal/config"
	"github.com/StrafeChat/equinox/internal/modules/auth"
)

func TestAutomaticIdleAcrossNodes(t *testing.T) {
	n, _ := testNode(t, false)
	other, _ := sibling(t, n, false)
	ctx := context.Background()
	s := NewAutomaticIdleStore(n.rdb, activityTestPrefix)
	acquire := func(node *NodeRegistry) {
		t.Helper()
		if ok, err := node.AcquireConn(ctx, 1, 10); err != nil || !ok {
			t.Fatalf("acquire: %v %v", ok, err)
		}
		node.Join(ctx, 1)
	}
	update := func(node *NodeRegistry, conn int64, state string, wantChange bool) {
		t.Helper()
		changed, err := s.update(ctx, 1, conn, node.Node(), state)
		if err != nil || changed != wantChange {
			t.Fatalf("%s: changed=%v err=%v, want %v", state, changed, err, wantChange)
		}
	}
	check := func(want bool) {
		t.Helper()
		idle, err := s.Read(ctx, []int64{1, 1, 2})
		if err != nil || idle[1] != want || idle[2] {
			t.Fatalf("read: %v, %v, want %v", idle, err, want)
		}
	}
	acquire(n)
	acquire(other)
	update(n, 11, "idle", false)
	check(false) // A second, unreported/older connection is active.
	update(other, 22, "idle", true)
	check(true)
	update(n, 11, "active", true)
	check(false)
	update(n, 11, "idle", true)
	check(true)
	update(n, 11, "idle", false) // Keepalive is not another public presence event.
	if ttl := n.rdb.TTL(ctx, s.keys(1)[0]).Val(); ttl <= 0 || ttl > 12*time.Hour {
		t.Fatalf("bad idle TTL: %v", ttl)
	}
	acquire(n) // A new connection immediately counts as active, even before its first report.
	check(false)
	update(n, 33, "active", true)
	n.ReleaseConn(ctx, 1)
	update(n, 33, "closed", true)
	check(true)
	update(other, 22, "active", true)
	check(false)
	kill(t, other) // The crashed active node cannot hold an idle account online elsewhere.
	check(true)
	if changed, err := s.update(ctx, 1, 0, "", "refresh"); err != nil || !changed {
		t.Fatalf("reap refresh: %v %v", changed, err)
	}
	n.ReleaseConn(ctx, 1)
	update(n, 11, "closed", false)
	if n.rdb.Exists(ctx, s.keys(1)[0]).Val() != 0 {
		t.Fatal("disconnected socket left an idle hash")
	}
}

func TestAutomaticIdleSurfacesAndManualStatuses(t *testing.T) {
	n, _ := testNode(t, false)
	ctx := context.Background()
	s := NewAutomaticIdleStore(n.rdb, activityTestPrefix)
	auth.SetAutomaticIdleReader(s.Read)
	t.Cleanup(func() { auth.SetAutomaticIdleReader(nil) })
	n.AcquireConn(ctx, 1, 10)
	n.Join(ctx, 1)
	s.update(ctx, 1, 1, n.Node(), "idle")
	// A cached user still picks up the current ephemeral flag on each read.
	for _, status := range []string{"online", "idle", "dnd", "invisible"} {
		user := &auth.User{ID: 1, Presence: auth.UserPresence{Online: true, Status: status}}
		// Exercise the real repository enrichment through an exported cached-repo hit.
		cfg := idleCacheConfig()
		raw := `{"id":1,"presence":{"online":true,"status":"` + status + `","custom_status":"focused"}}`
		n.rdb.Set(ctx, activityTestPrefix+"user:1", raw, time.Minute)
		repo := auth.NewCachedUserRepository(nil, n.rdb, cfg)
		got, err := repo.GetByID(ctx, 1)
		if err != nil {
			t.Fatal(err)
		}
		if got.Presence.Status != user.Presence.Status {
			t.Fatal("saved status was changed")
		}
		public := auth.ToPublicPresence(got.Presence, true)
		want := status
		if status == "online" {
			want = "idle"
		}
		if status == "invisible" {
			want = "offline"
		}
		if public.Status != want {
			t.Fatalf("%s: %s, want %s", status, public.Status, want)
		}
		if SelfPresence(ctx, got).CustomStatus != "focused" {
			t.Fatal("custom status was lost")
		}
	}
}

func idleCacheConfig() *config.Config {
	cfg := &config.Config{}
	cfg.Database.Redis.CacheEnabled = true
	cfg.Database.Redis.CachePrefix = activityTestPrefix
	return cfg
}

func TestAutomaticIdleReportsPublishPresence(t *testing.T) {
	n, _ := testNode(t, false)
	ctx := context.Background()
	s := NewAutomaticIdleStore(n.rdb, activityTestPrefix)
	auth.SetAutomaticIdleReader(s.Read)
	t.Cleanup(func() { auth.SetAutomaticIdleReader(nil) })
	cfg := idleCacheConfig()
	cache := func(status string) {
		n.rdb.Set(ctx, activityTestPrefix+"user:1", `{"id":1,"presence":{"online":true,"status":"`+status+`"},"relationships":[2],"spaces":[3]}`, time.Minute)
	}
	cache("online")
	pub, rec := recordingRedis(t)
	notifier := NewDefaultPresenceNotifier(auth.NewCachedUserRepository(nil, n.rdb, cfg), pub, "test")
	h := NewHubWithConfig(HubConfig{Nodes: n, AutomaticIdle: s, PresenceNotifier: notifier})
	n.AcquireConn(ctx, 1, 10)
	n.Join(ctx, 1)
	c := newClient(h, nil, 1, 1)
	c.handleAutomaticIdle(map[string]interface{}{"idle": true})
	self := rec.on("stargate:user:1")
	if len(self) != 1 || self[0].presence["status"] != "idle" {
		t.Fatalf("idle not published: %+v", self)
	}
	if len(rec.on("stargate:space:3")) != 1 {
		t.Fatal("co-members were not notified")
	}
	c.handleAutomaticIdle(map[string]interface{}{"idle": false})
	self = rec.on("stargate:user:1")
	if len(self) != 2 || self[1].presence["status"] != "online" {
		t.Fatal("return did not publish Online")
	}
	for _, status := range []string{"idle", "dnd", "invisible"} {
		cache(status)
		before := len(rec.all())
		c.idle.tokens = 5
		c.handleAutomaticIdle(map[string]interface{}{"idle": true})
		c.handleAutomaticIdle(map[string]interface{}{"idle": false})
		if len(rec.all()) != before {
			t.Fatalf("automatic idle changed or exposed manual %s", status)
		}
	}
	c.handleAutomaticIdle(map[string]interface{}{"idle": "yes"})
	if codes := errorFrames(c); len(codes) != 1 || codes[0] != 4000 {
		t.Fatalf("malformed report accepted: %v", codes)
	}
	n.ReleaseConn(ctx, 1)
	c.closeAutomaticIdle()
	c.handleAutomaticIdle(map[string]interface{}{"idle": true})
	if n.rdb.Exists(ctx, s.keys(1)[0]).Val() != 0 {
		t.Fatal("late report resurrected a closed socket")
	}
}

func TestAutomaticIdleReadyRefreshesPreConnectSnapshot(t *testing.T) {
	n, _ := testNode(t, false)
	ctx := context.Background()
	s := NewAutomaticIdleStore(n.rdb, activityTestPrefix)
	auth.SetAutomaticIdleReader(s.Read)
	t.Cleanup(func() { auth.SetAutomaticIdleReader(nil) })
	n.AcquireConn(ctx, 1, 10)
	n.Join(ctx, 1)
	s.update(ctx, 1, 1, n.Node(), "idle")
	user := &auth.User{ID: 1, Presence: auth.UserPresence{Online: true, Status: "online", AutomaticIdle: true}}
	n.AcquireConn(ctx, 1, 10)
	if got := connectedSelfPresence(ctx, user).Status; got != "online" {
		t.Fatalf("READY kept the pre-connect idle snapshot: %s", got)
	}
	h := NewHubWithConfig(HubConfig{Nodes: n, AutomaticIdle: s})
	c := newClient(h, nil, 1, 1)
	c.idle.idle = true
	c.refreshAutomaticIdle()
	if got := connectedSelfPresence(ctx, user).Status; got != "idle" {
		t.Fatalf("background reconnect flashed Online: %s", got)
	}
}

func TestAutomaticIdleWebSocketHandshakeAndReport(t *testing.T) {
	n, _ := testNode(t, false)
	ctx := context.Background()
	s := NewAutomaticIdleStore(n.rdb, activityTestPrefix)
	auth.SetAutomaticIdleReader(s.Read)
	t.Cleanup(func() { auth.SetAutomaticIdleReader(nil) })
	h := NewHubWithConfig(HubConfig{Nodes: n, AutomaticIdle: s})
	h.subscriptionConfirmed()
	server := httptest.NewServer(NewServer(ServerConfig{Hub: h, Resolver: &revalidationResolver{}}))
	defer server.Close()
	conn, _, err := websocket.DefaultDialer.Dial("ws"+strings.TrimPrefix(server.URL, "http")+"/events?idle=1", http.Header{"Authorization": []string{"Bearer aa"}})
	if err != nil {
		t.Fatal(err)
	}
	defer conn.Close()
	conn.SetReadDeadline(time.Now().Add(3 * time.Second))
	var ready struct {
		Op int `json:"op"`
		D  struct {
			AutomaticIdle bool `json:"automatic_idle"`
			User          struct {
				Presence auth.PublicPresence `json:"presence"`
			} `json:"user"`
		} `json:"d"`
	}
	if err := conn.ReadJSON(&ready); err != nil {
		t.Fatal(err)
	}
	if ready.Op != OpReady || !ready.D.AutomaticIdle || ready.D.User.Presence.Status != "idle" {
		t.Fatalf("background handshake READY: %+v", ready)
	}
	if err := conn.WriteJSON(map[string]any{"op": OpAutomaticIdle, "d": map[string]any{"idle": false}}); err != nil {
		t.Fatal(err)
	}
	conn.WriteJSON(map[string]any{"op": OpPing})
	var pong struct {
		Op int `json:"op"`
	}
	if err := conn.ReadJSON(&pong); err != nil || pong.Op != OpPong {
		t.Fatalf("report rejected: %+v %v", pong, err)
	}
	if flags, err := s.Read(ctx, []int64{7}); err != nil || flags[7] {
		t.Fatalf("active report not applied: %v %v", flags, err)
	}
	conn.Close()
	waitFor(t, "idle connection cleanup", func() bool { return n.rdb.HLen(ctx, n.key(n.Node(), "conns")).Val() == 0 })
}

func TestAutomaticIdleUsesTheRegistryPrefixVerbatim(t *testing.T) {
	rdb := activityTestRedis(t)
	ctx := context.Background()
	n := NewNodeRegistry(rdb, activityTestPrefix+"plain", nil)
	n.heartbeat(ctx)
	n.AcquireConn(ctx, 1, 10)
	s := NewAutomaticIdleStore(rdb, activityTestPrefix+"plain")
	if _, err := s.update(ctx, 1, 1, n.Node(), "idle"); err != nil {
		t.Fatal(err)
	}
	if flags, err := s.Read(ctx, []int64{1}); err != nil || !flags[1] {
		t.Fatalf("non-colon prefix diverged from node registry: %v %v", flags, err)
	}
}
