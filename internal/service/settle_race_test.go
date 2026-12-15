package service

import (
	"context"
	"fmt"
	"sync"
	"testing"

	"github.com/yuluo688/credit-manager/internal/money"
	"github.com/yuluo688/credit-manager/internal/store"
	"github.com/yuluo688/credit-manager/internal/usageparse"
)

type settleFixture struct {
	t           *testing.T
	svc         *Service
	key         store.PluginKey
	plan        ReservePlan
	reservation store.Reservation
}

func newSettleFixture(t *testing.T, suffix string) *settleFixture {
	t.Helper()
	ctx := context.Background()
	svc := openTestService(t)
	t.Cleanup(func() { _ = svc.Close() })
	if err := svc.Store().PutPricingRule(ctx, store.PricingRule{
		ID: "all", MatchKind: store.MatchGlob, Pattern: "*", Priority: 1, Enabled: true,
		Price: money.PricePerMTok{Input: 1_000_000, Output: 1_000_000},
	}); err != nil {
		t.Fatal(err)
	}
	key, _, err := svc.MintKey(ctx, BootstrapCallerID, "settle-"+suffix, 1_000_000_000, nil)
	if err != nil {
		t.Fatal(err)
	}
	f := &settleFixture{t: t, svc: svc, key: key}
	f.reserve(suffix)
	return f
}

func (f *settleFixture) reserve(suffix string) {
	f.t.Helper()
	ctx := context.Background()
	plan, err := f.svc.BuildReservePlan(ctx, "m", []byte(`{"model":"m","max_tokens":1,"messages":[{"role":"user","content":"hi"}]}`))
	if err != nil {
		f.t.Fatal(err)
	}
	reservation, err := f.svc.Reserve(ctx, f.key, plan, "idem-"+suffix)
	if err != nil {
		f.t.Fatal(err)
	}
	f.svc.TrackBoundAuthCapture(reservation.ID, f.key.Principal, "trace-"+suffix, plan.Model)
	if !f.svc.BindSelection(reservation.ID, "sel-"+suffix) {
		f.t.Fatal("selection not bound")
	}
	f.plan, f.reservation = plan, reservation
}

func (f *settleFixture) hostUsage(suffix string, input int64) HostUsageObservation {
	return HostUsageObservation{
		Principal: f.key.Principal, SelectionID: "sel-" + suffix, TraceID: "trace-" + suffix, RequestID: "req-" + suffix,
		Usage: money.TokenUsage{Input: input, Output: 5}, Model: "upstream", ExecutorType: "TestExecutor",
		Auth: store.AuthIdentity{AuthID: "auth-" + suffix, Provider: "test"},
	}
}

// deliver mirrors the plugin's usage handler: apply what a match contributed
// to the ledger row once the row exists.
func (f *settleFixture) deliver(obs HostUsageObservation) {
	f.t.Helper()
	ctx := context.Background()
	match, ok := f.svc.ObserveHostUsage(obs)
	if !ok || match.LedgerID == "" {
		return
	}
	if match.NewModel {
		_ = f.svc.Store().UpdateUsageUpstreamResponseModel(ctx, match.LedgerID, obs.Model)
	}
	if match.NewAuth {
		_ = f.svc.Store().UpdateUsageAuth(ctx, match.LedgerID, obs.Auth)
	}
	if match.NewExecutor {
		_ = f.svc.Store().UpdateUsageExecutor(ctx, match.LedgerID, obs.ExecutorType)
	}
	if match.NewUsage {
		if err := f.svc.ApplyHostUsageRecord(ctx, match.LedgerID, obs.Usage, obs.ServiceTier); err != nil {
			f.t.Fatal(err)
		}
	}
}

func (f *settleFixture) entry() store.UsageEntry {
	f.t.Helper()
	entries, err := f.svc.Store().ListUsage(context.Background(), store.UsageFilter{PluginKeyID: f.key.ID, Limit: 100})
	if err != nil {
		f.t.Fatal(err)
	}
	for _, entry := range entries {
		if entry.ReservationID == f.reservation.ID {
			return entry
		}
	}
	f.t.Fatalf("no ledger row for %s", f.reservation.ID)
	return store.UsageEntry{}
}

func (f *settleFixture) assertHostUsageWon(obs HostUsageObservation) {
	f.t.Helper()
	entry := f.entry()
	wantCost := money.MicroUSD(obs.Usage.Input + obs.Usage.Output)
	if entry.Usage.Input != obs.Usage.Input || entry.Usage.Output != obs.Usage.Output || entry.CostMicroUSD != wantCost {
		f.t.Fatalf("host usage was lost: usage=%+v cost=%d, want input %d cost %d", entry.Usage, entry.CostMicroUSD, obs.Usage.Input, wantCost)
	}
	if entry.Auth.AuthID != obs.Auth.AuthID || entry.ExecutorType != obs.ExecutorType || entry.UpstreamResponseModel != obs.Model {
		f.t.Fatalf("host metadata was lost: %+v", entry)
	}
	key, err := f.svc.Store().GetPluginKey(context.Background(), f.key.ID)
	if err != nil || key.HeldAmountMicroUSD != 0 {
		f.t.Fatalf("held = %d err=%v", key.HeldAmountMicroUSD, err)
	}
}

