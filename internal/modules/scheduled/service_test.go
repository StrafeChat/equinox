package scheduled

import (
	"context"
	"errors"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/StrafeChat/equinox/internal/modules/messages"
)

type key struct{ user, id int64 }

type memStore struct {
	mu    sync.Mutex
	items map[key]Item
	due   map[Due]bool
	// failOnce makes the next Get fail.
	failOnce bool
}

func (m *memStore) List(_ context.Context, userID int64) ([]Item, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	var out []Item
	for k, it := range m.items {
		if k.user == userID {
			out = append(out, it)
		}
	}
	return out, nil
}
func (m *memStore) Get(_ context.Context, u, i int64) (*Item, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.failOnce {
		m.failOnce = false
		return nil, errors.New("timeout")
	}
	it, ok := m.items[key{u, i}]
	if !ok {
		return nil, nil
	}
	return &it, nil
}
func (m *memStore) Create(_ context.Context, it *Item) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	count := 0
	for k := range m.items {
		if k.user == it.UserID {
			count++
		}
	}
	if count >= MaxItems {
		return ErrFull
	}
	m.items[key{it.UserID, it.ID}], m.due[it.due()] = *it, true
	return nil
}
func (m *memStore) Update(_ context.Context, it *Item) (bool, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	if it.State == stateScheduled {
		m.due[it.due()] = true
	}
	if m.items[key{it.UserID, it.ID}].Rev != it.Rev {
		return false, nil
	}
	it.Rev++
	m.items[key{it.UserID, it.ID}] = *it
	return true, nil
}
func (m *memStore) Delete(_ context.Context, it *Item) (bool, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.items[key{it.UserID, it.ID}].Rev != it.Rev {
		return false, nil
	}
	delete(m.items, key{it.UserID, it.ID})
	return true, nil
}
func (m *memStore) ListDue(_ context.Context, bucket string, now time.Time) ([]Due, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	var out []Due
	for d := range m.due {
		if bucketOf(d.SendAt) == bucket && !d.SendAt.After(now) {
			out = append(out, d)
		}
	}
	slices.SortFunc(out, func(a, b Due) int { return a.SendAt.Compare(b.SendAt) })
	return out, nil
}
func (m *memStore) DropDue(_ context.Context, d Due) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	delete(m.due, d)
	return nil
}
func (m *memStore) PurgeUser(context.Context, int64) error { return nil }

type fakeMessages struct {
	mu        sync.Mutex
	encrypted bool
	refuse    error
	sent      []messages.CreateMessageInput
	held      map[string]time.Time
	// during runs inside Create.
	during func()
}

func (f *fakeMessages) CheckSend(_ context.Context, _, _ int64, encrypted bool, uploads []string) ([]messages.Attachment, error) {
	if encrypted != f.encrypted {
		return nil, messages.ErrEncryptionChanged
	}
	var out []messages.Attachment
	for _, u := range uploads {
		out = append(out, messages.Attachment{ID: u})
	}
	return out, nil
}
func (f *fakeMessages) Create(_ context.Context, _, _ int64, in *messages.CreateMessageInput) (*messages.Message, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.during != nil {
		f.during()
	}
	if f.refuse != nil {
		return nil, f.refuse
	}
	f.sent = append(f.sent, *in)
	return &messages.Message{}, nil
}
func (f *fakeMessages) HoldUploads(_ context.Context, _ int64, list []messages.Attachment, until time.Time) {
	for _, a := range list {
		f.held[a.ID] = until
	}
}

type fakeBans struct{ banned bool }

func (f *fakeBans) BanReason(context.Context, int64) (bool, string, error) { return f.banned, "", nil }

type world struct {
	*Service
	store  *memStore
	msgs   *fakeMessages
	bans   *fakeBans
	at     time.Time
	events []string
}

var ctx = context.Background()

