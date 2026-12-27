package management

import (
	"context"
	"net/http"
	"testing"
	"time"

	"github.com/yuluo688/credit-manager/internal/service"

	"github.com/router-for-me/CLIProxyAPI/v8/sdk/pluginapi"
)

func postTimezone(t *testing.T, svc *service.Service, body string) int {
	t.Helper()
	resp, err := setTimezone(context.Background(), svc, []byte(body))
	if err != nil {
		t.Fatal(err)
	}
	return resp.StatusCode
}

func listedTimezone(t *testing.T, svc *service.Service) string {
	t.Helper()
	resp, err := listKeys(context.Background(), svc, nil)
	if err != nil {
		t.Fatal(err)
	}
	var body struct {
		Timezone *string `json:"timezone"`
	}
	decodeBody(t, resp.StatusCode, resp.Body, &body)
	if body.Timezone == nil {
		t.Fatal("keys response has no timezone")
	}
	return *body.Timezone
}

func TestTimezoneAPI(t *testing.T) {
	svc, db := openWeekStartService(t)
	if got := listedTimezone(t, svc); got != "" {
		t.Fatalf("default timezone = %q", got)
	}
	if status := postTimezone(t, svc, `{"timezone":"Asia/Tehran"}`); status != http.StatusOK {
		t.Fatalf("set = %d", status)
	}
	for _, body := range []string{`{}`, `{"timezone":null}`, `{"timezone":3}`, `{"timezone":"Local"}`, `{"timezone":"Mars/Olympus"}`, `nope`} {
		if status := postTimezone(t, svc, body); status != http.StatusBadRequest {
			t.Fatalf("%s = %d, want 400", body, status)
		}
	}
	if got := listedTimezone(t, svc); got != "Asia/Tehran" {
		t.Fatalf("timezone = %q", got)
	}
	if _, err := db.Exec(`UPDATE plugin_settings SET value = 'Mars/Olympus' WHERE key = 'timezone'`); err != nil {
		t.Fatal(err)
	}
	if got := listedTimezone(t, svc); got != "" {
		t.Fatalf("corrupt timezone = %q, want unset", got)
	}
	if status := postTimezone(t, svc, `{"timezone":""}`); status != http.StatusOK {
		t.Fatalf("unset = %d", status)
	}
	for _, route := range Routes() {
		if route.Method == http.MethodPost && route.Path == "credit-manager/keys/timezone" {
			return
		}
	}
	t.Fatal("timezone route is not registered")
}

