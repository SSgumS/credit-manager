package management

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"net/http"
	"path/filepath"
	"testing"
	"time"

	"github.com/yuluo688/credit-manager/internal/config"
	"github.com/yuluo688/credit-manager/internal/money"
	"github.com/yuluo688/credit-manager/internal/service"
	"github.com/yuluo688/credit-manager/internal/store"
)

func openWeekStartService(t *testing.T) (*service.Service, *sql.DB) {
	t.Helper()
	t.Setenv("CREDIT_MANAGER_TEST_PEPPERS", "active:0123456789abcdef0123456789abcdef")
	cfg := config.Default()
	cfg.DataDir = t.TempDir()
	cfg.Keys.PepperEnv = "CREDIT_MANAGER_TEST_PEPPERS"
	cfg.Keys.ActivePepperID = "active"
	svc, err := service.Open(context.Background(), cfg)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = svc.Close() })
	db, err := sql.Open("sqlite", filepath.Join(cfg.DataDir, cfg.DatabaseFile)+"?_pragma=busy_timeout(5000)")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = db.Close() })
	return svc, db
}

func postWeekStart(t *testing.T, svc *service.Service, body string) int {
	t.Helper()
	resp, err := setWeekStartDay(context.Background(), svc, []byte(body))
	if err != nil {
		t.Fatal(err)
	}
	return resp.StatusCode
}

func decodeBody(t *testing.T, status int, raw []byte, into any) {
	t.Helper()
	if status != http.StatusOK {
		t.Fatalf("status = %d %s", status, raw)
	}
	if err := json.Unmarshal(raw, into); err != nil {
		t.Fatal(err)
	}
}

type periodUsed struct {
	Daily   *int64 `json:"daily_used_micro_usd"`
	Weekly  *int64 `json:"weekly_used_micro_usd"`
	Monthly *int64 `json:"monthly_used_micro_usd"`
}

func listedKeys(t *testing.T, svc *service.Service) (map[string]periodUsed, int) {
	t.Helper()
	resp, err := listKeys(context.Background(), svc, nil)
	if err != nil {
		t.Fatal(err)
	}
	var body struct {
		Items []struct {
			ID string `json:"id"`
			periodUsed
		} `json:"items"`
		WeekStartDay int `json:"week_start_day"`
	}
	decodeBody(t, resp.StatusCode, resp.Body, &body)
	out := map[string]periodUsed{}
	for _, item := range body.Items {
		out[item.ID] = item.periodUsed
	}
	return out, body.WeekStartDay
}

func TestWeekStartAPIRejectsInvalidInput(t *testing.T) {
	svc, _ := openWeekStartService(t)
	if _, day := listedKeys(t, svc); day != 1 {
		t.Fatalf("default week_start_day = %d, want 1", day)
	}
	if status := postWeekStart(t, svc, `{"week_start_day":0}`); status != http.StatusOK {
		t.Fatalf("set Sunday = %d", status)
	}
	for _, body := range []string{`{}`, `{"week_start_day":null}`, `{"week_start_day":7}`, `{"week_start_day":-1}`, `{"week_start_day":"6"}`, `{"week_start_day":6.5}`, `nope`} {
		if status := postWeekStart(t, svc, body); status != http.StatusBadRequest {
			t.Fatalf("%s = %d, want 400", body, status)
		}
	}
	if _, day := listedKeys(t, svc); day != 0 {
		t.Fatalf("week_start_day after rejects = %d, want 0", day)
	}
	for _, route := range Routes() {
		if route.Method == http.MethodPost && route.Path == "credit-manager/keys/week-start" {
			return
		}
	}
	t.Fatal("week-start route is not registered")
}

