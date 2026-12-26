package service

import (
	"cmp"
	"context"
	"database/sql"
	"errors"
	"fmt"
	"path/filepath"
	"testing"
	"time"

	"github.com/yuluo688/credit-manager/internal/config"
	"github.com/yuluo688/credit-manager/internal/money"
	"github.com/yuluo688/credit-manager/internal/store"
	"github.com/yuluo688/credit-manager/internal/usageparse"
)

type pricingFlow struct {
	t   *testing.T
	svc *Service
	key store.PluginKey
	seq int
	// images is the requested image count; zero means two.
	images int64
}

type keyLimits struct{ total, daily, weekly, monthly money.MicroUSD }

type pricingCall struct {
	id, suffix  string
	plan        ReservePlan
	reservation store.Reservation
}

var million = money.TokenUsage{Input: 1_000_000, Output: 1_000_000}

func newPricingFlow(t *testing.T, svc *Service, spec keyLimits) *pricingFlow {
	t.Helper()
	if svc == nil {
		svc = openTestService(t)
	}
	key, _, err := svc.MintKey(context.Background(), BootstrapCallerID, "flow", 1_000_000_000_000, nil)
	if err != nil {
		t.Fatal(err)
	}
	if spec != (keyLimits{}) {
		raw := rawDB(t, svc)
		if _, err := raw.Exec(`UPDATE plugin_keys SET quota_micro_usd=?, daily_quota_micro_usd=?, weekly_quota_micro_usd=?, monthly_quota_micro_usd=? WHERE id=?`,
			spec.total, spec.daily, spec.weekly, spec.monthly, key.ID); err != nil {
			t.Fatal(err)
		}
	}
	return &pricingFlow{t: t, svc: svc, key: key}
}

func rawDB(t *testing.T, svc *Service) *sql.DB {
	t.Helper()
	db, err := sql.Open("sqlite", "file:"+filepath.ToSlash(svc.Config().DatabasePath())+"?_pragma=busy_timeout(5000)&_pragma=foreign_keys(ON)")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = db.Close() })
	return db
}

func (f *pricingFlow) rule(id string, input, output money.MicroUSD, mutate ...func(*store.PricingRule)) {
	f.t.Helper()
	rule := store.PricingRule{ID: id, MatchKind: store.MatchExact, Pattern: id, Priority: 10, Enabled: true,
		Price: money.PricePerMTok{Input: input, Output: output}}
	for _, m := range mutate {
		m(&rule)
	}
	// Versions are separated by their millisecond timestamps.
	time.Sleep(2 * time.Millisecond)
	if err := f.svc.Store().PutPricingRule(context.Background(), rule); err != nil {
		f.t.Fatal(err)
	}
	time.Sleep(2 * time.Millisecond)
}

func (f *pricingFlow) deleteRule(id string) {
	f.t.Helper()
	time.Sleep(2 * time.Millisecond)
	if err := f.svc.Store().DeletePricingRule(context.Background(), id); err != nil {
		f.t.Fatal(err)
	}
	time.Sleep(2 * time.Millisecond)
}

func (f *pricingFlow) reserve(model string) (pricingCall, error) {
	ctx := context.Background()
	f.seq++
	suffix := fmt.Sprintf("%s-%d", f.key.ID, f.seq)
	body := []byte(fmt.Sprintf(`{"model":%q,"max_tokens":1000,"n":%d,"messages":[{"role":"user","content":"hi"}]}`, model, cmp.Or(f.images, 2)))
	plan, err := f.svc.BuildReservePlan(ctx, model, body)
	if err != nil {
		return pricingCall{}, err
	}
	reservation, err := f.svc.Reserve(ctx, f.key, plan, "idem-"+suffix)
	if err != nil {
		return pricingCall{}, err
	}
	f.svc.TrackBoundAuthCapture(reservation.ID, f.key.Principal, "trace-"+suffix, plan.Model)
	f.svc.BindSelection(reservation.ID, "sel-"+suffix)
	return pricingCall{id: reservation.ID, suffix: suffix, plan: plan, reservation: reservation}, nil
}

func (f *pricingFlow) mustReserve(model string) pricingCall {
	f.t.Helper()
	call, err := f.reserve(model)
	if err != nil {
		f.t.Fatal(err)
	}
	return call
}

