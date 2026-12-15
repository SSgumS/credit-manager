package service

import (
	"context"
	"errors"
	"sync"
	"testing"

	"github.com/yuluo688/credit-manager/internal/store"
)

func TestNativeRoutingModeNeverDowngradesMidFlight(t *testing.T) {
	s := quotaService(t)
	ctx := context.Background()
	if err := s.Store().UpsertAuthConcurrencyLimit(ctx, "codex", "a", 0); err != nil {
		t.Fatal(err)
	}
	if _, err := s.UpdateAuthRoutingSettings(ctx, store.AuthRoutingSettings{Strategy: store.AuthRoutingNative, SessionAffinity: true, SessionAffinityTTLSeconds: 1800}); err != nil {
		t.Fatal(err)
	}
	s.TrackBoundAuthCapture("res-1", testPrincipal, "trace-1", "gpt")
	pinned, errPinned := s.ReservationRoutingSettings(ctx, "res-1")
	if errPinned != nil || pinned.Strategy != store.AuthRoutingNative {
		t.Fatalf("first pin = %+v %v", pinned, errPinned)
	}
	// A settings change switches new requests to CM, but the in-flight request
	// keeps native ownership on retry.
	if _, err := s.UpdateAuthRoutingSettings(ctx, store.AuthRoutingSettings{Strategy: store.AuthRoutingRoundRobin, SessionAffinity: true, SessionAffinityTTLSeconds: 1800}); err != nil {
		t.Fatal(err)
	}
	settings, err := s.AuthRoutingSettings(ctx)
	if err != nil || settings.Strategy != store.AuthRoutingRoundRobin {
		t.Fatalf("settings = %+v %v", settings, err)
	}
	again, errAgain := s.ReservationRoutingSettings(ctx, "res-1")
	if errAgain != nil || again.Strategy != store.AuthRoutingNative {
		t.Fatalf("retry downgraded mode: %+v %v", again, errAgain)
	}
	if fresh, errFresh := s.ReservationRoutingSettings(ctx, "res-2"); errFresh != nil || fresh.Strategy != store.AuthRoutingRoundRobin {
		t.Fatalf("new reservation mode = %+v %v", fresh, errFresh)
	}
	candidates := []AuthPickCandidate{{ID: "a", Provider: "codex"}, {ID: "b", Provider: "codex"}}
	if _, handled, err := s.PickAuthForRequest(ctx, "gpt", "sess", "res-1", candidates); err != nil || handled {
		t.Fatalf("native-mode pick must not bind: handled=%t err=%v", handled, err)
	}
	// Affinity state was not mutated by the native request.
	s.authMu.Lock()
	affinityLen := len(s.authAffinity)
	cursorLen := len(s.authPickLast)
	hasAuth := s.authPending["res-1"].hasAuth
	s.authMu.Unlock()
	if affinityLen != 0 || cursorLen != 0 || hasAuth {
		t.Fatalf("native request mutated CM affinity/cursor: affinity=%d cursor=%d hasAuth=%t", affinityLen, cursorLen, hasAuth)
	}
}

