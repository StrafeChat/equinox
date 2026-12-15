package db

import (
	"context"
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

func TestChunks(t *testing.T) {
	for _, n := range []int{0, 1, 99, 100, 101, 250} {
		values := make([]int, n)
		for i := range values {
			values[i] = i
		}
		chunks := Chunks(values)
		total, next := 0, 0
		for _, c := range chunks {
			if len(c) == 0 || len(c) > MaxINValues {
				t.Fatalf("n=%d: chunk of %d", n, len(c))
			}
			for _, v := range c {
				if v != next {
					t.Fatalf("n=%d: got %d, want %d", n, v, next)
				}
				next++
			}
			total += len(c)
		}
		if total != n || len(chunks) != (n+MaxINValues-1)/MaxINValues {
			t.Errorf("n=%d: %d values in %d chunks", n, total, len(chunks))
		}
	}
	// A chunk is capped, so appending to it never writes into the next one.
	values := make([]int, 150)
	first := Chunks(values)[0]
	_ = append(first, 7)
	if values[100] != 0 {
		t.Error("append to a chunk overwrote the next value")
	}
}

// Against a real Scylla, opt-in with DB_TEST_SCYLLA=host:port: one IN of more than
// MaxINValues partition keys is refused, and the same read through Chunks returns every row.
// It creates its own keyspace and drops it afterwards.
func TestChunksAgainstScylla(t *testing.T) {
	addr := os.Getenv("DB_TEST_SCYLLA")
	if addr == "" {
		t.Skip("set DB_TEST_SCYLLA=host:port to run against Scylla")
	}
	host, portStr, err := net.SplitHostPort(addr)
	if err != nil {
		t.Fatal(err)
	}
	port, _ := strconv.Atoi(portStr)
	keyspace := fmt.Sprintf("equinox_test_db_%d", time.Now().UnixNano())
	cluster := gocql.NewCluster(host)
	cluster.Port = port
	cluster.Timeout = 10 * time.Second
	admin, err := gocqlx.WrapSession(cluster.CreateSession())
	if err != nil {
		t.Fatal(err)
	}
	defer admin.Close()
	if err := admin.ExecStmt("CREATE KEYSPACE " + keyspace + " WITH replication = {'class': 'SimpleStrategy', 'replication_factor': 1}"); err != nil {
		t.Fatal(err)
	}
	defer func() { _ = admin.ExecStmt("DROP KEYSPACE " + keyspace) }()
	if err := admin.ExecStmt("CREATE TABLE " + keyspace + ".t (id bigint PRIMARY KEY, v text)"); err != nil {
		t.Fatal(err)
	}
	ctx := context.Background()
	const n = 250
	ids := make([]int64, n)
	for i := range ids {
		ids[i] = int64(i + 1)
		if err := admin.Session.Query("INSERT INTO "+keyspace+".t (id, v) VALUES (?, ?)", ids[i], "x").WithContext(ctx).Exec(); err != nil {
			t.Fatal(err)
		}
	}
	stmt := "SELECT id FROM " + keyspace + ".t WHERE id IN ?"
	var all []int64
	err = admin.Query(stmt, nil).WithContext(ctx).Bind(ids).SelectRelease(&all)
	if err == nil || !(strings.Contains(err.Error(), "IN list") ||
		(strings.Contains(err.Error(), "cartesian product size") && strings.Contains(err.Error(), "maximum 100"))) {
		t.Fatalf("one IN of %d keys: err %v (Scylla's limit may have been raised)", n, err)
	}
	got := map[int64]bool{}
	for _, chunk := range Chunks(ids) {
		var part []int64
		if err := admin.Query(stmt, nil).WithContext(ctx).Bind(chunk).SelectRelease(&part); err != nil {
			t.Fatal(err)
		}
		for _, v := range part {
			got[v] = true
		}
	}
	if len(got) != n {
		t.Errorf("chunked read returned %d of %d rows", len(got), n)
	}
}
