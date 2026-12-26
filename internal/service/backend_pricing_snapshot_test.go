package service

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/yuluo688/credit-manager/internal/money"
	"github.com/yuluo688/credit-manager/internal/store"
)

// Prices a copy of a real ledger with the alias rules removed. Only totals are
// reported; the snapshot holds private data.
func TestBackendPricingLedgerSnapshot(t *testing.T) {
	source := "../../../.local/Snapshots/25-11/credit-manager/credit-manager.db"
	if override := os.Getenv("CREDIT_MANAGER_LEDGER_SNAPSHOT"); override != "" {
		source = override
	}
	if _, err := os.Stat(source); err != nil {
		t.Skip("ledger snapshot not present")
	}
	dir := t.TempDir()
	for _, suffix := range []string{"", "-wal"} {
		data, err := os.ReadFile(source + suffix)
		if suffix != "" && os.IsNotExist(err) {
			continue
		}
		if err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(dir, "ledger.db"+suffix), data, 0o600); err != nil {
			t.Fatal(err)
		}
	}
	ctx := context.Background()
	st, err := store.Open(ctx, filepath.Join(dir, "ledger.db"), store.OpenOptions{BusyTimeout: 5 * time.Second})
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()

	aliases := map[string]bool{"low": true, "med": true, "high": true, "xhigh": true}
	rules, err := st.ListPricingRules(ctx)
	if err != nil {
		t.Fatal(err)
	}
	removed := 0
	for _, rule := range rules {
		if aliases[rule.Pattern] {
			if err := st.DeletePricingRule(ctx, rule.ID); err != nil {
				t.Fatal("delete an alias rule")
			}
			removed++
		}
	}
	book, err := st.PricingHistory(ctx)
	if err != nil {
		t.Fatal(err)
	}
	enabled := map[string]bool{}
	for _, rule := range rules {
		enabled[rule.ID] = rule.Enabled
	}

	type total struct {
		rows          int
		before, after money.MicroUSD
	}
	totals := map[string]*total{"enabled backend": {}, "disabled backend": {}, "no price": {}}
	entries, err := st.ListUsage(ctx, store.UsageFilter{Limit: 1_000_000})
	if err != nil {
		t.Fatal(err)
	}
	now := time.Now().UnixMilli()
	for _, entry := range entries {
		u := entry.Usage
		if !aliases[entry.Model] || (entry.CostMicroUSD == 0 && u.Input+u.Output+u.CacheRead == 0) {
			continue
		}
		resolution, err := book.Resolve(now, entry.Model, entry.UpstreamResponseModel, store.UnknownPricingPolicyInput{Policy: "deny"})
		if err != nil {
			t.Fatal("resolve a ledger row")
		}
		cost, err := resolution.Cost(u, metricsServiceTier(entry.Metrics))
		if err != nil {
			t.Fatal("price a ledger row")
		}
		group := "no price"
		if resolution.Basis == store.BasisBackend {
			group = "enabled backend"
			if !enabled[*resolution.RuleID] {
				group = "disabled backend"
			}
		}
		totals[group].rows++
		totals[group].before += entry.CostMicroUSD
		totals[group].after += cost
	}
	got := fmt.Sprintf("alias rules removed=%d", removed)
	for _, name := range []string{"enabled backend", "disabled backend", "no price"} {
		g := totals[name]
		got += fmt.Sprintf("; %s: rows=%d $%.2f -> $%.2f", name, g.rows, float64(g.before)/1e6, float64(g.after)/1e6)
	}
	t.Log(got)
	const want = "alias rules removed=4; enabled backend: rows=17498 $5060.92 -> $1061.87; " +
		"disabled backend: rows=282 $312.11 -> $23.97; no price: rows=3935 $132.60 -> $0.00"
	if os.Getenv("CREDIT_MANAGER_LEDGER_SNAPSHOT") == "" && got != want {
		t.Fatalf("totals differ\n got %s\nwant %s", got, want)
	}
}
