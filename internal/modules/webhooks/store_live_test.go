package webhooks

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"errors"
	"fmt"
	"net"
	"os"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/gocql/gocql"
	"github.com/redis/go-redis/v9"
	"github.com/scylladb/gocqlx/v3"

	"github.com/StrafeChat/equinox/internal/config"
	"github.com/StrafeChat/equinox/internal/id"
	"github.com/StrafeChat/equinox/internal/modules/messages"
)

// The webhooks repository and the message columns of migration 055 against a real Scylla,
// and the execute budgets against a real Redis. Opt-in:
//
//	WEBHOOKS_TEST_SCYLLA=127.0.0.1:9042  creates its own keyspace (equinox_test_webhooks_<n>)
//	                                     holding only the tables these touch, built from the
//	                                     migration file itself, and drops it afterwards. It
//	                                     never touches an application keyspace and never
//	                                     runs cmd/migrate.
//	WEBHOOKS_TEST_REDIS=redis://host:port/db  uses keys under a random prefix and deletes them.

func scratchKeyspace(t *testing.T) gocqlx.Session {
	t.Helper()
	addr := os.Getenv("WEBHOOKS_TEST_SCYLLA")
	if addr == "" {
		t.Skip("set WEBHOOKS_TEST_SCYLLA=host:port to run the Scylla-backed webhook tests")
	}
	host, portStr, err := net.SplitHostPort(addr)
	if err != nil {
		t.Fatalf("WEBHOOKS_TEST_SCYLLA: %v", err)
	}
	port, err := strconv.Atoi(portStr)
	if err != nil {
		t.Fatal(err)
	}
	keyspace := fmt.Sprintf("equinox_test_webhooks_%d", time.Now().UnixNano())
	if keyspace == os.Getenv("SCYLLA_KEYSPACE") {
		t.Fatalf("refusing to use keyspace %q", keyspace)
	}
	cluster := gocql.NewCluster(host)
	cluster.Port = port
	// Dropping the scratch keyspace may snapshot every table before returning.
	cluster.Timeout = 60 * time.Second
	cluster.ConnectTimeout = 10 * time.Second
	cluster.Consistency = gocql.Quorum
	admin, err := cluster.CreateSession()
	if err != nil {
		t.Fatalf("scylla: %v", err)
	}
	var existing string
	if err := admin.Query("SELECT keyspace_name FROM system_schema.keyspaces WHERE keyspace_name = ?", keyspace).Scan(&existing); err == nil {
		admin.Close()
		t.Fatalf("keyspace %q already exists; refusing to touch it", keyspace)
	} else if !errors.Is(err, gocql.ErrNotFound) {
		admin.Close()
		t.Fatal(err)
	}
	create := "CREATE KEYSPACE " + keyspace + " WITH replication = {'class': 'SimpleStrategy', 'replication_factor': 1}"
	if err := admin.Query(create + " AND tablets = {'enabled': false}").Exec(); err != nil {
		if err2 := admin.Query(create).Exec(); err2 != nil {
			admin.Close()
			t.Fatalf("create keyspace: %v / %v", err, err2)
		}
	}
	t.Cleanup(func() {
		if err := admin.Query("DROP KEYSPACE IF EXISTS " + keyspace).Exec(); err != nil {
			t.Errorf("drop keyspace %s: %v", keyspace, err)
		}
		admin.Close()
	})
	// The messages table as migrations 007 + the ALTERs leave it (the columns the repository
	// selects), stub users and spaces tables, then the CREATE TABLE and relevant ALTER statements of 055 and 057, and what
	// 083 and 084 add to messages, from the files.
	stmts := []string{
		`CREATE TABLE messages (room_id bigint, id bigint, sender_id bigint, sender_device_id bigint, ciphertext text,
			reply_to_id bigint, created_at timestamp, updated_at timestamp, deleted_at timestamp, mentions set<bigint>,
			mention_everyone boolean, mention_roles set<bigint>, embeds text, attachments text, system_type text,
			system_payload text, thread_id bigint, pinned_at timestamp, pinned_by bigint, plaintext text,
			PRIMARY KEY (room_id, id)) WITH CLUSTERING ORDER BY (id DESC)`,
		// Just enough of users and spaces for 055's two consent columns.
		`CREATE TABLE users (id bigint PRIMARY KEY, username text)`,
		`CREATE TABLE spaces (id bigint PRIMARY KEY, name text)`,
	}
	for _, filename := range []string{"055_webhooks_and_bridges.cql", "057_announcements_and_forwarding.cql", "083_application_commands.cql", "084_message_components.cql"} {
		raw, err := os.ReadFile("../../../migrations/" + filename)
		if err != nil {
			t.Fatal(err)
		}
		for _, stmt := range strings.Split(stripComments(string(raw)), ";") {
			stmt = strings.TrimSpace(stmt)
			if strings.HasPrefix(stmt, "ALTER TABLE rooms ") {
				continue // this fixture does not contain rooms
			}
			if filename >= "083" && !strings.HasPrefix(stmt, "ALTER TABLE messages ") {
				continue // the commands' own tables are not this module's
			}
			if strings.HasPrefix(stmt, "CREATE TABLE") || strings.HasPrefix(stmt, "ALTER TABLE") {
				stmts = append(stmts, stmt)
			}
		}
	}
	qualify := strings.NewReplacer(
		"CREATE TABLE IF NOT EXISTS ", "CREATE TABLE IF NOT EXISTS "+keyspace+".",
		"CREATE TABLE messages", "CREATE TABLE "+keyspace+".messages",
		"ALTER TABLE messages", "ALTER TABLE "+keyspace+".messages",
		"ALTER TABLE webhooks", "ALTER TABLE "+keyspace+".webhooks",
		"CREATE TABLE users", "CREATE TABLE "+keyspace+".users",
		"ALTER TABLE users", "ALTER TABLE "+keyspace+".users",
		"CREATE TABLE spaces", "CREATE TABLE "+keyspace+".spaces",
		"ALTER TABLE spaces", "ALTER TABLE "+keyspace+".spaces",
	)
	for _, stmt := range stmts {
		if err := admin.Query(qualify.Replace(stmt)).Exec(); err != nil {
			t.Fatalf("%s: %v", stmt, err)
		}
	}
	cluster.Keyspace = keyspace
	cluster.Timeout = 10 * time.Second
	sess, err := gocqlx.WrapSession(cluster.CreateSession())
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(sess.Close)
	return sess
}

