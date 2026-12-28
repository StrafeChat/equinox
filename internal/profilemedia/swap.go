package profilemedia

import (
	"context"
	"errors"
	"fmt"
	"strings"

	"github.com/gocql/gocql"
	"github.com/scylladb/gocqlx/v3"
)

var (
	ErrGone    = errors.New("image owner no longer exists")
	ErrBusy    = errors.New("profile image changed concurrently; retry")
	ErrUnknown = errors.New("image write outcome is unknown")
)

// Swap writes the supplied (caller-constructed) column assignments and returns exactly the
// image values displaced by that write. Only the touched image columns are fenced. A
// plain SELECT-then-UPDATE, even under a process mutex, cannot authorize a DELETE.
// Nullable values matter: old installations have both NULL and empty strings.
func Swap(ctx context.Context, db gocqlx.Session, owner int64, slots []Slot, assign string, args []any) (map[Slot]string, error) {
	if len(slots) == 0 {
		return nil, errors.New("missing image slot")
	}
	table, guard := "users", "username"
	if slots[0] == SpaceIcon || slots[0] == SpaceBanner {
		table, guard = "spaces", "owner_id"
	}
	cols := make([]string, len(slots))
	cond := make([]string, 0, len(slots)+1)
	cond = append(cond, guard+" = ?")
	read := guard
	if table == "users" {
		cond = append(cond, "profile_media_closed = null")
		read += ", profile_media_closed"
	}
	for i, slot := range slots {
		switch slot {
		case Avatar:
			cols[i] = "avatar"
		case Banner, SpaceBanner:
			cols[i] = "banner"
		case SpaceIcon:
			cols[i] = "icon"
		default:
			return nil, errors.New("unknown image slot")
		}
		cond = append(cond, cols[i]+" = ?")
	}
	for attempt := 0; attempt < 5; attempt++ {
		var username *string
		var ownerID *int64
		var dest []any
		if table == "users" {
			dest = append(dest, &username)
		} else {
			dest = append(dest, &ownerID)
		}
		var closed *bool
		if table == "users" {
			dest = append(dest, &closed)
		}
		previous := make([]*string, len(cols))
		for i := range previous {
			dest = append(dest, &previous[i])
		}
		q := db.Session.Query("SELECT "+read+", "+strings.Join(cols, ", ")+" FROM "+table+" WHERE id = ?", owner).WithContext(ctx).Consistency(gocql.Serial)
		err := q.Scan(dest...)
		q.Release()
		if errors.Is(err, gocql.ErrNotFound) {
			return nil, ErrGone
		}
		if err != nil {
			return nil, err
		}
		if closed != nil {
			return nil, ErrGone
		}
		binds := append(append([]any(nil), args...), owner)
		if table == "users" {
			if username == nil || *username == "" {
				return nil, ErrGone
			}
			binds = append(binds, *username)
		} else {
			if ownerID == nil || *ownerID == 0 {
				return nil, ErrGone
			}
			binds = append(binds, *ownerID)
		}
		old := make(map[Slot]string)
		for i, v := range previous {
			if v != nil {
				old[slots[i]] = *v
				binds = append(binds, *v)
			} else {
				binds = append(binds, nil)
			}
		}
		q = db.Session.Query("UPDATE "+table+" SET "+assign+" WHERE id = ? IF "+strings.Join(cond, " AND "), binds...).WithContext(ctx).
			SerialConsistency(gocql.Serial).Consistency(gocql.Quorum).RetryPolicy(&gocql.SimpleRetryPolicy{NumRetries: 0})
		applied, err := q.MapScanCAS(map[string]any{})
		q.Release()
		if err != nil {
			return nil, fmt.Errorf("%w: %w", ErrUnknown, err)
		}
		if applied {
			return old, nil
		}
	}
	return nil, ErrBusy
}

// CloseAccount fences image writes immediately before the final multi-partition
// identity deletion. A retry can repeat it; it never creates a missing user.
func CloseAccount(ctx context.Context, db gocqlx.Session, owner int64) error {
	q := db.Session.Query("UPDATE users SET profile_media_closed = true WHERE id = ? IF EXISTS", owner).WithContext(ctx).SerialConsistency(gocql.Serial).Consistency(gocql.Quorum)
	defer q.Release()
	_, err := q.MapScanCAS(map[string]any{})
	return err
}
