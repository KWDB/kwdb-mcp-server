package db

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"net/url"
	"strings"
	"sync"
	"testing"
	"time"

	"gitee.com/kwdb/kwdb-mcp-server/pkg/ctxutil"
)

func testDynamicManager(maxPools int, idle, sweep time.Duration) *MultiPoolManager {
	return NewMultiPoolManager(DynamicPoolConfig{
		MaxPools:      maxPools,
		IdleTimeout:   idle,
		SweepInterval: sweep,
		Pool: PoolConfig{
			MaxOpenConns:    2,
			MaxIdleConns:    1,
			ConnMaxLifetime: time.Minute,
			ConnMaxIdleTime: time.Minute,
			ConnTimeout:     time.Second,
		},
	})
}

func testPoolDSN(index int, password string) string {
	return fmt.Sprintf("postgresql://alice:%s@db%d.example.com:26257/app%d?sslmode=verify-full",
		url.QueryEscape(password), index, index)
}

func TestDynamicPoolBoundAndLRUEviction(t *testing.T) {
	mm := testDynamicManager(2, time.Hour, time.Hour)
	defer mm.CloseAll()
	ctx := context.Background()

	e1, _, err := mm.acquire(ctx, testPoolDSN(1, "topsecret"), true)
	if err != nil {
		t.Fatalf("acquire 1: %v", err)
	}
	e2, _, err := mm.acquire(ctx, testPoolDSN(2, "topsecret"), true)
	if err != nil {
		t.Fatalf("acquire 2: %v", err)
	}
	if mm.Len() != 2 {
		t.Fatalf("pool count = %d, want 2", mm.Len())
	}

	// Both slots are in use: a third pool must be refused rather than
	// exceeding MaxPools.
	if _, _, err := mm.acquire(ctx, testPoolDSN(3, "topsecret"), true); err == nil {
		t.Fatal("expected pool limit error while all slots are in use")
	} else if !strings.Contains(err.Error(), "limit reached") {
		t.Fatalf("unexpected limit error: %v", err)
	}
	if mm.Len() != 2 {
		t.Fatalf("pool count after refusal = %d, want 2", mm.Len())
	}

	// Releasing slot 1 makes it the LRU idle pool, which is evicted for slot 3.
	mm.release(e1)
	e3, _, err := mm.acquire(ctx, testPoolDSN(3, "topsecret"), true)
	if err != nil {
		t.Fatalf("acquire 3 after release: %v", err)
	}
	if mm.Len() != 2 {
		t.Fatalf("pool count after LRU eviction = %d, want 2", mm.Len())
	}
	if e1.pool.IsInitialized() {
		t.Error("LRU victim pool was not closed")
	}
	if !e2.pool.IsInitialized() || !e3.pool.IsInitialized() {
		t.Error("surviving pools should stay initialized")
	}

	stats := mm.Stats()
	if stats.Pools != 2 || stats.MaxPools != 2 || stats.MaxOpenTotal != 4 {
		t.Errorf("unexpected stats: %+v", stats)
	}
	if got := mm.MaxTotalOpenConnections(); got != 4 {
		t.Errorf("MaxTotalOpenConnections = %d, want 4", got)
	}

	for key := range mm.pools {
		if len(key) != 64 {
			t.Errorf("pool map key length = %d, want 64 (sha256 hex)", len(key))
		}
		if strings.Contains(key, "alice") || strings.Contains(key, "topsecret") || strings.Contains(key, "db1.example.com") {
			t.Errorf("pool map key exposes target/credentials: %q", key)
		}
	}
	if strings.Contains(e2.identity, "topsecret") {
		t.Errorf("pool identity exposes credentials: %q", e2.identity)
	}

	mm.release(e2)
	mm.release(e3)
}

func TestDynamicPoolRequestModeDisablesIdleReuse(t *testing.T) {
	mm := testDynamicManager(4, time.Hour, time.Hour)
	defer mm.CloseAll()
	ctx := context.Background()

	requestEntry, _, err := mm.acquire(ctx, testPoolDSN(1, "topsecret"), true)
	if err != nil {
		t.Fatalf("acquire request pool: %v", err)
	}
	if got := requestEntry.pool.Config().MaxIdleConns; got != 0 {
		t.Errorf("request-mode MaxIdleConns = %d, want 0 (no cross-request idle reuse)", got)
	}

	// Even identical connection strings must not merge the two modes.
	fixedDSN := testPoolDSN(1, "topsecret")
	fixedEntry, _, err := mm.acquire(ctx, fixedDSN, false)
	if err != nil {
		t.Fatalf("acquire fixed pool: %v", err)
	}
	if got := fixedEntry.pool.Config().MaxIdleConns; got != 1 {
		t.Errorf("fixed-mode MaxIdleConns = %d, want configured 1", got)
	}
	if requestEntry == fixedEntry {
		t.Fatal("fixed and request targets shared a pool")
	}
	mm.release(requestEntry)
	mm.release(fixedEntry)
}

