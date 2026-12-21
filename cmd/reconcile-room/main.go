// Command reconcile-room is an explicitly bounded, staging-only message notification
// recovery pass. It uses the ordinary Scylla consistency and scoped Redis publisher.
package main

import (
	"context"
	"flag"
	"fmt"
	"github.com/StrafeChat/equinox/internal/cluster"
	"github.com/StrafeChat/equinox/internal/config"
	"github.com/StrafeChat/equinox/internal/db"
	"github.com/StrafeChat/equinox/internal/modules/messages"
	"github.com/StrafeChat/equinox/internal/modules/rooms"
	"github.com/StrafeChat/equinox/internal/stargate"
	"log"
	"time"
)

func main() {
	roomID := flag.Int64("room", 0, "explicit room id (required)")
	maxRows := flag.Int("max-rows", 1000, "maximum partition rows including deleted rows (1..10000)")
	flag.Parse()
	cfg, err := config.Load()
	if err != nil {
		log.Fatal(err)
	}
	if !cfg.Stargate.MessageRecovery || *roomID <= 0 {
		log.Fatal("requires REGIONAL_MESSAGE_RECOVERY=true and an explicit -room; staging only")
	}
	session, err := db.NewScylla(cfg.Database.Scylla)
	if err != nil {
		log.Fatal(err)
	}
	defer session.Close()
	if cfg.App.ScyllaEventBus {
		cluster.SetScyllaEventBusAuthority(session)
	}
	rdb := db.NewRedis(cfg.Database.Redis)
	defer rdb.Close()
	ctx, cancel := context.WithTimeout(context.Background(), time.Minute)
	defer cancel()
	room, err := rooms.NewRepository(session).GetByID(ctx, *roomID)
	if err != nil {
		log.Fatal(err)
	}
	if room == nil {
		log.Fatal("room not found")
	}
	count, err := messages.ReconcileGatewayRoom(ctx, session, *roomID, *maxRows, func() error {
		if cfg.Stargate.RoomPreviewRecovery {
			if _, _, err := rooms.RepairMessagePreview(ctx, session, room.ID); err != nil {
				return err
			}
		}
		return stargate.InvalidateRoomState(ctx, rdb, stargate.InRoom(room.SpaceID, *roomID), cfg.Stargate.Region)
	})
	if err != nil {
		log.Fatal(err)
	}
	fmt.Printf("cleared=%d\n", count)
}
