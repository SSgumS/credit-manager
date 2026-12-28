package service

import (
	"context"
	"fmt"
	"sync"
	"testing"
	"time"

	"github.com/yuluo688/credit-manager/internal/money"
	"github.com/yuluo688/credit-manager/internal/store"
	"github.com/yuluo688/credit-manager/internal/usageparse"
)

const testPrincipal = "cmk:owner"

// trackBound registers a capture the way the executor does: verified principal,
// host trace ID, and a scheduler selection bound from the nested-call header.
func trackBound(t *testing.T, svc *Service, reservationID, principal, traceID, selectionID string) {
	t.Helper()
	svc.TrackBoundAuthCapture(reservationID, principal, traceID, "model")
	if selectionID != "" && !svc.BindSelection(reservationID, selectionID) {
		t.Fatalf("selection %s was not bound to %s", selectionID, reservationID)
	}
}

func newCaptureService() *Service {
	return &Service{authPending: map[string]*pendingAuthCapture{}}
}

func observation(principal, selectionID, traceID, requestID string, usage money.TokenUsage) HostUsageObservation {
	return HostUsageObservation{
		Principal: principal, SelectionID: selectionID, TraceID: traceID, RequestID: requestID,
		Usage: usage, Model: "upstream-model", ExecutorType: "TestExecutor",
		Auth: store.AuthIdentity{AuthID: "auth-1", Provider: "test", Label: "work"},
	}
}

func TestObserveHostUsageMatchesBoundSelectionBeforeSettle(t *testing.T) {
	svc := newCaptureService()
	trackBound(t, svc, "res-1", testPrincipal, "trace-1", "sel-1")

	match, ok := svc.ObserveHostUsage(observation(testPrincipal, "sel-1", "trace-1", "u-1", money.TokenUsage{Input: 10, Output: 4}))
	if !ok || match.ReservationID != "res-1" || match.LedgerID != "" || !match.NewUsage || !match.NewAuth {
		t.Fatalf("match = %+v ok=%v", match, ok)
	}
	got := svc.AuthForSettlement("res-1", "ledger-1")
	if got.Label != "work" || got.Provider != "test" {
		t.Fatalf("auth = %#v", got)
	}
	if _, still := svc.authPending["res-1"]; still {
		t.Fatal("expected pending cleared after settle with auth+usage")
	}
}

func TestObserveHostUsageBackfillsAfterSettle(t *testing.T) {
	svc := newCaptureService()
	trackBound(t, svc, "res-1", testPrincipal, "trace-1", "sel-1")
	if got := svc.AuthForSettlement("res-1", "ledger-1"); !got.Empty() {
		t.Fatalf("auth before usage = %#v", got)
	}
	match, ok := svc.ObserveHostUsage(observation(testPrincipal, "sel-1", "trace-1", "u-1", money.TokenUsage{Input: 10, Output: 4}))
	if !ok || match.LedgerID != "ledger-1" || !match.NewUsage {
		t.Fatalf("match = %+v ok=%v", match, ok)
	}
	if _, still := svc.authPending["res-1"]; still {
		t.Fatal("expected pending cleared after auth+usage")
	}
}

func TestObserveHostUsageRejectsWrongPrincipalForBoundSelection(t *testing.T) {
	svc := newCaptureService()
	trackBound(t, svc, "res-1", testPrincipal, "trace-1", "sel-1")
	for _, principal := range []string{"cmk:other", ""} {
		if match, ok := svc.ObserveHostUsage(observation(principal, "sel-1", "trace-1", "u-1", money.TokenUsage{Input: 10})); ok {
			t.Fatalf("principal %q matched: %+v", principal, match)
		}
	}
	if _, captured := svc.CapturedHostUsage("res-1"); captured {
		t.Fatal("foreign usage reached the reservation")
	}
}

func TestObserveHostUsageNeverMatchesByModelAloneOrSingleReservation(t *testing.T) {
	svc := newCaptureService()
	trackBound(t, svc, "res-only", testPrincipal, "trace-1", "sel-1")
	for _, obs := range []HostUsageObservation{
		observation(testPrincipal, "", "", "u-1", money.TokenUsage{Input: 10}),
		observation(testPrincipal, "sel-unknown", "", "u-2", money.TokenUsage{Input: 10}),
		observation(testPrincipal, "", "trace-other", "u-3", money.TokenUsage{Input: 10}),
	} {
		obs.Model = "model"
		if match, ok := svc.ObserveHostUsage(obs); ok {
			t.Fatalf("matched without verified identity: %+v", match)
		}
	}
}

