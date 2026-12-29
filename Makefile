.PHONY: build run run-http run-http-request run-sse clean deps install test test-stdio-integration test-sse-integration test-http-integration release

# Build the application
build:
	go build -mod=vendor -trimpath -o bin/kwdb-mcp-server ./cmd/kwdb-mcp-server

release:
	bash ./release.sh

# Example local settings. Override on the command line, for example:
#   make run-http DSN_FILE=/path/to/kwdb.dsn AUTH_TOKEN_FILE=/path/to/mcp.token
HOST ?= 127.0.0.1
PORT ?= 8080
DSN_FILE ?= /run/secrets/kwdb.dsn
AUTH_TOKEN_FILE ?= /run/secrets/mcp.token
ALLOWED_HOSTS ?= localhost,127.0.0.1
ALLOWED_ORIGINS ?=
ALLOWED_DB_HOSTS ?=
RATE_LIMIT_RPS ?= 20
RATE_LIMIT_BURST ?= 40
TLS_CERT ?=
TLS_KEY ?=
ADMIN_BASE_URL ?=
ADMIN_CA_FILE ?=
ADMIN_CREDENTIALS_FILE ?=
ADMIN_USE_DB_CREDENTIALS ?=

# Run the application with stdio (fixed target mode; no HTTP token)
run: build
	./bin/kwdb-mcp-server -t stdio --dsn-file $(DSN_FILE)

# Run Streamable HTTP with a fixed target.
# Plain HTTP is accepted only when HOST is a loopback address. For a non-loopback
# HOST, also set TLS_CERT and TLS_KEY and list the exact public name in ALLOWED_HOSTS.
# For fixed HTTPS metrics, set either ADMIN_CREDENTIALS_FILE or ADMIN_USE_DB_CREDENTIALS=1
# (and optionally ADMIN_BASE_URL / ADMIN_CA_FILE).
run-http: build
	./bin/kwdb-mcp-server -t http --host $(HOST) -p $(PORT) \
		--auth-token-file $(AUTH_TOKEN_FILE) \
		--allowed-hosts $(ALLOWED_HOSTS) \
		--target-mode fixed --dsn-file $(DSN_FILE) \
		--rate-limit-rps $(RATE_LIMIT_RPS) --rate-limit-burst $(RATE_LIMIT_BURST) \
		$(if $(and $(TLS_CERT),$(TLS_KEY)),--tls-cert $(TLS_CERT) --tls-key $(TLS_KEY)) \
		$(if $(ALLOWED_ORIGINS),--allowed-origins "$(ALLOWED_ORIGINS)") \
		$(if $(ADMIN_BASE_URL),--admin-base-url "$(ADMIN_BASE_URL)") \
		$(if $(ADMIN_CA_FILE),--admin-ca-file "$(ADMIN_CA_FILE)") \
		$(if $(ADMIN_CREDENTIALS_FILE),--admin-credentials-file "$(ADMIN_CREDENTIALS_FILE)") \
		$(if $(filter 1 true,$(ADMIN_USE_DB_CREDENTIALS)),--admin-use-db-credentials)

# Run Streamable HTTP in request mode (no startup DSN; clients send X-Database-URI
# and, for metrics, optionally X-Admin-Base-URL on each request).
# The default allowlist requires ALLOWED_DB_HOSTS. For a dedicated trusted backend,
# change --target-authorization to delegated explicitly.
run-http-request: build
	./bin/kwdb-mcp-server -t http --host $(HOST) -p $(PORT) \
		--auth-token-file $(AUTH_TOKEN_FILE) \
		--allowed-hosts $(ALLOWED_HOSTS) \
		--target-mode request --target-authorization allowlist \
		--allowed-db-hosts "$(ALLOWED_DB_HOSTS)" \
		--rate-limit-rps $(RATE_LIMIT_RPS) --rate-limit-burst $(RATE_LIMIT_BURST) \
		$(if $(and $(TLS_CERT),$(TLS_KEY)),--tls-cert $(TLS_CERT) --tls-key $(TLS_KEY)) \
		$(if $(ALLOWED_ORIGINS),--allowed-origins "$(ALLOWED_ORIGINS)")

# Run legacy SSE (deprecated). It still requires a Bearer token and allowed hosts;
# clients must send Authorization on both /sse and every /message POST.
run-sse: build
	./bin/kwdb-mcp-server -t sse --host $(HOST) -p $(PORT) \
		--auth-token-file $(AUTH_TOKEN_FILE) \
		--allowed-hosts $(ALLOWED_HOSTS) \
		--target-mode fixed --dsn-file $(DSN_FILE) \
		--rate-limit-rps $(RATE_LIMIT_RPS) --rate-limit-burst $(RATE_LIMIT_BURST) \
		$(if $(and $(TLS_CERT),$(TLS_KEY)),--tls-cert $(TLS_CERT) --tls-key $(TLS_KEY))

# Clean build artifacts
clean:
	rm -rf bin/

# Dependency maintenance only; a normal build uses vendor/.
deps:
	go mod tidy

install:
	cp bin/kwdb-mcp-server /usr/local/bin/kwdb-mcp-server

# Run all unit tests
test:
	go test -mod=vendor -v ./pkg/... ./cmd/...

# Run integration tests
test-stdio-integration:
	CONNECTION_STRING=$(CONNECTION_STRING) go test -v ./tests/stdio_integration_test.go

# Run SSE integration tests
test-sse-integration:
	BASE_URL="$(BASE_URL)" KWDB_MCP_AUTH_TOKEN_FILE="$(AUTH_TOKEN_FILE)" go test -v ./tests -run '^TestSSEServer$$'

# Run HTTP integration tests
test-http-integration:
	BASE_URL="$(BASE_URL)" KWDB_MCP_AUTH_TOKEN_FILE="$(AUTH_TOKEN_FILE)" go test -v ./tests -run '^TestHTTP'
