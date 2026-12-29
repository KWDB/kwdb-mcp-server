package db

import (
	"context"
	"database/sql"
	"database/sql/driver"
	"fmt"
	"log"
	"sync"
	"time"

	"github.com/lib/pq"
)

// database/sql can hand a connection directly to a queued caller even with
// MaxIdleConns=0. Discard dynamic connections on return, before that handoff.
type singleUseConnector struct{ driver.Connector }
type contextConn interface {
	driver.Conn
	driver.QueryerContext
	driver.ExecerContext
	driver.ConnBeginTx
	driver.ConnPrepareContext
}
type singleUseConn struct{ contextConn }

func (singleUseConn) IsValid() bool { return false }

func (c singleUseConnector) Connect(ctx context.Context) (driver.Conn, error) {
	conn, err := c.Connector.Connect(ctx)
	if err != nil {
		return nil, err
	}
	// Preserve the context-aware interfaces of the vendored pq connection.
	cc, ok := conn.(contextConn)
	if !ok {
		_ = conn.Close()
		return nil, fmt.Errorf("database driver lacks context support")
	}
	return singleUseConn{cc}, nil
}

// Hard bounds for a single pool configuration. They keep an accidental or
// hostile configuration from turning one pool into an unbounded resource sink.
const (
	maxPoolOpenConnsLimit = 64
	maxPoolIdleConnsLimit = 16
	maxConnLifetimeLimit  = time.Hour
)

// PoolManager manages database connection pool
type PoolManager struct {
	mu          sync.RWMutex
	db          *sql.DB
	rawDSN      string
	driverDSN   string
	redactor    *redactor
	initialized bool
	config      PoolConfig
	request     bool
}

// PoolConfig represents connection pool configuration
type PoolConfig struct {
	MaxOpenConns    int           // Maximum number of open connections
	MaxIdleConns    int           // Maximum number of idle connections
	ConnMaxLifetime time.Duration // Maximum lifetime of connections
	ConnMaxIdleTime time.Duration // Maximum idle time of connections
	ConnTimeout     time.Duration // Connection timeout for connectivity test
}

// DefaultPoolConfig provides default connection pool configuration
var DefaultPoolConfig = PoolConfig{
	MaxOpenConns:    25,               // Maximum 25 connections
	MaxIdleConns:    5,                // Maximum 5 idle connections
	ConnMaxLifetime: 5 * time.Minute,  // Connection lives for max 5 minutes
	ConnMaxIdleTime: 30 * time.Second, // Idle connections closed after 30 seconds
	ConnTimeout:     3 * time.Second,  // Connection timeout for connectivity test
}

// normalizePoolConfig fills zero fields from DefaultPoolConfig and caps every
// value so a single pool cannot exceed the hard resource bounds.
func normalizePoolConfig(cfg PoolConfig) PoolConfig {
	def := DefaultPoolConfig
	if cfg.MaxOpenConns <= 0 {
		cfg.MaxOpenConns = def.MaxOpenConns
	}
	if cfg.MaxOpenConns > maxPoolOpenConnsLimit {
		cfg.MaxOpenConns = maxPoolOpenConnsLimit
	}
	if cfg.MaxIdleConns < 0 {
		cfg.MaxIdleConns = 0
	}
	if cfg.MaxIdleConns > maxPoolIdleConnsLimit {
		cfg.MaxIdleConns = maxPoolIdleConnsLimit
	}
	if cfg.MaxIdleConns > cfg.MaxOpenConns {
		cfg.MaxIdleConns = cfg.MaxOpenConns
	}
	if cfg.ConnMaxLifetime <= 0 {
		cfg.ConnMaxLifetime = def.ConnMaxLifetime
	}
	if cfg.ConnMaxLifetime > maxConnLifetimeLimit {
		cfg.ConnMaxLifetime = maxConnLifetimeLimit
	}
	if cfg.ConnMaxIdleTime <= 0 {
		cfg.ConnMaxIdleTime = def.ConnMaxIdleTime
	}
	if cfg.ConnMaxIdleTime > maxConnLifetimeLimit {
		cfg.ConnMaxIdleTime = maxConnLifetimeLimit
	}
	if cfg.ConnTimeout <= 0 {
		cfg.ConnTimeout = def.ConnTimeout
	}
	if cfg.ConnTimeout > MaxTargetConnectTimeout {
		cfg.ConnTimeout = MaxTargetConnectTimeout
	}
	return cfg
}

var globalPoolMgr *PoolManager
var poolMgrOnce sync.Once

// GetPoolManager returns the global connection pool manager
func GetPoolManager() *PoolManager {
	poolMgrOnce.Do(func() {
		globalPoolMgr = &PoolManager{
			config: DefaultPoolConfig,
		}
	})
	return globalPoolMgr
}

