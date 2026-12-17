package auth

import (
	"context"
	"encoding/json"
	"errors"
	"github.com/StrafeChat/equinox/internal/config"
	"github.com/StrafeChat/equinox/internal/redistest"
	"testing"
	"time"
)

type canonicalSessions struct {
	SessionRepository
	live *Session
	err  error
}

func (r *canonicalSessions) GetByUserSession(context.Context, int64, int64) (*Session, error) {
	return r.live, r.err
}

func TestSessionCacheCannotOverrideCanonicalState(t *testing.T) {
	now := time.Now().UTC()
	stale := Session{UserID: 7, SessionID: 9, TokenHash: "token", ExpiresAt: now.Add(time.Hour)}
	for _, name := range []string{"revoked", "deleted", "replaced", "unavailable", "renewed", "expired", "wrong_account", "wrong_session"} {
		t.Run(name, func(t *testing.T) {
			rdb, mem := redistest.New()
			t.Cleanup(func() { rdb.Close() })
			live := stale
			backing := &canonicalSessions{live: &live}
			switch name {
			case "revoked":
				live.RevokedAt = now
			case "deleted":
				backing.live = nil
			case "replaced":
				live.TokenHash = "different"
			case "unavailable":
				backing.err = errors.New("database unavailable")
			case "expired":
				live.ExpiresAt = now.Add(-time.Hour)
			case "wrong_account":
				live.UserID = 99
			case "wrong_session":
				live.SessionID = 99
			case "renewed":
				live.ExpiresAt = now.Add(2 * time.Hour)
			}
			cfg := &config.Config{}
			cfg.Database.Redis.CacheEnabled = true
			repo := NewCachedSessionRepository(backing, rdb, cfg)
			raw, _ := json.Marshal(stale)
			mem.SetString("session:token", string(raw))
			got, err := repo.GetByTokenHash(context.Background(), "token")
			if name == "unavailable" {
				if err == nil || got != nil {
					t.Fatalf("cache hid failed authority read: %+v %v", got, err)
				}
				return
			}
			if err != nil {
				t.Fatal(err)
			}
			switch name {
			case "revoked":
				if got != nil && got.RevokedAt.IsZero() {
					t.Fatal("cache revived revoked session")
				}
			case "deleted", "replaced", "expired", "wrong_account", "wrong_session":
				if got != nil {
					t.Fatalf("cache revived missing/mismatched session: %+v", got)
				}
			case "renewed":
				if got == nil || !got.ExpiresAt.Equal(live.ExpiresAt) {
					t.Fatal("stale cache expiry won over canonical state")
				}
			}
		})
	}
}
