package plugin

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"strings"
	"sync"
	"testing"

	"github.com/yuluo688/credit-manager/internal/keys"
	"github.com/yuluo688/credit-manager/internal/service"
	"github.com/yuluo688/credit-manager/internal/store"

	"github.com/router-for-me/CLIProxyAPI/v8/sdk/pluginabi"
	"github.com/router-for-me/CLIProxyAPI/v8/sdk/pluginapi"
)

func enableNativeForFixture(t *testing.T, svc *service.Service) {
	t.Helper()
	if _, err := svc.UpdateAuthRoutingSettings(context.Background(), store.AuthRoutingSettings{Strategy: store.AuthRoutingNative}); err != nil {
		t.Fatalf("enable native: %v", err)
	}
}

func TestExecuteForwardsTrustedCallerScopeToNestedHostCall(t *testing.T) {
	f := newCorrelationFixture(t)
	_, material := f.mintKey("owner")
	oldHost := HostCall
	defer func() { HostCall = oldHost }()
	var seen string
	var nestedRaw []byte
	HostCall = func(method string, raw []byte) ([]byte, int, error) {
		if method != pluginabi.MethodHostModelExecute {
			return nil, 0, fmt.Errorf("unexpected method %s", method)
		}
		nestedRaw = raw
		var req hostModelExecutionRequest
		if err := json.Unmarshal(raw, &req); err != nil {
			return nil, 0, err
		}
		seen = req.CallerScope
		encoded, err := okEnvelope(pluginapi.HostModelExecutionResponse{StatusCode: http.StatusOK, Body: []byte(`{}`)})
		return encoded, 0, err
	}
	raw, err := json.Marshal(rpcExecutorRequest{ExecutorRequest: pluginapi.ExecutorRequest{
		Model: "m", SourceFormat: "openai", Format: "openai",
		Headers:  http.Header{"Authorization": []string{"Bearer " + material.Plaintext}},
		Metadata: map[string]any{service.CallerScopeMetadataKey: "scope-nested"},
		Payload:  []byte(`{"model":"m","messages":[{"role":"user","content":"hi"}]}`),
	}})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := execute(raw); err != nil {
		t.Fatal(err)
	}
	if seen != "scope-nested" {
		t.Fatalf("caller_scope = %q, want scope-nested; wire=%s", seen, nestedRaw)
	}
}

func TestExecuteStreamForwardsTrustedCallerScope(t *testing.T) {
	ctx := context.Background()
	svc := newLifecycleTestService(t)
	key, material, err := svc.MintKey(ctx, service.BootstrapCallerID, "scope-stream", 1_000_000, nil)
	if err != nil {
		t.Fatal(err)
	}
	oldHost := HostCall
	defer func() { HostCall = oldHost }()
	var seenScope string
	reads := 0
	HostCall = func(method string, raw []byte) ([]byte, int, error) {
		var result any = map[string]any{}
		switch method {
		case pluginabi.MethodHostModelExecuteStream:
			var req pluginapi.HostModelExecutionRequest
			if err := json.Unmarshal(raw, &req); err != nil {
				return nil, 0, err
			}
			seenScope = req.CallerScope
			result = pluginapi.HostModelStreamResponse{StreamID: "up", StatusCode: http.StatusOK}
		case pluginabi.MethodHostModelStreamRead:
			reads++
			if reads == 1 {
				result = pluginapi.HostModelStreamReadResponse{Payload: []byte("data: {\"usage\":{\"prompt_tokens\":1,\"completion_tokens\":1}}\n\n")}
			} else {
				result = pluginapi.HostModelStreamReadResponse{Done: true}
			}
		case pluginabi.MethodHostStreamEmit, pluginabi.MethodHostModelStreamClose:
		default:
			return nil, 0, fmt.Errorf("unexpected method %s", method)
		}
		encoded, err := okEnvelope(result)
		return encoded, 0, err
	}
	body := []byte(`{"model":"m","stream":true,"messages":[{"role":"user","content":"hi"}]}`)
	err = runStream(ctx, svc, rpcExecutorRequest{ExecutorRequest: pluginapi.ExecutorRequest{
		Model: "m", SourceFormat: "openai", Format: "openai", Stream: true,
		Headers:  http.Header{"Authorization": []string{"Bearer " + material.Plaintext}},
		Metadata: map[string]any{service.CallerScopeMetadataKey: "scope-stream"},
		Payload:  body,
	}}, "downstream", "")
	if err != nil {
		t.Fatal(err)
	}
	if seenScope != "scope-stream" {
		t.Fatalf("stream caller_scope = %q", seenScope)
	}
	entries, err := svc.Store().ListUsage(ctx, store.UsageFilter{PluginKeyID: key.ID, Limit: 1})
	if err != nil || len(entries) != 1 {
		t.Fatalf("entries = %d err=%v", len(entries), err)
	}
}

