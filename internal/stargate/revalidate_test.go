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
	"github.com/gorilla/websocket"
)

type revalidationResolver struct {
	state  atomic.Int32
	checks atomic.Int32
}

func (r *revalidationResolver) Resolve(ctx context.Context, _ string) (*auth.User, *auth.Session, error) {
	r.checks.Add(1)
	switch r.state.Load() {
	case 1:
		return nil, nil, nil // revoke, without publishing any event
	case 2:
		return nil, nil, errors.New("authority unavailable")
	case 3:
		<-ctx.Done()
		return nil, nil, ctx.Err()
	case 5:
		panic("credential resolver failed")
	case 6:
		return &auth.User{ID: 7}, &auth.Session{UserID: 7, SessionID: 1, ExpiresAt: time.Now().Add(-time.Second)}, nil
	case 4:
		return &auth.User{ID: 99}, &auth.Session{UserID: 99, SessionID: 1, ExpiresAt: time.Now().Add(time.Hour)}, nil
	}
	return &auth.User{ID: 7}, &auth.Session{UserID: 7, SessionID: 1, ExpiresAt: time.Now().Add(time.Hour)}, nil
}
func (r *revalidationResolver) ResolveBot(ctx context.Context, _ string) (*auth.User, error) {
	r.checks.Add(1)
	switch r.state.Load() {
	case 1:
		return nil, nil
	case 2:
		return nil, errors.New("ban authority unavailable")
	case 3:
		<-ctx.Done()
		return nil, ctx.Err()
	case 5:
		panic("bot resolver failed")
	}
	return &auth.User{ID: 7, Bot: true}, nil
}

// No Redis and no notification: changes in the credential authority must still
// reach an already-connected socket, including bots and errors/timeouts.
func TestGatewayRevalidatesWithoutNotification(t *testing.T) {
	for _, tc := range []struct {
		name  string
		state int32
		bot   bool
	}{
		{"revoked", 1, false}, {"unavailable", 2, false}, {"timeout", 3, false}, {"identity_changed", 4, false}, {"expired", 6, false},
		{"bot_revoked", 1, true}, {"bot_authority_unavailable", 2, true}, {"bot_timeout", 3, true}, {"resolver_panic", 5, false}, {"bot_resolver_panic", 5, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			h := NewHub(nil, "test")
			h.subscriptionConfirmed()
			resolver := &revalidationResolver{}
			srv := NewServer(ServerConfig{Hub: h, Resolver: resolver})
			srv.recheckInterval = 20 * time.Millisecond
			srv.recheckTimeout = 30 * time.Millisecond
			httpServer := httptest.NewServer(srv)
			defer httpServer.Close()
			scheme := "Bearer"
			if tc.bot {
				scheme = "Bot"
			}
			c, _, err := websocket.DefaultDialer.Dial("ws"+strings.TrimPrefix(httpServer.URL, "http")+"/events", http.Header{"Authorization": []string{scheme + " aa"}})
			if err != nil {
				t.Fatal(err)
			}
			defer c.Close()
			c.SetReadDeadline(time.Now().Add(2 * time.Second))
			var f struct {
				Op int `json:"op"`
			}
			if err := c.ReadJSON(&f); err != nil || f.Op != OpReady {
				t.Fatalf("READY: %+v %v", f, err)
			}
			deadline := time.Now().Add(2 * time.Second)
			for resolver.checks.Load() < 3 {
				if time.Now().After(deadline) {
					t.Fatal("healthy connection never revalidated")
				}
				time.Sleep(time.Millisecond)
			}
			// Prove healthy rechecks kept the actual registered socket open.
			h.regMu.RLock()
			n := len(h.clients)
			h.regMu.RUnlock()
			if n != 1 {
				t.Fatalf("healthy revalidation dropped socket: %d", n)
			}
			resolver.state.Store(tc.state)
			if _, _, err := c.ReadMessage(); err == nil {
				t.Fatal("refused identity kept its socket")
			} else {
				var ne net.Error
				if errors.As(err, &ne) && ne.Timeout() {
					t.Fatal("socket timed out instead of being closed")
				}
			}
			if !h.Ready() {
				t.Fatal("test changed event-stream readiness instead of reconciling credentials")
			}
		})
	}
}
