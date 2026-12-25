package botstats

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"testing"
	"time"

	"github.com/StrafeChat/equinox/internal/modules/auth"
	"github.com/StrafeChat/equinox/internal/stargate"
)

type memStore struct {
	rows map[Row]int64 // Count left out of the key
	fail int           // puts that fail from now on
	puts int
}

func (m *memStore) Put(_ context.Context, r *Row) error {
	if m.fail > 0 {
		m.fail--
		return errors.New("down")
	}
	m.puts++
	if m.rows == nil {
		m.rows = map[Row]int64{}
	}
	k := *r
	k.Count = 0
	m.rows[k] = r.Count
	return nil
}

func (m *memStore) Since(_ context.Context, botID int64, day string) ([]Row, error) {
	var out []Row
	for r, n := range m.rows {
		if r.BotID == botID && r.Day >= day {
			r.Count = n
			out = append(out, r)
		}
	}
	return out, nil
}

func (m *memStore) Bots(context.Context) ([]int64, error) { return []int64{1}, nil }

var noon = time.Date(2026, 12, 24, 12, 0, 0, 0, time.UTC)

func recorder(m *memStore, now *time.Time) *Recorder {
	r := NewRecorder(m)
	r.now = func() time.Time { return *now }
	return r
}

func TestTotalsAddUpAcrossProcesses(t *testing.T) {
	m, now := &memStore{}, noon
	a, b := recorder(m, &now), recorder(m, &now)
	for range 3 {
		a.Add(1, KindCommand, "play")
	}
	b.Add(1, KindCommand, "play")
	a.Flush(context.Background())
	a.Add(1, KindCommand, "play")
	a.Flush(context.Background())
	b.Flush(context.Background())
	puts := m.puts
	a.Flush(context.Background()) // nothing new
	if m.puts != puts {
		t.Fatal("an unchanged total was written again")
	}
	rows, _ := m.Since(context.Background(), 1, "2026-12-01")
	if got := sum(rows, now, 7); got.Commands[0] != (Command{Name: "play", Uses: 5}) || got.Days[6].Commands != 5 {
		t.Fatalf("got %+v", got)
	}
}

func TestFailedWriteIsTriedAgain(t *testing.T) {
	m, now := &memStore{fail: 1}, noon
	r := recorder(m, &now)
	r.Request(1, 200)
	r.Request(1, 429)
	r.Flush(context.Background())
	r.Request(1, 200)
	r.Flush(context.Background())
	rows, _ := m.Since(context.Background(), 1, "2026-12-01")
	got := sum(rows, now, 7)
	if d := got.Days[6]; d.Requests != 3 || d.Refused != 1 || !slices.Equal(got.Refusals, []Status{{429, 1}}) {
		t.Fatalf("got %+v %+v", d, got.Refusals)
	}
}

func TestAnAnswerCountsOnTheDayOfItsCommand(t *testing.T) {
	m, now := &memStore{}, time.Date(2026, 12, 25, 0, 5, 0, 0, time.UTC)
	r := recorder(m, &now)
	r.AddOn(now.Add(-10*time.Minute), 1, KindAnswered, "play")
	r.AddOn(now.Add(-72*time.Hour), 1, KindAnswered, "play") // that day's totals are gone
	r.Flush(context.Background())
	if len(m.rows) != 1 || m.rows[Row{BotID: 1, Day: "2026-12-24", Kind: KindAnswered, Name: "play", Writer: r.writer}] != 1 {
		t.Fatalf("got %v", m.rows)
	}
	now = now.Add(48 * time.Hour)
	r.Flush(context.Background())
	if len(r.totals) != 0 || len(r.names) != 0 {
		t.Fatal("old totals stay in memory")
	}
}

