package store

import (
	"context"
	"testing"
	"time"

	"github.com/yuluo688/credit-manager/internal/money"
)

// modelTPSRollup reads one model's TPS aggregate from the unfiltered summary.
func modelTPSRollup(t *testing.T, st *Store, model string) UsageModelSummary {
	t.Helper()
	models, err := st.SummarizeAllUsageByModel(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	for _, item := range models {
		if item.Model == model {
			return item
		}
	}
	t.Fatalf("model %q missing from rollup", model)
	return UsageModelSummary{}
}

func TestUsageModelTPSStaysExactAcrossDeleteCorrectionAndModelMove(t *testing.T) {
	st, _ := usageFixtureStore(t)
	base := time.Date(2026, time.October, 1, 0, 0, 0, 0, time.UTC).UnixMilli()
	insertLedgerRow(t, st.db, "big", ledgerRow{model: "m-a", cost: 1, tps: floatPtr(1e16), createdMS: base})
	insertLedgerRow(t, st.db, "small", ledgerRow{model: "m-a", cost: 1, tps: floatPtr(1), createdMS: base + 1})

	// Deleting the large sample must leave exactly the remaining sample. Subtracting
	// 1e16 from the running float sum (which absorbed the 1) would leave 0.
	if _, err := st.db.ExecContext(context.Background(), `DELETE FROM usage_ledger WHERE id = 'big'`); err != nil {
		t.Fatal(err)
	}
	if got := modelTPSRollup(t, st, "m-a"); got.TPSSum != 1 || got.TPSCount != 1 {
		t.Fatalf("after delete tps sum=%v count=%d, want 1 and 1", got.TPSSum, got.TPSCount)
	}

	if _, err := st.db.ExecContext(context.Background(), `UPDATE usage_ledger SET tokens_per_second = 2.5 WHERE id = 'small'`); err != nil {
		t.Fatal(err)
	}
	if got := modelTPSRollup(t, st, "m-a"); got.TPSSum != 2.5 || got.TPSCount != 1 {
		t.Fatalf("after correction tps sum=%v count=%d, want 2.5 and 1", got.TPSSum, got.TPSCount)
	}

	insertLedgerRow(t, st.db, "moved", ledgerRow{model: "m-a", cost: 1, tps: floatPtr(4), createdMS: base + 2})
	if _, err := st.db.ExecContext(context.Background(), `UPDATE usage_ledger SET model = 'm-b' WHERE id = 'moved'`); err != nil {
		t.Fatal(err)
	}
	if got := modelTPSRollup(t, st, "m-a"); got.TPSSum != 2.5 || got.TPSCount != 1 {
		t.Fatalf("after model move source tps sum=%v count=%d, want 2.5 and 1", got.TPSSum, got.TPSCount)
	}
	if got := modelTPSRollup(t, st, "m-b"); got.TPSSum != 4 || got.TPSCount != 1 {
		t.Fatalf("after model move target tps sum=%v count=%d, want 4 and 1", got.TPSSum, got.TPSCount)
	}
}

func TestUsageRoutineDetailUpdateLeavesTPSAggregateBitIdentical(t *testing.T) {
	ctx := context.Background()
	st, _ := usageFixtureStore(t)
	base := time.Date(2026, time.October, 1, 0, 0, 0, 0, time.UTC).UnixMilli()
	insertLedgerRow(t, st.db, "big", ledgerRow{model: "m-a", cost: 1, tps: floatPtr(1e16), createdMS: base})
	insertLedgerRow(t, st.db, "small", ledgerRow{model: "m-a", cost: 1, tps: floatPtr(1), createdMS: base + 1})
	before := modelTPSRollup(t, st, "m-a")
	for i := 0; i < 5; i++ {
		usage := money.TokenUsage{Input: int64(10 + i), Output: int64(20 + i)}
		if err := st.UpdateUsageDetail(ctx, "small", usage, money.MicroUSD(100+i)); err != nil {
			t.Fatal(err)
		}
	}
	after := modelTPSRollup(t, st, "m-a")
	if before.TPSSum != after.TPSSum || before.TPSCount != after.TPSCount {
		t.Fatalf("routine token/cost update moved tps aggregate: before sum=%v count=%d after sum=%v count=%d",
			before.TPSSum, before.TPSCount, after.TPSSum, after.TPSCount)
	}
}

func TestUsageTPSRecomputeUsesCoveringModelIndex(t *testing.T) {
	st := newTestStore(t)
	defer st.Close()
	seedPlanFixture(t, st)
	plan := explainPlan(t, st, `SELECT COALESCE(SUM(tokens_per_second), 0), COUNT(1) FROM usage_ledger WHERE model = ? AND tokens_per_second > 0`, "m")
	assertPlanUses(t, plan, "usage_ledger_model_tps_idx")
	assertPlanAvoidsFullScan(t, plan)
}
