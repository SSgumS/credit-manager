package service

import (
	"context"
	"encoding/json"
	"os"
	"reflect"
	"sort"
	"testing"

	"github.com/yuluo688/credit-manager/internal/config"
	"github.com/yuluo688/credit-manager/internal/money"
	"github.com/yuluo688/credit-manager/internal/store"
	"github.com/yuluo688/credit-manager/internal/usageparse"
)

type pricingCases struct {
	Scenarios []pricingScenario `json:"scenarios"`
}

type pricingScenario struct {
	Name                string              `json:"name"`
	InstallUnixMS       int64               `json:"install_unix_ms"`
	RulesSinceUnixMS    int64               `json:"rules_since_unix_ms"`
	UnknownPolicy       string              `json:"unknown_policy"`
	DefaultPrice        *money.PricePerMTok `json:"default_price"`
	LedgerBeforeInstall []struct {
		Model string `json:"model"`
		Cost  int64  `json:"cost_micro_usd"`
	} `json:"ledger_before_install"`
	Rules    []store.PricingRule          `json:"rules"`
	Changes  []pricingChange              `json:"changes"`
	Resolve  []store.EffectiveBackendPair `json:"resolve"`
	Resolved json.RawMessage              `json:"resolved"`
	Requests []pricingRequest             `json:"requests"`
}

type pricingChange struct {
	At     int64             `json:"at_unix_ms"`
	Action string            `json:"action"`
	ID     string            `json:"id"`
	Rule   store.PricingRule `json:"rule"`
}

type pricingRequest struct {
	Name         string           `json:"name"`
	ReservedAt   int64            `json:"reserved_at_unix_ms"`
	Model        string           `json:"model"`
	BackendModel string           `json:"backend_model"`
	Usage        money.TokenUsage `json:"usage"`
	ServiceTier  string           `json:"service_tier"`
	Images       int64            `json:"images"`
	Expected     struct {
		Status string  `json:"status"`
		Basis  string  `json:"basis"`
		RuleID *string `json:"rule_id"`
		Cost   *int64  `json:"cost_micro_usd"`
	} `json:"expected"`
}

func TestBackendPricingSharedCases(t *testing.T) {
	raw, err := os.ReadFile("testdata/backend_pricing_cases.json")
	if err != nil {
		t.Fatal(err)
	}
	var cases pricingCases
	if err := json.Unmarshal(raw, &cases); err != nil {
		t.Fatal(err)
	}
	for _, scenario := range cases.Scenarios {
		t.Run(scenario.Name, func(t *testing.T) { runPricingScenario(t, scenario) })
	}
}

