package messages

import (
	"context"
	"errors"
	"fmt"
	"net"
	"os"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/gocql/gocql"
	"github.com/scylladb/gocqlx/v3"
)

// History reads against a real Scylla, through the repository's own writes. Opt-in:
//
//	MESSAGES_TEST_SCYLLA=127.0.0.1:9042
//
// It creates its own keyspace (equinox_test_messages_<n>) holding only the messages tables,
// with every column the repository writes, and drops it afterwards. It never touches an
// application keyspace and never runs cmd/migrate.
func liveMessages(t *testing.T) (*repo, gocqlx.Session) {
	t.Helper()
	addr := os.Getenv("MESSAGES_TEST_SCYLLA")
	if addr == "" {
		t.Skip("set MESSAGES_TEST_SCYLLA=host:port to run the Scylla-backed history tests")
	}
	host, portStr, err := net.SplitHostPort(addr)
	if err != nil {
		t.Fatal(err)
	}
	port, _ := strconv.Atoi(portStr)
	cluster := gocql.NewCluster(host)
	cluster.Port = port
	cluster.Timeout = 10 * time.Second
	admin, err := gocqlx.WrapSession(cluster.CreateSession())
	if err != nil {
		t.Fatal(err)
	}
	keyspace := fmt.Sprintf("equinox_test_messages_%d", time.Now().UnixNano())
	// Like the application keyspaces: vnodes, not tablets.
	for _, stmt := range []string{
		"CREATE KEYSPACE " + keyspace + " WITH replication = {'class': 'NetworkTopologyStrategy', 'replication_factor': 1}" + tabletsClause(),
		`CREATE TABLE ` + keyspace + `.messages (
			room_id bigint, id bigint, sender_id bigint, sender_device_id bigint, ciphertext text,
			plaintext text, reply_to_id bigint, mentions set<bigint>, mention_everyone boolean,
			mention_roles set<bigint>, system_type text, system_payload text, attachments text,
			embeds text, created_at timestamp, updated_at timestamp, deleted_at timestamp,
			pinned_at timestamp, pinned_by bigint, thread_id bigint, webhook_id bigint, masquerade text,
			flags int, reference text, snapshot text, interaction text, components text,
			PRIMARY KEY (room_id, id)
		) WITH CLUSTERING ORDER BY (id DESC) AND caching = {'keys': 'ALL', 'rows_per_partition': 'ALL'}`,
		`CREATE TABLE ` + keyspace + `.message_edits (
			room_id bigint, message_id bigint, written_at timestamp, sender_id bigint, plaintext text,
			PRIMARY KEY (room_id, message_id, written_at)
		)`,
	} {
		err := admin.ExecStmt(stmt)
		// Scylla 5.4 predates tablets and already uses vnodes. Newer versions
		// need the explicit opt-out; only retry the specific unsupported property.
		if err != nil && strings.Contains(err.Error(), "Unknown property 'tablets'") {
			err = admin.ExecStmt(strings.TrimSuffix(stmt, " AND tablets = {'enabled': false}"))
		}
		if err != nil {
			admin.Close()
			t.Fatal(err)
		}
	}
	t.Cleanup(func() {
		_ = admin.ExecStmt("DROP KEYSPACE " + keyspace)
		admin.Close()
	})
	cluster.Keyspace = keyspace
	s, err := gocqlx.WrapSession(cluster.CreateSession())
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(s.Close)
	return &repo{session: s}, s
}

func ids(ms []Message) []int64 {
	out := make([]int64, len(ms))
	for i, m := range ms {
		out[i] = m.ID
	}
	return out
}

// The delete path's own reads leave Scylla 2025.4 in a state where a reversed read (ORDER BY
// id ASC on this id DESC table) misses rows for about 12 seconds: deleting a room's newest
// message reads the message before it (List with a cursor, stopping early), and a message
// posted right after was then missing from "newer than" reads. Native-order reads were
// always right. Every read here must see every live message at once.
func TestLiveHistoryAfterDeletingTheNewestMessage(t *testing.T) {
	r, _ := liveMessages(t)
	ctx := context.Background()
	const room = int64(7)
	base := int64(2126000000000000000)
	next := base
	post := func() int64 {
		next += 1 << 22 // a millisecond apart, as snowflakes are
		if err := r.Create(ctx, &Message{RoomID: room, ID: next, SenderID: 1, Plaintext: "m"}); err != nil {
			t.Fatal(err)
		}
		return next
	}
	for i := 0; i < 40; i++ {
		post()
	}
	if _, err := r.List(ctx, room, nil, 50); err != nil {
		t.Fatal(err)
	}
	for round := 0; round < 3; round++ {
		start := post()
		mid := post()
		if _, err := r.SoftDelete(ctx, room, mid); err != nil {
			t.Fatal(err)
		}
		// What Service.Delete does when the deleted message was the room's newest.
		if _, err := r.List(ctx, room, &mid, 1); err != nil {
			t.Fatal(err)
		}
		end := post()
		after, err := r.ListAfter(ctx, room, start, 50)
		if err != nil {
			t.Fatal(err)
		}
		if got := ids(after); len(got) != 1 || got[0] != end {
			t.Fatalf("round %d: ListAfter(start) = %v, want [%d]", round, got, end)
		}
		around := start
		older, err := r.List(ctx, room, &around, 3)
		if err != nil || len(older) != 3 || older[0].ID >= start {
			t.Fatalf("round %d: List(before start) = %v, %v", round, ids(older), err)
		}
	}
}

