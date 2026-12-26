package store

import (
	"context"
	"database/sql"
	"fmt"
	"math"
	"math/rand"
	"path/filepath"
	"reflect"
	"sync"
	"testing"
	"time"

	"github.com/yuluo688/credit-manager/internal/money"
)

// legacyUsedAuthsQuery is the full-scan ListUsedAuths query kept as the test oracle.
const legacyUsedAuthsQuery = `
SELECT account, COALESCE(MAX(NULLIF(auth_index, '')), ''), COALESCE(MAX(NULLIF(auth_provider, '')), ''),
	COALESCE(MAX(NULLIF(auth_name, '')), ''), COALESCE(MAX(NULLIF(auth_label, '')), ''), COALESCE(MAX(NULLIF(auth_email, '')), '')
FROM (SELECT *, COALESCE(NULLIF(TRIM(auth_name), ''), NULLIF(TRIM(auth_id), ''), TRIM(COALESCE(auth_index, ''))) AS account FROM usage_ledger
	WHERE COALESCE(TRIM(auth_id), '') != '' OR COALESCE(TRIM(auth_index), '') != '' OR COALESCE(TRIM(auth_name), '') != '')
GROUP BY account
ORDER BY 5 COLLATE NOCASE, 6 COLLATE NOCASE, 4 COLLATE NOCASE, 1 COLLATE NOCASE`

// legacyUsedModelsQuery is the full-scan unfiltered model summary kept as the test oracle.
const legacyUsedModelsQuery = `
SELECT u.model, COUNT(1), COALESCE(SUM(u.cost_micro_usd), 0),
	COALESCE(SUM(u.input_tokens), 0), COALESCE(SUM(u.output_tokens), 0),
	COALESCE(SUM(CASE WHEN u.total_tokens > 0 THEN u.total_tokens
		WHEN (u.input_tokens + u.output_tokens + u.reasoning_tokens) > 0 THEN (u.input_tokens + u.output_tokens + u.reasoning_tokens)
		ELSE u.cached_tokens END), 0),
	COALESCE(SUM(u.cache_read_tokens), 0),
	AVG(CASE WHEN u.tokens_per_second IS NOT NULL AND u.tokens_per_second > 0 THEN u.tokens_per_second END),
	COALESCE(SUM(CASE WHEN u.input_tokens > 0 THEN u.input_tokens
		ELSE (CASE WHEN u.cache_read_tokens > 0 THEN u.cache_read_tokens ELSE u.cached_tokens END) + u.cache_creation_tokens END), 0),
	COALESCE(SUM(CASE WHEN u.tokens_per_second > 0 THEN u.tokens_per_second ELSE 0 END), 0),
	COALESCE(SUM(CASE WHEN u.tokens_per_second > 0 THEN 1 ELSE 0 END), 0)
FROM usage_ledger u GROUP BY u.model ORDER BY COALESCE(SUM(u.cost_micro_usd), 0) DESC, COUNT(1) DESC, u.model ASC`

type authColumns struct {
	id, index, name, label, provider, email *string
}

type ledgerRow struct {
	model                                                                   string
	input, output, reasoning, cached, cacheRead, cacheCreation, total, cost int64
	tps                                                                     *float64
	auth                                                                    authColumns
	createdMS                                                               int64
}

func stringPtr(value string) *string { return &value }

func floatPtr(value float64) *float64 { return &value }

func itoa(value int) string { return fmt.Sprintf("%d", value) }

// execer is satisfied by *sql.DB and *sql.Tx so fixtures can run either way.
type execer interface {
	ExecContext(ctx context.Context, query string, args ...any) (sql.Result, error)
}

