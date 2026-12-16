package service

import (
	"context"
	"errors"
	"fmt"
	"math/rand"
	"reflect"
	"sort"
	"sync"
	"testing"
	"time"

	"github.com/yuluo688/credit-manager/internal/store"
)

const memoTestWeek = 7 * 24 * time.Hour

type memoFakeLedger struct {
	mu       sync.Mutex
	times    []time.Time
	loads    int
	failNext bool
	tos      []time.Time
}

func (f *memoFakeLedger) loader() quotaBoundsLoader {
	return func(ctx context.Context, provider, authID, authIndex string, from, to time.Time) (time.Time, time.Time, bool, error) {
		f.mu.Lock()
		defer f.mu.Unlock()
		f.loads++
		f.tos = append(f.tos, to)
		if f.failNext {
			f.failNext = false
			return time.Time{}, time.Time{}, false, errors.New("ledger unavailable")
		}
		var first, last time.Time
		found := false
		for _, at := range f.times {
			if !at.Before(from) && at.Before(to) {
				if !found {
					first, found = at, true
				}
				last = at
			}
		}
		return first, last, found, nil
	}
}

func (f *memoFakeLedger) loadCount() int {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.loads
}

func constantGeneration(value int64) func(context.Context) (int64, error) {
	return func(context.Context) (int64, error) { return value, nil }
}

func weeklyObservations(start time.Time, weeks int, rng *rand.Rand) []store.AuthQuotaWindowObservation {
	out := make([]store.AuthQuotaWindowObservation, 0, weeks)
	for k := 0; k < weeks; k++ {
		begin := start.Add(time.Duration(k) * memoTestWeek)
		used := float64(rng.Intn(100))
		first := float64(rng.Intn(10))
		out = append(out, store.AuthQuotaWindowObservation{
			Provider: "codex", AuthID: "a.json", WindowID: "secondary",
			StartUnixMS: begin.UnixMilli(), ResetUnixMS: begin.Add(memoTestWeek).UnixMilli(),
			DurationSeconds: int64(memoTestWeek / time.Second), Used: &used, FirstUsed: &first,
			FirstSeenUnixMS: begin.UnixMilli(), LastSeenUnixMS: begin.Add(time.Hour).UnixMilli(), Source: "sync",
		})
	}
	return out
}

func memoTestItem(currentStart time.Time) AuthQuotaOverviewItem {
	reset := currentStart.Add(memoTestWeek)
	duration := int64(memoTestWeek / time.Second)
	used := 4.0
	return AuthQuotaOverviewItem{
		Provider: "codex", AuthID: "a.json", AuthIndex: "idx-a",
		Windows: []AuthQuotaWindow{{
			ID: "secondary", Label: "weekly", Scope: "account", Mode: "rolling", Unit: "percentage",
			Used: &used, ResetsAt: &reset, DurationSeconds: &duration,
		}},
	}
}

// memoRandomLedgerTimes spreads requests across the history, including
// clusters near window boundaries so probes have non-trivial answers.
func memoRandomLedgerTimes(rng *rand.Rand, start time.Time, span time.Duration, count int) []time.Time {
	times := make([]time.Time, 0, count)
	for i := 0; i < count; i++ {
		times = append(times, start.Add(time.Duration(rng.Int63n(int64(span)))))
	}
	sort.Slice(times, func(i, j int) bool { return times[i].Before(times[j]) })
	return times
}

func TestQuotaBoundsMemoMatchesUncachedHistory(t *testing.T) {
	ctx := context.Background()
	base := time.Date(2026, time.January, 5, 0, 0, 0, 0, time.UTC)
	for seed := int64(1); seed <= 6; seed++ {
		rng := rand.New(rand.NewSource(seed))
		weeks := 3 + rng.Intn(4)
		currentStart := base.Add(time.Duration(weeks) * memoTestWeek)
		now := currentStart.Add(2 * 24 * time.Hour)
		observations := weeklyObservations(base, weeks, rng)
		times := memoRandomLedgerTimes(rng, base, currentStart.Add(24*time.Hour).Sub(base), 120)

		cached := openTestService(t)
		uncached := openTestService(t)
		for _, o := range observations {
			if err := cached.Store().UpsertAuthQuotaWindowObservation(ctx, o); err != nil {
				t.Fatal(err)
			}
			if err := uncached.Store().UpsertAuthQuotaWindowObservation(ctx, o); err != nil {
				t.Fatal(err)
			}
		}
		fake := &memoFakeLedger{times: times}
		cached.quotaBounds = newQuotaBoundsMemo(fake.loader(), constantGeneration(0), quotaBoundsMemoCapacity)
		noMemo := &memoFakeLedger{times: times}
		uncached.quotaBounds = newQuotaBoundsMemo(noMemo.loader(), constantGeneration(0), 0)

		for pass := 0; pass < 2; pass++ {
			withMemo := memoTestItem(currentStart)
			without := memoTestItem(currentStart)
			cached.applyQuotaWindowHistory(ctx, &withMemo, now)
			uncached.applyQuotaWindowHistory(ctx, &without, now)
			if !reflect.DeepEqual(withMemo.Windows, without.Windows) {
				t.Fatalf("seed %d pass %d: memo windows differ\nmemo    %#v\nno memo %#v", seed, pass, withMemo.Windows, without.Windows)
			}
		}
	}
}

