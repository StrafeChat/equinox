package spaces

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http/httptest"
	"os"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/gocql/gocql"
	"github.com/gofiber/fiber/v3"
	"github.com/scylladb/gocqlx/v3"
)

// Two HTTP servers share only their repository. Hold a delete after it has
// claimed the order. The concurrent reorder must read the post-delete roles;
// making a stale UPDATE fail isn't enough if it already moved other roles.
type observedRoleClaim struct {
	Repository
	attempt, claimed, proceed chan struct{}
}

func (r observedRoleClaim) BeginRoleWrite(ctx context.Context, spaceID int64) (context.Context, []SpaceRole, func(), error) {
	if r.attempt != nil {
		close(r.attempt)
	}
	work, roles, done, err := r.Repository.BeginRoleWrite(ctx, spaceID)
	if err == nil && r.claimed != nil {
		close(r.claimed)
		select {
		case <-r.proceed:
		case <-ctx.Done():
			done()
			return nil, nil, nil, ctx.Err()
		}
	}
	return work, roles, done, err
}

func TestRoleReorderAfterConcurrentHTTPDelete(t *testing.T) {
	r := roleFixtureRepo()
	deleter, _ := roleService(r)
	reorder, _ := roleService(r)
	claimed, attempted, proceed := make(chan struct{}), make(chan struct{}), make(chan struct{})
	var proceedOnce sync.Once
	release := func() { proceedOnce.Do(func() { close(proceed) }) }
	defer release()
	deleter.repo = observedRoleClaim{Repository: r, claimed: claimed, proceed: proceed}
	reorder.repo = observedRoleClaim{Repository: r, attempt: attempted}
	owner := int64(rfOwnerID)
	d := rolesApp(deleter, &owner)
	m := rolesApp(reorder, &owner)
	watch := func(ch <-chan struct{}) {
		t.Helper()
		select {
		case <-ch:
		case <-time.After(5 * time.Second):
			t.Fatal("role writer did not reach its claim")
		}
	}
	type reply struct {
		code int
		body string
		err  error
	}
	send := func(app *fiber.App, method, path, body string) <-chan reply {
		result := make(chan reply, 1)
		go func() {
			req := httptest.NewRequest(method, path, strings.NewReader(body))
			req.Header.Set("Content-Type", "application/json")
			res, err := app.Test(req, fiber.TestConfig{Timeout: 10 * time.Second, FailOnTimeout: true})
			if err != nil {
				result <- reply{err: err}
				return
			}
			defer res.Body.Close()
			data, err := io.ReadAll(res.Body)
			result <- reply{res.StatusCode, string(data), err}
		}()
		return result
	}
	dres := send(d, "DELETE", "/spaces/500/roles/53", "")
	watch(claimed)
	mres := send(m, "PATCH", "/spaces/500/roles", `[{"id":"53","position":1}]`)
	watch(attempted)
	release()
	if v := <-dres; v.code != 204 || v.err != nil {
		t.Fatalf("delete: %+v", v)
	}
	if v := <-mres; v.err != nil || v.code != 400 || errorOf(v.body) != "unknown role id" {
		t.Fatalf("reorder: %+v", v)
	}
	if role, err := r.GetSpaceRole(t.Context(), rfSpace, rfAdmin); err != nil || role != nil {
		t.Fatalf("deleted role: %v, %v", role, err)
	}
	if len(r.roleUpdates) != 0 {
		t.Fatalf("stale reorder wrote roles %v", r.roleUpdates)
	}
}

// Opt in with an isolated Scylla instance. Two independent sessions acquire
// the production distributed claim; no Go mutex or mocked CQL participates.
func TestLiveRoleWriteClaimAndNoResurrection(t *testing.T) {
	addr := os.Getenv("SPACES_TEST_SCYLLA")
	if addr == "" {
		t.Skip("set SPACES_TEST_SCYLLA=host:port")
	}
	host, port, err := net.SplitHostPort(addr)
	if err != nil {
		t.Fatal(err)
	}
	c := gocql.NewCluster(host)
	c.Port, err = strconv.Atoi(port)
	if err != nil {
		t.Fatal(err)
	}
	c.Timeout = 10 * time.Second
	connect := func() gocqlx.Session {
		t.Helper()
		s, err := gocqlx.WrapSession(c.CreateSession())
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(s.Close)
		return s
	}
	admin := connect()
	ks := fmt.Sprintf("equinox_roles_test_%d", time.Now().UnixNano())
	if err := admin.ExecStmt("CREATE KEYSPACE " + ks + " WITH replication = {'class':'NetworkTopologyStrategy','replication_factor':1}"); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = admin.ExecStmt("DROP KEYSPACE " + ks) })
	c.Keyspace = ks
	a, b := connect(), connect()
	for _, stmt := range []string{
		"CREATE TABLE cluster_leases (name text PRIMARY KEY, owner_token text, generation bigint, lease_expires_at timestamp, updated_at timestamp)",
		"CREATE TABLE space_roles (space_id bigint, id bigint, name text, permissions bigint, position int, color int, hoist boolean, mentionable boolean, bot_id bigint, created_at timestamp, updated_at timestamp, PRIMARY KEY (space_id,id))",
	} {
		if err := a.ExecStmt(stmt); err != nil {
			t.Fatal(err)
		}
	}
	first, second := NewRepository(a), NewRepository(b)
	ctx := t.Context()
	stale := &SpaceRole{SpaceID: 8, ID: 9, Name: "old", Position: 1, CreatedAt: time.Now(), UpdatedAt: time.Now()}
	if err := first.InsertSpaceRole(ctx, stale); err != nil {
		t.Fatal(err)
	}
	work, roles, release, err := first.BeginRoleWrite(ctx, 8)
	if err != nil {
		t.Fatal(err)
	}
	releaseOnce := sync.OnceFunc(release)
	defer releaseOnce()
	if len(roles) != 1 {
		t.Fatalf("got %d guarded roles", len(roles))
	}
	short, cancel := context.WithTimeout(ctx, 150*time.Millisecond)
	defer cancel()
	if _, _, done, err := second.BeginRoleWrite(short, 8); err == nil {
		done()
		t.Fatal("a second replica claimed the same role list")
	} else if !errors.Is(short.Err(), context.DeadlineExceeded) {
		t.Fatalf("claim failed before deadline: %v", err)
	}
	if err := first.DeleteSpaceRole(work, 8, 9); err != nil {
		t.Fatal(err)
	}
	releaseOnce()
	other, current, done, err := second.BeginRoleWrite(ctx, 8)
	if err != nil {
		t.Fatal(err)
	}
	defer done()
	if len(current) != 0 {
		t.Fatalf("next writer read pre-delete list: %+v", current)
	}
	if err := second.UpdateSpaceRole(other, stale); !errors.Is(err, ErrRoleNotFound) {
		t.Fatalf("stale update: %v", err)
	}
	if err := second.UpdateSpaceRolePermissions(other, 8, 9, 123, time.Now()); err != nil {
		t.Fatalf("backfill: %v", err)
	}
	if row, err := first.GetSpaceRole(ctx, 8, 9); err != nil || row != nil {
		t.Fatalf("deleted role: %+v, %v", row, err)
	}
}