func TestObserveHostUsageIgnoresReplayAndSecondUsage(t *testing.T) {
	svc := newCaptureService()
	trackBound(t, svc, "res-1", testPrincipal, "trace-1", "sel-1")
	_ = svc.AuthForSettlement("res-1", "ledger-1")

	first := observation(testPrincipal, "sel-1", "trace-1", "u-1", money.TokenUsage{Input: 10})
	first.Auth = store.AuthIdentity{}
	if match, ok := svc.ObserveHostUsage(first); !ok || !match.NewUsage || match.LedgerID != "ledger-1" {
		t.Fatalf("first = %+v ok=%v", match, ok)
	}
	if match, ok := svc.ObserveHostUsage(first); ok {
		t.Fatalf("replay matched: %+v", match)
	}
	second := observation(testPrincipal, "sel-1", "trace-1", "u-2", money.TokenUsage{Input: 999})
	second.Auth = store.AuthIdentity{}
	match, ok := svc.ObserveHostUsage(second)
	if !ok || match.NewUsage {
		t.Fatalf("second usage must not replace the first: %+v ok=%v", match, ok)
	}
	if usage, _ := svc.CapturedHostUsage("res-1"); usage.Input != 10 {
		t.Fatalf("captured usage = %+v", usage)
	}
}

func TestObserveHostUsageSelectionOwnedByAnotherReservationIsNotRebound(t *testing.T) {
	svc := newCaptureService()
	trackBound(t, svc, "res-a", testPrincipal, "trace-a", "sel-a")
	svc.TrackBoundAuthCapture("res-b", testPrincipal, "trace-b", "model")
	if svc.BindSelection("res-b", "sel-a") {
		t.Fatal("selection moved to a second reservation")
	}
	match, ok := svc.ObserveHostUsage(observation(testPrincipal, "sel-a", "trace-a", "u-1", money.TokenUsage{Input: 1}))
	if !ok || match.ReservationID != "res-a" {
		t.Fatalf("match = %+v ok=%v", match, ok)
	}
}

func TestObserveHostUsageTraceFallbackRequiresUniqueTokensAndTrustedExecutor(t *testing.T) {
	svc := newCaptureService()
	svc.TrackBoundAuthCapture("res-1", testPrincipal, "trace-1", "model")

	tokenless := observation(testPrincipal, "sel-image", "trace-1", "outer", money.TokenUsage{})
	if _, ok := svc.ObserveHostUsage(tokenless); ok {
		t.Fatal("token-less outer record matched by trace")
	}
	outer := observation(testPrincipal, "", "trace-1", "outer-2", money.TokenUsage{Input: 3})
	outer.ExecutorType = PluginID
	if _, ok := svc.ObserveHostUsage(outer); ok {
		t.Fatal("plugin executor record matched by trace")
	}
	if _, ok := svc.ObserveHostUsage(observation("cmk:other", "sel-image", "trace-1", "u-0", money.TokenUsage{Input: 3})); ok {
		t.Fatal("other principal matched by trace")
	}
	match, ok := svc.ObserveHostUsage(observation(testPrincipal, "sel-image", "trace-1", "u-1", money.TokenUsage{Input: 3}))
	if !ok || match.ReservationID != "res-1" || !match.NewUsage {
		t.Fatalf("unique trace match = %+v ok=%v", match, ok)
	}
}

func TestObserveHostUsageTraceFallbackFailsClosedOnAmbiguity(t *testing.T) {
	svc := newCaptureService()
	svc.TrackBoundAuthCapture("res-1", testPrincipal, "trace-1", "model")
	svc.TrackBoundAuthCapture("res-2", testPrincipal, "trace-1", "model")
	if match, ok := svc.ObserveHostUsage(observation(testPrincipal, "sel-x", "trace-1", "u-1", money.TokenUsage{Input: 3})); ok {
		t.Fatalf("ambiguous trace matched: %+v", match)
	}
}

func TestObserveHostUsageUnboundCaptureIsNeverMatched(t *testing.T) {
	svc := newCaptureService()
	svc.TrackAuthCapture("res-1", "model")
	if match, ok := svc.ObserveHostUsage(observation("", "", "", "u-1", money.TokenUsage{Input: 1})); ok {
		t.Fatalf("matched: %+v", match)
	}
}

