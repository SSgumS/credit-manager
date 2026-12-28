package service

import (
	"cmp"
	"context"
	"database/sql"
	"errors"
	"fmt"
	"path/filepath"
	"sync"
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
	if err := f.svc.Store().PutPricingRule(context.Background(), rule); err != nil {
		f.t.Fatal(err)
	}
}

func (f *pricingFlow) deleteRule(id string) {
	f.t.Helper()
	if err := f.svc.Store().DeletePricingRule(context.Background(), id); err != nil {
		f.t.Fatal(err)
	}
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

func (f *pricingFlow) settleAttempt(call pricingCall) {
	f.t.Helper()
	if err := f.svc.SettleZeroCostAttempt(context.Background(), call.reservation, call.plan, AttemptMetrics("failed"), SourceAttemptFailed, "upstream_error"); err != nil {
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
		if err := f.svc.CorrectUpstreamModel(ctx, match, backend); err != nil {
			f.t.Fatal(err)
		}
	}
	if match.NewUsage {
		if err := f.svc.ApplyHostUsageRecord(ctx, match, usage, ""); err != nil {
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

func (f *pricingFlow) check(entry store.UsageEntry, cost money.MicroUSD, ruleID string) {
	f.t.Helper()
	gotRule := ""
	if entry.PricingRuleID != nil {
		gotRule = *entry.PricingRuleID
	}
	if entry.CostMicroUSD != cost || gotRule != ruleID {
		f.t.Fatalf("cost=%d rule=%q, want cost=%d rule=%q", entry.CostMicroUSD, gotRule, cost, ruleID)
	}
}

func (f *pricingFlow) checkBasis(entry store.UsageEntry, basis string) {
	f.t.Helper()
	got := ""
	if entry.PricingBasis != nil {
		got = *entry.PricingBasis
	}
	if got != basis {
		f.t.Fatalf("basis = %q, want %q", got, basis)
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

func TestUpstreamPricingSelectsRule(t *testing.T) {
	f := newPricingFlow(t, nil, keyLimits{})
	f.rule("real", 4, 20)
	f.rule("named", 8, 40)
	f.rule("off", 2, 3, func(r *store.PricingRule) { r.Enabled = false })
	f.rule("off-free", 0, 0, func(r *store.PricingRule) { r.Enabled = false })

	f.check(f.run("named", "real", million), 48, "named")
	f.check(f.run("alias", "real", million), 24, "real")
	f.check(f.run("alias", "off", million), 5, "off")
	f.check(f.run("alias", "off-free", million), 0, BootstrapPricingRuleID)
	f.check(f.run("alias", "nobody", million), 0, BootstrapPricingRuleID)
	f.check(f.run("alias", "", million), 0, BootstrapPricingRuleID)
}

func TestUpstreamPricingRuleChangesBetweenReserveSettleAndCorrection(t *testing.T) {
	f := newPricingFlow(t, nil, keyLimits{})
	f.rule("real", 4, 20)

	// Deleted between reserve and settle: the price of the reservation applies.
	call := f.mustReserve("alias")
	f.deleteRule("real")
	f.observe(call, "", "real", million, false)
	f.settle(call, usageparse.Result{})
	f.check(f.entry(call), 24, "")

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
	f.check(f.entry(edited), 24, "real")

	settledBefore, _ := f.spend()
	f.deleteRule("real")
	if settledAfter, _ := f.spend(); settledAfter != settledBefore {
		t.Fatalf("rule deletion altered the counter: %d -> %d", settledBefore, settledAfter)
	}
}

func TestUpstreamPricingLateCorrections(t *testing.T) {
	f := newPricingFlow(t, nil, keyLimits{})
	f.rule("first", 1, 1)
	f.rule("second", 4, 20)

	// A later record changes the backend of a row that already has tokens.
	call := f.mustReserve("alias")
	f.settle(call, usageparse.Result{Found: true, Source: "openai", Usage: million})
	f.check(f.entry(call), 0, BootstrapPricingRuleID)
	f.late(call, "-a", "second", money.TokenUsage{})
	f.check(f.entry(call), 24, "second")
	if settled, _ := f.spend(); settled != 24 {
		t.Fatalf("settled = %d", settled)
	}
}

func TestUpstreamPricingFailedAttemptDoesNotReplaceBodyModel(t *testing.T) {
	f := newPricingFlow(t, nil, keyLimits{})
	f.rule("real", 4, 20)
	f.rule("broken", 400, 2000)
	call := f.mustReserve("alias")
	f.observe(call, "-failed", "broken", money.TokenUsage{}, true)
	f.svc.CaptureUpstreamResponseModel(call.id, "real")
	f.settle(call, usageparse.Result{Found: true, Source: "openai", Usage: million})
	f.check(f.entry(call), 24, "real")
}

func TestUpstreamPricingHold(t *testing.T) {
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
	f.svc.upstreams = nil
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

func TestUpstreamPricingPerImage(t *testing.T) {
	f := newPricingFlow(t, nil, keyLimits{})
	f.rule("picture", 0, 0, func(r *store.PricingRule) {
		r.Price = money.PricePerMTok{BillingMode: money.BillingPerImage, PerImage: 7}
	})
	call := f.mustReserve("alias")
	f.observe(call, "", "picture", money.TokenUsage{}, false)
	f.settle(call, usageparse.Result{})
	f.check(f.entry(call), 14, "picture")

	// The backend is only named after settlement: the image count survives.
	late := f.mustReserve("alias")
	f.settle(late, usageparse.Result{})
	f.late(late, "-a", "picture", money.TokenUsage{})
	f.check(f.entry(late), 14, "picture")
}

func TestUpstreamPricingLimitsCountParallelAliasHolds(t *testing.T) {
	seed := func(spec keyLimits) *pricingFlow {
		f := newPricingFlow(t, nil, spec)
		f.rule("dear", 0, 1_000_000_000)
		// History from another key so this key starts with no spend.
		newPricingFlow(t, f.svc, keyLimits{}).run("alias", "dear", million)
		f.svc.upstreams = nil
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

func TestUpstreamPricingAllowPolicyAdmitsAndPricesBackend(t *testing.T) {
	svc := openServiceWithConfig(t, func(cfg *config.Config) {
		cfg.Pricing.UnknownPolicy = config.UnknownPricingAllow
	})
	if err := svc.Store().DeletePricingRule(context.Background(), BootstrapPricingRuleID); err != nil {
		t.Fatal(err)
	}
	f := newPricingFlow(t, svc, keyLimits{})
	f.rule("real", 4, 20)
	f.check(f.run("alias", "real", million), 24, "real")
	f.check(f.run("alias", "nobody", million), 0, "")
}

func TestUpstreamPricingModelArrivingInTheSettlementGap(t *testing.T) {
	f := newPricingFlow(t, nil, keyLimits{})
	f.rule("real", 4, 20)
	call := f.mustReserve("alias")
	withSettleHooks(t, settleTestHooks{beforeCommit: func(string) { f.observe(call, "", "real", million, false) }})
	f.settle(call, usageparse.Result{Found: true, Source: "openai", Usage: money.TokenUsage{Input: 1, Output: 1}})
	f.check(f.entry(call), 24, "real")
}

// CPA can fail a request and still report its tokens. The failed attempt is
// priced by the serving model whether that usage arrives before or after the
// settlement.
func TestUpstreamPricingFailedAttemptPricesUsageByServingModel(t *testing.T) {
	t.Run("usage before settlement", func(t *testing.T) {
		f := newPricingFlow(t, nil, keyLimits{})
		f.rule("real", 4, 20)
		call := f.mustReserve("alias")
		f.observe(call, "-failed", "real", million, false)
		f.settleAttempt(call)
		f.check(f.entry(call), 24, "real")
		f.checkBasis(f.entry(call), store.BasisUpstream)
	})
	t.Run("usage after settlement", func(t *testing.T) {
		f := newPricingFlow(t, nil, keyLimits{})
		f.rule("real", 4, 20)
		call := f.mustReserve("alias")
		f.settleAttempt(call)
		f.late(call, "-late", "real", million)
		f.check(f.entry(call), 24, "real")
		f.checkBasis(f.entry(call), store.BasisUpstream)
	})
}

// A failed attempt with no tokens stays free, even when its serving model is
// priced per image.
func TestUpstreamPricingFailedAttemptWithoutUsageIsFree(t *testing.T) {
	newFlow := func(t *testing.T) *pricingFlow {
		f := newPricingFlow(t, nil, keyLimits{})
		f.rule("picture", 0, 0, func(r *store.PricingRule) {
			r.Price = money.PricePerMTok{BillingMode: money.BillingPerImage, PerImage: 7}
		})
		return f
	}
	t.Run("model known at settlement", func(t *testing.T) {
		f := newFlow(t)
		call := f.mustReserve("alias")
		f.svc.CaptureUpstreamResponseModel(call.id, "picture")
		f.settleAttempt(call)
		f.check(f.entry(call), 0, "picture")
		f.checkBasis(f.entry(call), store.BasisUpstream)
	})
	t.Run("model corrected after settlement", func(t *testing.T) {
		f := newFlow(t)
		call := f.mustReserve("alias")
		f.settleAttempt(call)
		f.late(call, "-late", "picture", money.TokenUsage{})
		f.check(f.entry(call), 0, "picture")
		f.checkBasis(f.entry(call), store.BasisUpstream)
	})
}

func ageCapture(svc *Service, reservationID string, by time.Duration) {
	svc.authMu.Lock()
	defer svc.authMu.Unlock()
	if pending := svc.authPending[reservationID]; pending != nil {
		pending.startedAt = pending.startedAt.Add(-by)
	}
}

// A heartbeating request outlives the capture TTL, and its price still needs
// the backend the capture holds.
func TestUpstreamPricingCaptureLivesAsLongAsItsReservation(t *testing.T) {
	f := newPricingFlow(t, nil, keyLimits{})
	f.rule("real", 4, 20)
	call := f.mustReserve("alias")
	f.observe(call, "", "real", million, false)
	ageCapture(f.svc, call.id, authPendingTTL+time.Minute)
	if err := f.svc.TouchReservation(context.Background(), call.id); err != nil {
		t.Fatal(err)
	}
	f.mustReserve("other") // any other request prunes expired captures
	f.settle(call, usageparse.Result{})
	f.check(f.entry(call), 24, "real")
}

func TestUpstreamPricingEmptyHistoryIsNotCached(t *testing.T) {
	f := newPricingFlow(t, nil, keyLimits{})
	f.rule("dear", 0, 1_000_000_000)
	first := f.mustReserve("alias")
	f.observe(first, "", "dear", million, false)
	f.settle(first, usageparse.Result{})
	if got := f.mustReserve("alias").plan.Amount; got != 1_000_000 {
		t.Fatalf("hold = %d", got)
	}
}

// A $0 rule of its own keeps a name free, whatever serves it.
func TestUpstreamPricingZeroRuleKeepsANameFree(t *testing.T) {
	f := newPricingFlow(t, nil, keyLimits{})
	f.rule("real", 4, 20)
	f.rule("free", 0, 0)
	f.check(f.run("free", "real", million), 0, "free")
	if got := f.mustReserve("free").plan.Amount; got != 0 {
		t.Fatalf("hold = %d", got)
	}
}

func TestUpstreamPricingResolutionTable(t *testing.T) {
	rule := func(id string, kind store.MatchKind, pattern string, price money.PricePerMTok, tiers ...money.PriceTier) []store.PricingRule {
		return []store.PricingRule{{ID: id, MatchKind: kind, Pattern: pattern, Priority: 10, Enabled: true, Price: price, Tiers: tiers}}
	}
	base := money.PricePerMTok{Input: 4, Output: 20}
	million := money.TokenUsage{Input: 1_000_000, Output: 1_000_000}
	cases := []struct {
		name        string
		rules       []store.PricingRule
		upstream    string
		serviceTier string
		defaultCard *money.PricePerMTok
		usage       money.TokenUsage
		wantCost    money.MicroUSD
		wantRule    string
		wantBasis   string
	}{
		{
			name:     "serving model's own rule",
			rules:    rule("real", store.MatchExact, "real", base),
			upstream: "real", usage: million, wantCost: 24, wantRule: "real", wantBasis: store.BasisUpstream,
		},
		{
			name: "context tier reached",
			rules: rule("real", store.MatchExact, "real", base,
				money.PriceTier{Kind: money.PriceTierContext, Threshold: 500_000, Price: money.PricePerMTok{Input: 8, Output: 40}}),
			upstream: "real", usage: million, wantCost: 48, wantRule: "real", wantBasis: store.BasisUpstream,
		},
		{
			name: "context tier not reached",
			rules: rule("real", store.MatchExact, "real", base,
				money.PriceTier{Kind: money.PriceTierContext, Threshold: 2_000_000, Price: money.PricePerMTok{Input: 8, Output: 40}}),
			upstream: "real", usage: million, wantCost: 24, wantRule: "real", wantBasis: store.BasisUpstream,
		},
		{
			name: "service tier requested",
			rules: rule("real", store.MatchExact, "real", base,
				money.PriceTier{Kind: money.PriceTierService, Service: "priority", Price: money.PricePerMTok{Input: 8, Output: 40}}),
			upstream: "real", serviceTier: "priority", usage: million, wantCost: 48, wantRule: "real", wantBasis: store.BasisUpstream,
		},
		{
			name: "service tier not requested",
			rules: rule("real", store.MatchExact, "real", base,
				money.PriceTier{Kind: money.PriceTierService, Service: "priority", Price: money.PricePerMTok{Input: 8, Output: 40}}),
			upstream: "real", usage: million, wantCost: 24, wantRule: "real", wantBasis: store.BasisUpstream,
		},
		{
			// Claude bills cache reads on top of input; the requested name is not Claude.
			name:     "accounting mode of serving model",
			rules:    rule("claude-x", store.MatchExact, "claude-x", money.PricePerMTok{Input: 4, Output: 20, CacheRead: 1}),
			upstream: "claude-x", usage: money.TokenUsage{Input: 1_000_000, CacheRead: 1_000_000}, wantCost: 5, wantRule: "claude-x", wantBasis: store.BasisUpstream,
		},
		{
			name:     "broad glob is an own rule",
			rules:    rule("gpt-*", store.MatchGlob, "gpt-*", base),
			upstream: "gpt-5", usage: million, wantCost: 24, wantRule: "gpt-*", wantBasis: store.BasisUpstream,
		},
		{
			name:     "priced catch-all of the requested name",
			rules:    rule("any", store.MatchGlob, "*", base),
			upstream: "nobody", usage: million, wantCost: 24, wantRule: "any", wantBasis: store.BasisDefault,
		},
		{
			name:     "free catch-all",
			rules:    rule("any", store.MatchGlob, "*", money.PricePerMTok{}),
			upstream: "nobody", usage: million, wantCost: 0, wantRule: "any", wantBasis: store.BasisNone,
		},
		{
			name:        "default card",
			defaultCard: &money.PricePerMTok{Input: 3, Output: 15},
			upstream:    "nobody", usage: million, wantCost: 18, wantBasis: store.BasisDefault,
		},
		{
			name:     "nothing applies",
			upstream: "nobody", usage: million, wantCost: 0, wantBasis: store.BasisNone,
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			resolution, err := store.ResolveUpstreamPricing(tc.rules, "alias", tc.upstream, tc.defaultCard)
			if err != nil {
				t.Fatal(err)
			}
			cost, err := resolution.Cost(tc.usage, tc.serviceTier)
			if err != nil {
				t.Fatal(err)
			}
			gotRule := ""
			if resolution.RuleID != nil {
				gotRule = *resolution.RuleID
			}
			if cost != tc.wantCost || gotRule != tc.wantRule || resolution.Basis != tc.wantBasis {
				t.Fatalf("cost=%d rule=%q basis=%q, want cost=%d rule=%q basis=%q",
					cost, gotRule, resolution.Basis, tc.wantCost, tc.wantRule, tc.wantBasis)
			}
		})
	}
}

// The basis records which rule priced a row, including after a late correction.
func TestUpstreamPricingRecordsPricingBasis(t *testing.T) {
	f := newPricingFlow(t, nil, keyLimits{})
	f.rule("real", 4, 20)
	f.rule("named", 8, 40)
	f.checkBasis(f.run("named", "real", million), store.BasisRequested)
	f.checkBasis(f.run("alias", "real", million), store.BasisUpstream)
	f.checkBasis(f.run("alias", "nobody", million), store.BasisNone)

	f.deleteRule(BootstrapPricingRuleID)
	f.rule("any", 0, 0, func(r *store.PricingRule) {
		r.MatchKind, r.Pattern, r.Priority = store.MatchGlob, "*", 1
		r.Price = money.PricePerMTok{Input: 4, Output: 20}
	})
	priced := f.run("alias", "nobody", million)
	f.check(priced, 24, "any")
	f.checkBasis(priced, store.BasisDefault)

	late := newPricingFlow(t, nil, keyLimits{})
	late.rule("real", 4, 20)
	call := late.mustReserve("alias")
	late.settle(call, usageparse.Result{Found: true, Source: "openai", Usage: million})
	late.checkBasis(late.entry(call), store.BasisNone)
	late.late(call, "-a", "real", money.TokenUsage{})
	late.check(late.entry(call), 24, "real")
	late.checkBasis(late.entry(call), store.BasisUpstream)
}

// A per-image catch-all still holds the flat image price, and a token-priced
// serving model raises the hold and prices the settled row.
func TestUpstreamPricingPerImageCatchAllWithTokenPricedBackend(t *testing.T) {
	f := newPricingFlow(t, nil, keyLimits{})
	f.deleteRule(BootstrapPricingRuleID)
	f.rule("any", 0, 0, func(r *store.PricingRule) {
		r.MatchKind, r.Pattern, r.Priority = store.MatchGlob, "*", 1
		r.Price = money.PricePerMTok{BillingMode: money.BillingPerImage, PerImage: 1}
	})
	f.rule("real", 5_000_000, 50_000_000)

	f.check(f.run("alias", "real", million), 55_000_000, "real")
	f.svc.upstreams = nil
	held := f.mustReserve("alias")
	if held.plan.Amount <= money.MicroUSD(held.plan.ImageCount) {
		t.Fatalf("hold = %d, want more than the per-image price of %d images", held.plan.Amount, held.plan.ImageCount)
	}
}

// A model correction and the usage of the same late record may land together;
// whichever order they run in, the row ends priced by the serving model with its usage.
func TestUpstreamPricingModelCorrectionKeepsConcurrentUsage(t *testing.T) {
	f := newPricingFlow(t, nil, keyLimits{})
	f.rule("real", 4, 20)
	call := f.mustReserve("alias")
	f.settle(call, usageparse.Result{})
	match, ok := f.observe(call, "-a", "real", million, false)
	if !ok || match.LedgerID == "" || !match.NewModel || !match.NewUsage {
		t.Fatalf("late record not matched as a model and usage update: %+v %v", match, ok)
	}
	ctx := context.Background()
	var wg sync.WaitGroup
	errs := make(chan error, 2)
	wg.Add(2)
	go func() {
		defer wg.Done()
		errs <- f.svc.CorrectUpstreamModel(ctx, match, "real")
	}()
	go func() {
		defer wg.Done()
		errs <- f.svc.ApplyHostUsageRecord(ctx, match, million, "")
	}()
	wg.Wait()
	close(errs)
	for err := range errs {
		if err != nil {
			t.Fatal(err)
		}
	}
	f.check(f.entry(call), 24, "real")
}

func TestUpstreamPricingRetryCostsTheServingAttempt(t *testing.T) {
	f := newPricingFlow(t, nil, keyLimits{})
	f.rule("real", 4, 20)
	f.rule("broken", 400, 2000)
	const before, during, after = 0, 1, 2
	for _, phases := range [][2]int{{before, before}, {before, during}, {before, after}, {during, during}, {during, after}, {after, after}} {
		call := f.mustReserve("alias")
		deliver := func(phase int) {
			if phases[0] == phase {
				f.observe(call, "-broken", "broken", million, true)
			}
			if phases[1] != phase {
				return
			}
			if phase == after {
				f.late(call, "-real", "real", million)
			} else {
				f.observe(call, "-real", "real", million, false)
			}
		}
		deliver(before)
		settleHooks = settleTestHooks{beforeCommit: func(string) { deliver(during) }}
		f.settle(call, usageparse.Result{Found: true, Source: "openai", Usage: money.TokenUsage{Input: 1, Output: 1}})
		settleHooks = settleTestHooks{}
		deliver(after)
		if entry := f.entry(call); entry.CostMicroUSD != 24 {
			t.Errorf("phases %v: cost = %d, want 24", phases, entry.CostMicroUSD)
		}
	}
}

func TestUpstreamPricingNewerModelWinsOverAnOlderCorrection(t *testing.T) {
	f := newPricingFlow(t, nil, keyLimits{})
	f.rule("older", 1, 1)
	f.rule("real", 4, 20)
	call := f.mustReserve("alias")
	withSettleHooks(t, settleTestHooks{
		beforeCommit:     func(string) { f.observe(call, "-a", "older", money.TokenUsage{}, false) },
		beforeCorrection: func(string) { f.observe(call, "-b", "real", million, false) },
	})
	f.settle(call, usageparse.Result{Found: true, Source: "openai", Usage: million})
	f.check(f.entry(call), 24, "real")
}

func TestUpstreamPricingPlansShareUnchangedRules(t *testing.T) {
	f := newPricingFlow(t, nil, keyLimits{})
	f.rule("real", 4, 20)
	first, second := f.mustReserve("alias"), f.mustReserve("other-alias")
	f.rule("real", 400, 2000)
	edited := f.mustReserve("alias")
	if a, b := first.plan.upstream.rules, second.plan.upstream.rules; &a[0] != &b[0] {
		t.Error("two requests with the same rules hold separate copies")
	}
	for _, tc := range []struct {
		call pricingCall
		want money.MicroUSD
	}{{first, 24}, {second, 24}, {edited, 2400}} {
		f.observe(tc.call, "", "real", million, false)
		f.settle(tc.call, usageparse.Result{})
		f.check(f.entry(tc.call), tc.want, "real")
	}
}
