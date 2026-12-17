package stargate

import (
	"context"
	"errors"
	"github.com/StrafeChat/equinox/internal/safego"
	"net"
	"net/http"
	"net/http/httptest"
	"strconv"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/gorilla/websocket"
)

type periodicRoomAuthorizer struct {
	state     atomic.Int32
	checks    atomic.Int32
	protected string
}

func (a *periodicRoomAuthorizer) CanAccessRoom(ctx context.Context, _ int64, id string) (bool, error) {
	a.checks.Add(1)
	if a.protected != "" && id != a.protected {
		return true, nil
	}
	switch a.state.Load() {
	case 1:
		return false, nil
	case 2:
		return false, errors.New("permission authority unavailable")
	case 3:
		<-ctx.Done()
		return false, ctx.Err()
	case 4:
		panic("permission checker failed")
	}
	return true, nil
}

func TestPeriodicRoomReconciliationWithoutNotification(t *testing.T) {
	for _, tc := range []struct {
		name  string
		state int32
	}{{"revoked", 1}, {"failed", 2}, {"timeout", 3}, {"panic", 4}} {
		t.Run(tc.name, func(t *testing.T) {
			a := &periodicRoomAuthorizer{}
			h := NewHubWithConfig(HubConfig{Authorizer: a})
			h.subscriptionConfirmed()
			srv := NewServer(ServerConfig{Hub: h, Resolver: &revalidationResolver{}, RecheckRooms: true})
			srv.recheckInterval = 20 * time.Millisecond
			srv.recheckTimeout = 30 * time.Millisecond
			server := httptest.NewServer(srv)
			defer server.Close()
			c, _, err := websocket.DefaultDialer.Dial("ws"+strings.TrimPrefix(server.URL, "http")+"/events", http.Header{"Authorization": []string{"Bearer aa"}})
			if err != nil {
				t.Fatal(err)
			}
			defer c.Close()
			c.SetReadDeadline(time.Now().Add(2 * time.Second))
			var frame struct {
				Op int `json:"op"`
			}
			if err := c.ReadJSON(&frame); err != nil || frame.Op != OpReady {
				t.Fatalf("READY: %+v %v", frame, err)
			}
			if err := c.WriteJSON(map[string]any{"op": OpSubscribe, "d": map[string]any{"space_id": "300"}}); err != nil {
				t.Fatal(err)
			}
			deadline := time.Now().Add(time.Second)
			for a.checks.Load() < 3 {
				if time.Now().After(deadline) {
					t.Fatal("held room was not periodically checked")
				}
				time.Sleep(time.Millisecond)
			}
			a.state.Store(tc.state) // deliberately publish no permission event
			if _, _, err := c.ReadMessage(); err == nil {
				t.Fatal("socket survived refused room access")
			} else {
				var ne net.Error
				if errors.As(err, &ne) && ne.Timeout() {
					t.Fatal("socket timed out instead of closing")
				}
			}
			if !h.Ready() {
				t.Fatal("event stream state changed in no-notification test")
			}
		})
	}
}

type boundedRoomAuthorizer struct {
	active  atomic.Int32
	peak    atomic.Int32
	calls   atomic.Int32
	entered chan struct{}
	release chan struct{}
}

func (a *boundedRoomAuthorizer) CanAccessRoom(ctx context.Context, _ int64, _ string) (bool, error) {
	n := a.active.Add(1)
	defer a.active.Add(-1)
	a.calls.Add(1)
	for peak := a.peak.Load(); n > peak; peak = a.peak.Load() {
		if a.peak.CompareAndSwap(peak, n) {
			break
		}
	}
	a.entered <- struct{}{}
	select {
	case <-a.release:
		return true, nil
	case <-ctx.Done():
		return false, ctx.Err()
	}
}

