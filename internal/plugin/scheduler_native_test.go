package plugin

import (
	"context"
	"encoding/json"
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/yuluo688/credit-manager/internal/money"
	"github.com/yuluo688/credit-manager/internal/service"
	"github.com/yuluo688/credit-manager/internal/store"

	"github.com/router-for-me/CLIProxyAPI/v8/sdk/pluginapi"
)

func decodeRawPickResult(t *testing.T, raw []byte) map[string]any {
	t.Helper()
	var env envelope
	if err := json.Unmarshal(raw, &env); err != nil {
		t.Fatalf("decode envelope: %v", err)
	}
	if !env.OK {
		t.Fatalf("pick error envelope: %+v", env.Error)
	}
	var out map[string]any
	if err := json.Unmarshal(env.Result, &out); err != nil {
		t.Fatalf("decode result: %v", err)
	}
	return out
}

func enableNativeRouting(t *testing.T, svc *service.Service) {
	t.Helper()
	if _, err := svc.UpdateAuthRoutingSettings(context.Background(), store.AuthRoutingSettings{Strategy: store.AuthRoutingNative}); err != nil {
		t.Fatalf("enable native routing: %v", err)
	}
}

func TestPickAuthNativeDeclinesWithBusyExclusions(t *testing.T) {
	configureSchedulerTestService(t, "")
	svc := service.Current()
	enableNativeRouting(t, svc)
	if err := svc.AcquireAuthWarmup(context.Background(), "run-1", store.AuthIdentity{AuthID: "warm", Provider: "codex"}); err != nil {
		t.Fatal(err)
	}
	defer svc.ReleaseAuthWarmup("run-1")
	raw, err := pickAuth(schedulerPickRequestBody("model", "res-native", nil,
		pluginapi.SchedulerAuthCandidate{ID: "warm", Provider: "codex", Status: "active"},
		pluginapi.SchedulerAuthCandidate{ID: "a", Provider: "codex", Status: "active"},
		pluginapi.SchedulerAuthCandidate{ID: "b", Provider: "codex", Status: "active"}))
	if err != nil {
		t.Fatal(err)
	}
	resp := decodeRawPickResult(t, raw)
	if handled, _ := resp["Handled"].(bool); handled {
		t.Fatalf("native pick must decline handling: %v", resp)
	}
	if _, ok := resp["AuthID"]; ok {
		t.Fatalf("native pick must not select an auth: %v", resp)
	}
	excluded := resp["ExcludeCandidates"].([]any)
	if len(excluded) != 1 || excluded[0] != "warm" {
		t.Fatalf("ExcludeCandidates = %v, want [warm]", excluded)
	}
}

func TestPickAuthNativeReportsProviderExclusionsInsteadOfFiltering(t *testing.T) {
	configureSchedulerTestService(t, "scheduler:\n  allow_provider_exclusions: true\n")
	svc := service.Current()
	enableNativeRouting(t, svc)
	raw, err := pickAuth(schedulerPickRequestBody("model", "res-kimi", exclusionHeader(),
		kimiCandidate("kimi-1"), claudeCandidate("claude-1")))
	if err != nil {
		t.Fatal(err)
	}
	resp := decodeRawPickResult(t, raw)
	if handled, _ := resp["Handled"].(bool); handled {
		t.Fatalf("native pick must decline handling: %v", resp)
	}
	excluded := resp["ExcludeCandidates"].([]any)
	if len(excluded) != 1 || excluded[0] != "kimi-1" {
		t.Fatalf("ExcludeCandidates = %v, want [kimi-1]", excluded)
	}
	if _, ok := resp["AuthID"]; ok {
		t.Fatalf("native pick must not select an auth: %v", resp)
	}
}

