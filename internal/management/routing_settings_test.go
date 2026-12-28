package management

import (
	"context"
	"net/http"
	"strings"
	"testing"

	"github.com/yuluo688/credit-manager/internal/config"
	"github.com/yuluo688/credit-manager/internal/service"
)

func TestUpdateAuthRoutingSettingsPartialAndValidation(t *testing.T) {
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
	if resp, _ := updateAuthRoutingSettings(ctx, svc, []byte(`{"strategy":"round-robin","session_affinity":true,"session_affinity_ttl_seconds":1800}`)); resp.StatusCode != http.StatusOK {
		t.Fatalf("full update = %d %s", resp.StatusCode, resp.Body)
	}
	if resp, _ := updateAuthRoutingSettings(ctx, svc, []byte(`{"strategy":"least-busy"}`)); resp.StatusCode != http.StatusOK {
		t.Fatalf("partial update = %d %s", resp.StatusCode, resp.Body)
	}
	got, _ := svc.AuthRoutingSettings(ctx)
	if got.Strategy != "least-busy" || !got.SessionAffinity || got.SessionAffinityTTLSeconds != 1800 {
		t.Fatalf("partial update clobbered fields: %+v", got)
	}
	for _, body := range []string{`{"strategy":"weighted"}`, `{"session_affinity_ttl_seconds":5}`, `{"session_affinity_ttl_seconds":-1}`, `nope`} {
		if resp, _ := updateAuthRoutingSettings(ctx, svc, []byte(body)); resp.StatusCode != http.StatusBadRequest {
			t.Fatalf("%s => %d, want 400", body, resp.StatusCode)
		}
	}
	if after, _ := svc.AuthRoutingSettings(ctx); after.Strategy != "least-busy" || after.SessionAffinityTTLSeconds != 1800 {
		t.Fatalf("rejected update changed settings: %+v", after)
	}
}

type emptyQuotaSource struct{}

func (emptyQuotaSource) ListAuthQuotaFiles(context.Context) ([]service.AuthQuotaFile, error) {
	return []service.AuthQuotaFile{{ID: "a", AuthIndex: "idx-a", Provider: "codex"}}, nil
}
func (emptyQuotaSource) GetAuthQuotaJSON(context.Context, string) ([]byte, error) {
	return nil, nil
}
func (emptyQuotaSource) DoAuthQuotaHTTP(context.Context, string, service.AuthQuotaHTTPRequest) (service.AuthQuotaHTTPResponse, error) {
	return service.AuthQuotaHTTPResponse{}, nil
}

func TestAuthRoutingNativeDrainingRejectsCapsWith400AndRetryGuidance(t *testing.T) {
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
	svc.SetAuthQuotaSource(&emptyQuotaSource{})
	if resp, _ := updateAuthRoutingSettings(ctx, svc, []byte(`{"strategy":"cpa-native"}`)); resp.StatusCode != http.StatusOK {
		t.Fatalf("enable native = %d %s", resp.StatusCode, resp.Body)
	}
	svc.TrackBoundAuthCapture("res-drain", "cmk:owner", "trace-drain", "model")
	if _, err := svc.ReservationRoutingSettings(ctx, "res-drain"); err != nil {
		t.Fatal(err)
	}
	if resp, _ := updateAuthRoutingSettings(ctx, svc, []byte(`{"strategy":"round-robin"}`)); resp.StatusCode != http.StatusOK {
		t.Fatalf("switch back = %d %s", resp.StatusCode, resp.Body)
	}
	single := []byte(`{"provider":"codex","auth_id":"a","max_concurrent_requests":2}`)
	batch := []byte(`{"max_concurrent_requests":2,"items":[{"provider":"codex","auth_id":"a"}]}`)
	resp, _ := updateAuthQuotaConcurrency(ctx, svc, single)
	if resp.StatusCode != http.StatusBadRequest || !strings.Contains(string(resp.Body), "retry after they finish") {
		t.Fatalf("single cap while draining = %d %s, want 400 with retry guidance", resp.StatusCode, resp.Body)
	}
	resp, _ = updateAuthQuotaConcurrencyBatch(ctx, svc, batch)
	if resp.StatusCode != http.StatusBadRequest || !strings.Contains(string(resp.Body), "retry after they finish") {
		t.Fatalf("batch cap while draining = %d %s, want 400 with retry guidance", resp.StatusCode, resp.Body)
	}
	if resp, _ := updateAuthQuotaConcurrency(ctx, svc, []byte(`{"provider":"codex","auth_id":"a","max_concurrent_requests":0}`)); resp.StatusCode != http.StatusOK {
		t.Fatalf("clear while draining = %d %s", resp.StatusCode, resp.Body)
	}
	svc.FinishAuthCapture("res-drain")
	if resp, _ := updateAuthQuotaConcurrency(ctx, svc, single); resp.StatusCode != http.StatusOK {
		t.Fatalf("cap after finish = %d %s", resp.StatusCode, resp.Body)
	}
}

