package main

import (
	"fmt"
	"net"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/gocql/gocql"
)

// This only uses a new, disposable keyspace. It proves schema lifecycle safety and
// preservation of opaque key records; it does not prove client key recovery or a
// previous platform release's compatibility.
func TestMigrationLifecycleLive(t *testing.T) {
	addr := os.Getenv("MIGRATIONS_TEST_SCYLLA")
	if addr == "" {
		t.Skip("set MIGRATIONS_TEST_SCYLLA=host:port to check the migration lifecycle")
	}
	host, portText, err := net.SplitHostPort(addr)
	if err != nil {
		t.Fatal(err)
	}
	port, err := strconv.Atoi(portText)
	if err != nil {
		t.Fatal(err)
	}
	cluster := gocql.NewCluster(host)
	cluster.Port = port
	cluster.Timeout = 30 * time.Second
	admin, err := cluster.CreateSession()
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(admin.Close)
	keyspace := fmt.Sprintf("equinox_test_migration_%d", time.Now().UnixNano())
	var existing string
	err = admin.Query("SELECT keyspace_name FROM system_schema.keyspaces WHERE keyspace_name = ?", keyspace).Scan(&existing)
	if err != gocql.ErrNotFound {
		t.Fatalf("cannot establish that fixture keyspace is absent: %v", err)
	}
	t.Cleanup(func() {
		if err := admin.Query("DROP KEYSPACE IF EXISTS " + keyspace).Exec(); err != nil {
			t.Errorf("cleanup fixture: %v", err)
		}
	})

	tmp := t.TempDir()
	binary := filepath.Join(tmp, "migrate")
	build := exec.Command("go", "build", "-o", binary, ".")
	if output, err := build.CombinedOutput(); err != nil {
		t.Fatalf("build migration tool: %v\n%s", err, output)
	}
	dir, err := filepath.Abs("../../migrations")
	if err != nil {
		t.Fatal(err)
	}
	run := func(extra ...string) (string, error) {
		args := []string{"-hosts", host, "-port", portText, "-keyspace", keyspace, "-dir", dir}
		cmd := exec.Command(binary, append(args, extra...)...)
		cmd.Env = append(os.Environ(), "ENV_FILE=/dev/null", "FEDERATION=false",
			"TOTP_ENCRYPTION_KEY="+strings.Repeat("0", 64))
		output, err := cmd.CombinedOutput()
		return string(output), err
	}
	if output, err := run("-create-keyspace"); err != nil {
		t.Fatalf("fresh migrations: %v\n%s", err, output)
	}
	const device = `{"fixture":"opaque device claim"}`
	const backup = "opaque-wrapped-backup-fixture"
	if err := admin.Query("INSERT INTO "+keyspace+".device_keys (user_id, device_id, keys_json) VALUES (1, 2, ?)", device).Exec(); err != nil {
		t.Fatal(err)
	}
	if err := admin.Query("INSERT INTO "+keyspace+".key_backup_versions (user_id, version, wrapped_private_key) VALUES (1, 1, ?)", backup).Exec(); err != nil {
		t.Fatal(err)
	}
	assertKeys := func() {
		t.Helper()
		var got string
		if err := admin.Query("SELECT keys_json FROM " + keyspace + ".device_keys WHERE user_id=1 AND device_id=2").Scan(&got); err != nil || got != device {
			t.Fatalf("device key record changed: %q / %v", got, err)
		}
		if err := admin.Query("SELECT wrapped_private_key FROM " + keyspace + ".key_backup_versions WHERE user_id=1 AND version=1").Scan(&got); err != nil || got != backup {
			t.Fatalf("backup record changed: %q / %v", got, err)
		}
	}
	if output, err := run(); err != nil || !strings.Contains(output, "up to date:") {
		t.Fatalf("idempotent rerun: %v\n%s", err, output)
	}
	assertKeys()

	// Add one synthetic additive migration to a copy of the real migration directory.
	// Old files must remain tracked, especially destructive migration 019.
	copyDir := filepath.Join(tmp, "migrations")
	if err := os.Mkdir(copyDir, 0700); err != nil {
		t.Fatal(err)
	}
	files, err := filepath.Glob(filepath.Join(dir, "*.cql"))
	if err != nil {
		t.Fatal(err)
	}
	for _, file := range files {
		data, err := os.ReadFile(file)
		if err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(copyDir, filepath.Base(file)), data, 0600); err != nil {
			t.Fatal(err)
		}
	}
	if err := os.WriteFile(filepath.Join(copyDir, "999_release_fixture.cql"), []byte("CREATE TABLE release_fixture (id int PRIMARY KEY);"), 0600); err != nil {
		t.Fatal(err)
	}
	dir = copyDir
	if output, err := run(); err != nil || !strings.Contains(output, "done: 1 applied,") {
		t.Fatalf("additive upgrade: %v\n%s", err, output)
	}
	assertKeys()

	// An untracked schema must be refused, including in dry-run mode. Do not adopt it.
	if err := admin.Query("DROP TABLE " + keyspace + ".schema_migrations").Exec(); err != nil {
		t.Fatal(err)
	}
	for _, flags := range [][]string{nil, {"-dry-run"}} {
		if output, err := run(flags...); err == nil || !strings.Contains(output, "re-running the migration files would destroy data") {
			t.Fatalf("untracked schema was not refused: %v\n%s", err, output)
		}
		assertKeys()
	}
}