func TestPickAuthNativeAllExcludedFirstPickRetainsCandidateSecondRejects(t *testing.T) {
	configureSchedulerTestService(t, "scheduler:\n  allow_provider_exclusions: true\n")
	svc := service.Current()
	enableNativeRouting(t, svc)
	svc.TrackBoundAuthCapture("res-all", "cmk:owner", "trace-all", "model")
	raw, err := pickAuth(schedulerPickRequestBody("model", "res-all", exclusionHeader(), kimiCandidate("kimi-1")))
	if err != nil {
		t.Fatal(err)
	}
	resp := decodeRawPickResult(t, raw)
	if reject, _ := resp["Reject"].(bool); reject {
		t.Fatalf("first native pick must not reject: %v", resp)
	}
	if handled, _ := resp["Handled"].(bool); handled {
		t.Fatalf("first native pick must decline: %v", resp)
	}
	if _, hasExclude := resp["ExcludeCandidates"]; hasExclude {
		t.Fatalf("first all-excluded pick must omit exclusions so after-auth returns 413: %v", resp)
	}
	// Retry with the same reservation: exclusion still removes everything.
	raw, err = pickAuth(schedulerPickRequestBody("model", "res-all", exclusionHeader(), kimiCandidate("kimi-1")))
	if err != nil {
		t.Fatal(err)
	}
	resp = decodeRawPickResult(t, raw)
	if reject, _ := resp["Reject"].(bool); !reject || resp["RejectCode"] != "provider_excluded" {
		t.Fatalf("retry must reject with provider_excluded: %v", resp)
	}
}

func TestPickAuthNativeDoesNotBindSelectionID(t *testing.T) {
	configureSchedulerTestService(t, "")
	svc := service.Current()
	enableNativeRouting(t, svc)
	svc.TrackBoundAuthCapture("res-sel", "cmk:owner", "trace-1", "model")
	body, err := json.Marshal(pluginapi.SchedulerPickRequest{
		Model: "model",
		Options: pluginapi.SchedulerOptions{
			Headers:  http.Header{reservationHeader: []string{"res-sel"}},
			Metadata: map[string]any{pluginapi.SelectionIDMetadataKey: "sel-discarded"},
		},
		Candidates: []pluginapi.SchedulerAuthCandidate{{ID: "a", Provider: "codex", Status: "active"}},
	})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := pickAuth(body); err != nil {
		t.Fatal(err)
	}
	// A usage record carrying the discarded selection must fall through to the
	// trace path, which a bound selection would have blocked.
	if _, ok := svc.ObserveHostUsage(service.HostUsageObservation{
		Principal: "cmk:owner", SelectionID: "sel-discarded", TraceID: "trace-1", RequestID: "u-1",
		Auth: store.AuthIdentity{AuthID: "auth-1", Provider: "codex"}, Usage: money.TokenUsage{Input: 5}, ExecutorType: "CodexExecutor",
	}); !ok {
		t.Fatal("native selection must not bind the host selection id")
	}
}

func TestPickAuthNativeWarmupStillPinned(t *testing.T) {
	configureSchedulerTestService(t, "")
	svc := service.Current()
	enableNativeRouting(t, svc)
	oldHost := HostCall
	defer func() { HostCall = oldHost }()
	HostCall = func(method string, payload []byte) ([]byte, int, error) {
		encoded, err := okEnvelope(pluginapi.HostModelExecutionResponse{StatusCode: http.StatusOK, Body: []byte(`{}`)})
		return encoded, 0, err
	}
	// A registered warmup lease is still selected directly in native mode.
	registerWarmupLease(&warmupLease{RunID: "run", Nonce: "n1", Auth: store.AuthIdentity{AuthID: "warm-1", Provider: "codex"}, Model: "m", ExpiresAt: time.Now().Add(time.Minute)})
	defer finishWarmupLease("n1", time.Now(), money.TokenUsage{})
	raw := schedulerPickRequestBody("m", "", map[string][]string{authWarmupHeader: {"n1"}}, pluginapi.SchedulerAuthCandidate{ID: "warm-1", Provider: "codex", Status: "active"})
	out, err := pickAuth(raw)
	if err != nil {
		t.Fatal(err)
	}
	resp := decodeRawPickResult(t, out)
	if resp["AuthID"] != "warm-1" || resp["Handled"] != true {
		t.Fatalf("warmup pick = %v", resp)
	}
}

