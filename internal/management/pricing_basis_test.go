package management

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"testing"

	"github.com/yuluo688/credit-manager/internal/config"
	"github.com/yuluo688/credit-manager/internal/money"
	"github.com/yuluo688/credit-manager/internal/service"
	"github.com/yuluo688/credit-manager/internal/store"
	"github.com/yuluo688/credit-manager/internal/usageparse"
)

func TestOverviewReportsPricingBasisAndOwnRuleFlag(t *testing.T) {
	ctx := context.Background()
	t.Setenv("CREDIT_MANAGER_TEST_PEPPERS", "active:0123456789abcdef0123456789abcdef")
	cfg := config.Default()
	cfg.DataDir = t.TempDir()
	cfg.Keys.PepperEnv = "CREDIT_MANAGER_TEST_PEPPERS"
	cfg.Keys.ActivePepperID = "active"
	svc, err := service.Open(ctx, cfg)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = svc.Close() })
	key, _, err := svc.MintKey(ctx, service.BootstrapCallerID, "basis", 1_000_000_000_000, nil)
	if err != nil {
		t.Fatal(err)
	}
	settle := func(model string) {
		t.Helper()
		body := []byte(fmt.Sprintf(`{"model":%q,"messages":[{"role":"user","content":"hi"}]}`, model))
		plan, err := svc.BuildReservePlan(ctx, model, body)
		if err != nil {
			t.Fatal(err)
		}
		reservation, err := svc.Reserve(ctx, key, plan, "idem-"+model)
		if err != nil {
			t.Fatal(err)
		}
		parsed := usageparse.Result{Found: true, Source: "openai", Usage: money.TokenUsage{Input: 1, Output: 1}}
		if err := svc.SettleFromUsage(ctx, reservation, plan, parsed, "openai", store.UsageMetrics{}); err != nil {
			t.Fatal(err)
		}
	}
	overview := func() (bool, map[string]string) {
		t.Helper()
		resp, err := getOverview(ctx, svc, map[string][]string{})
		if err != nil {
			t.Fatal(err)
		}
		if resp.StatusCode != http.StatusOK {
			t.Fatalf("overview = %d %s", resp.StatusCode, resp.Body)
		}
		var body struct {
			HasOwnPriceRule bool             `json:"has_own_price_rule"`
			RecentUsage     []map[string]any `json:"recent_usage"`
		}
		if err := json.Unmarshal(resp.Body, &body); err != nil {
			t.Fatal(err)
		}
		bases := make(map[string]string)
		for _, row := range body.RecentUsage {
			bases[row["model"].(string)], _ = row["pricing_basis"].(string)
		}
		return body.HasOwnPriceRule, bases
	}

	settle("alias")
	hasOwn, bases := overview()
	if hasOwn {
		t.Fatal("has_own_price_rule is set with only the built-in catch-all")
	}
	if bases["alias"] != store.BasisNone {
		t.Fatalf("catch-all row basis = %q, want %q", bases["alias"], store.BasisNone)
	}

	if err := svc.Store().PutPricingRule(ctx, store.PricingRule{ID: "named", MatchKind: store.MatchExact, Pattern: "named",
		Priority: 10, Enabled: true, Price: money.PricePerMTok{Input: 4, Output: 20}}); err != nil {
		t.Fatal(err)
	}
	settle("named")
	hasOwn, bases = overview()
	if !hasOwn {
		t.Fatal("has_own_price_rule is not set with an own rule")
	}
	if bases["named"] != store.BasisRequested {
		t.Fatalf("own-rule row basis = %q, want %q", bases["named"], store.BasisRequested)
	}
}
