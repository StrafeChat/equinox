package stargate

import (
	"context"
	"encoding/json"
	"strconv"

	"github.com/redis/go-redis/v9"

	"github.com/StrafeChat/equinox/internal/cluster"
	"github.com/StrafeChat/equinox/internal/logger"
)

func defaultRegion(region string) string {
	if region == "" {
		return "default"
	}
	return region
}

const publishPipelineBatch = 200

// PublishToUsers publishes the same event to multiple users (e.g. RELATIONSHIP_ADD to both parties)
// using chunked Redis pipelines instead of serial round-trips.
func PublishToUsers(ctx context.Context, rdb *redis.Client, userIDs []int64, eventType string, data interface{}, region string) {
	if rdb == nil || len(userIDs) == 0 {
		return
	}
	if len(userIDs) == 1 {
		PublishToUser(ctx, rdb, userIDs[0], eventType, data, region)
		return
	}
	region = defaultRegion(region)
	bus := cluster.ScyllaEventBusAuthority()
	for start := 0; start < len(userIDs); start += publishPipelineBatch {
		end := min(start+publishPipelineBatch, len(userIDs))
		pipe := rdb.Pipeline()
		type busItem struct {
			ch  string
			raw []byte
		}
		var busItems []busItem
		for _, uid := range userIDs[start:end] {
			uidStr := strconv.FormatInt(uid, 10)
			raw, err := json.Marshal(RedisEnvelope{
				Type:   eventType,
				UserID: uidStr,
				From:   0,
				Data:   data,
				Region: region,
			})
			if err != nil {
				continue
			}
			ch := redisChannel("user", uidStr)
			pipe.Publish(ctx, ch, raw)
			if bus != nil {
				busItems = append(busItems, busItem{ch: ch, raw: raw})
			}
		}
		if _, err := pipe.Exec(ctx); err != nil {
			logger.Err("stargate", err, map[string]any{"event": eventType, "batch": end - start})
			continue
		}
		for _, item := range busItems {
			if _, err := bus.Publish(ctx, item.ch, item.raw, region); err != nil {
				logger.Err("stargate", err, map[string]any{"channel": item.ch, "event": eventType, "bus": "scylla"})
			}
		}
	}
}

// PublishToSpace sends an event to a room/space WebSocket channel.
// Clients subscribed to space:{room_id} receive it.
func PublishToSpace(ctx context.Context, redis *redis.Client, roomID int64, eventType string, data interface{}, region string) {
	region = defaultRegion(region)
	env := RedisEnvelope{
		Type:    eventType,
		SpaceID: strconv.FormatInt(roomID, 10),
		From:    0,
		Data:    data,
		Region:  region,
	}
	raw, err := json.Marshal(env)
	if err != nil {
		return
	}
	ch := redisChannel("space", strconv.FormatInt(roomID, 10))
	if err := redis.Publish(ctx, ch, raw).Err(); err != nil {
		logger.Err("stargate", err, map[string]any{"channel": ch, "event": eventType})
		return
	}
	if bus := cluster.ScyllaEventBusAuthority(); bus != nil {
		if _, err := bus.Publish(ctx, ch, raw, region); err != nil {
			logger.Err("stargate", err, map[string]any{"channel": ch, "event": eventType, "bus": "scylla"})
		}
	}
}

// PublishToUser sends an event to a user's WebSocket channel.
// Recipients must be subscribed to user:{their_id} to receive.
func PublishToUser(ctx context.Context, redis *redis.Client, userID int64, eventType string, data interface{}, region string) {
	region = defaultRegion(region)
	env := RedisEnvelope{
		Type:   eventType,
		UserID: strconv.FormatInt(userID, 10),
		From:   0, // server-originated
		Data:   data,
		Region: region,
	}
	raw, err := json.Marshal(env)
	if err != nil {
		return
	}
	ch := redisChannel("user", strconv.FormatInt(userID, 10))
	if err := redis.Publish(ctx, ch, raw).Err(); err != nil {
		logger.Err("stargate", err, map[string]any{"channel": ch, "event": eventType})
		return
	}
	if bus := cluster.ScyllaEventBusAuthority(); bus != nil {
		if _, err := bus.Publish(ctx, ch, raw, region); err != nil {
			logger.Err("stargate", err, map[string]any{"channel": ch, "event": eventType, "bus": "scylla"})
		}
	}
}
