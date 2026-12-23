# mmw

Platform library and developer tooling for the MMW modular monolith.

The `mmw` module provides two things: a **runtime platform** (`pkg/platform`) that modules depend on at runtime, and a **CLI** (`cmd/mmw`) used during development.

---

## Packages

### `pkg/platform` — runtime platform

Everything a module needs to participate in the monolith.

#### Module lifecycle

`mmw core` library defines the contract that every module must implement:

```go
type Module interface {
    Start(ctx context.Context) error
}
```

Each module defines and exposes his own module:

```go
type Infrastructure struct {
	DBPool     *pgxpool.Pool
	EventBus   pfevents.SystemEventBus
	Subscriber message.Subscriber
	AuthSvc    defauth.AuthPrivateService
	Logger     *slog.Logger
}

func New(infra Infrastructure) (*Module, error) {
	// Load the config
	cfg, err := config.Load(context.Background(), "")
	// Handle err

	// newApplicationService builds the infrastructure adapters (repository, outbox dispatcher,
	// unit of work) and wires them into the InvoiceApplicationService.
	invoiceService := newApplicationService(infra)

	// newEventRouter creates the Watermill message router and registers all inbound event
	// handlers for the billing module.
	router, err := newEventRouter(infra)
	// Handle err

	// newHTTPServer mounts the Connect RPC handler on an HTTP mux (automatically wrapped with
	// platform middlewares by the platform), inject an token validator, wraps with an error
	// logging interceptor handling domain errors,
	// then returns a pre-configured HTTPServer ready to be started.
	httpServer := newHTTPServer(cfg, infra, invoiceService)

	return &Module{
		// Outbox relay: polls billing.event every 2 s and forwards rows to the SystemEventBus.
		relay:   pfoutbox.NewEventsRelay(infra.DBPool, infra.EventBus, infra.Logger, relayTableName),
		server:  httpServer,
		router:  router,
		logger:  infra.Logger,
		service: invoiceService,
	}, nil
}

// Start implements the module contract with a blocking process.
func (m *Module) Start(ctx context.Context) error {
	m.logger.Info("starting the app")

	// Package errgroup provides synchronization, error propagation, and Context
	// cancellation for groups of goroutines working on subtasks of a common task.
	g, gCtx := errgroup.WithContext(ctx)

	// Start the HTTP server
	g.Go(func() error {
		return m.server.Start(gCtx)
	})

	// Start the Outbox relay
	if m.relay != nil {
		g.Go(func() error {
			m.relay.Start(gCtx)

			return nil
		})
	}

	// Start the Watermill message router triggering billing module handlers for inbound event handlers.
	g.Go(func() error {
		return m.router.Run(gCtx)
	})

	// Wait until the context is cancled or a goroutine returns an error or panics.
	err := g.Wait()

	return eris.Wrapf(err, "%s failure", ModuleName)
}
```

The `main.go` simplified:

```go
func main() {
	// signal.NotifyContext cancels ctx on SIGINT / SIGTERM, which propagates a
	// graceful-shutdown signal to every running module via platform.Run.
	ctx, cancel := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	var dbPool *pgxpool.Pool

	defer func() {
		if dbPool != nil {
			dbPool.Close()
		}
		cancel()
		os.Exit(exitCode)
	}()

	// initObservability loads the application config and creates the structured logger.
	// If config.ServerDebugEnabled is true, it also starts a pprof server on localhost:6060 in the background.
	// Both resources are derived from config, so they belong together.
	config, logger, err := initObservability(ctx)
	// Handle error

	dbPool, err = getDatabasePoolConnexion(ctx, logger, config.MainDatabase.URL())
	// Handle error

	// Creates the in-process Watermill GoChannel and wraps it in the
	// platform SystemEventBus interface.
	// rawBus is the concrete GoChannel used directly by modules that need a
	// message.Subscriber (e.g. the billing module's event router, the mailer
	// module). eventBus is the publishing interface passed to every module so they
	// can emit domain events without depending on the Watermill type.
	rawBus := getRawbus(logger)
	eventBus := pfevents.NewWatermillBus(rawBus)
	defer rawBus.Close()

	// initModules wires and returns all application modules in dependency order.
	modules, err := initModules(logger, dbPool, rawBus, eventBus)
	if err != nil {
		return
	}

	// platform.Run launches every module in its own goroutine via errgroup and
	// blocks until the context is cancelled or one module fails.
	logger.Info("Platform startup…")
	if err = platform.New(logger, modules).Run(ctx); err != nil {
		logError(logger, "platform error", err)
	}
}

// initModules wires and returns all application modules in dependency order.
//
// Ordering matters: auth must be initialised before billing because billing's
// Connect handler requires an AuthPrivateService to validate JWT tokens. Mailer
// subscribes to topics from both auth and billing, so it is initialised last.
func initModules(
	logger *slog.Logger,
	dbPool *pgxpool.Pool,
	rawBus *gochannel.GoChannel,
	eventBus pfevents.SystemEventBus,
) ([]pfcore.Module, error) {
	// 1. Auth — no inter-module dependencies.
	authModule, err := auth.New(auth.Infrastructure{
		DBPool:   dbPool,
		EventBus: eventBus,
		Logger:   logger.With("module", auth.ModuleName),
	})
	// Handle error

	// 2. Billing — depends on auth's private service to validate bearer tokens.
	billingModule, err := billing.New(billing.Infrastructure{
		DBPool:     dbPool,
		EventBus:   eventBus,
		Subscriber: rawBus,
		Logger:     logger.With("module", billing.ModuleName),
		AuthSvc:    authModule.PrivateService(),
	})
	// Handle error

	// 3. Mailer — subscribes to domain events from both auth and billing.
	//    The topic list is built by merging the two modules' exported topic slices.
	mailerModule, err := mailer.New(mailer.Infrastructure{
		Subscriber: rawBus,
		Logger:     logger.With("module", mailer.ModuleName),
		Topics:     append(billingdef.Topics, authdef.Topics...),
	})
	// Handle error

	return []pfcore.Module{billingModule, authModule, mailerModule}, nil
}
```


```go
// platform.New wires modules together and runs them concurrently.
app := platform.New(logger, []core.Module{billingModule, authModule, mailerModule})
err := app.Run(ctx) // blocks; cancels all modules when ctx is done or one fails
```



`App.Run` launches every module in its own goroutine via `errgroup`. A failure in any module cancels the shared context and returns the first error.

#### HTTP server

```go
srv := server.NewHTTPServer(server.HTTPServerInfra{
    Config:       &cfg.Server,
    Handler:      mux,           // your Connect / HTTP mux
    Logger:       logger,
    HealthFns:    map[string]func(context.Context) (any, error){"db": dbPing},
    ServiceNames: []string{"billing.v1.InvoiceService"}, // Needed by gRPC reflection
})
// srv implements core.Module — can be passed to platform.New
```

Built-in routes (always on):

| Route | Purpose |
|---|---|
| `GET /debug/monit` | Health / readiness probe (JSON) |

A failing health check answers `500` and reports a fixed `"unhealthy"` for its key. The cause is never sent to the caller: it is logged as `health check failed` with the check's name and the `request_id`. The checks run under the request's context.

Routes available when `Config.DebugEnabled = true`:

