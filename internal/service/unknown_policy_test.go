package service

import (
	"context"
	"testing"
)

func TestAllowPolicyAdmitsUnmatchedModel(t *testing.T) {
	svc := openTestService(t)
	ctx := context.Background()
	if err := svc.Store().DeletePricingRule(ctx, BootstrapPricingRuleID); err != nil {
		t.Fatal(err)
	}
	key, _, err := svc.MintKey(ctx, BootstrapCallerID, "k", 1_000_000, nil)
	if err != nil {
		t.Fatal(err)
	}
	plan, err := svc.BuildReservePlan(ctx, "some-model", []byte(`{"model":"some-model","messages":[{"role":"user","content":"hi"}]}`))
	if err != nil {
		t.Fatal(err)
	}
	if _, err := svc.Reserve(ctx, key, plan, ""); err != nil {
		t.Fatalf("reserve: %v", err)
	}
}