func TestRoomReconciliationBoundsReads(t *testing.T) {
	for _, tc := range []struct {
		name                     string
		slots, clients, expected int
	}{{"per_socket", 32, 1, 4}, {"shared_budget", 2, 2, 2}} {
		t.Run(tc.name, func(t *testing.T) {
			a := &boundedRoomAuthorizer{entered: make(chan struct{}, 100), release: make(chan struct{})}
			h := NewHubWithConfig(HubConfig{Authorizer: a})
			h.roomRecheckSlots = make(chan struct{}, tc.slots)
			ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
			defer cancel()
			done := make(chan error, tc.clients)
			for j := 0; j < tc.clients; j++ {
				c := newClient(h, nil, int64(j+1), 1)
				for i := 0; i < 20; i++ {
					c.join("space", strconv.Itoa(i+100))
				}
				safego.Go("stargate-test", func() {
					valid, err := h.connectionChannelsValid(ctx, c)
					if !valid && err == nil {
						err = errors.New("healthy pass refused")
					}
					done <- err
				})
			}
			for i := 0; i < tc.expected; i++ {
				select {
				case <-a.entered:
				case <-ctx.Done():
					t.Fatal("checks did not start")
				}
			}
			select {
			case <-a.entered:
				t.Fatal("permission read concurrency exceeded budget")
			case <-time.After(20 * time.Millisecond):
			}
			close(a.release)
			for j := 0; j < tc.clients; j++ {
				select {
				case err := <-done:
					if err != nil {
						t.Fatal(err)
					}
				case <-ctx.Done():
					t.Fatal("healthy checks did not finish")
				}
			}
			if a.peak.Load() > int32(tc.expected) || a.calls.Load() != int32(tc.clients*20) {
				t.Fatalf("peak=%d checks=%d", a.peak.Load(), a.calls.Load())
			}
			if len(h.roomRecheckSlots) != 0 {
				t.Fatal("read slots leaked")
			}
		})
	}
}

func TestRoomReconciliationSharesOneDeadline(t *testing.T) {
	a := &boundedRoomAuthorizer{entered: make(chan struct{}, 100), release: make(chan struct{})}
	h := NewHubWithConfig(HubConfig{Authorizer: a})
	h.roomRecheckSlots = make(chan struct{}, 1)
	c := newClient(h, nil, 7, 1)
	for i := 0; i < 20; i++ {
		c.join("space", strconv.Itoa(i+100))
	}
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Millisecond)
	defer cancel()
	start := time.Now()
	valid, err := h.connectionChannelsValid(ctx, c)
	if valid || !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("deadline: valid=%v err=%v", valid, err)
	}
	if time.Since(start) > 500*time.Millisecond {
		t.Fatal("deadline was applied per room instead of per pass")
	}
	if len(h.roomRecheckSlots) != 0 {
		t.Fatal("slots leaked on timeout")
	}
}

func TestRoomReconciliationIgnoresOvertakenRead(t *testing.T) {
	for _, action := range []string{"grant", "unsubscribe"} {
		t.Run(action, func(t *testing.T) {
			f := newFake(map[string]error{"300": errRefused})
			f.hold = make(chan struct{})
			h, c := reauthHub(t, f, "300")
			ctx, cancel := context.WithTimeout(context.Background(), time.Second)
			defer cancel()
			done := make(chan error, 1)
			safego.Go("stargate-test", func() {
				valid, err := h.connectionChannelsValid(ctx, c)
				if !valid && err == nil {
					err = errors.New("overtaken read refused")
				}
				done <- err
			})
			for f.count("300") == 0 {
				if ctx.Err() != nil {
					t.Fatal("check did not start")
				}
				time.Sleep(time.Millisecond)
			}
			if action == "grant" {
				h.grantTo(c, "300", nil, h.grantSeq.Add(1))
			} else {
				c.leave("space", "300")
			}
			close(f.hold)
			select {
			case err := <-done:
				if err != nil {
					t.Fatal(err)
				}
			case <-ctx.Done():
				t.Fatal("overtaken check did not finish")
			}
		})
	}
}

func TestRoomReconciliationDefaultIsOff(t *testing.T) {
	a := &periodicRoomAuthorizer{}
	h := NewHubWithConfig(HubConfig{Authorizer: a})
	h.subscriptionConfirmed()
	resolver := &revalidationResolver{}
	srv := NewServer(ServerConfig{Hub: h, Resolver: resolver})
	srv.recheckInterval = 10 * time.Millisecond
	server := httptest.NewServer(srv)
	defer server.Close()
	c, _, err := websocket.DefaultDialer.Dial("ws"+strings.TrimPrefix(server.URL, "http")+"/events", http.Header{"Authorization": []string{"Bearer aa"}})
	if err != nil {
		t.Fatal(err)
	}
	defer c.Close()
	c.SetReadDeadline(time.Now().Add(time.Second))
	var frame struct {
		Op int `json:"op"`
	}
	if err := c.ReadJSON(&frame); err != nil || frame.Op != OpReady {
		t.Fatalf("READY: %+v %v", frame, err)
	}
	c.WriteJSON(map[string]any{"op": OpSubscribe, "d": map[string]any{"space_id": "300"}})
	deadline := time.Now().Add(time.Second)
	for a.checks.Load() < 1 || resolver.checks.Load() < 5 {
		if time.Now().After(deadline) {
			t.Fatal("credential checks did not run")
		}
		time.Sleep(time.Millisecond)
	}
	if a.checks.Load() != 1 {
		t.Fatal("room checks enabled without opting in")
	}
	if err := c.WriteJSON(map[string]any{"op": OpPing}); err != nil {
		t.Fatal(err)
	}
	if err := c.ReadJSON(&frame); err != nil || frame.Op != OpPong {
		t.Fatalf("default socket not healthy: %+v %v", frame, err)
	}
}

