package saved

import (
	"context"
	"errors"
	"sync"
	"testing"
	"time"
)

type key struct{ user, msg int64 }

type memStore struct {
	mu      sync.Mutex
	items   map[key]Item
	due     map[Due]bool
	listErr error
}

func (m *memStore) List(_ context.Context, userID int64) ([]Item, error) {
	var out []Item
	for k, it := range m.items {
		if k.user == userID {
			out = append(out, it)
		}
	}
	return out, nil
}
func (m *memStore) Get(_ context.Context, u, msg int64) (*Item, error) {
	m.mu.Lock()
	defer m.mu.Unlock()

	it, ok := m.items[key{u, msg}]
	if !ok {
		return nil, nil
	}
	return &it, nil
}
func (m *memStore) Put(_ context.Context, it *Item) error {
	if _, exists := m.items[key{it.UserID, it.MessageID}]; !exists {
		items, _ := m.List(context.Background(), it.UserID)
		if len(items) >= MaxItems {
			return ErrFull
		}
	}
	m.items[key{it.UserID, it.MessageID}] = *it
	if it.RemindAt != nil && it.RemindedAt == nil {
		m.due[Due{*it.RemindAt, it.UserID, it.MessageID}] = true
	}
	return nil
}
func (m *memStore) Delete(_ context.Context, u, msg int64) error {
	delete(m.items, key{u, msg})
	return nil
}
func (m *memStore) ListDue(_ context.Context, bucket string, now time.Time) ([]Due, error) {
	m.mu.Lock()
	defer m.mu.Unlock()

	if m.listErr != nil {
		return nil, m.listErr
	}
	var out []Due
	for d := range m.due {
		if bucketOf(d.RemindAt) == bucket && !d.RemindAt.After(now) {
			out = append(out, d)
		}
	}
	return out, nil
}
func (m *memStore) DropDue(_ context.Context, d Due) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	delete(m.due, d)
	return nil
}
func (m *memStore) Fire(_ context.Context, d Due, at time.Time) (bool, error) {
	m.mu.Lock()
	defer m.mu.Unlock()

	it, ok := m.items[key{d.UserID, d.MessageID}]
	if !ok || it.RemindAt == nil || !it.RemindAt.Equal(d.RemindAt) || it.RemindedAt != nil {
		return false, nil
	}
	it.RemindedAt = &at
	m.items[key{d.UserID, d.MessageID}] = it
	return true, nil
}
func (m *memStore) PurgeUser(context.Context, int64) error { return nil }

var errUnreadable = errors.New("unreadable")

type fakeMessages struct {
	mu     sync.Mutex
	hidden map[int64]bool
	pushed []int64
}

