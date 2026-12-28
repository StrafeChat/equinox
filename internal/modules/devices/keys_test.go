package devices

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"sync"
	"testing"
	"time"
)

func admitKeyBudget(context.Context, int64, keyOperation, map[int64]int) error { return nil }

type keyRepo struct {
	Repository
	delay time.Duration
	fail  int64 // this device's claims always fail
	flaky int64 // this one's first two do
	down  bool

	mu    sync.Mutex
	taken map[int64]int
	tried map[int64]int
}

func (r *keyRepo) TakeOneTimeKey(_ context.Context, userID, deviceID int64) (*OneTimeKey, error) {
	time.Sleep(r.delay)
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.tried == nil {
		r.tried = map[int64]int{}
	}
	r.tried[deviceID]++
	if r.down || deviceID == r.fail || deviceID == r.flaky && r.tried[deviceID] < 3 {
		return nil, errors.New("database down")
	}
	r.taken[deviceID]++
	if deviceID%10 == 0 {
		return nil, nil // no keys left
	}
	return &OneTimeKey{KeyID: "signed_curve25519:A", KeyJSON: fmt.Sprintf(`{"key":"%d"}`, deviceID)}, nil
}

func (r *keyRepo) ListDeviceKeys(_ context.Context, userID int64) ([]DeviceKeys, error) {
	return []DeviceKeys{{UserID: userID, DeviceID: userID * 100, KeysJSON: `{}`}}, nil
}

func claimFor(n int) map[string]map[string]string {
	req := map[string]map[string]string{}
	for d := 1; d <= n; d++ {
		u := fmt.Sprintf("@%d:here.test", d%7+1)
		if req[u] == nil {
			req[u] = map[string]string{}
		}
		req[u][fmt.Sprint(d)] = "signed_curve25519"
	}
	return req
}

// A share to many devices takes one key from each, side by side rather than in turn.
func TestClaimKeysIsConcurrent(t *testing.T) {
	r := &keyRepo{delay: 30 * time.Millisecond, taken: map[int64]int{}}
	start := time.Now()
	out, err := (&Service{repo: r, budget: admitKeyBudget}).ClaimKeys(context.Background(), 1, claimFor(64))
	if err != nil {
		t.Fatal(err)
	}
	if took := time.Since(start); took > 64*r.delay/3 {
		t.Fatalf("64 claims took %v; one after another is %v", took, 64*r.delay)
	}
	got := 0
	for _, byDevice := range out.OneTimeKeys {
		for d, raw := range byDevice {
			var key map[string]struct {
				Key string `json:"key"`
			}
			if err := json.Unmarshal(raw, &key); err != nil || key["signed_curve25519:A"].Key != d {
				t.Fatalf("device %s was given %s (%v)", d, raw, err)
			}
			got++
		}
	}
	if got != 58 { // 64 devices, six of which had nothing left
		t.Fatalf("got %d keys, want 58", got)
	}
	for d, n := range r.taken {
		if n != 1 {
			t.Fatalf("device %d claimed %d times", d, n)
		}
	}
}

// Keys that were taken are gone from the database, so one device's failure must not throw
// away everyone else's, and trying it again must not take a second key from them.
func TestClaimKeysKeepsWhatItTook(t *testing.T) {
	fastRetries(t)
	r := &keyRepo{fail: 5, flaky: 6, taken: map[int64]int{}}
	out, err := (&Service{repo: r, budget: admitKeyBudget}).ClaimKeys(context.Background(), 1, claimFor(9))
	if err != nil {
		t.Fatal(err)
	}
	for d := 1; d <= 9; d++ {
		_, got := out.OneTimeKeys[fmt.Sprintf("@%d:here.test", d%7+1)][fmt.Sprint(d)]
		if got != (d != 5) {
			t.Errorf("device %d answered: %v", d, got)
		}
		if n := r.taken[int64(d)]; d != 5 && n != 1 {
			t.Errorf("device %d gave up %d keys", d, n)
		}
	}
	if r.tried[5] != claimAttempts {
		t.Errorf("the failing device was tried %d times", r.tried[5])
	}
}

