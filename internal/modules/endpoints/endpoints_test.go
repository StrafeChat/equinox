package endpoints

import (
	"context"
	"crypto/ed25519"
	"encoding/hex"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/StrafeChat/equinox/internal/id"
	"github.com/StrafeChat/equinox/internal/modules/applications"
	"github.com/StrafeChat/equinox/internal/stargate"
)

type memStore struct {
	mu   sync.Mutex
	ends map[int64]Endpoint
	log  []Delivery
}

func (m *memStore) Get(_ context.Context, botID int64) (*Endpoint, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	if e, ok := m.ends[botID]; ok {
		return &e, nil
	}
	return nil, nil
}
func (m *memStore) List(context.Context) ([]Endpoint, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	var out []Endpoint
	for _, e := range m.ends {
		out = append(out, e)
	}
	return out, nil
}
func (m *memStore) Put(_ context.Context, e *Endpoint) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.ends[e.BotID] = *e
	return nil
}
func (m *memStore) Delete(_ context.Context, botID int64) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	delete(m.ends, botID)
	return nil
}
func (m *memStore) SetFailing(_ context.Context, botID int64, since *time.Time) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	if e, ok := m.ends[botID]; ok {
		e.FailingSince = since
		m.ends[botID] = e
	}
	return nil
}
func (m *memStore) AddDelivery(_ context.Context, _ int64, d *Delivery) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.log = append([]Delivery{*d}, m.log...)
	return nil
}
func (m *memStore) Deliveries(context.Context, int64, int) ([]Delivery, error) { return m.log, nil }

type waiting struct {
	job job
	due time.Time
}
type memQueue map[int64]waiting

func (q memQueue) push(_ context.Context, j *job) (bool, error) {
	q[j.ID] = waiting{*j, j.At}
	return true, nil
}
func (q memQueue) claim(_ context.Context, now time.Time, lease time.Duration, _ int) ([]*job, error) {
	var out []*job
	for k, w := range q {
		if !w.due.After(now) {
			j := w.job
			out = append(out, &j)
			q[k] = waiting{w.job, now.Add(lease)}
		}
	}
	return out, nil
}
func (q memQueue) done(_ context.Context, j *job) error { delete(q, j.ID); return nil }
func (q memQueue) later(_ context.Context, j *job, at time.Time) error {
	q[j.ID] = waiting{*j, at}
	return nil
}

type fakeApps struct{ applications.Repository }

func (fakeApps) GetByID(_ context.Context, appID int64) (*applications.Application, error) {
	return &applications.Application{ID: appID, OwnerID: 1, Name: "Gardener", BotUserID: appID}, nil
}

type fakeReader struct{ message map[string]any }

func (fakeReader) IsMember(_ context.Context, spaceID, _ int64) (bool, error) {
	return spaceID == 100, nil
}
func (fakeReader) Participants(_ context.Context, roomID int64) ([]int64, error) {
	if roomID == 7 {
		return []int64{5, 50}, nil
	}
	return []int64{5, 6}, nil
}
func (f fakeReader) Message(context.Context, int64, int64, int64) (map[string]any, error) {
	return f.message, nil
}

const botID = 50

// bot is an endpoint that verifies as a bot has to; answer says what it does after that.
type bot struct {
	mu     sync.Mutex
	key    ed25519.PublicKey
	bodies []map[string]any
	answer func(w http.ResponseWriter)
	trusts bool
}

func (b *bot) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	raw, _ := io.ReadAll(r.Body)
	sig, _ := hex.DecodeString(r.Header.Get("X-Signature-Ed25519"))
	if !b.trusts && !ed25519.Verify(b.key, append([]byte(r.Header.Get("X-Signature-Timestamp")), raw...), sig) {
		w.WriteHeader(http.StatusUnauthorized)
		return
	}
	var body map[string]any
	_ = json.Unmarshal(raw, &body)
	if body["type"] == float64(typePing) {
		_, _ = w.Write([]byte(`{"type":1}`))
		return
	}
	b.mu.Lock()
	b.bodies = append(b.bodies, body)
	answer := b.answer
	b.mu.Unlock()
	if answer != nil {
		answer(w)
	}
}