func stripComments(s string) string {
	var b strings.Builder
	for _, line := range strings.Split(s, "\n") {
		if i := strings.Index(line, "--"); i >= 0 {
			line = line[:i]
		}
		b.WriteString(line + "\n")
	}
	return b.String()
}

func TestRepositoryAgainstScylla(t *testing.T) {
	sess := scratchKeyspace(t)
	ctx := context.Background()
	r := NewRepository(sess)
	now := time.Now().UTC().Truncate(time.Millisecond)
	app := int64(77)
	a := &Webhook{ID: id.Next(), Type: TypeIncoming, SpaceID: 1, RoomID: 10, Name: "CI", TokenHash: HashToken("swh_a"), CreatorID: 5, ApplicationID: &app, CreatedAt: now, UpdatedAt: now}
	b := &Webhook{ID: id.Next(), Type: TypeIncoming, SpaceID: 1, RoomID: 11, Name: "Deploys", CreatorID: 5, CreatedAt: now, UpdatedAt: now}
	for _, w := range []*Webhook{a, b} {
		if err := r.Create(ctx, w); err != nil {
			t.Fatal(err)
		}
	}
	got, err := r.Get(ctx, a.ID)
	if err != nil || got == nil || got.Name != "CI" || got.ApplicationID == nil || *got.ApplicationID != 77 || got.LastUsedAt != nil || !TokenMatches("swh_a", got.TokenHash) {
		t.Fatalf("get %+v %v", got, err)
	}
	if n, _ := r.CountByRoom(ctx, 10); n != 1 {
		t.Errorf("room count %d", n)
	}
	if n, _ := r.CountBySpace(ctx, 1); n != 2 {
		t.Errorf("space count %d", n)
	}
	a.Name, a.MassMentions, a.UpdatedAt = "CI 2", true, now.Add(time.Second)
	if err := r.Update(ctx, a, ColName, ColMassMentions); err != nil {
		t.Fatal(err)
	}
	// Updating one field from an older read must not restore the old profile or token.
	a.TokenHash = HashToken("swh_rotated")
	if err := r.Update(ctx, a, ColTokenHash); err != nil {
		t.Fatal(err)
	}
	stale := *got
	stale.Avatar = "https://example.test/avatar.png"
	if err := r.Update(ctx, &stale, ColAvatar); err != nil {
		t.Fatal(err)
	}
	fresh, err := r.Get(ctx, a.ID)
	if err != nil || fresh == nil {
		t.Fatalf("read after selective updates: %v", err)
	}
	if fresh.Name != "CI 2" || !fresh.MassMentions || fresh.Avatar != stale.Avatar || !TokenMatches("swh_rotated", fresh.TokenHash) {
		t.Fatal("selective field update restored stale profile or token state")
	}
	if err := r.TouchLastUsed(ctx, a.ID, now); err != nil {
		t.Fatal(err)
	}
	a.RoomID = 11
	if err := r.Move(ctx, a, 10); err != nil {
		t.Fatal(err)
	}
	if l, _ := r.ListByRoom(ctx, 10); len(l) != 0 {
		t.Errorf("room 10 still lists %v", l)
	}
	l, _ := r.ListByRoom(ctx, 11)
	if len(l) != 2 {
		t.Fatalf("room 11 lists %d", len(l))
	}
	for _, w := range l {
		if w.ID == a.ID && (w.Name != "CI 2" || !w.MassMentions || w.RoomID != 11 || w.LastUsedAt == nil) {
			t.Errorf("moved row %+v", w)
		}
	}
	if s, _ := r.ListBySpace(ctx, 1); len(s) != 2 {
		t.Errorf("space lists %d", len(s))
	}
	if err := r.Delete(ctx, a); err != nil {
		t.Fatal(err)
	}
	if got, _ := r.Get(ctx, a.ID); got != nil {
		t.Errorf("deleted row %+v", got)
	}
	// A late update after the delete leaves a partial row, which is not a webhook.
	_ = r.TouchLastUsed(ctx, a.ID, now)
	if got, _ := r.Get(ctx, a.ID); got != nil {
		t.Errorf("partial row read as a webhook: %+v", got)
	}
	if n, _ := r.CountBySpace(ctx, 1); n != 1 {
		t.Errorf("space count after delete %d", n)
	}
}