func TestDynamicPoolIdleEviction(t *testing.T) {
	mm := testDynamicManager(4, time.Hour, time.Hour)
	defer mm.CloseAll()
	ctx := context.Background()

	entry, _, err := mm.acquire(ctx, testPoolDSN(1, "topsecret"), true)
	if err != nil {
		t.Fatalf("acquire: %v", err)
	}
	mm.release(entry)
	entry.lastUsed.Store(time.Now().Add(-2 * time.Hour).UnixNano())

	mm.EvictIdlePools()
	if mm.Len() != 0 {
		t.Fatalf("pool count after idle eviction = %d, want 0", mm.Len())
	}
	if entry.pool.IsInitialized() {
		t.Error("idle pool was not closed")
	}
}

func TestDynamicPoolBackgroundSweeperEvictsIdle(t *testing.T) {
	mm := testDynamicManager(4, 20*time.Millisecond, 5*time.Millisecond)
	defer mm.CloseAll()
	ctx := context.Background()

	entry, _, err := mm.acquire(ctx, testPoolDSN(1, "topsecret"), true)
	if err != nil {
		t.Fatalf("acquire: %v", err)
	}
	mm.release(entry)

	deadline := time.Now().Add(2 * time.Second)
	for mm.Len() != 0 && time.Now().Before(deadline) {
		time.Sleep(5 * time.Millisecond)
	}
	if mm.Len() != 0 {
		t.Fatalf("background sweeper did not evict idle pool; count=%d", mm.Len())
	}
	if entry.pool.IsInitialized() {
		t.Error("swept idle pool was not closed")
	}
}

func TestDynamicPoolCredentialChangeRetiresOldPool(t *testing.T) {
	mm := testDynamicManager(4, time.Hour, time.Hour)
	defer mm.CloseAll()
	ctx := context.Background()

	oldEntry, _, err := mm.acquire(ctx, testPoolDSN(1, "oldpassword"), true)
	if err != nil {
		t.Fatalf("acquire old: %v", err)
	}
	oldPool := oldEntry.pool
	mm.release(oldEntry)

	newEntry, _, err := mm.acquire(ctx, testPoolDSN(1, "newpassword"), true)
	if err != nil {
		t.Fatalf("acquire new: %v", err)
	}
	if newEntry == oldEntry || newEntry.pool == oldPool {
		t.Fatal("credential change reused the old pool")
	}
	if oldPool.IsInitialized() {
		t.Error("old-credential pool was not retired/closed")
	}
	if !newEntry.pool.IsInitialized() {
		t.Error("new pool should be initialized")
	}
	if mm.Len() != 1 {
		t.Errorf("pool count = %d, want 1 after credential replacement", mm.Len())
	}

	// A different target identity must be an independent pool.
	otherEntry, _, err := mm.acquire(ctx, testPoolDSN(2, "newpassword"), true)
	if err != nil {
		t.Fatalf("acquire other target: %v", err)
	}
	if mm.Len() != 2 {
		t.Errorf("pool count = %d, want 2 for distinct targets", mm.Len())
	}
	mm.release(newEntry)
	mm.release(otherEntry)
}

func TestDynamicPoolConcurrentAcquireStaysBounded(t *testing.T) {
	mm := testDynamicManager(3, time.Hour, time.Hour)
	defer mm.CloseAll()
	ctx := context.Background()

	var wg sync.WaitGroup
	errCh := make(chan error, 64)
	for worker := 0; worker < 12; worker++ {
		wg.Add(1)
		go func(worker int) {
			defer wg.Done()
			for i := 0; i < 30; i++ {
				dsn := testPoolDSN((worker+i)%7, "topsecret")
				entry, _, err := mm.acquire(ctx, dsn, true)
				if err != nil {
					if strings.Contains(err.Error(), "limit reached") {
						continue
					}
					select {
					case errCh <- err:
					default:
					}
					return
				}
				mm.release(entry)
			}
		}(worker)
	}
	wg.Wait()
	close(errCh)
	for err := range errCh {
		t.Fatalf("unexpected acquire error: %v", err)
	}
	if mm.Len() > 3 {
		t.Fatalf("pool count = %d exceeds MaxPools 3", mm.Len())
	}
	if stats := mm.Stats(); stats.Pools > stats.MaxPools {
		t.Fatalf("stats exceed bounds: %+v", stats)
	}
}

