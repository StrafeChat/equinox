package devices

import (
	"context"
	"encoding/json"
	"errors"
	"testing"
	"time"
)

// memRepo keeps devices in maps: enough of Repository for the revocation rules. Anything else
// panics on the nil interface.
type memRepo struct {
	Repository
	devices map[int64]DeviceKeys
	revoked map[int64]RevokedDevice
	// onUpsert runs after a device was stored, to put something in between.
	onUpsert func()
}

func newMemRepo() *memRepo {
	return &memRepo{devices: map[int64]DeviceKeys{}, revoked: map[int64]RevokedDevice{}}
}

func (r *memRepo) UpsertDeviceKeys(_ context.Context, userID, deviceID int64, keys string, session int64) error {
	if session == 0 {
		session = r.devices[deviceID].SessionID
	}
	r.devices[deviceID] = DeviceKeys{UserID: userID, DeviceID: deviceID, KeysJSON: keys, SessionID: session}
	if r.onUpsert != nil {
		r.onUpsert()
	}
	return nil
}

func (r *memRepo) GetDeviceKeys(_ context.Context, _, deviceID int64) (*DeviceKeys, error) {
	if d, ok := r.devices[deviceID]; ok {
		return &d, nil
	}
	return nil, nil
}

func (r *memRepo) ListDeviceKeys(context.Context, int64) ([]DeviceKeys, error) {
	var out []DeviceKeys
	for _, d := range r.devices {
		out = append(out, d)
	}
	return out, nil
}

func (r *memRepo) DeleteDeviceKeys(_ context.Context, _, deviceID int64) error {
	delete(r.devices, deviceID)
	return nil
}

func (r *memRepo) TouchDevice(_ context.Context, _, deviceID int64, at time.Time, session int64) error {
	if d, ok := r.devices[deviceID]; ok {
		d.UpdatedAt, d.SessionID = at, session
		r.devices[deviceID] = d
	}
	return nil
}

func (r *memRepo) RevokeDeviceKeys(_ context.Context, d RevokedDevice) error {
	delete(r.devices, d.DeviceID)
	r.revoked[d.DeviceID] = d
	return nil
}

func (r *memRepo) GetRevokedDevice(_ context.Context, _, deviceID int64) (*RevokedDevice, error) {
	if d, ok := r.revoked[deviceID]; ok {
		return &d, nil
	}
	return nil, nil
}

func (r *memRepo) ListRevokedDevices(context.Context, int64) ([]RevokedDevice, error) {
	var out []RevokedDevice
	for _, d := range r.revoked {
		out = append(out, d)
	}
	return out, nil
}

func (r *memRepo) ForgetRevokedDevice(_ context.Context, _, deviceID int64) error {
	delete(r.revoked, deviceID)
	return nil
}

func (r *memRepo) TidyOneTimeKeys(context.Context, int64, int64, []string, int) (int, bool, error) {
	return 0, false, nil
}

func (r *memRepo) ListToDeviceMessages(context.Context, int64, int64, int) ([]ToDeviceMessage, error) {
	return nil, nil
}

const (
	owner        = int64(1)
	phone        = int64(10)
	laptop       = int64(11)
	phoneSession = int64(100)
	laptopSess   = int64(101)
)

func signedIn(session int64, ago time.Duration) SignIn {
	return SignIn{SessionID: session, CreatedAt: time.Now().UTC().Add(-ago)}
}

func claimOf(device string) *UploadKeysInput {
	return &UploadKeysInput{DeviceKeys: json.RawMessage(`{"device_id":"` + device + `"}`)}
}

// setup registers a phone and a laptop, each with its own sign-in, and records the sessions ended.
func setup(t *testing.T) (*Service, *memRepo, *[]int64) {
	t.Helper()
	r := newMemRepo()
	ended := &[]int64{}
	s := &Service{repo: r}
	s.SetSessionEnder(func(_ context.Context, user, session int64) error {
		if user != owner {
			t.Errorf("ended a session of user %d", user)
		}
		*ended = append(*ended, session)
		return nil
	})
	r.devices[phone] = DeviceKeys{UserID: owner, DeviceID: phone, KeysJSON: "{}", SessionID: phoneSession}
	r.devices[laptop] = DeviceKeys{UserID: owner, DeviceID: laptop, KeysJSON: "{}", SessionID: laptopSess}
	return s, r, ended
}

func wantEnded(t *testing.T, ended *[]int64, want ...int64) {
	t.Helper()
	if len(*ended) != len(want) {
		t.Fatalf("ended sessions %v, want %v", *ended, want)
	}
	for i, w := range want {
		if (*ended)[i] != w {
			t.Fatalf("ended sessions %v, want %v", *ended, want)
		}
	}
}

