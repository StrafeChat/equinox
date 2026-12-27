package devices

import (
	"context"
	"errors"
	"fmt"
	"net"
	"os"
	"reflect"
	"strconv"
	"testing"
	"time"

	"github.com/gocql/gocql"
	"github.com/scylladb/gocqlx/v3"
)

func daysAgo(n int) time.Time {
	return time.Now().UTC().AddDate(0, 0, -n).Truncate(time.Millisecond)
}

func TestIdleDevices(t *testing.T) {
	cutoff := daysAgo(90)
	type dev struct {
		used, waiting int // days ago; waiting -1: nothing waits
		noKeys        bool
	}
	for name, tc := range map[string]struct {
		devs []dev
		want []int64 // 1-based device ids
	}{
		"unused beside one in use":        {[]dev{{used: 120, waiting: 118}, {used: 0, waiting: -1}}, []int64{1}},
		"the limit has not passed":        {[]dev{{used: 89, waiting: 89}, {used: 0, waiting: -1}}, nil},
		"nothing waits for it":            {[]dev{{used: 300, waiting: -1}, {used: 0, waiting: -1}}, nil},
		"it collects, though none noted":  {[]dev{{used: 300, waiting: 3}, {used: 0, waiting: -1}}, nil},
		"used lately, one message stuck":  {[]dev{{used: 2, waiting: 200}, {used: 0, waiting: -1}}, nil},
		"an account's only device stays":  {[]dev{{used: 400, waiting: 390}}, nil},
		"all unused: the latest stays":    {[]dev{{used: 200, waiting: 200}, {used: 100, waiting: 95}, {used: 150, waiting: 140}}, []int64{1, 3}},
		"latest judged by its queue":      {[]dev{{used: 120, waiting: 119}, {used: 200, waiting: 91}}, []int64{1}},
		"one never set up is no fallback": {[]dev{{used: 120, waiting: 118}, {used: 0, waiting: -1, noKeys: true}}, nil},
		"one never set up is not removed": {[]dev{{used: 0, waiting: -1}, {used: 300, waiting: 300, noKeys: true}}, nil},
		"no devices":                      {nil, nil},
	} {
		t.Run(name, func(t *testing.T) {
			var all []DeviceKeys
			waiting := map[int64]time.Time{}
			for i, d := range tc.devs {
				row := DeviceKeys{UserID: 1, DeviceID: int64(i + 1), KeysJSON: "{}", UpdatedAt: daysAgo(d.used)}
				if d.noKeys {
					row.KeysJSON = ""
				}
				if d.waiting >= 0 {
					waiting[row.DeviceID] = daysAgo(d.waiting)
				}
				all = append(all, row)
			}
			var got []int64
			for _, d := range idleDevices(all, waiting, cutoff) {
				got = append(got, d.DeviceID)
			}
			if !reflect.DeepEqual(got, tc.want) {
				t.Fatalf("removes %v, want %v", got, tc.want)
			}
		})
	}
}

// DEVICES_TEST_SCYLLA=127.0.0.1:9042 runs the sweep against a real database, in a keyspace of
// its own (equinox_test_devices_<n>) that is dropped afterwards. It never touches an
// application keyspace and never runs cmd/migrate.
func scratchRepo(t *testing.T) (*repo, gocqlx.Session) {
	t.Helper()
	addr := os.Getenv("DEVICES_TEST_SCYLLA")
	if addr == "" {
		t.Skip("set DEVICES_TEST_SCYLLA=host:port to run the Scylla-backed device tests")
	}
	host, portStr, err := net.SplitHostPort(addr)
	if err != nil {
		t.Fatal(err)
	}
	cluster := gocql.NewCluster(host)
	if cluster.Port, err = strconv.Atoi(portStr); err != nil {
		t.Fatal(err)
	}
	cluster.Timeout = 10 * time.Second
	cluster.ConnectTimeout = 10 * time.Second
	admin, err := cluster.CreateSession()
	if err != nil {
		t.Fatal(err)
	}
	keyspace := fmt.Sprintf("equinox_test_devices_%d", time.Now().UnixNano())
	create := "CREATE KEYSPACE " + keyspace + " WITH replication = {'class': 'SimpleStrategy', 'replication_factor': 1}"
	if err := admin.Query(create + " AND tablets = {'enabled': false}").Exec(); err != nil {
		if err := admin.Query(create).Exec(); err != nil {
			t.Fatal(err)
		}
	}
	t.Cleanup(func() {
		if err := admin.Query("DROP KEYSPACE IF EXISTS " + keyspace).Exec(); err != nil {
			t.Errorf("drop keyspace %s: %v", keyspace, err)
		}
		admin.Close()
	})
	cluster.Keyspace = keyspace
	session, err := gocqlx.WrapSession(cluster.CreateSession())
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(session.Close)
	for _, stmt := range []string{
		`CREATE TABLE device_keys (user_id bigint, device_id bigint, keys_json text, created_at timestamp,
			updated_at timestamp, session_id bigint, PRIMARY KEY (user_id, device_id))`,
		`CREATE TABLE revoked_devices (user_id bigint, device_id bigint, revoked_at timestamp, revoked_by bigint,
			PRIMARY KEY (user_id, device_id))`,
		`CREATE TABLE device_one_time_keys (user_id bigint, device_id bigint, key_id text, key_json text,
			is_fallback boolean, created_at timestamp, PRIMARY KEY ((user_id, device_id), key_id))`,
		`CREATE TABLE to_device_messages (recipient_user_id bigint, recipient_device_id bigint, message_id bigint,
			sender_user_id bigint, sender_device_id bigint, sender_fid text, event_type text, content_json text,
			created_at timestamp, PRIMARY KEY ((recipient_user_id, recipient_device_id), message_id))
			WITH CLUSTERING ORDER BY (message_id ASC)`,
	} {
		if err := session.ExecStmt(stmt); err != nil {
			t.Fatal(err)
		}
	}
	return &repo{session: session}, session
}

