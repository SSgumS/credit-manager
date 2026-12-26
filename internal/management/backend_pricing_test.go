package management

import (
	"context"
	"encoding/json"
	"testing"

	"github.com/yuluo688/credit-manager/internal/money"
	"github.com/yuluo688/credit-manager/internal/service"
	"github.com/yuluo688/credit-manager/internal/store"
)

func billBackend(t *testing.T, ctx context.Context, svc *service.Service, keyID, callerID, model, backend string, tokens int64) {
	t.Helper()
	reservation, err := svc.Store().Reserve(ctx, store.ReserveRequest{
		CallerID: callerID, PluginKeyID: keyID, IdempotencyKey: model + "/" + backend + "/" + store.NewID(),
		Model: model, RequestTokenEstimate: 1,
	})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := svc.Store().Settle(ctx, store.Settlement{
		ReservationID: reservation.ID, Model: model, UpstreamResponseModel: backend,
		Usage: money.TokenUsage{Input: tokens}, PricingBasis: store.BasisNone,
	}); err != nil {
		t.Fatal(err)
	}
}

func TestUnpricedBackendsAndUsageBasis(t *testing.T) {
	svc, ctx := openEffectivePricingService(t)
	key, _, err := svc.MintKey(ctx, service.BootstrapCallerID, "unpriced", 1_000_000, nil)
	if err != nil {
		t.Fatal(err)
	}
	bill := func(model, backend string, tokens int64) {
		billBackend(t, ctx, svc, key.ID, key.CallerID, model, backend, tokens)
	}
	list := func() string {
		t.Helper()
		resp, err := listUnpricedBackends(ctx, svc)
		if err != nil || resp.StatusCode != 200 {
			t.Fatalf("status=%d err=%v", resp.StatusCode, err)
		}
		return string(resp.Body)
	}
	bill("alias", "unknown", 1)
	bill("alias", "unknown", 1)
	bill("named", "unknown", 1)
	bill("alias", "real", 1)
	bill("alias", "empty-handed", 0)

	// With only the free catch-all nothing has a price, so nothing is listed.
	if got := list(); got != `{"items":[]}` {
		t.Fatalf("catch-all only: %s", got)
	}
	for _, id := range []string{"named", "real"} {
		if err := svc.Store().PutPricingRule(ctx, store.PricingRule{
			ID: id, MatchKind: store.MatchExact, Pattern: id, Priority: 1, Enabled: true, Price: money.PricePerMTok{Input: 1},
		}); err != nil {
			t.Fatal(err)
		}
	}
	const want = `{"items":[{"model":"alias","backend_model":"unknown","requests":2,"charged":"free"},` +
		`{"model":"named","backend_model":"unknown","requests":1,"charged":"alias_rule"}]}`
	if got := list(); got != want {
		t.Fatalf("list = %s", got)
	}

	resp, err := getOverview(ctx, svc, map[string][]string{})
	if err != nil {
		t.Fatal(err)
	}
	var overview struct {
		HasOwnPriceRule bool             `json:"has_own_price_rule"`
		RecentUsage     []map[string]any `json:"recent_usage"`
	}
	if err := json.Unmarshal(resp.Body, &overview); err != nil {
		t.Fatal(err)
	}
	if !overview.HasOwnPriceRule || len(overview.RecentUsage) == 0 || overview.RecentUsage[0]["pricing_basis"] != "none" {
		t.Fatalf("overview = %+v", overview)
	}
}
