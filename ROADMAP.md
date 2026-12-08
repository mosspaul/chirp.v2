# Budget App Backend: Technical Roadmap

A build plan for a Go backend using `net/http` and `pgx`, written for a developer coming from .NET + Entity Framework. This document covers **how to build**, not **what to build**. Once you've decided on a feature, the [Feature Playbook](#feature-playbook-the-repeatable-recipe) tells you exactly which steps to follow.

---

## Table of Contents

0. [Principles](#0-principles)
1. [Phase 0: Tooling and prerequisites](#phase-0-tooling-and-prerequisites)
2. [Phase 1: Project skeleton](#phase-1-project-skeleton)
3. [Phase 2: Postgres and migrations](#phase-2-postgres-and-migrations)
4. [Phase 3: First vertical slice](#phase-3-first-vertical-slice)
5. [Phase 4: HTTP plumbing](#phase-4-http-plumbing)
6. [Phase 5: Testing](#phase-5-testing)
7. [Phase 6: Transactions and multi-table writes](#phase-6-transactions-and-multi-table-writes)
8. [Phase 7: Hardening](#phase-7-hardening)
9. [Feature Playbook](#feature-playbook-the-repeatable-recipe)
10. [Reference: SQL and pgx patterns](#reference-sql-and-pgx-patterns)
11. [Reference: Error handling strategy](#reference-error-handling-strategy)
12. [Reference: Common pitfalls](#reference-common-pitfalls)
13. [Reference: .NET to Go glossary](#reference-net-to-go-glossary)

---

## 0. Principles

Keep these in mind through every phase. They resolve most "where does this go?" questions.

1. **Dependencies point inward.** `httpapi -> service -> domain`, and `postgres -> domain`. `domain` imports nothing from your project. Only `main` knows about everything.
2. **Define interfaces where they are used.** The service package declares the store interface it needs. The postgres package just happens to satisfy it. Don't create an interface until a consumer needs a seam (usually for tests).
3. **Handlers are thin.** Decode, call service, encode. No business rules, no SQL.
4. **Services own rules.** Validation of business invariants, orchestration across stores, transactions boundaries (decided here, implemented in the store layer).
5. **Stores own SQL.** Nothing outside `internal/postgres` should know Postgres exists, including pgx error types.
6. **Errors are values.** Return them, wrap them with context (`fmt.Errorf("...: %w", err)`), and translate them to HTTP codes in one place.
7. **Pass `context.Context` first** to anything that does I/O.
8. **Explicit wiring.** No DI container. `main.go` constructs everything in order.
9. **Boring beats clever.** Prefer a little repetition to a premature abstraction. Go rewards flat, readable code.
10. **Money is integer cents.** `bigint` in Postgres, `int64` in Go. Never floats.

---

## Phase 0: Tooling and prerequisites

**Goal:** a machine that can build, run, migrate, and test.

### Install

| Tool | Purpose | Notes |
|---|---|---|
| Go (1.22+) | Language and toolchain | 1.22 added method/path-param routing to `ServeMux` |
| Docker + Docker Compose | Local Postgres | Avoids installing Postgres natively |
| `goose` | SQL migrations | `go install github.com/pressly/goose/v3/cmd/goose@latest` |
| `golangci-lint` | Linting | Aggregates many linters |
| `make` | Task shortcuts | Optional but very handy |
| `curl` / `httpie` / a REST client | Manual testing | |
| `air` (optional) | Live reload | `go install github.com/air-verse/air@latest` |

### Editor

- VS Code with the official Go extension, or GoLand. Both give you `gopls`, auto-imports, and test running.
- Turn on **format on save**. Go has one canonical format (`gofmt`/`goimports`); never argue about style.

### Learn these commands first

```bash
go mod init github.com/<you>/budget   # create module
go mod tidy                           # sync dependencies with imports
go build ./...                        # compile everything
go run ./cmd/api                      # run the server
go test ./...                         # run all tests
go test -race ./...                   # run with the race detector (use it often)
go vet ./...                          # static checks
gofmt -l .                            # list unformatted files
```

### Definition of done

- [ ] `go version` shows 1.22+
- [ ] `docker compose version` works
- [ ] `goose -version` works
- [ ] You can create a folder, `go mod init`, and `go run` a hello world

---

## Phase 1: Project skeleton

**Goal:** a server that starts, answers `/healthz`, logs structured output, and shuts down cleanly.

### 1.1 Create the layout

```
budget/
  cmd/api/main.go
  internal/
    config/config.go
    domain/
    service/
    postgres/
    httpapi/
  migrations/
  docker-compose.yml
  Makefile
  .env.example
  .gitignore
  go.mod
```

Notes:
- `cmd/<name>/main.go` is the convention for binaries. If you ever add a CLI or worker, it becomes `cmd/worker/`.
- `internal/` blocks imports from outside your module. Use it for everything.
- Empty folders won't exist in git; create them as you add files.

### 1.2 Config

Read from environment variables. Keep it in one struct, loaded once in `main`.

```go
// internal/config/config.go
package config

import (
	"fmt"
	"os"
)

type Config struct {
	Addr        string
	DatabaseURL string
	Env         string // "dev", "prod"
}

func Load() (Config, error) {
	c := Config{
		Addr:        getenv("ADDR", ":8080"),
		DatabaseURL: os.Getenv("DATABASE_URL"),
		Env:         getenv("APP_ENV", "dev"),
	}
	if c.DatabaseURL == "" {
		return Config{}, fmt.Errorf("DATABASE_URL is required")
	}
	return c, nil
}

func getenv(key, fallback string) string {
	if v := os.Getenv(key); v != "" {
		return v
	}
	return fallback
}
```

Fail fast on missing config. Don't read env vars scattered through the code.

### 1.3 Logging with `log/slog`

```go
logger := slog.New(slog.NewJSONHandler(os.Stdout, nil)) // use NewTextHandler for dev
slog.SetDefault(logger)
logger.Info("starting", "addr", cfg.Addr)
```

Structured key/value logs from day one. Pass `*slog.Logger` into constructors that need it rather than relying on the global.

### 1.4 `main.go` with graceful shutdown

The pattern: build everything, start the server in a goroutine, wait for a signal, then give in-flight requests time to finish.

```go
package main

import (
	"context"
	"errors"
	"log/slog"
	"net/http"
	"os"
	"os/signal"
	"syscall"
	"time"

	"github.com/<you>/budget/internal/config"
)

func main() {
	if err := run(); err != nil {
		slog.Error("fatal", "err", err)
		os.Exit(1)
	}
}

func run() error {
	cfg, err := config.Load()
	if err != nil {
		return err
	}

	logger := slog.New(slog.NewTextHandler(os.Stdout, nil))
	slog.SetDefault(logger)

	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()

	mux := http.NewServeMux()
	mux.HandleFunc("GET /healthz", func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write([]byte("ok"))
	})

	srv := &http.Server{
		Addr:              cfg.Addr,
		Handler:           mux,
		ReadHeaderTimeout: 5 * time.Second,
		ReadTimeout:       10 * time.Second,
		WriteTimeout:      30 * time.Second,
		IdleTimeout:       60 * time.Second,
	}

	errCh := make(chan error, 1)
	go func() {
		logger.Info("listening", "addr", cfg.Addr)
		if err := srv.ListenAndServe(); err != nil && !errors.Is(err, http.ErrServerClosed) {
			errCh <- err
		}
	}()

	select {
	case err := <-errCh:
		return err
	case <-ctx.Done():
		logger.Info("shutting down")
	}

	shutdownCtx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
	defer cancel()
	return srv.Shutdown(shutdownCtx)
}
```

Why `run() error` instead of putting everything in `main`: it lets you `return` errors and use `defer` properly (`os.Exit` skips deferred calls).

**Never run `http.ListenAndServe` with the default server.** It has no timeouts, which makes it trivially vulnerable to slow-client resource exhaustion.

### 1.5 Makefile

```make
.PHONY: run test lint db-up db-down migrate-up migrate-down

run:
	go run ./cmd/api

test:
	go test -race ./...

lint:
	golangci-lint run

db-up:
	docker compose up -d db

db-down:
	docker compose down

migrate-up:
	goose -dir migrations postgres "$$DATABASE_URL" up

migrate-down:
	goose -dir migrations postgres "$$DATABASE_URL" down
```

### Definition of done

- [ ] `make run` starts the server
- [ ] `curl localhost:8080/healthz` returns `ok`
- [ ] Ctrl+C logs "shutting down" and exits cleanly
- [ ] Missing `DATABASE_URL` produces a clear error

---

## Phase 2: Postgres and migrations

**Goal:** a running database, a connection pool, a first migration, and a health check that proves the DB is reachable.

### 2.1 Local Postgres with Docker Compose

```yaml
# docker-compose.yml
services:
  db:
    image: postgres:16
    environment:
      POSTGRES_USER: budget
      POSTGRES_PASSWORD: budget
      POSTGRES_DB: budget
    ports:
      - "5432:5432"
    volumes:
      - pgdata:/var/lib/postgresql/data
    healthcheck:
      test: ["CMD-SHELL", "pg_isready -U budget"]
      interval: 5s
      timeout: 3s
      retries: 10

volumes:
  pgdata:
```

```bash
# .env.example
DATABASE_URL=postgres://budget:budget@localhost:5432/budget?sslmode=disable
APP_ENV=dev
ADDR=:8080
```

Add `.env` to `.gitignore`. Load it with `export $(cat .env | xargs)` or a tool like `direnv`.

### 2.2 Migrations with goose

Migrations are plain SQL files, versioned and run in order. This is the replacement for `dotnet ef migrations add`.

```bash
goose -dir migrations create create_accounts sql
```

This produces something like `migrations/20260101120000_create_accounts.sql`. Edit it:

```sql
-- +goose Up
CREATE TABLE accounts (
    id          BIGINT GENERATED ALWAYS AS IDENTITY PRIMARY KEY,
    name        TEXT        NOT NULL CHECK (length(name) BETWEEN 1 AND 100),
    kind        TEXT        NOT NULL CHECK (kind IN ('checking','savings','credit','cash')),
    balance_cents BIGINT    NOT NULL DEFAULT 0,
    created_at  TIMESTAMPTZ NOT NULL DEFAULT now(),
    updated_at  TIMESTAMPTZ NOT NULL DEFAULT now()
);

-- +goose Down
DROP TABLE accounts;
```

**Migration rules to live by:**

- **Never edit a migration that has been applied** anywhere shared. Add a new one.
- One logical change per migration.
- Always write the `Down`, even if you rarely use it. It forces you to think about reversibility.
- Use `TIMESTAMPTZ`, not `TIMESTAMP`. Always store UTC-aware times.
- Put constraints in the database (`NOT NULL`, `CHECK`, `UNIQUE`, `FOREIGN KEY`). The DB is your last line of defense; EF often hides this and Go makes it your job.
- IDs: `BIGINT GENERATED ALWAYS AS IDENTITY` is simple and sequential. `UUID` is better if IDs will be exposed publicly or created client-side. Pick one and be consistent.

Run it: `make migrate-up`. Check it: `docker compose exec db psql -U budget -c '\dt'`.

### 2.3 Connection pool with pgx

```bash
go get github.com/jackc/pgx/v5
```

```go
// in main.go, after loading config
pool, err := pgxpool.New(ctx, cfg.DatabaseURL)
if err != nil {
	return fmt.Errorf("create pool: %w", err)
}
defer pool.Close()

pingCtx, cancel := context.WithTimeout(ctx, 5*time.Second)
defer cancel()
if err := pool.Ping(pingCtx); err != nil {
	return fmt.Errorf("ping db: %w", err)
}
```

Key concepts:
- `pgxpool.Pool` is **safe for concurrent use** and is meant to be created once and shared. This is like a `DbContext` factory plus connection pooling, but not scoped per request.
- There is no per-request "context object" with change tracking. You call the pool directly.
- Tune later with `pgxpool.ParseConfig` (`MaxConns`, `MaxConnLifetime`, etc.).

### 2.4 Readiness endpoint

Split health into two:

- `/healthz`: process is alive (no dependencies).
- `/readyz`: process can serve traffic (pings the DB).

### Definition of done

- [ ] `make db-up && make migrate-up` creates the `accounts` table
- [ ] App starts, connects, and pings the DB
- [ ] `/readyz` returns 503 when the DB is stopped and 200 when it's up
- [ ] You can roll back and re-apply the migration

---

## Phase 3: First vertical slice

**Goal:** `POST /accounts` and `GET /accounts/{id}` working end to end. This slice establishes the pattern every later feature copies. Spend extra time here.

Build **bottom-up** (domain, store, service, handler, wiring) so each layer compiles and can be tested before the next exists.

### 3.1 Domain

Plain structs and errors. No tags for JSON or DB here if you can avoid it (keeps it clean); add DTOs in the HTTP layer if the wire shape differs.

```go
// internal/domain/account.go
package domain

import "time"

type AccountKind string

const (
	AccountChecking AccountKind = "checking"
	AccountSavings  AccountKind = "savings"
	AccountCredit   AccountKind = "credit"
	AccountCash     AccountKind = "cash"
)

func (k AccountKind) Valid() bool {
	switch k {
	case AccountChecking, AccountSavings, AccountCredit, AccountCash:
		return true
	}
	return false
}

type Account struct {
	ID           int64
	Name         string
	Kind         AccountKind
	BalanceCents int64
	CreatedAt    time.Time
	UpdatedAt    time.Time
}
```

```go
// internal/domain/errors.go
package domain

import "errors"

var (
	ErrNotFound = errors.New("not found")
	ErrConflict = errors.New("conflict")
	ErrInvalid  = errors.New("invalid input")
)
```

For validation errors that need detail ("name is too long"), wrap the sentinel:

```go
return fmt.Errorf("%w: name must be 1-100 characters", domain.ErrInvalid)
```

Callers check `errors.Is(err, domain.ErrInvalid)`, and the message still carries the detail.

### 3.2 Store (Postgres)

```go
// internal/postgres/account.go
package postgres

import (
	"context"
	"errors"
	"fmt"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/<you>/budget/internal/domain"
)

type AccountStore struct {
	pool *pgxpool.Pool
}

func NewAccountStore(pool *pgxpool.Pool) *AccountStore {
	return &AccountStore{pool: pool}
}

const accountColumns = `id, name, kind, balance_cents, created_at, updated_at`

func scanAccount(row pgx.Row) (domain.Account, error) {
	var a domain.Account
	err := row.Scan(&a.ID, &a.Name, &a.Kind, &a.BalanceCents, &a.CreatedAt, &a.UpdatedAt)
	return a, err
}

func (s *AccountStore) Create(ctx context.Context, name string, kind domain.AccountKind) (domain.Account, error) {
	row := s.pool.QueryRow(ctx,
		`INSERT INTO accounts (name, kind) VALUES ($1, $2) RETURNING `+accountColumns,
		name, kind,
	)
	a, err := scanAccount(row)
	if err != nil {
		return domain.Account{}, fmt.Errorf("insert account: %w", err)
	}
	return a, nil
}

func (s *AccountStore) Get(ctx context.Context, id int64) (domain.Account, error) {
	row := s.pool.QueryRow(ctx,
		`SELECT `+accountColumns+` FROM accounts WHERE id = $1`, id,
	)
	a, err := scanAccount(row)
	if errors.Is(err, pgx.ErrNoRows) {
		return domain.Account{}, domain.ErrNotFound
	}
	if err != nil {
		return domain.Account{}, fmt.Errorf("get account %d: %w", id, err)
	}
	return a, nil
}
```

Things to internalize:
- **`$1, $2` placeholders** are parameterized queries. Never concatenate user input into SQL. Concatenating the *column list constant* is fine since it's not user input.
- **`RETURNING`** gives you the inserted row (including DB-generated `id`, `created_at`) in one round trip.
- **Translate driver errors into domain errors** here (`pgx.ErrNoRows` becomes `domain.ErrNotFound`). The service and handler should never import pgx.
- **Wrap other errors with `%w`** and context. You'll thank yourself when debugging.
- `Scan` is positional: the order of columns in the SELECT must match the order of the pointers. A shared `accountColumns` constant plus a shared `scanAccount` helper keeps these in sync.

### 3.3 Service

```go
// internal/service/account.go
package service

import (
	"context"
	"fmt"
	"strings"

	"github.com/<you>/budget/internal/domain"
)

// Declared here, satisfied by *postgres.AccountStore.
type AccountStore interface {
	Create(ctx context.Context, name string, kind domain.AccountKind) (domain.Account, error)
	Get(ctx context.Context, id int64) (domain.Account, error)
}

type AccountService struct {
	store AccountStore
}

func NewAccountService(store AccountStore) *AccountService {
	return &AccountService{store: store}
}

func (s *AccountService) Create(ctx context.Context, name string, kind domain.AccountKind) (domain.Account, error) {
	name = strings.TrimSpace(name)
	if l := len(name); l < 1 || l > 100 {
		return domain.Account{}, fmt.Errorf("%w: name must be 1-100 characters", domain.ErrInvalid)
	}
	if !kind.Valid() {
		return domain.Account{}, fmt.Errorf("%w: unknown account kind %q", domain.ErrInvalid, kind)
	}
	return s.store.Create(ctx, name, kind)
}

func (s *AccountService) Get(ctx context.Context, id int64) (domain.Account, error) {
	return s.store.Get(ctx, id)
}
```

Even when the service is a near pass-through (like `Get`), keep it. It's the seam where rules land later (authorization, caching, enrichment).

### 3.4 Handler

First, the request/response shapes (DTOs). Keep them separate from domain types so you control the wire format and can't accidentally leak fields.

```go
// internal/httpapi/account.go
package httpapi

type createAccountRequest struct {
	Name string `json:"name"`
	Kind string `json:"kind"`
}

type accountResponse struct {
	ID           int64     `json:"id"`
	Name         string    `json:"name"`
	Kind         string    `json:"kind"`
	BalanceCents int64     `json:"balanceCents"`
	CreatedAt    time.Time `json:"createdAt"`
}

func toAccountResponse(a domain.Account) accountResponse { /* map fields */ }
```

Handlers hang off a struct that holds their dependencies:

```go
type AccountHandler struct {
	svc *service.AccountService
}

func (h *AccountHandler) Create(w http.ResponseWriter, r *http.Request) {
	var req createAccountRequest
	if err := decodeJSON(r, &req); err != nil {
		writeError(w, r, err)
		return
	}
	a, err := h.svc.Create(r.Context(), req.Name, domain.AccountKind(req.Kind))
	if err != nil {
		writeError(w, r, err)
		return
	}
	writeJSON(w, http.StatusCreated, toAccountResponse(a))
}

func (h *AccountHandler) Get(w http.ResponseWriter, r *http.Request) {
	id, err := strconv.ParseInt(r.PathValue("id"), 10, 64)
	if err != nil {
		writeError(w, r, fmt.Errorf("%w: id must be an integer", domain.ErrInvalid))
		return
	}
	a, err := h.svc.Get(r.Context(), id)
	if err != nil {
		writeError(w, r, err)
		return
	}
	writeJSON(w, http.StatusOK, toAccountResponse(a))
}
```

### 3.5 Routes and wiring

```go
// internal/httpapi/routes.go
func NewRouter(accounts *AccountHandler) http.Handler {
	mux := http.NewServeMux()
	mux.HandleFunc("GET /healthz", healthz)
	mux.HandleFunc("POST /accounts", accounts.Create)
	mux.HandleFunc("GET /accounts/{id}", accounts.Get)
	return mux
}
```

```go
// cmd/api/main.go (the wiring section)
accountStore := postgres.NewAccountStore(pool)
accountSvc   := service.NewAccountService(accountStore)
accountH     := httpapi.NewAccountHandler(accountSvc)
router       := httpapi.NewRouter(accountH)
```

That's your entire "DI container". Read top to bottom; each line depends only on lines above it.

### 3.6 Try it

```bash
curl -i -X POST localhost:8080/accounts \
  -H 'Content-Type: application/json' \
  -d '{"name":"Everyday","kind":"checking"}'

curl -i localhost:8080/accounts/1
curl -i localhost:8080/accounts/999        # expect 404 once error mapping exists
```

### Definition of done

- [ ] Create and get both work via curl
- [ ] Unknown id returns 404; bad JSON or invalid kind returns 400
- [ ] No file in `service/` or `httpapi/` imports `pgx`
- [ ] You can explain why each import arrow points the way it does

---

## Phase 4: HTTP plumbing

**Goal:** the shared helpers and middleware that every endpoint will rely on. Do this right after the first slice, while you still have only two endpoints to refactor.

### 4.1 JSON helpers

```go
// internal/httpapi/json.go
func writeJSON(w http.ResponseWriter, status int, v any) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	if err := json.NewEncoder(w).Encode(v); err != nil {
		slog.Error("encode response", "err", err)
	}
}

func decodeJSON(r *http.Request, dst any) error {
	r.Body = http.MaxBytesReader(nil, r.Body, 1<<20) // 1 MiB cap
	dec := json.NewDecoder(r.Body)
	dec.DisallowUnknownFields() // typos in field names become errors
	if err := dec.Decode(dst); err != nil {
		return fmt.Errorf("%w: malformed JSON body: %v", domain.ErrInvalid, err)
	}
	if dec.More() {
		return fmt.Errorf("%w: body must contain a single JSON object", domain.ErrInvalid)
	}
	return nil
}
```

Notes:
- `http.MaxBytesReader` protects against giant bodies.
- Go's JSON decoder silently ignores unknown fields by default; `DisallowUnknownFields` is a strictness switch worth enabling.
- Remember the zero-value trap: a missing `"name"` and `"name": ""` both decode to `""`. If you need to distinguish "absent" from "zero" (common in PATCH), use pointer fields (`*string`).

### 4.2 Central error mapping

One function turns errors into HTTP responses. **This is the Go equivalent of an exception filter.**

```go
type errorBody struct {
	Error string `json:"error"`
	Code  string `json:"code"`
}

func writeError(w http.ResponseWriter, r *http.Request, err error) {
	switch {
	case errors.Is(err, domain.ErrNotFound):
		writeJSON(w, http.StatusNotFound, errorBody{Error: err.Error(), Code: "not_found"})
	case errors.Is(err, domain.ErrInvalid):
		writeJSON(w, http.StatusBadRequest, errorBody{Error: err.Error(), Code: "invalid"})
	case errors.Is(err, domain.ErrConflict):
		writeJSON(w, http.StatusConflict, errorBody{Error: err.Error(), Code: "conflict"})
	default:
		slog.Error("unhandled error", "err", err, "path", r.URL.Path)
		writeJSON(w, http.StatusInternalServerError, errorBody{Error: "internal error", Code: "internal"})
	}
}
```

Critical: **never send raw internal errors to clients** (they can leak SQL, table names, etc.). Only the domain-sentinel cases expose their message; everything else becomes a generic 500 and gets logged.

### 4.3 Middleware

A middleware is `func(http.Handler) http.Handler`. Build these, in this order of importance:

1. **Recover**: converts panics into 500s instead of crashing the connection.
2. **Request ID**: generate or read `X-Request-ID`, put it in the context, add it to logs and the response.
3. **Request logging**: method, path, status, duration, request ID.
4. **(Later)** CORS, auth, rate limiting.

```go
type Middleware func(http.Handler) http.Handler

func Chain(h http.Handler, mws ...Middleware) http.Handler {
	for i := len(mws) - 1; i >= 0; i-- {
		h = mws[i](h)
	}
	return h // first middleware in the list is outermost
}

// Capturing the status code requires wrapping the ResponseWriter:
type statusRecorder struct {
	http.ResponseWriter
	status int
}

func (r *statusRecorder) WriteHeader(code int) {
	r.status = code
	r.ResponseWriter.WriteHeader(code)
}

func Logging(logger *slog.Logger) Middleware {
	return func(next http.Handler) http.Handler {
		return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			start := time.Now()
			rec := &statusRecorder{ResponseWriter: w, status: http.StatusOK}
			next.ServeHTTP(rec, r)
			logger.Info("request",
				"method", r.Method,
				"path", r.URL.Path,
				"status", rec.status,
				"duration_ms", time.Since(start).Milliseconds(),
			)
		})
	}
}

func Recover(logger *slog.Logger) Middleware {
	return func(next http.Handler) http.Handler {
		return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			defer func() {
				if v := recover(); v != nil {
					logger.Error("panic", "value", v, "stack", string(debug.Stack()))
					writeJSON(w, http.StatusInternalServerError, errorBody{Error: "internal error", Code: "internal"})
				}
			}()
			next.ServeHTTP(w, r)
		})
	}
}
```

Wire it: `Handler: httpapi.Chain(router, Recover(logger), RequestID(), Logging(logger))`.

### 4.4 Request-scoped values in context

Use `context.WithValue` only for **request-scoped data that crosses API boundaries** (request ID, authenticated user ID). Always use an unexported custom key type to avoid collisions, and expose typed getter/setter functions:

```go
type ctxKey int
const requestIDKey ctxKey = iota

func WithRequestID(ctx context.Context, id string) context.Context {
	return context.WithValue(ctx, requestIDKey, id)
}
func RequestID(ctx context.Context) string {
	id, _ := ctx.Value(requestIDKey).(string)
	return id
}
```

Do **not** use context to smuggle in dependencies (like the DB pool). Dependencies go in struct fields.

### Definition of done

- [ ] All handlers use `writeJSON`/`writeError`; no handler formats errors itself
- [ ] A panic in a handler returns 500 and the server keeps running
- [ ] Every request produces one log line with status and duration
- [ ] Bodies over 1 MiB are rejected

---

## Phase 5: Testing

**Goal:** a test strategy with three levels, each cheap to write. Go's testing is built in (`testing` package, `go test`); no framework needed.

### 5.1 The three levels

| Level | What it tests | Dependencies | Speed |
|---|---|---|---|
| **Service unit tests** | Business rules | Fake store (hand-written) | Milliseconds |
| **Handler tests** | Routing, decoding, status codes, error mapping | Fake service/store + `httptest` | Milliseconds |
| **Store integration tests** | Real SQL, constraints, scanning | Real Postgres | Slower |

### 5.2 Conventions

- Test files end in `_test.go`, live beside the code, and test functions are `func TestXxx(t *testing.T)`.
- **Table-driven tests** are the idiom:

```go
func TestAccountService_Create_Validation(t *testing.T) {
	tests := []struct {
		name    string
		input   string
		kind    domain.AccountKind
		wantErr error
	}{
		{"empty name", "", domain.AccountChecking, domain.ErrInvalid},
		{"whitespace name", "   ", domain.AccountChecking, domain.ErrInvalid},
		{"bad kind", "Main", "bogus", domain.ErrInvalid},
		{"ok", "Main", domain.AccountChecking, nil},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			svc := service.NewAccountService(&fakeAccountStore{})
			_, err := svc.Create(context.Background(), tc.input, tc.kind)
			if !errors.Is(err, tc.wantErr) {
				t.Fatalf("got err %v, want %v", err, tc.wantErr)
			}
		})
	}
}
```

- Use `errors.Is` for error comparison, not string matching.
- Prefer **hand-written fakes** over mocking frameworks. A fake is a small struct implementing the interface:

```go
type fakeAccountStore struct {
	accounts map[int64]domain.Account
	nextID   int64
}
func (f *fakeAccountStore) Create(ctx context.Context, name string, kind domain.AccountKind) (domain.Account, error) { /* ... */ }
func (f *fakeAccountStore) Get(ctx context.Context, id int64) (domain.Account, error) { /* ... */ }
```

- Use `t.Helper()` in test helper functions, `t.Cleanup()` for teardown, and `t.Parallel()` where safe.
- Standard library is usually enough. If you want nicer assertions later, `github.com/stretchr/testify` is common, but it's optional.

### 5.3 Handler tests with `httptest`

```go
func TestGetAccount_NotFound(t *testing.T) {
	h := newTestRouter(&fakeAccountStore{})        // build router with fakes
	req := httptest.NewRequest("GET", "/accounts/42", nil)
	rec := httptest.NewRecorder()

	h.ServeHTTP(rec, req)

	if rec.Code != http.StatusNotFound {
		t.Fatalf("status = %d, want 404", rec.Code)
	}
}
```

No real server, no network. You call `ServeHTTP` directly. This is dramatically faster than `WebApplicationFactory`.

### 5.4 Store integration tests against real Postgres

Mocking SQL is a trap; test the real thing. Two reasonable approaches:

**Option A: a dedicated test database via Docker Compose**
- Add a `budget_test` database. Run migrations against it before tests.
- Read `TEST_DATABASE_URL`; `t.Skip()` if it's unset so plain `go test ./...` still works.

**Option B: `testcontainers-go`**
- Spins up a throwaway Postgres container from inside the test. More setup code, zero manual steps.

Isolation strategies (pick one):
1. **Truncate tables** at the start of each test (`TRUNCATE accounts RESTART IDENTITY CASCADE`). Simple.
2. **Transaction per test, rolled back at the end.** Fastest, but requires your stores to accept a transaction (see Phase 6).
3. **Schema or database per test package.** Heavier; only if you need parallelism across packages.

Use a build tag or the env-var skip so integration tests are opt-in locally and always on in CI:

```go
func testPool(t *testing.T) *pgxpool.Pool {
	t.Helper()
	url := os.Getenv("TEST_DATABASE_URL")
	if url == "" {
		t.Skip("TEST_DATABASE_URL not set")
	}
	pool, err := pgxpool.New(context.Background(), url)
	if err != nil { t.Fatal(err) }
	t.Cleanup(pool.Close)
	return pool
}
```

### 5.5 What to assert in store tests

- Happy-path round trip (insert then get returns same data).
- Not found maps to `domain.ErrNotFound`.
- Constraint violations map to the right domain errors (unique, FK, check).
- Anything with tricky SQL (aggregates, date ranges, joins).

### Definition of done

- [ ] `go test -race ./...` passes with no database running (integration tests skip)
- [ ] With `TEST_DATABASE_URL` set, store tests run against real Postgres
- [ ] Service rules and handler status codes are covered by table-driven tests
- [ ] Tests run in CI (see Phase 7)

---

## Phase 6: Transactions and multi-table writes

**Goal:** make multi-step writes atomic. In a budget app this is the heart of correctness: recording a transaction should insert the transaction row **and** update the account balance, or do neither.

EF's `SaveChanges` gave you an implicit transaction around everything. In Go, **nothing is transactional unless you say so.**

### 6.1 Raw pgx transaction mechanics

```go
err := pgx.BeginTxFunc(ctx, pool, pgx.TxOptions{}, func(tx pgx.Tx) error {
	if _, err := tx.Exec(ctx, `INSERT INTO transactions (...) VALUES (...)`, ...); err != nil {
		return err // returning an error rolls back
	}
	if _, err := tx.Exec(ctx, `UPDATE accounts SET balance_cents = balance_cents + $1 WHERE id = $2`, amt, acctID); err != nil {
		return err
	}
	return nil // returning nil commits
})
```

`BeginTxFunc` handles commit, rollback, and rollback-on-panic. Prefer it over manual `Begin`/`Commit`/`defer Rollback`.

### 6.2 Where does the transaction boundary live?

The *service* knows what must be atomic. The *store* knows how to do a transaction. Three patterns, in increasing order of flexibility. **Start with A.**

**Pattern A: Store method does the whole unit of work (start here)**

```go
// service interface
type TransactionStore interface {
	RecordTransaction(ctx context.Context, t domain.NewTransaction) (domain.Transaction, error)
}
```

The postgres implementation opens the tx and performs all statements. The service validates, then makes one call. This is the simplest and covers most cases. Downside: the store method embodies a business operation.

**Pattern B: A `Querier` interface so queries run on a pool or a tx**

```go
// internal/postgres/db.go
type DBTX interface {
	Exec(ctx context.Context, sql string, args ...any) (pgconn.CommandTag, error)
	Query(ctx context.Context, sql string, args ...any) (pgx.Rows, error)
	QueryRow(ctx context.Context, sql string, args ...any) pgx.Row
}
```

Both `*pgxpool.Pool` and `pgx.Tx` satisfy it. Make your store hold a `DBTX` and give it a method to rebind:

```go
type AccountStore struct{ db DBTX }
func (s *AccountStore) withTx(tx pgx.Tx) *AccountStore { return &AccountStore{db: tx} }
```

Then a coordinating "unit of work" type opens one tx and hands tx-bound stores to a callback.

**Pattern C: Transactor with the tx carried in context**

A `WithTx(ctx, func(ctx context.Context) error) error` function stashes the `pgx.Tx` in the context, and each store checks the context for a tx before falling back to the pool. This lets the *service* declare atomicity without knowing about pgx:

```go
err := s.tx.WithTx(ctx, func(ctx context.Context) error {
	if err := s.txns.Insert(ctx, t); err != nil { return err }
	return s.accounts.AdjustBalance(ctx, t.AccountID, t.AmountCents)
})
```

It's the closest to .NET's ambient `TransactionScope`. Powerful, slightly "magic". Adopt it only when Pattern A starts to feel cramped.

### 6.3 Concurrency and correctness

Budget data is a classic lost-update minefield. Rules:

- **Do arithmetic in SQL**, not in Go: `SET balance_cents = balance_cents + $1`. Read-modify-write in application code races.
- If you must read then decide, use **`SELECT ... FOR UPDATE`** inside the transaction to lock the row.
- Default isolation (`READ COMMITTED`) is fine for most things. Reach for `REPEATABLE READ` or `SERIALIZABLE` deliberately, and be ready to **retry on serialization failures** (SQLSTATE `40001`).
- Add DB constraints as a backstop (e.g., a `CHECK (amount_cents <> 0)`).
- Consider whether balances should be **stored** (denormalized, fast, must be kept consistent) or **derived** (`SUM` over transactions, always correct, slower). Many apps store transactions as the source of truth and compute balances, optionally caching. Decide consciously.

### 6.4 Testing transactions

- Test the **rollback path**: force the second statement to fail and assert the first didn't persist.
- Test concurrent writes with `sync.WaitGroup` and `-race` to catch lost updates.

### Definition of done

- [ ] A multi-table write is atomic (proven by a failure-injection test)
- [ ] Balance updates are done in SQL, not read-modify-write in Go
- [ ] You can explain which transaction pattern you chose and why

---

## Phase 7: Hardening

Work through these roughly in order once the core features exist. Each is independent.

### 7.1 Input validation

- Keep it simple: validation functions in the service (business rules) and basic shape checks in the handler (types, required fields).
- Return all problems at once for form-like payloads by collecting them into a structured error (a `ValidationError` type with a field map that wraps `ErrInvalid`).
- Match DB constraints so a violation is a 400 from validation, not a 500 from Postgres.

### 7.2 Authentication and authorization

Decide the approach before building user-owned data:

- **Add `user_id` to every user-owned table from the start.** Retrofitting is painful.
- Common choices: session cookies, or JWTs from an identity provider. For a personal/learning app, a simple sessions table or a managed provider keeps you out of the weeds.
- Implement as **middleware** that validates the credential and puts the user ID into context; services read it via a typed getter.
- **Authorization lives in the service/store**: every query on user data includes `AND user_id = $n`. A missing filter is an IDOR vulnerability.
- Hash passwords with `argon2id` or `bcrypt` (`golang.org/x/crypto`). Never roll your own.

### 7.3 Pagination and filtering

- Prefer **keyset (cursor) pagination** (`WHERE (date, id) < ($1, $2) ORDER BY date DESC, id DESC LIMIT $3`) over `OFFSET` for transaction lists; it stays fast and stable as data grows.
- Always cap `limit` server-side.
- Add indexes for the columns you filter/sort on (`(account_id, date DESC)`), and verify with `EXPLAIN ANALYZE`.

### 7.4 API conventions

- Consistent JSON naming (camelCase or snake_case; pick one).
- Consistent error envelope (already done in Phase 4).
- Version the API (`/v1/...`) before anyone depends on it.
- Use `Idempotency-Key` for create endpoints that might be retried (payments-like operations).
- CORS middleware if a browser frontend on another origin calls you.

### 7.5 Observability

- Request ID on every log line and in error responses.
- Log at the edges (handler/middleware); return errors upward rather than logging at every layer (which produces duplicate noise).
- Optional: Prometheus metrics (`promhttp`), OpenTelemetry tracing. Add when you have something to measure.

### 7.6 Configuration and secrets

- Env vars only; never commit secrets.
- Separate dev/prod configs by environment, not by code branches.

### 7.7 CI

A minimal GitHub Actions workflow:
1. Checkout, set up Go.
2. Start a Postgres service container.
3. Run migrations on the test DB.
4. `go vet ./...`, `golangci-lint run`, `go test -race ./...` (with `TEST_DATABASE_URL` set).

### 7.8 Containerize and deploy

- Multi-stage Dockerfile: build with `golang:1.22`, run on `gcr.io/distroless/static` or `alpine` with `CGO_ENABLED=0`. You get a ~15 MB image with a static binary.
- Run migrations as a separate step (a job or init container) before starting new app versions, not inside app startup, once you have more than one instance.
- Backups: enable automated Postgres backups on whatever host you use, and **test a restore**.

### 7.9 Consider `sqlc`

After you've hand-written a dozen queries and feel the repetition, evaluate [`sqlc`](https://sqlc.dev). You write `.sql` files with annotated queries; it generates type-safe Go. The store layer shrinks to thin wrappers. Because you already know what it's automating, you'll use it well.

### Definition of done

- [ ] Every user-data query is scoped by user
- [ ] List endpoints are paginated with capped limits
- [ ] CI is green on every push
- [ ] The app builds into a container and runs from it

---

## Feature Playbook: the repeatable recipe

**Use this every time you decide on a new piece of functionality.** Work through it top to bottom. Each step is small, compiles on its own, and can be committed separately.

### Step 0: Define the behavior (10 minutes, on paper)

Write down, before any code:

- **Endpoints:** method, path, request body, response body, status codes.
- **Data:** which tables/columns change or get created? Any new constraints or indexes?
- **Rules:** business invariants and what error each violation produces (`ErrInvalid`, `ErrConflict`, `ErrNotFound`).
- **Atomicity:** does this write to more than one table? If yes, it needs a transaction (Phase 6).
- **Ownership:** whose data is this? (user scoping)

### Step 1: Migration

- `goose -dir migrations create <what_you_are_adding> sql`
- Write `Up` and `Down`. Include constraints, foreign keys, and indexes for known access patterns.
- Apply it, inspect with `psql`, roll it back and forward once.

### Step 2: Domain

- Add or extend structs and any enum-like types with a `Valid()` method.
- Add new sentinel errors only if an existing one doesn't fit.

### Step 3: Store

- Add the methods to the Postgres store (or a new store file for a new aggregate).
- Reuse the column-list constant and scan helper pattern.
- Map `pgx.ErrNoRows` to `ErrNotFound`, and constraint violations to `ErrConflict`/`ErrInvalid` (see [reference](#reference-sql-and-pgx-patterns)).
- **Write the store integration test now**, while the SQL is fresh.

### Step 4: Service

- Declare (or extend) the store interface **in the service package** with only the methods this service uses.
- Implement validation and orchestration. Wrap errors with context.
- Add a fake implementing the interface, then table-driven unit tests for each rule.

### Step 5: Handler

- Add request/response DTOs and a mapping function.
- Write the handler: decode, validate shape, call service, `writeJSON` / `writeError`.
- Add the route with its method and path pattern.
- Handler test with `httptest` covering success, 400, 404, and any 409.

### Step 6: Wire

- Construct the new store, service, and handler in `main.go` in dependency order.
- Pass the handler into the router.

### Step 7: Verify manually

- Hit it with curl. Check the happy path and at least two failure cases.
- Look at the log line. Is the status right? Is the request ID there?
- If it queries lists, run `EXPLAIN ANALYZE` on the query with realistic data volume.

### Step 8: Finish

- `go vet ./... && golangci-lint run && go test -race ./...`
- Commit: migration + code + tests together.

### Quick decision table: "where does this go?"

| Question | Answer |
|---|---|
| Parsing JSON, reading path/query params | Handler |
| Mapping domain errors to status codes | `writeError` (one place) |
| "Amount must be non-zero", "can't transfer to same account" | Service |
| Orchestrating two stores | Service |
| Calling a third-party API (bank sync, FX rates) | A client in its own package, hidden behind an interface declared in the service (your old "gateway" layer) |
| SQL, scanning rows, translating pgx errors | Postgres store |
| Defining what a Transaction *is* | Domain |
| Which fields the client sees | Handler DTOs |
| Auth token parsing | Middleware |
| "Is this user allowed to touch this row?" | Service + store query (`AND user_id = $n`) |

### Third-party gateways (the old middle-layer second half)

Your 3-layer system had a gateway concept for external services. In Go:

1. Create a package like `internal/bankfeed` (or `internal/fx`) containing a client struct with an `http.Client` that has a **timeout**.
2. The service declares a small interface for what it needs (`type RateProvider interface { Rate(ctx, from, to string) (float64, error) }`).
3. The client implements it. Tests use a fake. Wire in `main`.
4. Always pass `ctx` into outbound requests (`http.NewRequestWithContext`), set timeouts, and consider retry-with-backoff for idempotent calls.

---

## Reference: SQL and pgx patterns

### Querying one row

```go
row := pool.QueryRow(ctx, `SELECT ... FROM t WHERE id = $1`, id)
err := row.Scan(&a, &b)
if errors.Is(err, pgx.ErrNoRows) { return domain.ErrNotFound }
```

### Querying many rows

```go
rows, err := pool.Query(ctx, `SELECT id, name FROM t WHERE user_id = $1 ORDER BY id`, uid)
if err != nil { return nil, err }
items, err := pgx.CollectRows(rows, pgx.RowToStructByName[Item])
// or loop: defer rows.Close(); for rows.Next() { rows.Scan(...) }; then check rows.Err()
```

`CollectRows` closes the rows for you. If you loop manually, **always** `defer rows.Close()` and check `rows.Err()` after the loop.

### Exec (no rows returned)

```go
tag, err := pool.Exec(ctx, `DELETE FROM t WHERE id = $1 AND user_id = $2`, id, uid)
if tag.RowsAffected() == 0 { return domain.ErrNotFound }
```

### Mapping constraint violations

```go
import "github.com/jackc/pgx/v5/pgconn"

var pgErr *pgconn.PgError
if errors.As(err, &pgErr) {
	switch pgErr.Code {
	case "23505": // unique_violation
		return fmt.Errorf("%w: already exists", domain.ErrConflict)
	case "23503": // foreign_key_violation
		return fmt.Errorf("%w: referenced record does not exist", domain.ErrInvalid)
	case "23514": // check_violation
		return fmt.Errorf("%w: %s", domain.ErrInvalid, pgErr.ConstraintName)
	case "40001": // serialization_failure, retry the transaction
	}
}
```

Put this in one helper in the `postgres` package (`translateErr(err) error`) and call it from every store method.

### NULLs

- Nullable column to Go: use pointer types (`*string`, `*time.Time`) in your scan targets, or `pgtype.Text` etc.
- Prefer `NOT NULL` with defaults where the domain allows it; it removes a whole class of Go-side handling.

### Updates

- Use `RETURNING` to get the updated row back.
- Bump `updated_at = now()` in the SQL (or with a trigger).
- For partial updates (PATCH), either build a small dynamic `SET` list carefully with numbered placeholders, or use `COALESCE($2, name)` with pointer arguments. Never concatenate user values.

### Dates and money

- Dates the user thinks of as calendar days (a transaction date): use Postgres `DATE` and Go `time.Time` (midnight UTC) or a small `civil.Date`-style type. Don't store them as `TIMESTAMPTZ` and then fight timezone shifts.
- Timestamps of events (`created_at`): `TIMESTAMPTZ`, UTC.
- Money: `BIGINT` cents. Store the currency code alongside if you ever support more than one.
- Percentages/rates/FX: `NUMERIC` in Postgres; be deliberate about conversion to Go (string or a decimal library) rather than `float64`.

---

## Reference: Error handling strategy

The flow of an error from database to client:

```
pgx error ──► store translates ──► domain sentinel (wrapped with context)
                                        │
                                        ▼
                             service adds rules/wraps
                                        │
                                        ▼
                          handler calls writeError(w, r, err)
                                        │
                      errors.Is(...) ──► HTTP status + safe JSON body
                      (unknown)      ──► log full error, return generic 500
```

Rules:

1. **Wrap with `%w`** whenever you add context, so `errors.Is`/`errors.As` still work.
2. **Compare with `errors.Is`**, never `==` or string matching.
3. **Log once**, at the boundary (handler/middleware). Lower layers return; they don't log and return.
4. **Don't panic** for expected failures. Panics are for programmer errors.
5. **Ignore errors deliberately**, with a comment, never silently (`_ = w.Write(...)` is acceptable; ignoring a DB error isn't).

---

## Reference: Common pitfalls

| Pitfall | Why it bites | Fix |
|---|---|---|
| Using `http.ListenAndServe` directly | No timeouts; vulnerable to slow clients | Build an `http.Server` with timeouts |
| Forgetting `defer rows.Close()` | Leaks connections; pool exhaustion | `defer` immediately after `Query`, or use `CollectRows` |
| Not checking `rows.Err()` | Silent partial results | Check after the loop |
| Float for money | Rounding errors | `int64` cents |
| Read-modify-write balances in Go | Lost updates under concurrency | Arithmetic in SQL, or `FOR UPDATE` |
| Ignoring `context` | Requests keep running after client disconnects | Pass `r.Context()` all the way down |
| Leaking pgx/driver errors to clients | Information disclosure | Central `writeError`; generic 500 |
| Importing across layers backwards | Import cycles | Re-check the dependency arrows; move shared types to `domain` |
| Interfaces declared next to implementations | Needless coupling, giant interfaces | Declare small interfaces at the consumer |
| Nil map writes / nil pointer derefs | Runtime panics | Initialize maps; check pointers from `Scan` |
| Loop variable capture in goroutines (pre-1.22) | Wrong values | Go 1.22+ fixes per-iteration scoping; still be careful with closures |
| Goroutines with no way to stop | Leaks | Always tie them to a `ctx` or a done channel |
| Shadowed `err` with `:=` in inner scope | Swallowed errors | Lint (`govet shadow`) and read carefully |
| Missing `user_id` filter | Users see each other's data | Scope every query; add tests for cross-user access |
| Editing applied migrations | Environments drift | Only add new migrations |
| Over-abstracting early | Hard to read, hard to change | Wait for the second or third repetition |

---

## Reference: .NET to Go glossary

| .NET concept | Go equivalent |
|---|---|
| Solution / Project | Module (`go.mod`) / Package (a folder) |
| NuGet | Go modules (`go get`) |
| `Startup`/`Program.cs` DI registration | Manual constructor wiring in `main` |
| Controller + attributes | Handler funcs + `mux.HandleFunc("GET /path/{id}", ...)` |
| Model binding / validation attributes | Explicit `json.Decoder` + validation functions |
| Middleware (`app.Use`) | `func(http.Handler) http.Handler` |
| Exception filters | `writeError` central mapping |
| `Task<T>` / `async/await` | Plain blocking calls; goroutines for concurrency |
| `CancellationToken` | `context.Context` |
| `IOptions<T>` | A `Config` struct loaded from env |
| `ILogger<T>` | `*slog.Logger` |
| EF `DbContext` | `*pgxpool.Pool` (no tracking, no unit of work) |
| EF migrations | `goose` SQL migrations |
| LINQ | SQL (or `sqlc`-generated functions) |
| `DbContext.SaveChanges()` transaction | Explicit `pgx.BeginTxFunc` |
| `IRepository<T>` | Small concrete store structs, interface declared by the consumer |
| xUnit + Moq | `testing` + hand-written fakes |
| `WebApplicationFactory` | `httptest.NewRecorder` / `httptest.NewServer` |
| `IHostedService` | A goroutine started in `main`, stopped via `ctx` |
| `appsettings.json` | Environment variables |
| Nullable reference types | Pointers (`*T`) and zero values |
| `Result<T>`/exceptions | `(T, error)` return pair |

---

## Suggested order, summarized

1. **Phase 0**: tooling
2. **Phase 1**: skeleton, config, logging, graceful shutdown, `/healthz`
3. **Phase 2**: Docker Postgres, goose, pgxpool, `/readyz`
4. **Phase 3**: one vertical slice (accounts): domain, store, service, handler, wiring
5. **Phase 4**: JSON helpers, error mapping, middleware
6. **Phase 5**: tests at three levels
7. **Phase 6**: transactions (when you add money-moving transactions)
8. **Phase 7**: auth, pagination, CI, container, deployment
9. **From then on**: the Feature Playbook, one feature at a time

Don't skip Phase 3 and Phase 4. Everything after is just that pattern repeated.