func TestMessageColumnsAgainstScylla(t *testing.T) {
	sess := scratchKeyspace(t)
	ctx := context.Background()
	repo := messages.NewRepository(sess)
	wid := id.Next()
	m := &messages.Message{RoomID: 10, ID: id.Next(), SenderID: wid, WebhookID: &wid, Plaintext: "build passed", Mentions: []int64{3}}
	m.SetMasquerade(&messages.Masquerade{Kind: messages.MasqueradeWebhook, Name: "CI", Avatar: "https://img.example/a.png", WebhookName: "CI"})
	if err := repo.Create(ctx, m); err != nil {
		t.Fatal(err)
	}
	plain := &messages.Message{RoomID: 10, ID: id.Next(), SenderID: 4, Plaintext: "a person"}
	if err := repo.Create(ctx, plain); err != nil {
		t.Fatal(err)
	}
	got, err := repo.GetByID(ctx, 10, m.ID)
	if err != nil || got == nil || !got.IsWebhookMessage() || got.Masquerade().Name != "CI" {
		t.Fatalf("webhook message %+v %v", got, err)
	}
	if p, _ := repo.GetByID(ctx, 10, plain.ID); p.WebhookID != nil || p.Masquerade() != nil {
		t.Errorf("a person's message %+v", p)
	}
	got.Plaintext, got.Mentions = "build passed (retried)", nil
	if err := repo.UpdateWebhookMessage(ctx, got); err != nil {
		t.Fatal(err)
	}
	page, err := repo.List(ctx, 10, nil, 10)
	if err != nil || len(page) != 2 {
		t.Fatalf("list %v %v", page, err)
	}
	for _, row := range page {
		if row.ID == m.ID && (row.Plaintext != "build passed (retried)" || len(row.Mentions) != 0 || row.Masquerade() == nil) {
			t.Errorf("edited row %+v", row)
		}
	}
}

