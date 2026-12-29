package db

import (
	"context"
	"database/sql"
	"fmt"
	"sync"
	"sync/atomic"
	"time"

	"gitee.com/kwdb/kwdb-mcp-server/pkg/ctxutil"
)

// Defaults for the bounded pool-of-pools used for every request-scoped (and
// fixed-mode) target DSN. Total open connections are bounded by
// MaxPools * Pool.MaxOpenConns.
const (
	DefaultMaxDynamicPools      = 16
	MaxAllowedDynamicPools      = 64
	DefaultDynamicIdleTimeout   = 2 * time.Minute
	DefaultDynamicSweepInterval = 30 * time.Second
	DefaultDynamicMaxOpenConns  = 4
	DefaultDynamicMaxIdleConns  = 1
)

// DynamicPoolConfig bounds the number of cached per-target pools, how long an
// unused pool survives, and the per-pool connection limits.
type DynamicPoolConfig struct {
	MaxPools      int
	IdleTimeout   time.Duration
	SweepInterval time.Duration
	Pool          PoolConfig
}

// DefaultDynamicPoolConfig is the default bounded configuration. It allows at
// most 16 pools and 64 open dynamic connections (16 * 4).
var DefaultDynamicPoolConfig = DynamicPoolConfig{
	MaxPools:      DefaultMaxDynamicPools,
	IdleTimeout:   DefaultDynamicIdleTimeout,
	SweepInterval: DefaultDynamicSweepInterval,
	Pool: PoolConfig{
		MaxOpenConns:    DefaultDynamicMaxOpenConns,
		MaxIdleConns:    DefaultDynamicMaxIdleConns,
		ConnMaxLifetime: 5 * time.Minute,
		ConnMaxIdleTime: 30 * time.Second,
		ConnTimeout:     MaxTargetConnectTimeout,
	},
}

func normalizeDynamicConfig(cfg DynamicPoolConfig) DynamicPoolConfig {
	def := DefaultDynamicPoolConfig
	if cfg.MaxPools <= 0 {
		cfg.MaxPools = def.MaxPools
	}
	if cfg.MaxPools > MaxAllowedDynamicPools {
		cfg.MaxPools = MaxAllowedDynamicPools
	}
	if cfg.IdleTimeout <= 0 {
		cfg.IdleTimeout = def.IdleTimeout
	}
	if cfg.IdleTimeout > maxConnLifetimeLimit {
		cfg.IdleTimeout = maxConnLifetimeLimit
	}
	if cfg.SweepInterval <= 0 {
		cfg.SweepInterval = def.SweepInterval
	}
	if cfg.SweepInterval > cfg.IdleTimeout {
		cfg.SweepInterval = cfg.IdleTimeout
	}
	if cfg.SweepInterval < time.Millisecond {
		cfg.SweepInterval = time.Millisecond
	}
	// Fill zero per-pool fields from the dynamic defaults (not the larger
	// fixed-pool defaults) before applying the hard caps.
	if cfg.Pool.MaxOpenConns <= 0 {
		cfg.Pool.MaxOpenConns = def.Pool.MaxOpenConns
	}
	if cfg.Pool.MaxIdleConns <= 0 {
		cfg.Pool.MaxIdleConns = def.Pool.MaxIdleConns
	}
	if cfg.Pool.ConnMaxLifetime <= 0 {
		cfg.Pool.ConnMaxLifetime = def.Pool.ConnMaxLifetime
	}
	if cfg.Pool.ConnMaxIdleTime <= 0 {
		cfg.Pool.ConnMaxIdleTime = def.Pool.ConnMaxIdleTime
	}
	if cfg.Pool.ConnTimeout <= 0 {
		cfg.Pool.ConnTimeout = def.Pool.ConnTimeout
	}
	cfg.Pool = normalizePoolConfig(cfg.Pool)
	return cfg
}

type poolEntry struct {
	key      string
	identity string
	pool     *PoolManager
	lastUsed atomic.Int64
	refs     atomic.Int64
	retired  atomic.Bool
}

// MultiPoolManager 按数据库 URI 管理多个连接池，用于无状态多租户场景。
// 池数量、每池连接数和空闲存活时间都有硬上限；空闲池会被回收，凭据或
// TLS 配置变化时旧池会被淘汰。原始 DSN 只保存在池对象内部用于重连与脱敏，
// 不会作为映射键、日志或指标标签。
type MultiPoolManager struct {
	mu        sync.Mutex
	pools     map[string]*poolEntry
	config    DynamicPoolConfig
	sweepStop chan struct{}
	sweepDone chan struct{}
	sweeping  bool
}

var (
	globalMultiPoolMgr *MultiPoolManager
	multiPoolOnce      sync.Once
)

// GetMultiPoolManager 返回全局多池管理器实例。
func GetMultiPoolManager() *MultiPoolManager {
	multiPoolOnce.Do(func() {
		globalMultiPoolMgr = NewMultiPoolManager(DefaultDynamicPoolConfig)
	})
	return globalMultiPoolMgr
}

