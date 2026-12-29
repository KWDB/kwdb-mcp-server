package db

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"strconv"
	"time"

	"gitee.com/kwdb/kwdb-mcp-server/pkg/ctxutil"
)

// Result and timeout safety limits applied to every database operation.
const (
	// DefaultQueryTimeout bounds one database operation when the caller's
	// context has no earlier deadline.
	DefaultQueryTimeout = 30 * time.Second
	// DefaultMaxResultRows bounds the number of rows materialized for a query.
	DefaultMaxResultRows = 10000
	// DefaultMaxResultBytes bounds the cumulative size of returned column
	// names and values. String and byte values are counted at their exact
	// length; scalar values are charged a small fixed allowance.
	DefaultMaxResultBytes = 8 << 20

	maxQueryTimeout   = 5 * time.Minute
	maxResultRowsCap  = 1_000_000
	maxResultBytesCap = 256 << 20
)

// ErrResultTooLarge is wrapped by errors returned when a query exceeds the
// configured row or byte limit. The error text never includes row data.
var ErrResultTooLarge = errors.New("query result exceeds configured limit")

// QueryLimits bounds how long a query may run and how much result data may be
// materialized. Zero or negative fields fall back to the documented defaults;
// oversized values are capped.
type QueryLimits struct {
	Timeout  time.Duration
	MaxRows  int
	MaxBytes int
}

// DefaultQueryLimits are used by the package-level query helpers. Callers that
// need different budgets should copy, change and restore this value during
// startup/tests rather than mutating it per request.
var DefaultQueryLimits = QueryLimits{
	Timeout:  DefaultQueryTimeout,
	MaxRows:  DefaultMaxResultRows,
	MaxBytes: DefaultMaxResultBytes,
}

func normalizeQueryLimits(limits QueryLimits) QueryLimits {
	if limits.Timeout <= 0 {
		limits.Timeout = DefaultQueryTimeout
	}
	if limits.Timeout > maxQueryTimeout {
		limits.Timeout = maxQueryTimeout
	}
	if limits.MaxRows <= 0 {
		limits.MaxRows = DefaultMaxResultRows
	}
	if limits.MaxRows > maxResultRowsCap {
		limits.MaxRows = maxResultRowsCap
	}
	if limits.MaxBytes <= 0 {
		limits.MaxBytes = DefaultMaxResultBytes
	}
	if limits.MaxBytes > maxResultBytesCap {
		limits.MaxBytes = maxResultBytesCap
	}
	return limits
}

func currentQueryLimits() QueryLimits {
	return normalizeQueryLimits(DefaultQueryLimits)
}

func normalizeContext(ctx context.Context) context.Context {
	if ctx == nil {
		return context.Background()
	}
	return ctx
}

// withQueryTimeout attaches the configured SQL timeout. An earlier deadline
// already present on ctx always wins; cancellation propagates downstream.
func withQueryTimeout(ctx context.Context, limits QueryLimits) (context.Context, context.CancelFunc) {
	ctx = normalizeContext(ctx)
	limits = normalizeQueryLimits(limits)
	return context.WithTimeout(ctx, limits.Timeout)
}

// connectionTarget is the connection selection for one operation. A request
// scoped ctxutil.Target is authoritative: the legacy URI/explicit arguments
// are only used when no Target is present (InitDB compatibility and tests).
type connectionTarget struct {
	useDefault bool
	rawDSN     string
	request    bool
	redactor   *redactor
}

func resolveConnection(ctx context.Context, explicitURI string) (connectionTarget, error) {
	ctx = normalizeContext(ctx)
	if t := ctxutil.Target(ctx); t != nil {
		if t.DSN == "" {
			return connectionTarget{}, ErrMissingTargetDSN
		}
		if explicitURI != "" && explicitURI != t.DSN {
			return connectionTarget{}, ErrTargetMismatch
		}
		return connectionTarget{
			rawDSN:   t.DSN,
			request:  t.Request,
			redactor: newRedactor(t.DSN),
		}, nil
	}
	if explicitURI != "" {
		// Legacy WithURI calls without an explicit request target still get
		// the strict dynamic policy: they originate from client-supplied DSNs.
		return connectionTarget{
			rawDSN:   explicitURI,
			request:  true,
			redactor: newRedactor(explicitURI),
		}, nil
	}
	pm := GetPoolManager()
	return connectionTarget{
		useDefault: true,
		redactor:   pm.redactorSnapshot(),
	}, nil
}

// executeWithConnection routes an operation to the bounded dynamic pool for a
// resolved target, or to the legacy default pool only when neither a target
// nor an explicit URI was supplied.
func executeWithConnection(ctx context.Context, explicitURI string, fn func(*sql.DB) error) error {
	ctx = normalizeContext(ctx)
	target, err := resolveConnection(ctx, explicitURI)
	if err != nil {
		return err
	}
	if target.useDefault {
		err := GetPoolManager().ExecuteWithConnection(ctx, fn)
		return target.redactor.sanitizeError(err)
	}
	return GetMultiPoolManager().executeTarget(ctx, target.rawDSN, target.request, fn)
}

type queryExecutor interface {
	QueryContext(ctx context.Context, query string, args ...any) (*sql.Rows, error)
}

