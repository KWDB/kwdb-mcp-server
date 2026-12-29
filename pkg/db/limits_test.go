package db

import (
	"context"
	"database/sql"
	"database/sql/driver"
	"errors"
	"io"
	"strings"
	"testing"
	"time"
)

type fakeTestDriver struct{}

func (fakeTestDriver) Open(string) (driver.Conn, error) {
	return nil, errors.New("fake driver must be opened through connector")
}

type fakeTestConnector struct {
	query func(ctx context.Context, query string, args []driver.NamedValue) (driver.Rows, error)
}

func (c *fakeTestConnector) Connect(context.Context) (driver.Conn, error) {
	return &fakeTestConn{query: c.query}, nil
}
func (c *fakeTestConnector) Driver() driver.Driver { return fakeTestDriver{} }

type fakeTestConn struct {
	query func(ctx context.Context, query string, args []driver.NamedValue) (driver.Rows, error)
}

func (c *fakeTestConn) Prepare(string) (driver.Stmt, error) {
	return nil, errors.New("prepare not supported")
}
func (c *fakeTestConn) Close() error { return nil }
func (c *fakeTestConn) PrepareContext(_ context.Context, q string) (driver.Stmt, error) {
	return c.Prepare(q)
}
func (c *fakeTestConn) BeginTx(context.Context, driver.TxOptions) (driver.Tx, error) {
	return c.Begin()
}
func (c *fakeTestConn) ExecContext(context.Context, string, []driver.NamedValue) (driver.Result, error) {
	return driver.RowsAffected(1), nil
}

func TestDynamicConnectionDiscardedAfterUse(t *testing.T) {
	database := sql.OpenDB(singleUseConnector{&fakeTestConnector{}})
	defer database.Close()
	database.SetMaxIdleConns(1)
	if _, err := database.ExecContext(context.Background(), "test"); err != nil {
		t.Fatal(err)
	}
	if n := database.Stats().OpenConnections; n != 0 {
		t.Fatalf("unexpected reused connections: %d", n)
	}
}
func (c *fakeTestConn) Begin() (driver.Tx, error) { return nil, errors.New("begin not supported") }
func (c *fakeTestConn) QueryContext(ctx context.Context, query string, args []driver.NamedValue) (driver.Rows, error) {
	return c.query(ctx, query, args)
}

type fakeTestRows struct {
	columns []string
	rows    [][]driver.Value
	index   int
}

func (r *fakeTestRows) Columns() []string { return r.columns }
func (r *fakeTestRows) Close() error      { return nil }
func (r *fakeTestRows) Next(dest []driver.Value) error {
	if r.index >= len(r.rows) {
		return io.EOF
	}
	row := r.rows[r.index]
	r.index++
	for i := range dest {
		if i < len(row) {
			dest[i] = row[i]
		} else {
			dest[i] = nil
		}
	}
	return nil
}

func newFakeDB(t *testing.T, query func(ctx context.Context, query string, args []driver.NamedValue) (driver.Rows, error)) *sql.DB {
	t.Helper()
	sqlDB := sql.OpenDB(&fakeTestConnector{query: query})
	t.Cleanup(func() { _ = sqlDB.Close() })
	return sqlDB
}

func TestQueryTableLimitedEnforcesRowLimit(t *testing.T) {
	sqlDB := newFakeDB(t, func(context.Context, string, []driver.NamedValue) (driver.Rows, error) {
		return &fakeTestRows{
			columns: []string{"n"},
			rows:    [][]driver.Value{{int64(1)}, {int64(2)}, {int64(3)}},
		}, nil
	})

	_, _, err := queryTableLimited(context.Background(), sqlDB, "SELECT n", nil, QueryLimits{Timeout: time.Second, MaxRows: 2, MaxBytes: 1024})
	if err == nil {
		t.Fatal("expected row limit error")
	}
	if !errors.Is(err, ErrResultTooLarge) || !strings.Contains(err.Error(), "row limit") {
		t.Fatalf("error = %v, want ErrResultTooLarge row limit", err)
	}

	cols, rows, err := queryTableLimited(context.Background(), sqlDB, "SELECT n", nil, QueryLimits{Timeout: time.Second, MaxRows: 3, MaxBytes: 1024})
	if err != nil {
		t.Fatalf("exact-limit query failed: %v", err)
	}
	if len(cols) != 1 || len(rows) != 3 {
		t.Fatalf("got %d columns and %d rows, want 1 and 3", len(cols), len(rows))
	}
}

func TestQueryTableLimitedEnforcesByteLimit(t *testing.T) {
	rowValue := "0123456789"
	sqlDB := newFakeDB(t, func(context.Context, string, []driver.NamedValue) (driver.Rows, error) {
		return &fakeTestRows{
			columns: []string{"a"},
			rows:    [][]driver.Value{{rowValue}, {rowValue}},
		}, nil
	})

	// Column name "a" (1 byte) + first value (10 bytes) = 11; a second
	// 10-byte value would exceed a 20-byte budget.
	_, _, err := queryTableLimited(context.Background(), sqlDB, "SELECT a", nil, QueryLimits{Timeout: time.Second, MaxRows: 10, MaxBytes: 20})
	if err == nil {
		t.Fatal("expected byte limit error")
	}
	if !errors.Is(err, ErrResultTooLarge) || !strings.Contains(err.Error(), "byte limit") {
		t.Fatalf("error = %v, want ErrResultTooLarge byte limit", err)
	}
	if strings.Contains(err.Error(), rowValue) {
		t.Errorf("byte limit error leaked row data: %q", err.Error())
	}

	cols, rows, err := queryTableLimited(context.Background(), sqlDB, "SELECT a", nil, QueryLimits{Timeout: time.Second, MaxRows: 10, MaxBytes: 21})
	if err != nil {
		t.Fatalf("exact byte budget query failed: %v", err)
	}
	if len(cols) != 1 || len(rows) != 2 || rows[0][0] != rowValue {
		t.Fatalf("unexpected result: %v %v", cols, rows)
	}
}

