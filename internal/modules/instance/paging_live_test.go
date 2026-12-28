package instance

import (
	"fmt"
	"net"
	"os"
	"strconv"
	"testing"
	"time"

	"github.com/gocql/gocql"
	"github.com/scylladb/gocqlx/v3"
)

// The queries behind the report queue's pages, its count, and the instance's audit log.
func TestLiveAdminPages(t *testing.T) {
	addr := os.Getenv("INSTANCE_TEST_SCYLLA")
	if addr == "" {
		t.Skip("set INSTANCE_TEST_SCYLLA=host:port")
	}
	host, port, err := net.SplitHostPort(addr)
	if err != nil {
		t.Fatal(err)
	}
	cluster := gocql.NewCluster(host)
	cluster.Port, err = strconv.Atoi(port)
	if err != nil {
		t.Fatal(err)
	}
	cluster.Timeout = 10 * time.Second
	admin, err := gocqlx.WrapSession(cluster.CreateSession())
	if err != nil {
		t.Fatal(err)
	}
	defer admin.Close()
	keyspace := fmt.Sprintf("equinox_instance_test_%d", time.Now().UnixNano())
	if err := admin.ExecStmt("CREATE KEYSPACE " + keyspace + " WITH replication = {'class':'NetworkTopologyStrategy','replication_factor':1}"); err != nil {
		t.Fatal(err)
	}
	defer admin.ExecStmt("DROP KEYSPACE " + keyspace)
	cluster.Keyspace = keyspace
	session, err := gocqlx.WrapSession(cluster.CreateSession())
	if err != nil {
		t.Fatal(err)
	}
	defer session.Close()
	const report = "reporter_id bigint, target_type text, target_id bigint, space_id bigint, room_id bigint, message_id bigint, reason text, details text, created_at timestamp, resolved_by bigint, resolved_at timestamp, resolution text, resolution_note text, from_domain text"
	for _, stmt := range []string{
		"CREATE TABLE reports (id bigint PRIMARY KEY, status text, " + report + ")",
		"CREATE TABLE reports_by_status (status text, id bigint, " + report + ", PRIMARY KEY (status, id)) WITH CLUSTERING ORDER BY (id DESC)",
		"CREATE TABLE reports_by_target (target_type text, target_id bigint, id bigint, reporter_id bigint, status text, reason text, created_at timestamp, PRIMARY KEY ((target_type, target_id), id)) WITH CLUSTERING ORDER BY (id DESC)",
		"CREATE TABLE instance_audit_log (bucket int, id bigint, actor_id bigint, action text, target_type text, target_id bigint, reason text, created_at timestamp, PRIMARY KEY (bucket, id)) WITH CLUSTERING ORDER BY (id DESC)",
	} {
		if err := session.ExecStmt(stmt); err != nil {
			t.Fatal(err)
		}
	}
	r := &repo{session: session}
	ctx := t.Context()
	const rows = 250
	now := time.Now().UTC()
	for i := int64(1); i <= rows; i++ {
		rep := &Report{ID: i, ReporterID: 1, TargetType: TargetUser, TargetID: 2, Reason: "spam", Status: ReportOpen, CreatedAt: now}
		if err := r.CreateReport(ctx, rep); err != nil {
			t.Fatal(err)
		}
		if err := r.AppendAudit(ctx, &AuditEntry{ID: i, ActorID: 1, Action: AuditUserBan, TargetType: TargetUser, TargetID: 2, CreatedAt: now}); err != nil {
			t.Fatal(err)
		}
	}
	// One settled while somebody pages through: it leaves the queue and moves nothing else.
	settled := &Report{ID: 120, ReporterID: 1, TargetType: TargetUser, TargetID: 2, Reason: "spam", Status: ReportResolved, CreatedAt: now}
	if err := r.MoveReportStatus(ctx, settled, ReportOpen); err != nil {
		t.Fatal(err)
	}
	if n, err := r.CountReports(ctx, ReportOpen); err != nil || n != rows-1 {
		t.Errorf("open reports = %d, %v", n, err)
	}
	if n, err := r.CountReports(ctx, ReportDismissed); err != nil || n != 0 {
		t.Errorf("dismissed reports = %d, %v", n, err)
	}

	var reports, audit []int64
	for before := int64(0); ; before = reports[len(reports)-1] {
		page, err := r.ListReportsByStatus(ctx, ReportOpen, before, 100)
		if err != nil {
			t.Fatal(err)
		}
		for _, rep := range page {
			reports = append(reports, rep.ID)
		}
		if len(page) < 100 {
			break
		}
	}
	for before := int64(0); ; before = audit[len(audit)-1] {
		page, err := r.ListAudit(ctx, before, 100)
		if err != nil {
			t.Fatal(err)
		}
		for _, e := range page {
			audit = append(audit, e.ID)
		}
		if len(page) < 100 {
			break
		}
	}
	check := func(name string, got []int64, skip int64) {
		t.Helper()
		i := 0
		for want := int64(rows); want > 0; want-- {
			if want == skip {
				continue
			}
			if i >= len(got) || got[i] != want {
				t.Fatalf("%s: row %d is not %d in %v", name, i, want, got)
			}
			i++
		}
		if i != len(got) {
			t.Errorf("%s: %d rows, want %d", name, len(got), i)
		}
	}
	check("reports", reports, 120)
	check("audit", audit, 0)
}
