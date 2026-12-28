package plugin

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"sync"
	"testing"
	"time"

	"github.com/yuluo688/credit-manager/internal/keys"
	"github.com/yuluo688/credit-manager/internal/money"
	"github.com/yuluo688/credit-manager/internal/service"
	"github.com/yuluo688/credit-manager/internal/store"

	"github.com/router-for-me/CLIProxyAPI/v8/sdk/pluginabi"
	"github.com/router-for-me/CLIProxyAPI/v8/sdk/pluginapi"
)

// correlationFixture drives the real execute path against a simulated CPA host.
// The nested host.model.execute call mirrors what CPA 8.1.27 does: the plugin
// scheduler is consulted with the reservation header and a fresh selection_id,
// and the later usage record carries that selection_id, the caller principal and
// a trace_id, but a usage RequestID unrelated to the lifecycle request ID.
type correlationFixture struct {
	t   *testing.T
	svc *service.Service
}

type correlationCall struct {
	reservationID string
	selectionID   string
	traceID       string
	principal     string
	model         string
}

func newCorrelationFixture(t *testing.T) *correlationFixture {
	t.Helper()
	svc := newLifecycleTestService(t)
	ctx := context.Background()
	for _, rule := range []store.PricingRule{
		{ID: "free", MatchKind: store.MatchGlob, Pattern: "free-*", Priority: 20, Enabled: true, Price: money.PricePerMTok{}},
		{ID: "paid", MatchKind: store.MatchGlob, Pattern: "*", Priority: 1, Enabled: true, Price: money.PricePerMTok{Input: 1_000_000, Output: 1_000_000}},
	} {
		if err := svc.Store().PutPricingRule(ctx, rule); err != nil {
			t.Fatalf("pricing rule %s: %v", rule.ID, err)
		}
	}
	return &correlationFixture{t: t, svc: svc}
}

func (f *correlationFixture) mintKey(label string) (store.PluginKey, keys.Material) {
	f.t.Helper()
	key, material, err := f.svc.MintKey(context.Background(), service.BootstrapCallerID, label, 1_000_000_000, nil)
	if err != nil {
		f.t.Fatal(err)
	}
	return key, material
}

// executeWithoutUsage runs one non-stream execution whose response carries no
// usage, so settlement falls back to the reserved row and waits for the host
// callback. The simulated scheduler pick happens inside the host call.
func (f *correlationFixture) executeWithoutUsage(material keys.Material, model, traceID, selectionID string) correlationCall {
	f.t.Helper()
	return f.executeWith(material, model, traceID, selectionID, []byte(`{"id":"no-usage"}`), nil)
}

// executeWith runs one execution. hook runs inside the nested host call after
// the scheduler pick, which is when CPA can already deliver the usage record.
func (f *correlationFixture) executeWith(material keys.Material, model, traceID, selectionID string, responseBody []byte, hook func(call correlationCall)) correlationCall {
	f.t.Helper()
	call := correlationCall{selectionID: selectionID, traceID: traceID, model: model}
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
		f.simulateSchedulerPick(call)
		if hook != nil {
			hook(call)
		}
		encoded, err := okEnvelope(pluginapi.HostModelExecutionResponse{StatusCode: http.StatusOK, Body: responseBody})
		return encoded, 0, err
	}
	body := []byte(fmt.Sprintf(`{"model":%q,"max_tokens":1,"messages":[{"role":"user","content":"hi"}]}`, model))
	metadata := map[string]any{}
	if traceID != "" {
		metadata["trace_id"] = traceID
	}
	raw, err := json.Marshal(rpcExecutorRequest{ExecutorRequest: pluginapi.ExecutorRequest{
		Model: model, SourceFormat: "openai", Format: "openai", Metadata: metadata,
		Headers: http.Header{"Authorization": []string{"Bearer " + material.Plaintext}}, Payload: body,
	}})
	if err != nil {
		f.t.Fatal(err)
	}
	resp, err := execute(raw)
	if err != nil {
		f.t.Fatal(err)
	}
	var env envelope
	if err := json.Unmarshal(resp, &env); err != nil || !env.OK {
		f.t.Fatalf("execute envelope = %s err=%v", resp, err)
	}
	if call.reservationID == "" {
		f.t.Fatal("nested host call carried no reservation header")
	}
	return call
}

