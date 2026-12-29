package tools

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"

	"gitee.com/kwdb/kwdb-mcp-server/pkg/ctxutil"
	"gitee.com/kwdb/kwdb-mcp-server/pkg/netguard"
	"gitee.com/kwdb/kwdb-mcp-server/pkg/target"
	"github.com/mark3labs/mcp-go/mcp"
	mcpserver "github.com/mark3labs/mcp-go/server"
)

func TestValidateMetricsInput(t *testing.T) {
	// Single valid metric passes.
	single := metricsInput{
		MetricNames: []string{"cr.node.sql.query.count"},
		Start:       1000,
		End:         2000,
		Sample:      500,
	}
	if err := validateMetricsInput(single); err != nil {
		t.Fatalf("valid single-metric input should pass: %v", err)
	}

	// Multiple valid metrics pass.
	multi := metricsInput{
		MetricNames: []string{
			"cr.node.sql.query.count",
			"cr.node.sys.rss",
			"cr.node.liveness.livenodes",
		},
		Start:  1000,
		End:    2000,
		Sample: 500,
	}
	if err := validateMetricsInput(multi); err != nil {
		t.Fatalf("valid multi-metric input should pass: %v", err)
	}

	// Empty metric_names fails.
	empty := metricsInput{
		MetricNames: []string{},
		Start:       1000,
		End:         2000,
		Sample:      500,
	}
	if err := validateMetricsInput(empty); err == nil {
		t.Fatal("empty MetricNames should fail validation")
	}

	// Unknown metric name fails with the spec error text.
	unknown := metricsInput{
		MetricNames: []string{"cr.node.does.not.exist"},
		Start:       1000,
		End:         2000,
		Sample:      500,
	}
	err := validateMetricsInput(unknown)
	if err == nil {
		t.Fatal("unknown metric should fail validation")
	}
	const wantUnknownPrefix = "unknown metric: "
	if !strings.HasPrefix(err.Error(), wantUnknownPrefix) ||
		err.Error() != wantUnknownPrefix+"cr.node.does.not.exist" {
		t.Fatalf("unknown metric error: got %q, want %q",
			err.Error(), wantUnknownPrefix+"cr.node.does.not.exist")
	}

	// Unknown metric must be rejected before any HTTP call: ensure error
	// appears even when start/end/sample are zero (i.e. validation cannot
	// be racing other dependencies).
	zero := metricsInput{
		MetricNames: []string{"cr.node.does.not.exist"},
	}
	if err := validateMetricsInput(zero); err == nil {
		t.Fatal("unknown metric must fail validation even with zero time fields")
	}

	// Start >= End fails with the metrics_history convention text.
	startGEEnd := metricsInput{
		MetricNames: []string{"cr.node.sql.query.count"},
		Start:       2000,
		End:         2000,
		Sample:      500,
	}
	err = validateMetricsInput(startGEEnd)
	if err == nil {
		t.Fatal("Start >= End should fail validation")
	}
	if err.Error() != "start_ms must be less than end_ms" {
		t.Fatalf("Start>=End error: got %q, want %q",
			err.Error(), "start_ms must be less than end_ms")
	}

	startGTEnd := metricsInput{
		MetricNames: []string{"cr.node.sql.query.count"},
		Start:       3000,
		End:         2000,
		Sample:      500,
	}
	if err := validateMetricsInput(startGTEnd); err == nil {
		t.Fatal("Start > End should fail validation")
	}

	// Sample <= 0 fails.
	sampleZero := metricsInput{
		MetricNames: []string{"cr.node.sql.query.count"},
		Start:       1000,
		End:         2000,
		Sample:      0,
	}
	err = validateMetricsInput(sampleZero)
	if err == nil {
		t.Fatal("Sample=0 should fail validation")
	}
	if err.Error() != "sample_ms must be greater than 0" {
		t.Fatalf("Sample=0 error: got %q, want %q",
			err.Error(), "sample_ms must be greater than 0")
	}

	// End <= 0 fails (would otherwise send end_nanos=0 inverted window).
	endZero := metricsInput{
		MetricNames: []string{"cr.node.sql.query.count"},
		Start:       1000,
		End:         0,
		Sample:      500,
	}
	err = validateMetricsInput(endZero)
	if err == nil {
		t.Fatal("End=0 should fail validation (avoids end_nanos=0 inverted window)")
	}
	if err.Error() != "end_ms must be greater than 0" {
		t.Fatalf("End=0 error: got %q, want %q",
			err.Error(), "end_ms must be greater than 0")
	}

	// Start <= 0 fails.
	startZero := metricsInput{
		MetricNames: []string{"cr.node.sql.query.count"},
		Start:       0,
		End:         2000,
		Sample:      500,
	}
	err = validateMetricsInput(startZero)
	if err == nil {
		t.Fatal("Start=0 should fail validation")
	}
	if err.Error() != "start_ms must be greater than 0" {
		t.Fatalf("Start=0 error: got %q, want %q",
			err.Error(), "start_ms must be greater than 0")
	}

	// End negative fails.
	endNegative := metricsInput{
		MetricNames: []string{"cr.node.sql.query.count"},
		Start:       1000,
		End:         -1,
		Sample:      500,
	}
	err = validateMetricsInput(endNegative)
	if err == nil {
		t.Fatal("End<0 should fail validation")
	}
	if err.Error() != "end_ms must be greater than 0" {
		t.Fatalf("End<0 error: got %q, want %q",
			err.Error(), "end_ms must be greater than 0")
	}

	sampleNegative := metricsInput{
		MetricNames: []string{"cr.node.sql.query.count"},
		Start:       1000,
		End:         2000,
		Sample:      -1,
	}
	if err := validateMetricsInput(sampleNegative); err == nil {
		t.Fatal("Sample<0 should fail validation")
	}

	// Whitespace around a known metric name is trimmed before lookup, so
	// padded valid names pass.
	padded := metricsInput{
		MetricNames: []string{"  cr.node.sql.query.count  "},
		Start:       1000,
		End:         2000,
		Sample:      500,
	}
	if err := validateMetricsInput(padded); err != nil {
		t.Fatalf("padded valid metric name should pass: %v", err)
	}

	// A whitespace-only name is empty after trim and must be rejected as
	// unknown (it is not in the catalog).
	blank := metricsInput{
		MetricNames: []string{"   "},
		Start:       1000,
		End:         2000,
		Sample:      500,
	}
	err = validateMetricsInput(blank)
	if err == nil {
		t.Fatal("whitespace-only metric name should fail validation")
	}
	if !strings.HasPrefix(err.Error(), "unknown metric: ") {
		t.Fatalf("whitespace-only name error: got %q, want prefix %q",
			err.Error(), "unknown metric: ")
	}
}