func TestRoomReconciliationDoesNotCloseUnrelatedSocket(t *testing.T) {
	a := &periodicRoomAuthorizer{protected: "300"}
	h := NewHubWithConfig(HubConfig{Authorizer: a})
	h.subscriptionConfirmed()
	srv := NewServer(ServerConfig{Hub: h, Resolver: &revalidationResolver{}, RecheckRooms: true})
	srv.recheckInterval = 20 * time.Millisecond
	server := httptest.NewServer(srv)
	defer server.Close()
	connect := func(room string) *websocket.Conn {
		t.Helper()
		c, _, err := websocket.DefaultDialer.Dial("ws"+strings.TrimPrefix(server.URL, "http")+"/events", http.Header{"Authorization": []string{"Bearer aa"}})
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { c.Close() })
		c.SetReadDeadline(time.Now().Add(time.Second))
		var f struct {
			Op int `json:"op"`
		}
		if err := c.ReadJSON(&f); err != nil || f.Op != OpReady {
			t.Fatal("READY failed")
		}
		if err := c.WriteJSON(map[string]any{"op": OpSubscribe, "d": map[string]any{"space_id": room}}); err != nil {
			t.Fatal(err)
		}
		return c
	}
	affected, other := connect("300"), connect("301")
	deadline := time.Now().Add(time.Second)
	for {
		h.subMu.RLock()
		both := len(h.subs[redisChannel("space", "300")]) == 1 && len(h.subs[redisChannel("space", "301")]) == 1
		h.subMu.RUnlock()
		if both {
			break
		}
		if time.Now().After(deadline) {
			t.Fatal("subscriptions not established")
		}
		time.Sleep(time.Millisecond)
	}
	a.state.Store(1)
	if _, _, err := affected.ReadMessage(); err == nil {
		t.Fatal("affected socket survived")
	} else {
		var ne net.Error
		if errors.As(err, &ne) && ne.Timeout() {
			t.Fatal("affected socket timed out instead of closing")
		}
	}
	if err := other.WriteJSON(map[string]any{"op": OpPing}); err != nil {
		t.Fatal(err)
	}
	var f struct {
		Op int `json:"op"`
	}
	if err := other.ReadJSON(&f); err != nil || f.Op != OpPong {
		t.Fatalf("unrelated socket closed: %+v %v", f, err)
	}
}

type failedReadyProvider struct{}

func (failedReadyProvider) GetReadyData(context.Context, int64) (*ReadyData, error) {
	return nil, errors.New("permission authority unavailable")
}

func TestReadyAuthorityFailureRequiresReconnect(t *testing.T) {
	h := NewHub(nil, "test")
	h.subscriptionConfirmed()
	server := httptest.NewServer(NewServer(ServerConfig{Hub: h, Resolver: &revalidationResolver{}, ReadyDataProvider: failedReadyProvider{}}))
	defer server.Close()
	c, _, err := websocket.DefaultDialer.Dial("ws"+strings.TrimPrefix(server.URL, "http")+"/events", http.Header{"Authorization": []string{"Bearer aa"}})
	if err != nil {
		t.Fatal(err)
	}
	defer c.Close()
	c.SetReadDeadline(time.Now().Add(time.Second))
	if _, _, err := c.ReadMessage(); err == nil {
		t.Fatal("authority failure emitted a misleading READY")
	} else {
		var ne net.Error
		if errors.As(err, &ne) && ne.Timeout() {
			t.Fatal("failed READY did not close")
		}
	}
	deadline := time.Now().Add(time.Second)
	for h.connectionsFor(7) != 0 {
		if time.Now().After(deadline) {
			t.Fatal("failed READY leaked a connection slot")
		}
		time.Sleep(time.Millisecond)
	}
}
