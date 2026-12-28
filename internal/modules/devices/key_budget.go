package devices

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"strconv"
	"time"

	"github.com/redis/go-redis/v9"
)

// Queries cost one per local target; claims cost one per device we would take a key
// from (including an empty pool). Large rooms are not one budget: distinct target
// accounts have independent allowances. One account’s own devices need no peer budget.
type keyOperation string

const (
	queryBudget     keyOperation = "query"
	claimBudget     keyOperation = "claim"
	keyBudgetWindow              = time.Minute
	// Bound script running time independently of a large room's membership.
	keyBudgetBatch = 128
)

func (op keyOperation) limit() int {
	if op == queryBudget {
		return 12
	}
	return 32
}

var (
	ErrKeyBudgetUnavailable = errors.New("device key budget unavailable")
	ErrKeyBatchTooLarge     = errors.New("too many key lookups for the same target in one request")
	ErrDuplicateKeyClaim    = errors.New("duplicate target device in key claim")
)

type KeyRateLimitError struct{ RetryAfter time.Duration }

func (*KeyRateLimitError) Error() string { return "device key exchange rate limited" }

type keyBudget func(context.Context, int64, keyOperation, map[int64]int) error

func (s *Service) reserveKeyBudget(ctx context.Context, requester int64, op keyOperation, weights map[int64]int) error {
	delete(weights, requester)
	if len(weights) == 0 {
		return nil
	}
	for target, cost := range weights {
		if cost > op.limit() {
			if op != claimBudget {
				return ErrKeyBatchTooLarge
			}
			// A user can legitimately have more devices than the window's nominal
			// allowance. ClaimKeys admits at most one take per distinct device in
			// this request. A large bootstrap batch consumes the entire allowance
			// and can therefore succeed only in a fresh window.
			weights[target] = op.limit()
		}
	}
	if s.budget == nil {
		return ErrKeyBudgetUnavailable
	}
	return s.budget(ctx, requester, op, weights)
}

// KEYS[1] is a short-lived hash for one local account / remote shadow and operation.
// Fields are canonical local target IDs, never addresses, raw FIDs or device IDs.
// Check before charging, and start the fixed window in the same Redis operation.
// Rejected requests do not move the expiry. The result is milliseconds to retry.
var reservePeerKeys = redis.NewScript(`
local limit = tonumber(ARGV[1])
for i = 3, #ARGV, 2 do
    local used = tonumber(redis.call('HGET', KEYS[1], ARGV[i]) or '0')
    if used + tonumber(ARGV[i+1]) > limit then
        return math.max(1, redis.call('PTTL', KEYS[1]))
    end
end
for i = 3, #ARGV, 2 do
    redis.call('HINCRBY', KEYS[1], ARGV[i], ARGV[i+1])
end
if redis.call('PTTL', KEYS[1]) < 0 then redis.call('PEXPIRE', KEYS[1], ARGV[2]) end
return 0`)

func redisKeyBudget(rdb *redis.Client, prefix string) keyBudget {
	return func(ctx context.Context, requester int64, op keyOperation, weights map[int64]int) error {
		if rdb == nil {
			return ErrKeyBudgetUnavailable
		}
		ctx, cancel := context.WithTimeout(ctx, 2*time.Second)
		defer cancel()
		bucket := prefix + "device-key-budget:v1:" + string(op) + ":" + strconv.FormatInt(requester, 10)
		targets := make([]int64, 0, len(weights))
		for target := range weights {
			targets = append(targets, target)
		}
		slices.Sort(targets)
		// In an unusually large batch, earlier chunks may have spent their allowance
		// when a later one refuses. No keys are read, consumed or forwarded in that case.
		for chunk := range slices.Chunk(targets, keyBudgetBatch) {
			args := make([]any, 0, 2+2*len(chunk))
			args = append(args, op.limit(), keyBudgetWindow.Milliseconds())
			for _, target := range chunk {
				args = append(args, target, weights[target])
			}
			wait, err := reservePeerKeys.Run(ctx, rdb, []string{bucket}, args...).Int64()
			if err != nil {
				return fmt.Errorf("%w: %w", ErrKeyBudgetUnavailable, err)
			}
			if wait > 0 {
				return &KeyRateLimitError{RetryAfter: time.Duration(wait) * time.Millisecond}
			}
		}
		return nil
	}
}