func TestLookupRangeAndConsoleTodayFollowTimezone(t *testing.T) {
	ctx := context.Background()
	svc, db := openWeekStartService(t)
	st := svc.Store()
	key, material, err := svc.MintKeyWithPolicy(ctx, service.MintKeyRequest{Label: "k"})
	if err != nil {
		t.Fatal(err)
	}
	const offset = 3*time.Hour + 30*time.Minute
	midnight := func(shift time.Duration) time.Time {
		local := time.Now().UTC().Add(shift)
		return time.Date(local.Year(), local.Month(), local.Day(), 0, 0, 0, 0, time.UTC).Add(-shift)
	}
	tehran, utc := midnight(offset), midnight(0)
	spendAt(t, st, db, key, "tehran-before", 1, tehran.Add(-time.Millisecond))
	spendAt(t, st, db, key, "tehran-at", 10, tehran)
	spendAt(t, st, db, key, "utc-before", 100, utc.Add(-time.Millisecond))
	spendAt(t, st, db, key, "utc-at", 1000, utc)
	spendAt(t, st, db, key, "old", 10000, tehran.AddDate(0, 0, -20))

	sumSince := func(start time.Time) int64 {
		var sum int64
		if err := db.QueryRow(`SELECT COALESCE(SUM(cost_micro_usd), 0) FROM usage_ledger WHERE created_at_unix_ms >= ?`, start.UnixMilli()).Scan(&sum); err != nil {
			t.Fatal(err)
		}
		return sum
	}
	lookup := func(query map[string][]string) (int, int64, string) {
		t.Helper()
		resp, err := lookupKey(ctx, svc, http.Header{"Authorization": []string{"Bearer " + material.Plaintext}}, query)
		if err != nil {
			t.Fatal(err)
		}
		if resp.StatusCode != http.StatusOK {
			return resp.StatusCode, 0, ""
		}
		var body struct {
			Summary struct {
				Cost int64 `json:"cost_micro_usd"`
			} `json:"usage_summary"`
			Overview struct {
				Timezone string `json:"timezone"`
			} `json:"overview"`
		}
		decodeBody(t, resp.StatusCode, resp.Body, &body)
		return resp.StatusCode, body.Summary.Cost, body.Overview.Timezone
	}
	// The console's own "today" start, which only a configured zone replaces.
	browserFrom := tehran.AddDate(0, 0, -30).Format(time.RFC3339)
	consoleQuery := map[string][]string{"range": {"today"}, "from": {browserFrom}}
	console := func() (overview, summary int64) {
		t.Helper()
		type totals struct {
			Summary struct {
				Cost int64 `json:"cost_micro_usd"`
			} `json:"usage_summary"`
			ByModel []struct {
				Cost int64 `json:"cost_micro_usd"`
			} `json:"by_model"`
		}
		var first, second totals
		resp, err := getOverview(ctx, svc, consoleQuery)
		if err != nil {
			t.Fatal(err)
		}
		decodeBody(t, resp.StatusCode, resp.Body, &first)
		resp, err = usageSummary(ctx, svc, consoleQuery)
		if err != nil {
			t.Fatal(err)
		}
		decodeBody(t, resp.StatusCode, resp.Body, &second)
		for _, item := range second.ByModel {
			summary += item.Cost
		}
		return first.Summary.Cost, summary
	}
	listedCount := func(query map[string][]string) int64 {
		t.Helper()
		resp, err := listUsage(ctx, svc, query)
		if err != nil {
			t.Fatal(err)
		}
		var body struct {
			Total int64 `json:"total"`
		}
		decodeBody(t, resp.StatusCode, resp.Body, &body)
		return body.Total
	}

	check := func(zone string, start time.Time) {
		t.Helper()
		for value, days := range map[string]int{"today": 1, "7": 7, "30": 30, "90": 90} {
			status, cost, got := lookup(map[string][]string{"range": {value}})
			if status != http.StatusOK || got != zone || cost != sumSince(start.AddDate(0, 0, 1-days)) {
				t.Fatalf("zone %q range %s = %d %d %q, want %d", zone, value, status, cost, got, sumSince(start.AddDate(0, 0, 1-days)))
			}
		}
		wantConsole, wantCount := sumSince(start), int64(0)
		if zone == "" {
			wantConsole = sumSince(tehran.AddDate(0, 0, -30))
		}
		if overview, summary := console(); overview != wantConsole || summary != wantConsole {
			t.Fatalf("zone %q console today = %d/%d, want %d", zone, overview, summary, wantConsole)
		}
		since := start
		if zone == "" {
			since = tehran.AddDate(0, 0, -30)
		}
		if err := db.QueryRow(`SELECT COUNT(1) FROM usage_ledger WHERE created_at_unix_ms >= ?`, since.UnixMilli()).Scan(&wantCount); err != nil {
			t.Fatal(err)
		}
		if got := listedCount(consoleQuery); got != wantCount {
			t.Fatalf("zone %q console rows = %d, want %d", zone, got, wantCount)
		}
	}
	check("", utc)
	if status := postTimezone(t, svc, `{"timezone":"Asia/Tehran"}`); status != http.StatusOK {
		t.Fatalf("set = %d", status)
	}
	check("Asia/Tehran", tehran)

	// A bare from is what Keeper sends and is never replaced.
	if got := listedCount(map[string][]string{"from": {browserFrom}}); got != 5 {
		t.Fatalf("bare from rows = %d, want 5", got)
	}
	for _, value := range []string{"8", "yesterday", "-1"} {
		if status, _, _ := lookup(map[string][]string{"range": {value}}); status != http.StatusBadRequest {
			t.Fatalf("range %s = %d, want 400", value, status)
		}
	}
}

func TestConsoleUsageFilterErrorStatus(t *testing.T) {
	ctx := context.Background()
	svc, db := openWeekStartService(t)
	if _, err := db.Exec(`DROP TABLE plugin_settings`); err != nil {
		t.Fatal(err)
	}
	for name, handler := range map[string]func(context.Context, *service.Service, map[string][]string) (pluginapi.ManagementResponse, error){
		"overview": getOverview, "usage": listUsage, "summary": usageSummary,
	} {
		for _, tc := range []struct {
			query map[string][]string
			want  int
		}{
			{map[string][]string{"range": {"today"}}, http.StatusInternalServerError},
			{map[string][]string{"range": {"today"}, "from": {"nope"}}, http.StatusBadRequest},
		} {
			resp, err := handler(ctx, svc, tc.query)
			if err != nil {
				t.Fatal(err)
			}
			if resp.StatusCode != tc.want {
				t.Errorf("%s %v = %d, want %d", name, tc.query, resp.StatusCode, tc.want)
			}
		}
	}
}
