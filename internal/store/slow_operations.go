package store

import (
	"context"
	"database/sql"
	"database/sql/driver"
	"errors"
	"fmt"
	"log"
	"runtime"
	"strings"
	"time"
)

// slowOperationThreshold applies to wait plus run time.
const slowOperationThreshold = 3 * time.Second

// ReportSlowOperation delivers one slow-operation warning.
var ReportSlowOperation = func(message string) { log.Print(message) }

// operationObserver is shared by the pool and connection wrappers: database/sql
// hides the wait for a connection, and only the driver sees when an operation
// receives and returns one.
type operationObserver struct {
	threshold time.Duration
	report    func(message string)
}

func newOperationObserver() *operationObserver {
	return &operationObserver{
		threshold: slowOperationThreshold,
		// Reports are raised while the only connection is still held.
		report: func(message string) { go ReportSlowOperation(message) },
	}
}

// Messages carry only the operation name and durations, never SQL or arguments.
func (o *operationObserver) finished(op *databaseOperation) {
	now := time.Now()
	if now.Sub(op.start) <= o.threshold {
		return
	}
	o.report(fmt.Sprintf("credit-manager: slow database operation %s: waited %d ms for the connection, ran %d ms",
		op.name, op.acquired.Sub(op.start).Milliseconds(), now.Sub(op.acquired).Milliseconds()))
}

func (o *operationObserver) failed(op *databaseOperation) {
	waited := time.Since(op.start)
	if !op.acquired.IsZero() || waited <= o.threshold {
		return
	}
	o.report(fmt.Sprintf("credit-manager: slow database operation %s: gave up after waiting %d ms for the connection",
		op.name, waited.Milliseconds()))
}

type databaseOperation struct {
	name     string
	start    time.Time
	acquired time.Time
}

type databaseOperationKey struct{}

// withDatabaseOperation names the operation after the caller of its caller.
func withDatabaseOperation(ctx context.Context) (context.Context, *databaseOperation) {
	var callers [1]uintptr
	runtime.Callers(3, callers[:])
	frame, _ := runtime.CallersFrames(callers[:]).Next()
	op := &databaseOperation{
		name:  frame.Function[strings.LastIndexByte(frame.Function, '/')+1:],
		start: time.Now(),
	}
	return context.WithValue(ctx, databaseOperationKey{}, op), op
}

// observedDB keeps the signatures of *sql.DB so query call sites stay unchanged.
type observedDB struct {
	*sql.DB
	observer *operationObserver
}

func (db *observedDB) QueryContext(ctx context.Context, query string, args ...any) (*sql.Rows, error) {
	ctx, op := withDatabaseOperation(ctx)
	rows, err := db.DB.QueryContext(ctx, query, args...)
	if err != nil {
		db.observer.failed(op)
	}
	return rows, err
}

func (db *observedDB) QueryRowContext(ctx context.Context, query string, args ...any) *sql.Row {
	ctx, op := withDatabaseOperation(ctx)
	row := db.DB.QueryRowContext(ctx, query, args...)
	if row.Err() != nil {
		db.observer.failed(op)
	}
	return row
}

func (db *observedDB) ExecContext(ctx context.Context, query string, args ...any) (sql.Result, error) {
	ctx, op := withDatabaseOperation(ctx)
	result, err := db.DB.ExecContext(ctx, query, args...)
	if err != nil {
		db.observer.failed(op)
	}
	return result, err
}

func (db *observedDB) BeginTx(ctx context.Context, opts *sql.TxOptions) (*sql.Tx, error) {
	ctx, op := withDatabaseOperation(ctx)
	tx, err := db.DB.BeginTx(ctx, opts)
	if err != nil {
		db.observer.failed(op)
	}
	return tx, err
}

// sqliteConn lists every optional interface the wrapper has to pass through.
type sqliteConn interface {
	driver.Conn
	driver.ConnBeginTx
	driver.ConnPrepareContext
	driver.ExecerContext
	driver.QueryerContext
	driver.Pinger
	driver.SessionResetter
	driver.Validator
}

type observedConnector struct {
	driver   driver.Driver
	dsn      string
	observer *operationObserver
}

func (c *observedConnector) Connect(context.Context) (driver.Conn, error) {
	conn, err := c.driver.Open(c.dsn)
	if err != nil {
		return nil, err
	}
	full, ok := conn.(sqliteConn)
	if !ok {
		return nil, errors.Join(fmt.Errorf("sqlite driver connection %T lacks a required interface", conn), conn.Close())
	}
	return &observedConn{sqliteConn: full, observer: c.observer}, nil
}

func (c *observedConnector) Driver() driver.Driver { return c.driver }

// observedConn tracks the operation holding the connection. database/sql
// serializes calls on a connection, so current needs no lock.
type observedConn struct {
	sqliteConn
	observer *operationObserver
	current  *databaseOperation
}

// acquire starts the run time. Statements inside a transaction keep the
// transaction's operation.
func (c *observedConn) acquire(ctx context.Context) {
	if c.current != nil {
		return
	}
	if op, ok := ctx.Value(databaseOperationKey{}).(*databaseOperation); ok {
		op.acquired = time.Now()
		c.current = op
	}
}

func (c *observedConn) release() {
	if c.current != nil {
		c.observer.finished(c.current)
		c.current = nil
	}
}

func (c *observedConn) QueryContext(ctx context.Context, query string, args []driver.NamedValue) (driver.Rows, error) {
	c.acquire(ctx)
	return c.sqliteConn.QueryContext(ctx, query, args)
}

func (c *observedConn) ExecContext(ctx context.Context, query string, args []driver.NamedValue) (driver.Result, error) {
	c.acquire(ctx)
	return c.sqliteConn.ExecContext(ctx, query, args)
}

func (c *observedConn) BeginTx(ctx context.Context, opts driver.TxOptions) (driver.Tx, error) {
	c.acquire(ctx)
	return c.sqliteConn.BeginTx(ctx, opts)
}

// IsValid runs on every return of the connection to the pool.
func (c *observedConn) IsValid() bool {
	c.release()
	return c.sqliteConn.IsValid()
}

func (c *observedConn) Close() error {
	c.release()
	return c.sqliteConn.Close()
}