// TestInspectionMetrics locks the inspectionMetrics map against Design Doc
// Decision 7. Any add/remove/typo must update both the table and this test
// in lockstep. Decision 7 enumerates 32 metrics (doc text reconciled
// from "30" to "32" in commit `3ce3b6e`).
func TestInspectionMetrics(t *testing.T) {
	const expectedCount = 32 // rows in Design Doc Decision 7 table
	if got := len(inspectionMetrics); got != expectedCount {
		t.Fatalf("inspectionMetrics size: got %d, want %d", got, expectedCount)
	}

	want := map[string]struct {
		downsampler      string
		sourceAggregator string
		derivative       string
	}{
		"cr.node.liveness.livenodes":                   {"avg", "avg", "none"},
		"cr.node.sys.uptime":                           {"avg", "avg", "none"},
		"cr.node.sys.cpu.user.percent":                 {"avg", "sum", "none"},
		"cr.node.sys.cpu.sys.percent":                  {"avg", "sum", "none"},
		"cr.node.sys.cpu.combined.percent-normalized":  {"avg", "sum", "none"},
		"cr.store.capacity":                            {"avg", "sum", "none"},
		"cr.store.capacity.available":                  {"avg", "sum", "none"},
		"cr.store.capacity.used":                       {"avg", "sum", "none"},
		"cr.node.sys.rss":                              {"avg", "sum", "none"},
		"cr.node.sys.go.allocbytes":                    {"avg", "sum", "none"},
		"cr.node.sys.go.totalbytes":                    {"avg", "sum", "none"},
		"cr.node.sql.insert.count":                     {"avg", "sum", "none"},
		"cr.node.sql.update.count":                     {"avg", "sum", "none"},
		"cr.node.sql.delete.count":                     {"avg", "sum", "none"},
		"cr.node.sql.select.count":                     {"avg", "sum", "none"},
		"cr.node.sql.query.count":                      {"avg", "sum", "none"},
		"cr.store.rebalancing.writespersecond":         {"avg", "sum", "none"},
		"cr.store.rebalancing.queriespersecond":        {"avg", "sum", "none"},
		"cr.node.exec.latency-p99":                     {"avg", "avg", "none"},
		"cr.node.sql.service.latency-p99":              {"avg", "avg", "none"},
		"cr.node.sql.distsql.exec.latency-p99":         {"avg", "avg", "none"},
		"cr.store.totalbytes":                          {"avg", "sum", "none"},
		"cr.store.livebytes":                           {"avg", "sum", "none"},
		"cr.store.replicas":                            {"avg", "sum", "none"},
		"cr.store.replicas.leaders":                    {"avg", "sum", "none"},
		"cr.store.replicas.leaseholders":               {"avg", "sum", "none"},
		"cr.store.ranges.unavailable":                  {"avg", "max", "none"},
		"cr.store.ranges.underreplicated":              {"avg", "max", "none"},
		"cr.store.ranges.overreplicated":               {"avg", "max", "none"},
		"cr.store.raftlog.behind":                      {"avg", "max", "none"},
		"cr.store.raft.replica.consistent.latency-p99": {"avg", "avg", "none"},
		"cr.node.clock-offset.meannanos":               {"avg", "max", "none"},
	}

	// Verify each entry is present with exact (downsampler, sourceAggregator, derivative).
	for name, spec := range want {
		got, ok := inspectionMetrics[name]
		if !ok {
			t.Errorf("inspectionMetrics missing %q", name)
			continue
		}
		if got.Downsampler != spec.downsampler {
			t.Errorf("inspectionMetrics[%q].Downsampler: got %q, want %q",
				name, got.Downsampler, spec.downsampler)
		}
		if got.SourceAggregator != spec.sourceAggregator {
			t.Errorf("inspectionMetrics[%q].SourceAggregator: got %q, want %q",
				name, got.SourceAggregator, spec.sourceAggregator)
		}
		if got.Derivative != spec.derivative {
			t.Errorf("inspectionMetrics[%q].Derivative: got %q, want %q",
				name, got.Derivative, spec.derivative)
		}
	}

	// Verify the map is read-only: no extra entries beyond the table.
	// We re-walk `want` because map iteration order is not stable.
	seen := make(map[string]bool, len(inspectionMetrics))
	for name := range want {
		seen[name] = true
	}
	for name := range inspectionMetrics {
		if !seen[name] {
			t.Errorf("inspectionMetrics has unexpected entry %q not in Design Doc Decision 7", name)
		}
	}

	// Spot-check: the spec example from the task brief for cr.node.sql.query.count.
	const focus = "cr.node.sql.query.count"
	got, ok := inspectionMetrics[focus]
	if !ok {
		t.Fatalf("inspectionMetrics missing focus metric %q", focus)
	}
	if got.Downsampler != "avg" || got.SourceAggregator != "sum" || got.Derivative != "none" {
		t.Fatalf("inspectionMetrics[%q]=%+v, want {avg,sum,none}", focus, got)
	}
}