// ListAfter reads in bounded id windows: a cursor far in the past, a quiet stretch, and a
// stretch denser than one window all return the messages closest to the cursor, in order,
// skipping deleted ones.
func TestLiveListAfterWindows(t *testing.T) {
	r, _ := liveMessages(t)
	ctx := context.Background()
	const room = int64(8)
	base := int64(2126000000000000000)
	var want []int64
	add := func(id int64, deleted bool) {
		if err := r.Create(ctx, &Message{RoomID: room, ID: id, SenderID: 1, Plaintext: "m"}); err != nil {
			t.Fatal(err)
		}
		if deleted {
			if _, err := r.SoftDelete(ctx, room, id); err != nil {
				t.Fatal(err)
			}
			return
		}
		want = append(want, id)
	}
	// A dense burst: 500 messages in one millisecond's worth of ids.
	for i := int64(1); i <= 500; i++ {
		add(base+i, i%7 == 0)
	}
	// Days of silence, then a few more.
	quiet := base + (3*24*3600*1000)<<22
	for i := int64(0); i < 5; i++ {
		add(quiet+i<<22, false)
	}
	for _, tc := range []struct {
		after int64
		limit int
	}{{base - (30*24*3600*1000)<<22, 50}, {base, 100}, {base + 250, 100}, {base + 499, 10}, {quiet - 1, 50}, {quiet + 4<<22, 50}} {
		got, err := r.ListAfter(ctx, room, tc.after, tc.limit)
		if err != nil {
			t.Fatal(err)
		}
		var exp []int64
		for _, id := range want {
			if id > tc.after && len(exp) < tc.limit {
				exp = append(exp, id)
			}
		}
		if fmt.Sprint(ids(got)) != fmt.Sprint(exp) {
			t.Errorf("ListAfter(%d, %d): got %d rows, want %d\n got %v\nwant %v", tc.after-base, tc.limit, len(got), len(exp), ids(got), exp)
		}
	}
	// What the retention job reads: from the beginning of time, and never the bound itself.
	for _, tc := range []struct {
		after, before int64
		limit         int
	}{{0, base + 100, 50}, {base + 60, base + 100, 50}, {0, quiet, 1000}, {base + 499, quiet + 3<<22, 50}, {0, base, 50}} {
		got, err := r.ListOlder(ctx, room, tc.after, tc.before, tc.limit)
		if err != nil {
			t.Fatal(err)
		}
		var exp []int64
		for _, id := range want {
			if id > tc.after && id < tc.before && len(exp) < tc.limit {
				exp = append(exp, id)
			}
		}
		if fmt.Sprint(ids(got)) != fmt.Sprint(exp) {
			t.Errorf("ListOlder(%d, %d): got %v, want %v", tc.after, tc.before, ids(got), exp)
		}
	}
}

// MESSAGES_TEST_TABLETS=1 creates the keyspace with tablets (Scylla's default for new
// keyspaces) instead of vnodes.
func tabletsClause() string {
	if os.Getenv("MESSAGES_TEST_TABLETS") == "1" {
		return ""
	}
	return " AND tablets = {'enabled': false}"
}

// Two requests can read the same message or reaction before either reaches
// Scylla. Only the conditional write winner can publish or change counters.
func TestLiveMutationWinners(t *testing.T) {
	r, session := liveMessages(t)
	ctx := t.Context()
	if err := session.ExecStmt(`CREATE TABLE message_reactions (room_id bigint, message_id bigint, emoji text, user_id bigint, created_at timestamp, PRIMARY KEY ((room_id,message_id),emoji,user_id))`); err != nil {
		t.Fatal(err)
	}
	m := &Message{RoomID: 7, ID: 9, SenderID: 11, Plaintext: "original"}
	if err := r.Create(ctx, m); err != nil {
		t.Fatal(err)
	}
	if err := r.AddReaction(ctx, 7, 9, 11, "👍"); err != nil {
		t.Fatal(err)
	}
	for name, remove := range map[string]func() (bool, error){
		"message":  func() (bool, error) { return r.SoftDelete(ctx, 7, 9) },
		"reaction": func() (bool, error) { return r.RemoveReaction(ctx, 7, 9, 11, "👍") },
	} {
		t.Run(name, func(t *testing.T) {
			type result struct {
				won bool
				err error
			}
			done := make(chan result, 2)
			for range 2 {
				go func() { won, err := remove(); done <- result{won, err} }()
			}
			winners := 0
			for range 2 {
				res := <-done
				if res.err != nil {
					t.Error(res.err)
				}
				if res.won {
					winners++
				}
			}
			if winners != 1 {
				t.Errorf("got %d successful mutations", winners)
			}
		})
	}
	if err := r.UpdateWebhookMessage(ctx, m); err != ErrMessageNotFound {
		t.Errorf("stale webhook edit: %v", err)
	}
	if changed, err := r.updateLive(ctx, []string{"plaintext"}, "stale", int64(7), int64(9)); err != nil || changed {
		t.Errorf("stale edit applied=%v err=%v", changed, err)
	}
	if changed, err := r.SoftDelete(ctx, 7, 10); err != nil || changed {
		t.Errorf("absent message applied=%v err=%v", changed, err)
	}
	if got, err := r.GetByID(ctx, 7, 9); err != nil || got == nil || got.DeletedAt == nil || got.Plaintext != "" {
		t.Fatalf("scrubbed row: %+v, %v", got, err)
	}
}