func (f *pricingFlow) observe(call pricingCall, attempt, backend string, usage money.TokenUsage, failed bool) (HostUsageMatch, bool) {
	return f.svc.ObserveHostUsage(HostUsageObservation{
		Principal: f.key.Principal, SelectionID: "sel-" + call.suffix, TraceID: "trace-" + call.suffix,
		RequestID: "req-" + call.suffix + attempt, Usage: usage, Model: backend, Failed: failed,
		Auth: store.AuthIdentity{AuthID: "a", Provider: "claude"},
	})
}

func (f *pricingFlow) settle(call pricingCall, parsed usageparse.Result) {
	f.t.Helper()
	if err := f.svc.SettleFromUsage(context.Background(), call.reservation, call.plan, parsed, "openai", store.UsageMetrics{}); err != nil {
		f.t.Fatal(err)
	}
}

// late mirrors the plugin's usage handler for a record that arrives after settlement.
func (f *pricingFlow) late(call pricingCall, attempt, backend string, usage money.TokenUsage) {
	f.t.Helper()
	ctx := context.Background()
	match, ok := f.observe(call, attempt, backend, usage, false)
	if !ok || match.LedgerID == "" {
		f.t.Fatalf("late record not matched: %+v %v", match, ok)
	}
	if match.NewModel {
		if err := f.svc.CorrectUpstreamModel(ctx, match.LedgerID, backend); err != nil {
			f.t.Fatal(err)
		}
	}
	if match.NewUsage {
		if err := f.svc.ApplyHostUsageRecord(ctx, match.LedgerID, usage, ""); err != nil {
			f.t.Fatal(err)
		}
	}
}

func (f *pricingFlow) entry(call pricingCall) store.UsageEntry {
	f.t.Helper()
	entries, err := f.svc.Store().ListUsage(context.Background(), store.UsageFilter{PluginKeyID: f.key.ID, Limit: 500})
	if err != nil {
		f.t.Fatal(err)
	}
	for _, entry := range entries {
		if entry.ReservationID == call.id {
			return entry
		}
	}
	f.t.Fatalf("no ledger row for %s", call.id)
	return store.UsageEntry{}
}

func (f *pricingFlow) run(model, backend string, usage money.TokenUsage) store.UsageEntry {
	f.t.Helper()
	call := f.mustReserve(model)
	f.observe(call, "", backend, usage, false)
	f.settle(call, usageparse.Result{})
	return f.entry(call)
}

func (f *pricingFlow) check(entry store.UsageEntry, cost money.MicroUSD, ruleID, basis string) {
	f.t.Helper()
	gotRule, gotBasis := "", ""
	if entry.PricingRuleID != nil {
		gotRule = *entry.PricingRuleID
	}
	if entry.PricingBasis != nil {
		gotBasis = *entry.PricingBasis
	}
	if entry.CostMicroUSD != cost || gotRule != ruleID || gotBasis != basis {
		f.t.Fatalf("cost=%d rule=%q basis=%q, want cost=%d rule=%q basis=%q", entry.CostMicroUSD, gotRule, gotBasis, cost, ruleID, basis)
	}
}

func (f *pricingFlow) spend() (settled, held money.MicroUSD) {
	f.t.Helper()
	key, err := f.svc.Store().GetPluginKey(context.Background(), f.key.ID)
	if err != nil {
		f.t.Fatal(err)
	}
	return key.SettledSpendMicroUSD, key.HeldAmountMicroUSD
}

func TestBackendPricingSelectsRule(t *testing.T) {
	f := newPricingFlow(t, nil, keyLimits{})
	f.rule("real", 4, 20)
	f.rule("named", 8, 40)
	f.rule("off", 2, 3, func(r *store.PricingRule) { r.Enabled = false })
	f.rule("off-free", 0, 0, func(r *store.PricingRule) { r.Enabled = false })

	f.check(f.run("named", "real", million), 48, "named", "requested")
	f.check(f.run("alias", "real", million), 24, "real", "backend")
	f.check(f.run("alias", "off", million), 5, "off", "backend")
	f.check(f.run("alias", "off-free", million), 0, BootstrapPricingRuleID, "none")
	f.check(f.run("alias", "nobody", million), 0, BootstrapPricingRuleID, "none")
	f.check(f.run("alias", "", million), 0, BootstrapPricingRuleID, "none")
}