func newWorld() *world {
	w := &world{
		store: &memStore{items: map[key]Item{}, due: map[Due]bool{}}, msgs: &fakeMessages{held: map[string]time.Time{}}, bans: &fakeBans{},
		at: time.Date(2026, 12, 23, 12, 59, 50, 0, time.UTC),
	}
	w.Service = NewService(w.store, w.msgs, w.bans, nil, "", "")
	w.now = func() time.Time { return w.at }
	var mu sync.Mutex
	w.publish = func(_ context.Context, _ int64, event string, data any) {
		mu.Lock()
		defer mu.Unlock()
		status, _ := data.(map[string]any)["status"].(string)
		w.events = append(w.events, strings.TrimSpace(event[len("SCHEDULED_MESSAGE_"):]+" "+status))
	}
	return w
}

func (w *world) schedule(t *testing.T, in time.Duration, d Draft) *Item {
	t.Helper()
	d.RoomID, d.SendAt = 10, w.at.Add(in)
	it, err := w.Service.Create(ctx, 1, d)
	if err != nil {
		t.Fatal(err)
	}
	return it
}

// sweepAfter moves the clock on and sweeps.
func (w *world) sweepAfter(d time.Duration) {
	from := w.at
	w.at = w.at.Add(d)
	w.sweep(ctx, from)
}

func (w *world) item(id int64) *Item { it, _ := w.store.Get(ctx, 1, id); return it }

func TestAPlaintextMessageIsSentOnceAtItsTime(t *testing.T) {
	w := newWorld()
	reply := int64(7)
	w.schedule(t, 20*time.Minute, Draft{Plaintext: "later", ReplyToID: &reply, ReplyMention: true, Attachments: []string{"5"}})
	w.sweepAfter(19 * time.Minute)
	if len(w.msgs.sent) != 0 {
		t.Fatal("sent early")
	}
	w.sweepAfter(2 * time.Minute)
	w.sweep(ctx, w.at.Add(-time.Hour))
	if len(w.msgs.sent) != 1 {
		t.Fatalf("sent %d times", len(w.msgs.sent))
	}
	if in := w.msgs.sent[0]; in.Plaintext != "later" || *in.ReplyToID.Int64Ptr() != 7 || !in.ReplyMention || in.Attachments[0] != "5" {
		t.Fatalf("sent %+v", in)
	}
	if len(w.store.items) != 0 || len(w.store.due) != 0 {
		t.Fatal("something is left")
	}
	if got := strings.Join(w.events, ","); got != "UPDATE scheduled,REMOVE" {
		t.Fatal(got)
	}
}

func TestSeveralSendInOrder(t *testing.T) {
	w := newWorld()
	w.schedule(t, 3*time.Second, Draft{Plaintext: "c"})
	w.schedule(t, time.Second, Draft{Plaintext: "a"})
	w.schedule(t, 2*time.Second, Draft{Plaintext: "b"})
	w.sweepAfter(time.Minute)
	got := ""
	for _, in := range w.msgs.sent {
		got += in.Plaintext
	}
	if got != "abc" {
		t.Fatal(got)
	}
}

func TestARefusalIsKeptAndTheMessageCanBeSentAgain(t *testing.T) {
	w := newWorld()
	it := w.schedule(t, time.Second, Draft{Plaintext: "hi"})
	w.msgs.refuse = messages.ErrForbidden
	w.sweepAfter(time.Minute)
	got := w.JSON(w.item(it.ID))
	if got["status"] != "failed" || !strings.Contains(w.item(it.ID).Refusal, `"status":403`) {
		t.Fatalf("%v", got)
	}
	w.sweepAfter(time.Minute)
	if w.item(it.ID).Rev != 3 {
		t.Fatal("tried again unasked")
	}
	if _, err := w.Edit(ctx, 1, it.ID, nil, nil); !errors.Is(err, ErrTime) {
		t.Fatalf("rescheduled for the past: %v", err)
	}
	w.msgs.refuse = nil
	if err := w.Send(ctx, 1, it.ID, nil); err != nil || len(w.msgs.sent) != 1 || w.item(it.ID) != nil {
		t.Fatalf("send now: %v, sent %d", err, len(w.msgs.sent))
	}
}