func insertLedgerRow(t *testing.T, db execer, id string, row ledgerRow) {
	t.Helper()
	var tps any
	if row.tps != nil {
		tps = *row.tps
	}
	_, err := db.ExecContext(context.Background(), `INSERT INTO usage_ledger(
		id, reservation_id, caller_id, plugin_key_id, model, input_tokens, output_tokens, reasoning_tokens, cached_tokens,
		cache_read_tokens, cache_creation_tokens, total_tokens, cost_micro_usd, source, tokens_per_second,
		auth_id, auth_index, auth_name, auth_label, auth_provider, auth_email, created_at_unix_ms
	) VALUES (?, ?, 'caller', COALESCE((SELECT id FROM plugin_keys ORDER BY id LIMIT 1), 'key'), ?, ?, ?, ?, ?, ?, ?, ?, ?, 'usage', ?, ?, ?, ?, ?, ?, ?, ?)`,
		id, "r-"+id, row.model, row.input, row.output, row.reasoning, row.cached, row.cacheRead, row.cacheCreation,
		row.total, row.cost, tps,
		nullableStringPtr(row.auth.id), nullableStringPtr(row.auth.index), nullableStringPtr(row.auth.name),
		nullableStringPtr(row.auth.label), nullableStringPtr(row.auth.provider), nullableStringPtr(row.auth.email),
		row.createdMS)
	if err != nil {
		t.Fatalf("insert ledger row %s: %v", id, err)
	}
}

func nullableStringPtr(value *string) any {
	if value == nil {
		return nil
	}
	return *value
}

// usageFixtureStore opens a migrated store with ledger foreign keys disabled,
// matching the other ledger fixtures in this package.
func usageFixtureStore(t *testing.T) (*Store, PluginKey) {
	t.Helper()
	ctx := context.Background()
	st := newTestStore(t)
	t.Cleanup(func() { _ = st.Close() })
	key := newTestKey(t, ctx, st, PluginKeySpec{QuotaMicroUSD: 1_000_000})
	if _, err := st.db.ExecContext(ctx, `PRAGMA foreign_keys = OFF`); err != nil {
		t.Fatalf("disable foreign keys: %v", err)
	}
	return st, key
}

// assertUsageRollupsMatchLegacy compares the materialized summaries against the
// full-scan oracle queries. Float TPS aggregates use a relative tolerance because
// incremental maintenance and SQL SUM can round in different orders; all integer
// and string fields must match exactly.
func assertUsageRollupsMatchLegacy(t *testing.T, st *Store) {
	t.Helper()
	ctx := context.Background()
	wantModels := legacyModelSummaries(t, st)
	gotModels, err := st.SummarizeAllUsageByModel(ctx)
	if err != nil {
		t.Fatalf("summarize all usage by model: %v", err)
	}
	if len(gotModels) != len(wantModels) {
		t.Fatalf("model count = %d, want %d\ngot  %#v\nwant %#v", len(gotModels), len(wantModels), gotModels, wantModels)
	}
	for i := range wantModels {
		assertModelSummaryEqual(t, gotModels[i], wantModels[i])
	}
	wantAuths := legacyUsedAuths(t, st)
	gotAuths, err := st.ListUsedAuths(ctx)
	if err != nil {
		t.Fatalf("list used auths: %v", err)
	}
	if !reflect.DeepEqual(gotAuths, wantAuths) {
		t.Fatalf("used auths mismatch\ngot  %#v\nwant %#v", gotAuths, wantAuths)
	}
}

func assertModelSummaryEqual(t *testing.T, got, want UsageModelSummary) {
	t.Helper()
	if got.Model != want.Model || got.RequestCount != want.RequestCount || got.CostMicroUSD != want.CostMicroUSD ||
		got.InputTokens != want.InputTokens || got.OutputTokens != want.OutputTokens || got.TotalTokens != want.TotalTokens ||
		got.CacheReadTokens != want.CacheReadTokens || got.CacheRelatedTokens != want.CacheRelatedTokens ||
		got.TPSCount != want.TPSCount || !floatClose(got.TPSSum, want.TPSSum) {
		t.Fatalf("model summary = %#v, want %#v", got, want)
	}
	if (got.AvgTokensPerSecond == nil) != (want.AvgTokensPerSecond == nil) {
		t.Fatalf("model %q avg tps nil mismatch: got %v want %v", got.Model, got.AvgTokensPerSecond, want.AvgTokensPerSecond)
	}
	if want.AvgTokensPerSecond != nil && !floatClose(*got.AvgTokensPerSecond, *want.AvgTokensPerSecond) {
		t.Fatalf("model %q avg tps = %v, want %v", got.Model, *got.AvgTokensPerSecond, *want.AvgTokensPerSecond)
	}
}

