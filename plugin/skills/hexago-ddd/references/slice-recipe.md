# Slice recipe

How to turn what `mmw new slice` renders into a real slice, inside-out. Each
step names the files, what the command already produced, and what is yours
to write. The rules are in `SKILL.md`; this file shows the code. The rendered
slice is the source of truth: open it beside each step.

Skeletons come from generated modules, shortened: `// …` marks elided code,
import blocks are left out. Exemplars: `facture` (shape `aggregate`) and
`avoir` (shape `read-model`) in module `facturation`, with a database; `sms`
(shape `gateway`) in module `messagerie`, without one. `<module>`,
`<entity>` (lower case) and `<Entity>` (Pascal case) stand for yours; paths
are relative to `modules/<module>/` unless they start with `contracts/`.

## Contents

1. Contract
2. Domain
3. Secondary port
4. Use case
5. Primary port and service
6. Fakes
7. Outbound adapter
8. Inbound adapter
9. Wiring
10. Write-side additions
11. Checklist
12. Gateway slice

**What the command renders.** Every file of the slice, wired at the markers,
built around one placeholder column: `label`, with a `Label` value object
(non-empty, at most 200 runes) and `ErrInvalidLabel`. An `aggregate` gets
`Get<Entity>` and `Delete<Entity>`, a `read-model` `Get<Entity>`, a `gateway`
`Send<Entity>`. Your work is mostly replacing `label` with the real fields,
then adding the use cases the request asks for. A database slice does not
compile until the user has run `db:migrate:up` and `generate:boa` ("Database
tasks" in `SKILL.md`): write the migration first (step 1), then hand both
tasks over and carry on with the layers that do not need the model.

**Variants.** `database=false` (no `internal/infra/persistence/`): only the
`gateway` shape; no repository, unit of work or outbox. `grpc=false` (no
`cmd/<module>/`): no `internal/adapters/inbound/connect/` and no HTTP server
in `<module>.go`; the slice is reached in-process only. Each step says where
a variant differs.

## 1. Contract

Rendered: `contracts/proto/<module>/v1/<entity>.proto`. Module-wide, from
`mmw new module`: `contracts/proto/<module>/v1/errors.proto`.

```proto
service FactureService {
  rpc GetFacture(GetFactureRequest) returns (GetFactureResponse);
  rpc DeleteFacture(DeleteFactureRequest) returns (DeleteFactureResponse);
}

message Facture {
  int64 id = 1;
  string label = 2;   // placeholder
  google.protobuf.Timestamp created_at = 3;
  google.protobuf.Timestamp updated_at = 4;
}

message FactureDeletedEvent {
  option (options.v1.topic) = "facturation.facture.deleted.v1";
  string facture_id = 1;
  // …
}

// errors.proto: one enum per module, the union of what its slices raise
enum FacturationErrorCode {
  FACTURATION_ERROR_CODE_UNSPECIFIED = 0;
  FACTURATION_ERROR_CODE_NOT_FOUND = 1;
  FACTURATION_ERROR_CODE_INVALID_ID = 2;
  FACTURATION_ERROR_CODE_INVALID_LABEL = 3;
  FACTURATION_ERROR_CODE_GATEWAY_UNAVAILABLE = 4;
}
```

Yours:

- The real fields in the entity message; a nullable column becomes an
  `optional` scalar. Never expose a secret or an opaque blob.
- The RPCs the request needs, with their request and response messages.
- A new code at the end of the enum, next free number, for each new sentinel
  error. Existing numbers are wire contract: never renumber or reuse one.
  `NOT_FOUND` and `INVALID_ID` already serve every slice.
- An event is a message with `option (options.v1.topic)`; enums follow
  "Proto enums" in `SKILL.md`.

Then run `mise run generate:buf` from the **repository root**: it refreshes
`contracts/go/network/<module>/v1` (messages, Connect stubs) and
`contracts/go/application/<module>` (`ErrorCode…` and `Topic…` constants, the
service interface). The module's own `generate:buf` uses
`contracts/buf.gen.<module>.yaml`, which emits only `contracts/go/network`.

The table: the rendered migration
`internal/infra/persistence/migrations/scripts/<timestamp>_create-<entity>.sql`
(and a `_seed-<entity>.sql` beside it) creates `<module>.<entity>` with `id`,
`label`, `created_at`, `updated_at`. Write the real columns and `CHECK`
constraints there before the user migrates; on an existing table
(`create-table=false`), read its definition instead.

## 2. Domain

Rendered: `internal/domain/<entity>/` with `<entity>.go`, `errors.go`,
`value_objects.go` and tests; `aggregate` adds `snapshot.go` and `events.go`.
A new domain is always a new package ("One package per domain" in
`SKILL.md`).

```go
// <entity>.go: the identifier, both database shapes
type ID int64
func ParseID(id int64) (ID, error) // id <= 0 → ErrInvalidID; plus Int64() and String()

// aggregate (facture.go): private fields, getters, events
type Facture struct {
	id        ID
	label     Label // placeholder
	createdAt time.Time
	updatedAt time.Time
	events    []domain.Event
}

// read model (avoir.go): exported fields typed with value objects, nothing more
type Avoir struct {
	ID        ID
	Label     Label // placeholder
	CreatedAt time.Time
	UpdatedAt time.Time
}

// value_objects.go: the shape of every value object
// LabelMaxLen mirrors the CHECK constraint of facturation.facture.label.
const LabelMaxLen = 200

type Label struct {
	value string
}

func NewLabel(s string) (Label, error) {
	if s == "" || utf8.RuneCountInString(s) > LabelMaxLen {
		return Label{}, ErrInvalidLabel
	}

	return Label{value: s}, nil
}

func ReconstituteLabel(s string) Label { return Label{value: s} }
func (l Label) String() string         { return l.value }
```

`errors.go` holds `ErrInvalidID`, `ErrNotFound` and `ErrInvalidLabel` as
`errors.New` sentinels.

Yours: list the value objects first ("Value objects are not optional" in
`SKILL.md`), write each like `Label` with its sentinel in `errors.go`, then
type the entity's fields with them. Without a `label` column, delete `Label`,
`ErrInvalidLabel` and its mapper entry (step 8). A value object a second
domain needs moves to `internal/domain/vo/`. An aggregate's snapshot follows
its fields (step 10). Tests: a table of accepted and rejected inputs per
constructor, one `t.Run` per row.

## 3. Secondary port

Rendered: `internal/application/ports/<entity>_repository.go` (database
shapes; `gateway`: step 12). Module-wide: `uow.go` (`UnitOfWork`),
`events.go` (`EventDispatcher`), `publisher.go` (`EventPublisher`);
`database=false` keeps only `publisher.go`.

```go
type FactureRepository interface {
	// FactureFindByID retrieves a facture by its integer primary key.
	// Returns facture.ErrNotFound if no row matches.
	FactureFindByID(ctx context.Context, id facture.ID) (*facture.Facture, error)

	// FactureDelete removes a facture.
	// Returns facture.ErrNotFound if no row matches.
	FactureDelete(ctx context.Context, id facture.ID) error

	Health(ctx context.Context) (any, error)
}
```

A `read-model` port has `AvoirFindByID` and `Health`.

Yours: one method per storage need of the new use cases, prefixed with the
entity (`FactureSave`), domain types only ("Two stricter import rules" in
`SKILL.md`). Document on each method the domain error it returns: every
implementation, fake included, must honour it.

## 4. Use case

Rendered: `internal/application/query/<entity>.go` (database shapes),
`command/<entity>_delete.go` (`aggregate`, step 10),
`command/<entity>_send.go` (`gateway`, step 12).

```go
type GetFactureQuery struct {
	repository ports.FactureRepository
}

func (q *GetFactureQuery) Execute(ctx context.Context, id int64) (*facture.Facture, error) {
	factureID, err := facture.ParseID(id)
	if err != nil {
		return nil, eris.Wrap(err, "invalid facture ID")
	}

	a, err := q.repository.FactureFindByID(ctx, factureID)
	if err != nil {
		return nil, eris.Wrap(err, "finding facture")
	}

	return a, nil
}
```

Primitives are parsed into domain types first; only domain types reach the
port. The local is `a`, never `facture`, which would hide the package. The
generated query reads no user because a row has no owner; one acting for a
user starts with `authctx.UserIDFromContext` ("Authentication" in
`SKILL.md`).

Yours: one query type per read in `query/<entity>.go`, one command per file
in `command/<entity>_<verb>.go`, each with its `New…` constructor. Tests in
`query_test` / `command_test`, wired with the fakes of step 6.

## 5. Primary port and service

Rendered: `internal/application/<entity>.go`.

```go
// It returns the aggregate directly: a DTO would only duplicate its getters.
type FactureService interface {
	GetFacture(ctx context.Context, id int64) (*facture.Facture, error)
	DeleteFacture(ctx context.Context, id int64) error
	Health(ctx context.Context) (any, error)
}

func NewFactureAppService(
	repository ports.FactureRepository,
	unitOfWork ports.UnitOfWork,
	eventDispatcher ports.EventDispatcher,
) FactureService {
	return &FactureAppService{
		repository: repository,
		getQuery:   query.NewGetFactureQuery(repository),
		deleteCmd:  command.NewDeleteFactureCommand(repository, unitOfWork, eventDispatcher),
	}
}

// each method delegates: s.getQuery.Execute(ctx, id), error wrapped with fmt.Errorf("get facture: %w", err)
```

A `read-model` service takes the repository only:
`NewAvoirAppService(repository ports.AvoirRepository)`.

Yours: per new use case, one interface method, one field built in the
constructor, one delegating method. No logic here. `application/dto/` only
when a response must flatten or hide something ("DTOs are optional" in
`SKILL.md`).

## 6. Fakes

Rendered: `internal/testhelpers/<entity>_fake.go`. Module-wide: `fakes.go`
(`PassthroughUoW`, `NoopEventDispatcher`, `RecordingEventDispatcher`,
`RecordingEventPublisher`) and `auth.go` (`TestUser`, `AuthedCtx()`).

```go
// InMemoryFactureRepo is a map-backed ports.FactureRepository, guarded by a mutex.
func (r *InMemoryFactureRepo) Seed(a *facture.Facture) { /* … */ }

func (r *InMemoryFactureRepo) FactureFindByID(_ context.Context, id facture.ID) (*facture.Facture, error) {
	// … lock, look up; absent → facture.ErrNotFound, the error the port documents
}

func NewTestFactureService(
	t *testing.T,
) (application.FactureService, *InMemoryFactureRepo, *RecordingEventDispatcher) {
	t.Helper()
	repo := NewInMemoryFactureRepo()
	dispatcher := &RecordingEventDispatcher{}
	svc := application.NewFactureAppService(repo, PassthroughUoW{}, dispatcher)

	return svc, repo, dispatcher
}
```

A `read-model` factory returns `(application.AvoirService, *InMemoryAvoirRepo)`.

Yours: every new port method on the fake, with the errors the port
documents; any new service argument in `NewTest<Entity>Service`. Tests seed
with `facture.Reconstitute(&facture.Snapshot{…})` or a literal `&avoir.Avoir{…}`.

## 7. Outbound adapter

Database shapes only. Rendered in
`internal/adapters/outbound/persistence/postgres/`: `<entity>_row.go`,
`<entity>_repository.go`, `<entity>_row_test.go`, and
`<entity>_repository_test.go` behind `//go:build integration`. The model
`boamodel.<Module><Entity>` comes from `generate:boa`; `mmw new slice`
already added the table to its `-t` list.

```go
// <entity>_row.go: the only place that knows column names and nullability
var factureColumns = func() []string {
	c := boamodel.Columns.FacturationFacture

	return []string{c.ID, c.Label, c.CreatedAt, c.UpdatedAt}
}()

// aggregate: model → Snapshot (facture.Reconstitute builds the aggregate);
// factureToModel(snap *facture.Snapshot) goes the other way, for writes
func factureFromModel(m *boamodel.FacturationFacture) facture.Snapshot {
	return facture.Snapshot{ID: m.ID, Label: m.Label, CreatedAt: m.CreatedAt, UpdatedAt: m.UpdatedAt}
}

// read model: value objects reconstituted here
func avoirFromModel(m *boamodel.FacturationAvoir) *avoir.Avoir {
	return &avoir.Avoir{ID: avoir.ID(m.ID), Label: avoir.ReconstituteLabel(m.Label) /* … */}
}

// <entity>_repository.go
var _ ports.FactureRepository = (*PostgresFactureRepository)(nil)

func NewPostgresFactureRepository(uow *pfuow.UnitOfWork) *PostgresFactureRepository {
	return &PostgresFactureRepository{
		boa: boa.New(nil, boa.WithExecutorResolver(func(ctx context.Context) boa.DBExecutor {
			return uow.Executor(ctx)
		})),
	}
}

func (r *PostgresFactureRepository) FactureFindByID(ctx context.Context, id facture.ID) (*facture.Facture, error) {
	m := boamodel.FacturationFacture{ID: id.Int64()}

	err := r.boa.NewSelect().Model(&m).Column(factureColumns...).WherePK().Scan(ctx)
	if err != nil {
		if errors.Is(err, pgx.ErrNoRows) {
			return nil, facture.ErrNotFound
		}

		return nil, eris.Wrap(err, "querying facture")
	}

	snap := factureFromModel(&m)

	return facture.Reconstitute(&snap), nil
}
// FactureDelete: NewDelete().Model(&m).WherePK(); RowsAffected() == 0 → facture.ErrNotFound
```

Yours:

- The real columns in `<entity>Columns` and each field mapped in
  `<entity>FromModel` (and `<entity>ToModel`). A nullable column is a
  `presence.Of[T]` in the model: read it with `Get()` (value, present) or
  `Ptr()`. Columns that form one value object meet in one `Reconstitute…`
  call here, never `New…`.
- New methods on boa for anything shaped like the table. Filters name columns
  through `boamodel.Q` (`Where("? = ?", boamodel.Q.FacturationFacture.ID, …)`),
  never a string literal.
- A filter that decides which rows exist at all (a soft-delete flag, for
  instance) must be in the repository query, because a use case that forgets
  it would show deleted rows. It is not a business rule. On a nullable flag,
  write it null-safe, because `= false` drops the `NULL` rows:
  `Where("? IS NOT TRUE", boamodel.Q.<Model>.Deleted)`.
- A select that fits no model (aggregates, a CTE, several tables): a named
  query in `dao/sqlc/query.sql`, then hand `db:schema:dump` and
  `generate:sqlc` to the user. Keep the unit of work in a `uow` field, call
  `sqlc.New(r.uow.Executor(ctx)).<Query>(ctx, …)` per call, map its row type
  in `<entity>_row.go`.
- Every mapped field covered in `<entity>_row_test.go`.

## 8. Inbound adapter

Rendered in `internal/adapters/inbound/`: `mapper/<entity>.go` (database
shapes), `mapper/<entity>_errors.go`, `inproc/<entity>_contract_adapter.go`,
`connect/<entity>_handler.go` (grpc). Module-wide: `mapper/errors.go`
(`DomainErrorFor`) and `connect/errors.go` (`domainConnectCodeMap`,
`connectErrorFrom`; grpc).

```go
// mapper/<entity>.go: value objects flattened to primitives at the edge
func FactureToProto(a *facture.Facture) *facturationv1.Facture {
	return &facturationv1.Facture{
		Id:        a.ID().Int64(),
		Label:     a.Label().String(),
		CreatedAt: timestamppb.New(a.CreatedAt()),
		UpdatedAt: timestamppb.New(a.UpdatedAt()),
	}
}

// mapper/<entity>_errors.go: one entry per sentinel, read by DomainErrorFor
var factureErrorCodes = map[error]facturationv1.FacturationErrorCode{
	facture.ErrNotFound:     facturationdef.ErrorCodeNotFound,
	facture.ErrInvalidID:    facturationdef.ErrorCodeInvalidID,
	facture.ErrInvalidLabel: facturationdef.ErrorCodeInvalidLabel,
}

// connect/<entity>_handler.go: translate, delegate, map the error
func (h *FactureHandler) GetFacture(
	ctx context.Context, req *connect.Request[facturationv1.GetFactureRequest],
) (*connect.Response[facturationv1.GetFactureResponse], error) {
	a, err := h.service.GetFacture(ctx, req.Msg.GetId())
	if err != nil {
		return nil, connectErrorFrom(err)
	}

	return connect.NewResponse(&facturationv1.GetFactureResponse{Facture: mapper.FactureToProto(a)}), nil
}
```

`inproc.FactureContractAdapter` has the same methods on the plain messages
and wraps errors with `mapper.DomainErrorFor(err)` instead of
`connectErrorFrom`.

`domainConnectCodeMap` in `connect/errors.go` maps each contract code:

| Kind of error | Connect code |
| --- | --- |
| Invalid input | `connect.CodeInvalidArgument` |
| Not found | `connect.CodeNotFound` |
| Already exists | `connect.CodeAlreadyExists` |
| A rule or the current state refuses the operation | `connect.CodeFailedPrecondition` |
| An external provider fails | `connect.CodeUnavailable` |

Yours:

- The real fields in `<Entity>ToProto`.
- Each new sentinel in `<entity>ErrorCodes`, its code in
  `domainConnectCodeMap` ("Errors" in `SKILL.md`). With `grpc=false` there
  is no `connect/errors.go`: the mapper table is the last registration.
- Each new RPC in the handler **and** the contract adapter ("Growing a
  service" in `SKILL.md`); with `grpc=false`, the contract adapter only.
- Tests: `connect/<entity>_handler_test.go` wires
  `testhelpers.NewTest<Entity>Service` and asserts the Connect code and the
  `commonv1.DomainError` detail; `test/contract/<entity>_test.go` drives the
  contract adapter.
- A consumer of another module's events goes in `inbound/events/` (added by
  hand), registered on the router of `newEventRouter` in `<module>.go`.

## 9. Wiring

Rendered: `<entity>_wiring.go` at the module root, and lines before the
markers ("Markers" in `SKILL.md`): every shape fills `// mmw:slice-field`,
`// mmw:slice-wire` and `// mmw:slice-error`, plus `// mmw:slice-handler` with
gRPC (absent with `grpc=false`); `aggregate` and `gateway` also fill
`// mmw:slice-topic` and `// mmw:slice-event`, which a `read-model` (no events)
leaves untouched.

```go
// <entity>_wiring.go (aggregate): repository and dispatcher share one unit of work
func newFactureService(_ *config.Config, infra Infrastructure) application.FactureService {
	uow := pfuow.New(infra.DBPool)
	repo := postgres.NewPostgresFactureRepository(uow)
	dispatcher := events.NewPostgresOutboxDispatcher(uow)

	return application.NewFactureAppService(repo, uow, dispatcher)
}

// the in-process API other modules call
func (m *Module) FactureService() facturationdef.FactureService {
	return inproc.NewFactureContractAdapter(m.facture)
}

// <module>.go, inserted before the markers
	facture application.FactureService // before // mmw:slice-field
	m.facture = newFactureService(cfg, infra) // before // mmw:slice-wire
	// in newHTTPServer (grpc), before // mmw:slice-handler:
	mount(facturationv1connect.NewFactureServiceHandler(
		connecthandler.NewFactureHandler(m.facture), interceptors))
	health["facture"] = m.facture.Health
	names = append(names, facturationv1connect.FactureServiceName)
```

A `read-model` builds `postgres.NewPostgresAvoirRepository(pfuow.New(infra.DBPool))`
and no dispatcher.

Yours: usually nothing. A new service argument is built in
`new<Entity>Service`, configuration read from `cfg`. If the command printed
"Not wired" snippets (a module without markers), paste each where it says.

## 10. Write-side additions

When the slice changes state: `aggregate` only (promote a read model first,
"Decide the shape first" in `SKILL.md`).

**Constructor and mutators.** The rendered aggregate has no `New`: add it
with the create use case, shaped like `New` in `internal/domain/sms/sms.go`.
Each state change is a method named after the intent:

```go
// an illustrative mutator
func (a *Facture) Rename(label Label, userID uuid.UUID) error {
	// … check the rule; return a sentinel of errors.go if it refuses
	a.label = label
	a.updatedAt = time.Now()
	a.addEvent(a.newRenamedEvent(userID))

	return nil
}
```

**Snapshot.** `snapshot.go` holds `Snapshot` (exported primitives, no
tags), `(a *Facture) Snapshot()` and `Reconstitute(snap *Snapshot)`, which uses
`Reconstitute…` for each value object. A new field goes in all three, then
in `factureFromModel` and `factureToModel`.

**Command.** The model is the rendered `command/<entity>_delete.go`:

```go
func (c *DeleteFactureCommand) Execute(ctx context.Context, id int64) error {
	userID, err := authctx.UserIDFromContext(ctx)
	// … wrap and return
	factureID, err := facture.ParseID(id) // input validated before the transaction
	// … wrap and return

	err = c.unitOfWork.WithTransaction(ctx, func(txCtx context.Context) error {
		a, err := c.repository.FactureFindByID(txCtx, factureID)
		// …
		a.Delete(userID) // records the Deleted event
		if err := c.repository.FactureDelete(txCtx, factureID); err != nil { /* wrap, return */ }
		if err := c.eventDispatcher.Dispatch(txCtx, a.Events()); err != nil { /* wrap, return */ }
		a.ClearEvents()

		return nil
	})

	return eris.Wrap(err, "uow execution failed")
}
```

A create or update command has the same shape, the repository call being a
`FactureSave`-style method that writes `factureToModel(&snap)` with boa's
`NewInsert()` or `NewUpdate()`.

**Events.** In the domain's `events.go`: a constant
(`EventTypeDeleted = "facture.deleted"`), a struct embedding `domain.BaseEvent` whose
`EventType()` returns it, and an unexported `new…Event` method that fills
the base from the aggregate. Then the proto message with its topic (step 1), and
`adapters/outbound/events/<entity>_events.go`:

```go
const (
	factureEventType = facture.EventTypeDeleted
	factureTopic     = facturationdef.TopicFactureDeleted
)

func factureToProto(event domain.Event) protoreflect.ProtoMessage {
	e, ok := event.(*facture.Deleted)
	if !ok {
		return nil
	}
	// … fill a &facturationv1.FactureDeletedEvent{} from e
}
```

`topics.go` holds `m[factureEventType] = factureTopic`, `proto.go` calls
`factureToProto`, each before its marker. A second event adds a constant
pair and its `m[…]` line, and turns `factureToProto` into a type switch. An
event type with no topic makes `Dispatch` fail, on purpose.

**Schema.** A column change is a new goose migration in
`internal/infra/persistence/migrations/scripts/`, named and laid out
(`-- +goose Up` / `-- +goose Down`) like the rendered ones; then hand
`db:migrate:up` and `generate:boa` to the user.

## 11. Checklist

- [ ] Table and its `CHECK` constraints read, or written in the migration
- [ ] Proto fields, RPCs, error codes, events; root `generate:buf` run
- [ ] Value objects listed, each with `New…`, `Reconstitute…` and a sentinel
- [ ] Entity typed with value objects; placeholder `Label` replaced or kept on purpose
- [ ] Port methods prefixed with the entity, errors documented
- [ ] Use cases parse primitives into domain types first
- [ ] Service interface, constructor, delegation
- [ ] Fake implements every port method; `NewTest<Entity>Service` updated
- [ ] Column list and model mapping, row test; no SQL or column literal in Go
- [ ] New sentinels in `<entity>ErrorCodes`, `errors.proto` and `domainConnectCodeMap` (grpc)
- [ ] New RPCs in the handler (grpc) and the contract adapter
- [ ] Database tasks handed to the user
- [ ] Done gate of `SKILL.md` passed, output shown

## 12. Gateway slice

A `gateway` slice sends to an external provider and stores nothing. It is the
only shape of a module without a database; in a module with one it still
publishes on the bus, not through the outbox.

What differs from the steps above:

- Domain: `internal/domain/<entity>/` has `<entity>.go` with `New` and no
  `ID`, `events.go`, `errors.go` (with `ErrGatewayUnavailable`),
  `value_objects.go`; no snapshot.
- Port: `ports/<entity>_gateway.go` instead of a repository.
- Adapter: `adapters/outbound/gateway/<entity>_gateway.go`, plus the
  module's `events/bus_publisher.go`; configuration in
  `internal/infra/config/config.go` (type `Gateway` with `URL` and `Token`,
  the token from `GATEWAY_TOKEN`).
- No `mapper/<entity>.go`: the RPC returns nothing but an error.

```go
// domain/sms/sms.go
func New(label Label) *Sms
func (a *Sms) MarkSent(userID uuid.UUID) // records Sent once the provider accepted

// ports/sms_gateway.go
type SmsGateway interface {
	SmsSend(ctx context.Context, a *sms.Sms) error // sms.ErrGatewayUnavailable on failure
	Health(ctx context.Context) (any, error)
}

// application/sms.go
func NewSmsAppService(gateway ports.SmsGateway, publisher ports.EventPublisher) SmsService

// adapters/outbound/gateway/sms_gateway.go: POST JSON, non-2xx → ErrGatewayUnavailable
func NewHTTPSmsGateway(url, token string) *HTTPSmsGateway

// testhelpers/sms_fake.go: FakeSmsGateway records Sent; set Err to make it fail
func NewTestSmsService(t *testing.T) (application.SmsService, *FakeSmsGateway, *RecordingEventPublisher)

// command/sms_send.go: no transaction
func (c *SendSmsCommand) Execute(ctx context.Context, label string) error {
	userID, err := authctx.UserIDFromContext(ctx)
	// …
	lbl, err := sms.NewLabel(label)
	// …
	a := sms.New(lbl)
	if err := c.gateway.SmsSend(ctx, a); err != nil { /* wrap, return */ }
	a.MarkSent(userID) // only after the provider accepted
	if err := c.publisher.Publish(ctx, a.Events()); err != nil { /* wrap, return */ }
	a.ClearEvents()

	return nil
}
```

The wiring builds `gateway.NewHTTPSmsGateway(cfg.Gateway.URL, cfg.Gateway.Token)`
and `events.NewBusPublisher(infra.EventBus)`.

Yours: the real message fields (value objects, `Send<Entity>Request`, and the
request body in `<entity>_gateway.go`, a placeholder to shape to the
provider's API). `ErrGatewayUnavailable` is already mapped to
`GATEWAY_UNAVAILABLE` and `connect.CodeUnavailable`. Delivery is
at-most-once ("Unit of work, transactions, outbox" in `SKILL.md`), even in a
module with a database. An event that must never be lost needs the outbox: a
database, an `EventDispatcher` and a command that dispatches inside
`WithTransaction` (step 10), which the rendered gateway slice does not do.
