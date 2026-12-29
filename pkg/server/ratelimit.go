package server

import (
	"context"
	"fmt"
	"math"

	"gitee.com/kwdb/kwdb-mcp-server/pkg/netguard"
	"github.com/mark3labs/mcp-go/mcp"
	mcpserver "github.com/mark3labs/mcp-go/server"
	"golang.org/x/time/rate"
)

// Default tool-call rate limit values used by the CLI. Library callers of
// CreateServer/CreateServerWithConfig keep the historical unlimited behavior
// unless they set RateLimitRPS explicitly.
const (
	DefaultRateLimitRPS   = 20.0
	DefaultRateLimitBurst = 40
)

// RateLimitExceededCode is the JSON-RPC error code emitted when a tools/call
// request is denied by the rate limiter. It is an application-defined code
// outside the JSON-RPC reserved range (-32768..-32000) and outside the MCP
// reserved server-error range (-32020..-32099). mcp-go's server.WithRateLimit
// defaults to -32029, which is inside that reserved range, so this server
// overrides OnDeny to emit RateLimitExceededCode instead.
const RateLimitExceededCode = 4290

// rateLimitDeniedMessage is the human-readable denial message.
const rateLimitDeniedMessage = "rate limit exceeded: too many tool calls"

// RateLimitExceededError is the JSON-RPC error returned when a tools/call
// request exceeds the configured per-client rate limit.
type RateLimitExceededError struct{}

// Error implements error.
func (RateLimitExceededError) Error() string {
	return rateLimitDeniedMessage
}

// JSONRPCError renders the rate-limit denial with the application-defined
// RateLimitExceededCode instead of the SDK default -32029.
func (RateLimitExceededError) JSONRPCError() mcp.JSONRPCError {
	return mcp.JSONRPCError{
		JSONRPC: mcp.JSONRPC_VERSION,
		Error: mcp.JSONRPCErrorDetails{
			Code:    RateLimitExceededCode,
			Message: rateLimitDeniedMessage,
		},
	}
}

// ValidateRateLimit validates the CLI/ServerConfig rate-limit pair before it
// is handed to mcp-go's server.WithRateLimit (which panics on bad values).
//
//	rps == 0             disables rate limiting (burst is ignored)
//	rps > 0, burst >= 1  enables per-client-IP limiting
//	rps < 0, NaN or Inf  invalid
//	burst < 0            invalid; with rps > 0 burst must be >= 1
func ValidateRateLimit(rps float64, burst int) error {
	if math.IsNaN(rps) || math.IsInf(rps, 0) || rps < 0 {
		return fmt.Errorf("rate limit RPS must be a finite non-negative number (0 disables rate limiting), got %v", rps)
	}
	if burst < 0 {
		return fmt.Errorf("rate limit burst must be non-negative, got %d", burst)
	}
	if rps == 0 {
		return nil
	}
	if burst < 1 {
		return fmt.Errorf("rate limit burst must be >= 1 when RPS is greater than 0, got %d", burst)
	}
	return nil
}

// rateLimitServerOption builds the mcp-go server option for the configured
// tool rate limit. It must only be called after ValidateRateLimit succeeds
// and with rps > 0 (rps == 0 means disabled).
//
// Keying:
//   - Streamable HTTP: key is the direct peer IP stored in the request
//     context by ServeHTTPWithOptions's HTTPContextFunc (RemoteAddr only;
//     X-Forwarded-For/X-Real-IP are never trusted).
//   - stdio, SSE, or any context without a client IP: KeyFunc returns "", so
//     mcp-go places those calls in one shared bucket.
//
// Only tools/call is limited; listing, resources, prompts and initialize are
// not rate limited by the SDK hook.
func rateLimitServerOption(rps float64, burst int) mcpserver.ServerOption {
	return mcpserver.WithRateLimit(mcpserver.RateLimitOpts{
		PerSessionRPS:   rate.Limit(rps),
		PerSessionBurst: burst,
		KeyFunc: func(ctx context.Context, _ mcp.CallToolRequest) string {
			return netguard.ClientIPFromContext(ctx)
		},
		OnDeny: func(context.Context, mcp.CallToolRequest, string) error {
			// Return the custom application-defined code rather than the
			// SDK default -32029, which is in MCP's reserved range.
			return mcpserver.NewHandlerError(RateLimitExceededError{})
		},
	})
}
