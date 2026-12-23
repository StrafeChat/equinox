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

type keyRepo struct {
	Repository
	delay time.Duration
	fail  int64

	mu    sync.Mutex
	taken map[int64]int
}

func (r *keyRepo) TakeOneTimeKey(_ context.Context, userID, deviceID int64) (*OneTimeKey, error) {
	time.Sleep(r.delay)
	if deviceID == r.fail {
		return nil, errors.New("database down")
	}
	r.mu.Lock()
	defer r.mu.Unlock()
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
	out, err := (&Service{repo: r}).ClaimKeys(context.Background(), 1, claimFor(64))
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

func TestClaimKeysReportsAFailure(t *testing.T) {
	r := &keyRepo{fail: 5, taken: map[int64]int{}}
	if _, err := (&Service{repo: r}).ClaimKeys(context.Background(), 1, claimFor(20)); err == nil {
		t.Fatal("a failed claim was reported as success")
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
	svc := &Service{repo: &keyRepo{taken: map[int64]int{}}, router: peers{}}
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
