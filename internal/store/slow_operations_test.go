package store

import (
	"context"
	"database/sql/driver"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"testing"
	"time"
)

var slowDurations = regexp.MustCompile(`waited (\d+) ms for the connection, ran (\d+) ms`)

func observedTestStore(t *testing.T) (*Store, <-chan string) {
	t.Helper()
	st := newTestStore(t)
	t.Cleanup(func() { _ = st.Close() })
	reports := make(chan string, 16)
	st.db.observer.threshold = 50 * time.Millisecond
	st.db.observer.report = func(message string) { reports <- message }
	return st, reports
}

// onlyReport relies on reports being synchronous in tests: once the operation
// has released its connection, every message is already in the channel.
func onlyReport(t *testing.T, reports <-chan string) string {
	t.Helper()
	select {
	case message := <-reports:
		if len(reports) != 0 {
			t.Fatalf("extra report after %q: %q", message, <-reports)
		}
		return message
	case <-time.After(2 * time.Second):
		t.Fatal("no slow operation report")
		return ""
	}
}

func reportedTimes(t *testing.T, message string) (wait, run int) {
	t.Helper()
	match := slowDurations.FindStringSubmatch(message)
	if match == nil {
		t.Fatalf("message has no durations: %q", message)
	}
	wait, _ = strconv.Atoi(match[1])
	run, _ = strconv.Atoi(match[2])
	return wait, run
}

func TestSlowOperationReportsWaitSeparately(t *testing.T) {
	st, reports := observedTestStore(t)
	held, err := st.DB().Conn(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	finished := make(chan error, 1)
	go func() {
		_, err := st.ListCallers(context.Background(), 1)
		finished <- err
	}()
	time.Sleep(150 * time.Millisecond)
	if err := held.Close(); err != nil {
		t.Fatal(err)
	}
	if err := <-finished; err != nil {
		t.Fatal(err)
	}
	message := onlyReport(t, reports)
	if !strings.Contains(message, "store.(*Store).ListCallers:") {
		t.Fatalf("operation name missing: %q", message)
	}
	if wait, run := reportedTimes(t, message); wait < 100 || run >= wait {
		t.Fatalf("wait=%d run=%d", wait, run)
	}
}

func TestSlowOperationReportsTransactionHoldTime(t *testing.T) {
	st, reports := observedTestStore(t)
	tx, err := st.db.BeginTx(context.Background(), nil)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := tx.ExecContext(context.Background(), `SELECT 1`); err != nil {
		t.Fatal(err)
	}
	time.Sleep(100 * time.Millisecond)
	if err := tx.Commit(); err != nil {
		t.Fatal(err)
	}
	if _, run := reportedTimes(t, onlyReport(t, reports)); run < 100 {
		t.Fatalf("run=%d", run)
	}
}

func TestSlowOperationReportsRowsUntilClosed(t *testing.T) {
	st, reports := observedTestStore(t)
	rows, err := st.db.QueryContext(context.Background(), `SELECT id FROM callers`)
	if err != nil {
		t.Fatal(err)
	}
	time.Sleep(100 * time.Millisecond)
	if err := rows.Close(); err != nil {
		t.Fatal(err)
	}
	if _, run := reportedTimes(t, onlyReport(t, reports)); run < 100 {
		t.Fatalf("run=%d", run)
	}
}

func TestSlowOperationReportsAbandonedWait(t *testing.T) {
	st, reports := observedTestStore(t)
	held, err := st.DB().Conn(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	defer held.Close()
	attempts := map[string]func(context.Context) error{
		"query": func(ctx context.Context) error { _, err := st.ListCallers(ctx, 1); return err },
		"row":   func(ctx context.Context) error { _, err := st.GetCaller(ctx, "caller"); return err },
		"exec": func(ctx context.Context) error {
			_, err := st.db.ExecContext(ctx, `SELECT 1`)
			return err
		},
		"transaction": func(ctx context.Context) error {
			_, err := st.db.BeginTx(ctx, nil)
			return err
		},
	}
	for name, attempt := range attempts {
		ctx, cancel := context.WithTimeout(context.Background(), 100*time.Millisecond)
		err := attempt(ctx)
		cancel()
		if err == nil {
			t.Fatalf("%s: expected the wait to be abandoned", name)
		}
		if message := onlyReport(t, reports); !strings.Contains(message, "gave up after waiting") {
			t.Fatalf("%s: %q", name, message)
		}
	}
}

func TestFastOperationIsNotReported(t *testing.T) {
	st, reports := observedTestStore(t)
	st.db.observer.threshold = slowOperationThreshold
	if _, err := st.ListCallers(context.Background(), 1); err != nil {
		t.Fatal(err)
	}
	if len(reports) != 0 {
		t.Fatalf("unexpected report: %q", <-reports)
	}
}

func TestSlowOperationMessageHasNoArguments(t *testing.T) {
	st, reports := observedTestStore(t)
	const marker = "unique-argument-marker"
	rows, err := st.db.QueryContext(context.Background(), `SELECT id FROM callers WHERE id <> ?`, marker)
	if err != nil {
		t.Fatal(err)
	}
	time.Sleep(100 * time.Millisecond)
	if err := rows.Close(); err != nil {
		t.Fatal(err)
	}
	message := onlyReport(t, reports)
	if strings.Contains(message, marker) || strings.Contains(strings.ToUpper(message), "SELECT") {
		t.Fatalf("message leaks query data: %q", message)
	}
}

// A driver upgrade that adds one of these interfaces would be hidden by the
// wrapper and silently change argument or column conversion.
func TestDriverConnectionInterfaces(t *testing.T) {
	st, _ := observedTestStore(t)
	conn, err := st.DB().Conn(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	defer conn.Close()
	err = conn.Raw(func(raw any) error {
		observed, ok := raw.(*observedConn)
		if !ok {
			t.Fatalf("connection is %T, want *observedConn", raw)
		}
		var inner any = observed.sqliteConn
		if _, ok := inner.(driver.NamedValueChecker); ok {
			t.Error("driver implements NamedValueChecker")
		}
		if _, ok := inner.(driver.ColumnConverter); ok {
			t.Error("driver implements ColumnConverter")
		}
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
}

func BenchmarkStoreGetCaller(b *testing.B) {
	ctx := context.Background()
	st, err := Open(ctx, filepath.Join(b.TempDir(), "credit-manager.db"), OpenOptions{BusyTimeout: time.Second})
	if err != nil {
		b.Fatal(err)
	}
	defer st.Close()
	if _, err := st.CreateCaller(ctx, CallerSpec{ID: "caller", Enabled: true}); err != nil {
		b.Fatal(err)
	}
	b.ReportAllocs()
	b.ResetTimer()
	for range b.N {
		if _, err := st.GetCaller(ctx, "caller"); err != nil {
			b.Fatal(err)
		}
	}
}