func TestBudgetsAgainstRedis(t *testing.T) {
	raw := os.Getenv("WEBHOOKS_TEST_REDIS")
	if raw == "" {
		t.Skip("set WEBHOOKS_TEST_REDIS=redis://host:port/db to run the Redis-backed budget tests")
	}
	opts, err := redis.ParseURL(raw)
	if err != nil {
		t.Fatal(err)
	}
	rdb := redis.NewClient(opts)
	ctx := context.Background()
	if err := rdb.Ping(ctx).Err(); err != nil {
		t.Fatalf("redis: %v", err)
	}
	b := make([]byte, 6)
	_, _ = rand.Read(b)
	prefix := "test:webhooks:" + hex.EncodeToString(b) + ":"
	t.Cleanup(func() {
		keys, _ := rdb.Keys(context.Background(), prefix+"*").Result()
		if len(keys) > 0 {
			_ = rdb.Del(context.Background(), keys...).Err()
		}
		_ = rdb.Close()
	})
	l := limiter{rdb: rdb, prefix: prefix}
	rate := config.Rate{Max: 5, Per: 300 * time.Millisecond}
	for i := 0; i < 5; i++ {
		if ok, _, _ := l.hit(ctx, "k", rate); !ok {
			t.Fatalf("hit %d refused", i)
		}
	}
	ok, _, retry := l.hit(ctx, "k", rate)
	if ok || retry <= 0 || retry > rate.Per {
		t.Fatalf("6th: ok=%v retry=%v", ok, retry)
	}
	if spent, _ := l.spent(ctx, "k", rate); !spent {
		t.Error("spent says no")
	}
	time.Sleep(rate.Per + 100*time.Millisecond)
	if ok, _, _ := l.hit(ctx, "k", rate); !ok {
		t.Error("the window did not reset")
	}
}

