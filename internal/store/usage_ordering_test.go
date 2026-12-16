package store

import (
	"context"
	"testing"
	"time"
)

func TestListUsageSameTimestampPagesDeterministically(t *testing.T) {
	ctx := context.Background()
	st, _ := usageFixtureStore(t)
	at := time.Date(2026, time.October, 1, 12, 0, 0, 0, time.UTC).UnixMilli()
	for _, id := range []string{"a", "b", "c"} {
		insertLedgerRow(t, st.db, id, ledgerRow{model: "m", cost: 1, createdMS: at})
	}
	first, err := st.ListUsage(ctx, UsageFilter{Limit: 2})
	if err != nil {
		t.Fatal(err)
	}
	second, err := st.ListUsage(ctx, UsageFilter{Limit: 2, Offset: 2})
	if err != nil {
		t.Fatal(err)
	}
	var got []string
	for _, entry := range append(first, second...) {
		got = append(got, entry.ID)
	}
	want := []string{"a", "b", "c"}
	if len(got) != len(want) {
		t.Fatalf("paged ids = %v, want %v", got, want)
	}
	for i := range want {
		if got[i] != want[i] {
			t.Fatalf("paged ids = %v, want %v (same-timestamp rows must page in insertion order)", got, want)
		}
	}
	repeat, err := st.ListUsage(ctx, UsageFilter{Limit: 2})
	if err != nil {
		t.Fatal(err)
	}
	if len(repeat) != 2 || repeat[0].ID != first[0].ID || repeat[1].ID != first[1].ID {
		t.Fatalf("repeated first page changed: %v then %v", first, repeat)
	}
}
