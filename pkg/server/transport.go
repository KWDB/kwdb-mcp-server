package server

import (
	"context"
	"errors"
	"log"
	"mime"
	"net/http"
	"time"

	"gitee.com/kwdb/kwdb-mcp-server/pkg/ctxutil"
	"gitee.com/kwdb/kwdb-mcp-server/pkg/target"
	"github.com/mark3labs/mcp-go/server"
)

type HTTPTLSConfig struct{ CertFile, KeyFile string }

type HTTPOptions struct {
	TLS            *HTTPTLSConfig
	AllowedOrigins []string
	AllowedHosts   []string
	AuthTokenFile  string
}

func (c *HTTPTLSConfig) Enabled() bool { return c != nil && c.CertFile != "" && c.KeyFile != "" }
func (c *HTTPTLSConfig) Validate() error {
	if c != nil && (c.CertFile == "") != (c.KeyFile == "") {
		return errors.New("provide both TLS certificate and key")
	}
	return nil
}

// The old entry points cannot express a service identity. Fail before listening.
func ServeHTTP(_ *Server, _ string, _ *HTTPTLSConfig) error {
	return errors.New("use ServeHTTPWithOptions with AuthTokenFile")
}
func ServeSSE(_ *Server, _, _ string) error {
	return errors.New("use ServeSSEWithOptions with AuthTokenFile")
}
func ServeHTTPWithOptions(s *Server, addr string, opts HTTPOptions) error {
	return serveNetwork(s, addr, opts, false)
}
func ServeSSEWithOptions(s *Server, addr string, opts HTTPOptions) error {
	return serveNetwork(s, addr, opts, true)
}

func serveNetwork(s *Server, addr string, opts HTTPOptions, sse bool) error {
	h, closeTransport, err := networkHandler(s, addr, opts, sse)
	if err != nil {
		return err
	}
	defer closeTransport()
	srv := &http.Server{Addr: addr, Handler: h, ReadHeaderTimeout: 15 * time.Second, ReadTimeout: 30 * time.Second, IdleTimeout: 2 * time.Minute, MaxHeaderBytes: 64 << 10}
	if opts.TLS.Enabled() {
		return srv.ListenAndServeTLS(opts.TLS.CertFile, opts.TLS.KeyFile)
	}
	return srv.ListenAndServe()
}

// The SDK session stores are private to one listener and one service identity.
// Rotation replaces the listener (including every session) rather than reusing it.
func networkHandler(s *Server, addr string, opts HTTPOptions, sse bool) (http.Handler, func(), error) {
	if s == nil || s.policy == nil || s.MCPServer == nil {
		return nil, nil, errors.New("server policy required")
	}
	guard, err := newGuard(addr, opts)
	if err != nil {
		return nil, nil, err
	}
	mux := http.NewServeMux()
	var shutdown func(context.Context) error
	if sse {
		log.Print("Standalone SSE is deprecated; prefer Streamable HTTP /mcp")
		// Relative endpoints keep the client on its authenticated origin. The
		// outer guard owns CORS, including the final headers at stream flush.
		stream := server.NewSSEServer(s.MCPServer, server.WithUseFullURLForMessageEndpoint(false), server.WithSSEAllowedHosts(opts.AllowedHosts...))
		mux.Handle("/sse", stream.SSEHandler())
		mux.Handle("/message", stream.MessageHandler())
		shutdown = stream.Shutdown
	} else {
		options := []server.StreamableHTTPOption{
			server.WithAllowedHosts(opts.AllowedHosts...),
			server.WithSessionOwner(func(r *http.Request) string { return ServiceIdentityFromContext(r.Context()) }),
			server.WithSessionIdleTTL(30 * time.Minute),
		}
		if d := resolveHTTPHeartbeatInterval(); d > 0 {
			options = append(options, server.WithHeartbeatInterval(d))
		}
		stream := server.NewStreamableHTTPServer(s.MCPServer, options...)
		mux.Handle("/mcp", stream)
		shutdown = stream.Shutdown
	}
	return guard(s.withTarget(mux)), func() {
		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		_ = shutdown(ctx)
	}, nil
}

func (s *Server) withTarget(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method == http.MethodPost {
			typ, _, err := mime.ParseMediaType(r.Header.Get("Content-Type"))
			if err != nil || typ != "application/json" || len(r.Header.Values("Content-Type")) != 1 {
				http.Error(w, "expected application/json", http.StatusUnsupportedMediaType)
				return
			}
		}
		t, err := s.policy.Resolve(r.Header)
		r.Header.Del(target.HeaderDatabaseURI)
		r.Header.Del(target.HeaderAdminBaseURL)
		if err != nil {
			if errors.Is(err, target.ErrForbidden) {
				http.Error(w, "target denied", http.StatusForbidden)
			} else {
				http.Error(w, "invalid target headers", http.StatusBadRequest)
			}
			return
		}
		// Long-lived stream setup never grants a target to later messages.
		if r.Method == http.MethodPost {
			r = r.WithContext(ctxutil.WithTarget(r.Context(), t))
		}
		next.ServeHTTP(w, r)
	})
}