func floatClose(a, b float64) bool {
	return math.Abs(a-b) <= 1e-9*math.Max(1, math.Max(math.Abs(a), math.Abs(b)))
}

func legacyModelSummaries(t *testing.T, st *Store) []UsageModelSummary {
	t.Helper()
	rows, err := st.db.QueryContext(context.Background(), legacyUsedModelsQuery)
	if err != nil {
		t.Fatalf("legacy model query: %v", err)
	}
	defer rows.Close()
	var out []UsageModelSummary
	for rows.Next() {
		var item UsageModelSummary
		var avg sql.NullFloat64
		if err := rows.Scan(&item.Model, &item.RequestCount, &item.CostMicroUSD, &item.InputTokens, &item.OutputTokens,
			&item.TotalTokens, &item.CacheReadTokens, &avg, &item.CacheRelatedTokens, &item.TPSSum, &item.TPSCount); err != nil {
			t.Fatal(err)
		}
		if avg.Valid {
			value := avg.Float64
			item.AvgTokensPerSecond = &value
		}
		out = append(out, item)
	}
	if err := rows.Err(); err != nil {
		t.Fatal(err)
	}
	return out
}

func legacyUsedAuths(t *testing.T, st *Store) []UsageAuthSummary {
	t.Helper()
	rows, err := st.db.QueryContext(context.Background(), legacyUsedAuthsQuery)
	if err != nil {
		t.Fatalf("legacy auth query: %v", err)
	}
	defer rows.Close()
	var out []UsageAuthSummary
	for rows.Next() {
		var item UsageAuthSummary
		if err := rows.Scan(&item.AuthAccount, &item.AuthIndex, &item.Provider, &item.Name, &item.Label, &item.Email); err != nil {
			t.Fatal(err)
		}
		item.AuthID = item.AuthAccount
		out = append(out, item)
	}
	if err := rows.Err(); err != nil {
		t.Fatal(err)
	}
	return out
}

var (
	fixtureModels    = []string{"", "m-a", "m-b", "m-c"}
	fixtureAuthNames = []string{"", "  ", "a.json", " a.json ", "b.json", "c.json"}
	fixtureAuthIDs   = []string{"", "  ", "sel-1", "sel-2", "a.json"}
	fixtureAuthIdx   = []string{"", "idx-0", "idx-1", " idx-1", "idx-2"}
	fixtureLabels    = []string{"", "Label A", "label a", "Label B"}
	fixtureEmails    = []string{"", "x@y", "z@y"}
	fixtureProviders = []string{"", "codex", "claude"}
)

func pick(rng *rand.Rand, pool []string) string { return pool[rng.Intn(len(pool))] }

// maybe returns nil for roughly one third of draws so NULL columns are exercised.
func maybe(rng *rand.Rand, value string) *string {
	if rng.Intn(3) == 0 {
		return nil
	}
	return stringPtr(value)
}

func randomLedgerRow(rng *rand.Rand, seq int) ledgerRow {
	var tps *float64
	if rng.Intn(3) != 0 {
		value := float64(rng.Intn(400)) / 4
		tps = floatPtr(value)
	}
	return ledgerRow{
		model:         pick(rng, fixtureModels),
		input:         int64(rng.Intn(500)),
		output:        int64(rng.Intn(500)),
		reasoning:     int64(rng.Intn(50)),
		cached:        int64(rng.Intn(50)),
		cacheRead:     int64(rng.Intn(50)),
		cacheCreation: int64(rng.Intn(50)),
		total:         int64(rng.Intn(1000)),
		cost:          int64(rng.Intn(10_000)),
		tps:           tps,
		auth: authColumns{
			id:       maybe(rng, pick(rng, fixtureAuthIDs)),
			index:    maybe(rng, pick(rng, fixtureAuthIdx)),
			name:     maybe(rng, pick(rng, fixtureAuthNames)),
			label:    maybe(rng, pick(rng, fixtureLabels)),
			provider: maybe(rng, pick(rng, fixtureProviders)),
			email:    maybe(rng, pick(rng, fixtureEmails)),
		},
		createdMS: time.Date(2026, time.October, 1, 0, 0, 0, 0, time.UTC).UnixMilli() + int64(seq)*1000,
	}
}