func TestIdleSweepLive(t *testing.T) {
	r, session := scratchRepo(t)
	s := &Service{repo: r}
	ctx := context.Background()
	add := func(user, device int64, used, waiting int) {
		t.Helper()
		if err := r.UpsertDeviceKeys(ctx, user, device, `{"k":1}`, 0); err != nil {
			t.Fatal(err)
		}
		if err := session.Session.Query("UPDATE device_keys SET updated_at = ? WHERE user_id = ? AND device_id = ?", daysAgo(used), user, device).Exec(); err != nil {
			t.Fatal(err)
		}
		if err := r.AddOneTimeKeys(ctx, user, device, []OneTimeKey{{KeyID: "a", KeyJSON: "{}"}}); err != nil {
			t.Fatal(err)
		}
		if waiting >= 0 {
			if err := r.AddToDeviceMessages(ctx, []ToDeviceMessage{
				{RecipientUserID: user, RecipientDeviceID: device, MessageID: 1, CreatedAt: daysAgo(waiting)},
				{RecipientUserID: user, RecipientDeviceID: device, MessageID: 2, CreatedAt: daysAgo(0)},
			}); err != nil {
				t.Fatal(err)
			}
		}
	}
	has := func(user, device int64) bool {
		t.Helper()
		d, err := r.GetDeviceKeys(ctx, user, device)
		if err != nil {
			t.Fatal(err)
		}
		return d != nil
	}
	add(1, 10, 120, 118) // unused, beside
	add(1, 11, 0, -1)    // one in use
	add(2, 20, 200, 199) // someone away with one device
	add(3, 30, 200, 150) // away with two:
	add(3, 31, 100, 99)  // the later one stays
	add(4, 40, 120, 118) // comes back just before the sweep
	add(4, 41, 0, -1)

	if msgs, err := s.PollToDevice(ctx, 4, 40, SignIn{}); err != nil || len(msgs) != 2 {
		t.Fatalf("poll: %d messages, %v", len(msgs), err)
	}
	n, err := s.removeIdleDevices(ctx, daysAgo(90))
	if err != nil || n != 2 {
		t.Fatalf("removed %d (%v), want 2", n, err)
	}
	for _, want := range []struct {
		user, device int64
		stays        bool
	}{{1, 10, false}, {1, 11, true}, {2, 20, true}, {3, 30, false}, {3, 31, true}, {4, 40, true}, {4, 41, true}} {
		if has(want.user, want.device) != want.stays {
			t.Errorf("device %d: stays = %v, want %v", want.device, !want.stays, want.stays)
		}
	}
	if msgs, _ := r.ListToDeviceMessages(ctx, 1, 10, 0); len(msgs) != 0 {
		t.Errorf("%d messages still wait for a removed device", len(msgs))
	}
	if c, _, _ := r.CountOneTimeKeys(ctx, 1, 10); c != 0 {
		t.Errorf("a removed device still has %d one-time keys", c)
	}
	if n, err := s.removeIdleDevices(ctx, daysAgo(90)); err != nil || n != 0 {
		t.Fatalf("a second round removed %d (%v)", n, err)
	}

	// A device that came back between the read and the delete stays, keys and queue included.
	stale := daysAgo(100)
	if ok, err := r.DeleteDeviceIfUnused(ctx, 3, 31, stale.Add(-time.Hour)); err != nil || ok {
		t.Fatalf("deleted a device whose last use had moved on (%v)", err)
	}
	if c, _, _ := r.CountOneTimeKeys(ctx, 3, 31); c != 1 {
		t.Fatal("its one-time keys went anyway")
	}

	// A removed device that polls is not brought back as an empty row; publishing its keys
	// again is what registers it, under the same id.
	if _, err := s.PollToDevice(ctx, 1, 10, SignIn{}); err != nil || has(1, 10) {
		t.Fatalf("a poll brought back a removed device (%v)", err)
	}
	if err := r.TouchDevice(ctx, 1, 10, daysAgo(0), 0); err != nil || has(1, 10) {
		t.Fatalf("a touch brought back a removed device (%v)", err)
	}
	if _, err := s.UploadKeys(ctx, 1, 10, SignIn{}, &UploadKeysInput{DeviceKeys: []byte(`{"device_id":"10"}`)}); err != nil || !has(1, 10) {
		t.Fatalf("a returning device could not register again: %v", err)
	}
}

type failingRepo struct{ Repository }

func (failingRepo) GetDeviceKeys(context.Context, int64, int64) (*DeviceKeys, error) {
	return nil, errors.New("database down")
}
func (failingRepo) ListToDeviceMessages(context.Context, int64, int64, int) ([]ToDeviceMessage, error) {
	return []ToDeviceMessage{{MessageID: 1}}, nil
}

// Noting the use is bookkeeping; a device must get its keys without it.
func TestPollWorksWhenUseCannotBeNoted(t *testing.T) {
	msgs, err := (&Service{repo: failingRepo{}}).PollToDevice(context.Background(), 1, 2, SignIn{})
	if err != nil || len(msgs) != 1 {
		t.Fatalf("got %d messages, %v", len(msgs), err)
	}
}