// NewMultiPoolManager creates an isolated bounded manager. Call CloseAll when
// it is no longer needed to stop its idle-eviction sweeper.
func NewMultiPoolManager(config DynamicPoolConfig) *MultiPoolManager {
	cfg := normalizeDynamicConfig(config)
	mm := &MultiPoolManager{
		pools:  make(map[string]*poolEntry),
		config: cfg,
	}
	mm.mu.Lock()
	mm.startSweeperLocked()
	mm.mu.Unlock()
	return mm
}

// Config returns a copy of the normalized configuration.
func (mm *MultiPoolManager) Config() DynamicPoolConfig {
	mm.mu.Lock()
	defer mm.mu.Unlock()
	return mm.config
}

// MaxTotalOpenConnections is the hard upper bound on open connections across
// all cached dynamic pools.
func (mm *MultiPoolManager) MaxTotalOpenConnections() int {
	cfg := mm.Config()
	return cfg.MaxPools * cfg.Pool.MaxOpenConns
}

func (mm *MultiPoolManager) startSweeperLocked() {
	if mm.sweeping || mm.config.SweepInterval <= 0 || mm.config.IdleTimeout <= 0 {
		return
	}
	stop := make(chan struct{})
	done := make(chan struct{})
	mm.sweepStop = stop
	mm.sweepDone = done
	mm.sweeping = true
	interval := mm.config.SweepInterval
	go func() {
		defer close(done)
		ticker := time.NewTicker(interval)
		defer ticker.Stop()
		for {
			select {
			case <-ticker.C:
				mm.evictIdle(time.Now())
			case <-stop:
				return
			}
		}
	}()
}

func (mm *MultiPoolManager) stopSweeperLocked() <-chan struct{} {
	if !mm.sweeping {
		return nil
	}
	close(mm.sweepStop)
	mm.sweeping = false
	done := mm.sweepDone
	mm.sweepStop = nil
	mm.sweepDone = nil
	return done
}

// EvictIdlePools removes and closes pools idle for longer than IdleTimeout.
// The background sweeper calls the same logic periodically.
func (mm *MultiPoolManager) EvictIdlePools() {
	mm.evictIdle(time.Now())
}

func (mm *MultiPoolManager) evictIdle(now time.Time) {
	var toClose []*PoolManager
	mm.mu.Lock()
	mm.sweepIdleLocked(now, &toClose)
	mm.mu.Unlock()
	closePools(toClose)
}

func (mm *MultiPoolManager) sweepIdleLocked(now time.Time, toClose *[]*PoolManager) {
	cutoff := now.Add(-mm.config.IdleTimeout).UnixNano()
	for key, entry := range mm.pools {
		if entry.refs.Load() != 0 {
			continue
		}
		if entry.lastUsed.Load() >= cutoff {
			continue
		}
		delete(mm.pools, key)
		entry.retired.Store(true)
		*toClose = append(*toClose, entry.pool)
	}
}

// acquire validates rawDSN, returns an in-use lease on the matching pool, and
// creates it when absent. When all slots are in use it fails instead of
// exceeding MaxPools.
func (mm *MultiPoolManager) acquire(ctx context.Context, rawDSN string, request bool) (*poolEntry, preparedTarget, error) {
	prepared, err := prepareTarget(rawDSN, request)
	if err != nil {
		return nil, preparedTarget{}, err
	}
	if err := ctx.Err(); err != nil {
		return nil, preparedTarget{}, err
	}

	now := time.Now()
	var toClose []*PoolManager

	mm.mu.Lock()
	if mm.pools == nil {
		mm.pools = make(map[string]*poolEntry)
	}
	mm.sweepIdleLocked(now, &toClose)
	mm.startSweeperLocked()

	if entry, ok := mm.pools[prepared.key]; ok && entry != nil {
		entry.lastUsed.Store(now.UnixNano())
		entry.refs.Add(1)
		mm.mu.Unlock()
		closePools(toClose)
		return entry, prepared, nil
	}

	// Credentials, TLS options or other trust settings changed for the same
	// target identity: retire the old pool so no request reuses stale trust.
	for key, entry := range mm.pools {
		// An in-flight older configuration still counts against MaxPools.
		// Its distinct key cannot match the new configuration.
		if entry.identity != prepared.identity || entry.refs.Load() != 0 {
			continue
		}
		delete(mm.pools, key)
		entry.retired.Store(true)
		toClose = append(toClose, entry.pool)
	}

	if len(mm.pools) >= mm.config.MaxPools {
		var victimKey string
		var victim *poolEntry
		for key, entry := range mm.pools {
			if entry.refs.Load() != 0 {
				continue
			}
			if victim == nil || entry.lastUsed.Load() < victim.lastUsed.Load() {
				victim = entry
				victimKey = key
			}
		}
		if victim == nil {
			mm.mu.Unlock()
			closePools(toClose)
			return nil, preparedTarget{}, fmt.Errorf("dynamic database pool limit reached (%d); retry later", mm.config.MaxPools)
		}
		delete(mm.pools, victimKey)
		victim.retired.Store(true)
		toClose = append(toClose, victim.pool)
	}

	poolConfig := mm.config.Pool
	if request {
		// database/sql does not reset session state between users of a
		// connection. Request-mode pools therefore never retain idle
		// connections: each query returns its connection to be closed, so a
		// later request cannot inherit session state from another request.
		poolConfig.MaxIdleConns = 0
	}
	pool := &PoolManager{}
	if err := pool.initializePrepared(prepared, poolConfig); err != nil {
		mm.mu.Unlock()
		closePools(toClose)
		return nil, preparedTarget{}, err
	}

	entry := &poolEntry{
		key:      prepared.key,
		identity: prepared.identity,
		pool:     pool,
	}
	entry.lastUsed.Store(now.UnixNano())
	entry.refs.Add(1)
	mm.pools[prepared.key] = entry

	mm.mu.Unlock()
	closePools(toClose)
	return entry, prepared, nil
}