func (f *correlationFixture) simulateSchedulerPick(call correlationCall) {
	f.t.Helper()
	if call.selectionID == "" {
		return // CPA selects by itself and tells the plugin no selection
	}
	pick := pluginapi.SchedulerPickRequest{
		Model: call.model,
		Options: pluginapi.SchedulerOptions{
			Headers:  http.Header{reservationHeader: []string{call.reservationID}},
			Metadata: map[string]any{pluginapi.SelectionIDMetadataKey: call.selectionID},
		},
		Candidates: []pluginapi.SchedulerAuthCandidate{{ID: "auth-1", Provider: "openai", Status: "active"}},
	}
	raw, err := json.Marshal(pick)
	if err != nil {
		f.t.Fatal(err)
	}
	if _, err := pickAuth(raw); err != nil {
		f.t.Fatal(err)
	}
}

type hostUsage struct {
	principal   string
	selectionID string
	traceID     string
	requestID   string
	model       string
	alias       string
	input       int64
	output      int64
	requestedAt time.Time
}

func (u hostUsage) raw() []byte {
	record := map[string]any{
		"AuthID": "auth-1", "Provider": "openai", "Model": u.model, "Alias": u.alias,
		"Detail": map[string]any{"InputTokens": u.input, "OutputTokens": u.output},
	}
	if !u.requestedAt.IsZero() {
		record["RequestedAt"] = u.requestedAt
	}
	for key, value := range map[string]string{"APIKey": u.principal, "SelectionID": u.selectionID, "TraceID": u.traceID, "RequestID": u.requestID} {
		if value != "" {
			record[key] = value
		}
	}
	raw, _ := json.Marshal(record)
	return raw
}

func (f *correlationFixture) deliver(u hostUsage) {
	f.t.Helper()
	if _, err := handleUsage(u.raw()); err != nil {
		f.t.Fatal(err)
	}
}

func (f *correlationFixture) entryByReservation(reservationID string) store.UsageEntry {
	f.t.Helper()
	entries, err := f.svc.Store().ListUsage(context.Background(), store.UsageFilter{Limit: 100})
	if err != nil {
		f.t.Fatal(err)
	}
	for _, entry := range entries {
		if entry.ReservationID == reservationID {
			return entry
		}
	}
	f.t.Fatalf("no ledger entry for reservation %s", reservationID)
	return store.UsageEntry{}
}

func (f *correlationFixture) assertUntouched(call correlationCall, why string) {
	f.t.Helper()
	entry := f.entryByReservation(call.reservationID)
	if entry.Usage.HasTokens() || entry.CostMicroUSD != 0 {
		f.t.Fatalf("%s: ledger %s was modified: usage=%+v cost=%d", why, entry.ID, entry.Usage, entry.CostMicroUSD)
	}
}

func TestHostUsageWithWrongPrincipalAndSameModelIsIgnored(t *testing.T) {
	f := newCorrelationFixture(t)
	_, materialA := f.mintKey("owner")
	keyB, _ := f.mintKey("other")
	call := f.executeWithoutUsage(materialA, "shared-model", "trace-a", "sel-a")

	f.deliver(hostUsage{principal: keyB.Principal, selectionID: "sel-a", traceID: "trace-a", requestID: "usage-1", model: "shared-model", input: 40, output: 9})
	f.assertUntouched(call, "usage reported for another principal")
	f.deliver(hostUsage{principal: keyB.Principal, selectionID: "sel-foreign", requestID: "usage-2", model: "shared-model", input: 40, output: 9})
	f.assertUntouched(call, "foreign selection with same model")
}

