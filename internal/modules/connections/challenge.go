package connections

import (
	"context"
	"crypto/rand"
	"encoding/base32"
	"encoding/json"
	"errors"
	"strings"
	"time"

	"github.com/redis/go-redis/v9"
)

// ChallengeTTL is how long a started verification may be finished.
const ChallengeTTL = 30 * time.Minute

// Challenge is a verification in progress. It lives in Redis only, for ChallengeTTL: the token
// to publish for a proof provider, or an OAuth round trip's state, PKCE verifier and (AT
// Protocol) DPoP key and endpoints.
type Challenge struct {
	ID         string `json:"id"`
	UserID     int64  `json:"user_id"`
	Provider   string `json:"provider"`
	Identifier string `json:"identifier,omitempty"`
	// Token is the proof to publish (proof providers).
	Token string `json:"token,omitempty"`
	// OAuth.
	State    string `json:"state,omitempty"`
	Verifier string `json:"verifier,omitempty"`
	// AT Protocol: the account resolved from the handle, its authorization server and the
	// DPoP key bound to this round trip (a P-256 private key, JWK `d` with `x` and `y`).
	DID           string `json:"did,omitempty"`
	Issuer        string `json:"issuer,omitempty"`
	TokenEndpoint string `json:"token_endpoint,omitempty"`
	DPoPD         string `json:"dpop_d,omitempty"`
	DPoPX         string `json:"dpop_x,omitempty"`
	DPoPY         string `json:"dpop_y,omitempty"`
	DPoPNonce     string `json:"dpop_nonce,omitempty"`
	CreatedAt     int64  `json:"created_at"`
}

var b32 = base32.StdEncoding.WithPadding(base32.NoPadding)

// randomToken is n random bytes, base32, lower case: easy to read out and to type.
func randomToken(n int) string {
	b := make([]byte, n)
	if _, err := rand.Read(b); err != nil {
		panic(err) // crypto/rand never fails on supported platforms
	}
	return strings.ToLower(b32.EncodeToString(b))
}

// challengeStore keeps challenges in Redis.
type challengeStore struct {
	rdb    *redis.Client
	prefix string
}

func (s challengeStore) key(id string) string      { return s.prefix + "conn:ch:" + id }
func (s challengeStore) stateKey(st string) string { return s.prefix + "conn:state:" + st }

func (s challengeStore) put(ctx context.Context, ch *Challenge) error {
	raw, err := json.Marshal(ch)
	if err != nil {
		return err
	}
	pipe := s.rdb.TxPipeline()
	pipe.Set(ctx, s.key(ch.ID), raw, ChallengeTTL)
	if ch.State != "" {
		pipe.Set(ctx, s.stateKey(ch.State), ch.ID, ChallengeTTL)
	}
	_, err = pipe.Exec(ctx)
	return err
}

func (s challengeStore) get(ctx context.Context, id string) (*Challenge, error) {
	raw, err := s.rdb.Get(ctx, s.key(id)).Bytes()
	if errors.Is(err, redis.Nil) {
		return nil, ErrChallengeExpired
	}
	if err != nil {
		return nil, err
	}
	var ch Challenge
	if err := json.Unmarshal(raw, &ch); err != nil {
		return nil, ErrChallengeExpired
	}
	return &ch, nil
}

// byState takes the challenge of an OAuth callback: once only, so a replayed callback finds
// nothing.
func (s challengeStore) byState(ctx context.Context, state string) (*Challenge, error) {
	if state == "" {
		return nil, ErrChallengeExpired
	}
	// GET and DEL in one transaction: a second callback with the same state finds nothing.
	pipe := s.rdb.TxPipeline()
	got := pipe.Get(ctx, s.stateKey(state))
	pipe.Del(ctx, s.stateKey(state))
	_, _ = pipe.Exec(ctx)
	id, err := got.Result()
	if errors.Is(err, redis.Nil) {
		return nil, ErrChallengeExpired
	}
	if err != nil {
		return nil, err
	}
	ch, err := s.get(ctx, id)
	if err != nil {
		return nil, err
	}
	s.rdb.Del(ctx, s.key(id))
	return ch, nil
}

func (s challengeStore) drop(ctx context.Context, id string) {
	s.rdb.Del(ctx, s.key(id))
}
