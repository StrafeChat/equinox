package db

import (
	"os"
	"strings"
	"testing"

	"github.com/StrafeChat/equinox/internal/config"
	"github.com/gocql/gocql"
)

func TestScyllaRegionalRoutingPreservesGlobalConsistency(t *testing.T) {
	for _, dc := range []string{"", "germany"} {
		c := scyllaCluster(config.ScyllaConfig{Hosts: []string{"127.0.0.1"}, Port: 9042, Keyspace: "example", LocalDC: dc})
		if c.Consistency != gocql.Quorum || c.SerialConsistency != gocql.Serial {
			t.Fatalf("%q weakened consistency: %v/%v", dc, c.Consistency, c.SerialConsistency)
		}
		if dc == "" && c.HostFilter != nil {
			t.Fatal("single-DC defaults changed")
		}
		if dc != "" && (c.HostFilter == nil || c.HostFilter.Accept(&gocql.HostInfo{})) {
			t.Fatal("regional mode accepted an unknown DC")
		}
	}
}

// Opt-in, read-only probe. No keyspace creation or migrations. Uses an existing
// local/staging Scylla and its reported DC; never put credentials in this variable.
func TestScyllaRegionalLive(t *testing.T) {
	raw := os.Getenv("SCYLLA_TEST_HOSTS")
	if raw == "" {
		t.Skip("set SCYLLA_TEST_HOSTS for read-only routing checks")
	}
	conf := config.ScyllaConfig{Hosts: strings.Split(raw, ","), Port: 9042, Keyspace: "system"}
	initial, err := NewScylla(conf)
	if err != nil {
		t.Fatal(err)
	}
	var dc string
	err = initial.Session.Query("SELECT data_center FROM system.local").Consistency(gocql.One).Scan(&dc)
	initial.Close()
	if err != nil {
		t.Fatal(err)
	}
	if dc == "" {
		t.Fatal("Scylla did not report a datacenter")
	}
	conf.LocalDC = dc
	local, err := NewScylla(conf)
	if err != nil {
		t.Fatal(err)
	}
	local.Close()
	conf.LocalDC = "does-not-exist-regional-test"
	wrong, err := NewScylla(conf)
	if err == nil {
		wrong.Close()
		t.Fatal("wrong DC silently connected")
	}
}
