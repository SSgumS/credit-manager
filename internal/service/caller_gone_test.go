package service

import (
	"context"
	"encoding/json"
	"errors"
	"testing"
	"time"

	"github.com/yuluo688/credit-manager/internal/store"
)

type departingQuotaSource struct {
	fakeQuotaSource
	leave context.CancelFunc
}

func (d *departingQuotaSource) ListAuthQuotaFiles(ctx context.Context) ([]AuthQuotaFile, error) {
	d.leave()
	return d.fakeQuotaSource.ListAuthQuotaFiles(ctx)
}

func TestAuthQuotaOverviewStopsWhenCallerLeft(t *testing.T) {
	s := quotaService(t)
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	source := &departingQuotaSource{
		fakeQuotaSource: fakeQuotaSource{files: []AuthQuotaFile{{ID: "auth", AuthIndex: "idx", Provider: "codex"}}},
		leave:           cancel,
	}
	s.SetAuthQuotaSource(source)
	if _, err := s.AuthQuotaOverview(ctx, "callback", AuthQuotaFilter{}); !errors.Is(err, context.Canceled) {
		t.Fatalf("err=%v", err)
	}
	if source.gets != 0 {
		t.Fatalf("auth reads after the caller left: %d", source.gets)
	}
}

func TestQuotaHistorySeedSurvivesDepartedCaller(t *testing.T) {
	s := quotaService(t)
	start := time.Now().UTC().Add(-time.Hour)
	end := start.Add(7 * 24 * time.Hour)
	week := int64(7 * 24 * 3600)
	used := 10.0
	raw, err := json.Marshal(quotaSnapshot{Windows: []AuthQuotaWindow{{
		ID: "weekly", Label: "Weekly", DurationSeconds: &week, Used: &used, CycleStartAt: &start, ResetsAt: &end,
	}}})
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	s.fromSnapshot(ctx, AuthQuotaOverviewItem{Provider: "codex", AuthID: "auth"}, store.AuthQuotaSnapshot{SnapshotJSON: string(raw)}, "fresh")
	observations, err := s.store.ListAuthQuotaWindowObservations(context.Background(), "codex", "auth")
	if err != nil || len(observations) != 1 {
		t.Fatalf("observations=%d err=%v", len(observations), err)
	}
}