// randomLedgerWrite applies one write through the production paths or a direct
// column update covering every column the rollup triggers observe.
func randomLedgerWrite(t *testing.T, rng *rand.Rand, st *Store, ids *[]string, seq int) {
	t.Helper()
	ctx := context.Background()
	if len(*ids) == 0 || rng.Intn(10) < 4 {
		id := fmt.Sprintf("row-%d", seq)
		insertLedgerRow(t, st.db, id, randomLedgerRow(rng, seq))
		*ids = append(*ids, id)
		return
	}
	id := (*ids)[rng.Intn(len(*ids))]
	switch rng.Intn(6) {
	case 0:
		identity := AuthIdentity{
			AuthID: pick(rng, fixtureAuthIDs), AuthIndex: pick(rng, fixtureAuthIdx), Name: pick(rng, fixtureAuthNames),
			Label: pick(rng, fixtureLabels), Provider: pick(rng, fixtureProviders), Email: pick(rng, fixtureEmails),
		}
		if identity.Empty() {
			return
		}
		if err := st.UpdateUsageAuth(ctx, id, identity); err != nil {
			t.Fatalf("update usage auth: %v", err)
		}
	case 1:
		usage := money.TokenUsage{
			Input: int64(rng.Intn(500)), Output: int64(rng.Intn(500)), Reasoning: int64(rng.Intn(50)),
			Cached: int64(rng.Intn(50)), CacheRead: int64(rng.Intn(50)), CacheCreation: int64(rng.Intn(50)),
		}
		if err := st.UpdateUsageDetail(ctx, id, usage, money.MicroUSD(rng.Intn(10_000))); err != nil {
			t.Fatalf("update usage detail: %v", err)
		}
	case 2:
		setLedgerColumn(t, st, id, "auth_name", maybe(rng, pick(rng, fixtureAuthNames)))
	case 3:
		setLedgerColumn(t, st, id, "auth_label", maybe(rng, pick(rng, fixtureLabels)))
	case 4:
		setLedgerColumn(t, st, id, "auth_index", maybe(rng, pick(rng, fixtureAuthIdx)))
	case 5:
		setLedgerColumn(t, st, id, "model", stringPtr(pick(rng, fixtureModels)))
	}
}

func setLedgerColumn(t *testing.T, st *Store, id, column string, value *string) {
	t.Helper()
	if _, err := st.db.ExecContext(context.Background(), `UPDATE usage_ledger SET `+column+` = ? WHERE id = ?`, nullableStringPtr(value), id); err != nil {
		t.Fatalf("update %s: %v", column, err)
	}
}

func TestUsageRollupsMatchLegacyQueriesUnderRandomWrites(t *testing.T) {
	for _, seed := range []int64{1, 7, 42} {
		t.Run(fmt.Sprintf("seed-%d", seed), func(t *testing.T) {
			st, _ := usageFixtureStore(t)
			rng := rand.New(rand.NewSource(seed))
			var ids []string
			for seq := 0; seq < 400; seq++ {
				randomLedgerWrite(t, rng, st, &ids, seq)
				if seq%25 == 0 {
					assertUsageRollupsMatchLegacy(t, st)
				}
			}
			assertUsageRollupsMatchLegacy(t, st)
		})
	}
}