func TestQueryTableLimitedLargeBinaryRejectedBeforeMaterializingMap(t *testing.T) {
	big := make([]byte, 8192)
	for i := range big {
		big[i] = 'z'
	}
	sqlDB := newFakeDB(t, func(context.Context, string, []driver.NamedValue) (driver.Rows, error) {
		return &fakeTestRows{columns: []string{"blob"}, rows: [][]driver.Value{{big}}}, nil
	})

	_, _, err := queryTableLimited(context.Background(), sqlDB, "SELECT blob", nil, QueryLimits{Timeout: time.Second, MaxRows: 10, MaxBytes: 1024})
	if !errors.Is(err, ErrResultTooLarge) {
		t.Fatalf("error = %v, want ErrResultTooLarge", err)
	}
	if strings.Contains(err.Error(), strings.Repeat("z", 16)) {
		t.Errorf("byte limit error leaked row bytes")
	}
}

func TestQueryTableLimitedTimeout(t *testing.T) {
	sqlDB := newFakeDB(t, func(ctx context.Context, _ string, _ []driver.NamedValue) (driver.Rows, error) {
		<-ctx.Done()
		return nil, ctx.Err()
	})

	limits := QueryLimits{Timeout: 30 * time.Millisecond, MaxRows: 10, MaxBytes: 1024}
	ctx, cancel := withQueryTimeout(context.Background(), limits)
	defer cancel()

	start := time.Now()
	_, _, err := queryTableLimited(ctx, sqlDB, "SELECT slow", nil, limits)
	elapsed := time.Since(start)
	if err == nil {
		t.Fatal("expected timeout error")
	}
	if !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("error = %v, want context.DeadlineExceeded", err)
	}
	if elapsed < 20*time.Millisecond || elapsed > 2*time.Second {
		t.Errorf("timeout elapsed = %v, want roughly 30ms", elapsed)
	}
}

func TestWithQueryTimeoutHonorsEarlierParentDeadline(t *testing.T) {
	parent, cancelParent := context.WithTimeout(context.Background(), 20*time.Millisecond)
	defer cancelParent()

	ctx, cancel := withQueryTimeout(parent, QueryLimits{Timeout: 5 * time.Second})
	defer cancel()
	deadline, ok := ctx.Deadline()
	if !ok {
		t.Fatal("expected a deadline")
	}
	parentDeadline, _ := parent.Deadline()
	if !deadline.Equal(parentDeadline) {
		t.Errorf("child deadline %v differs from earlier parent deadline %v", deadline, parentDeadline)
	}
	<-ctx.Done()
	if !errors.Is(ctx.Err(), context.DeadlineExceeded) {
		t.Errorf("ctx.Err() = %v, want DeadlineExceeded", ctx.Err())
	}
}

func TestNormalizeQueryLimitsDefaultsAndCaps(t *testing.T) {
	got := normalizeQueryLimits(QueryLimits{})
	if got.Timeout != DefaultQueryTimeout || got.MaxRows != DefaultMaxResultRows || got.MaxBytes != DefaultMaxResultBytes {
		t.Errorf("zero limits normalized to %+v, want defaults", got)
	}
	got = normalizeQueryLimits(QueryLimits{Timeout: 24 * time.Hour, MaxRows: 1 << 30, MaxBytes: 1 << 40})
	if got.Timeout != maxQueryTimeout || got.MaxRows != maxResultRowsCap || got.MaxBytes != maxResultBytesCap {
		t.Errorf("oversized limits not capped: %+v", got)
	}

	old := DefaultQueryLimits
	defer func() { DefaultQueryLimits = old }()
	DefaultQueryLimits = QueryLimits{Timeout: 5 * time.Second, MaxRows: 7, MaxBytes: 77}
	if cur := currentQueryLimits(); cur.Timeout != 5*time.Second || cur.MaxRows != 7 || cur.MaxBytes != 77 {
		t.Errorf("currentQueryLimits = %+v", cur)
	}
}

func TestQueryRowsLimitedMapsColumnsAndNormalizes(t *testing.T) {
	sqlDB := newFakeDB(t, func(context.Context, string, []driver.NamedValue) (driver.Rows, error) {
		return &fakeTestRows{
			columns: []string{"name", "payload"},
			rows:    [][]driver.Value{{"alice", []byte("bytes")}},
		}, nil
	})

	rows, err := queryRowsLimited(context.Background(), sqlDB, "SELECT name, payload", nil, QueryLimits{Timeout: time.Second, MaxRows: 10, MaxBytes: 1024})
	if err != nil {
		t.Fatalf("queryRowsLimited returned error: %v", err)
	}
	if len(rows) != 1 || rows[0]["name"] != "alice" || rows[0]["payload"] != "bytes" {
		t.Fatalf("unexpected rows: %#v", rows)
	}

	emptyDB := newFakeDB(t, func(context.Context, string, []driver.NamedValue) (driver.Rows, error) {
		return &fakeTestRows{columns: []string{"name"}}, nil
	})
	empty, err := queryRowsLimited(context.Background(), emptyDB, "SELECT name WHERE false", nil, QueryLimits{Timeout: time.Second, MaxRows: 10, MaxBytes: 1024})
	if err != nil {
		t.Fatalf("empty query returned error: %v", err)
	}
	if empty != nil {
		t.Errorf("empty result should be nil, got %#v", empty)
	}
}