func TestNativePickExcludesWarmupAndGuardsWarmupAcquire(t *testing.T) {
	s := quotaService(t)
	ctx := context.Background()
	if err := s.AcquireAuthWarmup(ctx, "run-1", store.AuthIdentity{AuthID: "warm", Provider: "codex"}); err != nil {
		t.Fatal(err)
	}
	defer s.ReleaseAuthWarmup("run-1")
	s.TrackBoundAuthCapture("res-1", testPrincipal, "trace-1", "gpt")
	candidates := []AuthPickCandidate{
		{ID: "warm", Provider: "codex"},
		{ID: "a", Provider: "codex"},
		{ID: "b", Provider: "codex"},
	}
	excluded := s.RecordNativePick("res-1", candidates)
	if len(excluded.Excluded) != 1 || excluded.Excluded[0] != "warm" {
		t.Fatalf("excluded = %#v, want warm", excluded)
	}
	// Native candidates a/b are possibly active: warmup must refuse them.
	if err := s.AcquireAuthWarmup(ctx, "run-2", store.AuthIdentity{AuthID: "a", Provider: "codex"}); !errors.Is(err, store.ErrConcurrentLimit) {
		t.Fatalf("warmup on possibly active native auth = %v, want ErrConcurrentLimit", err)
	}
	if err := s.AcquireAuthWarmup(ctx, "run-3", store.AuthIdentity{AuthID: "unused", Provider: "codex"}); err != nil {
		t.Fatalf("warmup on unrelated auth = %v", err)
	}
	s.ReleaseAuthWarmup("run-3")
	// Once the native request finishes execution, warmup is permitted again.
	s.FinishAuthCapture("res-1")
	if err := s.AcquireAuthWarmup(ctx, "run-4", store.AuthIdentity{AuthID: "a", Provider: "codex"}); err != nil {
		t.Fatalf("warmup after native request finished = %v", err)
	}
	s.ReleaseAuthWarmup("run-4")
}

func TestNativePickWithExplicitProviderExclusions(t *testing.T) {
	s := quotaService(t)
	s.TrackBoundAuthCapture("res-1", testPrincipal, "trace-1", "gpt")
	excluded := s.RecordNativePick("res-1", []AuthPickCandidate{{ID: "kimi-1", Provider: "kimi"}, {ID: "claude-1", Provider: "claude"}}, "kimi-1")
	if len(excluded.Excluded) != 1 || excluded.Excluded[0] != "kimi-1" {
		t.Fatalf("excluded = %#v, want [kimi-1]", excluded)
	}
	if s.AuthPossiblyActiveNative("kimi", "kimi-1") {
		t.Fatal("excluded provider candidate must not be recorded as possibly active")
	}
	if !s.AuthPossiblyActiveNative("claude", "claude-1") {
		t.Fatal("remaining native candidate must be recorded as possibly active")
	}
}

func TestNativeRoutingCapConflictBothDirections(t *testing.T) {
	s := quotaService(t)
	ctx := context.Background()
	if err := s.Store().UpsertAuthConcurrencyLimit(ctx, "codex", "a", 1); err != nil {
		t.Fatal(err)
	}
	if _, err := s.UpdateAuthRoutingSettings(ctx, store.AuthRoutingSettings{Strategy: store.AuthRoutingNative}); !errors.Is(err, store.ErrRoutingCapConflict) {
		t.Fatalf("native with positive cap err=%v", err)
	}
	if err := s.Store().UpsertAuthConcurrencyLimit(ctx, "codex", "a", 0); err != nil {
		t.Fatal(err)
	}
	if _, err := s.UpdateAuthRoutingSettings(ctx, store.AuthRoutingSettings{Strategy: store.AuthRoutingNative, SessionAffinity: true, SessionAffinityTTLSeconds: 1800}); err != nil {
		t.Fatalf("native after clear = %v", err)
	}
	if err := s.Store().UpsertAuthConcurrencyLimit(ctx, "codex", "b", 1); !errors.Is(err, store.ErrRoutingCapConflict) {
		t.Fatalf("positive cap in native err=%v", err)
	}
	if _, err := s.UpdateAuthRoutingSettings(ctx, store.AuthRoutingSettings{Strategy: store.AuthRoutingRoundRobin}); err != nil {
		t.Fatal(err)
	}
	if err := s.Store().UpsertAuthConcurrencyLimit(ctx, "codex", "b", 1); err != nil {
		t.Fatalf("positive cap back in CM = %v", err)
	}
}

