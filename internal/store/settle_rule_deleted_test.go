package store

import (
	"context"
	"testing"

	"github.com/yuluo688/credit-manager/internal/money"
)

func TestSettleAfterPricingRuleDeleted(t *testing.T) {
	ctx := context.Background()
	st := newTestStore(t)
	defer st.Close()
	key := newTestKey(t, ctx, st, PluginKeySpec{QuotaMicroUSD: 10_000})
	if err := st.PutPricingRule(ctx, PricingRule{
		ID: "r1", MatchKind: MatchExact, Pattern: "test-model", Priority: 1, Enabled: true,
		Price: money.PricePerMTok{Input: 1_000_000, Output: 1_000_000},
	}); err != nil {
		t.Fatalf("put rule: %v", err)
	}
	reservation, err := st.Reserve(ctx, reserveRequest(key, "rule-deleted", 1_000))
	if err != nil {
		t.Fatalf("reserve: %v", err)
	}
	if err := st.DeletePricingRule(ctx, "r1"); err != nil {
		t.Fatalf("delete rule: %v", err)
	}
	ruleID := "r1"
	ledgerID := NewID()
	if _, err := st.Settle(ctx, Settlement{
		LedgerID: ledgerID, ReservationID: reservation.ID, Model: "test-model",
		PricingRuleID: &ruleID, Usage: money.TokenUsage{Input: 10}, CostMicroUSD: 5, EstimatedCostMicroUSD: 1000, Source: "usage",
	}); err != nil {
		t.Fatalf("settle after rule deletion: %v", err)
	}
	var storedRuleID string
	if err := st.db.QueryRowContext(ctx, `SELECT COALESCE(pricing_rule_id, '') FROM usage_ledger WHERE id = ?`, ledgerID).Scan(&storedRuleID); err != nil {
		t.Fatalf("read ledger rule id: %v", err)
	}
	if storedRuleID != "" {
		t.Fatalf("stored pricing rule id = %q, want empty after rule deletion", storedRuleID)
	}
}
