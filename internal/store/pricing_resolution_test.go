package store

import (
	"context"
	"testing"
	"time"

	"github.com/yuluo688/credit-manager/internal/money"
)

func putTestRule(t *testing.T, st *Store, id string, input money.MicroUSD) {
	t.Helper()
	if err := st.PutPricingRule(context.Background(), PricingRule{
		ID: id, MatchKind: MatchExact, Pattern: id, Priority: 1, Enabled: true, Price: money.PricePerMTok{Input: input},
	}); err != nil {
		t.Fatal(err)
	}
}

func countRows(t *testing.T, st *Store, query string) int {
	t.Helper()
	var count int
	if err := st.db.QueryRowContext(context.Background(), query).Scan(&count); err != nil {
		t.Fatal(err)
	}
	return count
}

// An older binary writes rules with plain SQL; the database keeps the versions.
func TestRuleVersionsAreKeptByTheDatabase(t *testing.T) {
	st := newTestStore(t)
	ctx := context.Background()
	putTestRule(t, st, "a", 1)
	putTestRule(t, st, "a", 2)
	if got := countRows(t, st, `SELECT COUNT(1) FROM pricing_rule_versions WHERE id='a' AND input_per_mtok_micro_usd=1`); got != 1 {
		t.Fatalf("versions after upsert = %d", got)
	}
	if _, err := st.db.ExecContext(ctx, `DELETE FROM pricing_rules WHERE id='a'`); err != nil {
		t.Fatal(err)
	}
	if got := countRows(t, st, `SELECT COUNT(1) FROM pricing_rule_versions
		WHERE id='a' AND input_per_mtok_micro_usd=2 AND retired_at_unix_ms >= updated_at_unix_ms`); got != 1 {
		t.Fatalf("version after delete = %d", got)
	}
}

// Beta05 names its ledger columns, so the added column stays NULL for its rows.
func TestOlderBinaryLedgerInsertStillWorks(t *testing.T) {
	st := newTestStore(t)
	ctx := context.Background()
	key := newTestKey(t, ctx, st, PluginKeySpec{})
	reservation, err := st.Reserve(ctx, ReserveRequest{CallerID: key.CallerID, PluginKeyID: key.ID, IdempotencyKey: "old", Model: "m", RequestTokenEstimate: 1})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := st.db.ExecContext(ctx, `INSERT INTO usage_ledger(
		id, reservation_id, caller_id, plugin_key_id, model, input_tokens, output_tokens, reasoning_tokens, cached_tokens,
		cache_read_tokens, cache_creation_tokens, cost_micro_usd, source, created_at_unix_ms
	) VALUES ('old', ?, ?, ?, 'm', 0, 0, 0, 0, 0, 0, 0, 'usage', 1)`, reservation.ID, key.CallerID, key.ID); err != nil {
		t.Fatal(err)
	}
	entry, err := st.GetUsage(ctx, "old")
	if err != nil || entry.PricingBasis != nil {
		t.Fatalf("basis = %v err=%v", entry.PricingBasis, err)
	}
}

func TestLostPricingNamesAreRecordedOnce(t *testing.T) {
	st := newTestStore(t)
	ctx := context.Background()
	key := newTestKey(t, ctx, st, PluginKeySpec{})
	billed := func(model string, cost money.MicroUSD) {
		reservation, err := st.Reserve(ctx, ReserveRequest{CallerID: key.CallerID, PluginKeyID: key.ID, IdempotencyKey: model, Model: model, RequestTokenEstimate: 1})
		if err != nil {
			t.Fatal(err)
		}
		if _, err := st.Settle(ctx, Settlement{ReservationID: reservation.ID, Model: model, CostMicroUSD: cost}); err != nil {
			t.Fatal(err)
		}
	}
	putTestRule(t, st, "kept", 1)
	billed("kept", 5)
	billed("gone", 5)
	billed("free", 0)
	policy := UnknownPricingPolicyInput{Policy: "deny"}
	if err := st.FillLostPricingNames(ctx, policy); err != nil {
		t.Fatal(err)
	}
	billed("later", 5)
	if err := st.FillLostPricingNames(ctx, policy); err != nil {
		t.Fatal(err)
	}
	if got := countRows(t, st, `SELECT COUNT(1) FROM pricing_lost_names WHERE model='gone'`); got != 1 {
		t.Fatalf("lost 'gone' = %d", got)
	}
	if got := countRows(t, st, `SELECT COUNT(1) FROM pricing_lost_names`); got != 1 {
		t.Fatalf("lost names = %d", got)
	}
}