func TestBackendPricingRuleChangesBetweenReserveSettleAndCorrection(t *testing.T) {
	f := newPricingFlow(t, nil, keyLimits{})
	f.rule("real", 4, 20)

	// Deleted between reserve and settle: the price of the reservation applies.
	call := f.mustReserve("alias")
	f.deleteRule("real")
	f.observe(call, "", "real", million, false)
	f.settle(call, usageparse.Result{})
	f.check(f.entry(call), 24, "", "backend")

	// Edited, then deleted, between settlement and the late host record.
	f.rule("real", 4, 20)
	edited := f.mustReserve("alias")
	f.observe(edited, "", "real", money.TokenUsage{}, false)
	f.settle(edited, usageparse.Result{})
	before := f.entry(edited)
	f.rule("real", 400, 2000)
	if after := f.entry(edited); after.CostMicroUSD != before.CostMicroUSD {
		t.Fatalf("rule change altered a row: %d -> %d", before.CostMicroUSD, after.CostMicroUSD)
	}
	f.late(edited, "-final", "real", million)
	f.check(f.entry(edited), 24, "real", "backend")

	settledBefore, _ := f.spend()
	f.deleteRule("real")
	if settledAfter, _ := f.spend(); settledAfter != settledBefore {
		t.Fatalf("rule deletion altered the counter: %d -> %d", settledBefore, settledAfter)
	}
}

func TestBackendPricingLateCorrections(t *testing.T) {
	f := newPricingFlow(t, nil, keyLimits{})
	f.rule("first", 1, 1)
	f.rule("second", 4, 20)

	// A later record changes the backend of a row that already has tokens.
	call := f.mustReserve("alias")
	f.settle(call, usageparse.Result{Found: true, Source: "openai", Usage: million})
	f.check(f.entry(call), 0, BootstrapPricingRuleID, "none")
	f.late(call, "-a", "second", money.TokenUsage{})
	f.check(f.entry(call), 24, "second", "backend")
	if settled, _ := f.spend(); settled != 24 {
		t.Fatalf("settled = %d", settled)
	}
}

func TestBackendPricingRowBeforeInstallKeepsRequestedName(t *testing.T) {
	f := newPricingFlow(t, nil, keyLimits{})
	f.rule("real", 4, 20)
	f.rule("named", 8, 40)
	alias := f.mustReserve("alias")
	named := f.mustReserve("named")
	f.observe(alias, "", "real", money.TokenUsage{}, false)
	f.settle(alias, usageparse.Result{})
	f.observe(named, "", "real", money.TokenUsage{}, false)
	f.settle(named, usageparse.Result{})
	raw := rawDB(t, f.svc)
	if _, err := raw.Exec(`UPDATE schema_migrations SET applied_at_unix_ms=? WHERE version=37`, time.Now().Add(time.Hour).UnixMilli()); err != nil {
		t.Fatal(err)
	}
	if _, err := raw.Exec(`UPDATE usage_ledger SET pricing_basis=NULL,
		pricing_rule_id=CASE model WHEN 'alias' THEN 'bootstrap-all-models' ELSE pricing_rule_id END`); err != nil {
		t.Fatal(err)
	}
	f.late(alias, "-a", "real", million)
	f.late(named, "-a", "real", million)
	f.check(f.entry(alias), 0, BootstrapPricingRuleID, "")
	f.check(f.entry(named), 48, "named", "")
}

func TestBackendPricingFailedAttemptDoesNotReplaceBodyModel(t *testing.T) {
	f := newPricingFlow(t, nil, keyLimits{})
	f.rule("real", 4, 20)
	f.rule("broken", 400, 2000)
	call := f.mustReserve("alias")
	f.observe(call, "-failed", "broken", money.TokenUsage{}, true)
	f.svc.CaptureUpstreamResponseModel(call.id, "real")
	f.settle(call, usageparse.Result{Found: true, Source: "openai", Usage: million})
	f.check(f.entry(call), 24, "real", "backend")
}

