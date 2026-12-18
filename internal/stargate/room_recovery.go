package stargate

import (
	"context"
	"errors"
	"github.com/StrafeChat/equinox/internal/id"
	"github.com/redis/go-redis/v9"
)

const roomStateInvalidate = "ROOM_STATE_INVALIDATE"

// InvalidateRoomState requests canonical reload by closing only subscribed sockets.
// Success means Redis accepted the publication, not a client acknowledgement. This
// internal control must never carry cached message content or grant room access.
func InvalidateRoomState(ctx context.Context, rdb *redis.Client, sc Scope, region string) error {
	if sc.RoomID <= 0 || len(sc.Subscribe) != 0 {
		return errors.New("invalid room recovery scope")
	}
	route := id.Format(sc.RoomID)
	return publishScoped(ctx, rdb, redisChannel("space", route), RedisEnvelope{SpaceID: route}, sc, roomStateInvalidate, nil, region)
}
