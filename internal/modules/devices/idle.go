package devices

import (
	"context"
	"time"

	"github.com/StrafeChat/equinox/internal/cluster"
	"github.com/StrafeChat/equinox/internal/logger"
	"github.com/StrafeChat/equinox/internal/safego"
)

// Devices nobody uses any more (a cleared browser, an old phone, a private window) used to stay
// registered for good, and every new room key was encrypted for and queued to each of them. A
// device not used for the instance's limit (DEVICE_IDLE_DAYS) is removed, with its one-time keys
// and the key messages waiting for it.
//
// Two things have to agree before one goes: the row's last use (updated_at, see noteDeviceUse)
// and a key message that has waited that long uncollected. The second is what makes the rule
// safe for rows from before last use was recorded: a device that still connects empties its
// queue. A device with nothing waiting costs nobody anything and is left alone.
//
// Each account keeps its most recently used device whatever its age. Were it removed, everything
// sent to someone who is away would be encrypted for no one, and no backup could bring it back.
//
// A removed device that does return publishes the same identity again on its next sync (web
// client: ensureServerHasDeviceKeys). What it missed comes from the key backup, which the
// account's other devices filled meanwhile. A device somebody revoked cannot (revoke.go).
const (
	idleSweepEvery = 24 * time.Hour
	idleSweepCheck = time.Hour
)

// noteDeviceUse records that a device collected its messages today, and with which sign-in. Days,
// not times: nothing needs more, and it keeps this to one write per device a day (and one per
// sign-in).
func (s *Service) noteDeviceUse(ctx context.Context, d *DeviceKeys, in SignIn) error {
	today := time.Now().UTC().Truncate(24 * time.Hour)
	at, session := d.UpdatedAt, d.SessionID
	if at.Before(today) {
		at = today
	}
	if in.SessionID != 0 {
		session = in.SessionID
	}
	if at.Equal(d.UpdatedAt) && session == d.SessionID {
		return nil
	}
	return s.repo.TouchDevice(ctx, d.UserID, d.DeviceID, at, session)
}

// StartIdleDeviceSweeper removes unused devices once a day for the process lifetime. days is
// the limit; zero or less keeps every device.
func (s *Service) StartIdleDeviceSweeper(ctx context.Context, days int) {
	if days <= 0 {
		return
	}
	prefix := ""
	if s.cfg != nil {
		prefix = s.cfg.Database.Redis.CachePrefix
	}
	safego.Go("devices", func() {
		timer := time.NewTimer(10 * time.Minute)
		defer timer.Stop()
		for {
			select {
			case <-ctx.Done():
				return
			case <-timer.C:
			}
			// Asked hourly, granted once a day across every replica, so a restart neither
			// repeats the round nor puts it off by a day.
			if cluster.Claim(ctx, s.redis, prefix, "idle-devices", idleSweepEvery) {
				n, err := s.removeIdleDevices(ctx, time.Now().UTC().AddDate(0, 0, -days))
				if err != nil {
					logger.Err("devices", err, map[string]any{"stage": "idle_sweep", "removed": n})
				} else if n > 0 {
					logger.Info("devices", "removed %d devices unused for %d days", n, days)
				}
			}
			timer.Reset(idleSweepCheck)
		}
	})
}

// removeIdleDevices removes the devices unused since cutoff and reports how many. One account's
// failure leaves its devices for the next round and does not stop the others.
func (s *Service) removeIdleDevices(ctx context.Context, cutoff time.Time) (int, error) {
	users, err := s.repo.UsersWithDevicesUnusedSince(ctx, cutoff)
	if err != nil {
		return 0, err
	}
	removed := 0
	var firstErr error
	for _, userID := range users {
		n, err := s.removeIdleDevicesOf(ctx, userID, cutoff)
		removed += n
		if err != nil && firstErr == nil {
			firstErr = err
		}
	}
	return removed, firstErr
}

func (s *Service) removeIdleDevicesOf(ctx context.Context, userID int64, cutoff time.Time) (int, error) {
	all, err := s.repo.ListDeviceKeys(ctx, userID)
	if err != nil {
		return 0, err
	}
	waiting := map[int64]time.Time{}
	for _, d := range all {
		if d.KeysJSON == "" || !d.UpdatedAt.Before(cutoff) {
			continue
		}
		since, ok, err := s.repo.OldestToDeviceMessage(ctx, userID, d.DeviceID)
		if err != nil {
			return 0, err
		}
		if ok {
			waiting[d.DeviceID] = since
		}
	}
	removed := 0
	for _, d := range idleDevices(all, waiting, cutoff) {
		// Goes only if the row is as it was read: a device that came back in between has a
		// newer last use and stays.
		ok, err := s.repo.DeleteDeviceIfUnused(ctx, userID, d.DeviceID, d.UpdatedAt)
		if err != nil {
			return removed, err
		}
		if ok {
			removed++
		}
	}
	return removed, nil
}

// idleDevices picks the devices to remove. waiting holds the age of each device's oldest
// uncollected message.
func idleDevices(all []DeviceKeys, waiting map[int64]time.Time, cutoff time.Time) []DeviceKeys {
	var idle []DeviceKeys
	inUse := false
	for _, d := range all {
		if d.KeysJSON == "" {
			continue // registered but never set up: nobody encrypts for it, and it reads nothing
		}
		since, ok := waiting[d.DeviceID]
		if ok && !d.UpdatedAt.IsZero() && d.UpdatedAt.Before(cutoff) && since.Before(cutoff) {
			idle = append(idle, d)
		} else {
			inUse = true
		}
	}
	if inUse || len(idle) == 0 {
		return idle
	}
	// None is in use: keep the latest. A queue starts filling when a device stops collecting, so
	// its oldest message dates the last use for rows from before that was recorded.
	lastUse := func(d DeviceKeys) time.Time {
		if since := waiting[d.DeviceID]; since.After(d.UpdatedAt) {
			return since
		}
		return d.UpdatedAt
	}
	keep := 0
	for i := range idle {
		if lastUse(idle[i]).After(lastUse(idle[keep])) {
			keep = i
		}
	}
	return append(idle[:keep:keep], idle[keep+1:]...)
}