func TestObserveHostUsageAllowsLateAuthAfterUsage(t *testing.T) {
	svc := newCaptureService()
	trackBound(t, svc, "res-3", testPrincipal, "trace-3", "sel-3")
	_ = svc.AuthForSettlement("res-3", "ledger-3")

	usageOnly := observation(testPrincipal, "sel-3", "trace-3", "u-1", money.TokenUsage{Input: 8, Output: 2})
	usageOnly.Auth = store.AuthIdentity{}
	match, ok := svc.ObserveHostUsage(usageOnly)
	if !ok || match.LedgerID != "ledger-3" || !match.NewUsage || match.NewAuth {
		t.Fatalf("usage-only = %+v ok=%v", match, ok)
	}
	if _, still := svc.authPending["res-3"]; !still {
		t.Fatal("pending should remain until auth arrives")
	}
	lateAuth := observation(testPrincipal, "sel-3", "trace-3", "u-2", money.TokenUsage{})
	match, ok = svc.ObserveHostUsage(lateAuth)
	if !ok || match.LedgerID != "ledger-3" || !match.NewAuth || match.NewUsage {
		t.Fatalf("late auth = %+v ok=%v", match, ok)
	}
	if _, still := svc.authPending["res-3"]; still {
		t.Fatal("expected pending cleared after late auth")
	}
}

func TestObserveHostUsageUsageBearingAttemptOverridesEarlierFailedAttemptIdentity(t *testing.T) {
	svc := newCaptureService()
	trackBound(t, svc, "res-r", testPrincipal, "trace-r", "sel-1")
	if !svc.BindSelection("res-r", "sel-2") {
		t.Fatal("retry selection not bound")
	}
	failed := observation(testPrincipal, "sel-1", "trace-r", "u-fail", money.TokenUsage{})
	failed.Auth = store.AuthIdentity{AuthID: "auth-failed", Provider: "test"}
	failed.Model = "failed-model"
	if _, ok := svc.ObserveHostUsage(failed); !ok {
		t.Fatal("failed attempt not matched")
	}
	succeeded := observation(testPrincipal, "sel-2", "trace-r", "u-ok", money.TokenUsage{Input: 5})
	succeeded.Auth = store.AuthIdentity{AuthID: "auth-ok", Provider: "test"}
	succeeded.Model = "ok-model"
	match, ok := svc.ObserveHostUsage(succeeded)
	if !ok || !match.NewUsage || !match.NewAuth || !match.NewModel {
		t.Fatalf("match = %+v ok=%v", match, ok)
	}
	if got := svc.upstreamResponseModelForSettlement("res-r"); got != "ok-model" {
		t.Fatalf("model = %q", got)
	}
	if got := svc.AuthForSettlement("res-r", ""); got.AuthID != "auth-ok" {
		t.Fatalf("auth = %#v", got)
	}
}

func TestWaitForHostUsageReceivesLateCallback(t *testing.T) {
	svc := &Service{}
	svc.TrackBoundAuthCapture("res-wait", testPrincipal, "trace-w", "model")
	svc.BindSelection("res-wait", "sel-w")
	go func() {
		time.Sleep(30 * time.Millisecond)
		svc.ObserveHostUsage(observation(testPrincipal, "sel-w", "trace-w", "u-1", money.TokenUsage{Input: 2, Output: 1}))
	}()
	usage, ok := svc.WaitForHostUsage(context.Background(), "res-wait", 400*time.Millisecond)
	if !ok || usage.Input != 2 || usage.Output != 1 {
		t.Fatalf("wait = (%#v, %v)", usage, ok)
	}
}

func TestWaitForHostUsageStopsAfterCaptureIsApplied(t *testing.T) {
	svc := &Service{}
	svc.TrackBoundAuthCapture("res-applied", testPrincipal, "trace-a", "model")
	svc.BindSelection("res-applied", "sel-a")
	_ = svc.AuthForSettlement("res-applied", "ledger-applied")

	done := make(chan bool, 1)
	go func() {
		_, ok := svc.WaitForHostUsage(context.Background(), "res-applied", time.Second)
		done <- ok
	}()
	time.Sleep(20 * time.Millisecond)
	if _, ok := svc.ObserveHostUsage(observation(testPrincipal, "sel-a", "trace-a", "u-1", money.TokenUsage{Input: 2, Output: 1})); !ok {
		t.Fatal("expected host usage to match pending capture")
	}
	select {
	case got := <-done:
		if got {
			t.Fatal("wait should stop after the applied capture is removed")
		}
	case <-time.After(200 * time.Millisecond):
		t.Fatal("wait did not stop after the applied capture was removed")
	}
}