func (f *fakeMessages) CheckReadable(_ context.Context, _, _, msgID int64) error {
	if f.hidden[msgID] {
		return errUnreadable
	}
	return nil
}
func (f *fakeMessages) PushReminder(ctx context.Context, u, r, msgID int64) error {
	if err := f.CheckReadable(ctx, u, r, msgID); err != nil {
		return err
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	f.pushed = append(f.pushed, msgID)
	return nil
}

type world struct {
	*Service
	store  *memStore
	msgs   *fakeMessages
	at     time.Time
	events []string
}

func newWorld() *world {
	w := &world{
		store: &memStore{items: map[key]Item{}, due: map[Due]bool{}}, msgs: &fakeMessages{hidden: map[int64]bool{}},
		at: time.Date(2026, 12, 23, 12, 59, 50, 0, time.UTC),
	}
	w.Service = NewService(w.store, w.msgs, nil, "", "")
	w.now = func() time.Time { return w.at }
	var eventsMu sync.Mutex
	w.publish = func(_ context.Context, _ int64, event string, data any) {
		eventsMu.Lock()
		defer eventsMu.Unlock()
		w.events = append(w.events, event+" "+data.(map[string]any)["message_id"].(string))
	}
	return w
}

func (w *world) save(t *testing.T, msg int64, in time.Duration) {
	t.Helper()
	at := w.at.Add(in)
	if _, err := w.Save(context.Background(), 1, 10, msg, true, &at); err != nil {
		t.Fatal(err)
	}
}

func TestSaveKeepsOrChangesTheReminder(t *testing.T) {
	ctx, w := context.Background(), newWorld()
	w.save(t, 5, time.Hour)
	saved := w.store.items[key{1, 5}].SavedAt
	w.at = w.at.Add(time.Minute)

	// Saving again says nothing about the reminder, so it stays - and nothing is announced.
	it, err := w.Save(ctx, 1, 10, 5, false, nil)
	if err != nil || it.RemindAt == nil || len(w.events) != 1 {
		t.Fatalf("%+v, %v, %v", it, err, w.events)
	}
	// It can still be cleared once the message cannot be read any more.
	w.msgs.hidden[5] = true
	it, err = w.Save(ctx, 1, 10, 5, true, nil)
	if err != nil || it.RemindAt != nil || !it.SavedAt.Equal(saved) || len(w.store.due) != 0 {
		t.Fatalf("%+v, %v, queue %v", it, err, w.store.due)
	}
	// But such a message cannot be newly saved.
	w.msgs.hidden[6] = true
	if _, err := w.Save(ctx, 1, 10, 6, false, nil); !errors.Is(err, errUnreadable) {
		t.Fatalf("saved an unreadable message: %v", err)
	}
	for _, in := range []time.Duration{0, -time.Hour, MaxAhead + time.Hour} {
		at := w.at.Add(in)
		if _, err := w.Save(ctx, 1, 10, 7, true, &at); !errors.Is(err, ErrRemindTime) {
			t.Errorf("reminder in %v: %v", in, err)
		}
	}
}

func TestSaveIsBounded(t *testing.T) {
	w := newWorld()
	for i := int64(1); i <= MaxItems; i++ {
		w.store.items[key{1, i}] = Item{UserID: 1, MessageID: i}
	}
	if _, err := w.Save(context.Background(), 1, 10, 9999, false, nil); !errors.Is(err, ErrFull) {
		t.Fatal(err)
	}
}

// Each reminder goes off once, at its latest time, across the turn of an hour, and not at all
// once it is moved or its message taken off the list.
func TestSweep(t *testing.T) {
	ctx, w := context.Background(), newWorld()
	w.save(t, 5, 5*time.Second)
	w.save(t, 6, 5*time.Second)
	w.save(t, 7, 5*time.Second)
	w.save(t, 8, 5*time.Second)
	w.save(t, 6, 2*time.Hour)
	w.store.due[Due{w.at.Add(5 * time.Second), 1, 6}] = true // a stale queue row survived
	if err := w.Remove(ctx, 1, 7); err != nil {
		t.Fatal(err)
	}
	w.msgs.hidden[8] = true
	w.events = nil

	from := w.sweep(ctx, w.at)
	if len(w.events) != 0 {
		t.Fatalf("early: %v", w.events)
	}
	w.at = w.at.Add(15 * time.Second) // 13:00:05
	from = w.sweep(ctx, from)
	from = w.sweep(ctx, from)
	if len(w.events) != 2 || len(w.msgs.pushed) != 1 || w.msgs.pushed[0] != 5 {
		t.Fatalf("events %v, pushed %v", w.events, w.msgs.pushed)
	}

	// The database is away across the next one: it is made up for afterwards.
	w.store.listErr = errors.New("down")
	w.at = w.at.Add(3 * time.Hour)
	from = w.sweep(ctx, from)
	w.at = w.at.Add(3 * time.Hour)
	from = w.sweep(ctx, from)
	w.store.listErr = nil
	w.sweep(ctx, from)
	if len(w.events) != 3 || w.events[2] != EventReminder+" 6" || len(w.store.due) != 0 {
		t.Fatalf("events %v, queue %v", w.events, w.store.due)
	}
	// Snoozing one that went off arms it again.
	w.save(t, 6, time.Minute)
	w.at = w.at.Add(2 * time.Minute)
	w.sweep(ctx, w.at)
	if len(w.events) != 5 || w.events[4] != EventReminder+" 6" {
		t.Fatalf("after a snooze: %v", w.events)
	}
}

// The first reminder is in an older hour. Later reminders must still go
// out before a slow operation finishes, and a failed hour must be retried.
type delayedReminders struct {
	*memStore
	mode    string
	first   time.Time
	release chan struct{}
	second  chan struct{}
}

func (m *delayedReminders) ListDue(ctx context.Context, bucket string, now time.Time) ([]Due, error) {
	if m.mode == "list error" && bucket == bucketOf(m.first) {
		return nil, errors.New("unavailable")
	}
	return m.memStore.ListDue(ctx, bucket, now)
}

func (m *delayedReminders) Get(ctx context.Context, userID, messageID int64) (*Item, error) {
	if messageID == 1 && m.mode == "read error" {
		return nil, errors.New("unavailable")
	}
	return m.memStore.Get(ctx, userID, messageID)
}

func (m *delayedReminders) Fire(ctx context.Context, d Due, at time.Time) (bool, error) {
	if d.MessageID == 1 {
		switch m.mode {
		case "slow":
			select {
			case <-m.release:
			case <-ctx.Done():
				return false, ctx.Err()
			}
		case "item error":
			return false, errors.New("unavailable")
		}
	}
	return m.memStore.Fire(ctx, d, at)
}

func TestSweepIsolatesReminders(t *testing.T) {
	for _, mode := range []string{"slow", "item error", "list error", "read error"} {
		t.Run(mode, func(t *testing.T) {
			w := newWorld()
			from := w.at
			w.save(t, 1, time.Second)
			w.save(t, 2, 2*time.Hour)
			w.at = w.at.Add(4 * time.Hour)
			m := &delayedReminders{memStore: w.store, mode: mode, first: from.Add(time.Second), release: make(chan struct{}), second: make(chan struct{}, 1)}
			w.Service.store = m
			w.Service.publish = func(_ context.Context, _ int64, _ string, data any) {
				if data.(map[string]any)["message_id"] == "2" {
					m.second <- struct{}{}
				}
			}
			done := make(chan time.Time, 1)
			go func() { done <- w.sweep(t.Context(), from) }()
			select {
			case <-m.second:
			case <-time.After(time.Second):
				t.Error("later reminder blocked")
			}
			close(m.release)
			next := <-done
			if mode != "slow" {
				if next.After(m.first) {
					t.Fatal("retry skipped the failed hour")
				}
				m.mode = ""
				w.sweep(t.Context(), next)
			}
			if len(w.store.due) != 0 || len(w.msgs.pushed) != 2 {
				t.Errorf("pending %d, pushed %v", len(w.store.due), w.msgs.pushed)
			}
		})
	}
}
