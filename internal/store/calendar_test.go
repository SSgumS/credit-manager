package store

import (
	"context"
	"errors"
	"reflect"
	"testing"
	"time"

	"github.com/yuluo688/credit-manager/internal/money"
)

func mustZone(t *testing.T, name string) *time.Location {
	t.Helper()
	loc, err := time.LoadLocation(name)
	if err != nil {
		t.Fatal(err)
	}
	return loc
}

func utcTime(t *testing.T, value string) time.Time {
	t.Helper()
	at, err := time.Parse(time.RFC3339, value)
	if err != nil {
		t.Fatal(err)
	}
	return at
}

func TestDayStartIsFirstInstantOfLocalDate(t *testing.T) {
	for _, tc := range []struct{ zone, now, want string }{
		{"UTC", "2027-01-01T23:59:59Z", "2027-01-01T00:00:00Z"},
		{"Asia/Tehran", "2027-01-01T20:29:59Z", "2026-12-31T20:30:00Z"},
		{"Asia/Tehran", "2027-01-01T20:30:00Z", "2027-01-01T20:30:00Z"},
		{"Asia/Kathmandu", "2027-01-01T12:00:00Z", "2026-12-31T18:15:00Z"},
		// Midnight is skipped: the day begins at 01:00 local.
		{"America/Santiago", "2026-09-06T03:59:59Z", "2026-09-05T04:00:00Z"},
		{"America/Santiago", "2026-09-06T12:00:00Z", "2026-09-06T04:00:00Z"},
		{"America/Havana", "2026-03-08T12:00:00Z", "2026-03-08T05:00:00Z"},
		// Midnight happens twice: the day begins at the first one.
		{"America/Havana", "2026-11-01T04:30:00Z", "2026-11-01T04:00:00Z"},
		{"America/Havana", "2026-11-01T12:00:00Z", "2026-11-01T04:00:00Z"},
	} {
		got := dayStartIn(utcTime(t, tc.now).UnixMilli(), mustZone(t, tc.zone))
		if want := utcTime(t, tc.want).UnixMilli(); got != want {
			t.Errorf("%s day start at %s = %s, want %s", tc.zone, tc.now, time.UnixMilli(got).UTC(), tc.want)
		}
	}
}

func TestWeekAndMonthStartFollowZone(t *testing.T) {
	tehran := mustZone(t, "Asia/Tehran")
	// 2027-01-02 is a Saturday in Tehran from 2027-01-01T20:30Z.
	week := func(ms int64) int64 { return weekStartIn(ms, time.Saturday, tehran) }
	month := func(ms int64) int64 { return monthStartIn(ms, tehran) }
	for _, tc := range []struct {
		name      string
		start     func(int64) int64
		now, want string
	}{
		{"week before", week, "2027-01-01T20:29:59Z", "2026-12-25T20:30:00Z"},
		{"week at", week, "2027-01-01T20:30:00Z", "2027-01-01T20:30:00Z"},
		{"month before", month, "2026-12-31T20:29:59Z", "2026-11-30T20:30:00Z"},
		{"month at", month, "2026-12-31T20:30:00Z", "2026-12-31T20:30:00Z"},
	} {
		got := tc.start(utcTime(t, tc.now).UnixMilli())
		if want := utcTime(t, tc.want).UnixMilli(); got != want {
			t.Errorf("%s = %s, want %s", tc.name, time.UnixMilli(got).UTC(), tc.want)
		}
	}
}

func TestTimezoneSetting(t *testing.T) {
	ctx := context.Background()
	st := newTestStore(t)
	t.Cleanup(func() { _ = st.Close() })
	assertZone := func(wantName, wantLocation string) {
		t.Helper()
		name, loc, err := st.Timezone(ctx)
		if err != nil || name != wantName || loc.String() != wantLocation {
			t.Fatalf("timezone = %q %v, %v; want %q %s", name, loc, err, wantName, wantLocation)
		}
	}
	assertZone("", "UTC")
	if err := st.SetTimezone(ctx, "Asia/Tehran"); err != nil {
		t.Fatal(err)
	}
	assertZone("Asia/Tehran", "Asia/Tehran")
	for _, name := range []string{"Local", "Mars/Olympus", "+03:30", "../etc/passwd"} {
		if err := st.SetTimezone(ctx, name); !errors.Is(err, ErrInvalidArgument) {
			t.Fatalf("set %q error = %v, want invalid argument", name, err)
		}
	}
	assertZone("Asia/Tehran", "Asia/Tehran")
	if err := st.SetTimezone(ctx, ""); err != nil {
		t.Fatal(err)
	}
	assertZone("", "UTC")
	for _, raw := range []string{"Local", "Mars/Olympus"} {
		if _, err := st.db.ExecContext(ctx, `UPDATE plugin_settings SET value = ? WHERE key = 'timezone'`, raw); err != nil {
			t.Fatal(err)
		}
		assertZone("", "UTC")
	}
}