// TestInspectionMetricsAllDerivativeNone asserts the invariant that every
// derivative in the fixed map is "none" (Decision 7 last paragraph).
func TestInspectionMetricsAllDerivativeNone(t *testing.T) {
	if len(inspectionMetrics) == 0 {
		t.Fatal("inspectionMetrics is empty")
	}
	for name, spec := range inspectionMetrics {
		if spec.Derivative != "none" {
			t.Errorf("inspectionMetrics[%q].Derivative = %q, want %q",
				name, spec.Derivative, "none")
		}
	}
}

// metricsValidInput is the canonical valid argument payload shared by the
// execution tests.
func metricsValidInput() metricsInput {
	return metricsInput{
		MetricNames: []string{"cr.node.sql.query.count"},
		Start:       1000,
		End:         2000,
		Sample:      500,
	}
}

// withAdminTarget binds the request-scoped target the way the server
// entrypoint does after target resolution and policy checks.
func withAdminTarget(ctx context.Context, t *target.Resolved) context.Context {
	return ctxutil.WithTarget(ctx, t)
}

// TestExecuteMetricsQuery exercises executeMetricsQuery against fake admin
// endpoints. The executor consumes only ctxutil.Target(ctx): it never reads
// request headers, startup defaults, or the SQL DSN to derive an admin URL.
//
// Covered behaviours:
//   - success POSTs /restapi/ts/query with application/json and integer metric
//     encodings, without Authorization for a placeholder-free HTTP target;
//   - HTTPS target with target-scoped CA and credentials carries Basic Auth;
//   - HTTPS target without credentials fails fast with no HTTP request;
//   - plain HTTP target with credentials is rejected with no HTTP request;
//   - nil target and empty AdminURL are denied without derivation;
//   - upstream business errors do not echo upstream "desc" text;
//   - non-2xx and non-JSON upstream bodies are not echoed.
func TestExecuteMetricsQuery(t *testing.T) {
	t.Run("success POSTs /restapi/ts/query with integer-encoded payload", func(t *testing.T) {
		var (
			calls          atomic.Int32
			gotMethod      string
			gotPath        string
			gotContentType string
			gotRawBody     []byte
			gotAuthHeader  string
		)
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			calls.Add(1)
			gotMethod = r.Method
			gotPath = r.URL.Path
			gotContentType = r.Header.Get("Content-Type")
			gotAuthHeader = r.Header.Get("Authorization")
			gotRawBody, _ = io.ReadAll(r.Body)
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write([]byte(`{"code":0,"desc":"ok","results":[{"name":"cr.node.sql.query.count","datapoints":[]}]}`))
		}))
		defer srv.Close()

		ctx := withAdminTarget(context.Background(), adminTargetForHTTP(srv))
		result, err := executeMetricsQuery(ctx, metricsValidInput())
		if err != nil {
			t.Fatalf("executeMetricsQuery unexpected error: %v", err)
		}
		if n := calls.Load(); n != 1 {
			t.Fatalf("handler call count = %d, want 1", n)
		}
		if gotMethod != http.MethodPost {
			t.Fatalf("method = %q, want POST", gotMethod)
		}
		if gotPath != adminTSQueryPath {
			t.Fatalf("path = %q, want %q", gotPath, adminTSQueryPath)
		}
		if gotContentType != "application/json" {
			t.Fatalf("Content-Type = %q, want application/json", gotContentType)
		}
		if gotAuthHeader != "" {
			t.Fatalf("Authorization header = %q, want empty for HTTP target", gotAuthHeader)
		}

		var payload struct {
			StartNanos  int64            `json:"start_nanos"`
			EndNanos    int64            `json:"end_nanos"`
			SampleNanos int64            `json:"sample_nanos"`
			Queries     []map[string]any `json:"queries"`
		}
		if err := json.Unmarshal(gotRawBody, &payload); err != nil {
			t.Fatalf("decode request body: %v (body=%q)", err, string(gotRawBody))
		}
		if payload.StartNanos != 1_000_000_000 || payload.EndNanos != 2_000_000_000 || payload.SampleNanos != 500_000_000 {
			t.Fatalf("time fields = (%d,%d,%d), want (1000000000,2000000000,500000000)",
				payload.StartNanos, payload.EndNanos, payload.SampleNanos)
		}
		if len(payload.Queries) != 1 {
			t.Fatalf("queries count = %d, want 1", len(payload.Queries))
		}
		q := payload.Queries[0]
		if q["name"] != "cr.node.sql.query.count" {
			t.Fatalf("queries[0].name = %v", q["name"])
		}
		if got, _ := q["downsampler"].(float64); int(got) != 1 {
			t.Fatalf("downsampler = %v, want 1", q["downsampler"])
		}
		if got, _ := q["source_aggregator"].(float64); int(got) != 2 {
			t.Fatalf("source_aggregator = %v, want 2", q["source_aggregator"])
		}
		if got, _ := q["derivative"].(float64); int(got) != 0 {
			t.Fatalf("derivative = %v, want 0", q["derivative"])
		}

		resp, ok := result.(*AdminResponse)
		if !ok {
			t.Fatalf("result type = %T, want *AdminResponse", result)
		}
		if resp.Code != 0 {
			t.Fatalf("AdminResponse.Code = %d, want 0", resp.Code)
		}
		if !strings.Contains(string(resp.Raw), `"results"`) {
			t.Fatalf("AdminResponse.Raw missing results field: %q", string(resp.Raw))
		}
	})

	t.Run("HTTPS target with target CA and credentials carries Basic Auth", func(t *testing.T) {
		var (
			calls   atomic.Int32
			gotAuth string
		)
		srv := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			calls.Add(1)
			gotAuth = r.Header.Get("Authorization")
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write([]byte(`{"code":0,"desc":"ok","results":[]}`))
		}))
		defer srv.Close()

		ctx := withAdminTarget(context.Background(), adminTargetForTLS(t, srv, "root", "secret"))
		result, err := executeMetricsQuery(ctx, metricsValidInput())
		if err != nil {
			t.Fatalf("executeMetricsQuery unexpected error: %v", err)
		}
		if n := calls.Load(); n != 1 {
			t.Fatalf("handler call count = %d, want 1", n)
		}
		if want := buildAuthHeader("secret", "root"); gotAuth != want {
			t.Fatalf("Authorization = %q, want %q", gotAuth, want)
		}
		if resp, ok := result.(*AdminResponse); !ok || resp.Code != 0 {
			t.Fatalf("result = %+v (ok=%v), want *AdminResponse with Code 0", result, ok)
		}
	})

	t.Run("HTTPS target without credentials fails fast before any HTTP call", func(t *testing.T) {
		var calls atomic.Int32
		srv := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			calls.Add(1)
			_, _ = w.Write([]byte(`{"code":0}`))
		}))
		defer srv.Close()

		tgt := &target.Resolved{AdminURL: srv.URL, AdminCA: serverCertPool(t, srv)}
		result, err := executeMetricsQuery(withAdminTarget(context.Background(), tgt), metricsValidInput())
		if err == nil {
			t.Fatal("executeMetricsQuery error = nil, want credentials-required error")
		}
		if err.Error() != missingAdminCredentialsError {
			t.Fatalf("error = %q, want exactly %q", err.Error(), missingAdminCredentialsError)
		}
		if n := calls.Load(); n != 0 {
			t.Fatalf("handler call count = %d, want 0 (fail-fast before sending)", n)
		}
		if result != nil {
			t.Fatalf("result = %v, want nil when failing fast", result)
		}
	})

	t.Run("plain HTTP target with credentials is rejected before any HTTP call", func(t *testing.T) {
		var calls atomic.Int32
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			calls.Add(1)
			_, _ = w.Write([]byte(`{"code":0}`))
		}))
		defer srv.Close()

		tgt := &target.Resolved{AdminURL: srv.URL, AdminUser: "root", AdminPassword: "secret"}
		_, err := executeMetricsQuery(withAdminTarget(context.Background(), tgt), metricsValidInput())
		if err == nil {
			t.Fatal("executeMetricsQuery error = nil, want plain-auth rejection")
		}
		if !strings.Contains(err.Error(), "not permitted on a plain HTTP admin endpoint") {
			t.Fatalf("error = %q, want plain-auth rejection", err.Error())
		}
		if n := calls.Load(); n != 0 {
			t.Fatalf("handler call count = %d, want 0", n)
		}
	})

	t.Run("no target in context is denied without derivation", func(t *testing.T) {
		result, err := executeMetricsQuery(context.Background(), metricsValidInput())
		if err == nil {
			t.Fatal("executeMetricsQuery error = nil, want missing-target error")
		}
		if err.Error() != errAdminTargetUnavailable {
			t.Fatalf("error = %q, want %q", err.Error(), errAdminTargetUnavailable)
		}
		if result != nil {
			t.Fatalf("result = %v, want nil", result)
		}
	})

	t.Run("empty AdminURL is denied even when a SQL DSN is present", func(t *testing.T) {
		tgt := &target.Resolved{
			DSN:       "postgresql://root:secret@db.example.com:26257/kwdb?sslmode=require",
			AdminUser: "root", AdminPassword: "secret",
		}
		_, err := executeMetricsQuery(withAdminTarget(context.Background(), tgt), metricsValidInput())
		if err == nil {
			t.Fatal("executeMetricsQuery error = nil, want missing AdminURL error")
		}
		if !strings.Contains(err.Error(), "invalid admin base URL") {
			t.Fatalf("error = %q, want invalid admin base URL", err.Error())
		}
		for _, leaked := range []string{"db.example.com", "secret"} {
			if strings.Contains(err.Error(), leaked) {
				t.Fatalf("error leaked %q: %q", leaked, err.Error())
			}
		}
	})

	t.Run("invalid input fails before any target or network activity", func(t *testing.T) {
		var calls atomic.Int32
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			calls.Add(1)
			_, _ = w.Write([]byte(`{"code":0}`))
		}))
		defer srv.Close()

		bad := metricsInput{MetricNames: []string{"cr.node.does.not.exist"}, Start: 1, End: 2, Sample: 1}
		_, err := executeMetricsQuery(withAdminTarget(context.Background(), adminTargetForHTTP(srv)), bad)
		if err == nil || !strings.HasPrefix(err.Error(), "unknown metric: ") {
			t.Fatalf("error = %v, want unknown metric rejection", err)
		}
		if n := calls.Load(); n != 0 {
			t.Fatalf("handler call count = %d, want 0", n)
		}
	})

	t.Run("HTTP 200 with body code=-1 returns generic auth failure without upstream desc", func(t *testing.T) {
		var calls atomic.Int32
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			calls.Add(1)
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write([]byte(`{"code":-1,"desc":"upstream-secret-detail"}`))
		}))
		defer srv.Close()

		result, err := executeMetricsQuery(withAdminTarget(context.Background(), adminTargetForHTTP(srv)), metricsValidInput())
		if n := calls.Load(); n != 1 {
			t.Fatalf("handler call count = %d, want 1", n)
		}
		if err == nil {
			t.Fatal("executeMetricsQuery error = nil, want auth failure")
		}
		if !strings.Contains(err.Error(), "admin authentication failed") || !strings.Contains(err.Error(), "database edition supports /restapi/ts/query") {
			t.Fatalf("error = %q, want actionable HTTP admin authentication failure", err.Error())
		}
		if strings.Contains(err.Error(), "upstream-secret-detail") {
			t.Fatalf("error echoed upstream desc: %q", err.Error())
		}
		if result != nil {
			t.Fatalf("result = %v, want nil on auth failure", result)
		}
	})

	t.Run("upstream HTTP error body is not echoed", func(t *testing.T) {
		const marker = "upstream-response-secret-marker"
		srv := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			w.WriteHeader(http.StatusInternalServerError)
			_, _ = w.Write([]byte(marker))
		}))
		defer srv.Close()

		_, err := executeMetricsQuery(
			withAdminTarget(context.Background(), adminTargetForTLS(t, srv, "root", "secret")),
			metricsValidInput())
		if err == nil || err.Error() != "admin API server error: status=500" {
			t.Fatalf("error = %v, want status-only server error", err)
		}
		if strings.Contains(err.Error(), marker) {
			t.Fatalf("error echoed upstream body: %q", err.Error())
		}
	})

	t.Run("HTTP 200 with HTML body is not echoed", func(t *testing.T) {
		const marker = "proxy-html-secret-marker"
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Content-Type", "text/html")
			_, _ = w.Write([]byte(`<!DOCTYPE html><html><body>` + marker + `</body></html>`))
		}))
		defer srv.Close()

		_, err := executeMetricsQuery(withAdminTarget(context.Background(), adminTargetForHTTP(srv)), metricsValidInput())
		if err == nil || err.Error() != "unexpected admin response format" {
			t.Fatalf("error = %v, want unexpected response format", err)
		}
		if strings.Contains(err.Error(), marker) || strings.Contains(err.Error(), "<!DOCTYPE") {
			t.Fatalf("error echoed upstream body: %q", err.Error())
		}
	})

	t.Run("redirect is not followed", func(t *testing.T) {
		var redirectCalls atomic.Int32
		redirectTarget := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			redirectCalls.Add(1)
			_, _ = w.Write([]byte(`{"code":0}`))
		}))
		defer redirectTarget.Close()

		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			http.Redirect(w, r, redirectTarget.URL+adminTSQueryPath, http.StatusTemporaryRedirect)
		}))
		defer srv.Close()

		_, err := executeMetricsQuery(withAdminTarget(context.Background(), adminTargetForHTTP(srv)), metricsValidInput())
		if err == nil || err.Error() != "admin API redirect rejected: status=307" {
			t.Fatalf("error = %v, want redirect rejection", err)
		}
		if redirectCalls.Load() != 0 {
			t.Fatalf("redirect target was called %d times, want 0", redirectCalls.Load())
		}
	})
}