func withSettleHooks(t *testing.T, hooks settleTestHooks) {
	t.Helper()
	old := settleHooks
	settleHooks = hooks
	t.Cleanup(func() { settleHooks = old })
}

func (f *settleFixture) settleParsed() error {
	return f.svc.SettleFromUsage(context.Background(), f.reservation, f.plan,
		usageparse.Result{Found: true, Source: "openai", Usage: money.TokenUsage{Input: 1, Output: 1}}, "openai", store.UsageMetrics{})
}

func TestUsageInTheGapBeforeLedgerCommitIsNotLost(t *testing.T) {
	f := newSettleFixture(t, "gap")
	obs := f.hostUsage("gap", 500)
	withSettleHooks(t, settleTestHooks{beforeCommit: func(reservationID string) {
		if reservationID == f.reservation.ID {
			f.deliver(obs)
		}
	}})
	if err := f.settleParsed(); err != nil {
		t.Fatal(err)
	}
	f.assertHostUsageWon(obs)
	f.svc.authMu.Lock()
	_, left := f.svc.authPending[f.reservation.ID]
	f.svc.authMu.Unlock()
	if left {
		t.Fatal("capture was not retired after the correction")
	}
}

func TestUsageBetweenHostUsageCheckAndPublicationIsNotLost(t *testing.T) {
	f := newSettleFixture(t, "pre")
	obs := f.hostUsage("pre", 700)
	withSettleHooks(t, settleTestHooks{beforePrepare: func(reservationID string) {
		if reservationID == f.reservation.ID {
			f.deliver(obs)
		}
	}})
	if err := f.settleParsed(); err != nil {
		t.Fatal(err)
	}
	f.assertHostUsageWon(obs)
}

func TestUsageInTheGapOfAZeroCostAttemptIsNotLost(t *testing.T) {
	f := newSettleFixture(t, "zero")
	obs := f.hostUsage("zero", 300)
	withSettleHooks(t, settleTestHooks{beforeCommit: func(reservationID string) {
		if reservationID == f.reservation.ID {
			f.deliver(obs)
		}
	}})
	if err := f.svc.SettleZeroCostAttempt(context.Background(), f.reservation, "m", AttemptMetrics("failed"), SourceAttemptFailed, "upstream_error"); err != nil {
		t.Fatal(err)
	}
	f.assertHostUsageWon(obs)
}

func TestFailedSettlementRollsBackTheHandoff(t *testing.T) {
	f := newSettleFixture(t, "fail")
	if _, err := f.svc.Store().Release(context.Background(), f.reservation.ID, "test"); err != nil {
		t.Fatal(err)
	}
	if err := f.settleParsed(); err == nil {
		t.Fatal("settling a released reservation must fail")
	}
	f.svc.authMu.Lock()
	pending := f.svc.authPending[f.reservation.ID]
	settling := pending != nil && pending.settling
	published := pending != nil && pending.ledgerID != ""
	f.svc.authMu.Unlock()
	if settling || published {
		t.Fatalf("failed settlement left the handoff open: settling=%v ledger published=%v", settling, published)
	}
	if match, ok := f.svc.ObserveHostUsage(f.hostUsage("fail", 9)); !ok || match.LedgerID != "" || !match.NewUsage {
		t.Fatalf("capture unusable after failed settle: %+v ok=%v", match, ok)
	}
}

func TestSettlementRacingWithUsageEndsWithHostUsageExactlyOnce(t *testing.T) {
	const rounds = 24
	f := newSettleFixture(t, "race-0")
	fixtures := []*settleFixture{f}
	for i := 1; i < rounds; i++ {
		next := &settleFixture{t: t, svc: f.svc, key: f.key}
		next.reserve(fmt.Sprintf("race-%d", i))
		fixtures = append(fixtures, next)
	}
	var wg sync.WaitGroup
	start := make(chan struct{})
	for i, fixture := range fixtures {
		obs := fixture.hostUsage(fmt.Sprintf("race-%d", i), int64(1000+i))
		wg.Add(2)
		go func() {
			defer wg.Done()
			<-start
			if err := fixture.settleParsed(); err != nil {
				t.Error(err)
			}
		}()
		go func() {
			defer wg.Done()
			<-start
			fixture.deliver(obs)
			fixture.deliver(obs)
		}()
	}
	close(start)
	wg.Wait()
	for i, fixture := range fixtures {
		fixture.assertHostUsageWon(fixture.hostUsage(fmt.Sprintf("race-%d", i), int64(1000+i)))
	}
	key, err := f.svc.Store().GetPluginKey(context.Background(), f.key.ID)
	var want int64
	for i := range fixtures {
		want += int64(1000 + i + 5)
	}
	if err != nil || int64(key.SettledSpendMicroUSD) != want {
		t.Fatalf("settled spend = %d, want %d (err=%v)", key.SettledSpendMicroUSD, want, err)
	}
}
