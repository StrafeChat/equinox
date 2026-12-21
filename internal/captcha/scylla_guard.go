package captcha

import (
	"context"
	"time"

	"github.com/StrafeChat/equinox/internal/cluster"
)

const captchaSpentNamespace = "captcha:spent"

type scyllaReplayGuard struct {
	store *cluster.ScyllaAuthState
}

// NewScyllaReplayGuard returns a ReplayGuard backed by durable Scylla SERIAL CAS
// (migration 072) so spent Altcha challenges cannot be replayed across regions.
func NewScyllaReplayGuard(store *cluster.ScyllaAuthState) ReplayGuard {
	return &scyllaReplayGuard{store: store}
}

func (g *scyllaReplayGuard) Consume(ctx context.Context, id string, ttl time.Duration) (bool, error) {
	return g.store.ClaimOnce(ctx, captchaSpentNamespace, id, ttl)
}