func setup(t *testing.T) (*Service, *memStore, memQueue, *bot, string, *time.Time) {
	t.Helper()
	now := time.Date(2026, 12, 24, 12, 0, 0, 0, time.UTC)
	m, q := &memStore{ends: map[int64]Endpoint{}}, memQueue{}
	s := NewService(m, nil, "", true, func(context.Context) ([]byte, error) { return []byte("instance"), nil })
	s.now, s.queue, s.reader = func() time.Time { return now }, q, fakeReader{}
	s.SetApplications(applications.NewService(fakeApps{}, nil))
	b := &bot{key: keyOf([]byte("instance"), botID).Public().(ed25519.PublicKey)}
	srv := httptest.NewServer(b)
	t.Cleanup(srv.Close)
	return s, m, q, b, srv.URL, &now
}

func code(err error) string {
	if e, ok := err.(*Error); ok {
		return e.Code
	}
	return ""
}

func TestAnAddressIsCheckedBeforeItIsKept(t *testing.T) {
	s, m, _, b, url, _ := setup(t)
	ctx := context.Background()
	got, err := s.Put(ctx, 1, botID, url, []string{EventMessage, EventAdded, EventMessage})
	if err != nil || got.URL != url || len(got.Events) != 2 || got.PublicKey != hex.EncodeToString(b.key) {
		t.Fatalf("got %+v, %v", got, err)
	}
	if _, err := s.Put(ctx, 2, botID, url, nil); err != applications.ErrNotOwner {
		t.Errorf("someone else: %v", err)
	}
	b.trusts = true
	if _, err := s.Put(ctx, 1, botID, url, nil); code(err) != "endpoint_ignores_signature" {
		t.Errorf("one that believes anyone: %v", err)
	}
	b.trusts, b.key = false, make(ed25519.PublicKey, ed25519.PublicKeySize)
	if _, err := s.Put(ctx, 1, botID, url, nil); code(err) != "endpoint_status" || !strings.Contains(err.Error(), "401") {
		t.Errorf("one with the wrong key: %v", err)
	}
	if _, err := s.Put(ctx, 1, botID, "http://127.0.0.1:1/", nil); code(err) != "endpoint_unreachable" {
		t.Errorf("nobody there: %v", err)
	}
	if e := m.ends[botID]; len(e.Events) != 2 {
		t.Errorf("a refused address changed what was there: %+v", e)
	}
	if _, err := s.Put(ctx, 1, botID, url, []string{"READY"}); err != ErrEvents {
		t.Errorf("unknown event: %v", err)
	}
}

func TestOnlyPublicHTTPSAddresses(t *testing.T) {
	s, _, _, _, url, _ := setup(t)
	s.allowPrivate = false
	for _, bad := range []string{"", "example.com", "http://example.com/bot", "https://a:b@example.com/", "https://example.com/#x", "ftp://example.com", "https:///x", "https://example.com/" + strings.Repeat("x", 500)} {
		if _, err := s.checkURL(bad); err != ErrURL {
			t.Errorf("%q: %v", bad, err)
		}
	}
	if u, err := s.checkURL(" https://example.com/bot?x=1 "); err != nil || u != "https://example.com/bot?x=1" {
		t.Errorf("%q, %v", u, err)
	}
	s.client = newClient(false)
	r := s.post(context.Background(), &Endpoint{BotID: botID, URL: url}, 1, time.Second, false)
	if r.Error != FailedBlocked || r.Reached {
		t.Errorf("this machine was reached: %+v", r)
	}
}

func TestRepliesThatAreNone(t *testing.T) {
	s, _, _, b, url, _ := setup(t)
	e := &Endpoint{BotID: botID, URL: url}
	for want, answer := range map[string]func(w http.ResponseWriter){
		"":             func(w http.ResponseWriter) { w.WriteHeader(http.StatusNoContent) },
		FailedStatus:   func(w http.ResponseWriter) { w.WriteHeader(http.StatusTeapot) },
		FailedRedirect: func(w http.ResponseWriter) { w.Header().Set("Location", "/x"); w.WriteHeader(http.StatusFound) },
		FailedSize:     func(w http.ResponseWriter) { _, _ = w.Write(make([]byte, maxAnswer+1)) },
		FailedTimeout:  func(http.ResponseWriter) { time.Sleep(300 * time.Millisecond) },
	} {
		b.mu.Lock()
		b.answer = answer
		b.mu.Unlock()
		if r := s.post(context.Background(), e, map[string]any{"type": 2}, 150*time.Millisecond, false); r.Error != want || !r.Reached {
			t.Errorf("want %q, got %+v", want, r)
		}
	}
}