// The Keys table, lookup/data and Reserve must agree on the same week.
func TestKeysListLookupAndReserveAgree(t *testing.T) {
	ctx := context.Background()
	yesterday := time.Now().UTC().AddDate(0, 0, -1)
	boundary := time.Date(yesterday.Year(), yesterday.Month(), yesterday.Day(), 0, 0, 0, 0, time.UTC)

	for _, tc := range []struct {
		name string
		// arrange adjusts the key after 30 was spent after the boundary and 500 before it.
		arrange func(t *testing.T, st *store.Store, db *sql.DB, key store.PluginKey)
		want    int64
	}{
		{"plain", func(*testing.T, *store.Store, *sql.DB, store.PluginKey) {}, 30},
		{"held reservation", func(t *testing.T, st *store.Store, _ *sql.DB, key store.PluginKey) {
			reserveAmount(t, st, key, "held", 11, nil)
		}, 41},
		{"manual reset", func(t *testing.T, st *store.Store, _ *sql.DB, key store.PluginKey) {
			if _, err := st.ResetPluginKeySpend(ctx, []string{key.ID}, false, store.SpendResetScopes{Weekly: true}); err != nil {
				t.Fatal(err)
			}
		}, 0},
		{"followed account", func(t *testing.T, _ *store.Store, db *sql.DB, key store.PluginKey) {
			if _, err := db.ExecContext(ctx, `UPDATE plugin_keys SET follow_plan_cycle = 1, weekly_spend_reset_at_unix_ms = ? WHERE id = ?`,
				boundary.AddDate(0, 0, -3).UnixMilli(), key.ID); err != nil {
				t.Fatal(err)
			}
		}, 530},
	} {
		t.Run(tc.name, func(t *testing.T) {
			svc, db := openWeekStartService(t)
			st := svc.Store()
			key, material, err := svc.MintKeyWithPolicy(ctx, service.MintKeyRequest{Label: "k", WeeklyQuotaMicroUSD: 1_000})
			if err != nil {
				t.Fatal(err)
			}
			if _, err := db.ExecContext(ctx, `UPDATE plugin_keys SET follow_plan_cycle = 0 WHERE id = ?`, key.ID); err != nil {
				t.Fatal(err)
			}
			if status := postWeekStart(t, svc, `{"week_start_day":`+string(rune('0'+int(boundary.Weekday())))+`}`); status != http.StatusOK {
				t.Fatalf("set week start = %d", status)
			}
			spendAt(t, st, db, key, "old", 500, boundary.Add(-time.Millisecond))
			spendAt(t, st, db, key, "new", 30, boundary)
			tc.arrange(t, st, db, key)

			listed, _ := listedKeys(t, svc)
			used := listed[key.ID]
			if used.Weekly == nil || *used.Weekly != tc.want {
				t.Fatalf("keys weekly used = %v, want %d", used.Weekly, tc.want)
			}
			if used.Daily != nil || used.Monthly != nil {
				t.Fatalf("periods without a limit must be omitted: %+v", used)
			}
			resp, err := lookupKey(ctx, svc, http.Header{"Authorization": []string{"Bearer " + material.Plaintext}}, nil)
			if err != nil {
				t.Fatal(err)
			}
			var lookup struct {
				Overview struct {
					Weekly       int64 `json:"weekly_micro_usd"`
					WeekStartDay int   `json:"week_start_day"`
				} `json:"overview"`
			}
			decodeBody(t, resp.StatusCode, resp.Body, &lookup)
			if lookup.Overview.Weekly != tc.want || lookup.Overview.WeekStartDay != int(boundary.Weekday()) {
				t.Fatalf("lookup = %+v, want weekly %d", lookup.Overview, tc.want)
			}
			left := money.MicroUSD(1_000 - tc.want)
			reserveAmount(t, st, key, "over", left+1, store.ErrWeeklyQuotaExceeded)
			reserveAmount(t, st, key, "exact", left, nil)
		})
	}
}

func reserveAmount(t *testing.T, st *store.Store, key store.PluginKey, id string, amount money.MicroUSD, want error) store.Reservation {
	t.Helper()
	reservation, err := st.Reserve(context.Background(), store.ReserveRequest{
		CallerID: key.CallerID, PluginKeyID: key.ID, IdempotencyKey: id, Model: "m", RequestTokenEstimate: 1, AmountMicroUSD: amount,
	})
	if !errors.Is(err, want) {
		t.Fatalf("reserve %d error = %v, want %v", amount, err, want)
	}
	return reservation
}

func spendAt(t *testing.T, st *store.Store, db *sql.DB, key store.PluginKey, id string, cost money.MicroUSD, at time.Time) {
	t.Helper()
	ctx := context.Background()
	reservation := reserveAmount(t, st, key, id, 0, nil)
	if _, err := st.Settle(ctx, store.Settlement{ReservationID: reservation.ID, Model: "m", CostMicroUSD: cost}); err != nil {
		t.Fatal(err)
	}
	if _, err := db.ExecContext(ctx, `UPDATE usage_ledger SET created_at_unix_ms = ? WHERE reservation_id = ?`, at.UnixMilli(), reservation.ID); err != nil {
		t.Fatal(err)
	}
}
