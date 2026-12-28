package profilemedia

import (
	"context"
	"strings"
	"time"

	"github.com/gocql/gocql"

	"github.com/StrafeChat/equinox/internal/logger"
	"github.com/StrafeChat/equinox/internal/safego"
)

const buckets = 16

func bucket(owner int64) int { return int((owner ^ (owner >> 22)) & int64(buckets-1)) }

type retired struct {
	key   string
	owner int64
	slot  Slot
}

func (m Manifest) Retire(ctx context.Context, o int64, s Slot, key string) error {
	q := m.DB.Session.Query("INSERT INTO profile_image_retirements (bucket, object_key, owner_id, slot) VALUES (?, ?, ?, ?)", bucket(o), key, o, string(s)).WithContext(ctx).Consistency(gocql.Quorum)
	defer q.Release()
	return q.Exec()
}
func (m Manifest) forgetRetired(ctx context.Context, o int64, key string) error {
	q := m.DB.Session.Query("DELETE FROM profile_image_retirements WHERE bucket = ? AND object_key = ?", bucket(o), key).WithContext(ctx).Consistency(gocql.Quorum)
	defer q.Release()
	return q.Exec()
}
func (m Manifest) page(ctx context.Context, b int, after string) ([]retired, error) {
	q := m.DB.Session.Query("SELECT object_key, owner_id, slot FROM profile_image_retirements WHERE bucket = ? AND object_key > ? LIMIT 32", b, after).WithContext(ctx).Consistency(gocql.Quorum)
	defer q.Release()
	it := q.Iter()
	var out []retired
	var v retired
	for it.Scan(&v.key, &v.owner, &v.slot) {
		out = append(out, v)
	}
	return out, it.Close()
}

// StartRetries drains explicit retirements, not a bucket listing or a guess
// that an upload has outlived its owner. DELETE and both index removals are
// idempotent; another worker or a restart can repeat any interrupted step.
// Cursors move past failing objects so one broken delete cannot starve the rest.
func (s Store) StartRetries(ctx context.Context, m Manifest) {
	if m.DB.Session == nil || strings.TrimSpace(s.Config.BaseURL) == "" || strings.TrimSpace(s.Config.UploadSecret) == "" {
		return
	}
	safego.Go("profilemedia", func() {
		ticker := time.NewTicker(time.Minute)
		defer ticker.Stop()
		var cursors [buckets]string
		for {
			for b := range buckets {
				if ctx.Err() != nil {
					return
				}
				rows, err := m.page(ctx, b, cursors[b])
				if err != nil {
					logger.Err("profilemedia", err, map[string]any{"stage": "retry list"})
					break
				}
				for _, v := range rows {
					if ctx.Err() != nil {
						return
					}
					if v.slot.owns(v.owner, v.key) {
						s.removeRetired(ctx, v.owner, v.slot, v.key)
					}
				}
				if len(rows) < 32 {
					cursors[b] = ""
				} else {
					cursors[b] = rows[len(rows)-1].key
				}
			}
			select {
			case <-ctx.Done():
				return
			case <-ticker.C:
			}
		}
	})
}