func TestDynamicPoolCloseAllAndReuse(t *testing.T) {
	mm := testDynamicManager(4, time.Hour, time.Hour)
	ctx := context.Background()

	entry, _, err := mm.acquire(ctx, testPoolDSN(1, "topsecret"), true)
	if err != nil {
		t.Fatalf("acquire: %v", err)
	}
	mm.release(entry)
	mm.CloseAll()
	if mm.Len() != 0 {
		t.Fatalf("pool count after CloseAll = %d, want 0", mm.Len())
	}
	if entry.pool.IsInitialized() {
		t.Error("pool not closed by CloseAll")
	}

	// The global-style manager can be reused after CloseAll.
	reused, _, err := mm.acquire(ctx, testPoolDSN(1, "topsecret"), true)
	if err != nil {
		t.Fatalf("acquire after CloseAll: %v", err)
	}
	mm.release(reused)
	mm.CloseAll()
}

func TestDynamicConfigNormalizationBounds(t *testing.T) {
	cfg := normalizeDynamicConfig(DynamicPoolConfig{
		MaxPools:      100000,
		IdleTimeout:   24 * time.Hour,
		SweepInterval: time.Nanosecond,
		Pool: PoolConfig{
			MaxOpenConns:    100000,
			MaxIdleConns:    100000,
			ConnMaxLifetime: 100 * time.Hour,
			ConnMaxIdleTime: 100 * time.Hour,
			ConnTimeout:     100 * time.Hour,
		},
	})
	if cfg.MaxPools != MaxAllowedDynamicPools {
		t.Errorf("MaxPools = %d, want cap %d", cfg.MaxPools, MaxAllowedDynamicPools)
	}
	if cfg.IdleTimeout != maxConnLifetimeLimit {
		t.Errorf("IdleTimeout = %v, want cap %v", cfg.IdleTimeout, maxConnLifetimeLimit)
	}
	if cfg.SweepInterval != time.Millisecond {
		t.Errorf("SweepInterval = %v, want floor 1ms", cfg.SweepInterval)
	}
	if cfg.Pool.MaxOpenConns != maxPoolOpenConnsLimit {
		t.Errorf("MaxOpenConns = %d, want cap %d", cfg.Pool.MaxOpenConns, maxPoolOpenConnsLimit)
	}
	if cfg.Pool.MaxIdleConns != maxPoolIdleConnsLimit {
		t.Errorf("MaxIdleConns = %d, want cap %d", cfg.Pool.MaxIdleConns, maxPoolIdleConnsLimit)
	}
	if cfg.Pool.ConnMaxLifetime != maxConnLifetimeLimit {
		t.Errorf("ConnMaxLifetime = %v, want cap %v", cfg.Pool.ConnMaxLifetime, maxConnLifetimeLimit)
	}
	if cfg.Pool.ConnTimeout != MaxTargetConnectTimeout {
		t.Errorf("ConnTimeout = %v, want cap %v", cfg.Pool.ConnTimeout, MaxTargetConnectTimeout)
	}

	def := normalizeDynamicConfig(DynamicPoolConfig{})
	if def.MaxPools != DefaultMaxDynamicPools || def.Pool.MaxOpenConns != DefaultDynamicMaxOpenConns {
		t.Errorf("zero dynamic config = %+v, want defaults", def)
	}
}

func TestDynamicPoolDisabledRequestIdleAndConfigReport(t *testing.T) {
	mm := testDynamicManager(2, time.Hour, time.Hour)
	defer mm.CloseAll()
	cfg := mm.Config()
	if cfg.Pool.MaxIdleConns != 1 {
		t.Errorf("manager config MaxIdleConns = %d, want 1", cfg.Pool.MaxIdleConns)
	}
	if got := mm.MaxTotalOpenConnections(); got != cfg.MaxPools*cfg.Pool.MaxOpenConns {
		t.Errorf("MaxTotalOpenConnections = %d, want %d", got, cfg.MaxPools*cfg.Pool.MaxOpenConns)
	}
}