// The bridge tables of 055 (bridge_store.go) against a real Scylla: the bridge row and its
// indexes, puppets (written with a TTL, read by id), blocks, the idempotency claim (a
// lightweight transaction), the id map in both directions, its cascades, and consent.
func TestBridgeStoreAgainstScylla(t *testing.T) {
	sess := scratchKeyspace(t)
	ctx := context.Background()
	repo := NewRepository(sess)
	st := NewBridgeStore(sess)
	now := time.Now().UTC().Truncate(time.Millisecond)
	app := int64(70)
	br := &Webhook{ID: id.Next(), Type: TypeBridge, SpaceID: 1, RoomID: 10, Name: "Discord #general", CreatorID: app, ApplicationID: &app,
		Platform: "discord", Driver: DriverBot, State: StateActive, Remote: `{"name":"Example #general"}`, CreatedAt: now, UpdatedAt: now}
	br.SetBridgeSettings(DefaultBridgeSettings())
	hook := &Webhook{ID: id.Next(), Type: TypeIncoming, SpaceID: 1, RoomID: 10, Name: "CI", CreatorID: 5, CreatedAt: now, UpdatedAt: now}
	for _, w := range []*Webhook{br, hook} {
		if err := repo.Create(ctx, w); err != nil {
			t.Fatal(err)
		}
	}
	got, err := repo.Get(ctx, br.ID)
	if err != nil || got == nil || !got.IsBridge() || got.DriverID() != app || got.Platform != "discord" || got.RemoteInfo().Name != "Example #general" || !got.BridgeSettings().ReplyPings {
		t.Fatalf("bridge row %+v %v", got, err)
	}
	if ids, _ := st.BridgeIDsBySpace(ctx, 1); len(ids) != 1 || ids[0] != br.ID {
		t.Errorf("bridges of the space %v", ids)
	}
	if ids, _ := st.ListByApplication(ctx, app); len(ids) != 1 || ids[0] != br.ID {
		t.Errorf("bridges of the application %v", ids)
	}

	// Puppets: by external id and by puppet id; a short TTL forgets them by itself.
	alice := &Puppet{BridgeID: br.ID, ExternalUserID: "81726354", PuppetID: id.Next(), Name: "Alice", Avatar: "https://cdn.discordapp.com/a.png",
		ProfileURL: "https://discord.com/users/81726354", LastSeenAt: now, LookalikeID: 2, LookalikeName: "alice"}
	if err := st.PutPuppet(ctx, alice, 24*time.Hour); err != nil {
		t.Fatal(err)
	}
	if p, err := st.GetPuppet(ctx, br.ID, "81726354"); err != nil || p == nil || p.PuppetID != alice.PuppetID || p.LookalikeName != "alice" || p.ProfileURL == "" {
		t.Fatalf("puppet %+v %v", p, err)
	}
	if p, _ := st.GetPuppetByID(ctx, alice.PuppetID); p == nil || p.ExternalUserID != "81726354" {
		t.Errorf("by id %+v", p)
	}
	brief := &Puppet{BridgeID: br.ID, ExternalUserID: "brief", PuppetID: id.Next(), Name: "Brief", LastSeenAt: now}
	if err := st.PutPuppet(ctx, brief, time.Second); err != nil {
		t.Fatal(err)
	}
	time.Sleep(2500 * time.Millisecond)
	if p, _ := st.GetPuppet(ctx, br.ID, "brief"); p != nil {
		t.Errorf("an expired puppet is still there: %+v", p)
	}
	if p, _ := st.GetPuppetByID(ctx, brief.PuppetID); p != nil {
		t.Errorf("an expired puppet's id still resolves: %+v", p)
	}

	// Blocks by external id outlive the puppet.
	if err := st.PutBlock(ctx, &Block{BridgeID: br.ID, ExternalUserID: "81726354", PuppetID: alice.PuppetID, Name: "Alice", BlockedAt: now, BlockedBy: 9, Reason: "spam"}); err != nil {
		t.Fatal(err)
	}
	if b, _ := st.GetBlock(ctx, br.ID, "81726354"); b == nil || b.PuppetID != alice.PuppetID || b.Reason != "spam" {
		t.Errorf("block %+v", b)
	}
	if l, _ := st.ListBlocks(ctx, br.ID, 50); len(l) != 1 {
		t.Errorf("blocks %v", l)
	}

	// The claim: one (bridge, external message, part) is one message, however often it is sent.
	in := &MapEntry{BridgeID: br.ID, ExternalMessageID: "1300", Part: 0, RoomID: 10, MessageID: id.Next(), Direction: DirectionInbound, PuppetID: alice.PuppetID}
	if prev, claimed, err := st.ClaimMap(ctx, in, time.Hour); err != nil || !claimed || prev != nil {
		t.Fatalf("first claim %v %v %v", prev, claimed, err)
	}
	again := *in
	again.MessageID = id.Next()
	prev, claimed, err := st.ClaimMap(ctx, &again, time.Hour)
	if err != nil || claimed || prev == nil || prev.MessageID != in.MessageID || prev.Direction != DirectionInbound || prev.PuppetID != alice.PuppetID {
		t.Fatalf("retry claimed %v %+v %v", claimed, prev, err)
	}
	if err := st.IndexMap(ctx, in, time.Hour); err != nil {
		t.Fatal(err)
	}
	// A Strafe message copied out, by its author.
	out := &MapEntry{BridgeID: br.ID, ExternalMessageID: "d-9", RoomID: 10, MessageID: id.Next(), Direction: DirectionOutbound, UserID: 4}
	if _, claimed, err := st.ClaimMap(ctx, out, time.Hour); err != nil || !claimed {
		t.Fatal(err)
	}
	if err := st.IndexMap(ctx, out, time.Hour); err != nil {
		t.Fatal(err)
	}
	if l, _ := st.LookupExternal(ctx, br.ID, "1300"); len(l) != 1 || l[0].MessageID != in.MessageID {
		t.Errorf("by external id %v", l)
	}
	if l, _ := st.LookupMessage(ctx, 10, out.MessageID); len(l) != 1 || l[0].ExternalMessageID != "d-9" || l[0].BridgeID != br.ID {
		t.Errorf("by message %v", l)
	}
	if l, _ := st.ListAuthorCopies(ctx, br.ID, 4); len(l) != 1 || l[0].ExternalMessageID != "d-9" {
		t.Errorf("author copies %v", l)
	}
	if l, _ := st.ListOutbound(ctx, br.ID); len(l) != 1 || l[0].UserID != 4 {
		t.Errorf("outbound %v", l)
	}
	// Forgetting a puppet takes its entries; the copies out stay.
	if err := st.DeletePuppetMap(ctx, br.ID, alice.PuppetID); err != nil {
		t.Fatal(err)
	}
	if l, _ := st.LookupExternal(ctx, br.ID, "1300"); len(l) != 0 {
		t.Errorf("puppet's entries left %v", l)
	}
	if l, _ := st.LookupMessage(ctx, 10, out.MessageID); len(l) != 1 {
		t.Errorf("a copy out went with the puppet: %v", l)
	}
	if err := st.DeletePuppet(ctx, alice); err != nil {
		t.Fatal(err)
	}
	if p, _ := st.GetPuppetByID(ctx, alice.PuppetID); p != nil {
		t.Errorf("forgotten puppet %+v", p)
	}
	if b, _ := st.GetBlock(ctx, br.ID, "81726354"); b == nil {
		t.Error("the block went with the puppet")
	}
	// Deleting the bridge takes everything of it.
	for _, f := range []func(context.Context, int64) error{st.DeleteBridgeMap, st.DeletePuppets, st.DeleteBlocks} {
		if err := f(ctx, br.ID); err != nil {
			t.Fatal(err)
		}
	}
	if l, _ := st.LookupExternal(ctx, br.ID, "d-9"); len(l) != 0 {
		t.Errorf("map left %v", l)
	}
	if l, _ := st.ListAuthorCopies(ctx, br.ID, 4); len(l) != 0 {
		t.Errorf("author copies left %v", l)
	}
	if l, _ := st.ListBlocks(ctx, br.ID, 50); len(l) != 0 {
		t.Errorf("blocks left %v", l)
	}
	if err := repo.Delete(ctx, br); err != nil {
		t.Fatal(err)
	}
	if ids, _ := st.ListByApplication(ctx, app); len(ids) != 0 {
		t.Errorf("application index left %v", ids)
	}

	// Consent: a member's choice per space, the account default, the space's mode - and the
	// last two never create a row for an account or space that isn't there.
	if err := st.SetSpaceConsent(ctx, 1, 4, "deny"); err != nil {
		t.Fatal(err)
	}
	if m, _ := st.SpaceConsent(ctx, 1); m[4] != "deny" {
		t.Errorf("space consent %v", m)
	}
	if err := st.SetSpaceConsent(ctx, 1, 4, ""); err != nil {
		t.Fatal(err)
	}
	if m, _ := st.SpaceConsent(ctx, 1); len(m) != 0 {
		t.Errorf("inherit left a row %v", m)
	}
	if err := sess.Session.Query("INSERT INTO users (id, username) VALUES (4, 'dana')").Exec(); err != nil {
		t.Fatal(err)
	}
	if err := sess.Session.Query("INSERT INTO spaces (id, name) VALUES (1, 'S')").Exec(); err != nil {
		t.Fatal(err)
	}
	if err := st.SetUserDefault(ctx, 4, "deny"); err != nil {
		t.Fatal(err)
	}
	if v, _ := st.UserDefault(ctx, 4); v != "deny" {
		t.Errorf("account default %q", v)
	}
	if err := st.SetUserDefault(ctx, 4, ""); err != nil {
		t.Fatal(err)
	}
	if v, _ := st.UserDefault(ctx, 4); v != "" {
		t.Errorf("cleared default %q", v)
	}
	if err := st.SetSpaceMode(ctx, 1, "optin"); err != nil {
		t.Fatal(err)
	}
	if v, _ := st.SpaceMode(ctx, 1); v != "optin" {
		t.Errorf("mode %q", v)
	}
	_ = st.SetUserDefault(ctx, 99, "deny")
	_ = st.SetSpaceMode(ctx, 98, "optin")
	var n int
	if err := sess.Session.Query("SELECT COUNT(*) FROM users WHERE id = 99").Scan(&n); err != nil || n != 0 {
		t.Errorf("a missing account got a row: %d %v", n, err)
	}
	if err := sess.Session.Query("SELECT COUNT(*) FROM spaces WHERE id = 98").Scan(&n); err != nil || n != 0 {
		t.Errorf("a missing space got a row: %d %v", n, err)
	}
}