func runPricingScenario(t *testing.T, sc pricingScenario) {
	ctx := context.Background()
	svc := openServiceWithConfig(t, func(cfg *config.Config) {
		cfg.Pricing.UnknownPolicy = config.UnknownPricingPolicy(sc.UnknownPolicy)
		if p := sc.DefaultPrice; p != nil {
			cfg.Pricing.Default = &config.PerMTokPricing{Input: int64(p.Input), Output: int64(p.Output)}
		}
		cfg.Settlement.HostUsageWait = 0
	})
	db := rawDB(t, svc)
	exec := func(query string, args ...any) {
		t.Helper()
		if _, err := db.ExecContext(ctx, query, args...); err != nil {
			t.Fatal(err)
		}
	}
	put := func(rule store.PricingRule, at int64) {
		t.Helper()
		tiers := []byte("[]")
		if len(rule.Tiers) > 0 {
			tiers, _ = json.Marshal(rule.Tiers)
		}
		enabled := 0
		if rule.Enabled {
			enabled = 1
		}
		p := rule.Price
		exec(`INSERT INTO pricing_rules(id, match_kind, pattern, priority, input_per_mtok_micro_usd, output_per_mtok_micro_usd,
			reasoning_per_mtok_micro_usd, cached_per_mtok_micro_usd, cache_read_per_mtok_micro_usd, cache_creation_per_mtok_micro_usd,
			accounting_mode, billing_mode, per_image_micro_usd, tiers_json, enabled, created_at_unix_ms, updated_at_unix_ms)
			VALUES (?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?)
			ON CONFLICT(id) DO UPDATE SET input_per_mtok_micro_usd=excluded.input_per_mtok_micro_usd,
			output_per_mtok_micro_usd=excluded.output_per_mtok_micro_usd, updated_at_unix_ms=excluded.updated_at_unix_ms`,
			rule.ID, rule.MatchKind, rule.Pattern, rule.Priority, p.Input, p.Output, p.Reasoning, p.Cached, p.CacheRead,
			p.CacheCreation, p.AccountingMode, p.BillingMode, p.PerImage, string(tiers), enabled, at, at)
	}

	exec(`DELETE FROM pricing_rules`)
	exec(`DELETE FROM pricing_rule_versions`)
	exec(`DELETE FROM pricing_lost_names`)
	exec(`DELETE FROM plugin_settings WHERE key = 'pricing_lost_names_filled'`)
	exec(`UPDATE schema_migrations SET applied_at_unix_ms=? WHERE version=37`, sc.InstallUnixMS)
	for _, rule := range sc.Rules {
		put(rule, sc.RulesSinceUnixMS)
	}

	f := newPricingFlow(t, svc, keyLimits{})
	for _, billed := range sc.LedgerBeforeInstall {
		call := f.mustReserve(billed.Model)
		f.settle(call, usageparse.Result{Found: true, Source: "openai", Usage: money.TokenUsage{Input: 1}})
		exec(`UPDATE usage_ledger SET cost_micro_usd=?, pricing_basis=NULL, pricing_rule_id=NULL WHERE reservation_id=?`, billed.Cost, call.id)
		svc.CancelAuthCapture(call.id)
	}
	if err := svc.Store().FillLostPricingNames(ctx, svc.PricingPolicy()); err != nil {
		t.Fatal(err)
	}

	// Live path: settle each request against the rulebook of its own time.
	requests := append([]pricingRequest(nil), sc.Requests...)
	sort.SliceStable(requests, func(i, j int) bool { return requests[i].ReservedAt < requests[j].ReservedAt })
	changes := sc.Changes
	apply := func(until int64) {
		for len(changes) > 0 && changes[0].At <= until {
			change := changes[0]
			changes = changes[1:]
			if change.Action == "delete" {
				exec(`DELETE FROM pricing_rules WHERE id=?`, change.ID)
				exec(`UPDATE pricing_rule_versions SET retired_at_unix_ms=? WHERE rowid=(SELECT MAX(rowid) FROM pricing_rule_versions WHERE id=?)`, change.At, change.ID)
			} else {
				put(change.Rule, change.At)
			}
		}
	}
	calls := map[string]pricingCall{}
	for _, request := range requests {
		apply(request.ReservedAt)
		f.images = max(request.Images, 1)
		call := f.mustReserve(request.Model)
		f.observe(call, "", request.BackendModel, money.TokenUsage{}, false)
		if request.ReservedAt >= sc.InstallUnixMS {
			usage := request.Usage
			result := usageparse.Result{Found: true, Source: "openai", Usage: usage, ServiceTier: request.ServiceTier}
			if request.Images > 0 {
				result = usageparse.Result{}
			}
			f.settle(call, result)
			entry := f.entry(call)
			f.check(entry, money.MicroUSD(*request.Expected.Cost), deref(request.Expected.RuleID), request.Expected.Basis)
		} else {
			f.settle(call, usageparse.Result{})
		}
		calls[request.Name] = call
	}
	apply(1 << 62)

	snapshot, err := svc.Store().EffectivePricingSnapshotFor(ctx, nil, sc.Resolve, svc.PricingPolicy())
	if err != nil {
		t.Fatal(err)
	}
	encoded, err := json.Marshal(snapshot.Resolved)
	if err != nil {
		t.Fatal(err)
	}
	var got, want []any
	_ = json.Unmarshal(encoded, &got)
	_ = json.Unmarshal(sc.Resolved, &want)
	if len(got) != len(want) {
		t.Fatalf("resolved %d pairs, want %d: %s", len(got), len(want), encoded)
	}
	for i := range want {
		if !reflect.DeepEqual(got[i], want[i]) {
			g, _ := json.Marshal(got[i])
			w, _ := json.Marshal(want[i])
			t.Errorf("resolved[%d]\n got %s\nwant %s", i, g, w)
		}
	}

	// Late path: with the whole history in place, a host correction reprices
	// each row at its reservation time.
	for _, request := range requests {
		call := calls[request.Name]
		exec(`UPDATE reservations SET created_at_unix_ms=? WHERE id=?`, request.ReservedAt, call.id)
		if request.ReservedAt < sc.InstallUnixMS {
			exec(`UPDATE usage_ledger SET pricing_basis=NULL, cost_micro_usd=cost_micro_usd WHERE reservation_id=?`, call.id)
		}
		before := f.entry(call)
		usage := request.Usage
		if request.Images > 0 {
			usage = money.TokenUsage{Input: 1}
		}
		if request.ServiceTier != "" {
			if err := svc.Store().UpdateUsageTier(ctx, before.ID, request.ServiceTier); err != nil {
				t.Fatal(err)
			}
		}
		if err := svc.ApplyHostUsage(ctx, before.ID, usage); err != nil {
			t.Fatal(err)
		}
		after := f.entry(call)
		t.Run(request.Name, func(t *testing.T) {
			f := *f
			f.t = t
			switch {
			case request.Expected.Status == "rule_lost":
				if after.CostMicroUSD != before.CostMicroUSD || after.PricingBasis != nil {
					t.Fatalf("lost row changed: %+v", after)
				}
			case request.ReservedAt < sc.InstallUnixMS:
				if after.CostMicroUSD != money.MicroUSD(*request.Expected.Cost) || after.PricingBasis != nil {
					t.Fatalf("pre-install cost=%d basis=%v, want %d and no basis", after.CostMicroUSD, after.PricingBasis, *request.Expected.Cost)
				}
			default:
				// The ledger cannot reference a rule that no longer exists.
				ruleID := deref(request.Expected.RuleID)
				if _, err := svc.Store().GetPricingRule(ctx, ruleID); err != nil {
					ruleID = ""
				}
				f.check(after, money.MicroUSD(*request.Expected.Cost), ruleID, request.Expected.Basis)
			}
		})
	}
}

func deref(value *string) string {
	if value == nil {
		return ""
	}
	return *value
}