func TestHostUsageWithoutIdentifiersNeverAttachesByModelOrRecency(t *testing.T) {
	f := newCorrelationFixture(t)
	key, material := f.mintKey("owner")
	call := f.executeWithoutUsage(material, "shared-model", "trace-a", "sel-a")

	f.deliver(hostUsage{model: "shared-model", input: 40, output: 9})
	f.assertUntouched(call, "usage with no identity")
	f.deliver(hostUsage{principal: key.Principal, model: "shared-model", input: 40, output: 9})
	f.assertUntouched(call, "usage with principal but no request identity")
}

func TestLateHostUsageWithoutLiveCaptureNeverFallsBackToRecentLedger(t *testing.T) {
	f := newCorrelationFixture(t)
	key, material := f.mintKey("owner")
	call := f.executeWithoutUsage(material, "shared-model", "trace-a", "sel-a")
	f.svc.CancelAuthCapture(call.reservationID)

	f.deliver(hostUsage{principal: key.Principal, selectionID: "sel-a", traceID: "trace-a", requestID: "late", model: "shared-model", input: 40, output: 9})
	f.assertUntouched(call, "late callback after the capture ended")
}

func TestVerifiedLateHostUsageStillRepricesMissingUsageSettlement(t *testing.T) {
	f := newCorrelationFixture(t)
	key, material := f.mintKey("owner")
	call := f.executeWithoutUsage(material, "paid-model", "trace-a", "sel-a")

	f.deliver(hostUsage{principal: key.Principal, selectionID: "sel-a", traceID: "trace-a", requestID: "usage-1", model: "paid-model-upstream", alias: "paid-model", input: 40, output: 9})
	entry := f.entryByReservation(call.reservationID)
	if entry.Usage.Input != 40 || entry.Usage.Output != 9 || entry.CostMicroUSD != 49 {
		t.Fatalf("verified late usage not applied: usage=%+v cost=%d", entry.Usage, entry.CostMicroUSD)
	}
	if entry.UpstreamResponseModel != "paid-model-upstream" || entry.Auth.AuthID != "auth-1" {
		t.Fatalf("metadata not applied: %+v", entry)
	}
}

func TestReorderedAndDuplicateCallbacksStayWithTheirOwnReservation(t *testing.T) {
	f := newCorrelationFixture(t)
	key, material := f.mintKey("owner")
	first := f.executeWithoutUsage(material, "paid-model", "trace-1", "sel-1")
	second := f.executeWithoutUsage(material, "paid-model", "trace-2", "sel-2")

	secondUsage := hostUsage{principal: key.Principal, selectionID: "sel-2", traceID: "trace-2", requestID: "usage-2", model: "paid-model", input: 20, output: 2}
	firstUsage := hostUsage{principal: key.Principal, selectionID: "sel-1", traceID: "trace-1", requestID: "usage-1", model: "paid-model", input: 10, output: 1}
	f.deliver(secondUsage)
	f.deliver(firstUsage)
	f.deliver(secondUsage)
	f.deliver(firstUsage)

	if got := f.entryByReservation(first.reservationID); got.Usage.Input != 10 || got.Usage.Output != 1 || got.CostMicroUSD != 11 {
		t.Fatalf("first reservation usage=%+v cost=%d", got.Usage, got.CostMicroUSD)
	}
	if got := f.entryByReservation(second.reservationID); got.Usage.Input != 20 || got.Usage.Output != 2 || got.CostMicroUSD != 22 {
		t.Fatalf("second reservation usage=%+v cost=%d", got.Usage, got.CostMicroUSD)
	}
}

func TestDuplicateCallbackNeverLandsOnAnotherPendingReservation(t *testing.T) {
	f := newCorrelationFixture(t)
	key, material := f.mintKey("owner")
	first := f.executeWithoutUsage(material, "paid-model", "trace-1", "sel-1")
	second := f.executeWithoutUsage(material, "paid-model", "trace-2", "sel-2")

	replayed := hostUsage{principal: key.Principal, selectionID: "sel-1", traceID: "trace-1", requestID: "usage-1", model: "paid-model", input: 10, output: 1}
	f.deliver(replayed)
	f.deliver(replayed)
	f.assertUntouched(second, "replayed callback of another request")
	if got := f.entryByReservation(first.reservationID); got.Usage.Input != 10 || got.CostMicroUSD != 11 {
		t.Fatalf("first reservation usage=%+v cost=%d", got.Usage, got.CostMicroUSD)
	}
}