// InitializePool initializes connection pool with lazy loading (no immediate connectivity test)
func (pm *PoolManager) InitializePool(connectionString string, config ...PoolConfig) error {
	prepared, err := prepareTarget(connectionString, false)
	if err != nil {
		return err
	}
	cfg := DefaultPoolConfig
	if len(config) > 0 {
		cfg = config[0]
	}
	return pm.initializePrepared(prepared, cfg)
}

// initializePrepared installs a pool for an already-normalized target.
func (pm *PoolManager) initializePrepared(prepared preparedTarget, config PoolConfig) error {
	cfg := normalizePoolConfig(config)

	pm.mu.Lock()
	defer pm.mu.Unlock()

	if pm.db != nil {
		_ = pm.db.Close()
		pm.db = nil
		pm.initialized = false
	}

	pqConnector, err := pq.NewConnector(prepared.driverDSN)
	if err != nil {
		return fmt.Errorf("failed to create database pool")
	}
	var connector driver.Connector = pqConnector
	if prepared.request {
		connector = singleUseConnector{pqConnector}
	}
	sqlDB := sql.OpenDB(connector)

	sqlDB.SetMaxOpenConns(cfg.MaxOpenConns)
	sqlDB.SetMaxIdleConns(cfg.MaxIdleConns)
	sqlDB.SetConnMaxLifetime(cfg.ConnMaxLifetime)
	sqlDB.SetConnMaxIdleTime(cfg.ConnMaxIdleTime)

	pm.db = sqlDB
	pm.rawDSN = prepared.rawDSN
	pm.driverDSN = prepared.driverDSN
	pm.redactor = prepared.redactor
	pm.config = cfg
	pm.request = prepared.request
	pm.initialized = true
	log.Printf("Database connection pool initialized (max_open: %d, max_idle: %d)",
		cfg.MaxOpenConns, cfg.MaxIdleConns)
	return nil
}

// GetConnection retrieves database connection from the pool
func (pm *PoolManager) GetConnection(ctx context.Context) (*sql.DB, error) {
	ctx = normalizeContext(ctx)

	pm.mu.RLock()
	sqlDB := pm.db
	initialized := pm.initialized
	request := pm.request
	cfg := pm.config
	red := pm.redactor
	pm.mu.RUnlock()

	if !initialized || sqlDB == nil {
		return nil, fmt.Errorf("database pool not initialized")
	}
	// A disposable connection used for Ping would never serve the actual query.
	if request {
		return sqlDB, ctx.Err()
	}

	timeout := cfg.ConnTimeout
	if timeout <= 0 {
		timeout = DefaultPoolConfig.ConnTimeout
	}
	pingCtx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()

	if err := sqlDB.PingContext(pingCtx); err != nil {
		// Do not log or return driver text verbatim: it may contain the DSN,
		// credentials, certificate paths or server error details.
		return nil, red.sanitizeError(fmt.Errorf("database connection unavailable: %w", err))
	}
	return sqlDB, nil
}

// redactorSnapshot returns the current pool's redactor for sanitizing errors
// produced by callbacks that run outside the pool manager.
func (pm *PoolManager) redactorSnapshot() *redactor {
	if pm == nil {
		return nil
	}
	pm.mu.RLock()
	defer pm.mu.RUnlock()
	return pm.redactor
}

// redact removes the connection string and any decoded password from an error
// message before it is returned to a client or written to a log.
func (pm *PoolManager) redact(message string) string {
	pm.mu.RLock()
	red := pm.redactor
	pm.mu.RUnlock()
	return red.sanitize(message)
}

// ExecuteWithConnection executes database operations using the bounded pool.
// Errors from both acquisition and fn are sanitized with the pool's redactor.
func (pm *PoolManager) ExecuteWithConnection(ctx context.Context, fn func(*sql.DB) error) error {
	sqlDB, err := pm.GetConnection(ctx)
	if err != nil {
		return err
	}
	if err := fn(sqlDB); err != nil {
		pm.mu.RLock()
		red := pm.redactor
		pm.mu.RUnlock()
		return red.sanitizeError(err)
	}
	return nil
}

// GetStats returns connection pool statistics
func (pm *PoolManager) GetStats() sql.DBStats {
	pm.mu.RLock()
	defer pm.mu.RUnlock()

	if pm.db == nil {
		return sql.DBStats{}
	}

	return pm.db.Stats()
}

// Close closes the connection pool
func (pm *PoolManager) Close() error {
	pm.mu.Lock()
	defer pm.mu.Unlock()

	if pm.db != nil {
		err := pm.db.Close()
		pm.db = nil
		pm.initialized = false
		pm.redactor = nil
		pm.rawDSN = ""
		pm.driverDSN = ""
		log.Println("Database connection pool closed")
		return err
	}

	return nil
}

// IsInitialized checks if the connection pool is initialized
func (pm *PoolManager) IsInitialized() bool {
	pm.mu.RLock()
	defer pm.mu.RUnlock()
	return pm.initialized
}

// Config returns a copy of the effective pool configuration.
func (pm *PoolManager) Config() PoolConfig {
	pm.mu.RLock()
	defer pm.mu.RUnlock()
	return pm.config
}