func rawValueBytes(raw interface{}) int {
	switch v := raw.(type) {
	case nil:
		return 0
	case []byte:
		return len(v)
	case string:
		return len(v)
	case time.Time:
		return 24
	default:
		return 16
	}
}

func interfaceString(v interface{}) string {
	switch t := v.(type) {
	case string:
		return t
	case []byte:
		return string(t)
	case nil:
		return ""
	default:
		return fmt.Sprint(t)
	}
}

func interfaceBool(v interface{}) bool {
	switch t := v.(type) {
	case bool:
		return t
	case string:
		if b, err := strconv.ParseBool(t); err == nil {
			return b
		}
		return t == "t" || t == "1"
	case []byte:
		return interfaceBool(string(t))
	default:
		return false
	}
}

// queryTableLimited runs query with args on q and materializes at most
// limits.MaxRows rows / limits.MaxBytes bytes. Driver errors are returned
// wrapped; callers sanitize them at the public boundary.
func queryTableLimited(ctx context.Context, q queryExecutor, query string, args []interface{}, limits QueryLimits) ([]string, [][]interface{}, error) {
	limits = normalizeQueryLimits(limits)
	ctx = normalizeContext(ctx)
	rows, err := q.QueryContext(ctx, query, args...)
	if err != nil {
		return nil, nil, fmt.Errorf("query execution failed: %w", err)
	}
	defer rows.Close()

	columns, err := rows.Columns()
	if err != nil {
		return nil, nil, fmt.Errorf("failed to read result columns: %w", err)
	}

	totalBytes := 0
	for _, col := range columns {
		totalBytes += len(col)
	}
	if totalBytes > limits.MaxBytes {
		return nil, nil, fmt.Errorf("%w: byte limit of %d exceeded", ErrResultTooLarge, limits.MaxBytes)
	}

	values := make([]interface{}, len(columns))
	valuePtrs := make([]interface{}, len(columns))
	for i := range values {
		valuePtrs[i] = &values[i]
	}

	var result [][]interface{}
	for rows.Next() {
		if len(result) >= limits.MaxRows {
			return nil, nil, fmt.Errorf("%w: row limit of %d exceeded", ErrResultTooLarge, limits.MaxRows)
		}
		if err := rows.Scan(valuePtrs...); err != nil {
			return nil, nil, fmt.Errorf("failed to scan result row: %w", err)
		}
		row := make([]interface{}, len(columns))
		for i := range columns {
			size := rawValueBytes(values[i])
			if size > limits.MaxBytes-totalBytes {
				return nil, nil, fmt.Errorf("%w: byte limit of %d exceeded", ErrResultTooLarge, limits.MaxBytes)
			}
			totalBytes += size
			row[i] = normalizeSQLValue(values[i])
		}
		result = append(result, row)
	}
	if err := rows.Err(); err != nil {
		return nil, nil, fmt.Errorf("failed to read result rows: %w", err)
	}
	return columns, result, nil
}

func queryRowsLimited(ctx context.Context, q queryExecutor, query string, args []interface{}, limits QueryLimits) ([]map[string]interface{}, error) {
	columns, rows, err := queryTableLimited(ctx, q, query, args, limits)
	if err != nil {
		return nil, err
	}
	if len(rows) == 0 {
		return nil, nil
	}
	result := make([]map[string]interface{}, 0, len(rows))
	for _, values := range rows {
		row := make(map[string]interface{}, len(columns))
		for i, col := range columns {
			row[col] = values[i]
		}
		result = append(result, row)
	}
	return result, nil
}

func executeReadQuery(ctx context.Context, explicitURI, query string, args ...interface{}) ([]map[string]interface{}, error) {
	ctx = normalizeContext(ctx)
	limits := currentQueryLimits()
	ctx, cancel := withQueryTimeout(ctx, limits)
	defer cancel()

	var result []map[string]interface{}
	err := executeWithConnection(ctx, explicitURI, func(sqlDB *sql.DB) error {
		rows, err := queryRowsLimited(ctx, sqlDB, query, args, limits)
		if err != nil {
			return err
		}
		result = rows
		return nil
	})
	if err != nil {
		return nil, err
	}
	return result, nil
}

func executeWriteQuery(ctx context.Context, explicitURI, query string) (int64, error) {
	ctx = normalizeContext(ctx)
	limits := currentQueryLimits()
	ctx, cancel := withQueryTimeout(ctx, limits)
	defer cancel()

	var rowsAffected int64
	err := executeWithConnection(ctx, explicitURI, func(sqlDB *sql.DB) error {
		result, err := sqlDB.ExecContext(ctx, query)
		if err != nil {
			return fmt.Errorf("write operation failed: %w", err)
		}
		affected, err := result.RowsAffected()
		if err != nil {
			return fmt.Errorf("failed to get affected rows: %w", err)
		}
		rowsAffected = affected
		return nil
	})
	if err != nil {
		return 0, err
	}
	return rowsAffected, nil
}

// queryRowOnTarget runs a single-row query on the resolved target.
func queryRowOnTarget(ctx context.Context, explicitURI, query string, args []interface{}, dest ...interface{}) error {
	return executeWithConnection(ctx, explicitURI, func(sqlDB *sql.DB) error {
		return sqlDB.QueryRowContext(ctx, query, args...).Scan(dest...)
	})
}
