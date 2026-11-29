package testutil

import (
	"context"
	"database/sql"
	"database/sql/driver"
	"io"
	"sync"
	"testing"

	"gorm.io/driver/postgres"
	"gorm.io/gorm"
	"gorm.io/gorm/logger"
)

// FakeStatement is one statement a FakeSQL was asked to run.
type FakeStatement struct {
	Query string
	Args  []any
}

// FakeSQL is an in-process database/sql driver that records every statement
// and answers it from Query or Exec, so code that uses GORM on Postgres can be
// tested without a database. Transactions are accepted and do nothing.
type FakeSQL struct {
	// Query answers a statement that returns rows. When nil, it returns none.
	Query func(query string, args []any) (columns []string, rows [][]any, err error)
	// Exec answers a statement that returns no rows. When nil, it reports one
	// affected row.
	Exec func(query string, args []any) (rowsAffected int64, err error)

	mu         sync.Mutex
	statements []FakeStatement
}

// GormDB opens a GORM Postgres handle on the fake.
func (f *FakeSQL) GormDB(t testing.TB) *gorm.DB {
	t.Helper()

	sqlDB := sql.OpenDB(fakeConnector{f: f})
	t.Cleanup(func() { _ = sqlDB.Close() })

	db, err := gorm.Open(postgres.New(postgres.Config{Conn: sqlDB}), &gorm.Config{Logger: logger.Discard})
	if err != nil {
		t.Fatalf("opening fake database: %v", err)
	}
	return db
}

// Statements returns the statements run so far, in order.
func (f *FakeSQL) Statements() []FakeStatement {
	f.mu.Lock()
	defer f.mu.Unlock()
	return append([]FakeStatement(nil), f.statements...)
}

func (f *FakeSQL) record(query string, named []driver.NamedValue) []any {
	args := make([]any, len(named))
	for i, nv := range named {
		args[i] = nv.Value
	}
	f.mu.Lock()
	f.statements = append(f.statements, FakeStatement{Query: query, Args: args})
	f.mu.Unlock()
	return args
}

type fakeConnector struct{ f *FakeSQL }

func (c fakeConnector) Connect(context.Context) (driver.Conn, error) { return fakeConn(c), nil }
func (c fakeConnector) Driver() driver.Driver                        { return fakeDriver{} }

type fakeDriver struct{}

func (fakeDriver) Open(string) (driver.Conn, error) { return nil, driver.ErrSkip }

type fakeConn struct{ f *FakeSQL }

func (c fakeConn) Prepare(string) (driver.Stmt, error) { return nil, driver.ErrSkip }
func (c fakeConn) Close() error                        { return nil }
func (c fakeConn) Begin() (driver.Tx, error)           { return fakeTx{}, nil }

func (c fakeConn) BeginTx(context.Context, driver.TxOptions) (driver.Tx, error) {
	return fakeTx{}, nil
}

func (c fakeConn) QueryContext(_ context.Context, query string, named []driver.NamedValue) (driver.Rows, error) {
	args := c.f.record(query, named)
	if c.f.Query == nil {
		return &fakeRows{}, nil
	}
	cols, rows, err := c.f.Query(query, args)
	if err != nil {
		return nil, err
	}
	return &fakeRows{columns: cols, rows: rows}, nil
}

func (c fakeConn) ExecContext(_ context.Context, query string, named []driver.NamedValue) (driver.Result, error) {
	args := c.f.record(query, named)
	if c.f.Exec == nil {
		return driver.RowsAffected(1), nil
	}
	n, err := c.f.Exec(query, args)
	if err != nil {
		return nil, err
	}
	return driver.RowsAffected(n), nil
}

type fakeTx struct{}

func (fakeTx) Commit() error   { return nil }
func (fakeTx) Rollback() error { return nil }

type fakeRows struct {
	columns []string
	rows    [][]any
	next    int
}

func (r *fakeRows) Columns() []string { return r.columns }
func (r *fakeRows) Close() error      { return nil }

func (r *fakeRows) Next(dest []driver.Value) error {
	if r.next >= len(r.rows) {
		return io.EOF
	}
	for i, v := range r.rows[r.next] {
		dest[i] = v
	}
	r.next++
	return nil
}