func TestObserveHostUsageMatchesReportedTotalOnly(t *testing.T) {
	svc := newCaptureService()
	trackBound(t, svc, "res-glm", testPrincipal, "trace-g", "sel-g")
	obs := observation(testPrincipal, "sel-g", "trace-g", "u-1", money.TokenUsage{ReportedTotal: 64})
	obs.Auth = store.AuthIdentity{}
	if _, ok := svc.ObserveHostUsage(obs); !ok {
		t.Fatal("expected official total_tokens to correlate usage")
	}
	got, captured := svc.CapturedHostUsage("res-glm")
	if !captured || got.ReportedTotal != 64 {
		t.Fatalf("captured = (%#v, %v)", got, captured)
	}
}

func TestPendingCaptureExpiresSoLateRecordsAreIgnored(t *testing.T) {
	svc := newCaptureService()
	trackBound(t, svc, "res-old", testPrincipal, "trace-o", "sel-o")
	svc.authPending["res-old"].startedAt = time.Now().Add(-2 * authPendingTTL)
	if match, ok := svc.ObserveHostUsage(observation(testPrincipal, "sel-o", "trace-o", "u-1", money.TokenUsage{Input: 1})); ok {
		t.Fatalf("expired capture matched: %+v", match)
	}
}

func TestCapturedUpstreamResponseModelIsStoredOnSettlement(t *testing.T) {
	ctx := context.Background()
	svc := openTestService(t)
	defer svc.Close()
	if err := svc.Store().PutPricingRule(ctx, store.PricingRule{
		ID: "all", MatchKind: store.MatchGlob, Pattern: "*", Priority: 1, Enabled: true,
		Price: money.PricePerMTok{Input: 1_000_000, Output: 1_000_000},
	}); err != nil {
		t.Fatal(err)
	}
	key, _, err := svc.MintKey(ctx, BootstrapCallerID, "upstream-model", 10_000_000, nil)
	if err != nil {
		t.Fatal(err)
	}
	plan, err := svc.BuildReservePlan(ctx, "gpt-5.6-sol", []byte(`{"model":"gpt-5.6-sol","max_tokens":1,"messages":[{"role":"user","content":"hi"}]}`))
	if err != nil {
		t.Fatal(err)
	}
	reservation, err := svc.Reserve(ctx, key, plan, "upstream-model")
	if err != nil {
		t.Fatal(err)
	}
	svc.TrackAuthCapture(reservation.ID, plan.Model)
	svc.CaptureUpstreamResponseModel(reservation.ID, "gpt-6-sol")
	parsed := usageparse.Result{Found: true, Source: "openai", Usage: money.TokenUsage{Input: 2, Output: 1}}
	if err := svc.SettleFromUsage(ctx, reservation, plan, parsed, "openai", store.UsageMetrics{}); err != nil {
		t.Fatal(err)
	}
	entries, err := svc.Store().ListUsage(ctx, store.UsageFilter{PluginKeyID: key.ID, Limit: 1})
	if err != nil || len(entries) != 1 {
		t.Fatalf("list usage: %v %#v", err, entries)
	}
	if got := entries[0].UpstreamResponseModel; got != "gpt-6-sol" {
		t.Fatalf("upstream response model = %q, want gpt-6-sol", got)
	}
	if err := svc.Store().UpdateUsageUpstreamResponseModel(ctx, entries[0].ID, "gpt-5.6-sol"); err != nil {
		t.Fatal(err)
	}
	updated, err := svc.Store().GetUsage(ctx, entries[0].ID)
	if err != nil {
		t.Fatal(err)
	}
	if got := updated.UpstreamResponseModel; got != "gpt-5.6-sol" {
		t.Fatalf("host model did not override response fallback: %q", got)
	}
}