func TestQuotaBoundsMemoSkipsOldRangesOnRepeatCall(t *testing.T) {
	ctx := context.Background()
	rng := rand.New(rand.NewSource(11))
	base := time.Date(2026, time.January, 5, 0, 0, 0, 0, time.UTC)
	currentStart := base.Add(3 * memoTestWeek)
	now := currentStart.Add(2 * 24 * time.Hour)
	svc := openTestService(t)
	for _, o := range weeklyObservations(base, 3, rng) {
		if err := svc.Store().UpsertAuthQuotaWindowObservation(ctx, o); err != nil {
			t.Fatal(err)
		}
	}
	fake := &memoFakeLedger{times: memoRandomLedgerTimes(rng, base, 3*memoTestWeek, 80)}
	svc.quotaBounds = newQuotaBoundsMemo(fake.loader(), constantGeneration(0), quotaBoundsMemoCapacity)

	first := memoTestItem(currentStart)
	svc.applyQuotaWindowHistory(ctx, &first, now)
	firstLoads := fake.loadCount()
	if firstLoads == 0 {
		t.Fatal("first call issued no ledger probes")
	}

	fake.mu.Lock()
	fake.tos = nil
	fake.mu.Unlock()
	second := memoTestItem(currentStart)
	svc.applyQuotaWindowHistory(ctx, &second, now)
	fake.mu.Lock()
	defer fake.mu.Unlock()
	for _, to := range fake.tos {
		if to.Before(now.Add(-store.AuthQuotaHistoryStableAge)) {
			t.Fatalf("second call probed an immutable range ending %s", to)
		}
	}
	if !reflect.DeepEqual(first.Windows, second.Windows) {
		t.Fatalf("repeat call changed history: %#v vs %#v", first.Windows, second.Windows)
	}
}

func TestQuotaBoundsMemoEvictsFIFOWithinCapacity(t *testing.T) {
	ctx := context.Background()
	base := time.Date(2026, time.January, 5, 0, 0, 0, 0, time.UTC)
	now := base.Add(365 * 24 * time.Hour)
	fake := &memoFakeLedger{}
	memo := newQuotaBoundsMemo(fake.loader(), constantGeneration(0), 3)
	query := func(i int) quotaBoundsQuery {
		from := base.Add(time.Duration(i) * time.Hour)
		return quotaBoundsQuery{provider: "codex", authID: fmt.Sprintf("a-%d", i), from: from, to: from.Add(time.Hour)}
	}
	for i := 0; i < 5; i++ {
		if _, _, _, err := memo.bounds(ctx, query(i), 0, now); err != nil {
			t.Fatal(err)
		}
	}
	if size := memo.size(); size > 3 {
		t.Fatalf("memo size = %d, want <= 3", size)
	}
	before := fake.loadCount()
	if _, _, _, err := memo.bounds(ctx, query(4), 0, now); err != nil {
		t.Fatal(err)
	}
	if fake.loadCount() != before {
		t.Fatal("newest entry was evicted")
	}
	if _, _, _, err := memo.bounds(ctx, query(0), 0, now); err != nil {
		t.Fatal(err)
	}
	if fake.loadCount() == before {
		t.Fatal("oldest entry should have been evicted and reloaded")
	}
}

func TestQuotaBoundsMemoDoesNotCacheErrors(t *testing.T) {
	ctx := context.Background()
	base := time.Date(2026, time.January, 5, 0, 0, 0, 0, time.UTC)
	now := base.Add(365 * 24 * time.Hour)
	fake := &memoFakeLedger{times: []time.Time{base.Add(time.Minute)}, failNext: true}
	memo := newQuotaBoundsMemo(fake.loader(), constantGeneration(0), quotaBoundsMemoCapacity)
	q := quotaBoundsQuery{provider: "codex", authID: "a.json", from: base, to: base.Add(time.Hour)}
	if _, _, _, err := memo.bounds(ctx, q, 0, now); err == nil {
		t.Fatal("expected probe error")
	}
	first, _, ok, err := memo.bounds(ctx, q, 0, now)
	if err != nil || !ok || !first.Equal(base.Add(time.Minute)) {
		t.Fatalf("retry = %v %t %v; want cached-free success", first, ok, err)
	}
	if fake.loadCount() != 2 {
		t.Fatalf("loads = %d, want 2 (error must not be memoized)", fake.loadCount())
	}
}