func TestNamesAreBounded(t *testing.T) {
	m, now := &memStore{}, noon
	r := recorder(m, &now)
	for i := range maxNames + 50 {
		r.Add(1, KindCommand, fmt.Sprint("c", i))
	}
	r.Add(1, KindCommand, "c0") // known: still its own
	r.Flush(context.Background())
	if len(m.rows) != maxNames+1 {
		t.Fatalf("%d rows", len(m.rows))
	}
	if n := m.rows[Row{BotID: 1, Day: "2026-12-24", Kind: KindCommand, Name: "", Writer: r.writer}]; n != 50 {
		t.Fatalf("%d in the rest", n)
	}
}

func TestNilRecorderCountsNothing(t *testing.T) {
	var r *Recorder
	r.Add(1, KindPress, "")
	r.Request(1, 500)
	r.Connection(1, stargate.EndLost)
	r.Start(context.Background())
	r.Flush(context.Background())
}

type fakeSpaces map[int64]struct {
	members int
	origin  string
}

func (f fakeSpaces) CountMembers(_ context.Context, id int64) (int, error) { return f[id].members, nil }
func (f fakeSpaces) Origin(_ context.Context, id int64) string             { return f[id].origin }

func TestSpacesAreCountedByInstance(t *testing.T) {
	m := &memStore{}
	s := &Service{store: m, now: func() time.Time { return noon }, spaces: fakeSpaces{
		1: {10, ""}, 2: {5, "b.test"}, 3: {1, ""},
	}}
	bot := &auth.User{ID: 1, Spaces: []int64{1, 2, 3}}
	if err := s.count(context.Background(), bot); err != nil {
		t.Fatal(err)
	}
	rows, _ := m.Since(context.Background(), 1, "2026-12-01")
	got := sum(rows, noon, 7)
	if want := []Instance{{Domain: "", Spaces: 2, Members: 9}, {Domain: "b.test", Spaces: 1, Members: 4}}; !slices.Equal(got.Instances, want) {
		t.Fatalf("got %+v", got.Instances)
	}
	if d := got.Days[6]; *d.Spaces != 3 || *d.Members != 13 || got.Days[5].Spaces != nil {
		t.Fatalf("got %+v", got.Days)
	}
	// It leaves the space elsewhere the same day.
	bot.Spaces = []int64{1}
	if err := s.count(context.Background(), bot); err != nil {
		t.Fatal(err)
	}
	rows, _ = m.Since(context.Background(), 1, "2026-12-01")
	if got := sum(rows, noon, 7); len(got.Instances) != 1 || *got.Days[6].Spaces != 1 {
		t.Fatalf("got %+v", got)
	}
}

func TestSumShowsSpacesAsLastCounted(t *testing.T) {
	rows := []Row{
		{Day: "2026-12-22", Kind: kindSpaces, Name: "gone.test", Count: 4},
		{Day: "2026-12-23", Kind: kindSpaces, Name: "", Count: 2},
		{Day: "2026-12-22", Kind: KindFrom, Name: "gone.test", Count: 3},
		{Day: "2026-12-01", Kind: KindFrom, Name: "", Count: 9}, // before the days asked for
		{Day: "2026-12-23", Kind: KindMissed, Name: "play", Count: 2},
		{Day: "2026-12-23", Kind: KindDisconnect, Name: stargate.EndLost, Count: 1},
		{Day: "2026-12-23", Kind: KindDisconnect, Name: stargate.EndServer, Count: 2},
	}
	got := sum(rows, noon, 7)
	if want := []Instance{{Spaces: 2}, {Domain: "gone.test", Uses: 3}}; !slices.Equal(got.Instances, want) {
		t.Fatalf("got %+v", got.Instances)
	}
	if got.Connections.Lost != 1 || got.Connections.Dropped != 2 || got.Days[5].Disconnects != 3 || got.Commands[0].Missed != 2 {
		t.Fatalf("got %+v", got)
	}
	var dates []string
	for _, d := range got.Days {
		dates = append(dates, d.Date)
	}
	if len(dates) != 7 || dates[0] != "2026-12-18" || dates[6] != "2026-12-24" || !slices.IsSorted(dates) {
		t.Fatalf("days %v", dates)
	}
}