func TestHostUsageModelTakesPrecedenceOverResponseFallback(t *testing.T) {
	svc := newCaptureService()
	trackBound(t, svc, "res-model", testPrincipal, "trace-m", "sel-m")
	svc.CaptureUpstreamResponseModel("res-model", "gpt-5.6-sol")
	obs := observation(testPrincipal, "sel-m", "trace-m", "u-1", money.TokenUsage{Input: 1})
	obs.Model = "gpt-6-sol"
	if _, ok := svc.ObserveHostUsage(obs); !ok {
		t.Fatal("expected host usage to correlate")
	}
	// A late body observation must not hide the authoritative host model.
	svc.CaptureUpstreamResponseModel("res-model", "gpt-5.6-sol")
	if got := svc.upstreamResponseModelForSettlement("res-model"); got != "gpt-6-sol" {
		t.Fatalf("upstream response model = %q, want gpt-6-sol", got)
	}
}

func TestObserveHostUsageRejectsRealOuterPluginExecutorType(t *testing.T) {
	for _, executorType := range []string{"plugin:credit-manager", " Plugin:Credit-Manager ", "credit-manager"} {
		svc := newCaptureService()
		svc.TrackBoundAuthCapture("res-1", testPrincipal, "trace-1", "model")
		obs := observation(testPrincipal, "", "trace-1", "outer", money.TokenUsage{Input: 3})
		obs.ExecutorType = executorType
		if match, ok := svc.ObserveHostUsage(obs); ok {
			t.Fatalf("executor type %q matched by trace: %+v", executorType, match)
		}
	}
}

// settleAndRetire consumes a capture the way a finished request does.
func settleAndRetire(t *testing.T, svc *Service, reservationID string) {
	t.Helper()
	_ = svc.AuthForSettlement(reservationID, "ledger-"+reservationID)
	svc.authMu.Lock()
	_, pending := svc.authPending[reservationID]
	svc.authMu.Unlock()
	if pending {
		t.Fatalf("capture %s was not consumed", reservationID)
	}
}

func TestConsumedCaptureReplayCannotAttachToLaterReservationOfSameTrace(t *testing.T) {
	svc := newCaptureService()
	trackBound(t, svc, "res-1", testPrincipal, "trace-1", "sel-1")
	first := observation(testPrincipal, "sel-1", "trace-1", "request-1", money.TokenUsage{Input: 10})
	if _, ok := svc.ObserveHostUsage(first); !ok {
		t.Fatal("first record not matched")
	}
	settleAndRetire(t, svc, "res-1")

	// A retry of the same inbound request reserves again under the same trace.
	svc.TrackBoundAuthCapture("res-2", testPrincipal, "trace-1", "model")
	for name, obs := range map[string]HostUsageObservation{
		"exact replay":                      first,
		"late distinct id, consumed select": observation(testPrincipal, "sel-1", "trace-1", "request-late", money.TokenUsage{Input: 10}),
		"distinct id, unknown selection":    observation(testPrincipal, "sel-unknown", "trace-1", "request-other", money.TokenUsage{Input: 10}),
		"replayed id, unknown selection":    observation(testPrincipal, "sel-unknown", "trace-1", "request-1", money.TokenUsage{Input: 10}),
		"no selection at all":               observation(testPrincipal, "", "trace-1", "request-none", money.TokenUsage{Input: 10}),
	} {
		if match, ok := svc.ObserveHostUsage(obs); ok {
			t.Fatalf("%s attached to the later reservation: %+v", name, match)
		}
	}
	if _, captured := svc.CapturedHostUsage("res-2"); captured {
		t.Fatal("later reservation received another request's usage")
	}
}