func TestNativeDrainingRejectsPositiveCapsUntilFinish(t *testing.T) {
	s := quotaService(t)
	ctx := context.Background()
	if _, err := s.UpdateAuthRoutingSettings(ctx, store.AuthRoutingSettings{Strategy: store.AuthRoutingNative}); err != nil {
		t.Fatal(err)
	}
	s.TrackBoundAuthCapture("res-native", testPrincipal, "trace-native", "gpt")
	if _, err := s.ReservationRoutingSettings(ctx, "res-native"); err != nil {
		t.Fatal(err)
	}
	if _, err := s.UpdateAuthRoutingSettings(ctx, store.AuthRoutingSettings{Strategy: store.AuthRoutingRoundRobin}); err != nil {
		t.Fatal(err)
	}
	// While the native request is active, a positive cap is rejected with retry guidance.
	if _, err := s.SetAuthConcurrencyLimit(ctx, "codex", "a", 1); !errors.Is(err, store.ErrRoutingCapDraining) {
		t.Fatalf("positive cap while draining = %v, want ErrRoutingCapDraining", err)
	}
	limit, err := s.Store().GetAuthConcurrencyLimit(ctx, "codex", "a")
	if err != nil || limit != 0 {
		t.Fatalf("rejected cap stored: %d %v", limit, err)
	}
	if got, err := s.SetAuthConcurrencyLimit(ctx, "codex", "a", 0); err != nil || got.MaxConcurrentRequests != 0 {
		t.Fatalf("clear cap while draining = %+v %v", got, err)
	}
	s.FinishAuthCapture("res-native")
	if _, err := s.SetAuthConcurrencyLimit(ctx, "codex", "a", 1); err != nil {
		t.Fatalf("positive cap after finish: %v", err)
	}
}

func TestPositiveCapWriteNeverPersistsWhileStrategyNative(t *testing.T) {
	s := quotaService(t)
	ctx := context.Background()
	if _, err := s.UpdateAuthRoutingSettings(ctx, store.AuthRoutingSettings{Strategy: store.AuthRoutingRoundRobin}); err != nil {
		t.Fatal(err)
	}
	for round := 0; round < 8; round++ {
		if err := s.Store().UpsertAuthConcurrencyLimit(ctx, "codex", "a", 0); err != nil {
			t.Fatalf("round %d reset cap: %v", round, err)
		}
		var wg sync.WaitGroup
		var nativeErr, capErr error
		wg.Add(2)
		go func() {
			defer wg.Done()
			_, nativeErr = s.UpdateAuthRoutingSettings(ctx, store.AuthRoutingSettings{Strategy: store.AuthRoutingNative})
		}()
		go func() {
			defer wg.Done()
			_, capErr = s.SetAuthConcurrencyLimit(ctx, "codex", "a", 1)
		}()
		wg.Wait()
		successes := 0
		if nativeErr == nil {
			successes++
		} else if !errors.Is(nativeErr, store.ErrRoutingCapConflict) {
			t.Fatalf("round %d native err = %v", round, nativeErr)
		}
		if capErr == nil {
			successes++
		} else if !errors.Is(capErr, store.ErrRoutingCapConflict) {
			t.Fatalf("round %d cap err = %v", round, capErr)
		}
		if successes != 1 {
			t.Fatalf("round %d successes = %d, want 1", round, successes)
		}
		settings, settingsErr := s.AuthRoutingSettings(ctx)
		if settingsErr != nil {
			t.Fatalf("round %d settings: %v", round, settingsErr)
		}
		limit, limitErr := s.Store().GetAuthConcurrencyLimit(ctx, "codex", "a")
		if limitErr != nil {
			t.Fatalf("round %d limit: %v", round, limitErr)
		}
		if settings.Strategy == store.AuthRoutingNative && limit > 0 {
			t.Fatalf("round %d persisted native with positive cap", round)
		}
		if _, err := s.UpdateAuthRoutingSettings(ctx, store.AuthRoutingSettings{Strategy: store.AuthRoutingRoundRobin}); err != nil {
			t.Fatalf("round %d reset strategy: %v", round, err)
		}
	}
}