func TestRevokingADeviceSignsItOut(t *testing.T) {
	s, r, ended := setup(t)
	got, err := s.RevokeDevice(context.Background(), owner, phone, signedIn(laptopSess, time.Hour))
	if err != nil || got != SessionEnded {
		t.Fatalf("revoke = %q, %v", got, err)
	}
	wantEnded(t, ended, phoneSession)
	if _, ok := r.devices[phone]; ok {
		t.Fatal("the device is still registered")
	}
	if _, ok := r.devices[laptop]; !ok {
		t.Fatal("the other device went too")
	}
}

func TestRevokedDeviceCannotPublishAgain(t *testing.T) {
	s, r, ended := setup(t)
	ctx := context.Background()
	d := r.devices[phone]
	d.SessionID = 0 // from before sessions were recorded
	r.devices[phone] = d
	if got, err := s.RevokeDevice(ctx, owner, phone, signedIn(laptopSess, time.Hour)); err != nil || got != SessionUnknown {
		t.Fatalf("revoke = %q, %v", got, err)
	}
	wantEnded(t, ended)

	_, err := s.UploadKeys(ctx, owner, phone, signedIn(phoneSession, 24*time.Hour), claimOf("10"))
	if !errors.Is(err, errSignedOut) {
		t.Fatalf("publishing again: %v, want signed out", err)
	}
	if _, err := s.PollToDevice(ctx, owner, phone, signedIn(phoneSession, 24*time.Hour)); !errors.Is(err, errSignedOut) {
		t.Fatalf("polling again: %v, want signed out", err)
	}
	wantEnded(t, ended, phoneSession, phoneSession)
	if _, ok := r.devices[phone]; ok {
		t.Fatal("the device came back")
	}
	// One-time keys alone, and a bot (no session to end).
	if _, err := s.UploadKeys(ctx, owner, phone, SignIn{}, claimOf("10")); !errors.Is(err, ErrDeviceRevoked) || errors.Is(err, errSignedOut) {
		t.Fatalf("a bot publishing again: %v", err)
	}
}

func TestRevokingYourOwnOldDeviceKeepsYouSignedIn(t *testing.T) {
	s, r, ended := setup(t)
	ctx := context.Background()
	r.devices[12] = DeviceKeys{UserID: owner, DeviceID: 12, KeysJSON: "{}", SessionID: laptopSess}
	me := signedIn(laptopSess, time.Hour)
	if got, err := s.RevokeDevice(ctx, owner, 12, me); err != nil || got != SessionYours {
		t.Fatalf("revoke = %q, %v", got, err)
	}
	// Another tab of the same browser still has the old device open.
	if _, err := s.UploadKeys(ctx, owner, 12, me, claimOf("12")); !errors.Is(err, ErrDeviceRevoked) || errors.Is(err, errSignedOut) {
		t.Fatalf("the other tab: %v, want refused but signed in", err)
	}
	wantEnded(t, ended)
}

func TestSigningInAgainLetsADeviceBack(t *testing.T) {
	s, r, ended := setup(t)
	ctx := context.Background()
	if _, err := s.RevokeDevice(ctx, owner, phone, signedIn(laptopSess, time.Hour)); err != nil {
		t.Fatal(err)
	}
	fresh := signedIn(102, -time.Minute)

	// A current client asks not to be let back under the old id, and stays signed in.
	in := claimOf("10")
	in.IfNotRevoked = true
	if _, err := s.UploadKeys(ctx, owner, phone, fresh, in); !errors.Is(err, ErrDeviceRevoked) || errors.Is(err, errSignedOut) {
		t.Fatalf("a current client: %v, want refused but signed in", err)
	}
	if _, err := s.PollToDevice(ctx, owner, phone, fresh); err != nil {
		t.Fatalf("polling after signing in again: %v", err)
	}
	// An older one gets its device back, which now belongs to the new sign-in.
	if _, err := s.UploadKeys(ctx, owner, phone, fresh, claimOf("10")); err != nil {
		t.Fatalf("an older client: %v", err)
	}
	if d := r.devices[phone]; d.SessionID != 102 {
		t.Fatalf("the device is recorded with session %d", d.SessionID)
	}
	if list, _ := s.ListDevices(ctx, owner); len(list) != 2 {
		t.Fatalf("%d devices listed, want 2", len(list))
	}
	wantEnded(t, ended, phoneSession)
}

