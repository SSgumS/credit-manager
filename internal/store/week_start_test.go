package store

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/yuluo688/credit-manager/internal/money"
)

// latestWeekStart walks back day by day so tests do not reuse the code under test.
func latestWeekStart(now time.Time, day time.Weekday) time.Time {
	now = now.UTC()
	start := time.Date(now.Year(), now.Month(), now.Day(), 0, 0, 0, 0, time.UTC)
	for start.Weekday() != day {
		start = start.AddDate(0, 0, -1)
	}
	return start
}

func TestUTCWeekStartForEveryDay(t *testing.T) {
	// 2027-01-01 is a Friday, so most start days fall in the previous month and year.
	for _, now := range []time.Time{
		time.Date(2027, time.January, 1, 12, 30, 0, 0, time.UTC),
		time.Date(2028, time.March, 2, 0, 0, 0, 0, time.UTC),
	} {
		for day := time.Sunday; day <= time.Saturday; day++ {
			boundary := latestWeekStart(now, day)
			for _, check := range []struct {
				at, want time.Time
			}{
				{now, boundary},
				{boundary, boundary},
				{boundary.Add(-time.Millisecond), boundary.AddDate(0, 0, -7)},
			} {
				if got := weekStartIn(check.at.UnixMilli(), day, time.UTC); got != check.want.UnixMilli() {
					t.Fatalf("start %s at %s = %s, want %s", day, check.at, time.UnixMilli(got).UTC(), check.want)
				}
			}
		}
	}
}

func TestWeekStartDaySetting(t *testing.T) {
	ctx := context.Background()
	st := newTestStore(t)
	t.Cleanup(func() { _ = st.Close() })
	assertDay := func(want time.Weekday) {
		t.Helper()
		got, err := st.WeekStartDay(ctx)
		if err != nil || got != want {
			t.Fatalf("week start day = %s, %v; want %s", got, err, want)
		}
	}
	assertDay(time.Monday)
	for day := time.Sunday; day <= time.Saturday; day++ {
		if err := st.SetWeekStartDay(ctx, day); err != nil {
			t.Fatal(err)
		}
		assertDay(day)
	}
	for _, day := range []time.Weekday{-1, 7} {
		if err := st.SetWeekStartDay(ctx, day); !errors.Is(err, ErrInvalidArgument) {
			t.Fatalf("set %d error = %v, want invalid argument", day, err)
		}
	}
	for _, raw := range []string{"", "7", "-1", "saturday", "6.5"} {
		if _, err := st.db.ExecContext(ctx, `UPDATE plugin_settings SET value = ? WHERE key = 'week_start_day'`, raw); err != nil {
			t.Fatal(err)
		}
		assertDay(time.Monday)
	}
}

func TestReserveAndOverviewHonorWeekStartDay(t *testing.T) {
	ctx := context.Background()
	for _, tc := range []struct {
		name  string
		set   func(*testing.T, *Store)
		start time.Weekday
	}{
		{"missing", func(*testing.T, *Store) {}, time.Monday},
		{"invalid", func(t *testing.T, st *Store) {
			if _, err := st.db.ExecContext(ctx, `INSERT INTO plugin_settings(key, value) VALUES ('week_start_day', '9')`); err != nil {
				t.Fatal(err)
			}
		}, time.Monday},
		{"saturday", func(t *testing.T, st *Store) {
			if err := st.SetWeekStartDay(ctx, time.Saturday); err != nil {
				t.Fatal(err)
			}
		}, time.Saturday},
	} {
		for _, edge := range []struct {
			name    string
			offset  time.Duration
			blocked bool
		}{{"before boundary", -time.Millisecond, false}, {"at boundary", 0, true}} {
			t.Run(tc.name+" "+edge.name, func(t *testing.T) {
				st := newTestStore(t)
				t.Cleanup(func() { _ = st.Close() })
				key := newTestKey(t, ctx, st, PluginKeySpec{WeeklyQuotaMicroUSD: 100})
				tc.set(t, st)
				if _, err := st.db.ExecContext(ctx, `PRAGMA foreign_keys = OFF`); err != nil {
					t.Fatal(err)
				}
				at := latestWeekStart(time.Now(), tc.start).Add(edge.offset)
				insertLedgerRow(t, st.db, "edge", ledgerRow{model: "m", cost: 100, createdMS: at.UnixMilli()})

				want := money.MicroUSD(0)
				if edge.blocked {
					want = 100
				}
				overview, err := st.GetKeyUsageOverview(ctx, key.ID, time.Now())
				if err != nil || overview.WeeklyMicroUSD != want || overview.WeekStartDay != tc.start {
					t.Fatalf("overview weekly = %d day = %s err = %v, want %d %s", overview.WeeklyMicroUSD, overview.WeekStartDay, err, want, tc.start)
				}
				_, err = st.Reserve(ctx, ReserveRequest{CallerID: "caller", PluginKeyID: key.ID, IdempotencyKey: "r", Model: "m", RequestTokenEstimate: 1, AmountMicroUSD: 1})
				if edge.blocked != errors.Is(err, ErrWeeklyQuotaExceeded) || (!edge.blocked && err != nil) {
					t.Fatalf("reserve error = %v, blocked want %t", err, edge.blocked)
				}
			})
		}
	}
}

