package endpoints

import (
	"context"
	"encoding/json"
	"strconv"
	"time"

	"github.com/redis/go-redis/v9"
)

// job is one event on its way to an endpoint. A message is only named: what it says is read when
// it is sent, so that one deleted while it waits is never sent and none is kept here.
type job struct {
	ID      int64           `json:"id"`
	Bot     int64           `json:"bot"`
	Event   string          `json:"event"`
	Space   int64           `json:"space,omitempty"`
	Room    int64           `json:"room,omitempty"`
	Message int64           `json:"message,omitempty"`
	Data    json.RawMessage `json:"data,omitempty"`
	At      time.Time       `json:"at"`
	Tries   int             `json:"tries,omitempty"`
}

// queue keeps the events that wait. A claimed one comes back by itself when whoever claimed it
// dies, so an event can arrive twice and is never lost with a process.
type queue interface {
	// push is false when too many wait for the bot already.
	push(ctx context.Context, j *job) (bool, error)
	claim(ctx context.Context, now time.Time, lease time.Duration, most int) ([]*job, error)
	done(ctx context.Context, j *job) error
	later(ctx context.Context, j *job, at time.Time) error
}

// maxWaiting is how many events may wait for one bot.
const maxWaiting = 500

type redisQueue struct {
	rdb  *redis.Client
	keys []string // due (id by time), jobs (id -> job), counts (bot -> waiting)
}

func newQueue(rdb *redis.Client, prefix string) queue {
	return &redisQueue{rdb, []string{prefix + "bot-events:due", prefix + "bot-events:jobs", prefix + "bot-events:waiting"}}
}

var (
	pushScript = redis.NewScript(`
if tonumber(redis.call('HGET', KEYS[3], ARGV[2]) or '0') >= tonumber(ARGV[5]) then return 0 end
redis.call('HINCRBY', KEYS[3], ARGV[2], 1)
redis.call('HSET', KEYS[2], ARGV[1], ARGV[3])
redis.call('ZADD', KEYS[1], ARGV[4], ARGV[1])
return 1`)
	claimScript = redis.NewScript(`
local out = {}
for _, id in ipairs(redis.call('ZRANGEBYSCORE', KEYS[1], '-inf', ARGV[1], 'LIMIT', 0, ARGV[3])) do
  local job = redis.call('HGET', KEYS[2], id)
  if job then
    redis.call('ZADD', KEYS[1], ARGV[2], id)
    out[#out + 1] = job
  else
    redis.call('ZREM', KEYS[1], id)
  end
end
return out`)
	doneScript = redis.NewScript(`
redis.call('ZREM', KEYS[1], ARGV[1])
if redis.call('HDEL', KEYS[2], ARGV[1]) == 1 and redis.call('HINCRBY', KEYS[3], ARGV[2], -1) <= 0 then
  redis.call('HDEL', KEYS[3], ARGV[2])
end
return 1`)
	laterScript = redis.NewScript(`
if redis.call('HEXISTS', KEYS[2], ARGV[1]) == 0 then return 0 end
redis.call('HSET', KEYS[2], ARGV[1], ARGV[2])
redis.call('ZADD', KEYS[1], ARGV[3], ARGV[1])
return 1`)
)

func num(n int64) string { return strconv.FormatInt(n, 10) }

func (q *redisQueue) push(ctx context.Context, j *job) (bool, error) {
	raw, err := json.Marshal(j)
	if err != nil {
		return false, err
	}
	n, err := pushScript.Run(ctx, q.rdb, q.keys, num(j.ID), num(j.Bot), raw, j.At.UnixMilli(), maxWaiting).Int()
	return n == 1, err
}

func (q *redisQueue) claim(ctx context.Context, now time.Time, lease time.Duration, most int) ([]*job, error) {
	raws, err := claimScript.Run(ctx, q.rdb, q.keys, now.UnixMilli(), now.Add(lease).UnixMilli(), most).StringSlice()
	if err != nil {
		return nil, err
	}
	out := make([]*job, 0, len(raws))
	for _, raw := range raws {
		var j job
		if err := json.Unmarshal([]byte(raw), &j); err != nil {
			return out, err
		}
		out = append(out, &j)
	}
	return out, nil
}

func (q *redisQueue) done(ctx context.Context, j *job) error {
	return doneScript.Run(ctx, q.rdb, q.keys, num(j.ID), num(j.Bot)).Err()
}

func (q *redisQueue) later(ctx context.Context, j *job, at time.Time) error {
	raw, err := json.Marshal(j)
	if err != nil {
		return err
	}
	return laterScript.Run(ctx, q.rdb, q.keys, num(j.ID), raw, at.UnixMilli()).Err()
}