func TestSlowmodeOnlyDelays(t *testing.T) {
	w := newWorld()
	it := w.schedule(t, time.Second, Draft{Plaintext: "hi"})
	w.msgs.refuse = &messages.SlowmodeError{RetryAfter: 30 * time.Second}
	w.sweepAfter(time.Minute)
	if got := w.item(it.ID); got.State != stateScheduled || !got.SendAt.Equal(w.at.Add(30*time.Second)) || len(w.store.due) != 1 {
		t.Fatalf("%+v, %d queued", got, len(w.store.due))
	}
	w.msgs.refuse = nil
	w.sweepAfter(time.Minute)
	if len(w.msgs.sent) != 1 {
		t.Fatal("not sent after the wait")
	}
}

func TestABannedAccountSendsNothing(t *testing.T) {
	w := newWorld()
	it := w.schedule(t, time.Second, Draft{Plaintext: "hi"})
	w.bans.banned = true
	w.sweepAfter(time.Minute)
	if len(w.msgs.sent) != 0 || w.item(it.ID).State != stateFailed {
		t.Fatal("sent for a banned account")
	}
}

func TestAnEncryptedMessageIsSentByADevice(t *testing.T) {
	w := newWorld()
	w.msgs.encrypted = true
	it := w.schedule(t, time.Second, Draft{Ciphertext: "for my devices", Attachments: []string{"5"}})
	w.sweepAfter(time.Minute)
	if len(w.msgs.sent) != 0 || w.events[len(w.events)-1] != "DUE due" {
		t.Fatalf("sent %d, events %v", len(w.msgs.sent), w.events)
	}
	if err := w.Send(ctx, 1, it.ID, &messages.CreateMessageInput{Plaintext: "leak"}); !errors.Is(err, ErrNeedsDevice) {
		t.Fatalf("got %v", err)
	}
	sealed := &messages.CreateMessageInput{Ciphertext: "for the room", Plaintext: "leak", Mentions: []string{"9"}, SenderDeviceID: 3}
	// A second device answers the same call while the first one's message is on its way.
	w.msgs.during = func() {
		w.msgs.during = nil
		if err := w.Send(ctx, 1, it.ID, sealed); !errors.Is(err, ErrBusy) {
			t.Errorf("second device: %v", err)
		}
	}
	if err := w.Send(ctx, 1, it.ID, sealed); err != nil {
		t.Fatal(err)
	}
	if len(w.msgs.sent) != 1 {
		t.Fatalf("sent %d times", len(w.msgs.sent))
	}
	if in := w.msgs.sent[0]; in.Ciphertext != "for the room" || in.Plaintext != "" || in.Mentions[0] != "9" || in.Attachments[0] != "5" || in.SenderDeviceID != 3 {
		t.Fatalf("sent %+v", in)
	}
	if err := w.Send(ctx, 1, it.ID, sealed); !errors.Is(err, ErrNotFound) {
		t.Fatalf("a late device: %v", err)
	}
}

func TestNothingIsSentWhenTheEncryptionChanged(t *testing.T) {
	w := newWorld()
	plain := w.schedule(t, time.Second, Draft{Plaintext: "hi"})
	w.msgs.encrypted = true
	w.sweepAfter(time.Minute)
	if len(w.msgs.sent) != 0 || !strings.Contains(w.item(plain.ID).Refusal, "encryption_changed") {
		t.Fatalf("%+v", w.item(plain.ID))
	}
	sealed := w.schedule(t, time.Second, Draft{Ciphertext: "x"})
	w.msgs.encrypted = false
	if err := w.Send(ctx, 1, sealed.ID, &messages.CreateMessageInput{Ciphertext: "y"}); !errors.Is(err, messages.ErrEncryptionChanged) || len(w.msgs.sent) != 0 {
		t.Fatalf("got %v", err)
	}
}