func TestManyCallsOfOneKeyKeepSeparateUsage(t *testing.T) {
	f := newCorrelationFixture(t)
	key, material := f.mintKey("owner")
	const workers = 6
	calls := make([]correlationCall, workers)
	var wg sync.WaitGroup
	var mu sync.Mutex
	for i := range calls {
		wg.Add(1)
		go func() {
			defer wg.Done()
			mu.Lock()
			defer mu.Unlock()
			calls[i] = f.executeWithoutUsage(material, "paid-model", fmt.Sprintf("trace-%d", i), fmt.Sprintf("sel-%d", i))
		}()
	}
	wg.Wait()
	for i := workers - 1; i >= 0; i-- {
		f.deliver(hostUsage{principal: key.Principal, selectionID: fmt.Sprintf("sel-%d", i), traceID: fmt.Sprintf("trace-%d", i), requestID: fmt.Sprintf("usage-%d", i), model: "paid-model", input: int64(100 + i), output: 1})
	}
	for i, call := range calls {
		entry := f.entryByReservation(call.reservationID)
		if entry.Usage.Input != int64(100+i) {
			t.Fatalf("call %d (%s) got input %d, want %d", i, call.selectionID, entry.Usage.Input, 100+i)
		}
	}
}

func TestMixedFreeAndPaidModelsDoNotCrossCharge(t *testing.T) {
	f := newCorrelationFixture(t)
	key, material := f.mintKey("owner")
	free := f.executeWithoutUsage(material, "free-model", "trace-free", "sel-free")
	paid := f.executeWithoutUsage(material, "paid-model", "trace-paid", "sel-paid")

	// The free call's upstream model name is also a build variant of the paid
	// model; matching on names would charge the paid reservation.
	f.deliver(hostUsage{principal: key.Principal, selectionID: "sel-free", traceID: "trace-free", requestID: "usage-free", model: "paid-model-2025", alias: "free-model", input: 500, output: 50})
	f.assertUntouched(paid, "paid reservation after a free request's usage")
	free1 := f.entryByReservation(free.reservationID)
	if free1.Usage.Input != 500 || free1.Usage.Output != 50 {
		t.Fatalf("free call did not record its actual tokens: %+v", free1.Usage)
	}
	if free1.CostMicroUSD != 0 {
		t.Fatalf("explicit zero rule charged %d", free1.CostMicroUSD)
	}
	f.deliver(hostUsage{principal: key.Principal, selectionID: "sel-paid", traceID: "trace-paid", requestID: "usage-paid", model: "paid-model", input: 7, output: 3})
	if got := f.entryByReservation(paid.reservationID); got.CostMicroUSD != 10 {
		t.Fatalf("paid cost = %d, want 10", got.CostMicroUSD)
	}
}

// The turns of one websocket share a trace and, when CPA selects the
// credential, carry no known selection.
func TestTurnsOfOneTraceAreBilledFromTheirOwnRecords(t *testing.T) {
	f := newCorrelationFixture(t)
	key, material := f.mintKey("owner")
	var records []hostUsage
	var calls []correlationCall
	for i := range 3 {
		calls = append(calls, f.executeWith(material, "shared-model", "trace-ws", "", []byte(`{"id":"no-usage"}`), func(correlationCall) {
			record := hostUsage{principal: key.Principal, traceID: "trace-ws", selectionID: fmt.Sprintf("host-sel-%d", i), requestID: fmt.Sprintf("usage-%d", i),
				model: "shared-model", input: int64(10 * (i + 1)), requestedAt: time.Now()}
			records = append(records, record)
			// The host reports the second turn only while the third one runs.
			if i != 1 {
				f.deliver(record)
			}
			if i == 2 {
				f.deliver(records[1])
			}
		}))
	}
	for i := range records {
		records[i].requestID += "-late"
		records[i].input = 500
		f.deliver(records[i])
	}
	for i, call := range calls {
		if entry := f.entryByReservation(call.reservationID); entry.CostMicroUSD != money.MicroUSD(10*(i+1)) || entry.Auth.AuthID != "auth-1" {
			t.Errorf("turn %d: cost=%d auth=%q, want cost=%d auth-1", i+1, entry.CostMicroUSD, entry.Auth.AuthID, 10*(i+1))
		}
	}
}