func TestOneBotCannotTakeEverySlot(t *testing.T) {
	s, _, _, _, url, _ := setup(t)
	s.atOnce[botID] = maxAtOnce
	if r := s.Interact(context.Background(), &Endpoint{BotID: botID, URL: url}, 1); r.Error != FailedBusy || r.Reached {
		t.Errorf("%+v", r)
	}
	if r := s.Interact(context.Background(), &Endpoint{BotID: 51, URL: url}, 1); r.Error == FailedBusy {
		t.Error("another bot's is not its business")
	}
}

func TestWhichEventsAreForABot(t *testing.T) {
	me, space, pm := id.Format(botID), stargate.Scope{SpaceID: 100, RoomID: 8}, stargate.Scope{RoomID: 7}
	msg := func(over map[string]any) map[string]any {
		m := map[string]any{"id": "9", "sender_id": "5", "ciphertext": ""}
		for k, v := range over {
			m[k] = v
		}
		return m
	}
	for _, c := range []struct {
		name string
		p    stargate.Published
		want bool
	}{
		{"added", stargate.Published{Type: EventAdded, UserID: botID, Data: map[string]any{}}, true},
		{"someone else added", stargate.Published{Type: EventAdded, UserID: 5, Data: map[string]any{}}, false},
		{"a member", stargate.Published{Type: EventMemberJoined, Scope: space, Data: map[string]any{"id": "5"}}, true},
		{"itself as a member", stargate.Published{Type: EventMemberJoined, Scope: space, Data: map[string]any{"id": me}}, false},
		{"mentioned", stargate.Published{Type: EventMessage, Scope: space, Data: msg(map[string]any{"mentions": []string{me}})}, true},
		{"not mentioned", stargate.Published{Type: EventMessage, Scope: space, Data: msg(nil)}, false},
		{"mentioned in secret", stargate.Published{Type: EventMessage, Scope: space, Data: msg(map[string]any{"mentions": []string{me}, "ciphertext": "x"})}, false},
		{"a PM", stargate.Published{Type: EventMessage, Scope: pm, Data: msg(nil)}, true},
		{"its own", stargate.Published{Type: EventMessage, Scope: pm, Data: msg(map[string]any{"sender_id": me})}, false},
		{"shown to its sender only", stargate.Published{Type: EventMessage, UserID: 5, Scope: pm, Data: msg(nil)}, false},
		{"a notice", stargate.Published{Type: EventMessage, Scope: pm, Data: msg(map[string]any{"system_type": "x"})}, false},
	} {
		if got := concerns(&c.p, c.p.Data.(map[string]any), botID); got != c.want {
			t.Errorf("%s: %v", c.name, got)
		}
	}
}

// send runs what is due, one after the other.
func sendAll(s *Service, q memQueue) {
	jobs, _ := q.claim(context.Background(), s.now(), lease, 10)
	for _, j := range jobs {
		s.send(context.Background(), j)
	}
}

