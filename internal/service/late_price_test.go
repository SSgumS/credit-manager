package service

import (
	"context"
	"fmt"
	"testing"

	"github.com/yuluo688/credit-manager/internal/config"
	"github.com/yuluo688/credit-manager/internal/money"
	"github.com/yuluo688/credit-manager/internal/store"
	"github.com/yuluo688/credit-manager/internal/usageparse"
)

// ownRule prices the fixture's model by its own rule: 10 input and 5 output
// tokens cost 55. The fixture's catch-all would charge 15.
func ownRule(mutate ...func(*store.PricingRule)) store.PricingRule {
	rule := store.PricingRule{ID: "own", MatchKind: store.MatchExact, Pattern: "m", Priority: 10, Enabled: true,
		Price: money.PricePerMTok{Input: 3_000_000, Output: 5_000_000}}
	for _, m := range mutate {
		m(&rule)
	}
	return rule
}

func (f *settleFixture) putRule(rule store.PricingRule) {
	f.t.Helper()
	if err := f.svc.Store().PutPricingRule(context.Background(), rule); err != nil {
		f.t.Fatal(err)
	}
}

func (f *settleFixture) deleteOwnRule() {
	f.t.Helper()
	if err := f.svc.Store().DeletePricingRule(context.Background(), "own"); err != nil {
		f.t.Fatal(err)
	}
}

func (f *settleFixture) settleMissing() error {
	return f.svc.SettleFromUsage(context.Background(), f.reservation, f.plan, usageparse.Result{}, "openai", store.UsageMetrics{})
}

func (f *settleFixture) settleFailed() error {
	return f.svc.SettleZeroCostAttempt(context.Background(), f.reservation, f.plan, AttemptMetrics("failed"), SourceAttemptFailed, "upstream_error")
}

func TestLateHostUsageKeepsTheAdmissionPrice(t *testing.T) {
	f := newSettleFixture(t, "first")
	changes := map[string]func(){
		"edited": func() {
			f.putRule(ownRule(func(r *store.PricingRule) { r.Price = money.PricePerMTok{Input: 30_000_000, Output: 50_000_000} }))
		},
		"deleted": f.deleteOwnRule,
	}
	settlements := map[string]func() error{"body usage": f.settleParsed, "no usage": f.settleMissing, "failed attempt": f.settleFailed}
	var want money.MicroUSD
	for change, apply := range changes {
		for kind, settle := range settlements {
			for _, when := range []string{"before settlement", "during settlement", "after settlement"} {
				if kind == "no usage" && when == "during settlement" {
					continue // settled under the capture lock, so nothing can arrive in between
				}
				name := fmt.Sprintf("%s %s, %s", change, when, kind)
				f.putRule(ownRule())
				f.reserve(name)
				obs := f.hostUsage(name, 10)
				switch when {
				case "before settlement":
					apply()
				case "during settlement":
					settleHooks = settleTestHooks{beforeCommit: func(string) { apply(); f.deliver(obs) }}
				}
				err := settle()
				settleHooks = settleTestHooks{}
				if err != nil {
					t.Fatalf("%s: %v", name, err)
				}
				if when == "after settlement" {
					apply()
				}
				f.deliver(obs)
				f.deliver(obs)
				if entry := f.entry(); entry.CostMicroUSD != 55 || entry.Usage.Input != 10 {
					t.Errorf("%s: cost=%d input=%d, want cost=55 input=10", name, entry.CostMicroUSD, entry.Usage.Input)
				}
				want += 55
			}
		}
	}
	key, err := f.svc.Store().GetPluginKey(context.Background(), f.key.ID)
	if err != nil || key.SettledSpendMicroUSD != want {
		t.Fatalf("settled spend = %d, want %d (err=%v)", key.SettledSpendMicroUSD, want, err)
	}
}

func TestLateHostUsageSelectsTheTierOfTheAdmissionPrice(t *testing.T) {
	f := newSettleFixture(t, "first")
	tiered := ownRule(func(r *store.PricingRule) {
		r.Tiers = []money.PriceTier{
			{Kind: money.PriceTierContext, Threshold: 100, Price: money.PricePerMTok{Input: 6_000_000, Output: 10_000_000}},
			{Kind: money.PriceTierService, Service: "priority", Price: money.PricePerMTok{Input: 9_000_000, Output: 15_000_000}},
		}
	})
	for _, tc := range []struct {
		name, serviceTier string
		input             int64
		want              money.MicroUSD
	}{
		{"base", "", 10, 55},
		{"context", "", 200, 1250},
		{"service", "priority", 10, 165},
	} {
		f.putRule(tiered)
		f.reserve(tc.name)
		if err := f.settleParsed(); err != nil {
			t.Fatal(err)
		}
		f.deleteOwnRule()
		obs := f.hostUsage(tc.name, tc.input)
		obs.ServiceTier = tc.serviceTier
		f.deliver(obs)
		if cost := f.entry().CostMicroUSD; cost != tc.want {
			t.Errorf("%s tier: cost = %d, want %d", tc.name, cost, tc.want)
		}
	}
}

func TestLateHostUsageKeepsThePerImagePrice(t *testing.T) {
	f := newSettleFixture(t, "first")
	for _, tc := range []struct {
		name   string
		settle func() error
		want   money.MicroUSD
	}{{"settled", f.settleMissing, 7}, {"failed", f.settleFailed, 0}} {
		f.putRule(ownRule(func(r *store.PricingRule) {
			r.Price = money.PricePerMTok{BillingMode: money.BillingPerImage, PerImage: 7}
		}))
		f.reserve(tc.name)
		if err := tc.settle(); err != nil {
			t.Fatal(err)
		}
		f.putRule(ownRule())
		f.deliver(f.hostUsage(tc.name, 10))
		if entry := f.entry(); entry.CostMicroUSD != tc.want || entry.Usage.Input != 10 {
			t.Errorf("%s: cost=%d input=%d, want cost=%d input=10", tc.name, entry.CostMicroUSD, entry.Usage.Input, tc.want)
		}
	}
}

func TestReconfigureKeepsTheAdmissionPrice(t *testing.T) {
	Shutdown()
	ctx := context.Background()
	cfg := config.Default()
	cfg.DataDir = t.TempDir()
	old, err := Open(ctx, cfg)
	if err != nil {
		t.Fatal(err)
	}
	current.Store(old)
	t.Cleanup(Shutdown)
	key, _, err := old.MintKey(ctx, BootstrapCallerID, "reconfigure", 1_000_000_000, nil)
	if err != nil {
		t.Fatal(err)
	}
	f := &settleFixture{t: t, svc: old, key: key}
	f.putRule(ownRule())
	f.reserve("reconfigure")
	if err := f.settleParsed(); err != nil {
		t.Fatal(err)
	}
	f.deleteOwnRule()
	if err := Configure(ctx, []byte(fmt.Sprintf("data_dir: %q\n", cfg.DataDir))); err != nil {
		t.Fatal(err)
	}
	f.svc = Current()
	f.deliver(f.hostUsage("reconfigure", 10))
	if cost := f.entry().CostMicroUSD; f.svc == old || cost != 55 {
		t.Fatalf("reconfigured=%v cost=%d, want cost 55", f.svc != old, cost)
	}
}