// nativeHostSimulator mimics stock CPA's native fallback: the plugin declines
// ordinary picks, the host's weighted selector chooses, and usage records carry
// no selection id because CPA clears it when the plugin is unhandled.
type nativeHostSimulator struct {
	mu   sync.Mutex
	seq  []string
	used map[string][]string
}

func (s *nativeHostSimulator) pick() string {
	s.mu.Lock()
	defer s.mu.Unlock()
	chosen := s.seq[0]
	s.seq = append(s.seq[1:], s.seq[0])
	return chosen
}

func runNativeExecute(t *testing.T, f *correlationFixture, material keys.Material, traceID string, sim *nativeHostSimulator) correlationCall {
	t.Helper()
	call := correlationCall{traceID: traceID, model: "native-model"}
	oldHost := HostCall
	defer func() { HostCall = oldHost }()
	HostCall = func(method string, raw []byte) ([]byte, int, error) {
		if method != pluginabi.MethodHostModelExecute {
			return nil, 0, fmt.Errorf("unexpected host method %s", method)
		}
		var req hostModelExecutionRequest
		if err := json.Unmarshal(raw, &req); err != nil {
			return nil, 0, err
		}
		call.reservationID = req.Headers.Get(reservationHeader)
		// Nested scheduler pick: plugin returns Handled:false, host picks.
		chosen := sim.pick()
		pickReq := pluginapi.SchedulerPickRequest{
			Model: "native-model",
			Options: pluginapi.SchedulerOptions{
				Headers:  http.Header{reservationHeader: []string{call.reservationID}},
				Metadata: map[string]any{pluginapi.SelectionIDMetadataKey: "sel-discarded-" + traceID},
			},
			Candidates: []pluginapi.SchedulerAuthCandidate{
				{ID: "auth-1", Provider: "openai", Status: "active"},
				{ID: "auth-2", Provider: "openai", Status: "active"},
			},
		}
		rawPick, err := json.Marshal(pickReq)
		if err != nil {
			return nil, 0, err
		}
		pickOut, err := pickAuth(rawPick)
		if err != nil {
			return nil, 0, err
		}
		var env envelope
		if err := json.Unmarshal(pickOut, &env); err != nil || !env.OK {
			return nil, 0, fmt.Errorf("pick envelope %s", pickOut)
		}
		var pickResp map[string]any
		if err := json.Unmarshal(env.Result, &pickResp); err != nil {
			return nil, 0, err
		}
		if handled, _ := pickResp["Handled"].(bool); handled {
			return nil, 0, fmt.Errorf("native plugin handled pick: %s", pickOut)
		}
		// Stock host clears selection id on unhandled fallthrough; usage records
		// then carry no selection ID.
		sim.mu.Lock()
		sim.used[chosen] = append(sim.used[chosen], call.reservationID)
		sim.mu.Unlock()
		encoded, err := okEnvelope(pluginapi.HostModelExecutionResponse{StatusCode: http.StatusOK, Body: []byte(`{"id":"native"}`)})
		return encoded, 0, err
	}
	body := []byte(`{"model":"native-model","max_tokens":1,"messages":[{"role":"user","content":"hi"}]}`)
	raw, err := json.Marshal(rpcExecutorRequest{ExecutorRequest: pluginapi.ExecutorRequest{
		Model: "native-model", SourceFormat: "openai", Format: "openai",
		Metadata: map[string]any{"trace_id": traceID},
		Headers:  http.Header{"Authorization": []string{"Bearer " + material.Plaintext}}, Payload: body,
	}})
	if err != nil {
		t.Fatal(err)
	}
	resp, err := execute(raw)
	if err != nil {
		t.Fatal(err)
	}
	var env envelope
	if err := json.Unmarshal(resp, &env); err != nil || !env.OK {
		t.Fatalf("execute envelope = %s err=%v", resp, err)
	}
	if call.reservationID == "" {
		t.Fatal("nested call missing reservation header")
	}
	return call
}

