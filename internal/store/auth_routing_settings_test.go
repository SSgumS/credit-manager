package store

import (
	"context"
	"errors"
	"sync"
	"testing"
)

func TestAuthRoutingNativeMutualExclusionWithConcurrencyCaps(t *testing.T) {
	st, err := Open(context.Background(), t.TempDir()+"/test.db", OpenOptions{BusyTimeout: 5_000_000_000})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = st.Close() })
	ctx := context.Background()

	if _, err := st.UpsertAuthRoutingSettings(ctx, AuthRoutingSettings{Strategy: AuthRoutingNative, SessionAffinity: true, SessionAffinityTTLSeconds: 1800}); err != nil {
		t.Fatalf("native without caps should be accepted: %v", err)
	}
	if _, err := st.UpsertAuthRoutingSettings(ctx, AuthRoutingSettings{Strategy: AuthRoutingRoundRobin, SessionAffinity: true, SessionAffinityTTLSeconds: 1800}); err != nil {
		t.Fatal(err)
	}
	if err := st.UpsertAuthConcurrencyLimit(ctx, "codex", "a", 2); err != nil {
		t.Fatal(err)
	}
	before, err := st.GetAuthRoutingSettings(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := st.UpsertAuthRoutingSettings(ctx, AuthRoutingSettings{Strategy: AuthRoutingNative, SessionAffinity: true, SessionAffinityTTLSeconds: 1800}); !errors.Is(err, ErrRoutingCapConflict) {
		t.Fatalf("native with positive cap err=%v, want ErrRoutingCapConflict", err)
	}
	after, _ := st.GetAuthRoutingSettings(ctx)
	if after.Strategy != before.Strategy || after.SessionAffinity != before.SessionAffinity || after.SessionAffinityTTLSeconds != before.SessionAffinityTTLSeconds {
		t.Fatalf("rejected native write changed settings: before=%+v after=%+v", before, after)
	}
	// Native with zero caps is accepted and preserves affinity/TTL.
	if err := st.UpsertAuthConcurrencyLimit(ctx, "codex", "a", 0); err != nil {
		t.Fatal(err)
	}
	saved, err := st.UpsertAuthRoutingSettings(ctx, AuthRoutingSettings{Strategy: AuthRoutingNative, SessionAffinity: true, SessionAffinityTTLSeconds: 1800})
	if err != nil {
		t.Fatalf("native after clearing cap: %v", err)
	}
	if saved.Strategy != AuthRoutingNative || !saved.SessionAffinity || saved.SessionAffinityTTLSeconds != 1800 {
		t.Fatalf("saved = %+v", saved)
	}
	// Positive single cap write rejects in native mode and does not store the cap.
	if err := st.UpsertAuthConcurrencyLimit(ctx, "codex", "b", 1); !errors.Is(err, ErrRoutingCapConflict) {
		t.Fatalf("positive cap in native err=%v", err)
	}
	if n, err := st.GetAuthConcurrencyLimit(ctx, "codex", "b"); err != nil || n != 0 {
		t.Fatalf("stored cap = %d err=%v, want 0", n, err)
	}
	// Zero/clear writes are permitted in native mode.
	if err := st.UpsertAuthConcurrencyLimit(ctx, "codex", "b", 0); err != nil {
		t.Fatalf("clear cap in native: %v", err)
	}
}

