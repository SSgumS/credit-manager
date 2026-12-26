package service

import (
	"context"
	"sync"
	"testing"
	"time"

	"github.com/yuluo688/credit-manager/internal/money"
	"github.com/yuluo688/credit-manager/internal/store"
	"github.com/yuluo688/credit-manager/internal/usageparse"
)

func ageCapture(svc *Service, reservationID string, by time.Duration) {
	svc.authMu.Lock()
	defer svc.authMu.Unlock()
	if pending := svc.authPending[reservationID]; pending != nil {
		pending.startedAt = pending.startedAt.Add(-by)
	}
}

// A heartbeating request outlives the capture TTL, and its price still needs
// the backend the capture holds.
func TestBackendPricingCaptureLivesAsLongAsItsReservation(t *testing.T) {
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
	f.check(f.entry(call), 24, "real", "backend")
}

func TestBackendPricingModelCorrectionKeepsConcurrentUsage(t *testing.T) {
	f := newPricingFlow(t, nil, keyLimits{})
	f.rule("real", 4, 20)
	ctx := context.Background()
	const rows = 100
	for i := 0; i < rows; i++ {
		call := f.mustReserve("alias")
		f.settle(call, usageparse.Result{})
		id := f.entry(call).ID
		f.svc.CancelAuthCapture(call.id)
		var wg sync.WaitGroup
		wg.Add(2)
		go func() {
			defer wg.Done()
			if err := f.svc.CorrectUpstreamModel(ctx, id, "real"); err != nil {
				t.Error(err)
			}
		}()
		go func() {
			defer wg.Done()
			if err := f.svc.ApplyHostUsageRecord(ctx, id, million, ""); err != nil {
				t.Error(err)
			}
		}()
		wg.Wait()
		entry, err := f.svc.Store().GetUsage(ctx, id)
		if err != nil {
			t.Fatal(err)
		}
		if entry.Usage.Input != million.Input || entry.CostMicroUSD != 24 {
			t.Fatalf("row %d: input=%d cost=%d", i, entry.Usage.Input, entry.CostMicroUSD)
		}
	}
	if settled, _ := f.spend(); settled != money.MicroUSD(24*rows) {
		t.Fatalf("settled = %d", settled)
	}
}

func TestBackendPricingEmptyHistoryIsNotCached(t *testing.T) {
	f := newPricingFlow(t, nil, keyLimits{})
	f.rule("dear", 0, 1_000_000_000)
	first := f.mustReserve("alias")
	f.observe(first, "", "dear", million, false)
	f.settle(first, usageparse.Result{})
	if got := f.mustReserve("alias").plan.Amount; got != 1_000_000 {
		t.Fatalf("hold = %d", got)
	}
}

// The stored amount of a lost name is the only record of its price.
func TestBackendPricingLateCorrectionKeepsLostAmount(t *testing.T) {
	f := newPricingFlow(t, nil, keyLimits{})
	f.rule("real", 4, 20)
	call := f.mustReserve("gone")
	f.settle(call, usageparse.Result{})
	raw := rawDB(t, f.svc)
	for _, statement := range []string{
		`UPDATE usage_ledger SET cost_micro_usd=777, pricing_basis=NULL, pricing_rule_id=NULL`,
		`UPDATE schema_migrations SET applied_at_unix_ms=9999999999999 WHERE version=37`,
		`INSERT INTO pricing_lost_names(model) VALUES ('gone')`,
	} {
		if _, err := raw.Exec(statement); err != nil {
			t.Fatal(err)
		}
	}
	f.late(call, "-a", "real", million)
	if entry := f.entry(call); entry.CostMicroUSD != 777 || entry.Usage.Input != million.Input {
		t.Fatalf("lost row: cost=%d input=%d", entry.CostMicroUSD, entry.Usage.Input)
	}
}

func TestOpeningTheServiceRecordsLostNames(t *testing.T) {
	svc := openTestService(t)
	f := newPricingFlow(t, svc, keyLimits{})
	f.rule("gone", 4, 20)
	f.run("gone", "", million)
	f.deleteRule("gone")
	raw := rawDB(t, svc)
	if _, err := raw.Exec(`DELETE FROM plugin_settings WHERE key='pricing_lost_names_filled'`); err != nil {
		t.Fatal(err)
	}
	cfg := svc.Config()
	if err := svc.Close(); err != nil {
		t.Fatal(err)
	}
	reopened, err := Open(context.Background(), cfg)
	if err != nil {
		t.Fatal(err)
	}
	defer reopened.Close()
	var lost int
	if err := raw.QueryRow(`SELECT COUNT(1) FROM pricing_lost_names WHERE model='gone'`).Scan(&lost); err != nil || lost != 1 {
		t.Fatalf("lost = %d err=%v", lost, err)
	}
}

// A pick without a reservation id goes to the oldest request, which a heartbeat
// must not change.
func TestHeartbeatKeepsTheOrderOfRequests(t *testing.T) {
	f := newPricingFlow(t, nil, keyLimits{})
	older := f.mustReserve("alias")
	time.Sleep(2 * time.Millisecond)
	newer := f.mustReserve("alias")
	if err := f.svc.TouchReservation(context.Background(), older.id); err != nil {
		t.Fatal(err)
	}
	f.svc.authMu.Lock()
	defer f.svc.authMu.Unlock()
	f.svc.bindOldestUnattributedLocked(store.AuthIdentity{AuthID: "picked"})
	if !f.svc.authPending[older.id].hasAuth || f.svc.authPending[newer.id].hasAuth {
		t.Fatal("the heartbeat moved the older request behind the newer one")
	}
}