func TestNativeUsageCorrelatesByUniqueTraceForSequentialSameModelRequests(t *testing.T) {
	f := newCorrelationFixture(t)
	enableNativeForFixture(t, f.svc)
	key, material := f.mintKey("owner")
	sim := &nativeHostSimulator{seq: []string{"auth-1", "auth-2"}, used: map[string][]string{}}

	first := runNativeExecute(t, f, material, "trace-1", sim)
	second := runNativeExecute(t, f, material, "trace-2", sim)

	// Deliver usage out of order with distinct token counts per reservation and
	// no selection ID, as stock CPA does after clearing it.
	f.deliver(hostUsage{principal: key.Principal, traceID: "trace-2", requestID: "u-trace-2", model: "native-model", input: 22, output: 1})
	f.deliver(hostUsage{principal: key.Principal, traceID: "trace-1", requestID: "u-trace-1", model: "native-model", input: 11, output: 1})
	if got := f.entryByReservation(first.reservationID); got.Usage.Input != 11 || got.CostMicroUSD != 12 {
		t.Fatalf("first reservation usage=%+v cost=%d", got.Usage, got.CostMicroUSD)
	}
	if got := f.entryByReservation(second.reservationID); got.Usage.Input != 22 || got.CostMicroUSD != 23 {
		t.Fatalf("second reservation usage=%+v cost=%d", got.Usage, got.CostMicroUSD)
	}
	for _, entry := range []store.UsageEntry{f.entryByReservation(first.reservationID), f.entryByReservation(second.reservationID)} {
		if entry.Auth.AuthID == "" {
			t.Fatalf("auth not attributed for reservation %s", entry.ReservationID)
		}
	}
}

func TestNativeUsageRejectsAmbiguousTraceAndStaleSelection(t *testing.T) {
	f := newCorrelationFixture(t)
	enableNativeForFixture(t, f.svc)
	key, material := f.mintKey("owner")
	sim := &nativeHostSimulator{seq: []string{"auth-1", "auth-2"}, used: map[string][]string{}}
	first := runNativeExecute(t, f, material, "trace-amb", sim)
	second := runNativeExecute(t, f, material, "trace-amb", sim)

	// Ambiguous trace matches nothing.
	f.deliver(hostUsage{principal: key.Principal, traceID: "trace-amb", requestID: "u-amb", model: "native-model", input: 10, output: 1})
	f.assertUntouched(first, "ambiguous trace")
	f.assertUntouched(second, "ambiguous trace")

	// A stale/discarded selection ID must not attach by itself.
	f.deliver(hostUsage{principal: key.Principal, selectionID: "sel-discarded-trace-never", traceID: "trace-other", requestID: "u-stale", model: "native-model", input: 5, output: 1})
	f.assertUntouched(first, "stale selection")
}

func TestNativePickExcludesBusyWarmingCandidateOnWire(t *testing.T) {
	configureSchedulerTestService(t, "scheduler:\n  allow_provider_exclusions: true\n")
	svc := service.Current()
	enableNativeForFixture(t, svc)
	if err := svc.AcquireAuthWarmup(context.Background(), "run", store.AuthIdentity{AuthID: "warm", Provider: "codex"}); err != nil {
		t.Fatal(err)
	}
	defer svc.ReleaseAuthWarmup("run")

	raw, err := pickAuth(schedulerPickRequestBody("m", "res-1", nil,
		pluginapi.SchedulerAuthCandidate{ID: "warm", Provider: "codex", Status: "active"},
		pluginapi.SchedulerAuthCandidate{ID: "ok", Provider: "codex", Status: "active"}))
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(raw), `"ExcludeCandidates":["warm"]`) {
		t.Fatalf("wire response missing exclude candidates: %s", raw)
	}
}