func TestAuthRoutingNativeRejectsPositiveBatchAtomically(t *testing.T) {
	st, err := Open(context.Background(), t.TempDir()+"/test.db", OpenOptions{BusyTimeout: 5_000_000_000})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = st.Close() })
	ctx := context.Background()
	if _, err := st.UpsertAuthRoutingSettings(ctx, AuthRoutingSettings{Strategy: AuthRoutingNative}); err != nil {
		t.Fatal(err)
	}
	err = st.UpsertAuthConcurrencyLimits(ctx, []AuthConcurrencyLimit{
		{Provider: "codex", AuthID: "a", MaxConcurrentRequests: 0},
		{Provider: "codex", AuthID: "b", MaxConcurrentRequests: 3},
	})
	if !errors.Is(err, ErrRoutingCapConflict) {
		t.Fatalf("batch positive in native err=%v", err)
	}
	if n, _ := st.GetAuthConcurrencyLimit(ctx, "codex", "a"); n != 0 {
		t.Fatalf("partial batch write applied: a=%d", n)
	}
	// Switching back to CM allows positive caps again.
	if _, err := st.UpsertAuthRoutingSettings(ctx, AuthRoutingSettings{Strategy: AuthRoutingRoundRobin}); err != nil {
		t.Fatal(err)
	}
	if err := st.UpsertAuthConcurrencyLimit(ctx, "codex", "b", 3); err != nil {
		t.Fatalf("positive cap in CM: %v", err)
	}
	// Native enable now fails while the cap stays, atomically.
	if _, err := st.UpsertAuthRoutingSettings(ctx, AuthRoutingSettings{Strategy: AuthRoutingNative}); !errors.Is(err, ErrRoutingCapConflict) {
		t.Fatalf("native enable with cap err=%v", err)
	}
	if n, _ := st.GetAuthConcurrencyLimit(ctx, "codex", "b"); n != 3 {
		t.Fatalf("cap erased on rejected native enable: %d", n)
	}
}

func TestAuthRoutingNativeConflictUnderConcurrentWrites(t *testing.T) {
	st, err := Open(context.Background(), t.TempDir()+"/test.db", OpenOptions{BusyTimeout: 5_000_000_000})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = st.Close() })
	ctx := context.Background()
	var wg sync.WaitGroup
	var nativeErr, capErr error
	for round := 0; round < 8; round++ {
		if _, err := st.UpsertAuthRoutingSettings(ctx, AuthRoutingSettings{Strategy: AuthRoutingRoundRobin}); err != nil {
			t.Fatalf("round %d reset strategy: %v", round, err)
		}
		if err := st.UpsertAuthConcurrencyLimit(ctx, "codex", "a", 0); err != nil {
			t.Fatalf("round %d reset cap: %v", round, err)
		}
		wg.Add(2)
		go func() {
			defer wg.Done()
			_, nativeErr = st.UpsertAuthRoutingSettings(ctx, AuthRoutingSettings{Strategy: AuthRoutingNative})
		}()
		go func() {
			defer wg.Done()
			capErr = st.UpsertAuthConcurrencyLimit(ctx, "codex", "a", 1)
		}()
		wg.Wait()
		successes := 0
		if nativeErr == nil {
			successes++
		} else if !errors.Is(nativeErr, ErrRoutingCapConflict) {
			t.Fatalf("round %d native error = %v, want ErrRoutingCapConflict", round, nativeErr)
		}
		if capErr == nil {
			successes++
		} else if !errors.Is(capErr, ErrRoutingCapConflict) {
			t.Fatalf("round %d cap error = %v, want ErrRoutingCapConflict", round, capErr)
		}
		if successes != 1 {
			t.Fatalf("round %d successes = %d, want exactly 1 (nativeErr=%v capErr=%v)", round, successes, nativeErr, capErr)
		}
		settings, errSettings := st.GetAuthRoutingSettings(ctx)
		if errSettings != nil {
			t.Fatalf("round %d read settings: %v", round, errSettings)
		}
		cap, errCap := st.GetAuthConcurrencyLimit(ctx, "codex", "a")
		if errCap != nil {
			t.Fatalf("round %d read cap: %v", round, errCap)
		}
		if settings.Strategy == AuthRoutingNative && cap > 0 {
			t.Fatalf("round %d left native with positive cap", round)
		}
		if settings.Strategy != AuthRoutingNative && cap == 0 {
			t.Fatalf("round %d wrote neither native nor positive cap", round)
		}
	}
}