// Any change a resolved answer can show must move the revision, or a keeper
// keeps stale segments.
func TestRevisionChangesWithRuleHistory(t *testing.T) {
	st := newTestStore(t)
	ctx := context.Background()
	policy := UnknownPricingPolicyInput{Policy: "deny"}
	revision := func() string {
		t.Helper()
		value, err := st.EffectiveRevision(ctx, policy)
		if err != nil {
			t.Fatal(err)
		}
		return value
	}
	before := revision()
	putTestRule(t, st, "alias", 1)
	time.Sleep(2 * time.Millisecond) // a rule must be in force to matter
	if err := st.DeletePricingRule(ctx, "alias"); err != nil {
		t.Fatal(err)
	}
	after := revision()
	if before == after {
		t.Fatal("revision unchanged after a rule was created and deleted")
	}
	snapshot, err := st.EffectivePricingSnapshotFor(ctx, nil, []EffectiveBackendPair{{Model: "alias"}}, policy)
	if err != nil || snapshot.Revision != after {
		t.Fatalf("snapshot revision %s, want %s (err=%v)", snapshot.Revision, after, err)
	}
}

// A switched-off unpriced model is not a restored price: restoring at $0 would
// rewrite billed history.
func TestDisabledZeroRuleDoesNotRestoreALostName(t *testing.T) {
	for name, existsAtInstall := range map[string]bool{"created later": false, "present at install": true} {
		t.Run(name, func(t *testing.T) {
			st := newTestStore(t)
			ctx := context.Background()
			key := newTestKey(t, ctx, st, PluginKeySpec{})
			reservation, err := st.Reserve(ctx, ReserveRequest{CallerID: key.CallerID, PluginKeyID: key.ID, IdempotencyKey: "i", Model: "gone", RequestTokenEstimate: 1})
			if err != nil {
				t.Fatal(err)
			}
			if _, err := st.Settle(ctx, Settlement{ReservationID: reservation.ID, Model: "gone", CostMicroUSD: 5}); err != nil {
				t.Fatal(err)
			}
			off := PricingRule{ID: "gone", MatchKind: MatchExact, Pattern: "gone", Priority: 1}
			policy := UnknownPricingPolicyInput{Policy: "deny"}
			if existsAtInstall {
				if err := st.PutPricingRule(ctx, off); err != nil {
					t.Fatal(err)
				}
				if _, err := st.db.ExecContext(ctx, `UPDATE schema_migrations SET applied_at_unix_ms=? WHERE version=37`, nowUnixMilli()); err != nil {
					t.Fatal(err)
				}
			}
			if err := st.FillLostPricingNames(ctx, policy); err != nil {
				t.Fatal(err)
			}
			if !existsAtInstall {
				time.Sleep(2 * time.Millisecond)
				if err := st.PutPricingRule(ctx, off); err != nil {
					t.Fatal(err)
				}
			}
			snapshot, err := st.EffectivePricingSnapshotFor(ctx, nil, []EffectiveBackendPair{{Model: "gone"}}, policy)
			if err != nil {
				t.Fatal(err)
			}
			if first := (*snapshot.Resolved)[0].Segments[0]; first.Status != ResolutionRuleLost {
				t.Fatalf("segment before install = %+v", first)
			}
		})
	}
}

// Billing shares the single connection, so segments are computed after the read
// transaction is released.
func TestResolveDoesNotHoldTheConnection(t *testing.T) {
	st := newTestStore(t)
	ran := false
	resolveHook = func() {
		ran = true
		ctx, cancel := context.WithTimeout(context.Background(), time.Second)
		defer cancel()
		var one int
		if err := st.db.QueryRowContext(ctx, `SELECT 1`).Scan(&one); err != nil {
			t.Errorf("connection held while resolving: %v", err)
		}
	}
	t.Cleanup(func() { resolveHook = nil })
	if _, err := st.EffectivePricingSnapshotFor(context.Background(), nil, []EffectiveBackendPair{{Model: "m"}},
		UnknownPricingPolicyInput{Policy: "deny"}); err != nil || !ran {
		t.Fatalf("ran=%v err=%v", ran, err)
	}
}