func TestAnEventIsTriedAgainAndThenGivenUp(t *testing.T) {
	s, m, q, b, url, now := setup(t)
	m.ends[botID] = Endpoint{BotID: botID, ApplicationID: botID, URL: url, Events: []string{EventMemberJoined}}
	b.answer = func(w http.ResponseWriter) { w.WriteHeader(http.StatusBadGateway) }
	join := &stargate.Published{Type: EventMemberJoined, Scope: stargate.InSpace(100)}
	data := map[string]any{"id": "5", "username": "sam", "presence": "online"}
	s.enqueue(context.Background(), join, data, []Endpoint{m.ends[botID]})
	s.enqueue(context.Background(), &stargate.Published{Type: EventMemberJoined, Scope: stargate.InSpace(101)}, data, []Endpoint{m.ends[botID]})
	if len(q) != 1 {
		t.Fatalf("%d queued: only a space it is in", len(q))
	}
	sendAll(s, q)
	sendAll(s, q) // not due again yet
	if len(b.bodies) != 1 || m.log[0].RetryAt == nil || !m.log[0].RetryAt.Equal(now.Add(10*time.Second)) {
		t.Fatalf("sent %d times, log %+v", len(b.bodies), m.log)
	}
	for _, wait := range retries {
		*now = now.Add(wait)
		sendAll(s, q)
	}
	if len(b.bodies) != 5 || len(q) != 0 || m.log[0].Attempt != 5 || m.log[0].RetryAt != nil {
		t.Fatalf("sent %d times, %d waiting, last %+v", len(b.bodies), len(q), m.log[0])
	}
	first, last := b.bodies[0], b.bodies[4]
	event := first["event"].(map[string]any)
	if first["id"] != last["id"] || last["attempt"] != float64(5) || event["type"] != EventMemberJoined || event["space_id"] != "100" {
		t.Errorf("%v", first)
	}
	if who := event["data"].(map[string]any); who["username"] != "sam" || who["presence"] != nil {
		t.Errorf("data %v", who)
	}

	// Three days of nothing but refusals and no more is sent, until one is accepted again.
	since := m.ends[botID].FailingSince
	if since == nil {
		t.Fatal("not marked as failing")
	}
	var told []int64
	s.notify = func(_ context.Context, userID int64, _ string) error { told = append(told, userID); return nil }
	*now = since.Add(stopAfter + time.Second)
	s.enqueue(context.Background(), join, data, []Endpoint{m.ends[botID]})
	if len(q) != 0 || len(told) != 1 || told[0] != 1 {
		t.Errorf("%d queued, told %v", len(q), told)
	}
	b.answer = nil
	if got, err := s.Put(context.Background(), 1, botID, url, []string{EventMemberJoined}); err != nil || got.Stopped {
		t.Fatalf("%+v, %v", got, err)
	}
	s.enqueue(context.Background(), join, data, []Endpoint{m.ends[botID]})
	sendAll(s, q)
	if len(b.bodies) != 6 || len(q) != 0 || m.log[0].Error != "" {
		t.Errorf("sent %d times, last %+v", len(b.bodies), m.log[0])
	}
}

func TestAMessageIsReadWhenItIsSent(t *testing.T) {
	s, m, q, b, url, _ := setup(t)
	m.ends[botID] = Endpoint{BotID: botID, ApplicationID: botID, URL: url, Events: []string{EventMessage}}
	say := func(room int64) {
		s.enqueue(context.Background(), &stargate.Published{Type: EventMessage, Scope: stargate.InRoom(nil, room)}, map[string]any{"id": "9", "plaintext": "a secret"}, []Endpoint{m.ends[botID]})
	}
	say(8) // a PM between two people
	if len(q) != 0 {
		t.Fatal("someone else's PM")
	}
	say(7)
	for _, w := range q {
		if raw, _ := json.Marshal(w.job); strings.Contains(string(raw), "secret") {
			t.Errorf("the queue holds what was said: %s", raw)
		}
	}
	sendAll(s, q) // gone by now
	if len(q) != 0 || len(b.bodies) != 0 {
		t.Errorf("a deleted message was sent: %v", b.bodies)
	}
	s.reader = fakeReader{message: map[string]any{"plaintext": "hello"}}
	say(7)
	sendAll(s, q)
	if len(b.bodies) != 1 || b.bodies[0]["event"].(map[string]any)["data"].(map[string]any)["plaintext"] != "hello" {
		t.Errorf("%v", b.bodies)
	}
}

func TestTheLogIsBounded(t *testing.T) {
	s, m, _, _, _, now := setup(t)
	for range 100 {
		s.Record(context.Background(), &Endpoint{BotID: botID}, &Delivery{Kind: KindCommand}, &Reply{})
	}
	s.Record(context.Background(), &Endpoint{BotID: botID}, &Delivery{Kind: KindCommand}, &Reply{Error: FailedTimeout})
	if len(m.log) != logEach+1 {
		t.Errorf("%d written", len(m.log))
	}
	*now = now.Add(time.Minute)
	s.Record(context.Background(), &Endpoint{BotID: botID}, &Delivery{Kind: KindCommand}, &Reply{})
	if len(m.log) != logEach+2 {
		t.Error("the next minute is a new one")
	}
}