func TestWeekStartDayAppliesToModelTokensAndIsReversible(t *testing.T) {
	ctx := context.Background()
	st := newTestStore(t)
	t.Cleanup(func() { _ = st.Close() })
	limits := []ModelTokenLimit{{Model: "m", Weekly: ModelPeriodTokenLimit{Tokens: 100, Mode: "available"}}}
	key := newTestKey(t, ctx, st, PluginKeySpec{WeeklyQuotaMicroUSD: 1_000, ModelTokenLimits: limits})
	if _, err := st.db.ExecContext(ctx, `PRAGMA foreign_keys = OFF`); err != nil {
		t.Fatal(err)
	}
	// Yesterday's weekday puts the boundary at yesterday 00:00, whatever today is.
	day := time.Now().UTC().AddDate(0, 0, -1).Weekday()
	other := time.Now().UTC().Weekday()
	at := latestWeekStart(time.Now(), day).Add(time.Hour)
	insertLedgerRow(t, st.db, "tokens", ledgerRow{model: "m", total: 40, input: 40, cost: 7, createdMS: at.UnixMilli()})

	figures := func() (money.MicroUSD, int64) {
		t.Helper()
		overview, err := st.GetKeyUsageOverview(ctx, key.ID, time.Now())
		if err != nil {
			t.Fatal(err)
		}
		usage, err := st.ListModelTokenUsage(ctx, key.ID, key.ModelTokenLimits, time.Now().UnixMilli())
		if err != nil || len(usage) != 1 {
			t.Fatalf("model usage = %+v, %v", usage, err)
		}
		return overview.WeeklyMicroUSD, usage[0].WeeklyUsed
	}
	if err := st.SetWeekStartDay(ctx, day); err != nil {
		t.Fatal(err)
	}
	if cost, tokens := figures(); cost != 7 || tokens != 40 {
		t.Fatalf("boundary yesterday = %d/%d, want 7/40", cost, tokens)
	}
	before, err := st.GetPluginKey(ctx, key.ID)
	if err != nil {
		t.Fatal(err)
	}
	if err := st.SetWeekStartDay(ctx, other); err != nil {
		t.Fatal(err)
	}
	if cost, tokens := figures(); cost != 0 || tokens != 0 {
		t.Fatalf("boundary today = %d/%d, want 0/0", cost, tokens)
	}
	if err := st.SetWeekStartDay(ctx, day); err != nil {
		t.Fatal(err)
	}
	after, err := st.GetPluginKey(ctx, key.ID)
	if err != nil {
		t.Fatal(err)
	}
	if cost, tokens := figures(); cost != 7 || tokens != 40 || after.SettledSpendMicroUSD != before.SettledSpendMicroUSD || after.WeeklySpendResetAt != before.WeeklySpendResetAt {
		t.Fatalf("restored = %d/%d, key %+v", cost, tokens, after)
	}
}

func TestKeyPeriodSpendOnlyRequestedPeriodsAndUsesIndex(t *testing.T) {
	ctx := context.Background()
	st, key := usageFixtureStore(t)
	insertLedgerRow(t, st.db, "now", ledgerRow{model: "m", cost: 5, createdMS: time.Now().UnixMilli()})
	day, week, month, err := st.GetKeyPeriodSpend(ctx, key.ID, time.Now(), true, false, true)
	if err != nil || day != 5 || week != 0 || month != 5 {
		t.Fatalf("period spend = %d/%d/%d, %v", day, week, month, err)
	}
	plan := explainPlan(t, st, keyPeriodSpendQuery, key.ID, int64(0), key.ID, int64(0))
	assertPlanUses(t, plan, "usage_ledger_plugin_key_created_cost_idx")
}