func TestEditAndCancel(t *testing.T) {
	w := newWorld()
	it := w.schedule(t, time.Minute, Draft{Plaintext: "one", Attachments: []string{"5"}})
	text, later := "two", w.at.Add(3*time.Hour)
	if _, err := w.Edit(ctx, 1, it.ID, &text, &later); err != nil {
		t.Fatal(err)
	}
	if !w.msgs.held["5"].Equal(later.Add(filesKept)) {
		t.Fatalf("files held until %v", w.msgs.held["5"])
	}
	w.sweepAfter(2 * time.Hour)
	if len(w.msgs.sent) != 0 || len(w.store.due) != 1 {
		t.Fatal("the old time still counts")
	}
	if _, err := w.Edit(ctx, 2, it.ID, &text, nil); !errors.Is(err, ErrNotFound) {
		t.Fatalf("someone else's: %v", err)
	}
	if err := w.Cancel(ctx, 1, it.ID); err != nil {
		t.Fatal(err)
	}
	if !w.msgs.held["5"].Equal(w.at) {
		t.Fatal("files kept after cancelling")
	}
	w.sweepAfter(2 * time.Hour)
	if len(w.msgs.sent) != 0 || len(w.store.due) != 0 || w.Cancel(ctx, 1, it.ID) != nil {
		t.Fatal("cancelled, but not gone")
	}
}

func TestAnInterruptedSendIsShownNotRepeated(t *testing.T) {
	w := newWorld()
	it := w.schedule(t, time.Second, Draft{Plaintext: "hi"})
	row := w.item(it.ID)
	if err := w.move(ctx, row, stateSending, ""); err != nil {
		t.Fatal(err)
	}
	if err := w.Cancel(ctx, 1, it.ID); !errors.Is(err, ErrBusy) {
		t.Fatalf("cancelled mid-send: %v", err)
	}
	w.sweepAfter(5 * time.Minute)
	if got := w.JSON(w.item(it.ID)); len(w.msgs.sent) != 0 || got["status"] != "failed" || got["error"].(map[string]any)["code"] != "interrupted" {
		t.Fatalf("%v", got)
	}
	if err := w.Send(ctx, 1, it.ID, nil); err != nil || len(w.msgs.sent) != 1 {
		t.Fatalf("send now: %v", err)
	}
}

func TestAReadFailureIsMadeUpFor(t *testing.T) {
	w := newWorld()
	w.schedule(t, time.Second, Draft{Plaintext: "hi"})
	from := w.at
	w.at = w.at.Add(3 * time.Hour)
	w.store.failOnce = true
	next := w.sweep(ctx, from)
	if !next.Equal(from) || len(w.msgs.sent) != 0 {
		t.Fatalf("next sweep from %v", next)
	}
	if w.sweep(ctx, next); len(w.msgs.sent) != 1 {
		t.Fatal("not sent by the next sweep")
	}
}

func TestLimits(t *testing.T) {
	w := newWorld()
	for name, tc := range map[string]struct {
		d    Draft
		want error
	}{
		"past":  {Draft{Plaintext: "a", SendAt: w.at}, ErrTime},
		"far":   {Draft{Plaintext: "a", SendAt: w.at.Add(2 * MaxAhead)}, ErrTime},
		"empty": {Draft{SendAt: w.at.Add(time.Hour)}, ErrEmpty},
		"both":  {Draft{SendAt: w.at.Add(time.Hour), Plaintext: "a", Ciphertext: "b"}, messages.ErrInvalidInput},
		"long":  {Draft{SendAt: w.at.Add(time.Hour), Plaintext: strings.Repeat("a", messages.MaxPlaintextRunes+1)}, messages.ErrContentTooLong},
	} {
		if _, err := w.Service.Create(ctx, 1, tc.d); !errors.Is(err, tc.want) {
			t.Errorf("%s: %v", name, err)
		}
	}
	for range MaxItems {
		w.schedule(t, time.Hour, Draft{Plaintext: "a"})
	}
	if _, err := w.Service.Create(ctx, 1, Draft{RoomID: 10, SendAt: w.at.Add(time.Hour), Plaintext: "a"}); !errors.Is(err, ErrFull) {
		t.Fatal(err)
	}
}
