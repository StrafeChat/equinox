package stargate

import (
	"context"
	"errors"
	"net"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/StrafeChat/equinox/internal/modules/auth"
	"github.com/StrafeChat/equinox/internal/safego"
	"github.com/gorilla/websocket"
	"github.com/redis/go-redis/v9"
)

type streamResolver struct {
	revoked atomic.Bool
	calls   atomic.Int32
}

func (r *streamResolver) Resolve(context.Context, string) (*auth.User, *auth.Session, error) {
	r.calls.Add(1)
	if r.revoked.Load() {
		return nil, nil, nil
	}
	return &auth.User{ID: 7, Username: "test"}, &auth.Session{SessionID: 1}, nil
}

func TestEventStreamAdmissionFence(t *testing.T) {
	h := NewHub(nil, "test")
	resolver := &streamResolver{}
	srv := NewServer(ServerConfig{Hub: h, Resolver: resolver})
	req := httptest.NewRequest("GET", "/events", nil)
	req.Header.Set("Authorization", "Bearer aa")
	w := httptest.NewRecorder()
	srv.ServeHTTP(w, req)
	if w.Code != http.StatusServiceUnavailable || resolver.calls.Load() != 0 {
		t.Fatalf("unready admission: status=%d auth calls=%d", w.Code, resolver.calls.Load())
	}
	h.subscriptionConfirmed()
	old, _ := h.admissionEpoch()
	h.Shutdown()
	h.subscriptionConfirmed()
	c := newClient(h, nil, 7, 1)
	if h.registerAtEpoch(c, &old) {
		t.Fatal("authentication spanning a stream gap was accepted")
	}
	current, _ := h.admissionEpoch()
	if !h.registerAtEpoch(c, &current) {
		t.Fatal("fresh admission was refused")
	}
	// No pumps were started for this synthetic socket.
	h.regMu.Lock()
	delete(h.clients, c)
	h.regMu.Unlock()
}

// Authentication can finish after a lost stream has already recovered. It must
// not attach its pre-gap identity to the new subscription epoch.
type heldStreamResolver struct {
	entered chan struct{}
	release chan struct{}
}

func (r *heldStreamResolver) Resolve(ctx context.Context, _ string) (*auth.User, *auth.Session, error) {
	close(r.entered)
	select {
	case <-ctx.Done():
		return nil, nil, ctx.Err()
	case <-r.release:
		return &auth.User{ID: 7}, &auth.Session{SessionID: 1}, nil
	}
}

func TestEventStreamFencesAuthenticationInFlight(t *testing.T) {
	h := NewHub(nil, "test")
	h.subscriptionConfirmed()
	r := &heldStreamResolver{entered: make(chan struct{}), release: make(chan struct{})}
	server := httptest.NewServer(NewServer(ServerConfig{Hub: h, Resolver: r}))
	defer server.Close()
	done := make(chan error, 1)
	safego.Go("stargate-test", func() {
		c, _, err := websocket.DefaultDialer.Dial("ws"+strings.TrimPrefix(server.URL, "http")+"/events", http.Header{"Authorization": []string{"Bearer aa"}})
		if c != nil {
			c.SetReadDeadline(time.Now().Add(2 * time.Second))
			_, _, err = c.ReadMessage()
			c.Close()
		}
		done <- err
	})
	select {
	case <-r.entered:
	case <-time.After(3 * time.Second):
		t.Fatal("authentication not started")
	}
	h.Shutdown()
	h.subscriptionConfirmed()
	close(r.release)
	select {
	case err := <-done:
		if err == nil {
			t.Fatal("stale authentication received a frame")
		}
		var ne net.Error
		if errors.As(err, &ne) && ne.Timeout() {
			t.Fatal("stale admission timed out instead of closing")
		}
	case <-time.After(3 * time.Second):
		t.Fatal("stale admission did not close")
	}
	h.regMu.RLock()
	defer h.regMu.RUnlock()
	if len(h.clients) != 0 {
		t.Fatal("stale socket registered after recovery")
	}
}

