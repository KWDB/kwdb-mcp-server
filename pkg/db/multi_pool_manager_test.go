package db

import (
	"context"
	"database/sql"
	"strings"
	"testing"
)

func TestMultiPoolManagerInitErrorDoesNotEchoDSN(t *testing.T) {
	mm := NewMultiPoolManager(DefaultDynamicPoolConfig)
	defer mm.CloseAll()
	secret := "poolsecrettoken"
	dsn := "postgresql://user:" + secret + "@%zz/db"

	err := mm.ExecuteWithURI(context.Background(), dsn, func(*sql.DB) error {
		t.Fatal("callback must not run for a failed pool initialization")
		return nil
	})
	if err == nil {
		t.Skip("driver accepted the malformed DSN; nothing to assert")
	}
	if strings.Contains(err.Error(), secret) || strings.Contains(err.Error(), dsn) {
		t.Fatalf("pool initialization error leaked the DSN: %q", err.Error())
	}
}