func (mm *MultiPoolManager) release(entry *poolEntry) {
	if entry == nil {
		return
	}
	entry.lastUsed.Store(time.Now().UnixNano())
	if entry.refs.Add(-1) == 0 && entry.retired.Load() {
		_ = entry.pool.Close()
	}
}

func closePools(pools []*PoolManager) {
	for _, pool := range pools {
		if pool != nil {
			_ = pool.Close()
		}
	}
}

// executeTarget resolves a target DSN through the bounded pool manager and
// runs fn. Errors are sanitized with the prepared target's redactor so neither
// the raw DSN nor the password can escape.
func (mm *MultiPoolManager) executeTarget(ctx context.Context, rawDSN string, request bool, fn func(*sql.DB) error) error {
	ctx = normalizeContext(ctx)
	entry, prepared, err := mm.acquire(ctx, rawDSN, request)
	if err != nil {
		return err
	}
	defer mm.release(entry)

	if err := entry.pool.ExecuteWithConnection(ctx, fn); err != nil {
		return prepared.redactor.sanitizeError(err)
	}
	return nil
}

// ExecuteWithURI 使用指定数据库 URI 执行数据库操作。若 ctx 携带已解析的
// ctxutil.Target，则以该 Target.DSN 为准（显式传入的 URI 仅允许与之一致）；
// Request 字段决定使用动态 TLS 策略还是固定 DSN 策略。
func (mm *MultiPoolManager) ExecuteWithURI(ctx context.Context, connectionString string, fn func(*sql.DB) error) error {
	ctx = normalizeContext(ctx)
	if t := ctxutil.Target(ctx); t != nil {
		if t.DSN == "" {
			return ErrMissingTargetDSN
		}
		if connectionString != "" && connectionString != t.DSN {
			return ErrTargetMismatch
		}
		return mm.executeTarget(ctx, t.DSN, t.Request, fn)
	}
	if connectionString == "" {
		return ErrMissingTargetDSN
	}
	// Legacy direct calls without a context target are treated as dynamic
	// request targets so the strict policy still applies.
	return mm.executeTarget(ctx, connectionString, true, fn)
}

// DynamicPoolStats is an identifier-free snapshot of dynamic pool usage.
type DynamicPoolStats struct {
	Pools           int
	MaxPools        int
	OpenConnections int
	MaxOpenTotal    int
	InUse           int
	Idle            int
	WaitCount       int64
}

// Stats aggregates connection statistics without exposing DSNs or target keys.
func (mm *MultiPoolManager) Stats() DynamicPoolStats {
	mm.mu.Lock()
	stats := DynamicPoolStats{
		Pools:        len(mm.pools),
		MaxPools:     mm.config.MaxPools,
		MaxOpenTotal: mm.config.MaxPools * mm.config.Pool.MaxOpenConns,
	}
	entries := make([]*poolEntry, 0, len(mm.pools))
	for _, entry := range mm.pools {
		entries = append(entries, entry)
	}
	mm.mu.Unlock()

	for _, entry := range entries {
		s := entry.pool.GetStats()
		stats.OpenConnections += s.OpenConnections
		stats.InUse += s.InUse
		stats.Idle += s.Idle
		stats.WaitCount += s.WaitCount
	}
	return stats
}

// Len reports how many dynamic pools are currently cached.
func (mm *MultiPoolManager) Len() int {
	mm.mu.Lock()
	defer mm.mu.Unlock()
	return len(mm.pools)
}

// CloseAll 关闭所有已创建的连接池并停止空闲回收器。
func (mm *MultiPoolManager) CloseAll() {
	mm.mu.Lock()
	done := mm.stopSweeperLocked()
	entries := make([]*poolEntry, 0, len(mm.pools))
	for key, entry := range mm.pools {
		delete(mm.pools, key)
		if entry != nil {
			entry.retired.Store(true)
			entries = append(entries, entry)
		}
	}
	mm.mu.Unlock()

	if done != nil {
		<-done
	}
	for _, entry := range entries {
		if entry.pool != nil {
			_ = entry.pool.Close()
		}
	}
}