// Runs against a test Redis; kills only this test's uniquely named Pub/Sub connection.
// A real TCP disconnect must close the WebSocket, reconnect the stream, and require
// authentication again. Other gateways' connections are untouched.
func TestEventStreamRedisDisconnect(t *testing.T) {
	admin := activityTestRedis(t)
	opts := *admin.Options()
	opts.ClientName = "sgtest-stream-" + time.Now().Format("150405.000000000")
	rdb := redis.NewClient(&opts)
	defer rdb.Close()
	h := NewHub(rdb, "test")
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	h.Run(ctx)
	await := func(what string, pred func() bool) {
		t.Helper()
		deadline := time.Now().Add(5 * time.Second)
		for !pred() {
			if time.Now().After(deadline) {
				t.Fatal(what)
			}
			time.Sleep(5 * time.Millisecond)
		}
	}
	await("subscription not ready", h.Ready)
	epoch, _ := h.admissionEpoch()
	resolver := &streamResolver{}
	server := httptest.NewServer(NewServer(ServerConfig{Hub: h, Resolver: resolver}))
	defer server.Close()
	url := "ws" + strings.TrimPrefix(server.URL, "http") + "/events"
	headers := http.Header{"Authorization": []string{"Bearer aa"}}
	dial := func() *websocket.Conn {
		t.Helper()
		c, _, err := websocket.DefaultDialer.Dial(url, headers)
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { c.Close() })
		c.SetReadDeadline(time.Now().Add(5 * time.Second))
		var frame struct {
			Op int `json:"op"`
		}
		if err := c.ReadJSON(&frame); err != nil || frame.Op != OpReady {
			t.Fatalf("READY: op=%d err=%v", frame.Op, err)
		}
		return c
	}
	old := dial()
	// An idle healthy stream must survive multiple ping intervals.
	time.Sleep(6500 * time.Millisecond)
	if e, ready := h.admissionEpoch(); !ready || e != epoch {
		t.Fatal("idle stream changed epoch")
	}
	list, err := admin.Do(ctx, "CLIENT", "LIST", "TYPE", "PUBSUB").Text()
	if err != nil {
		t.Fatal(err)
	}
	killed := false
	for _, line := range strings.Split(list, "\n") {
		fields := strings.Fields(line)
		var id, name string
		for _, f := range fields {
			if strings.HasPrefix(f, "id=") {
				id = strings.TrimPrefix(f, "id=")
			}
			if strings.HasPrefix(f, "name=") {
				name = strings.TrimPrefix(f, "name=")
			}
		}
		if name == opts.ClientName {
			if err := admin.Do(ctx, "CLIENT", "KILL", "ID", id).Err(); err != nil {
				t.Fatal(err)
			}
			killed = true
		}
	}
	if !killed {
		t.Fatal("test subscription not found")
	}
	old.SetReadDeadline(time.Now().Add(3 * time.Second))
	if _, _, err := old.ReadMessage(); err == nil {
		t.Fatal("old socket survived disconnect")
	} else {
		var ne net.Error
		if errors.As(err, &ne) && ne.Timeout() {
			t.Fatal("old socket timed out instead of closing")
		}
	}
	await("stream did not recover", func() bool { e, r := h.admissionEpoch(); return r && e != epoch })
	fresh := dial()
	fresh.Close()
	resolver.revoked.Store(true)
	c, response, err := websocket.DefaultDialer.Dial(url, headers)
	if c != nil {
		c.Close()
	}
	if err == nil || response == nil || response.StatusCode != http.StatusUnauthorized {
		t.Fatalf("revoked reconnect: response=%v err=%v", response, err)
	}
	if resolver.calls.Load() != 3 {
		t.Fatalf("authentication calls=%d", resolver.calls.Load())
	}
	cancel()
	await("canceled stream stayed ready", func() bool { return !h.Ready() })
}
