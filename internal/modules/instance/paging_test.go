package instance

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/gofiber/fiber/v3"

	"github.com/StrafeChat/equinox/internal/modules/auth"
)

// The queue and the instance's audit log used to end at their first page, without saying so.
func TestAdminListsReachTheirOldestRow(t *testing.T) {
	ctx := context.Background()
	svc, mod, _ := newModService(t)
	const rows = 2*AuditPageSize + 7
	now := time.Now().UTC()
	for i := int64(1); i <= rows; i++ {
		_ = mod.CreateReport(ctx, &Report{ID: i, ReporterID: 1, TargetType: TargetUser, TargetID: 2, Reason: "spam", Status: ReportOpen, CreatedAt: now})
		_ = mod.AppendAudit(ctx, &AuditEntry{ID: i, ActorID: adminID, Action: AuditUserBan, TargetType: TargetUser, TargetID: 2, CreatedAt: now})
	}
	_ = mod.CreateReport(ctx, &Report{ID: rows + 1, TargetType: TargetUser, TargetID: 2, Reason: "spam", Status: ReportDismissed, CreatedAt: now})

	h := NewHandler(svc)
	app := fiber.New()
	app.Use(func(c fiber.Ctx) error {
		c.Locals(auth.LocalsKeyUser, &auth.User{ID: adminID})
		return c.Next()
	})
	app.Get("/reports", h.ListReports)
	app.Get("/audit", h.ListAudit)
	get := func(path string) (int, []string) {
		t.Helper()
		resp, err := app.Test(httptest.NewRequest("GET", path, nil))
		if err != nil {
			t.Fatal(err)
		}
		raw, _ := io.ReadAll(resp.Body)
		var out []map[string]struct {
			ID string `json:"id"`
		}
		_ = json.Unmarshal(raw, &out)
		var ids []string
		for _, r := range out {
			ids = append(ids, r["report"].ID+r["entry"].ID)
		}
		return resp.StatusCode, ids
	}

	for path, page := range map[string]int{"/reports": ReportPageSize, "/audit": AuditPageSize} {
		// A client that names no limit, as every released one does, gets the page it always got.
		if _, ids := get(path); len(ids) != page {
			t.Errorf("%s without a limit: %d rows, want %d", path, len(ids), page)
		}
		if _, ids := get(path + "?limit=100000"); len(ids) != page {
			t.Errorf("%s with too high a limit: %d rows, want %d", path, len(ids), page)
		}
		next, query := int64(rows), "?limit=50"
		for {
			code, ids := get(path + query)
			if code != 200 {
				t.Fatalf("%s%s = %d", path, query, code)
			}
			for _, got := range ids {
				if got != fmt.Sprint(next) {
					t.Fatalf("%s%s: got %s, want %d", path, query, got, next)
				}
				next--
			}
			if len(ids) < 50 {
				break
			}
			query = "?limit=50&before=" + ids[len(ids)-1]
		}
		if next != 0 {
			t.Errorf("%s stopped %d rows short of its oldest", path, next)
		}
		for _, bad := range []string{"?before=x", "?before=-1", "?limit=0", "?limit=x"} {
			if code, _ := get(path + bad); code != 400 {
				t.Errorf("%s%s = %d, want 400", path, bad, code)
			}
		}
	}

	st, err := svc.GetStats(ctx, adminID)
	if err != nil || st.OpenReports != rows {
		t.Errorf("open reports counted %+v, %v; want %d", st, err, rows)
	}
}