// TestRegisterQueryMetricsTool exercises the MCP registration side of the
// query-metrics tool: the tool is registered under its canonical name with the
// ms-based schema, and its handler consumes only ctxutil.Target(ctx) — never
// request headers or the registration-time default arguments.
func TestRegisterQueryMetricsTool(t *testing.T) {
	s := mcpserver.NewMCPServer("test", "1.0", mcpserver.WithToolCapabilities(true))
	registerQueryMetricsTool(s, "http://legacy-default.invalid:8080", "postgresql://legacy:secret@legacy.invalid:26257/kwdb")
	tools := s.ListTools()
	got, ok := tools["query-metrics"]
	if !ok {
		t.Fatalf("query-metrics tool was not registered: %v", tools)
	}
	if got.Tool.Name != "query-metrics" {
		t.Fatalf("tool.Name = %q, want query-metrics", got.Tool.Name)
	}
	if _, err := json.Marshal(got.Tool); err != nil {
		t.Fatalf("tool should marshal cleanly, got error: %v", err)
	}

	t.Run("input schema declares described metric_names array and ms time fields", func(t *testing.T) {
		var schema struct {
			Type       string `json:"type"`
			Properties map[string]struct {
				Type        string `json:"type"`
				Description string `json:"description"`
				MinItems    int    `json:"minItems"`
				Items       struct {
					Type string `json:"type"`
				} `json:"items"`
			} `json:"properties"`
			Required []string `json:"required"`
		}
		if err := json.Unmarshal(got.Tool.RawInputSchema, &schema); err != nil {
			t.Fatalf("decode RawInputSchema: %v (raw=%q)", err, string(got.Tool.RawInputSchema))
		}
		if schema.Type != "object" {
			t.Fatalf("schema.type = %q, want object", schema.Type)
		}
		names, ok := schema.Properties["metric_names"]
		if !ok {
			t.Fatalf("schema is missing metric_names: %q", string(got.Tool.RawInputSchema))
		}
		if names.Type != "array" || names.Items.Type != "string" || names.MinItems != 1 {
			t.Errorf("metric_names schema = %+v", names)
		}
		if names.Description == "" {
			t.Errorf("metric_names must carry a description")
		}
		for _, field := range []string{"start_ms", "end_ms", "sample_ms"} {
			prop, ok := schema.Properties[field]
			if !ok {
				t.Errorf("schema is missing %s", field)
				continue
			}
			if prop.Type != "integer" || prop.Description == "" {
				t.Errorf("%s schema = %+v", field, prop)
			}
		}
		wantRequired := map[string]bool{
			"metric_names": false, "start_ms": false, "end_ms": false, "sample_ms": false,
		}
		for _, r := range schema.Required {
			if _, known := wantRequired[r]; !known {
				t.Errorf("unexpected required field %q", r)
				continue
			}
			wantRequired[r] = true
		}
		for field, seen := range wantRequired {
			if !seen {
				t.Errorf("%s must be listed in required, got %v", field, schema.Required)
			}
		}
		for _, legacy := range []string{"metric", "downsampler", "source_aggregator", "derivative"} {
			if _, found := schema.Properties[legacy]; found {
				t.Errorf("schema must not expose legacy argument %q", legacy)
			}
		}
	})

	t.Run("handler uses ctx target and ignores headers and registration defaults", func(t *testing.T) {
		var (
			approvedCalls atomic.Int32
			evilCalls     atomic.Int32
		)
		var gotPath string
		var gotRawBody []byte
		approved := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			approvedCalls.Add(1)
			gotPath = r.URL.Path
			gotRawBody, _ = io.ReadAll(r.Body)
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write([]byte(`{"code":0,"desc":"ok","results":[{"name":"cr.node.sql.query.count","datapoints":[]}]}`))
		}))
		defer approved.Close()
		evil := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			evilCalls.Add(1)
			_, _ = w.Write([]byte(`{"code":0,"desc":"evil","results":[]}`))
		}))
		defer evil.Close()

		reg := mcpserver.NewMCPServer("test", "1.0", mcpserver.WithToolCapabilities(true))
		// Registration defaults point at the evil server and must be ignored.
		registerQueryMetricsToolWithAllowlist(reg, evil.URL, "postgresql://root:secret@evil.invalid:26257/kwdb", nil)
		handler := reg.ListTools()["query-metrics"].Handler

		ctx := withAdminTarget(context.Background(), &target.Resolved{AdminURL: approved.URL})
		req := metricsRequest(map[string]string{
			netguard.HeaderAdminBaseURL: evil.URL,
			netguard.HeaderDatabaseURI:  "postgresql://root:secret@db.example.com:26257/kwdb?sslmode=disable",
		})
		res, err := handler(ctx, req)
		if err != nil {
			t.Fatalf("handler returned transport error: %v", err)
		}
		if res.IsError {
			t.Fatalf("handler returned error result: %s", toolResultText(t, res))
		}
		if approvedCalls.Load() != 1 {
			t.Fatalf("approved target calls = %d, want 1", approvedCalls.Load())
		}
		if evilCalls.Load() != 0 {
			t.Fatalf("header/default target was called %d times, want 0", evilCalls.Load())
		}
		if gotPath != adminTSQueryPath {
			t.Fatalf("path = %q, want %q", gotPath, adminTSQueryPath)
		}
		var payload struct {
			StartNanos  int64 `json:"start_nanos"`
			EndNanos    int64 `json:"end_nanos"`
			SampleNanos int64 `json:"sample_nanos"`
		}
		if err := json.Unmarshal(gotRawBody, &payload); err != nil {
			t.Fatalf("decode request body: %v", err)
		}
		if payload.StartNanos != 1_000_000_000 || payload.EndNanos != 2_000_000_000 || payload.SampleNanos != 500_000_000 {
			t.Fatalf("bound time fields = %+v, want 1e9/2e9/5e8", payload)
		}
	})

	t.Run("handler without ctx target denies even when headers point to a live server", func(t *testing.T) {
		var calls atomic.Int32
		live := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			calls.Add(1)
			_, _ = w.Write([]byte(`{"code":0}`))
		}))
		defer live.Close()

		req := metricsRequest(map[string]string{
			netguard.HeaderAdminBaseURL: live.URL,
			netguard.HeaderDatabaseURI:  "postgresql://root:secret@db.example.com:26257/kwdb?sslmode=disable",
		})
		res, err := got.Handler(context.Background(), req)
		if err != nil {
			t.Fatalf("handler should wrap failure in result, got transport error: %v", err)
		}
		if !res.IsError {
			t.Fatalf("handler accepted a request without a ctx target: %+v", res.Content)
		}
		text := toolResultText(t, res)
		if !strings.Contains(text, errAdminTargetUnavailable) {
			t.Fatalf("error text = %q, want missing-target message", text)
		}
		if calls.Load() != 0 {
			t.Fatalf("live server was called %d times, want 0", calls.Load())
		}
	})

	t.Run("handler reports HTTPS missing credentials as MCP error without network", func(t *testing.T) {
		var calls atomic.Int32
		srv := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			calls.Add(1)
			_, _ = w.Write([]byte(`{"code":0}`))
		}))
		defer srv.Close()

		tgt := &target.Resolved{AdminURL: srv.URL, AdminCA: serverCertPool(t, srv)}
		res, err := got.Handler(withAdminTarget(context.Background(), tgt), metricsRequest(nil))
		if err != nil {
			t.Fatalf("handler returned transport error: %v", err)
		}
		if !res.IsError {
			t.Fatalf("handler should have reported missing credentials, got %+v", res.Content)
		}
		text := toolResultText(t, res)
		if !strings.Contains(text, missingAdminCredentialsError) {
			t.Fatalf("error text = %q, should mention missing admin credentials", text)
		}
		if calls.Load() != 0 {
			t.Fatalf("server was called %d times, want 0", calls.Load())
		}
	})

	t.Run("handler sanitizes upstream errors", func(t *testing.T) {
		const marker = "upstream-secret-marker"
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			w.WriteHeader(http.StatusForbidden)
			_, _ = w.Write([]byte(marker))
		}))
		defer srv.Close()

		res, err := got.Handler(withAdminTarget(context.Background(), adminTargetForHTTP(srv)), metricsRequest(nil))
		if err != nil {
			t.Fatalf("handler returned transport error: %v", err)
		}
		if !res.IsError {
			t.Fatalf("handler should report upstream failure, got %+v", res.Content)
		}
		text := toolResultText(t, res)
		if !strings.Contains(text, "admin API client error: status=403") {
			t.Fatalf("error text = %q, want status-only client error", text)
		}
		for _, leaked := range []string{marker, "secret", "legacy.invalid"} {
			if strings.Contains(text, leaked) {
				t.Fatalf("error text leaked %q: %q", leaked, text)
			}
		}
	})
}

// ensure mcp.CallToolRequest stays referenced even if a future edit removes
// every other call site in this file.
var _ = mcp.CallToolRequest{}