| Route | Purpose |
|---|---|
| `GET /debug/info` | Build info (JSON) |
| `/debug/pprof/*` | Go pprof endpoints |
| gRPC reflection | `grpc.reflection.v1` + `v1alpha` to be used with [grpcui](https://github.com/fullstorydev/grpcui) |

Middleware chain (outside → in): **Logger → Recovery → CORS → Mux**. The whole chain is wrapped in `h2c` for HTTP/2 cleartext support (required by Connect RPC).

#### Handover (`pkg/platform/handover`) — zero-downtime binary replacement

On request, the running process starts the new binary and passes it its listening sockets. It waits until the new process is ready, then drains and exits. No connection is refused at any point. Linux only: the package, and therefore `pkg/platform/server` which imports it, is meant for Linux and does not build on Windows; its tests need `/proc` and carry `//go:build linux`. A process wires it in this order:

```go
ln, _ := handover.Listen("tcp", addr)          // done by the platform server: inherits or binds
_ = handover.WaitListeners(ctx, n)               // every server listener is registered
ctl, _ := handover.Listen("unix", controlPath)   // control socket, inherited by the successor too
_ = handover.Ready()                             // tells the parent (if any) we serve; closes inherited listeners nobody claimed
err := handover.ServeControl(ctx, ctl, func(ctx context.Context) error {
    _, err := handover.Upgrade(ctx, os.Args[0], os.Args[1:], readyTimeout)
    return err
}) // nil after a successful handover: drain and exit
```

The three values are yours to choose:

- `n` — how many listeners the process opens before it may call itself ready: one per `server.HTTPServer` you start (each `Start` calls `handover.Listen` once). The servers start in their own goroutines, so `WaitListeners` blocks until all `n` are registered; without it, `Ready` could run before a server has claimed its inherited socket and close it as unclaimed, or `Upgrade` could run before a server has bound and not pass its socket on.
- `controlPath` — the path of the Unix socket on which the process receives reload requests, for example `/run/app/control.sock`. The client (`RequestReload`) needs the same path; an environment variable set in the systemd unit is a convenient way to share it.
- `readyTimeout` — how long `Upgrade` waits for the new binary to call `Ready` before it kills it and gives up, for example `30 * time.Second`. It must cover the full startup of your application (configuration, database connections, migrations checks…).

`handover.RequestReload(ctx, controlPath)` is the client side (what `systemctl reload` runs). The protocol is one line each way (`reload` → `ok` or `error: …`). `handover.SdNotify(state)` writes to `$NOTIFY_SOCKET` and does nothing when that variable is unset.

**Inheriting a listener.** The successor gets a socket back only when it calls `Listen` with the same `network` and `addr` strings as its parent (`localhost:8080` and `127.0.0.1:8080` are two different keys). An inherited listener nobody claimed is closed by `Ready`: when an address changes between two versions, clients are refused on the old one instead of waiting in a backlog nobody reads. `IsSuccessor()` tells whether the process was started by `Upgrade`.

**When a handover fails.** `Upgrade` returns only once the successor has called `Ready`. Otherwise it kills and reaps the successor, and the running process keeps serving as if nothing was asked:

| Situation | Error (`errors.Is`) |
|---|---|
| The successor exits, or closes the ready pipe, before `Ready` | `handover.ErrSuccessor` |
| The successor is not ready after `readyTimeout` | `handover.ErrSuccessor` |
| `ctx` is cancelled while waiting | `handover.ErrSuccessor` |
| Another `Upgrade` is already running | `handover.ErrInProgress` |

Through the control socket, the client receives the same message as `error: …`; a reload request that arrives during a handover is answered `error: handover in progress`. A successor must therefore always call `Ready`, even when it could not open its control socket: a silent successor is killed at the timeout.

**The control socket at start.** `Listen("unix", path)` probes an existing path before binding:

- nobody answers (a socket left by a crashed process, or a plain file): the file is removed and the socket is bound;
- a process answers, or its accept queue is full: `EADDRINUSE`, so a second instance fails instead of stealing the socket;
- any other probe error (`EACCES`…): returned as is, the file is left alone.

Abstract addresses (`@name`) have no file and skip the probe. A Unix listener is never unlinked when closed: the successor serves on the same path.

**Contract between the two binaries.** The parent passes the sockets as extra file descriptors and describes them in two environment variables. They are private to the package, but both versions of the binary must agree on them, so changing their format breaks the handover between a version before and a version after the change.

| Variable | Content |
|---|---|
| `MMW_HANDOVER_FDS` | JSON object, key `network@addr` as passed to `Listen`, value the descriptor number: `{"tcp@localhost:8080":3,"unix@/run/app/control.sock":4}` |
| `MMW_HANDOVER_READY_FD` | Descriptor of the pipe on which `Ready` writes `ready\n` |

The package reads them when it is initialised, before `main`: it marks the descriptors close-on-exec and unsets both variables, so a subprocess started by the successor inherits neither. The successor is started with the parent's environment, standard output and standard error.

**With systemd.** Use `Type=notify` and make `ExecReload` the client:

```ini
[Service]
Type=notify
Environment=APP_CONTROL_SOCKET=/run/app/control.sock
RuntimeDirectory=app
ExecStart=/usr/lib/app/app
ExecReload=/usr/lib/app/app reload
```

```go
// First start only: the successor reports to its parent through Ready, not to systemd.
if !handover.IsSuccessor() {
    _ = handover.SdNotify("READY=1")
}

// In the ServeControl callback, after a successful Upgrade: without it, systemd
// takes the exit of the old process for the end of the service and kills the successor.
if err := handover.SdNotify(fmt.Sprintf("MAINPID=%d", pid)); err != nil {
    // kill and reap the successor, then return the error: this process keeps serving
}
```

`app reload` calls `handover.RequestReload` and exits non-zero on error, so `systemctl reload` reports a failed handover. Give its context a timeout longer than `readyTimeout`.

#### Middleware (`pkg/platform/middleware`)

All middleware follows the standard `func(http.Handler) http.Handler` shape, aliased as `Middleware`. The four built-in pieces are composed by `server.NewHTTPServer` in the order shown above; modules can also apply individual middlewares directly to specific routes.

**`LoggingMiddleware`**

Logs every request after it completes using structured `slog`. Generates or propagates an `X-Request-ID` header (UUID) and stores it in the request context so downstream handlers and the recovery middleware can correlate logs.

A client-supplied `X-Request-ID` is kept only if it parses as a non-nil UUID, and is stored in canonical form (`urn:uuid:…`, braced or uppercase forms come out as plain lowercase). Anything else is replaced by a new UUID. The ID ends up in the logs, the response header and the reference shown to clients for an internal error (see [Internal errors and the request ID](#internal-errors-and-the-request-id)), so free text from a client never gets there.

Log level is derived from the response status code:

| Status range | Log level |
|---|---|
| < 404 | `INFO` |
| 404 | `WARN` |
| ≥ 500 | `ERROR` |

When `logPayloads` is `true`, the raw request body is captured and appended to the log entry (capped at 10 000 bytes). Bodies are **not** captured for gRPC/Connect streams (`Content-Type: application/grpc*` or `application/connect*`) because reading a streaming body would block the handler.

```go
middleware.LoggingMiddleware(logger, logPayloads bool) Middleware
```

**`RecoveryMiddleware`**

Catches any `panic` that escapes a handler, wraps it in an `eris` error to capture the full stack trace, logs it at `ERROR` level with the correlated `request_id`, and answers `500` with a Connect-shaped internal error carrying that ID. The stack trace is never forwarded to the client.

```json
{"code":"internal","message":"internal error (ref 3f2a9c1e-…)"}
```

A Connect client reads this body as `Code.Internal`. When the context has no request ID (the middleware used without `LoggingMiddleware`), one is generated and used for both the log line and the response.

```go
middleware.RecoveryMiddleware(logger) Middleware
```

**`CORSMiddleware`**

Configures CORS using the `rs/cors` library with the allowed methods, headers, and exposed headers required by Connect RPC and gRPC-Web (sourced from `connectrpc.com/cors`). Allowed origins default to `cfg.Host`; the `AllowedOrigins` slice in `config.Server` overrides this. Credentials are allowed, so every origin must be explicit: `config.Server.Validate()` refuses `"*"` and anything that is not a bare `scheme://host[:port]`; call it when loading the config.

```go
middleware.CORSMiddleware(cfg *config.Server) Middleware
// Preflight cache: 7200 s
```

**`OriginGuard`**

Stops cross-site request forgery now that the browser can send a session cookie by itself. Requests other than GET, HEAD and OPTIONS are refused with 403 when `Sec-Fetch-Site` is `cross-site`, or when `Origin` is not in the allow-list (`config.Server.AllowedOrigins`; sibling subdomains are same-site, so only the list tells them apart). A request marked `same-origin`, or carrying neither header (not a browser), passes. GET requests are never checked and must have no side effect. `server.NewHTTPServer` mounts it right after CORS.

```go
middleware.OriginGuard(allowedOrigins []string, logger *slog.Logger) Middleware
```

**`BearerAuthMiddleware`**

Enforces bearer-token authentication on every route not in `excludedPaths` (all `/debug/` paths are also always exempt). On a valid token it injects the authenticated user's UUID into the request context via `authctx.WithUserID` so application handlers can read them without depending on HTTP concerns.

```go
type TokenValidation struct {
    UserID       uuid.UUID
    RenewedToken string // set when an expired token was renewed
    SetCookie    string // full Set-Cookie value for RenewedToken, built by the auth service
}

type TokenValidator func(ctx context.Context, token string) (TokenValidation, error)

middleware.BearerAuthMiddleware(validate TokenValidator, logger, excludedPaths []string) Middleware
```

`TokenValidator` is a plain function type — modules provide their own implementation, typically a closure over the auth module's private service. When it returns a `RenewedToken` the middleware hands it back before the handler runs, whatever the handler answers: by copying `SetCookie` as is (the middleware never rebuilds the cookie; it logs an error and sets nothing if it is empty) when the request came with the session cookie (`WithSessionCookie`), so a browser never sees a token in a header or body; in the `X-Renewed-Token` response header (`middleware.RenewedTokenHeader`, exposed by CORS) when it came as a `Bearer`, so non-browser clients can swap their token.

```go
func NewTokenValidator(svc defauth.AuthPrivateService) pfmiddleware.TokenValidator {
    return func(ctx context.Context, token string) (pfmiddleware.TokenValidation, error) {
        resp, err := svc.ValidateToken(ctx, &authv1.ValidateTokenRequest{Token: token})
        if err != nil {
            return pfmiddleware.TokenValidation{}, err
        }
        userID, err := uuid.Parse(resp.GetUserId())
        if err != nil {
            return pfmiddleware.TokenValidation{}, err
        }
        return pfmiddleware.TokenValidation{UserID: userID, RenewedToken: resp.GetRenewedToken(), SetCookie: resp.GetSetCookie()}, nil
    }
}

// Applied per-route:
authMiddleware := pfmiddleware.BearerAuthMiddleware(NewTokenValidator(infra.AuthSvc), logger, nil)
mux.Handle(path, authMiddleware(handler))
```

**`AppAuthorizationMiddleware`**

Lets a request through only if the authenticated user may access a given application, as decided by an `AccessChecker` you provide. It must run after `BearerAuthMiddleware`, which tells it who the user is:

| Situation | Response |
|-----------|----------|
| No authenticated user | HTTP 401 (`unauthenticated`) |
| `check` returns `false` | HTTP 403 (`permission_denied`) |
| `check` returns an error | HTTP 503 (`unavailable`) — a failed check never lets a request through; the error is logged |

```go
// AccessChecker tells whether the user may access application. Implement it in
// the app that owns the access data, typically as a closure over one of its
// queries. An error means the answer is unknown.
type AccessChecker func(ctx context.Context, userID uuid.UUID, application string) (bool, error)

middleware.AppAuthorizationMiddleware(application string, check AccessChecker, logger *slog.Logger) Middleware

// Chain it after the authentication:
check := func(ctx context.Context, userID uuid.UUID, application string) (bool, error) {
    return accessService.CanAccess(ctx, userID, application)
}
protect := func(h http.Handler) http.Handler {
    return authMiddleware(pfmiddleware.AppAuthorizationMiddleware("cpro", check, logger)(h))
}
```

On any failure (missing header, empty token, validation error) the middleware writes HTTP 401 with a Connect-compatible JSON body and does **not** call the next handler:

```json
{"code":"unauthenticated","message":"missing or invalid token"}
```

**`GetRequestID`**

Reads the request ID injected by `LoggingMiddleware` from any context downstream:

```go
reqID := middleware.GetRequestID(r.Context())
```

`GetRequestID` returns `""` when `LoggingMiddleware` did not run (unit test, in-process call, handler mounted outside `server.NewHTTPServer`). Two helpers build on it:

```go
// The request ID of ctx, or a fresh UUID when it has none: never empty.
id := middleware.RequestIDOrNew(ctx)

// The only text a client receives for an internal error:
// "internal error (ref <id>)".
msg := middleware.InternalErrorMessage(id)
```

`AuthMiddleware` and `AppAuthorizationMiddleware` put `request_id` on their error and warning log lines, so a failure during token validation or the access check can be tied to the request's log line.

#### Events

```go
// SystemEventBus is the transport interface — in-memory, NATS, RabbitMQ, etc.
type SystemEventBus interface {
    Publish(ctx context.Context, eventType string, payload []byte) error
}

// Watermill adapter (GoChannel for in-process use):
rawGoChannel := gochannel.NewGoChannel(/* … */) //  <- subscriber
eventBus := events.NewWatermillBus(rawGoChannel) // <- publisher

// …

waterMillRouter.AddConsumerHandler(
	"billing.on_auth_user_deleted",
	"auth.user.deleted.v1",
	rawGoChannel,
	UserDeletedHandler,
)
```

#### Transactional outbox

The transactional outbox pattern solves the dual-write problem: without it, a command handler that both saves domain state *and* publishes an event to a message bus risks leaving the two out of sync if a crash or network error occurs between the two writes.

**How it works:**

Instead of publishing directly to the bus, the command handler writes events into an outbox table *inside the same database transaction* as the domain state change. Publishing to the bus is then delegated to a background relay that polls the table. Because both writes share a transaction, they either both commit or both roll back — the domain state and the pending events are always consistent.

```
Command handler (inside a DB transaction)
  ├── UPDATE invoice SET ...          ← domain state
  └── INSERT INTO billing.event ...  ← outbox row (same tx)

EventsRelay (background, every 2 s)
  ├── SELECT ... FOR UPDATE SKIP LOCKED  ← fetch unpublished rows, lock them
  ├── bus.Publish(eventType, payload)    ← forward to SystemEventBus
  └── UPDATE billing.event SET published_at = NOW() ← mark done, commit
```

**Writing to the outbox — `PostgresOutboxDispatcher`:**

The dispatcher is the write side. It receives `[]domain.DomainEvent` collected during a command, serialises each to JSON (or Protobuf JSON when a proto mapping exists), and inserts the batch into the outbox table via `pgx.Batch`. Because it uses the `UnitOfWork` executor, the inserts automatically join the ambient transaction if one is active:

```go
err = c.unitOfWork.WithTransaction(ctx, func(txCtx context.Context) error {
    if err := c.repository.Save(txCtx, invoice); err != nil {  // domain write
        return err
    }
    return c.eventDispatcher.Dispatch(txCtx, invoice.Events()) // outbox write — same tx
})
```

**Reading from the outbox — `EventsRelay`:**

The relay is the read side. It runs as a `core.Module` goroutine, ticking every 2 seconds:

1. Opens a transaction and selects up to 100 unpublished rows with `FOR UPDATE SKIP LOCKED` — this prevents two relay instances from processing the same row simultaneously (safe to run multiple replicas).
2. Publishes each event to the `SystemEventBus`. If publishing fails the transaction is rolled back, leaving the rows unlocked for the next tick.
3. Marks successfully published rows with `published_at = NOW()` and commits.

```go
relay := outbox.NewEventsRelay(pool, eventBus, logger, "billing.event")
// relay implements core.Module — pass it to platform.New alongside the HTTP server
```

**Guarantees and trade-offs:**

| Property | Detail |
|---|---|
| At-least-once delivery | A crash between `Publish` and the `UPDATE` causes the relay to retry the row on the next tick. Consumers must be idempotent. |
| Ordering | Rows are fetched `ORDER BY occurred_at ASC`, preserving intra-aggregate event order within a batch. |
| Latency | Up to 2 s between domain write and bus publication (configurable). |
| Back-pressure | The relay processes at most 100 rows per tick; a large backlog drains at 50 rows/s at the default interval. |

#### PostgreSQL utilities

**Unit of Work** — abstracts `*pgxpool.Pool` and `pgx.Tx` behind one interface:

```go
type DBExecutor interface {
    Exec(ctx context.Context, sql string, args ...any) (pgconn.CommandTag, error)
    Query(ctx context.Context, sql string, args ...any) (pgx.Rows, error)
    QueryRow(ctx context.Context, sql string, args ...any) pgx.Row
    SendBatch(ctx context.Context, b *pgx.Batch) pgx.BatchResults
}
```

Usage:
1. `uow.Executor` returns a `DBExecutor`:
   ```go
   // Save persists a new invoice to the database.
   func (r *PostgresInvoiceRepository) Save(ctx context.Context, invoice *domain.Invoice) error {
   	query := `INSERT INTO billing.invoice (…) VALUES (…)`
   	_, err := r.uow.Executor(ctx).Exec(ctx, query, pgx.NamedArgs(/* … */))

   	return err
   }
   ```
2. `unitOfWork.WithTransaction`:
```go
// Execute Infrastructure operations within the Unit of Work so with transaction.
err = c.unitOfWork.WithTransaction(ctx, func(txCtx context.Context) error {
	// Use txCtx here so the repository uses the transaction if any!
	if err := c.repository.Save(txCtx, invoice); err != nil {
		return eris.Wrap(err, "saving invoice")
	}

	// Dispatch events using txCtx (e.g., saving to an Outbox table in the same DB)
	if err := c.eventDispatcher.Dispatch(txCtx, invoice.Events()); err != nil {
		return eris.Wrap(err, "dispatching events")
	}

	return nil
})
```

**`StructArgs`** — reflects a struct's `db`-tagged fields into a `map[string]any` for use as named query parameters with `pgx.NamedArgs`. This keeps SQL queries readable with `@param` placeholders and removes the need to maintain a parallel positional argument list whenever the struct changes.

Define a snapshot struct with `db` tags (one tag per column name):

```go
type InvoiceSnapshot struct {
    ID          uuid.UUID  `db:"id"`
    Title       string     `db:"title"`
    Description string     `db:"description"`
    Status      string     `db:"status"`
    DueDate     *time.Time `db:"due_date"`   // pointer → NULL when nil
    UserID      uuid.UUID  `db:"user_id"`
    // ...
}
```

Pass it to `StructArgs` and cast to `pgx.NamedArgs`:

```go
query := `INSERT INTO billing.invoice (id, title, description, status, due_date, user_id)
          VALUES (@id, @title, @description, @status, @due_date, @user_id)`

_, err := exec.Exec(ctx, query, pgx.NamedArgs(pfdb.StructArgs(invoice.Snapshot())))
```

Tag rules:

| Tag value | Behaviour |
|---|---|
| `db:"col_name"` | included as `{"col_name": value}` |
| `db:"-"` | skipped |
| `db:"col_name,omitempty"` | included — `omitempty` is parsed but ignored (the DB handles `NULL` natively) |
| *(no tag)* | skipped |

`StructArgs` dereferences pointer receivers, so `StructArgs(&snap)` and `StructArgs(snap)` are equivalent. It panics if the value (after dereferencing) is not a struct.

**Database migrator** — wraps goose for structured migration execution.

#### Auth context

```go
// Inject a user ID into the request context (done by BearerAuthMiddleware):
ctx = authctx.WithUserID(ctx, userID)

// Read it anywhere downstream:
userID, ok := authctx.UserID(ctx)

```

`middleware.BearerAuthMiddleware` validates the `Authorization: Bearer <token>` header, calls a `TokenValidator` closure, and injects the user's UUID on success. Paths in `excludedPaths` and all `/debug/` routes are skipped.

usage:
```go
// NewTokenValidator wraps an AuthPrivateService as a platform TokenValidator.
// The returned function validates a bearer token by calling svc.ValidateToken
// and parses the user UUID from the response.
func NewTokenValidator(svc defauth.AuthPrivateService) pfmiddleware.TokenValidator {
	return func(ctx context.Context, token string) (uuid.UUID, error) {
		resp, err := svc.ValidateToken(ctx, &authv1.ValidateTokenRequest{Token: token})
		if err != nil {
			//nolint:wrapcheck // err is not wrapped.
			return uuid.Nil, err
		}

		return uuid.Parse(resp.GetUserId())
	}
}

// …
authMiddleware := pfmiddleware.BearerAuthMiddleware(connecthandler.NewTokenValidator(infra.AuthSvc), infra.Logger, excludedPaths)
mux.Handle(path, authMiddleware(handler))
```

#### Connect interceptors (`pkg/platform/connect`)

**`NewErrorLoggingInterceptor`**

A `connect.UnaryInterceptorFunc` that logs every handler error after the call returns, and hides internal errors from the client.

```go
connect.WithInterceptors(pfconnect.NewErrorLoggingInterceptor(
    logger,
    pfconnect.WithInternalErrorDetail(cfg.Environment.IsDevOrTesting()),
))
```

##### Internal errors and the request ID

An internal error (a driver failure, a bug, an unexpected state) must not reach a client with its message chain. The interceptor separates what is logged from what is sent:

| | Logged (server) | Sent (client) |
|---|---|---|
| Domain error (any code but `Internal` / `Unknown`) | `handler error` + `request_id`, procedure, cause | unchanged: its code, message, detail and metadata |
| `CodeInternal`, `CodeUnknown`, or not a `*connect.Error` | `handler error` + `request_id`, procedure, cause with its stack trace | `CodeInternal`, message `internal error (ref <request id>)`, no detail, no metadata, nil response |

The reference is the request ID of `LoggingMiddleware`, so a user who quotes it gives you the log line:

```bash
journalctl -u <unit> | grep 3f2a9c1e-…
```

The stack trace is printed on separate lines without `request_id`: the search finds the `handler error` line and its message chain, and the trace is on the lines below it.

When the context has no request ID, the interceptor generates one and uses it for both the log line and the client, so the reference is never empty.

**`WithInternalErrorDetail(bool)`** — `true` turns the replacement off and lets the full chain reach the client. It is meant for development and testing: pass `Environment.IsDevOrTesting()`. Replacement is the default, so a caller that passes no option is safe.

**Every Connect handler of a module must be built with the interceptor.** A handler registered without it sends the full chain to the client and logs nothing. The module template wires it; a module with several services passes the same `connect.WithInterceptors(...)` option to each.

**`connectErrorFrom` and unmapped codes** — when a domain error's code has no entry in the module's Connect code map, `connectErrorFrom` returns `CodeInternal` wrapping `unmapped domain error code <n>: <error>`, so the log names the code whose mapping is missing while the client gets the neutral message.

**Streaming** — the interceptor is unary only: a `connect.UnaryInterceptorFunc` does nothing for streaming handlers. The first streaming RPC must come with a full `connect.Interceptor` that logs and redacts the same way (see `TODO(streaming)` in `interceptors.go` and `todo.md`).

A panic never reaches the interceptor: `RecoveryMiddleware` answers it with the same message shape and reference.

**Why it exists — the wrapping problem**

Connect RPC handlers are expected to return `*connect.Error` values (with a gRPC status code) so the framework can serialise the error correctly for the client. This means each handler converts application-layer errors before returning:

```go
func (h *InvoiceHandler) CreateInvoice(ctx context.Context, req *connect.Request[...]) (..., error) {
    invoice, err := h.service.CreateInvoice(ctx, &appReq)
    if err != nil {
        return nil, connectErrorFrom(err) // wraps into *connect.Error
    }
    // ...
}
```

`connectErrorFrom` (module-side) maps a `platform.DomainError` to the appropriate Connect code and attaches a typed proto error detail for clients:

```
application error (DomainError{Code: NotFound, ...})
    └─► connectErrorFrom
            └─► *connect.Error{code: CodeNotFound, detail: commonv1.DomainError{...}}
```

The wrapping discards the `eris` stack trace: `*connect.Error` does not carry it. The interceptor unwraps the `*connect.Error` to recover the original cause and logs the full stack trace before the wrapped error propagates to the framework:

```go
var connectErr *connect.Error
if errors.As(err, &connectErr) {
    if cause := connectErr.Unwrap(); cause != nil {
        errToLog = cause // original eris error, stack trace intact
    }
}
logger.Error("handler error", "request_id", id, "procedure", req.Spec().Procedure, "err", errToLog)
```

**Error flow summary**

```
Handler returns connectErrorFrom(err)
    │
    ├── Interceptor fires (post-call)
    │     ├── unwraps *connect.Error → recovers eris cause
    │     ├── logs request_id + procedure + full stack trace at ERROR
    │     └── internal error → replaced by "internal error (ref <request id>)"
    │
    └── Connect framework serialises *connect.Error → HTTP response
          (client sees gRPC code + proto detail for a domain error,
           the neutral message for an internal one, never the stack trace)
```

The interceptor is registered when building the Connect handler in `billing.go`:

```go
path, handler := billingv1connect.NewInvoiceServiceHandler(
    connecthandler.NewInvoiceHandler(invoiceService),
    connect.WithInterceptors(pfconnect.NewErrorLoggingInterceptor(
        infra.Logger,
        pfconnect.WithInternalErrorDetail(cfg.Environment.IsDevOrTesting()),
    )),
)
```

#### Structured logging

```go
logger, err := slog.New(slog.HandlerText, config.LogLevel.SlogLevel())
// slog.HandlerText or slog.HandlerJSON; integrates with lmittmann/tint for coloured output
```

#### Configuration (`pkg/platform/config`)

Layered configuration loader that combines embedded TOML files with environment variables.

**Loading order** (later sources win):
1. `configs/default.toml` — required baseline
2. `configs/<APP_ENV>.toml`, or `configs/<APP_ENV>.toml.age` decrypted with an age identity found at `AGE_IDENTITY`, `AGE_IDENTITY_FILE`, `$XDG_CONFIG_HOME/age/keys.txt` (else `$HOME/.config/age/keys.txt`) or `/etc/age/keys.txt`. Optional for `development` and `testing`; required (fail closed) for every other environment. Having both forms is an error.
3. `configs/local.toml` — optional, `development` only; a gitignored per-machine override
4. Environment variables — override TOML values when set (a set-but-empty variable keeps the TOML value)

`RequireSecret(env, name, value, placeholders...)` refuses an empty secret everywhere and a placeholder value outside `development`/`testing`; call it in `Load` for every secret field.

**Defining a module config:**

Embed the TOML files and implement the `Config` interface. `Base` provides a ready-made implementation that reads `APP_ENV` from the environment:

```go
//go:embed configs/*
var configFS embed.FS

type Config struct {
    config.Base                            // provides GetAppEnv() from APP_ENV env var
    Server      *pfconfig.Server          `mapstructure:"server"`
    MainDatabase pfconfig.Database        `mapstructure:"main-database"`
    LogLevel    LogLevel                   `mapstructure:"log-level"`
}

func Load(ctx context.Context, envPrefix string) (*Config, error) {
    cfg := &Config{}
    err := config.NewContext(ctx, configFS, envPrefix).Fill(cfg)
    return cfg, err
}
```

**Struct tags:**

| Tag | Source | Example |
|---|---|---|
| `mapstructure:"<key>"` | TOML file (kebab-case) | `mapstructure:"main-database"` |
| `env:"<VAR>"` | Environment variable | `env:"DB_PASSWORD"` |
| `env:"<VAR>, required"` | Required env var (error if missing) | `env:"APP_ENV, required"` |

**Built-in config types:**

`Database` — assembles a `postgres://` URL from individual fields; the password is sourced exclusively from `DB_PASSWORD` env var and excluded from JSON serialisation:

```go
type Database struct {
    Scheme   string `mapstructure:"scheme"`
    User     string `mapstructure:"user"`
    Password string `env:"DB_PASSWORD" json:"-"`
    Host     string `mapstructure:"host"`
    Port     Port   `mapstructure:"port"`
    Name     string `mapstructure:"name"`
    SSLMode  string `mapstructure:"sslmode"`
}

dbURL := cfg.MainDatabase.URL() // → "postgres://user:pass@host:5432/dbname?sslmode=disable"
```

`Server` — configures the platform HTTP server; safe defaults are applied by `SetDefaults()` if TOML fields are absent:

```go
type Server struct {
    Scheme            string        `mapstructure:"scheme"`
    Host              string        `mapstructure:"host"`
    Port              Port          `mapstructure:"port"`
    ReadHeaderTimeout time.Duration `mapstructure:"read-header-timeout"` // default: 5s
    IdleTimeout       time.Duration `mapstructure:"idle-timeout"`        // default: 120s
    ShutdownTimeout   time.Duration `mapstructure:"shutdown-timeout"`    // default: 30s
    AllowedOrigins    []string      `mapstructure:"allowed-origins"`
    DebugEnabled      bool          `env:"SERVER_DEBUG_ENABLED" mapstructure:"debug-enabled"`
}
```

`Environment` — typed string enum with `IsDev()` / `IsDevOrTesting()` / `IsValid()` helpers and `UnmarshalText` support; valid values are `development`, `staging`, `production`, `testing`, `formation`.

**Testing:** swap the embedded FS for an in-memory `fstest.MapFS` to avoid touching the filesystem:

```go
mockFS := fstest.MapFS{
    "configs/default.toml": &fstest.MapFile{Data: []byte(`[server]\nport = 8080`)},
}
cfg := &MyConfig{}
err := config.NewContext(ctx, mockFS, "").Fill(cfg)
```

---

### `pkg/archtest` — architectural boundary validation

Validates that modules respect the layered architecture rules defined for the monolith.

```go
exitCode := archtest.RunAll(repoRoot) // 0 = pass, 1 = fail
```

Built-in validators:

| Validator | Rule |
|---|---|
| `ContractPurityValidator` | Contract definitions must not import application or infrastructure packages |
| `LibDependencyValidator` | Shared libs (`libs/`) must not import module-specific code |
| `DomainPurityValidator` | Domain layer must not import adapters, infra, or application packages |
| `ApplicationPurityValidator` | Application layer must not import adapters or infra packages |

Per-module checks are also discovered and run via `mmw check arch` in each module directory (see the `mmw` cli).

---

### `pkg/scaffold` — module scaffolding

Embedded template tree (`_templates/`) rendered by [`goplt`](https://github.com/piprim/goplt)
with `[[`/`]]` delimiters, plus the helpers `mmw new module` runs around it.
The delimiters keep bungen templates and `mise.toml` on their `{{ }}`; three
opening brackets `[[[` do not lex, so write such spots as
`[[printf "…[%s…" .Var]]`.

```go
moduleFS, sliceFS := scaffold.ModuleFS(), scaffold.SliceFS()   // or os.DirFS("/my/templates/module"), …/slice
mm, _ := goplt.LoadManifest(moduleFS)
sm, _ := goplt.LoadManifest(sliceFS)
m := scaffold.MergeManifests(mm, sm)
vars, _ := scaffold.ParseVarFlags(m, []string{"name=facturation", "entity=facture"})
d, _ := scaffold.Detect(repoRoot)                    // OrgPrefix, ContractsPath, PlatformPath
d.Apply(vars)
_ = scaffold.Validate(repoRoot, vars)                // ^[a-z][a-z0-9]*$, modules/<name> absent
_ = scaffold.Render(moduleFS, repoRoot, vars)        // module skeleton
_, _ = scaffold.AddSlice(sliceFS, repoRoot, vars)    // first slice (report lists unwired snippets)
_ = scaffold.UpdateGoWork(repoRoot, "facturation")
_ = scaffold.UpdateMiseToml(repoRoot, "facturation", true, true) // database, grpc
_ = scaffold.PostGenerate(ctx, os.Stdout, os.Stderr, repoRoot, "facturation")
```

Two manifests, `_templates/module/` (variables `name`, `database`, `grpc`) and
`_templates/slice/` (`module`, `entity`, `shape`, `create-table`); an external
`--template` directory holds both as `module/` and `slice/`. `shape` is
`aggregate`, `read-model` or `gateway` (default `aggregate`, `gateway` without
a database). `create-table` (default true) emits the `<name>.<entity>` table and
seed migrations, ignored for `gateway`. The three paths are detected, never asked. Template actions use
`[[.Name]]`, `[[.Name | pascal]]`, `[[.Name | upper]]`, `[[.Entity]]`,
`[[.Entity | pascal]]`, `[[.OrgPrefix]]`, `[[.ContractsPath]]`,
`[[.PlatformPath]]`.

`database` and `grpc` shape the module, `shape` the slice. `shape=aggregate` is
one aggregate slice (`Get<Entity>`, `Delete<Entity>`), boa repository, outbox,
migrations.
`shape=read-model` is a query-only slice over an existing table.
`shape=gateway` (the only shape of a `database=false` module) is a gateway slice:
`Send<Entity>` validates a label, POSTs it to an HTTP provider
(`adapters/outbound/gateway`) and publishes `<Entity>SentEvent` straight to
the bus (no outbox, at-most-once). `grpc=false` drops the Connect handler, the
HTTP server and `cmd/<name>`: the module is in-proc only and the
application's `main` wires it. `create-table` is ignored without a database.

With a database, the `dao/boamodel` ships pre-rendered; `go test -tags integration ./pkg/scaffold/`
(Docker, and the repository's `tools/bungen` fork or `BUNGEN`) proves it equals bungen's output, and
`SCAFFOLD_UPDATE_BOAMODEL=1` refreshes it. Its `generate:boa` task targets
`-t '<name>.event,<name>.<entity>'` explicitly, not `<name>.*`, because
goose's `<name>.goose_db_version` lives in the module schema and bungen has no
exclude flag; a new table is added to that list (`mmw new slice` appends it).
The task runs the repository's bungen fork with
`go run {{config_root}}/../../tools/bungen/main.go model …`: upstream bungen
on `PATH` has no
`--template`/`--presence` and would emit its default full output into all
three files.

---

## CLI — `mmw`

```
mmw new module [--template <dir>] [--var k=v]...   Scaffold a new module (TUI unless every --var is given)
mmw new slice [MODULE] [--module <m>] [--template <dir>] [--var k=v]...   Add a slice to an existing module
mmw check arch                            Validate architectural boundaries
mmw check markers [MODULE]                Check the slice markers of one module, or of all
mmw check files [--fix] [files...]        Check files for whitespace / EOF / size
mmw check format [--fix] [files...]       Check Go formatting with gofumpt
mmw check toml [files...]                 Check TOML syntax
mmw check yaml [files...]                 Check YAML syntax with yamllint
mmw check lint [--workspace] [packages…]  Run golangci-lint
mmw check pre-commit [--modified]         Run all checks as a pre-commit gate
mmw test coverage [flags] [packages]      Print a test coverage table
mmw db dump -c <url> --config <file>      Dump a consistent data subset as a psql script
mmw db enum -c <url> --config <file>      Write go-enum sources from lookup tables
mmw db enum-doc <file>...                 Put the row comments in go-enum's doc comments
mmw workspace tidy                        go mod tidy every module then go work sync
mmw workspace status                      Verify module checksums and sync workspace
mmw workspace sync <module-dir>           Pin a module's HEAD commit across dependents
mmw workspace sync --all                  Sync every workspace module in order
mmw version                               Print version, commit, and build time
```

### `mmw new module`

Asks for `name`, `entity`, `database`, `shape`, `create-table` and `grpc` (TUI from the manifest, skipped
when `--var name=… --var entity=…` are given), detects the org prefix and
contracts path from `contracts/go.mod` and the platform path from mmw's own
module path, then:

1. renders `modules/<name>/`, `contracts/proto/<name>/v1/<entity>.proto`, `contracts/proto/<name>/v1/errors.proto` and `contracts/buf.gen.<name>.yaml`
2. adds the module to `go.work` and the root `mise.toml`
3. runs `mise run generate:buf` (root), `go mod tidy` (module), `go work sync` (root), stopping at the first failure and keeping the files
4. prints the `initModules` snippet for the application's `main.go` (it omits `DBPool` and `AuthSvc` when the shape has no database or no gRPC) and the next commands (`mise run stow`, `db:migrate:up`, `arch:check`, `lint`, `test:unit`)

Names follow `^[a-z][a-z0-9]*$`; neither may be a Go keyword, the name may not
be a common Postgres reserved word, and the entity may not be a generated
identifier or template import name (`domain`, `label`, `snapshot`, `deleted`,
`event`, `events`, `errors`, `command`, `query`, `ports`, `gateway`,
`publisher`, `sent`, `http`, `httptest`, …). It refuses when
`contracts/proto/<name>` or `contracts/buf.gen.<name>.yaml` already exists.

With `create-table=false` the module still expects table `<name>.<entity>` with
columns `id BIGSERIAL PRIMARY KEY`, `label VARCHAR(200) NOT NULL CHECK (length(label) > 0)`,
`created_at`/`updated_at TIMESTAMPTZ NOT NULL DEFAULT now()`; `test:integration`,
the health check and `generate:boa` need it.

```bash
mmw new module --var name=facturation --var entity=facture --var create-table=false
```

Other modules reach the slice through `Module.<Entity>Service()` (the
`contracts/go/application/<name>` interface); the single `Service()` is gone.

### `mmw new slice`

```bash
mmw new slice facturation --var entity=avoir --var shape=read-model
mmw new slice --module facturation          # TUI asks for entity and shape
mmw new slice                               # TUI picks the module from modules/*/
```

`[MODULE]`, `--module` or `--var module=` names the module; without it a picker lists
`modules/*/`. `database` (is there `internal/infra/persistence/`) and `grpc` (is
there `cmd/<name>/`) are detected from the module tree, never asked. The shape
list is narrowed: without a database only `gateway`; the default is `gateway`
without a database, `aggregate` otherwise. `create-table` is ignored for
`gateway`; migration timestamps come from the clock.

It refuses when `internal/domain/<entity>/` or the slice's proto already
exists. Then it renders the slice files, wires the module, and runs
`mise run generate:buf`, `go mod tidy`, `go work sync`.

**Markers.** Module-level files that list every slice carry a marker line; the
snippet is inserted on the line before it and the marker stays:

| File | Marker |
| --- | --- |
| `<name>.go` | `// mmw:slice-field`, `// mmw:slice-wire`, `// mmw:slice-handler` (grpc) |
| `adapters/outbound/events/topics.go` | `// mmw:slice-topic` |
| `adapters/outbound/events/proto.go` | `// mmw:slice-event` |
| `adapters/inbound/mapper/errors.go` | `// mmw:slice-error` |

Keep the markers in hand edits and add new slices before them.
`mmw check markers` tells whether they are all there and well placed. Per-slice files
(`<entity>_wiring.go`, `events/<entity>_events.go`, `mapper/<entity>_errors.go` (a sentinel table
read by `DomainErrorFor`),
`inproc/<entity>_contract_adapter.go`, `testhelpers/<entity>_fake.go`,
`test/contract/<entity>_test.go`) carry the entity-specific code; the module's
error codes live in `errors.proto`.

**Fallback.** A file without its marker is not an error: a hand-written module
without markers gets the slice files, and the "Next" block
prints each snippet it could not insert ("Not wired: add to <file> before
<marker>:") plus the `-t` table to add to the bungen list in `mise.toml`.

**Red until generated.** An `aggregate` or `read-model` slice does not compile
(`postgres/<entity>_*`) until you run `mise run db:migrate:up` and
`mise run generate:boa` in the module. A `gateway` slice compiles at once. Then
`arch:check`, `lint`, `test:unit`. `db:migrate:up` stays runnable while the
module is red: `cmd/migration` takes its schema from `migrations.Schema` and
does not import the module's root package, which imports the postgres adapter.

`dupl` is excluded for `internal/application/query/` in the shared lint
config. Two freshly generated slices of the same shape still trip it elsewhere
(handler, adapter, repository, ...) until they get their real fields.

### `mmw check arch`

Runs all architectural boundary validators (see `pkg/archtest`) and exits non-zero on failure. Used as a pre-commit hook via `mise run arch:check`.

### `mmw check markers [MODULE]`

Tells whether `mmw new slice` can wire an entity into a module: every
`// mmw:slice-*` marker it needs is there and well placed. `MODULE` is a name or
a path (`core`, `modules/core/`, `.`); without it every module is checked.
The expected markers and names come from the snippets `mmw new slice` inserts.

Each marker must:

1. be there once, as a `//` comment alone on its line;
2. sit directly inside `type Module struct` (`slice-field`) or directly inside a function body, before its `return` (the others);
3. see every name its snippet uses (`mount`, `cfg`, …);
4. come before `m` (`slice-wire`) or `names` (`slice-handler`) is handed over: what the slice adds afterwards would be missed.

```
$ mmw check markers
auth: no markers, skipped
modules/core/core.go:125: slice-wire: must come before m is passed to newHTTPServer
modules/core/internal/adapters/outbound/events/proto.go: slice-event: missing
notifications: no markers, skipped
```

A right module prints `core: ok`. It exits non-zero on any problem, and when a
module does not parse. A module without any marker is skipped, unless it is
named on the command line: then it fails.

Known limits: types are not checked (a `mount` with other parameters passes), a
marker moved to another function where its names are visible passes, and so does
a module that lost all its markers, when every module is checked.

### `mmw check files [--fix] [files...]`

Validates each file for:

| Check | Auto-fixable |
|---|---|
| Trailing whitespace on any line | Yes (`--fix`) |
| Missing newline at end of file | Yes (`--fix`) |
| File size > 500 KB | No |

Defaults to all git-tracked files when no arguments are given. `--fix` rewrites files in-place; size violations are never auto-fixed.

### `mmw check format [--fix] [files...]`

Reports any `.go` file whose content differs from what gofumpt would produce. Uses gofumpt as a library — no subprocess. `--fix` rewrites files in-place.

Defaults to all tracked `*.go` files when no arguments are given.

### `mmw check toml [files...]`

Parses each `.toml` file using `go-toml/v2` and reports syntax errors. No subprocess. Defaults to all tracked `*.toml` files.

### `mmw check yaml [files...]`

Runs `yamllint -d relaxed` against each `.yaml`/`.yml` file. Requires `yamllint` on PATH. Defaults to all tracked `*.yaml`/`*.yml` files.

### `mmw check lint [--workspace] [packages...]`

Runs `golangci-lint run` against the specified Go packages. Linting runs at package level (not per-file) so package-scope linters fire correctly. Requires `golangci-lint` on PATH. Defaults to `./...`.

`--workspace` iterates every module declared in `go.work` and lints each in turn. Used by the root `mise run lint` task.

### `mmw check pre-commit [--modified] [--fail-fast]`

Read-only orchestrator that runs all checks in sequence against git-selected files:

```
1. files  — trailing whitespace, EOF newline, size > 500 KB
2. yaml   — YAML syntax (yamllint)
3. toml   — TOML syntax (go-toml/v2)
4. format — gofumpt formatting
5. lint   — golangci-lint (package-level, derived from changed .go files)
```

**File selection:**

| Mode | Files checked |
|---|---|
| default | staged files only (`git diff --cached --diff-filter=ACM`) |
| `--modified` | staged + modified tracked files (for manual runs) |

`--fail-fast` stops after the first checker that reports violations. All other checks still run by default.

This command never modifies files or the git index — use the individual `--fix` commands for that.

**Usage in modules** (via `go tool`):

```toml
# mise.toml
[tasks.pre-commit]
depends = ["arch:check", "buf:lint"]
description = "Pre-commit checks"
run = "go tool mmw check pre-commit --modified"
alias = "pc"
```

```
# go.mod
tool (
    github.com/piprim/mmw/cmd/mmw
)
```

### `mmw workspace tidy`

Runs `go mod tidy` in every module declared in `go.work` (in declaration order), then runs `go work sync` at the workspace root.

Use after adding or removing dependencies in any module to keep all `go.sum` files consistent:

```bash
mmw workspace tidy
```

### `mmw workspace status`

Runs `go mod verify` in every workspace module to check that the module cache matches the expected checksums. Prints `✓ <module>` or `✗ <module>` per module, then runs `go work sync` at the workspace root. Exits non-zero if any module fails verification.

```bash
mmw workspace status
```

### `mmw workspace sync [--all] [module-dir]`

Pins a module's current HEAD commit across all other workspace modules that depend on it.

For a single module:

1. Runs `git rev-parse HEAD` in the module directory to obtain the commit hash.
2. Reads the Go module path from the module's `go.mod`.
3. For every other module in `go.work` whose `go.mod` references that module path, runs `go get <module>@<commit>` followed by `go mod tidy`.
4. Runs `go work sync` at the workspace root.

```bash
mmw workspace sync modules/<name>        # sync that module's HEAD into its dependents
mmw workspace sync --all                 # sync every module in declaration order
```

| Flag | Description |
|---|---|
| `--all` | Sync every module declared in `go.work` in declaration order; the positional argument is ignored |

### `mmw test coverage`

Runs `go test -cover` on the current module and prints a formatted table:

```
┌─────────────────────────────────┬──────────┬──────────────┐
│ Package                         │ Coverage │ Status       │
├─────────────────────────────────┼──────────┼──────────────┤
│ pkg/scaffold                    │ 87.3%    │ Good         │
├─────────────────────────────────┼──────────┼──────────────┤
│ pkg/platform/server             │ 42.1%    │ Partial      │
└─────────────────────────────────┴──────────┴──────────────┘
```

Flags:

| Flag | Default | Description |
|---|---|---|
| `-s`, `--short` | `false` | Pass `-short` to skip integration tests |
| `-r`, `--run` | | Filter test names by regex |
| `-t`, `--timeout` | | Set test timeout (e.g. `2m`) |
| `-m`, `--min` | `0` | Exit 1 if any package falls below this % |

### `mmw db dump -c <url> --config <file> [-o <file>]`

Writes a consistent subset of a database (seed rows, their children and every
row they reference) as a psql script of `COPY` blocks, for example the boot
snapshot of an e2e test container. See
[internal/pkg/dump/README.md](internal/pkg/dump/README.md) for the config file.

| Flag | Default | Description |
|---|---|---|
| `-c`, `--conn` | | Connection string of the database to dump (required) |
| `--config` | | Dump configuration file (required) |
| `-o`, `--output` | stdout | Output file, written atomically |

Integration tests: `go test -tags integration ./internal/pkg/dump/` (Docker, or
`MMW_DUMP_TEST_DSN` pointing at a server where the role can create databases).

### `mmw db enum -c <url> --config <file>`

Turns the rows of lookup tables into [go-enum](https://github.com/abice/go-enum)
source files, one Go package per table, so code can name a row instead of
hardcoding its id. It only reads the database. See
[internal/pkg/enum/README.md](internal/pkg/enum/README.md) for the config file.

| Flag | Default | Description |
|---|---|---|
| `-c`, `--conn` | | Connection string of the database to read (required) |
| `--config` | | Enum configuration file (required) |

Run `go generate` on the output directory afterwards.

### `mmw db enum-doc <file>...`

Rewrites the doc comments of files generated by go-enum so that each constant
shows the comment of its value. `mmw db enum` adds the `go:generate` line that
calls it; there is no need to run it by hand.

### `mmw version`

Prints the version, commit hash, and commit timestamp:

```
v1.2.3 commit=abc1234 built=2026-04-22T10:00:00Z
```

On a dirty working tree the commit hash is suffixed with `*`. When no tag is present the version is `dev`.

The version string is injected at build time via `-ldflags`; commit and timestamp are read from the VCS info embedded by `go build` (Go 1.18+, no extra flags needed). Build and install via mise:

```bash
mise run build    # → ./bin/mmw
mise run install  # → $GOBIN/mmw
```

---

## Agent skill

mmw ships two pieces for coding agents, under `plugin/`:

- the skill `hexago-ddd`: the hexagonal + DDD rules for Go written in a monolith built with mmw;
- a Claude Code `PreToolUse` hook (`hexago-ddd-remind.sh`): the first time in a session that each agent (the main one and every subagent) is about to write a `.go` file in a project whose nearest `go.mod` requires `github.com/piprim/mmw`, it refuses that one write and tells that agent to load the skill. Later writes of that agent pass. It needs `jq`; without it, it stays silent and lets every write through.

Use one route per project, not both. If both are present anyway, for example the plugin installed for the user and a project that carries its own copy, the plugin's hook stays silent and the project's copy speaks.

**(a) As a plugin.** Add a marketplace entry of the `git-subdir` form pointing at `plugin`; the skill then shows as `mmw:hexago-ddd`:

```json
{
  "name": "mmw",
  "description": "Hexagonal + DDD rules for Go monoliths built with mmw (skill hexago-ddd and its reminder hook).",
  "source": { "source": "git-subdir", "url": "https://github.com/piprim/mmw.git", "path": "plugin", "sha": "<mmw commit>" }
}
```

**(b) Copied into the project.** Run these commands from the project root. They copy the skill and the script out of the module cache. `go list` prints nothing until the module is downloaded, so run `go mod download` first. The cache is read-only and drops the executable bit: the commands make the copies writable and the script executable. They remove a previous copy first, because a second `cp -r` would nest the folder inside the old one, and drop `evals/`, which is not part of the skill an agent reads.

```bash
go mod download github.com/piprim/mmw
src=$(go list -m -f '{{.Dir}}' github.com/piprim/mmw)/plugin
chmod -R u+w .claude/skills/hexago-ddd 2>/dev/null; rm -rf .claude/skills/hexago-ddd
mkdir -p .claude/skills .claude/hooks
cp -r "$src/skills/hexago-ddd" .claude/skills/
cp "$src/hooks/hexago-ddd-remind.sh" .claude/hooks/
chmod -R u+w .claude/skills/hexago-ddd .claude/hooks/hexago-ddd-remind.sh
chmod +x .claude/hooks/hexago-ddd-remind.sh
rm -rf .claude/skills/hexago-ddd/evals
```

Register the script in the project's `.claude/settings.json`:

```json
{
  "hooks": {
    "PreToolUse": [
      { "matcher": "Edit|Write",
        "hooks": [ { "type": "command", "command": "\"$CLAUDE_PROJECT_DIR\"/.claude/hooks/hexago-ddd-remind.sh" } ] }
    ]
  }
}
```

Then add one line to the project's agent instructions (`CLAUDE.md` / `AGENTS.md`): before writing or changing a Go file of the monolith or its modules, load the `hexago-ddd` skill.

---

## LLM policy

This project is in part assisted by LLMs.
