package store

import (
	"context"
	"strings"
	"testing"
	"time"
)

// explainPlan returns the EXPLAIN QUERY PLAN detail lines for one statement.
func explainPlan(t *testing.T, st *Store, query string, args ...any) []string {
	t.Helper()
	rows, err := st.db.QueryContext(context.Background(), "EXPLAIN QUERY PLAN "+query, args...)
	if err != nil {
		t.Fatalf("explain %q: %v", query, err)
	}
	defer rows.Close()
	var plan []string
	for rows.Next() {
		var id, parent, unused int
		var detail string
		if err := rows.Scan(&id, &parent, &unused, &detail); err != nil {
			t.Fatal(err)
		}
		plan = append(plan, detail)
	}
	if err := rows.Err(); err != nil {
		t.Fatal(err)
	}
	return plan
}

func assertPlanUses(t *testing.T, plan []string, indexes ...string) {
	t.Helper()
	joined := strings.Join(plan, "\n")
	for _, index := range indexes {
		if !strings.Contains(joined, index) {
			t.Fatalf("plan does not use %s:\n%s", index, joined)
		}
	}
}

// assertPlanAvoidsFullScan fails on any plain SCAN line. Each statement here
// reads a single indexed table, so a SCAN without USING is always a full scan,
// including scans addressed by a table alias.
func assertPlanAvoidsFullScan(t *testing.T, plan []string) {
	t.Helper()
	for _, line := range plan {
		if strings.HasPrefix(line, "SCAN ") && !strings.Contains(line, "USING") {
			t.Fatalf("plan full-scans a table: %q\n%s", line, strings.Join(plan, "\n"))
		}
	}
}

func assertPlanAvoidsTempSort(t *testing.T, plan []string) {
	t.Helper()
	if joined := strings.Join(plan, "\n"); strings.Contains(joined, "USE TEMP B-TREE FOR ORDER BY") {
		t.Fatalf("plan sorts with a temp b-tree:\n%s", joined)
	}
}

func seedPlanFixture(t *testing.T, st *Store) {
	t.Helper()
	if _, err := st.db.ExecContext(context.Background(), `PRAGMA foreign_keys = OFF`); err != nil {
		t.Fatal(err)
	}
	base := time.Date(2026, time.October, 1, 0, 0, 0, 0, time.UTC).UnixMilli()
	for i := 0; i < 300; i++ {
		row := ledgerRow{
			model:     "m",
			cost:      int64(i),
			createdMS: base + int64(i)*60_000,
		}
		switch i % 3 {
		case 0:
			row.auth = authColumns{id: stringPtr("codex-a.json"), index: stringPtr("idx-a")}
		case 1:
			row.auth = authColumns{index: stringPtr("idx-b")}
		}
		insertLedgerRow(t, st.db, "plan-"+itoa(i), row)
	}
}

func TestAuthQuotaUsageQueryUsesAuthAndUnattributedIndexes(t *testing.T) {
	st := newTestStore(t)
	defer st.Close()
	seedPlanFixture(t, st)
	from := time.Date(2026, time.October, 1, 0, 0, 0, 0, time.UTC)
	where, args, err := authQuotaUsageWhere(AuthQuotaUsageFilter{
		Provider: "codex", AuthID: "codex-a.json", AuthIndex: "idx-a", From: from, To: from.Add(24 * time.Hour),
	}, true)
	if err != nil {
		t.Fatal(err)
	}
	plan := explainPlan(t, st, "SELECT COUNT(1) FROM usage_ledger WHERE "+where, args...)
	assertPlanUses(t, plan, "usage_ledger_auth_created_idx", "usage_ledger_unattributed_index_created_idx")
	assertPlanAvoidsFullScan(t, plan)
}

func TestAuthQuotaUsageQueryWithoutAuthIndexUsesAuthIndex(t *testing.T) {
	st := newTestStore(t)
	defer st.Close()
	seedPlanFixture(t, st)
	from := time.Date(2026, time.October, 1, 0, 0, 0, 0, time.UTC)
	where, args, err := authQuotaUsageWhere(AuthQuotaUsageFilter{
		Provider: "codex", AuthID: "codex-a.json", From: from, To: from.Add(24 * time.Hour),
	}, false)
	if err != nil {
		t.Fatal(err)
	}
	plan := explainPlan(t, st, "SELECT COUNT(1) FROM usage_ledger WHERE "+where, args...)
	assertPlanUses(t, plan, "usage_ledger_auth_created_idx")
	assertPlanAvoidsFullScan(t, plan)
}

func TestListUsageDefaultFilterFollowsCreatedIndex(t *testing.T) {
	st := newTestStore(t)
	defer st.Close()
	seedPlanFixture(t, st)
	query, args := usageListQuery(UsageFilter{Limit: 20})
	plan := explainPlan(t, st, query, args...)
	assertPlanUses(t, plan, "usage_ledger_created_idx")
	assertPlanAvoidsTempSort(t, plan)
	assertPlanAvoidsFullScan(t, plan)
}

func TestRecentUpstreamModelsFollowsCreatedIndex(t *testing.T) {
	st := newTestStore(t)
	defer st.Close()
	seedPlanFixture(t, st)
	plan := explainPlan(t, st, recentUpstreamModelsQuery, int64(0), "m")
	assertPlanUses(t, plan, "usage_ledger_created_idx")
	assertPlanAvoidsFullScan(t, plan)
}

func TestStaleReservationQueriesUseHeldIndex(t *testing.T) {
	st := newTestStore(t)
	defer st.Close()
	cutoff := time.Now().UTC().UnixMilli()
	for name, query := range map[string]string{
		"stale":     staleHeldReservationsQuery,
		"abandoned": quietHeldReservationsQuery,
	} {
		plan := explainPlan(t, st, query, cutoff)
		t.Run(name, func(t *testing.T) {
			assertPlanUses(t, plan, "reservations_held_updated_idx")
			assertPlanAvoidsFullScan(t, plan)
		})
	}
}
