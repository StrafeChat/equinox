// Command reconcile-reads runs finite, explicitly invoked staging recovery of
// private read publications. It never rebuilds cursors, mentions or push jobs.
package main

import (
	"context"
	"flag"
	"fmt"
	"log"
	"time"

	"github.com/StrafeChat/equinox/internal/cluster"
	"github.com/StrafeChat/equinox/internal/config"
	"github.com/StrafeChat/equinox/internal/db"
	"github.com/StrafeChat/equinox/internal/modules/rooms"
	"github.com/StrafeChat/equinox/internal/stargate"
)

func main() {
	pageSize := flag.Int("page-size", 128, "database rows per page (1..256)")
	maxPages := flag.Int("max-pages", 100, "maximum pages per complete pass (1..10000)")
	passes := flag.Int("passes", 1, "complete sweeps (1..10); each restarts from beginning")
	minAge := flag.Duration("min-age", 30*time.Second, "minimum marker age; grace only, not ownership lease")
	flag.Parse()
	cfg, err := config.Load()
	if err != nil {
		log.Fatal(err)
	}
	if !cfg.Stargate.RoomPreviewRecovery || !cfg.Stargate.MessageRecovery || *pageSize < 1 || *pageSize > 256 || *maxPages < 1 || *maxPages > 10000 || *passes < 1 || *passes > 10 || *minAge < 0 {
		log.Fatal("requires both regional recovery flags and valid finite scan bounds")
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
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Minute)
	defer cancel()
	scanned, cleared := 0, 0
	for pass := 0; pass < *passes; pass++ {
		var cursor []byte
		complete := false
		for page := 0; page < *maxPages; page++ {
			next, n, c, err := rooms.ReadGatewayRecoveryPage(ctx, session, cursor, *pageSize, *minAge, time.Now(), func(ctx context.Context, userID, roomID int64) error {
				return stargate.InvalidateUserRoomState(ctx, rdb, userID, stargate.InRoom(nil, roomID), cfg.Stargate.Region)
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
			log.Fatal("read recovery hit max-pages; partial progress only, not complete scan")
		}
	}
	fmt.Printf("scanned=%d cleared=%d passes=%d\n", scanned, cleared, *passes)
}