func TestResolveConnectionTargetRouting(t *testing.T) {
	ctx := context.Background()

	// No Target and no explicit URI: legacy default pool.
	target, err := resolveConnection(ctx, "")
	if err != nil {
		t.Fatalf("resolve legacy: %v", err)
	}
	if !target.useDefault {
		t.Error("legacy path should use the default pool")
	}

	// No Target but explicit URI: legacy WithURI is treated as dynamic.
	explicit := testPoolDSN(1, "topsecret")
	target, err = resolveConnection(ctx, explicit)
	if err != nil {
		t.Fatalf("resolve explicit: %v", err)
	}
	if target.useDefault || target.rawDSN != explicit || !target.request {
		t.Errorf("unexpected explicit resolution: %+v", target)
	}

	// Fixed Target must use the bounded DSN manager, not the default pool.
	fixedDSN := "postgresql://alice:topsecret@fixed.example.com:26257/app?sslmode=require"
	fixedCtx := ctxutil.WithTarget(context.Background(), &ctxutil.Resolved{DSN: fixedDSN, Request: false})
	target, err = resolveConnection(fixedCtx, "")
	if err != nil {
		t.Fatalf("resolve fixed target: %v", err)
	}
	if target.useDefault || target.rawDSN != fixedDSN || target.request {
		t.Errorf("unexpected fixed target resolution: %+v", target)
	}

	// Same explicit URI is allowed; a mismatch is rejected.
	if _, err := resolveConnection(fixedCtx, fixedDSN); err != nil {
		t.Errorf("matching explicit URI rejected: %v", err)
	}
	if _, err := resolveConnection(fixedCtx, explicit); !errors.Is(err, ErrTargetMismatch) {
		t.Errorf("mismatching explicit URI error = %v, want ErrTargetMismatch", err)
	}

	// Missing/empty DSN on a present Target must never fall back to default.
	emptyCtx := ctxutil.WithTarget(context.Background(), &ctxutil.Resolved{Request: true})
	if _, err := resolveConnection(emptyCtx, ""); !errors.Is(err, ErrMissingTargetDSN) {
		t.Errorf("empty target DSN error = %v, want ErrMissingTargetDSN", err)
	}

	// Request Target carries the request flag through.
	requestCtx := ctxutil.WithTarget(context.Background(), &ctxutil.Resolved{DSN: explicit, Request: true})
	target, err = resolveConnection(requestCtx, "")
	if err != nil {
		t.Fatalf("resolve request target: %v", err)
	}
	if target.useDefault || !target.request || target.rawDSN != explicit {
		t.Errorf("unexpected request target resolution: %+v", target)
	}
}

func TestExecuteWithURITargetMismatchAndEmptyDSN(t *testing.T) {
	mm := testDynamicManager(2, time.Hour, time.Hour)
	defer mm.CloseAll()

	callbackRan := false
	fn := func(*sql.DB) error {
		callbackRan = true
		return nil
	}
	dsnA := testPoolDSN(1, "topsecret")
	dsnB := testPoolDSN(2, "topsecret")

	ctxA := ctxutil.WithTarget(context.Background(), &ctxutil.Resolved{DSN: dsnA, Request: true})
	if err := mm.ExecuteWithURI(ctxA, dsnB, fn); !errors.Is(err, ErrTargetMismatch) {
		t.Errorf("mismatch error = %v, want ErrTargetMismatch", err)
	}
	if callbackRan {
		t.Error("callback ran despite target mismatch")
	}
	if mm.Len() != 0 {
		t.Errorf("mismatch created %d pools, want 0", mm.Len())
	}

	emptyCtx := ctxutil.WithTarget(context.Background(), &ctxutil.Resolved{Request: true})
	if err := mm.ExecuteWithURI(emptyCtx, "", fn); !errors.Is(err, ErrMissingTargetDSN) {
		t.Errorf("empty target error = %v, want ErrMissingTargetDSN", err)
	}
	if err := mm.ExecuteWithURI(context.Background(), "", fn); !errors.Is(err, ErrMissingTargetDSN) {
		t.Errorf("empty legacy URI error = %v, want ErrMissingTargetDSN", err)
	}
	if callbackRan || mm.Len() != 0 {
		t.Error("invalid targets must not create pools or run callbacks")
	}
}
