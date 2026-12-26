package store

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"testing"
	"time"
)

// Cancelling a read interrupts the only connection, so this guards the writes
// that queue behind it.
func TestCancelledReadsNeverDisturbWrites(t *testing.T) {
	st := newTestStore(t)
	defer st.Close()
	const rounds = 300
	const read = `WITH RECURSIVE c(x) AS (SELECT 1 UNION ALL SELECT x+1 FROM c WHERE x < ?) SELECT COUNT(*) FROM c`
	var interrupted, completed int
	for round := range rounds {
		// Short reads finish near the cancellation; long ones never finish first.
		depth := 100_000_000
		if round%2 == 1 {
			depth = 200 * (round%20 + 1)
		}
		delay := time.Duration(round%40) * 250 * time.Microsecond

		ctx, cancel := context.WithCancel(context.Background())
		readDone := make(chan error, 1)
		go func() {
			var count int
			readDone <- st.db.QueryRowContext(ctx, read, depth).Scan(&count)
		}()
		// Let the read take the connection, so the cancellation hits a running
		// statement with the write queued behind it.
		for st.DB().Stats().InUse == 0 && len(readDone) == 0 {
			time.Sleep(10 * time.Microsecond)
		}
		writeDone := make(chan error, 1)
		go func() { writeDone <- insertCallerInTransaction(st, fmt.Sprintf("round-%d", round)) }()
		time.Sleep(delay)
		cancel()

		switch err := <-readDone; {
		case err == nil:
			completed++
		case errors.Is(err, context.Canceled):
			interrupted++
		default:
			t.Fatalf("round %d read: %v", round, err)
		}
		if err := <-writeDone; err != nil {
			t.Fatalf("round %d write: %v", round, err)
		}
	}
	var count int
	if err := st.db.QueryRowContext(context.Background(), `SELECT COUNT(*) FROM callers WHERE id LIKE 'round-%'`).Scan(&count); err != nil {
		t.Fatal(err)
	}
	if count != rounds {
		t.Fatalf("rows = %d, want %d", count, rounds)
	}
	if interrupted == 0 || completed == 0 {
		t.Fatalf("interrupted=%d completed=%d: both outcomes must be exercised", interrupted, completed)
	}
	t.Logf("interrupted=%d completed=%d", interrupted, completed)
}

func insertCallerInTransaction(st *Store, id string) error {
	ctx := context.Background()
	tx, err := st.db.BeginTx(ctx, &sql.TxOptions{})
	if err != nil {
		return err
	}
	defer tx.Rollback()
	if _, err := tx.ExecContext(ctx, `INSERT INTO callers(
		id, display_name, quota_micro_usd, enabled, created_at_unix_ms, updated_at_unix_ms
	) VALUES (?, '', 0, 1, 0, 0)`, id); err != nil {
		return err
	}
	return tx.Commit()
}