// The turns of one websocket share a trace. Under CPA-native routing no
// selection is bound, so only the start of an attempt tells the turns apart.
func TestAttemptBelongsToTheTurnItBeganIn(t *testing.T) {
	const none = ""
	start := time.Now()
	at := func(seconds int) time.Time { return start.Add(time.Duration(seconds) * time.Second) }
	type step struct {
		record int
		want   string
	}
	for name, tc := range map[string]struct {
		// turns are begin and end seconds; an end of zero means still running.
		turns   [][2]int
		records []step
	}{
		"turns in sequence": {[][2]int{{10, 20}, {30, 40}, {50, 0}}, []step{
			{15, "turn-0"}, {35, "turn-1"}, {55, "turn-2"},
			{16, none}, {36, none}}},
		"first turn without a record": {[][2]int{{10, 20}, {30, 0}}, []step{{35, "turn-1"}, {36, none}}},
		"late record of the first turn": {[][2]int{{10, 20}, {30, 0}}, []step{
			{15, "turn-0"}, {16, none}, {35, "turn-1"}}},
		"overlapping turns": {[][2]int{{10, 40}, {30, 0}}, []step{
			{35, none}, {15, "turn-0"}, {36, none}, {45, "turn-1"}}},
		"between and before turns": {[][2]int{{10, 20}, {30, 0}}, []step{{25, none}, {5, none}}},
	} {
		t.Run(name, func(t *testing.T) {
			svc := newCaptureService()
			for i, turn := range tc.turns {
				id := fmt.Sprintf("turn-%d", i)
				trackBound(t, svc, id, testPrincipal, "trace-1", "")
				pending := svc.authPending[id]
				pending.attemptsFrom = at(turn[0])
				if turn[1] != 0 {
					svc.closeAttempts(id, false, true)
					pending.attemptsUntil = at(turn[1])
				}
				_ = svc.AuthForSettlement(id, "ledger-"+id)
			}
			for i, record := range tc.records {
				obs := observation(testPrincipal, "", "trace-1", fmt.Sprintf("request-%d", i), money.TokenUsage{Input: 10})
				obs.RequestedAt = at(record.record)
				if match, _ := svc.ObserveHostUsage(obs); match.ReservationID != record.want {
					t.Errorf("attempt begun at %d attached to %q, want %q", record.record, match.ReservationID, record.want)
				}
			}
		})
	}
}

func TestCancelledOrReleasedCaptureReplayFailsClosedForRetry(t *testing.T) {
	svc := newCaptureService()
	trackBound(t, svc, "res-1", testPrincipal, "trace-1", "sel-1")
	svc.CancelAuthCapture("res-1")

	trackBound(t, svc, "res-2", testPrincipal, "trace-1", "sel-2")
	if match, ok := svc.ObserveHostUsage(observation(testPrincipal, "sel-1", "trace-1", "request-1", money.TokenUsage{Input: 10})); ok {
		t.Fatalf("cancelled attempt's callback attached to the retry: %+v", match)
	}
	// The retry's own bound selection still works.
	if match, ok := svc.ObserveHostUsage(observation(testPrincipal, "sel-2", "trace-1", "request-2", money.TokenUsage{Input: 4})); !ok || match.ReservationID != "res-2" {
		t.Fatalf("retry's own record = %+v ok=%v", match, ok)
	}
}

func TestUnknownSelectionNeverOverridesBoundSelectionsViaTrace(t *testing.T) {
	svc := newCaptureService()
	trackBound(t, svc, "res-1", testPrincipal, "trace-1", "sel-1")
	if match, ok := svc.ObserveHostUsage(observation(testPrincipal, "sel-unknown", "trace-1", "request-x", money.TokenUsage{Input: 10})); ok {
		t.Fatalf("unknown selection attached to a reservation that has bound selections: %+v", match)
	}
	if match, ok := svc.ObserveHostUsage(observation(testPrincipal, "sel-1", "trace-1", "request-1", money.TokenUsage{Input: 5})); !ok || !match.NewUsage {
		t.Fatalf("bound selection = %+v ok=%v", match, ok)
	}
}

func TestSafeNoSelectionTraceFallbackAndVerifiedLateUsageSurvive(t *testing.T) {
	svc := newCaptureService()
	svc.TrackBoundAuthCapture("img-1", testPrincipal, "trace-img", "model")
	if match, ok := svc.ObserveHostUsage(observation(testPrincipal, "", "trace-img", "u-img", money.TokenUsage{Input: 3})); !ok || match.ReservationID != "img-1" {
		t.Fatalf("image no-selection fallback = %+v ok=%v", match, ok)
	}
	// A settled-but-not-complete capture still takes its verified late record.
	trackBound(t, svc, "res-late", testPrincipal, "trace-late", "sel-late")
	_ = svc.AuthForSettlement("res-late", "ledger-late")
	match, ok := svc.ObserveHostUsage(observation(testPrincipal, "sel-late", "trace-late", "u-late", money.TokenUsage{Input: 9}))
	if !ok || match.LedgerID != "ledger-late" || !match.NewUsage {
		t.Fatalf("verified late usage = %+v ok=%v", match, ok)
	}
}