func TestReserveOverviewAndTokenLimitsFollowTimezone(t *testing.T) {
	ctx := context.Background()
	st := newTestStore(t)
	t.Cleanup(func() { _ = st.Close() })
	limits := []ModelTokenLimit{{Model: "m", Daily: ModelPeriodTokenLimit{Tokens: 1_000, Mode: "available"}}}
	key := newTestKey(t, ctx, st, PluginKeySpec{DailyQuotaMicroUSD: 100, ModelTokenLimits: limits})
	if _, err := st.db.ExecContext(ctx, `PRAGMA foreign_keys = OFF`); err != nil {
		t.Fatal(err)
	}
	// Tehran has no daylight saving: UTC+03:30 all year.
	const offset = 3*time.Hour + 30*time.Minute
	local := time.Now().UTC().Add(offset)
	start := time.Date(local.Year(), local.Month(), local.Day(), 0, 0, 0, 0, time.UTC).Add(-offset)
	insertLedgerRow(t, st.db, "before", ledgerRow{model: "m", total: 500, input: 500, cost: 1_000, createdMS: start.Add(-time.Millisecond).UnixMilli()})
	insertLedgerRow(t, st.db, "after", ledgerRow{model: "m", total: 40, input: 40, cost: 30, createdMS: start.UnixMilli()})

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
		return overview.DailyMicroUSD, usage[0].DailyUsed
	}
	utcCost, utcTokens := figures()
	if err := st.SetTimezone(ctx, "Asia/Tehran"); err != nil {
		t.Fatal(err)
	}
	if cost, tokens := figures(); cost != 30 || tokens != 40 {
		t.Fatalf("Tehran day = %d/%d, want 30/40", cost, tokens)
	}
	reserve := func(id string, amount money.MicroUSD) error {
		_, err := st.Reserve(ctx, ReserveRequest{CallerID: "caller", PluginKeyID: key.ID, IdempotencyKey: id, Model: "m", RequestTokenEstimate: 1, AmountMicroUSD: amount})
		return err
	}
	if err := reserve("over", 71); !errors.Is(err, ErrDailyQuotaExceeded) {
		t.Fatalf("reserve over = %v", err)
	}
	if err := reserve("hold", 20); err != nil {
		t.Fatal(err)
	}
	if cost, _ := figures(); cost != 50 {
		t.Fatalf("Tehran day with hold = %d, want 50", cost)
	}
	if err := reserve("over-hold", 51); !errors.Is(err, ErrDailyQuotaExceeded) {
		t.Fatalf("reserve over hold = %v", err)
	}
	overview, err := st.GetKeyUsageOverview(ctx, key.ID, time.Now())
	if err != nil || overview.Timezone != "Asia/Tehran" {
		t.Fatalf("overview timezone = %q, %v", overview.Timezone, err)
	}
	if err := st.SetTimezone(ctx, ""); err != nil {
		t.Fatal(err)
	}
	// The hold was made just now, so it also counts in the UTC day.
	if cost, tokens := figures(); cost != utcCost+20 || tokens < utcTokens {
		t.Fatalf("restored = %d/%d, want %d/%d plus the hold", cost, tokens, utcCost, utcTokens)
	}
}

func TestUsageTrendsFollowTimezone(t *testing.T) {
	ctx := context.Background()
	st := newTestStore(t)
	t.Cleanup(func() { _ = st.Close() })
	key := newTestKey(t, ctx, st, PluginKeySpec{})
	if _, err := st.db.ExecContext(ctx, `PRAGMA foreign_keys = OFF`); err != nil {
		t.Fatal(err)
	}
	for id, at := range map[string]string{"a": "2026-01-31T20:29:59Z", "b": "2026-01-31T20:30:00Z", "c": "2026-01-31T20:44:00Z"} {
		insertLedgerRow(t, st.db, id, ledgerRow{model: "m", cost: 1, createdMS: utcTime(t, at).UnixMilli()})
	}
	filter := UsageFilter{PluginKeyID: key.ID}
	trend := func(grain string) map[string]money.MicroUSD {
		t.Helper()
		points, err := st.SummarizeUsageTrendFiltered(ctx, filter, grain)
		if err != nil {
			t.Fatal(err)
		}
		out := map[string]money.MicroUSD{}
		for i, point := range points {
			if i > 0 && points[i-1].Date >= point.Date {
				t.Fatalf("trend not ordered: %+v", points)
			}
			out[point.Date] = point.CostMicroUSD
		}
		return out
	}
	check := func(grain string, want map[string]money.MicroUSD) {
		t.Helper()
		if got := trend(grain); !reflect.DeepEqual(got, want) {
			t.Fatalf("%s trend = %v, want %v", grain, got, want)
		}
	}
	check("day", map[string]money.MicroUSD{"2026-01-31": 3})
	check("hour", map[string]money.MicroUSD{"2026-01-31T20:00": 3})
	if err := st.SetTimezone(ctx, "Asia/Tehran"); err != nil {
		t.Fatal(err)
	}
	check("day", map[string]money.MicroUSD{"2026-01-31": 1, "2026-02-01": 2})
	check("month", map[string]money.MicroUSD{"2026-01": 1, "2026-02": 2})
	check("hour", map[string]money.MicroUSD{"2026-01-31T23:00": 1, "2026-02-01T00:00": 2})

	// The browser offset is ignored once a zone is set.
	buckets, err := st.SummarizeUsageHourlyBuckets(ctx, filter, 480)
	if err != nil || len(buckets) != 2 {
		t.Fatalf("buckets = %+v, %v", buckets, err)
	}
	for i, want := range []struct {
		start    string
		requests int64
	}{{"2026-01-31T19:30:00Z", 1}, {"2026-01-31T20:30:00Z", 2}} {
		if buckets[i].StartUnixMS != utcTime(t, want.start).UnixMilli() || buckets[i].RequestCount != want.requests || buckets[i].CostMicroUSD != money.MicroUSD(want.requests) {
			t.Fatalf("bucket %d = %+v, want %s x%d", i, buckets[i], want.start, want.requests)
		}
	}
}
