// Command reconcile-messages runs explicit bounded staging sweeps, without room ids.
// Every pass restarts the full scan; no message-id or time watermark skips late writes.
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
	pageSize := flag.Int("page-size", 128, "database rows per page (1..256)")
	maxPages := flag.Int("max-pages", 100, "maximum pages per complete pass (1..10000)")
	passes := flag.Int("passes", 1, "complete sweeps (1..10); each starts from the beginning")
	minAge := flag.Duration("min-age", 30*time.Second, "minimum marker age; grace only, not an ownership lease")
	flag.Parse()
	cfg, err := config.Load()
	if err != nil {
		log.Fatal(err)
	}
	if !cfg.Stargate.MessageRecovery || *pageSize < 1 || *pageSize > 256 || *maxPages < 1 || *maxPages > 10000 || *passes < 1 || *passes > 10 || *minAge < 0 {
		log.Fatal("requires staging REGIONAL_MESSAGE_RECOVERY=true and valid finite scan bounds")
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
	roomRepo := rooms.NewRepository(session)
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Minute)
	defer cancel()
	scanned, cleared := 0, 0
	for pass := 0; pass < *passes; pass++ {
		var cursor []byte
		complete := false
		for page := 0; page < *maxPages; page++ {
			next, n, c, err := messages.GatewayRecoveryPage(ctx, session, cursor, *pageSize, *minAge, time.Now(), func(ctx context.Context, roomID int64) error {
				room, err := roomRepo.GetByID(ctx, roomID)
				if err != nil {
					return err
				}
				if room == nil {
					return fmt.Errorf("recovery room %d no longer exists; marker retained", roomID)
				}
				if cfg.Stargate.RoomPreviewRecovery {
					if _, _, err := rooms.RepairMessagePreview(ctx, session, room.ID); err != nil {
						return err
					}
				}
				return stargate.InvalidateRoomState(ctx, rdb, stargate.InRoom(room.SpaceID, roomID), cfg.Stargate.Region)
			})
			scanned += n
			cleared += c
			if err != nil {
				log.Fatal(err)
			}
			if len(next) == 0 {
				complete = true
				break
			}
			cursor = next
		}
		if !complete {
			log.Fatal("recovery pass hit max-pages; partial progress only, not a completed scan")
		}
	}
	fmt.Printf("scanned=%d cleared=%d passes=%d\n", scanned, cleared, *passes)
}