func TestTombstonesExpireAndStayBounded(t *testing.T) {
	svc := newCaptureService()
	for i := range maxUsageTombstones + 50 {
		id := fmt.Sprintf("res-%d", i)
		trackBound(t, svc, id, testPrincipal, fmt.Sprintf("trace-%d", i), fmt.Sprintf("sel-%d", i))
		svc.CancelAuthCapture(id)
	}
	svc.authMu.Lock()
	size := len(svc.tombstones.selections)
	svc.authMu.Unlock()
	if size > maxUsageTombstones {
		t.Fatalf("tombstones = %d, want <= %d", size, maxUsageTombstones)
	}
	svc.authMu.Lock()
	for key := range svc.tombstones.selections {
		svc.tombstones.selections[key] = time.Now().Add(-time.Second)
	}
	svc.tombstones.lastPrune = time.Time{}
	svc.authMu.Unlock()
	svc.TrackBoundAuthCapture("res-new", testPrincipal, "trace-new", "model")
	svc.authMu.Lock()
	remaining := len(svc.tombstones.selections)
	svc.authMu.Unlock()
	if remaining != 0 {
		t.Fatalf("expired tombstones kept: %d", remaining)
	}
}

// TestConcurrentCapturesKeepTheirOwnUsage drives real reservations through
// reserve, bind, observe, settle and late backfill from many goroutines with no
// host stubs, interleaving foreign and replayed records.
func TestConcurrentCapturesKeepTheirOwnUsage(t *testing.T) {
	ctx := context.Background()
	svc := openTestService(t)
	defer svc.Close()
	if err := svc.Store().PutPricingRule(ctx, store.PricingRule{
		ID: "all", MatchKind: store.MatchGlob, Pattern: "*", Priority: 1, Enabled: true,
		Price: money.PricePerMTok{Input: 1_000_000, Output: 1_000_000},
	}); err != nil {
		t.Fatal(err)
	}
	key, _, err := svc.MintKey(ctx, BootstrapCallerID, "concurrent", 1_000_000_000, nil)
	if err != nil {
		t.Fatal(err)
	}
	other, _, err := svc.MintKey(ctx, BootstrapCallerID, "other", 1_000_000_000, nil)
	if err != nil {
		t.Fatal(err)
	}
	const workers = 24
	body := []byte(`{"model":"m","max_tokens":1,"messages":[{"role":"user","content":"hi"}]}`)
	errs := make(chan error, workers)
	var wg sync.WaitGroup
	for i := range workers {
		wg.Add(1)
		go func() {
			defer wg.Done()
			errs <- func() error {
				plan, err := svc.BuildReservePlan(ctx, "m", body)
				if err != nil {
					return err
				}
				reservation, err := svc.Reserve(ctx, key, plan, fmt.Sprintf("idem-%d", i))
				if err != nil {
					return err
				}
				trace, selection, request := fmt.Sprintf("trace-%d", i), fmt.Sprintf("sel-%d", i), fmt.Sprintf("req-%d", i)
				svc.TrackBoundAuthCapture(reservation.ID, key.Principal, trace, plan.Model)
				if !svc.BindSelection(reservation.ID, selection) {
					return fmt.Errorf("worker %d: selection not bound", i)
				}
				usage := money.TokenUsage{Input: int64(100 + i), Output: 1}
				obs := HostUsageObservation{Principal: key.Principal, SelectionID: selection, TraceID: trace, RequestID: request, Usage: usage, Model: "m", Auth: store.AuthIdentity{AuthID: fmt.Sprintf("auth-%d", i), Provider: "test"}}
				early := i%2 == 0
				if early {
					if _, ok := svc.ObserveHostUsage(obs); !ok {
						return fmt.Errorf("worker %d: early usage not matched", i)
					}
				}
				// Foreign and replayed noise races with the settlement.
				svc.ObserveHostUsage(HostUsageObservation{Principal: other.Principal, SelectionID: selection, TraceID: trace, RequestID: "foreign-" + request, Usage: money.TokenUsage{Input: 7777}})
				if err := svc.SettleFromUsage(ctx, reservation, plan, usageparse.Result{}, "openai", store.UsageMetrics{}); err != nil {
					return err
				}
				if !early {
					match, ok := svc.ObserveHostUsage(obs)
					if !ok || match.LedgerID == "" || !match.NewUsage {
						return fmt.Errorf("worker %d: late usage = %+v ok=%v", i, match, ok)
					}
					if err := svc.ApplyHostUsageRecord(ctx, match, usage, ""); err != nil {
						return err
					}
					if err := svc.Store().UpdateUsageAuth(ctx, match.LedgerID, obs.Auth); err != nil {
						return err
					}
				}
				if match, ok := svc.ObserveHostUsage(obs); ok {
					return fmt.Errorf("worker %d: replay matched %+v", i, match)
				}
				return nil
			}()
		}()
	}
	wg.Wait()
	close(errs)
	for err := range errs {
		if err != nil {
			t.Fatal(err)
		}
	}
	entries, err := svc.Store().ListUsage(ctx, store.UsageFilter{PluginKeyID: key.ID, Limit: 100})
	if err != nil || len(entries) != workers {
		t.Fatalf("ledger rows = %d err=%v", len(entries), err)
	}
	for _, entry := range entries {
		if entry.Usage.Input < 100 || entry.Usage.Input >= 100+workers || entry.Usage.Input == 7777 {
			t.Fatalf("ledger %s has foreign usage %+v", entry.ID, entry.Usage)
		}
		if want := fmt.Sprintf("auth-%d", entry.Usage.Input-100); entry.Auth.AuthID != want {
			t.Fatalf("ledger %s usage %d attributed to %q, want %q", entry.ID, entry.Usage.Input, entry.Auth.AuthID, want)
		}
	}
	svc.authMu.Lock()
	pending := len(svc.authPending)
	svc.authMu.Unlock()
	if pending != 0 {
		t.Fatalf("captures left pending: %d", pending)
	}
	held, err := svc.Store().GetPluginKey(ctx, key.ID)
	if err != nil || held.HeldAmountMicroUSD != 0 {
		t.Fatalf("held = %d err=%v", held.HeldAmountMicroUSD, err)
	}
}