func TestPickAuthNativeRetriesStayNativeAfterSettingsChange(t *testing.T) {
	configureSchedulerTestService(t, "")
	svc := service.Current()
	ctx := context.Background()
	enableNativeRouting(t, svc)
	svc.TrackBoundAuthCapture("res-mode", "cmk:owner", "trace-mode", "model")
	first, err := pickAuth(schedulerPickRequestBody("model", "res-mode", nil,
		pluginapi.SchedulerAuthCandidate{ID: "a", Provider: "codex", Status: "active"},
		pluginapi.SchedulerAuthCandidate{ID: "b", Provider: "codex", Status: "active"}))
	if err != nil {
		t.Fatal(err)
	}
	if resp := decodeRawPickResult(t, first); resp["AuthID"] != nil {
		t.Fatalf("first pick should be native and unhandled: %v", resp)
	}
	if _, err := svc.UpdateAuthRoutingSettings(ctx, store.AuthRoutingSettings{Strategy: store.AuthRoutingRoundRobin, SessionAffinity: true}); err != nil {
		t.Fatal(err)
	}
	second, err := pickAuth(schedulerPickRequestBody("model", "res-mode", nil,
		pluginapi.SchedulerAuthCandidate{ID: "a", Provider: "codex", Status: "active"},
		pluginapi.SchedulerAuthCandidate{ID: "b", Provider: "codex", Status: "active"}))
	if err != nil {
		t.Fatal(err)
	}
	resp := decodeRawPickResult(t, second)
	if handled, _ := resp["Handled"].(bool); handled {
		t.Fatalf("retry downgraded into CM selection: %v", resp)
	}
	if _, ok := resp["AuthID"]; ok {
		t.Fatalf("retry must remain native and unhandled: %v", resp)
	}
}

func TestPickAuthFailsClosedWhenSettingsUnavailable(t *testing.T) {
	configureSchedulerTestService(t, "")
	svc := service.Current()
	if err := svc.Store().DB().Close(); err != nil {
		t.Fatal(err)
	}
	raw, err := pickAuth(schedulerPickRequestBody("model", "res-broken", nil, claudeCandidate("claude-1")))
	if err != nil {
		t.Fatal(err)
	}
	var env envelope
	if err := json.Unmarshal(raw, &env); err != nil {
		t.Fatal(err)
	}
	if env.OK || env.Error == nil || !strings.Contains(env.Error.Code, "routing_settings") {
		t.Fatalf("settings failure must fail closed: %s", raw)
	}
}

func TestPickAuthNativeAllProviderExcludedWarmingIsBusyReject(t *testing.T) {
	configureSchedulerTestService(t, "scheduler:\n  allow_provider_exclusions: true\n")
	svc := service.Current()
	enableNativeRouting(t, svc)
	if err := svc.AcquireAuthWarmup(context.Background(), "run-all", store.AuthIdentity{AuthID: "kimi-warm", Provider: "kimi"}); err != nil {
		t.Fatal(err)
	}
	defer svc.ReleaseAuthWarmup("run-all")
	raw, err := pickAuth(schedulerPickRequestBody("model", "res-all-warm", exclusionHeader(),
		pluginapi.SchedulerAuthCandidate{ID: "kimi-warm", Provider: "kimi", Status: "active"}))
	if err != nil {
		t.Fatal(err)
	}
	resp := decodeRawPickResult(t, raw)
	if reject, _ := resp["Reject"].(bool); !reject || resp["RejectCode"] != "concurrency_limit_reached" {
		t.Fatalf("provider-excluded warming candidate must reject as busy: %v", resp)
	}
}

func TestPickAuthNativeMixedProviderExcludedAndWarmingRejects(t *testing.T) {
	configureSchedulerTestService(t, "scheduler:\n  allow_provider_exclusions: true\n")
	svc := service.Current()
	enableNativeRouting(t, svc)
	if err := svc.AcquireAuthWarmup(context.Background(), "run-mix", store.AuthIdentity{AuthID: "claude-warm", Provider: "claude"}); err != nil {
		t.Fatal(err)
	}
	defer svc.ReleaseAuthWarmup("run-mix")
	svc.TrackBoundAuthCapture("res-mix", "cmk:owner", "trace-mix", "model")
	raw, err := pickAuth(schedulerPickRequestBody("model", "res-mix", exclusionHeader(), kimiCandidate("kimi-1"), claudeCandidate("claude-warm")))
	if err != nil {
		t.Fatal(err)
	}
	resp := decodeRawPickResult(t, raw)
	if reject, _ := resp["Reject"].(bool); !reject || resp["RejectCode"] != "concurrency_limit_reached" {
		t.Fatalf("all remaining busy must reject: %v", resp)
	}
}