func TestOuterRejectionCallbackWithoutSelectionDoesNotConsumeNestedReservation(t *testing.T) {
	f := newCorrelationFixture(t)
	key, material := f.mintKey("owner")
	call := f.executeWithoutUsage(material, "paid-model", "trace-a", "sel-a")

	// CPA also publishes a usage record for the failed outer execution: same
	// principal and trace, no selection, no tokens.
	f.deliver(hostUsage{principal: key.Principal, traceID: "trace-a", requestID: "outer-failed", model: "paid-model"})
	f.assertUntouched(call, "token-less outer callback")
	f.deliver(hostUsage{principal: key.Principal, selectionID: "sel-a", traceID: "trace-a", requestID: "usage-1", model: "paid-model", input: 5, output: 5})
	if got := f.entryByReservation(call.reservationID); got.CostMicroUSD != 10 {
		t.Fatalf("nested usage lost after outer callback: %+v", got)
	}
}

func TestUsageDeliveredBeforeSettlementIsUsedForTheFinalCharge(t *testing.T) {
	f := newCorrelationFixture(t)
	key, material := f.mintKey("owner")
	usage := hostUsage{principal: key.Principal, selectionID: "sel-early", traceID: "trace-early", requestID: "usage-early", model: "paid-model", input: 30, output: 5}
	call := f.executeWith(material, "paid-model", "trace-early", "sel-early", []byte(`{"id":"no-usage"}`), func(correlationCall) { f.deliver(usage) })

	entry := f.entryByReservation(call.reservationID)
	if entry.Usage.Input != 30 || entry.Usage.Output != 5 || entry.CostMicroUSD != 35 || entry.Source != "host_usage" {
		t.Fatalf("early usage not settled: %+v cost=%d source=%s", entry.Usage, entry.CostMicroUSD, entry.Source)
	}
	if entry.Auth.AuthID != "auth-1" {
		t.Fatalf("auth not attributed: %+v", entry.Auth)
	}
	f.deliver(usage)
	if again := f.entryByReservation(call.reservationID); again.CostMicroUSD != 35 || again.Usage.Input != 30 {
		t.Fatalf("replay after settlement changed the ledger: %+v", again)
	}
}

func TestEarlyUsageOfAnotherPrincipalDoesNotSettleTheReservation(t *testing.T) {
	f := newCorrelationFixture(t)
	_, material := f.mintKey("owner")
	other, _ := f.mintKey("other")
	foreign := hostUsage{principal: other.Principal, selectionID: "sel-race", traceID: "trace-race", requestID: "usage-foreign", model: "paid-model", input: 900, output: 90}
	call := f.executeWith(material, "paid-model", "trace-race", "sel-race", []byte(`{"id":"no-usage"}`), func(correlationCall) { f.deliver(foreign) })
	f.assertUntouched(call, "foreign early usage")
}

func TestUsageRacingWithSettlementIsAppliedExactlyOnce(t *testing.T) {
	f := newCorrelationFixture(t)
	key, material := f.mintKey("owner")
	usage := hostUsage{principal: key.Principal, selectionID: "sel-race", traceID: "trace-race", requestID: "usage-race", model: "paid-model", input: 12, output: 3}
	var wg sync.WaitGroup
	call := f.executeWith(material, "paid-model", "trace-race", "sel-race", []byte(`{"id":"no-usage"}`), func(correlationCall) {
		for range 4 {
			wg.Add(1)
			go func() {
				defer wg.Done()
				f.deliver(usage)
			}()
		}
	})
	wg.Wait()
	f.deliver(usage)
	entry := f.entryByReservation(call.reservationID)
	if entry.Usage.Input != 12 || entry.Usage.Output != 3 || entry.CostMicroUSD != 15 {
		t.Fatalf("racing duplicates produced usage=%+v cost=%d", entry.Usage, entry.CostMicroUSD)
	}
	held, err := f.svc.Store().GetPluginKey(context.Background(), key.ID)
	if err != nil || held.HeldAmountMicroUSD != 0 || held.SettledSpendMicroUSD != 15 {
		t.Fatalf("key totals held=%d settled=%d err=%v", held.HeldAmountMicroUSD, held.SettledSpendMicroUSD, err)
	}
}