// With nothing taken there is nothing to lose, and the sender must know it failed.
func TestClaimKeysReportsATotalFailure(t *testing.T) {
	fastRetries(t)
	r := &keyRepo{down: true, taken: map[int64]int{}}
	if _, err := (&Service{repo: r, budget: admitKeyBudget}).ClaimKeys(context.Background(), 1, claimFor(20)); err == nil {
		t.Fatal("a failed claim was reported as success")
	}
	// Another instance's keys were taken, though.
	s := &Service{repo: r, router: claimPeers{}, budget: admitKeyBudget}
	req := claimFor(3)
	req["@8:up.test"] = map[string]string{"80": "signed_curve25519"}
	req["@9:down.test"] = map[string]string{"90": "signed_curve25519"}
	out, err := s.ClaimKeys(context.Background(), 1, req)
	if err != nil {
		t.Fatal(err)
	}
	if len(out.OneTimeKeys) != 1 || out.OneTimeKeys["@8:up.test"]["80"] == nil {
		t.Errorf("claimed %v", out.OneTimeKeys)
	}
	if len(out.Failures) != 1 || out.Failures["down.test"] == nil {
		t.Errorf("failures %v, want down.test", out.Failures)
	}
}

func fastRetries(t *testing.T) {
	was := claimRetryDelay
	claimRetryDelay = time.Millisecond
	t.Cleanup(func() { claimRetryDelay = was })
}

type claimPeers struct{ peers }

func (claimPeers) ClaimRemote(_ context.Context, domain string, _ int64, req map[string]map[string]string) (*ClaimKeysOutput, error) {
	if domain == "down.test" {
		return nil, errors.New("unreachable")
	}
	out := &ClaimKeysOutput{OneTimeKeys: map[string]map[string]json.RawMessage{}}
	for u, byDevice := range req {
		out.OneTimeKeys[u] = map[string]json.RawMessage{}
		for d := range byDevice {
			out.OneTimeKeys[u][d] = json.RawMessage(`{}`)
		}
	}
	return out, nil
}

type relayRepo struct{ Repository }

func (relayRepo) GetDeviceKeys(_ context.Context, userID, deviceID int64) (*DeviceKeys, error) {
	return &DeviceKeys{UserID: userID, DeviceID: deviceID}, nil
}

type relayPeers struct{ peers }

func (relayPeers) LocalFID(int64) string { return "@1:here.test" }
func (relayPeers) SendToDeviceRemote(_ context.Context, domain string, _, _ int64, _ string, _ map[string]map[string]json.RawMessage) error {
	if domain == "lost.test" {
		return errors.New("neither delivered nor saved")
	}
	return nil
}

// The client counts a key as shared when this succeeds, so it must not when one is lost.
func TestSendToDeviceReportsALostRelay(t *testing.T) {
	s := &Service{repo: relayRepo{}, router: relayPeers{}}
	to := func(domain string) error {
		return s.SendToDevice(context.Background(), 1, 2, "m.room.encrypted",
			map[string]map[string]json.RawMessage{"@8:" + domain: {"80": json.RawMessage(`{}`)}})
	}
	if err := to("up.test"); err != nil {
		t.Fatal(err)
	}
	if err := to("lost.test"); err == nil {
		t.Fatal("a lost key share was reported as sent")
	}
}

// A check that dies must not read as "allowed" or be waited on for ever.
func TestConcurrentlyTurnsAPanicIntoAnError(t *testing.T) {
	err := Concurrently(40, func(i int) error {
		if i == 20 {
			panic("boom")
		}
		return nil
	})
	if err == nil {
		t.Fatal("panic was swallowed")
	}
}

type gate struct{ blocked, bots map[int64]bool }

func (g gate) CanExchangeKeys(_ context.Context, _, b int64) (bool, error) {
	return !g.blocked[b] && !g.bots[b], nil
}
func (g gate) IsBot(_ context.Context, id int64) (bool, error) { return g.bots[id], nil }

type peers struct{ KeyRouter }

func (peers) IsLocalServer(s string) bool { return s == "here.test" }
func (peers) QueryRemote(_ context.Context, domain string, _ int64, _ map[string][]string) (*QueryKeysOutput, error) {
	if domain == "down.test" {
		return nil, errors.New("unreachable")
	}
	return &QueryKeysOutput{DeviceKeys: map[string]map[string]json.RawMessage{}}, nil // refuses everyone
}

type sameID struct{}

func (sameID) ResolveLocalID(_ context.Context, fid string) (int64, error) {
	if fid == "@8:up.test" {
		return 0, errors.New("lookup failed")
	}
	var n int64
	_, err := fmt.Sscanf(fid, "@%d:", &n)
	return n, err
}