func TestBatchPositiveCapWriteRejectsWhileNativeReservationDrains(t *testing.T) {
	s := quotaService(t)
	s.SetAuthQuotaSource(&fakeQuotaSource{files: []AuthQuotaFile{{ID: "a", Provider: "codex"}}})
	ctx := context.Background()
	if _, err := s.UpdateAuthRoutingSettings(ctx, store.AuthRoutingSettings{Strategy: store.AuthRoutingNative}); err != nil {
		t.Fatal(err)
	}
	s.TrackBoundAuthCapture("res-active", testPrincipal, "trace-active", "gpt")
	if _, err := s.ReservationRoutingSettings(ctx, "res-active"); err != nil {
		t.Fatal(err)
	}
	if _, err := s.UpdateAuthRoutingSettings(ctx, store.AuthRoutingSettings{Strategy: store.AuthRoutingRoundRobin}); err != nil {
		t.Fatal(err)
	}
	if _, err := s.SetAuthConcurrencyLimits(ctx, AuthQuotaFilter{}, []AuthConcurrencyTarget{{Provider: "codex", AuthID: "a"}}, 2); !errors.Is(err, store.ErrRoutingCapDraining) {
		t.Fatalf("batch draining = %v, want ErrRoutingCapDraining", err)
	}
	s.FinishAuthCapture("res-active")
	if _, err := s.SetAuthConcurrencyLimits(ctx, AuthQuotaFilter{}, []AuthConcurrencyTarget{{Provider: "codex", AuthID: "a"}}, 2); err != nil {
		t.Fatalf("batch after finish: %v", err)
	}
}

func TestFirstPickAndCapWriteNeverLeaveNativeWithPositiveCap(t *testing.T) {
	s := quotaService(t)
	s.SetAuthQuotaSource(&fakeQuotaSource{files: []AuthQuotaFile{{ID: "a", Provider: "codex"}}})
	ctx := context.Background()
	for round := 0; round < 16; round++ {
		if err := s.Store().UpsertAuthConcurrencyLimit(ctx, "codex", "a", 0); err != nil {
			t.Fatalf("round %d reset cap: %v", round, err)
		}
		if _, err := s.UpdateAuthRoutingSettings(ctx, store.AuthRoutingSettings{Strategy: store.AuthRoutingNative}); err != nil {
			t.Fatalf("round %d reset strategy: %v", round, err)
		}
		resID := "res-race-" + string(rune('a'+round))
		s.TrackBoundAuthCapture(resID, testPrincipal, "trace-race", "gpt")
		var wg sync.WaitGroup
		var pickErr, switchErr, capErr error
		var pinned store.AuthRoutingSettings
		wg.Add(2)
		go func() {
			defer wg.Done()
			pinned, pickErr = s.ReservationRoutingSettings(ctx, resID)
		}()
		go func() {
			defer wg.Done()
			_, switchErr = s.UpdateAuthRoutingSettings(ctx, store.AuthRoutingSettings{Strategy: store.AuthRoutingRoundRobin})
			if switchErr == nil {
				_, capErr = s.SetAuthConcurrencyLimit(ctx, "codex", "a", 1)
			}
		}()
		wg.Wait()
		if pickErr != nil || switchErr != nil {
			t.Fatalf("round %d pickErr=%v switchErr=%v", round, pickErr, switchErr)
		}
		limit, errLimit := s.Store().GetAuthConcurrencyLimit(ctx, "codex", "a")
		if errLimit != nil {
			t.Fatalf("round %d read cap: %v", round, errLimit)
		}
		if pinned.Strategy == store.AuthRoutingNative {
			if !errors.Is(capErr, store.ErrRoutingCapDraining) || limit != 0 {
				t.Fatalf("round %d pinned native but capErr=%v limit=%d", round, capErr, limit)
			}
		} else if pinned.Strategy == store.AuthRoutingRoundRobin {
			if capErr != nil || limit != 1 {
				t.Fatalf("round %d pinned CM but capErr=%v limit=%d", round, capErr, limit)
			}
		} else {
			t.Fatalf("round %d unexpected pinned strategy %q", round, pinned.Strategy)
		}
		s.FinishAuthCapture(resID)
	}
}
