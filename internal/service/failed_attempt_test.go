package service

import (
	"context"
	"fmt"
	"slices"
	"testing"

	"github.com/yuluo688/credit-manager/internal/money"
	"github.com/yuluo688/credit-manager/internal/usageparse"
)

// attempt is one host record. The fixture charges 1 per token and every record
// with input adds 5 output tokens, so 10 input tokens cost 15.
type attempt struct {
	model  string
	input  int64
	failed bool
}

func (f *settleFixture) attempt(suffix string, index int, a attempt) HostUsageObservation {
	obs := f.hostUsage(suffix, a.input)
	obs.RequestID = fmt.Sprintf("req-%s-%d", suffix, index)
	obs.Model, obs.Failed = a.model, a.failed
	obs.Auth.AuthID, obs.ExecutorType = "auth-"+a.model, "exec-"+a.model
	if a.input == 0 {
		obs.Usage = money.TokenUsage{}
	}
	return obs
}

func (f *settleFixture) captured() bool {
	f.svc.authMu.Lock()
	defer f.svc.authMu.Unlock()
	return f.svc.authPending[f.reservation.ID] != nil
}

func TestServingAttemptIsBilled(t *testing.T) {
	broken, served, silent := attempt{"broken", 100, true}, attempt{"served", 10, false}, attempt{"served", 0, false}
	inBody := usageparse.Result{Found: true, Source: "openai", Usage: money.TokenUsage{Input: 1, Output: 1}}
	none := usageparse.Result{}
	f := newSettleFixture(t, "first")
	var spend money.MicroUSD
	for _, tc := range []struct {
		name     string
		attempts []attempt
		body     usageparse.Result
		result   string
		cost     money.MicroUSD
		model    string
		// kept tells that a later record with tokens could still correct the row.
		kept bool
	}{
		{"failure, success", []attempt{broken, served}, none, "success", 15, "served", false},
		{"success, failure", []attempt{served, broken}, none, "success", 15, "served", false},
		{"failure, success, usage in body", []attempt{broken, served}, inBody, "success", 15, "served", false},
		{"failure, success without tokens", []attempt{broken, silent}, none, "success", 0, "served", true},
		{"failure, success without tokens, usage in body", []attempt{broken, silent}, inBody, "success", 2, "served", true},
		{"failure only, usage in body", []attempt{broken}, inBody, "success", 2, "", true},
		{"failed request", []attempt{broken}, none, "failed", 105, "broken", true},
		{"failed request, usage in body", []attempt{broken}, inBody, "failed", 105, "broken", true},
		{"failed request without tokens", []attempt{{"broken", 0, true}}, none, "failed", 0, "broken", true},
		{"two failures", []attempt{broken, {"worse", 50, true}}, none, "failed", 55, "worse", true},
		{"failure, success the client left", []attempt{broken, served}, none, "cancelled", 15, "served", false},
		{"failed with tokens, the client left", []attempt{broken}, none, "cancelled", 105, "broken", true},
		{"failure with tokens, failure without tokens", []attempt{broken, {"silent", 0, true}}, none, "failed", 105, "broken", true},
	} {
		// Spread the records, in order, over before, during and after settlement.
		for _, phases := range [][2]int{{0, 0}, {0, 1}, {0, 2}, {1, 1}, {1, 2}, {2, 2}} {
			if len(tc.attempts) == 1 && phases[0] != phases[1] {
				continue
			}
			name := fmt.Sprintf("%s %v", tc.name, phases)
			f.reserve(name)
			deliver := func(phase int) {
				for i, a := range tc.attempts {
					if phases[i] == phase {
						f.deliver(f.attempt(name, i, a))
						f.deliver(f.attempt(name, i, a))
					}
				}
			}
			deliver(0)
			settleHooks = settleTestHooks{beforeCommit: func(string) { deliver(1) }}
			var err error
			if tc.result == "failed" && !tc.body.Found {
				err = f.settleFailed()
			} else {
				err = f.svc.SettleFromUsage(context.Background(), f.reservation, f.plan, tc.body, "openai", AttemptMetrics(tc.result))
			}
			settleHooks = settleTestHooks{}
			if err != nil {
				t.Fatalf("%s: %v", name, err)
			}
			// A settlement without usage has no gap to deliver in; replays are ignored.
			deliver(1)
			deliver(2)
			entry := f.entry()
			got := []string{entry.UpstreamResponseModel, entry.Auth.AuthID, entry.ExecutorType}
			want := []string{"", "", ""}
			if tc.model != "" {
				want = []string{tc.model, "auth-" + tc.model, "exec-" + tc.model}
			}
			if entry.CostMicroUSD != tc.cost || !slices.Equal(got, want) || f.captured() != tc.kept {
				t.Errorf("%s: cost=%d %q kept=%v, want cost=%d %q kept=%v",
					name, entry.CostMicroUSD, got, f.captured(), tc.cost, want, tc.kept)
			}
			spend += tc.cost
		}
	}
	key, err := f.svc.Store().GetPluginKey(context.Background(), f.key.ID)
	if err != nil || key.SettledSpendMicroUSD != spend {
		t.Fatalf("settled spend = %d, want %d (err=%v)", key.SettledSpendMicroUSD, spend, err)
	}
}

func TestSuccessByTraceReplacesASettledFailure(t *testing.T) {
	f := newSettleFixture(t, "first")
	reservation, err := f.svc.Reserve(context.Background(), f.key, f.plan, "idem-trace")
	if err != nil {
		t.Fatal(err)
	}
	f.reservation = reservation
	f.svc.TrackBoundAuthCapture(reservation.ID, f.key.Principal, "trace-only", f.plan.Model)
	for i, step := range []struct {
		attempt attempt
		cost    money.MicroUSD
	}{{attempt{"broken", 100, true}, 105}, {attempt{"served", 10, false}, 15}} {
		obs := f.attempt("only", i, step.attempt)
		obs.SelectionID = ""
		f.deliver(obs)
		if i == 0 {
			if err := f.settleFailed(); err != nil {
				t.Fatal(err)
			}
		}
		if cost := f.entry().CostMicroUSD; cost != step.cost {
			t.Fatalf("after %s: cost = %d, want %d", step.attempt.model, cost, step.cost)
		}
	}
}

func TestOlderCorrectionDoesNotOverwriteANewerRecord(t *testing.T) {
	f := newSettleFixture(t, "order")
	older, newer := f.attempt("order", 0, attempt{"older", 0, false}), f.attempt("order", 1, attempt{"newer", 10, false})
	settleHooks = settleTestHooks{
		beforeCommit:     func(string) { f.deliver(older) },
		beforeCorrection: func(string) { f.deliver(newer); f.deliver(newer) },
	}
	err := f.settleParsed()
	settleHooks = settleTestHooks{}
	if err != nil {
		t.Fatal(err)
	}
	entry := f.entry()
	if entry.UpstreamResponseModel != "newer" || entry.Auth.AuthID != "auth-newer" || entry.CostMicroUSD != 15 || f.captured() {
		t.Fatalf("model=%q auth=%q cost=%d captured=%v", entry.UpstreamResponseModel, entry.Auth.AuthID, entry.CostMicroUSD, f.captured())
	}
}