// Whoever is missing from the answer costs every send five seconds in the client's engine.
func TestRefusedPeopleAreAnsweredEmpty(t *testing.T) {
	svc := &Service{repo: &keyRepo{taken: map[int64]int{}}, router: peers{}, budget: admitKeyBudget}
	h := NewHandler(svc, gate{blocked: map[int64]bool{3: true}, bots: map[int64]bool{4: true}})
	h.SetResolver(sameID{})
	asked := map[string][]string{}
	for _, u := range []string{"@1:here.test", "@2:here.test", "@3:here.test", "@4:here.test", "@5:up.test", "@6:Down.test", "@8:up.test"} {
		asked[u] = nil
	}
	ctx := context.Background()
	reachable, err := h.filterReachable(ctx, 1, asked)
	if err != nil {
		t.Fatal(err)
	}
	out, err := svc.QueryKeys(ctx, 1, reachable)
	if err != nil {
		t.Fatal(err)
	}
	h.answerRefused(ctx, asked, out)

	for u, want := range map[string]int{"@1:here.test": 1, "@2:here.test": 1, "@3:here.test": 0, "@5:up.test": 0} {
		devices, ok := out.DeviceKeys[u]
		if !ok || devices == nil || len(devices) != want {
			t.Errorf("%s: got %v (answered %v), want %d devices", u, devices, ok, want)
		}
	}
	for u, why := range map[string]string{
		"@4:here.test": "a bot outside a call must stay pending",
		"@6:Down.test": "an unreachable instance belongs in failures",
		"@8:up.test":   "a failed lookup is not an answer",
	} {
		if _, ok := out.DeviceKeys[u]; ok {
			t.Errorf("%s was answered: %s", u, why)
		}
	}
	if _, ok := out.Failures["down.test"]; !ok {
		t.Error("the unreachable instance is not in failures")
	}
}

// slowPeer answers a claim only once this instance's own claims have begun, so it is asked
// alongside them or not at all.
type slowPeer struct {
	peers
	localBegan <-chan struct{}
}

func (p slowPeer) ClaimRemote(_ context.Context, domain string, _ int64, req map[string]map[string]string) (*ClaimKeysOutput, error) {
	if domain == "down.test" {
		return nil, errors.New("unreachable")
	}
	<-p.localBegan
	out := &ClaimKeysOutput{OneTimeKeys: map[string]map[string]json.RawMessage{}}
	for u := range req {
		out.OneTimeKeys[u] = map[string]json.RawMessage{"9": json.RawMessage(`{}`)}
	}
	out.OneTimeKeys["@1:here.test"] = map[string]json.RawMessage{"666": json.RawMessage(`{}`)}
	return out, nil
}

type meetingRepo struct {
	Repository
	began    chan struct{}
	peerDone <-chan struct{}
}

func (r *meetingRepo) TakeOneTimeKey(context.Context, int64, int64) (*OneTimeKey, error) {
	close(r.began)
	select {
	case <-r.peerDone:
	case <-time.After(5 * time.Second):
		return nil, errors.New("the other instance was not asked until ours were done")
	}
	return &OneTimeKey{KeyID: "signed_curve25519:A", KeyJSON: `{}`}, nil
}

type doneRouter struct {
	slowPeer
	done chan struct{}
}

func (r doneRouter) ClaimRemote(ctx context.Context, domain string, by int64, req map[string]map[string]string) (*ClaimKeysOutput, error) {
	if domain == "there.test" {
		defer close(r.done)
	}
	return r.slowPeer.ClaimRemote(ctx, domain, by, req)
}

// Our devices and other instances' are claimed at the same time; each side here waits for the
// other. A peer that is down costs only its own users, and none may answer for ours.
func TestClaimKeysAsksOtherInstancesMeanwhile(t *testing.T) {
	began, done := make(chan struct{}), make(chan struct{})
	s := &Service{
		repo:   &meetingRepo{began: began, peerDone: done},
		router: doneRouter{slowPeer{localBegan: began}, done},
		budget: admitKeyBudget,
	}
	out, err := s.ClaimKeys(context.Background(), 1, map[string]map[string]string{
		"@1:here.test":  {"100": "signed_curve25519"},
		"@2:there.test": {"9": "signed_curve25519"},
		"@3:down.test":  {"9": "signed_curve25519"},
	})
	if err != nil {
		t.Fatal(err)
	}
	if len(out.OneTimeKeys) != 2 || out.OneTimeKeys["@1:here.test"]["100"] == nil || out.OneTimeKeys["@2:there.test"]["9"] == nil {
		t.Fatalf("got %v", out.OneTimeKeys)
	}
	if out.OneTimeKeys["@1:here.test"]["666"] != nil {
		t.Fatal("another instance answered for one of our users")
	}
}