func TestDeviceRevokedWhilePublishing(t *testing.T) {
	s, r, _ := setup(t)
	ctx := context.Background()
	r.onUpsert = func() {
		r.onUpsert = nil
		r.revoked[phone] = RevokedDevice{UserID: owner, DeviceID: phone, RevokedAt: time.Now().UTC(), RevokedBy: laptopSess}
	}
	if _, err := s.UploadKeys(ctx, owner, phone, signedIn(phoneSession, time.Hour), claimOf("10")); !errors.Is(err, errSignedOut) {
		t.Fatalf("upload: %v, want signed out", err)
	}
	if _, ok := r.devices[phone]; ok {
		t.Fatal("the upload brought the device back")
	}

	// Published in another region, unaware of the revocation: the next listing puts it out.
	r.devices[phone] = DeviceKeys{UserID: owner, DeviceID: phone, KeysJSON: "{}"}
	list, err := s.ListDevices(ctx, owner)
	if err != nil || len(list) != 1 || list[0].DeviceID != laptop {
		t.Fatalf("listed %v (%v), want only the laptop", list, err)
	}
	if _, ok := r.devices[phone]; ok {
		t.Fatal("the returned device was not removed")
	}
}

func TestUsingADeviceRecordsItsSignIn(t *testing.T) {
	s, r, _ := setup(t)
	ctx := context.Background()
	if _, err := s.PollToDevice(ctx, owner, phone, signedIn(103, 0)); err != nil {
		t.Fatal(err)
	}
	if d := r.devices[phone]; d.SessionID != 103 {
		t.Fatalf("recorded session %d, want 103", d.SessionID)
	}
	// A failed sign-out does not undo the revocation, and is not reported as one.
	s.SetSessionEnder(func(context.Context, int64, int64) error { return errors.New("down") })
	if got, err := s.RevokeDevice(ctx, owner, phone, signedIn(laptopSess, 0)); err != nil || got != SessionUnknown {
		t.Fatalf("revoke = %q, %v", got, err)
	}
	if _, ok := r.revoked[phone]; !ok {
		t.Fatal("not remembered as revoked")
	}
}

func TestRevokedDevicesLive(t *testing.T) {
	r, _ := scratchRepo(t)
	s := &Service{repo: r}
	ctx := context.Background()
	var ended []int64
	s.SetSessionEnder(func(_ context.Context, _, session int64) error { ended = append(ended, session); return nil })
	old := signedIn(phoneSession, time.Hour)
	if _, err := s.UploadKeys(ctx, owner, phone, old, &UploadKeysInput{
		DeviceKeys:  json.RawMessage(`{"device_id":"10"}`),
		OneTimeKeys: map[string]json.RawMessage{"signed_curve25519:A": json.RawMessage(`{}`)},
	}); err != nil {
		t.Fatal(err)
	}
	if err := r.AddToDeviceMessages(ctx, []ToDeviceMessage{{RecipientUserID: owner, RecipientDeviceID: phone, MessageID: 1, CreatedAt: time.Now()}}); err != nil {
		t.Fatal(err)
	}
	if got, err := s.RevokeDevice(ctx, owner, phone, signedIn(laptopSess, time.Hour)); err != nil || got != SessionEnded || len(ended) != 1 || ended[0] != phoneSession {
		t.Fatalf("revoke = %q, %v; ended %v", got, err, ended)
	}
	if n, _, _ := r.CountOneTimeKeys(ctx, owner, phone); n != 0 {
		t.Errorf("%d one-time keys left", n)
	}
	if msgs, _ := r.ListToDeviceMessages(ctx, owner, phone, 10); len(msgs) != 0 {
		t.Errorf("%d messages still wait", len(msgs))
	}
	if _, err := s.UploadKeys(ctx, owner, phone, old, claimOf("10")); !errors.Is(err, errSignedOut) {
		t.Fatalf("publishing again: %v", err)
	}
	if list, err := s.ListDevices(ctx, owner); err != nil || len(list) != 0 {
		t.Fatalf("listed %v (%v)", list, err)
	}
	if _, err := s.UploadKeys(ctx, owner, phone, signedIn(102, -time.Minute), claimOf("10")); err != nil {
		t.Fatalf("after signing in again: %v", err)
	}
	if d, err := r.GetDeviceKeys(ctx, owner, phone); err != nil || d == nil || d.SessionID != 102 {
		t.Fatalf("stored %+v (%v)", d, err)
	}
	if gone, err := r.GetRevokedDevice(ctx, owner, phone); err != nil || gone != nil {
		t.Fatalf("still remembered as revoked: %+v (%v)", gone, err)
	}
	if _, err := s.RevokeDevice(ctx, owner, phone, SignIn{}); err != nil {
		t.Fatal(err)
	}
	if err := r.ForgetRevokedDevices(ctx, owner); err != nil {
		t.Fatal(err)
	}
	if gone, _ := r.ListRevokedDevices(ctx, owner); len(gone) != 0 {
		t.Fatalf("a deleted account's revocations stay: %v", gone)
	}
}
