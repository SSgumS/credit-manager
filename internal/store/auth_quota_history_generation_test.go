package store

import (
	"context"
	"testing"
	"time"
)

func TestAuthQuotaHistoryGenerationBumpsOnlyForHistoricalLedgerWrites(t *testing.T) {
	ctx := context.Background()
	st, _ := usageFixtureStore(t)
	generation := func() int64 {
		t.Helper()
		value, err := st.AuthQuotaHistoryGeneration(ctx)
		if err != nil {
			t.Fatal(err)
		}
		return value
	}
	start := generation()

	recent := time.Now().UTC().UnixMilli()
	insertLedgerRow(t, st.db, "recent", ledgerRow{model: "m", cost: 1, createdMS: recent,
		auth: authColumns{id: stringPtr("a.json")}})
	if got := generation(); got != start {
		t.Fatalf("recent insert bumped generation %d -> %d", start, got)
	}

	old := time.Now().UTC().Add(-2 * AuthQuotaHistoryStableAge).UnixMilli()
	insertLedgerRow(t, st.db, "old", ledgerRow{model: "m", cost: 1, createdMS: old,
		auth: authColumns{id: stringPtr("a.json")}})
	afterInsert := generation()
	if afterInsert <= start {
		t.Fatalf("historical insert did not bump generation: %d", afterInsert)
	}

	setLedgerColumn(t, st, "old", "auth_id", stringPtr("b.json"))
	if afterUpdate := generation(); afterUpdate <= afterInsert {
		t.Fatalf("historical account update did not bump generation: %d", afterUpdate)
	}
}

func TestAuthQuotaRequestBoundsReflectsHistoricalCorrection(t *testing.T) {
	ctx := context.Background()
	st, _ := usageFixtureStore(t)
	old := time.Now().UTC().Add(-2 * AuthQuotaHistoryStableAge)
	insertLedgerRow(t, st.db, "moved", ledgerRow{model: "m", cost: 1, createdMS: old.UnixMilli(),
		auth: authColumns{id: stringPtr("a.json"), provider: stringPtr("codex")}})
	from := old.Add(-time.Hour)
	to := old.Add(time.Hour)
	_, _, beforeOK, err := st.AuthQuotaRequestBounds(ctx, "codex", "a.json", "", from, to)
	if err != nil || !beforeOK {
		t.Fatalf("before correction ok=%t err=%v", beforeOK, err)
	}
	setLedgerColumn(t, st, "moved", "auth_id", stringPtr("b.json"))
	_, _, afterOK, err := st.AuthQuotaRequestBounds(ctx, "codex", "a.json", "", from, to)
	if err != nil {
		t.Fatal(err)
	}
	if afterOK {
		t.Fatal("corrected row still attributed to the original auth")
	}
}