func TestParsedUsageStaysAuthoritativeWhenNoHostRecordMatches(t *testing.T) {
	f := newCorrelationFixture(t)
	_, material := f.mintKey("owner")
	call := f.executeWith(material, "paid-model", "trace-parsed", "sel-parsed", []byte(`{"model":"paid-model","usage":{"prompt_tokens":6,"completion_tokens":4}}`), nil)
	entry := f.entryByReservation(call.reservationID)
	if entry.Usage.Input != 6 || entry.Usage.Output != 4 || entry.CostMicroUSD != 10 {
		t.Fatalf("parsed usage not kept: %+v cost=%d", entry.Usage, entry.CostMicroUSD)
	}
	f.deliver(hostUsage{principal: "cmk:stranger", selectionID: "sel-parsed", traceID: "trace-parsed", requestID: "usage-x", model: "paid-model", input: 600, output: 400})
	if again := f.entryByReservation(call.reservationID); again.CostMicroUSD != 10 {
		t.Fatalf("unmatched host usage changed the ledger: %+v", again)
	}
}

func TestImageHoldMatchesUsageBySelectionFromInterceptMetadata(t *testing.T) {
	f := newCorrelationFixture(t)
	ctx := context.Background()
	if err := f.svc.Store().PutPricingRule(ctx, store.PricingRule{
		ID: "img", MatchKind: store.MatchGlob, Pattern: "gpt-image-*", Priority: 60, Enabled: true,
		Price: money.PricePerMTok{BillingMode: money.BillingPerImage, PerImage: 1_000_000},
	}); err != nil {
		t.Fatal(err)
	}
	key, material := f.mintKey("owner")
	raw, err := json.Marshal(pluginapi.RequestInterceptRequest{
		RequestID: "img-1", TraceID: "trace-img", SourceFormat: "openai-image", Model: "gpt-image-2", RequestedModel: "gpt-image-2",
		Headers:  http.Header{"Authorization": []string{"Bearer " + material.Plaintext}},
		Body:     []byte(`{"model":"gpt-image-2","prompt":"x"}`),
		Metadata: map[string]any{pluginapi.SelectionIDMetadataKey: "sel-img"},
	})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := interceptRequestAfterAuth(raw); err != nil {
		t.Fatal(err)
	}
	f.deliver(hostUsage{principal: key.Principal, selectionID: "sel-foreign", traceID: "trace-other", requestID: "u-foreign", model: "gpt-image-2", input: 5, output: 5})
	f.deliver(hostUsage{principal: key.Principal, selectionID: "sel-img", traceID: "trace-img", requestID: "u-img", model: "gpt-image-2", input: 7, output: 1})
	done, err := json.Marshal(pluginapi.RequestCompletion{RequestID: "img-1", Outcome: pluginapi.RequestCompletionSucceeded, StatusCode: 200})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := completeInterceptedRequest(done); err != nil {
		t.Fatal(err)
	}
	entries, err := f.svc.Store().ListUsage(ctx, store.UsageFilter{PluginKeyID: key.ID, Limit: 5})
	if err != nil || len(entries) != 1 {
		t.Fatalf("ledger rows = %d err=%v", len(entries), err)
	}
	if entries[0].Usage.Input != 7 || entries[0].Auth.AuthID != "auth-1" {
		t.Fatalf("image usage = %+v auth=%+v", entries[0].Usage, entries[0].Auth)
	}
}