func TestUsageAuthCatalogFollowsLateLabelAndAccountChanges(t *testing.T) {
	st, _ := usageFixtureStore(t)
	ctx := context.Background()
	base := time.Date(2026, time.October, 1, 0, 0, 0, 0, time.UTC).UnixMilli()
	insertLedgerRow(t, st.db, "old", ledgerRow{model: "m", cost: 1, createdMS: base,
		auth: authColumns{name: stringPtr("a.json"), index: stringPtr("idx-a")}})
	insertLedgerRow(t, st.db, "other", ledgerRow{model: "m", cost: 1, createdMS: base + 1,
		auth: authColumns{name: stringPtr("b.json")}})
	setLedgerColumn(t, st, "old", "auth_label", stringPtr("Late Label"))
	setLedgerColumn(t, st, "old", "auth_name", stringPtr("b.json"))

	auths, err := st.ListUsedAuths(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if len(auths) != 1 || auths[0].AuthAccount != "b.json" || auths[0].Label != "Late Label" {
		t.Fatalf("used auths after reassignment = %#v", auths)
	}
	assertUsageRollupsMatchLegacy(t, st)
}

func TestUsageRollupsMatchLegacyAfterMigratingPopulatedDatabase(t *testing.T) {
	ctx := context.Background()
	db, err := sql.Open("sqlite", filepath.Join(t.TempDir(), "v33.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	db.SetMaxOpenConns(1)
	if _, err := db.ExecContext(ctx, `CREATE TABLE IF NOT EXISTS schema_migrations (
		version INTEGER PRIMARY KEY, name TEXT NOT NULL, applied_at_unix_ms INTEGER NOT NULL)`); err != nil {
		t.Fatal(err)
	}
	for _, m := range migrations {
		if m.version > 33 {
			continue
		}
		if err := applyMigration(ctx, db, m); err != nil {
			t.Fatalf("apply migration %d: %v", m.version, err)
		}
	}
	rng := rand.New(rand.NewSource(99))
	base := time.Date(2026, time.October, 1, 0, 0, 0, 0, time.UTC).UnixMilli()
	for seq := 0; seq < 200; seq++ {
		row := randomLedgerRow(rng, seq)
		row.createdMS = base + int64(seq)
		insertLedgerRow(t, db, fmt.Sprintf("pre-%d", seq), row)
	}
	var beforeCount int64
	var beforeCost int64
	if err := db.QueryRowContext(ctx, `SELECT COUNT(1), SUM(cost_micro_usd) FROM usage_ledger`).Scan(&beforeCount, &beforeCost); err != nil {
		t.Fatal(err)
	}
	if err := Migrate(ctx, db); err != nil {
		t.Fatalf("migrate populated database: %v", err)
	}
	st := &Store{db: &observedDB{DB: db, observer: newOperationObserver()}}
	assertUsageRollupsMatchLegacy(t, st)
	var afterCount, afterCost int64
	if err := db.QueryRowContext(ctx, `SELECT COUNT(1), SUM(cost_micro_usd) FROM usage_ledger`).Scan(&afterCount, &afterCost); err != nil {
		t.Fatal(err)
	}
	if beforeCount != afterCount || beforeCost != afterCost {
		t.Fatalf("migration rewrote ledger: count %d->%d cost %d->%d", beforeCount, afterCount, beforeCost, afterCost)
	}
}

func TestUsageRollupsRollBackWithFailedWrite(t *testing.T) {
	ctx := context.Background()
	st, _ := usageFixtureStore(t)
	base := time.Date(2026, time.October, 1, 0, 0, 0, 0, time.UTC).UnixMilli()
	insertLedgerRow(t, st.db, "kept", ledgerRow{model: "m-a", cost: 5, input: 3, createdMS: base,
		auth: authColumns{name: stringPtr("a.json")}})
	before := legacyUsedAuths(t, st)
	beforeModels := legacyModelSummaries(t, st)

	tx, err := st.db.BeginTx(ctx, nil)
	if err != nil {
		t.Fatal(err)
	}
	insertLedgerRow(t, tx, "tx-new", ledgerRow{model: "m-b", cost: 9, createdMS: base + 1,
		auth: authColumns{name: stringPtr("b.json")}})
	if _, err := tx.ExecContext(ctx, `UPDATE usage_ledger SET auth_name = 'c.json', model = 'm-c' WHERE id = 'kept'`); err != nil {
		t.Fatal(err)
	}
	if err := tx.Rollback(); err != nil {
		t.Fatal(err)
	}

	after := legacyUsedAuths(t, st)
	if !reflect.DeepEqual(before, after) {
		t.Fatalf("rolled-back auth state leaked: before %#v after %#v", before, after)
	}
	assertUsageRollupsMatchLegacy(t, st)
	afterModels := legacyModelSummaries(t, st)
	if len(beforeModels) != len(afterModels) {
		t.Fatalf("rolled-back model state leaked: before %#v after %#v", beforeModels, afterModels)
	}
}

func TestUsageRollupsStayConsistentUnderConcurrentWrites(t *testing.T) {
	ctx := context.Background()
	st, _ := usageFixtureStore(t)
	var (
		wg   sync.WaitGroup
		mu   sync.Mutex
		ids  []string
		seqs = make(chan int, 400)
	)
	for seq := 0; seq < 400; seq++ {
		seqs <- seq
	}
	close(seqs)
	errs := make(chan error, 8)
	for w := 0; w < 4; w++ {
		wg.Add(1)
		go func(worker int) {
			defer wg.Done()
			rng := rand.New(rand.NewSource(int64(100 + worker)))
			for seq := range seqs {
				mu.Lock()
				randomLedgerWriteQuiet(st, rng, &ids, seq, errs)
				mu.Unlock()
			}
		}(w)
	}
	for r := 0; r < 2; r++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for i := 0; i < 50; i++ {
				if _, err := st.ListUsedAuths(ctx); err != nil {
					errs <- err
					return
				}
				if _, err := st.SummarizeAllUsageByModel(ctx); err != nil {
					errs <- err
					return
				}
			}
		}()
	}
	wg.Wait()
	close(errs)
	for err := range errs {
		t.Fatalf("concurrent write or read failed: %v", err)
	}
	assertUsageRollupsMatchLegacy(t, st)
}

// randomLedgerWriteQuiet reports failures on errs instead of t.Fatal, so it is
// safe to call from worker goroutines.
func randomLedgerWriteQuiet(st *Store, rng *rand.Rand, ids *[]string, seq int, errs chan<- error) {
	ctx := context.Background()
	if len(*ids) == 0 || rng.Intn(10) < 4 {
		id := fmt.Sprintf("row-%d", seq)
		if _, err := st.db.ExecContext(ctx, `INSERT INTO usage_ledger(
			id, reservation_id, caller_id, plugin_key_id, model, input_tokens, output_tokens, reasoning_tokens, cached_tokens,
			cache_read_tokens, cache_creation_tokens, total_tokens, cost_micro_usd, source,
			auth_name, auth_index, created_at_unix_ms
		) VALUES (?, ?, 'caller', 'key', 'm-a', 1, 1, 0, 0, 0, 0, 2, 3, 'usage', ?, ?, ?)`,
			id, "r-"+id, pick(rng, fixtureAuthNames), pick(rng, fixtureAuthIdx),
			time.Date(2026, time.October, 1, 0, 0, 0, 0, time.UTC).UnixMilli()+int64(seq)); err != nil {
			errs <- err
			return
		}
		*ids = append(*ids, id)
		return
	}
	id := (*ids)[rng.Intn(len(*ids))]
	identity := AuthIdentity{Name: pick(rng, fixtureAuthNames), Label: pick(rng, fixtureLabels), AuthIndex: pick(rng, fixtureAuthIdx)}
	if identity.Empty() {
		return
	}
	if err := st.UpdateUsageAuth(ctx, id, identity); err != nil {
		errs <- err
	}
}

func TestSummarizeAllUsageByModelOrdersLikeFilteredSummary(t *testing.T) {
	ctx := context.Background()
	st, _ := usageFixtureStore(t)
	base := time.Date(2026, time.October, 1, 0, 0, 0, 0, time.UTC).UnixMilli()
	insertLedgerRow(t, st.db, "a", ledgerRow{model: "m-b", cost: 10, createdMS: base})
	insertLedgerRow(t, st.db, "b", ledgerRow{model: "m-a", cost: 10, createdMS: base + 1})
	insertLedgerRow(t, st.db, "c", ledgerRow{model: "m-c", cost: 20, createdMS: base + 2})
	got, err := st.SummarizeAllUsageByModel(ctx)
	if err != nil {
		t.Fatal(err)
	}
	var order []string
	for _, item := range got {
		order = append(order, item.Model)
	}
	if !reflect.DeepEqual(order, []string{"m-c", "m-a", "m-b"}) {
		t.Fatalf("model order = %v", order)
	}
}