func TestLiveSearchCountsDeletedRowsAndResumes(t *testing.T) {
	r, _ := liveMessages(t)
	ctx := context.Background()
	for i := int64(1); i <= 3; i++ {
		if err := r.Create(ctx, &Message{RoomID: 7, ID: i, SenderID: 1, Plaintext: "match"}); err != nil {
			t.Fatal(err)
		}
	}
	if ok, err := r.SoftDelete(ctx, 7, 2); err != nil || !ok {
		t.Fatalf("delete: %v, %v", ok, err)
	}
	s := &Service{repo: r}
	got, floor, err := s.scanRoom(ctx, 7, &SearchOptions{}, "match", nil, 10, 2)
	if err != nil || len(got) != 1 || got[0].ID != 3 || floor != 2 {
		t.Fatalf("first page %v floor %d: %v", ids(got), floor, err)
	}
	got, floor, err = s.scanRoom(ctx, 7, &SearchOptions{}, "match", &floor, 10, 2)
	if err != nil || len(got) != 1 || got[0].ID != 1 || floor != 0 {
		t.Fatalf("last page %v floor %d: %v", ids(got), floor, err)
	}
}

// An edit writes its mentions only over the message it read.
func TestLiveEditWithMentions(t *testing.T) {
	r, session := liveMessages(t)
	ctx := context.Background()
	if err := r.Create(ctx, &Message{RoomID: 7, ID: 1, SenderID: 1, Plaintext: "hi", Mentions: []int64{5}, Flags: FlagPublished}); err != nil {
		t.Fatal(err)
	}
	from, _ := r.GetByID(ctx, 7, 1)
	to := &MentionWrite{From: from, To: Mentioned{Users: []int64{3, 4}, Roles: []int64{9}, Everyone: true, Here: true}}
	if m, err := r.Update(ctx, 7, 1, "", "one", nil, nil, to); err != nil || !m.MentionsHere() {
		t.Fatalf("%+v, %v", m, err)
	}
	got, _ := r.GetByID(ctx, 7, 1)
	if got.Plaintext != "one" || !got.mentioned().same(to.To) || got.Flags != FlagPublished|FlagMentionHere {
		t.Fatalf("stored %+v", got)
	}
	if _, err := r.Update(ctx, 7, 1, "", "late", nil, nil, to); !errors.Is(err, errEditRaced) {
		t.Errorf("an edit of what is gone: %v", err)
	}
	// Two at once from the same copy: one wins.
	done := make(chan error, 2)
	for i := range 2 {
		go func() {
			_, err := r.Update(ctx, 7, 1, "", fmt.Sprint("race ", i), nil, nil, &MentionWrite{From: got, To: Mentioned{Users: []int64{int64(i + 20)}}})
			done <- err
		}()
	}
	if a, b := <-done, <-done; (a == nil) == (b == nil) || !errors.Is(errors.Join(a, b), errEditRaced) {
		t.Errorf("raced: %v, %v", a, b)
	}
	if got, _ = r.GetByID(ctx, 7, 1); len(got.Mentions) != 1 || got.Plaintext != fmt.Sprint("race ", got.Mentions[0]-20) || got.MentionEveryone || got.Flags != FlagPublished {
		t.Errorf("stored %+v", got)
	}
	// A row from before flags has none at all.
	if err := session.ExecStmt("DELETE flags FROM messages WHERE room_id = 7 AND id = 1"); err != nil {
		t.Fatal(err)
	}
	from, _ = r.GetByID(ctx, 7, 1)
	if m, err := r.Update(ctx, 7, 1, "", "@here", nil, nil, &MentionWrite{From: from, To: Mentioned{Everyone: true, Here: true}}); err != nil || !m.MentionsHere() {
		t.Errorf("no flags: %+v, %v", m, err)
	}
	if ok, err := r.SoftDelete(ctx, 7, 1); err != nil || !ok {
		t.Fatal(ok, err)
	}
	from, _ = r.GetByID(ctx, 7, 1)
	if m, err := r.Update(ctx, 7, 1, "", "x", nil, nil, &MentionWrite{From: from}); m != nil || err != nil {
		t.Errorf("deleted: %+v, %v", m, err)
	}
}
