package main

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestStartupContracts(t *testing.T) {
	t.Setenv("KWDB_MCP_AUTH_TOKEN_FILE", "")
	dsn := "postgresql://reader@db.example.org:26257/data?sslmode=verify-full"
	for _, args := range [][]string{
		{}, {"--target-mode=request", "--target-authorization=delegated"},
		{"-t", "http", "--target-mode=request", "--target-authorization=delegated", dsn},
		{"-t", "http", "--target-mode=request", "--target-authorization=delegated", "--allowed-db-hosts="},
		{"-t", "http", "--target-mode=request"},
		{"-t", "http", dsn}, {"-t", "sse", dsn}, {"--dsn-file=ignored", dsn}, {dsn, dsn},
		{"-t", "http", "--host=0.0.0.0", dsn},
	} {
		if err := run(args); err == nil || strings.Contains(err.Error(), dsn) {
			t.Fatalf("expected sanitized startup failure for %v, got %v", args, err)
		}
	}
}

func TestDSNFile(t *testing.T) {
	path := filepath.Join(t.TempDir(), "db.dsn")
	dsn := "postgresql://reader@db.example.org:26257/data"
	for _, line := range []string{dsn, dsn + "\n", dsn + "\r\n", "", dsn + "\n" + dsn, dsn + "\n\n", strings.Repeat("x", 65537)} {
		if err := os.WriteFile(path, []byte(line), 0600); err != nil {
			t.Fatal(err)
		}
		got, err := readDSN(path)
		valid := line == dsn || line == dsn+"\n" || line == dsn+"\r\n"
		if (err == nil) != valid || valid && got != dsn {
			t.Fatal("unexpected DSN file validation result")
		}
	}
}