func TestHeartbeatKeepsLongRequestCapture(t *testing.T) {
	for _, heartbeat := range []bool{true, false} {
		svc := openTestService(t)
		key, _, err := svc.MintKey(context.Background(), BootstrapCallerID, "long", 10_000_000_000, nil)
		if err != nil {
			t.Fatal(err)
		}
		plan, err := svc.BuildReservePlan(context.Background(), "model", nil)
		if err != nil {
			t.Fatal(err)
		}
		reservation, err := svc.Reserve(context.Background(), key, plan, "")
		if err != nil {
			t.Fatal(err)
		}
		svc.TrackBoundAuthCapture(reservation.ID, key.Principal, "trace-long", "model")
		svc.authMu.Lock()
		svc.authPending[reservation.ID].startedAt = time.Now().Add(-authPendingTTL - time.Minute)
		svc.authMu.Unlock()
		if heartbeat {
			if err := svc.TouchReservation(context.Background(), reservation.ID); err != nil {
				t.Fatal(err)
			}
		}
		_, ok := svc.ObserveHostUsage(observation(key.Principal, "", "trace-long", "u-long", money.TokenUsage{Input: 5}))
		if ok != heartbeat {
			t.Fatalf("heartbeat=%v matched=%v", heartbeat, ok)
		}
	}
}

func TestHeartbeatKeepsTheOrderOfRequests(t *testing.T) {
	f := newSettleFixture(t, "older")
	older := f.reservation.ID
	f.reserve("newer")
	newer := f.reservation.ID
	f.svc.authMu.Lock()
	f.svc.authPending[older].startedAt = time.Now().Add(-time.Minute)
	f.svc.authMu.Unlock()
	if err := f.svc.TouchReservation(context.Background(), older); err != nil {
		t.Fatal(err)
	}
	f.svc.authMu.Lock()
	defer f.svc.authMu.Unlock()
	f.svc.bindOldestUnattributedLocked(store.AuthIdentity{AuthID: "picked"})
	if !f.svc.authPending[older].hasAuth || f.svc.authPending[newer].hasAuth {
		t.Fatal("the heartbeat moved the older request behind the newer one")
	}
}

func TestFailedAttemptDoesNotReplaceBodyModel(t *testing.T) {
	svc := newCaptureService()
	trackBound(t, svc, "res-f", testPrincipal, "trace-f", "sel-f")
	svc.CaptureUpstreamResponseModel("res-f", "served")
	failed := observation(testPrincipal, "sel-f", "trace-f", "u-f", money.TokenUsage{})
	failed.Model, failed.Failed = "broken", true
	match, ok := svc.ObserveHostUsage(failed)
	if !ok || match.NewModel {
		t.Fatalf("match = %+v ok=%v", match, ok)
	}
	if got := svc.upstreamResponseModelForSettlement("res-f"); got != "served" {
		t.Fatalf("model = %q, want served", got)
	}
}
