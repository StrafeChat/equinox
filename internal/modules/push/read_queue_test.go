package push

import (
	"context"
	"errors"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/StrafeChat/equinox/internal/safego"
	"github.com/redis/go-redis/v9"
)

func TestReadEnqueueRetainsMarkerOnStreamFailure(t *testing.T) {
	rdb := testRedis(t)
	ctx := context.Background()
	if err := rdb.Set(ctx, sentKey(2, 9), "1", time.Hour).Err(); err != nil {
		t.Fatal(err)
	}
	if err := rdb.Set(ctx, streamKey, "wrong stream type", 0).Err(); err != nil {
		t.Fatal(err)
	}
	if err := EnqueueRead(ctx, rdb, 2, 9, 1, 0, 2133927402211270656); err == nil {
		t.Fatal("queue failure reported success")
	}
	if n, err := rdb.Exists(ctx, sentKey(2, 9)).Result(); err != nil || n != 1 {
		t.Fatal("failed queue consumed the retry marker", err)
	}
	rdb.Del(ctx, streamKey)
	if err := EnqueueRead(ctx, rdb, 2, 9, 1, 0, 2133927402211270656); err != nil {
		t.Fatal(err)
	}
	jobs := readJobs(t, rdb)
	if len(jobs) != 1 || jobs[0].ReadTo != 2133927402211270656 || jobs[0].T != TypeRead || jobs[0].Message != nil {
		t.Fatalf("cleanup lost exact cursor or carried content: %+v", jobs)
	}
	if n, err := rdb.Exists(ctx, sentKey(2, 9)).Result(); err != nil || n != 0 {
		t.Fatal("successful queue did not consume marker", err)
	}
	if err := EnqueueRead(ctx, rdb, 2, 9, 1, 0, 2133927402211270656); err != nil {
		t.Fatal(err)
	}
	if len(readJobs(t, rdb)) != 0 {
		t.Fatal("retry duplicated cleanup")
	}
}

type loseReadResponse struct{ lost atomic.Bool }

func (h *loseReadResponse) DialHook(next redis.DialHook) redis.DialHook { return next }
func (h *loseReadResponse) ProcessPipelineHook(next redis.ProcessPipelineHook) redis.ProcessPipelineHook {
	return next
}
func (h *loseReadResponse) ProcessHook(next redis.ProcessHook) redis.ProcessHook {
	return func(ctx context.Context, cmd redis.Cmder) error {
		err := next(ctx, cmd)
		if err == nil && (cmd.Name() == "eval" || cmd.Name() == "evalsha") && h.lost.CompareAndSwap(false, true) {
			err = errors.New("simulated lost response after Redis committed read enqueue")
			cmd.SetErr(err)
		}
		return err
	}
}
func TestReadEnqueueRetryAfterLostResponse(t *testing.T) {
	rdb := testRedis(t)
	ctx := context.Background()
	rdb.Set(ctx, sentKey(2, 9), "1", time.Hour)
	hook := &loseReadResponse{}
	rdb.AddHook(hook)
	if err := EnqueueRead(ctx, rdb, 2, 9, 1, 0, 77); err == nil || !hook.lost.Load() {
		t.Fatal("response-loss fault did not run")
	}
	if err := EnqueueRead(ctx, rdb, 2, 9, 1, 0, 77); err != nil {
		t.Fatal(err)
	}
	jobs := readJobs(t, rdb)
	if len(jobs) != 1 || jobs[0].ReadTo != 77 {
		t.Fatalf("lost response replayed or lost cleanup: %+v", jobs)
	}
	// A later delivery legitimately needs another cleanup, even for the same cursor.
	rdb.Set(ctx, sentKey(2, 9), "1", time.Hour)
	if err := EnqueueRead(ctx, rdb, 2, 9, 1, 0, 78); err != nil {
		t.Fatal(err)
	}
	jobs = readJobs(t, rdb)
	if len(jobs) != 1 || jobs[0].ReadTo != 78 {
		t.Fatal("new delivery was suppressed")
	}
}
func TestReadEnqueueConcurrentProducers(t *testing.T) {
	rdb := testRedis(t)
	ctx := context.Background()
	rdb.Set(ctx, sentKey(2, 9), "1", time.Hour)
	var wg sync.WaitGroup
	errs := make(chan error, 32)
	for range 32 {
		wg.Add(1)
		safego.Go("push-read-test", func() { defer wg.Done(); errs <- EnqueueRead(ctx, rdb, 2, 9, 1, 0, 77) })
	}
	wg.Wait()
	close(errs)
	for err := range errs {
		if err != nil {
			t.Fatal(err)
		}
	}
	jobs := readJobs(t, rdb)
	if len(jobs) != 1 || jobs[0].ReadTo != 77 {
		t.Fatalf("concurrent producers consumed marker incorrectly: %+v", jobs)
	}
}
func TestReadEnqueueInvalidCursorPreservesMarker(t *testing.T) {
	rdb := testRedis(t)
	ctx := context.Background()
	rdb.Set(ctx, sentKey(2, 9), "1", time.Hour)
	if err := EnqueueRead(ctx, rdb, 2, 9, 1, 0, 0); err == nil {
		t.Fatal("invalid cursor accepted")
	}
	if len(readJobs(t, rdb)) != 0 {
		t.Fatal("invalid cleanup queued")
	}
	if n, err := rdb.Exists(ctx, sentKey(2, 9)).Result(); err != nil || n != 1 {
		t.Fatal("invalid cleanup consumed marker", err)
	}
}
