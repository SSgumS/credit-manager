package management

import (
	"context"
	"encoding/json"
	"net/http"
	"testing"

	"github.com/yuluo688/credit-manager/internal/config"
	"github.com/yuluo688/credit-manager/internal/service"
	"github.com/yuluo688/credit-manager/internal/store"
)

func TestOverviewUsedModelsAndAuthsKeepResponseShape(t *testing.T) {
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
	st := svc.Store()
	if _, err := st.CreateCaller(ctx, store.CallerSpec{ID: "caller", QuotaMicroUSD: 0, Enabled: true}); err != nil {
		t.Fatal(err)
	}
	key, err := st.CreatePluginKey(ctx, store.PluginKeySpec{
		CallerID: "caller", Kid: "overview-key", KeyHash: []byte("overview-key-hash"), PepperID: "active",
		Fingerprint: "fingerprint", Principal: "credit-manager:overview-key", CallerScope: "credit-manager:overview-key",
		Enabled: true, QuotaMicroUSD: 10_000,
	})
	if err != nil {
		t.Fatal(err)
	}
	entry, err := st.InsertRejectedAttempt(ctx, store.RejectedAttempt{
		CallerID: "caller", PluginKeyID: key.ID, Model: "gpt-overview", Result: "failed", Source: "test", Summary: "overview",
	})
	if err != nil {
		t.Fatal(err)
	}
	if err := st.UpdateUsageAuth(ctx, entry.ID, store.AuthIdentity{AuthID: "codex.json", Name: "codex.json", Provider: "codex", Label: "Codex"}); err != nil {
		t.Fatal(err)
	}

	resp, err := getOverview(ctx, svc, map[string][]string{})
	if err != nil {
		t.Fatal(err)
	}
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("overview = %d %s", resp.StatusCode, resp.Body)
	}
	var body struct {
		UsedModels []map[string]any `json:"used_models"`
		UsedAuths  []map[string]any `json:"used_auths"`
	}
	if err := json.Unmarshal(resp.Body, &body); err != nil {
		t.Fatal(err)
	}
	if len(body.UsedModels) != 1 || body.UsedModels[0]["model"] != "gpt-overview" {
		t.Fatalf("used_models = %#v", body.UsedModels)
	}
	for _, field := range []string{"request_count", "cost_micro_usd", "input_tokens", "output_tokens", "total_tokens", "cache_read_tokens", "cache_related_tokens", "tps_sum", "tps_count"} {
		if _, ok := body.UsedModels[0][field]; !ok {
			t.Fatalf("used_models entry missing %s: %#v", field, body.UsedModels[0])
		}
	}
	if len(body.UsedAuths) != 1 {
		t.Fatalf("used_auths = %#v", body.UsedAuths)
	}
	for _, field := range []string{"auth_id", "auth_index", "auth_account", "auth_provider", "auth_name", "auth_label", "auth_email"} {
		if _, ok := body.UsedAuths[0][field]; !ok {
			t.Fatalf("used_auths entry missing %s: %#v", field, body.UsedAuths[0])
		}
	}
	if body.UsedAuths[0]["auth_account"] != "codex.json" || body.UsedAuths[0]["auth_label"] != "Codex" {
		t.Fatalf("used_auths entry = %#v", body.UsedAuths[0])
	}
}