func TestBackendPricingHold(t *testing.T) {
	f := newPricingFlow(t, nil, keyLimits{})
	f.rule("cheap", 1_000_000, 1_000_000)
	f.rule("dear", 5_000_000, 50_000_000)
	f.rule("picture", 0, 0, func(r *store.PricingRule) {
		r.Price = money.PricePerMTok{BillingMode: money.BillingPerImage, PerImage: 7_000_000}
	})

	f.run("alias", "cheap", million)
	f.run("alias", "dear", million)
	f.run("alias", "nobody", million)
	f.run("painter", "picture", money.TokenUsage{Input: 1, Output: 1})

	// A new service drops the per-name cache of recent backends.
	f.svc.resetRecentBackends()
	held := f.mustReserve("alias")
	want := money.MicroUSD(held.plan.InputEstimate*5 + held.plan.OutputEstimate*50)
	if held.plan.Amount != want || held.reservation.HeldMicroUSD != want {
		t.Fatalf("hold = %d, want %d", held.plan.Amount, want)
	}
	if got := f.mustReserve("painter").plan.Amount; got != 14_000_000 {
		t.Fatalf("per-image hold = %d", got)
	}
	if got := f.mustReserve("never-seen").plan.Amount; got != 0 {
		t.Fatalf("hold without history = %d", got)
	}
}

func TestBackendPricingPerImage(t *testing.T) {
	f := newPricingFlow(t, nil, keyLimits{})
	f.rule("picture", 0, 0, func(r *store.PricingRule) {
		r.Price = money.PricePerMTok{BillingMode: money.BillingPerImage, PerImage: 7}
	})
	call := f.mustReserve("alias")
	f.observe(call, "", "picture", money.TokenUsage{}, false)
	f.settle(call, usageparse.Result{})
	f.check(f.entry(call), 14, "picture", "backend")

	// The backend is only named after settlement: the image count survives.
	late := f.mustReserve("alias")
	f.settle(late, usageparse.Result{})
	f.late(late, "-a", "picture", money.TokenUsage{})
	f.check(f.entry(late), 14, "picture", "backend")
}

func TestBackendPricingLimitsCountParallelAliasHolds(t *testing.T) {
	seed := func(spec keyLimits) *pricingFlow {
		f := newPricingFlow(t, nil, spec)
		f.rule("dear", 0, 1_000_000_000)
		// History from another key so this key starts with no spend.
		newPricingFlow(t, f.svc, keyLimits{}).run("alias", "dear", million)
		f.svc.resetRecentBackends()
		return f
	}
	// Each hold is 1000 output tokens at $1000 per million = $1.
	const quota = 2_500_000
	for name, tc := range map[string]struct {
		spec keyLimits
		want error
	}{
		"daily":   {keyLimits{daily: quota}, store.ErrDailyQuotaExceeded},
		"weekly":  {keyLimits{weekly: quota}, store.ErrWeeklyQuotaExceeded},
		"monthly": {keyLimits{monthly: quota}, store.ErrMonthlyQuotaExceeded},
		"total":   {keyLimits{total: quota}, store.ErrInsufficientQuota},
	} {
		t.Run(name, func(t *testing.T) {
			f := seed(tc.spec)
			f.mustReserve("alias")
			f.mustReserve("alias")
			if _, err := f.reserve("alias"); !errors.Is(err, tc.want) {
				t.Fatalf("third parallel request: %v, want %v", err, tc.want)
			}
		})
	}
}

func TestBackendPricingAllowPolicyAdmitsAndPricesBackend(t *testing.T) {
	svc := openServiceWithConfig(t, func(cfg *config.Config) { cfg.Pricing.UnknownPolicy = config.UnknownPricingAllow })
	if err := svc.Store().DeletePricingRule(context.Background(), BootstrapPricingRuleID); err != nil {
		t.Fatal(err)
	}
	f := newPricingFlow(t, svc, keyLimits{})
	f.rule("real", 4, 20)
	f.check(f.run("alias", "real", million), 24, "real", "backend")
	f.check(f.run("alias", "nobody", million), 0, "", "none")
}

func TestBackendPricingModelArrivingInTheSettlementGap(t *testing.T) {
	f := newPricingFlow(t, nil, keyLimits{})
	f.rule("real", 4, 20)
	call := f.mustReserve("alias")
	withSettleHooks(t, settleTestHooks{beforeCommit: func(string) { f.observe(call, "", "real", million, false) }})
	f.settle(call, usageparse.Result{Found: true, Source: "openai", Usage: money.TokenUsage{Input: 1, Output: 1}})
	f.check(f.entry(call), 24, "real", "backend")
}
