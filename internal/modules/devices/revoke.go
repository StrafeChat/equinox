package devices

import (
	"context"
	"errors"
	"fmt"
	"time"

	"github.com/StrafeChat/equinox/internal/id"
	"github.com/StrafeChat/equinox/internal/logger"
	"github.com/StrafeChat/equinox/internal/stargate"
)

// Revoking a device is for one that was lost or that somebody else holds, so it has to last and it
// has to end that device's access. Deleting its keys did neither: still signed in, it published the
// same ones within a minute, and people went on encrypting to it.
//
// Two things make it last. The device is remembered (revoked_devices), and its id is refused to any
// sign-in from before the revocation. And the session that uses it ends, or it would register under
// a new id. That session is recorded on the device whenever it is used; a device not used since
// recording began has none, and loses its sign-in the first time it names its old id.
//
// Signing in again is the way back, and what the person was told. A current client then sets itself
// up as a new device, so people have to verify it again.

// ErrDeviceRevoked refuses a device that was removed from the account.
var ErrDeviceRevoked = errors.New("this device was removed from the account")

// errSignedOut is ErrDeviceRevoked for a request whose own session was just ended.
var errSignedOut = fmt.Errorf("%w: signed out", ErrDeviceRevoked)

// SetSessionEnder installs what signs out one session. Injected like the password check: this
// package needs the one function, not the auth service.
func (s *Service) SetSessionEnder(fn func(ctx context.Context, userID, sessionID int64) error) {
	s.endSession = fn
}

// after reports whether this sign-in was made after the device was revoked.
func (in SignIn) after(r *RevokedDevice) bool {
	return in.SessionID != 0 && in.CreatedAt.After(r.RevokedAt)
}

// What became of a revoked device's sign-in.
const (
	SessionEnded = "ended"
	// SessionYours: the caller's own, so it stays - a browser retiring an old device of its own.
	SessionYours = "yours"
	// SessionUnknown: not recorded (or it could not be ended). It ends when the device next asks
	// for something under its old id.
	SessionUnknown = "unknown"
)

// RevokeDevice removes a device for good: its keys, its one-time keys and the messages waiting for
// it, then its sign-in. It returns what became of the latter (SessionEnded, ...).
func (s *Service) RevokeDevice(ctx context.Context, userID, deviceID int64, by SignIn) (string, error) {
	d, err := s.repo.GetDeviceKeys(ctx, userID, deviceID)
	if err != nil {
		return "", err
	}
	if d == nil {
		return "", ErrDeviceNotFound
	}
	// The device before its session: once it is remembered as revoked, a session that could not
	// be ended here still ends when the device comes back.
	if err := s.repo.RevokeDeviceKeys(ctx, RevokedDevice{
		UserID: userID, DeviceID: deviceID, RevokedAt: time.Now().UTC(), RevokedBy: by.SessionID,
	}); err != nil {
		return "", err
	}
	outcome, ended := SessionUnknown, int64(0)
	switch {
	case d.SessionID == 0:
	case d.SessionID == by.SessionID:
		outcome = SessionYours
	default:
		if err := s.signOut(ctx, userID, d.SessionID); err != nil {
			logger.Err("devices", err, map[string]any{"user_id": userID, "device_id": deviceID, "step": "end_session"})
			break
		}
		outcome, ended = SessionEnded, d.SessionID
	}
	s.announceRevoked(ctx, userID, deviceID, ended)
	return outcome, nil
}

func (s *Service) signOut(ctx context.Context, userID, sessionID int64) error {
	if s.endSession == nil {
		return errors.New("session ender not wired")
	}
	return s.endSession(ctx, userID, sessionID)
}

// announceRevoked tells the account's sessions. sessionID, when not 0, names one that has ended:
// the gateway closes its connections once they have the event.
func (s *Service) announceRevoked(ctx context.Context, userID, deviceID, sessionID int64) {
	if s.redis == nil || s.cfg == nil {
		return
	}
	data := map[string]interface{}{
		"user_id":   id.Format(userID),
		"device_id": id.Format(deviceID),
	}
	if sessionID != 0 {
		data["session_id"] = id.Format(sessionID)
	}
	stargate.PublishToUser(ctx, s.redis, userID, stargate.DeviceRevokedEvent, data, s.stargateRegion())
}

// admitReturning decides whether a device that is not registered may publish its keys. One nobody
// revoked may: the server removes long-unused devices and can lose them to a restored backup.
func (s *Service) admitReturning(ctx context.Context, userID, deviceID int64, signIn SignIn, in *UploadKeysInput) error {
	gone, err := s.repo.GetRevokedDevice(ctx, userID, deviceID)
	if err != nil || gone == nil {
		return err
	}
	if !signIn.after(gone) {
		return s.refuseRevoked(ctx, gone, signIn)
	}
	if in.IfNotRevoked || len(in.DeviceKeys) == 0 {
		return ErrDeviceRevoked
	}
	return s.repo.ForgetRevokedDevice(ctx, userID, deviceID)
}

// refuseRevoked refuses a request made as a revoked device, and ends the sign-in it came with if
// that is from before the revocation. The session that removed the device stays: it is another tab
// of the same browser that has not noticed yet.
func (s *Service) refuseRevoked(ctx context.Context, gone *RevokedDevice, in SignIn) error {
	if in.SessionID == 0 || in.SessionID == gone.RevokedBy || in.after(gone) {
		return ErrDeviceRevoked
	}
	if err := s.signOut(ctx, gone.UserID, in.SessionID); err != nil {
		return err
	}
	s.announceRevoked(ctx, gone.UserID, gone.DeviceID, in.SessionID)
	return errSignedOut
}
