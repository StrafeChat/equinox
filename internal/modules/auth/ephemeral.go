package auth

import (
	"context"
	"time"

	"github.com/StrafeChat/equinox/internal/cluster"
)

const (
	authNSMPending       = "mfa:pending"
	authNSMAttempts      = "mfa:attempts"
	authNSMCeremony      = "mfa:ceremony"
	authNSMTOTPUsed      = "mfa:totp:used"
	authNSMTOTPSetup     = "mfa:totp:setup"
	authNSWebAuthnReg    = "webauthn:reg"
	authNSWebAuthnStepUp = "webauthn:stepup"
	authNSEmailVerify    = "email:verify"
	authNSEmailReset     = "email:reset"
	authNSEmailCool      = "email:cooldown"
	authNSEmailChanged   = "email:changed"
)

// ephemeralStore is the durable Scylla SERIAL backing for single-use auth/security
// state when REGIONAL_SCYLLA_AUTH_STATE=true (satisfied by *cluster.ScyllaAuthState).
type ephemeralStore interface {
	Put(ctx context.Context, namespace, key string, val []byte, ttl time.Duration) error
	Get(ctx context.Context, namespace, key string) ([]byte, bool, error)
	Take(ctx context.Context, namespace, key string) ([]byte, bool, error)
	ClaimOnce(ctx context.Context, namespace, key string, ttl time.Duration) (bool, error)
	Incr(ctx context.Context, namespace, key string, ttl time.Duration) (int64, error)
	Del(ctx context.Context, namespace string, keys ...string) error
}

func (s *service) ephemeral() ephemeralStore {
	if s.authState != nil {
		return s.authState
	}
	if authState := cluster.ScyllaAuthStateAuthority(); authState != nil {
		return authState
	}
	return nil
}