func TestAuthRoutingNativeCapConflictIs400BothDirections(t *testing.T) {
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
	svc.SetAuthQuotaSource(&emptyQuotaSource{})
	// Positive single cap while in CM mode succeeds.
	single := []byte(`{"provider":"codex","auth_id":"a","max_concurrent_requests":2}`)
	if resp, _ := updateAuthQuotaConcurrency(ctx, svc, single); resp.StatusCode != http.StatusOK {
		t.Fatalf("single cap = %d %s", resp.StatusCode, resp.Body)
	}
	// Enabling native with a positive cap is rejected with 400.
	if resp, _ := updateAuthRoutingSettings(ctx, svc, []byte(`{"strategy":"cpa-native"}`)); resp.StatusCode != http.StatusBadRequest {
		t.Fatalf("native with cap = %d %s", resp.StatusCode, resp.Body)
	}
	if got, _ := svc.AuthRoutingSettings(ctx); got.Strategy == "cpa-native" {
		t.Fatalf("rejected native write persisted: %+v", got)
	}
	// Clearing the cap permits native while keeping the saved affinity/TTL.
	if resp, _ := updateAuthQuotaConcurrency(ctx, svc, []byte(`{"provider":"codex","auth_id":"a","max_concurrent_requests":0}`)); resp.StatusCode != http.StatusOK {
		t.Fatalf("clear cap before native = %d %s", resp.StatusCode, resp.Body)
	}
	if resp, _ := updateAuthRoutingSettings(ctx, svc, []byte(`{"strategy":"cpa-native","session_affinity":true,"session_affinity_ttl_seconds":1800}`)); resp.StatusCode != http.StatusOK {
		t.Fatalf("native after clear = %d %s", resp.StatusCode, resp.Body)
	}
	// Positive single and batch cap writes are rejected with 400 in native mode.
	if resp, _ := updateAuthQuotaConcurrency(ctx, svc, single); resp.StatusCode != http.StatusBadRequest {
		t.Fatalf("single positive cap in native = %d %s", resp.StatusCode, resp.Body)
	}
	batch := []byte(`{"max_concurrent_requests":2,"items":[{"provider":"codex","auth_id":"a"}]}`)
	if resp, _ := updateAuthQuotaConcurrencyBatch(ctx, svc, batch); resp.StatusCode != http.StatusBadRequest {
		t.Fatalf("batch positive cap in native = %d %s", resp.StatusCode, resp.Body)
	}
	// Zero clears remain permitted in native mode.
	if resp, _ := updateAuthQuotaConcurrency(ctx, svc, []byte(`{"provider":"codex","auth_id":"a","max_concurrent_requests":0}`)); resp.StatusCode != http.StatusOK {
		t.Fatalf("clear cap in native = %d %s", resp.StatusCode, resp.Body)
	}
	if resp, _ := updateAuthQuotaConcurrencyBatch(ctx, svc, []byte(`{"max_concurrent_requests":0,"items":[{"provider":"codex","auth_id":"a"}]}`)); resp.StatusCode != http.StatusOK {
		t.Fatalf("batch clear in native = %d %s", resp.StatusCode, resp.Body)
	}
	// Switching back to CM restores positive caps.
	if resp, _ := updateAuthRoutingSettings(ctx, svc, []byte(`{"strategy":"round-robin"}`)); resp.StatusCode != http.StatusOK {
		t.Fatalf("back to CM = %d %s", resp.StatusCode, resp.Body)
	}
	if resp, _ := updateAuthQuotaConcurrency(ctx, svc, single); resp.StatusCode != http.StatusOK {
		t.Fatalf("single cap back in CM = %d %s", resp.StatusCode, resp.Body)
	}
}