func TestQuotaBoundsMemoRecomputesAfterGenerationChange(t *testing.T) {
	ctx := context.Background()
	base := time.Date(2026, time.January, 5, 0, 0, 0, 0, time.UTC)
	now := base.Add(365 * 24 * time.Hour)
	fake := &memoFakeLedger{times: []time.Time{base.Add(time.Minute)}}
	memo := newQuotaBoundsMemo(fake.loader(), constantGeneration(0), quotaBoundsMemoCapacity)
	q := quotaBoundsQuery{provider: "codex", authID: "a.json", from: base, to: base.Add(time.Hour)}
	if first, _, _, _ := memo.bounds(ctx, q, 0, now); !first.Equal(base.Add(time.Minute)) {
		t.Fatalf("initial first = %s", first)
	}
	fake.mu.Lock()
	fake.times = []time.Time{base.Add(2 * time.Minute)}
	fake.mu.Unlock()
	if first, _, _, _ := memo.bounds(ctx, q, 0, now); !first.Equal(base.Add(time.Minute)) {
		t.Fatalf("same generation must serve cached value, got %s", first)
	}
	if first, _, _, _ := memo.bounds(ctx, q, 1, now); !first.Equal(base.Add(2 * time.Minute)) {
		t.Fatalf("after correction first = %s, want corrected value", first)
	}
}

func TestQuotaBoundsMemoIgnoresRecentRanges(t *testing.T) {
	ctx := context.Background()
	base := time.Date(2026, time.January, 5, 0, 0, 0, 0, time.UTC)
	now := base.Add(time.Hour)
	fake := &memoFakeLedger{times: []time.Time{base.Add(time.Minute)}}
	memo := newQuotaBoundsMemo(fake.loader(), constantGeneration(0), quotaBoundsMemoCapacity)
	q := quotaBoundsQuery{provider: "codex", authID: "a.json", from: base, to: now}
	for i := 0; i < 3; i++ {
		if _, _, _, err := memo.bounds(ctx, q, 0, now); err != nil {
			t.Fatal(err)
		}
	}
	if fake.loadCount() != 3 {
		t.Fatalf("recent range loads = %d, want 3 (never cached)", fake.loadCount())
	}
	if memo.size() != 0 {
		t.Fatalf("recent range cached, size = %d", memo.size())
	}
}

func TestQuotaBoundsMemoConcurrentCallersStayBounded(t *testing.T) {
	ctx := context.Background()
	base := time.Date(2026, time.January, 5, 0, 0, 0, 0, time.UTC)
	now := base.Add(365 * 24 * time.Hour)
	fake := &memoFakeLedger{times: []time.Time{base.Add(time.Minute)}}
	memo := newQuotaBoundsMemo(fake.loader(), constantGeneration(0), 8)
	var wg sync.WaitGroup
	for g := 0; g < 8; g++ {
		wg.Add(1)
		go func(g int) {
			defer wg.Done()
			for i := 0; i < 50; i++ {
				from := base.Add(time.Duration((g*50+i)%40) * time.Hour)
				q := quotaBoundsQuery{provider: "codex", authID: "a.json", from: from, to: from.Add(time.Hour)}
				if _, _, _, err := memo.bounds(ctx, q, 0, now); err != nil {
					t.Error(err)
					return
				}
			}
		}(g)
	}
	wg.Wait()
	if size := memo.size(); size > 8 {
		t.Fatalf("memo size = %d, want <= 8", size)
	}
}

func TestQuotaWindowHistoryMatchesWithStoreGeneration(t *testing.T) {
	ctx := context.Background()
	rng := rand.New(rand.NewSource(3))
	base := time.Date(2026, time.January, 5, 0, 0, 0, 0, time.UTC)
	currentStart := base.Add(2 * memoTestWeek)
	now := currentStart.Add(2 * 24 * time.Hour)
	svc := openTestService(t)
	for _, o := range weeklyObservations(base, 2, rng) {
		if err := svc.Store().UpsertAuthQuotaWindowObservation(ctx, o); err != nil {
			t.Fatal(err)
		}
	}
	first := memoTestItem(currentStart)
	svc.applyQuotaWindowHistory(ctx, &first, now)
	second := memoTestItem(currentStart)
	svc.applyQuotaWindowHistory(ctx, &second, now)
	if !reflect.DeepEqual(first.Windows, second.Windows) {
		t.Fatalf("store-backed memo changed history: %#v vs %#v", first.Windows, second.Windows)
	}
}

// size reports the entry count under the lock; only the memo tests need it.
func (m *quotaBoundsMemo) size() int {
	m.mu.Lock()
	defer m.mu.Unlock()
	return len(m.entries)
}
