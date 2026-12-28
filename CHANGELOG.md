# Changelog

All notable changes to this module are recorded here. The format follows
[Keep a Changelog](https://keepachangelog.com/en/1.1.0/), and the module
uses [semantic versioning](https://semver.org/). Before v1.0.0, a minor
release may break the API; every break is listed under **Breaking**.

## [Unreleased]

### Added

- `WithShardKey` option for `NewCommandBus`, which now takes options: it
  sets the key a bus routes commands on, in place of `AggregateID()`. An
  application whose `StreamNamer` adds a tenant from the context can route
  on the tenant and the aggregate, so one tenant's commands no longer wait
  behind another tenant's on the same shard. Existing calls to
  `NewCommandBus` are unchanged.
- `BackwardReader`, an optional interface for a `GlobalReader` that can
  also read its global log newest first, with `ReadAllBackwards`, and
  `eventsourcingtest.BackwardReaderAcceptanceTest` to check one.
- The memory, `postgres`, `sqlite` and `kurrentdb` event stores implement
  `BackwardReader`. In Postgres and SQLite the read is one
  `ORDER BY id DESC` query with the filters in SQL.

### Fixed

- `projection`: a projection with a `Version` that starts without a
  checkpoint now runs `Reset` before its first event, as the documentation
  said. It used to replay the log onto whatever its read model held, after
  a change of `Name` or when the checkpoints were lost, which counts events
  twice in a handler that cannot apply one twice. The first start of a new
  projection therefore runs `Reset` once and logs a rebuild, and a `Reset`
  that fails stalls it there instead of at the first rebuild. Do not give a
  new `Name` the `Reset` of a read model another projection still writes. A
  projection without a `Version` is unchanged.
- `sqlite`: `EventStore.Save` and the `ProjectionStore` transactions
  (`Declare`, `Commit`, `Reset`, `FailRebuild`, `FinishReplay`,
  `RequestReplay`) now write before they read. They used to read first,
  which is safe only where a transaction begins with the write lock, as
  with `Open`. With another driver, such as one for a remote libSQL
  server, SQLite answered "database is locked" whenever another connection
  wrote at the same moment: the command failed, or the projection segment
  stalled. Nothing changes for a database from `Open`. The package
  documentation now describes using another driver.
- `dashboard`: the events view failed on KurrentDB with `InvalidPosition`
  (#300). It read from the head minus the page size, but a KurrentDB
  position is a byte offset, so that usually fell in the middle of a
  record. The view now reads newest first with `BackwardReader` when the
  store implements it, and uses the old window only for stores without it.

## [0.6.0] - 2026-11-20

### Breaking

- `AppendResult.Successful` is removed. It duplicated the error: stores set
  it to false next to a non-nil error and to true when nothing was saved,
  so it never told a caller more than `err == nil` does. Check the error
  instead; `StreamID`, `NextExpectedVersion` and `GlobalPosition` stay.
- `automation`: `Definition.TodoList` is now the list itself, a
  `TodoList[T]` (anything with `Claim(ctx, ClaimRequest) ([]T, error)`),
  and the projection that keeps it moves to `Definition.Projection`. The
  `Claim` field and `ClaimFunc[T]` are removed; a todo list now implements
  `TodoList[T]` itself: `Definition{TodoList: todoRunner, Claim: list.Claim}`
  becomes `Definition{TodoList: list, Projection: todoRunner}`.
- `automation`: `Claim` takes a `ClaimRequest{Segments, MaxPerKey, Lease}`
  instead of `(max, lease)`. Existing claim queries change their two
  parameters and are otherwise unaffected; `Segments` is empty for an
  unsegmented list. `automationtest.ClaimAcceptanceTest` and its
  `TodoList` interface follow.
- `automation`: `Definition.Interval` is `PollInterval` and
  `DefaultInterval` is `DefaultPollInterval`, as projection's.
- `automation`: `Automation[T]` is `Runner[T]` and `New` is `NewRunner`,
  as projection's. No aliases are kept.
- `automation`: `Definition.Chain` is removed. To continue the chain of
  the event an item comes from, set it in `Work` with
  `eventsourcing.WithCorrelationID` and `WithCausationID` before sending
  the command. Work still starts each item with no chain.
- `automation`: `Definition.Store` is required with `TodoList`;
  `NewRunner` panics without one. The store decides how far leases and
  pauses reach, so it is chosen in `main` as the projection store is:
  `memory.NewAutomationStore()` for one process, or the sqlite or
  postgres `AutomationStore` when instances share a database.
- `automation`: `Work`'s context now carries the item lease as its
  deadline. Work that outlives its lease is cancelled instead of running
  on while another instance may re-claim the item, and an item whose
  lease expired before its work started is skipped and counted as failed
  (in `Status.Failed`, with `LastError` "lease expired before work
  started") instead of run late.
- `automation`: `Scheduler.Drained` returns `(time.Time, error)`: the time
  the segment becomes eligible again when its batch deferred, or the zero
  time. `Summary.NextEligible` reports that time when it is set. A custom
  scheduler that applies no pause of its own returns `time.Time{}`.

### Added

- `slicetest`: a test kit for application code, one fixture per kind of
  slice. `Command` seeds a memory event store, handles one command and
  compares the recorded events (`Then`, `ThenRejected`, `ThenRejectedWith`,
  `ThenError`, and `Expect(wantErr, events...)` for table tests, with
  `ErrRejected` for any business-rule rejection); `View` runs a projection
  on memory stores, feeds it events as real envelopes and waits until it
  is live; `NewScenario` builds a `Scenario` with a memory event store,
  projection store, automation store and command bus, so a test follows a
  slice across the model: `Given` events, `Run` the automations until
  nothing changes, `Then` the events that resulted. Every fixture has
  stores of its own, so table rows can run in parallel. `IgnoreFields`
  excludes runtime-set fields from comparisons; `RecordingDispatcher`
  stands in for the command bus.
- `automation` segments: a list that implements `Segmented` (returning
  `Shards(n)` for fixed hash buckets written with `ShardKey`, or `Query`
  for segments discovered from the work) is leased one segment per
  instance at a time through a `Store`, with round-robin fairness
  across `Segment.Group` before segments, idle release with a churn
  guard, and work-conserving rotation under contention. A segmented list
  implements `ClaimSegments`, which claims all held segments in one call
  and returns the items grouped per segment. `Definition.MaxSegments` caps
  the segments an instance holds. `NewRunner` logs once which capabilities
  it found on the list.
- `automation.Scheduler`: the pluggable half of an automation (discovery,
  ownership, per-segment limits, pauses). `Definition.Scheduler` replaces
  the default claim-based scheduling with another source of keyed work.
  Batches run on their own, so one slow segment does not hold up the
  others: `Next`, `Done` and `Drained` (a segment's batch has finished)
  are called concurrently. The interface may still change before v1.0.
- `automation.Deferred` / `DeferredError`: a Work result that pauses the
  item's segment until a time for every instance without counting a
  failure, for a 429 with Retry-After.
- `automation.Definition.Concurrency` runs items of one segment in
  parallel; `Definition.OrderingKey` keeps items of one chain (an order,
  an aggregate) one at a time in claim order within that parallelism, and
  parks the chain for the rest of the batch when an item fails.
- `automation.Runner.RunOnce` works until nothing is eligible, releases
  every segment and returns a `Summary`, for automations started by a
  timer.
- `automation.Status.Deferred` counts deferrals; they are not failures.
- `memory.AutomationStore`, `sqlite.AutomationStore` and
  `postgres.AutomationStore` implement `automation.Store`: the memory one
  for one process, the SQL ones on the new `automation_segments`,
  `automation_controls` and `automation_instances` tables, so that
  instances sharing a database divide an automation's segments between
  them and share its pause and statuses. `Schema` creates all three;
  apply it again when upgrading, or add them to your own migrations.
- `automationtest.StoreAcceptanceTest` checks an `automation.Store`
  against its contract; all three stores run it.
- `telemetry`: `WithWorkTelemetry` traces and times an automation's work
  per item, `WithAutomationStoreTelemetry` counts segment acquisitions,
  grants and lost leases and traces pausing, and `ObserveAutomation`
  reports a runner's phase and items worked, as `ObserveProjection` does
  for projections.
- `automation` pause and status: `Store.SetPaused` pauses an automation
  for every instance (the new `Paused` phase; running items finish, and
  `RunOnce` returns at once). Every runner publishes its `Status`, which
  now carries `Owner` and `Age`, with `Store.SaveStatus`;
  `Store.LoadStatuses` and `Store.LoadSegments` read the instances and
  segments back, as `projection.Store.LoadStatuses` does for projections.
  The SQL stores keep these in the new `automation_controls` and
  `automation_instances` tables.
- `dashboard.WithAutomations` shows automations as their instances
  publish them, wherever they run, and `dashboard.WithPause` adds a pause
  and a resume button to each.

### Changed

- `automation.Phase.String` returns `Phase(n)` for a phase it does not
  know, instead of `unknown`.
- `automation.Status.LastError` of a failed claim starts with `schedule:`
  (`schedule: claim: ...`) instead of `claim:`, now that the claim runs
  inside the scheduler.
- `telemetry` leaves a span's status unset when the operation succeeds,
  where it set it to `Ok`, as the OpenTelemetry Trace API asks of
  instrumentation; `Ok` is for the application to set. A failed
  operation still sets `Error`. A command rejection, a skipped event and
  a deferred automation item are not failures and leave the status unset
  too. A trace backend that filtered on status `Ok` sees `Unset` instead.

### Fixed

- `automation`: `Summary.NextEligible` reported the time `Work` asked for
  in `Deferred`, not the pause the scheduler applied, which is at least
  the end of the batch's item leases, and a lease from now for a zero or
  past deferral. A cron caller using `RunOnce` could come back before the
  segment was claimable, and a zero deferral left `NextEligible` empty
  while the list was paused. `Scheduler.Drained` now returns the
  effective pause and the summary reports that, for segmented and
  unsegmented lists alike (#262).
- `automation`: a failed `Store.Release` in the default scheduler left
  its state wrong in two ways. When giving back an idle segment failed,
  the segments with work had already been marked busy for batches that
  the error then dropped, so they were renewed forever and never claimed
  for or rotated out again while the runner reported `Idle`; they are now
  marked busy only once the batches are certain to be handed out. When
  the release at the end of a deferred batch failed, the pause the batch
  asked for was lost; it is now written with `Store.Defer`, as for a lost
  lease.
- `automation`: when the default scheduler's `Close` failed to give back
  its segments, every pause a deferred batch had asked for was dropped
  with them, so another instance could claim those segments at once. The
  pauses are now written with `Store.Defer`, as when the release at the
  end of a deferred batch fails (#278).
- An automation's published status was late or missing when it mattered.
  A phase change was only published at the top of the next round, so
  after a pause each instance showed its old phase for up to two poll
  intervals; a stalled instance dropped out of `Store.LoadStatuses`
  during the outage, since its status was live for three poll intervals
  while the backoff sleeps up to 30 seconds; and a stopped instance kept
  showing its last phase until that expired. `Run` now publishes a phase
  before it waits or backs off, publishes a stalled status with a ttl
  that covers the sleep, and withdraws its status when it stops: a
  `SaveStatus` with a ttl of 0 (#261).
- `automation`: a segment whose lease was lost while its batch still ran
  (a `Renew` past the segment TTL) was forgotten at once, so the same
  `Next` could take it again and hand out a second batch for it while
  the first was still running, with items of one ordering chain worked
  twice in parallel. The segment now stays busy until its batch drains:
  it is not renewed, taken or claimed for meanwhile, and a deferral its
  batch asks for is still recorded in the store.
- The Postgres `AutomationStore` could deadlock an instance's `Renew` or
  `Release` against another's `Acquire`, which locks the segment rows in
  key order: `Renew` and `Release` updated the rows in one statement
  that locked them in whatever order the planner visited them, the
  runner's map order or the table's. Postgres then aborted one of the two
  with `40P01`, and that runner backed off as stalled. Both now run in a
  transaction that locks the rows in key order before updating them.
  The SQLite store needs no change: it writes under the database's one
  write lock, so there is no row order to deadlock on.
- The automation scheduler rotated a held segment out after its term
  whenever any other segment was eligible, and with `Shards(n)` every
  bucket nobody holds is, empty or not: with more buckets than
  `MaxSegments`, a segment with work was given back every term to look
  at empty buckets. The scheduler now claims one waiting segment before
  it gives a held one back: with work, it takes the held segment's
  place; empty, it is released and the held segment keeps its lease.
  The `eventsourcing.automation.segment.waiting` gauge is documented as
  what it reports, segments with no owner whose pause has passed, which
  with `Shards` includes empty buckets.
- `telemetry`: `WithAttributeGetter` was ignored by `WithEventStoreTelemetry`
  and `EventStoreTelemetry`, so an attribute derived from the context never
  reached the store's spans while every other wrapper applied it. The
  `append events`, `load events` and `read all events` spans now carry the
  getter's attributes; as before, only `WithAttributes` reaches the
  metrics.
- `automation`: with `Shards` and more buckets than `MaxSegments`, an
  instance that only polled probed the same empty bucket on every poll
  and never reached a later bucket with work: a bucket found empty was
  given back in place, and as its pause is over by the next poll, it was
  first in line again. The scheduler now gives an empty bucket back as
  served, so it goes to the back of the fairness order and each poll
  probes the next bucket (#289).

## [0.5.0] - 2026-10-29

### Breaking

- `telemetry` names its metrics, spans and attributes one way,
  following the OpenTelemetry naming conventions: singular namespaces,
  no `.count` counters next to a duration, and `{verb} {object}` span
  names. Every duration histogram carries `eventsourcing.result`, and,
  on a failure, the semantic conventions' `error.type`
  (`stream_revision_conflict`, `stream_exists`, `stream_not_found`,
  `deadline_exceeded`, `canceled` or `_OTHER`); its count replaces the
  counters that were removed. The durations now include failed calls:
  a failed load, which used to record none, and a failed append, which
  used to be counted only in `eventstore.errors`. Filter on
  `eventsourcing.result="success"` to keep latency percentiles as they
  were. A load's duration used to run from the iterator's first step
  until it closed: it missed the open call, where the Postgres and
  SQLite stores run their query (SQLite reads the whole stream there),
  and it counted the caller's work between events. It now counts only
  the time spent in the store, the open call and each step; the `load
  events` span runs from the open call until the iterator closes, and a
  load that fails to open or closes before its first step gets one too. Update dashboards and alerts:

  | Before | After |
  |---|---|
  | `eventsourcing.commands.count` (`CommandsCount`) | count of `eventsourcing.command.duration`, by `eventsourcing.result` |
  | `eventsourcing.commands.duration` (`CommandsDuration`) | `eventsourcing.command.duration` (`CommandDuration`) |
  | `eventsourcing.command.processing` (`CommandsProcessing`) | `eventsourcing.command.active` (`CommandActive`) |
  | `eventsourcing.concurrency.conflicts` (`ConcurrencyConflicts`) | `eventsourcing.command.duration{error.type="stream_revision_conflict"}`, also for a conflict wrapped in a business rule violation |
  | `eventsourcing.queries.count` (`QueriesCount`) | count of `eventsourcing.query.duration`, by `eventsourcing.result` |
  | `eventsourcing.queries.duration` (`QueriesDuration`) | `eventsourcing.query.duration` (`QueryDuration`) |
  | `eventsourcing.query.processing` (`QueriesProcessing`) | `eventsourcing.query.active` (`QueryActive`) |
  | `eventsourcing.event_handler.operations` (`EventHandlerOperations`) | count of `eventsourcing.event_handler.duration` |
  | `eventsourcing.event_handler.errors` (`EventHandlerErrors`) | `eventsourcing.event_handler.duration{eventsourcing.result="failure"}`; a skipped event is `"skipped"` |
  | `eventsourcing.eventstore.duration` | `eventsourcing.event_store.duration`, by `eventsourcing.event_store.operation` and `eventsourcing.result` |
  | `eventsourcing.eventstore.saves` (`EventStoreSaves`) | count of `eventsourcing.event_store.duration{eventsourcing.event_store.operation="append"}` |
  | `eventsourcing.eventstore.errors` (`EventStoreErrors`) | `eventsourcing.event_store.duration{eventsourcing.result="failure"}`, by `error.type` |
  | `eventsourcing.events.appended` (`EventsAppended`) | `eventsourcing.event_store.appended.events` (`EventStoreAppended`), only for saves that succeeded |
  | `eventsourcing.events.loaded` (`EventsLoaded`) | `eventsourcing.event_store.loaded.events` (`EventStoreLoaded`) |
  | `eventsourcing.projection.events.skipped` (`ProjectionEventsSkipped`) | `eventsourcing.projection.dead_lettered.events` (`ProjectionDeadLettered`) |

  Spans: `command.handle X` (from `CommandTelemetry`) and `handle
  command` (from `WithCommandTelemetry`) are both `handle X`, where X
  is the command type; `query.handle *pkg.Q` and `handle query` are
  both `handle pkg.Q`, and `eventsourcing.query.type` drops the `*` as
  well. The event store's `append eventstore`, `load eventstore` and
  `read_all eventstore` are `append events`, `load events` and `read
  all events`. A failed span carries `error.type` too.

  Attributes: `AttrDBSystem` (`db.system`, `"eventsourcing"` by default)
  is `AttrDBSystemName` (`db.system.name`), set only when passed with
  `WithAttributes`; the store's metrics carry it too.
  `AttrOperation` (`eventsourcing.operation`) is `AttrEventStoreOperation`
  (`eventsourcing.event_store.operation`), and its `save` value is
  `append`, as the span is. `AttrClaimResult`
  (`eventsourcing.projection.claim.result`) is removed: claims are
  labelled by `eventsourcing.result`, with `failure` where it said
  `error`. `AttrErrorType` was the unused `eventsourcing.error.type`
  and is now `error.type`. `eventsourcing.events.count` is
  `eventsourcing.event.count`. The unused `AttrHandlerName`,
  `AttrRetryCount`, `AttrRetryMax`, `AttrConflictType`, `AttrShardID`,
  `AttrQueueDepth`, `AttrResultType` and `AttrResultCount` are removed.
- `RegisterEventByType` and `RegisterEventByName` panic when the factory
  returns a value instead of a pointer. Stored events are decoded into
  what the factory returns, and JSON can only decode into a pointer, so
  such an event saved and then failed on every read: `LoadStream` for
  its stream and every `ReadAll` page holding it, stalling projections.
  Return a pointer from the factory, `&OrderCreated{}`, or use
  `RegisterEvent`.
- `Save` on every store in this module rejects a batch in which an
  envelope has no `EventID`, with an error wrapping
  `ErrInvalidEventBatch`. The Postgres and SQLite stores used to make
  one up, and the KurrentDB client made a new one on every retry
  attempt, so an append that committed but lost its response could be
  appended again under `Any`, or reported as a conflict under
  `Revision`. `NewCommandHandler` already sets one; code that calls
  `Save` directly must set `EventID` itself, for example to
  `uuid.New()`. `eventsourcingtest.AcceptanceTest` checks it.
- `projection.Store` has two new methods, `FailRebuild` and
  `RebuildFailure`, so `Runner.Rebuild` called on one instance returns
  the error of a reset that failed on another, as its text, instead of
  waiting until its context ends. Stores outside this module must
  implement both, and `StoreAcceptanceTest` checks them. The
  `projection_rebuilds` table gains a `failed` and an `error` column. For
  an existing database, run this once before deploying:

  ```sql
  -- Postgres
  ALTER TABLE projection_rebuilds ADD COLUMN failed BIGINT NOT NULL DEFAULT 0;
  ALTER TABLE projection_rebuilds ADD COLUMN error  TEXT;
  -- SQLite
  ALTER TABLE projection_rebuilds ADD COLUMN failed INTEGER NOT NULL DEFAULT 0;
  ALTER TABLE projection_rebuilds ADD COLUMN error  TEXT;
  ```

- `RegisterEventByType`, `RegisterEventByName`, `NewEventByName` and
  `EventNamesFor` are functions instead of package-level `var`s, so
  they can no longer be reassigned. Calls to them are unchanged.
- The Postgres, SQLite and KurrentDB stores reject an event at `Save`
  unless its type is registered under its `EventType()` name, with an
  error wrapping `ErrEventNotRegistered`. Such an event used to save
  and then fail on every read. Register every event type a store saves.
- The memory store now requires `RegisterEvent`, same as Postgres. It
  keeps each event encoded by `EncodeEvent` and decodes it on every
  read, so a type that is not registered fails at `Save`. Reads return
  the event as the registry makes it, a pointer: type assertions and
  switches must use `*OrderCreated`, not `OrderCreated`, even for an
  event saved as a value. Metadata comes back as JSON decodes it:
  numbers as `float64`, and nil as an empty map.
- `memory.NewEventStore` takes no arguments, and `EventStore.Events()`
  is removed. Read what was saved with `ReadAll`, or run a
  `projection.Runner` over the store.
- The event bus is removed: the `EventBus` interface and
  `SubscriberOption`, `memory.EventBus`, `postgres.EventBus`,
  `sqlite.EventBus` and `kurrentdb.EventBus` with their options
  (`WithFilterEvents`, `WithStartFrom`, `WithStartAt`,
  `WithStartAtZero`, `WithFilterStream`), and `telemetry.EventBus` with
  `WithEventBusTelemetry`. It did what `projection.Runner` does with
  fewer guarantees. Move each subscriber to a runner: its name becomes
  the `Definition`'s `Name`, its handler the `Handler`, and its event
  types the `EventTypes` (`StreamFilter()` for an
  `EventGroupProcessor`). A runner starts from the beginning of the
  log; the position a subscription had reached is not carried over.
  Apply event handler middleware by wrapping the handler, for example
  with `logging.WithEventLogging` or `telemetry.WithEventTelemetry`.
  `telemetry.EventBusTelemetry` is now `telemetry.EventTelemetry`.
- The schemas no longer create the `event_subscriptions` table, or on
  Postgres the trigger that sent a `NOTIFY` after every insert. Left in
  place they do no harm, but the trigger still runs on every insert.
  To remove them from an existing database, on Postgres:

  ```sql
  DROP TRIGGER IF EXISTS eventsourcing_events_notify ON events;
  DROP FUNCTION IF EXISTS eventsourcing_notify_events_inserted();
  DROP TABLE IF EXISTS event_subscriptions;
  ```

  and on SQLite:

  ```sql
  DROP TABLE IF EXISTS event_subscriptions;
  ```

- The metrics `WithEventTelemetry` records are renamed, since they
  measure any event handler: `eventsourcing.eventbus.handled` is
  `eventsourcing.event_handler.operations`,
  `eventsourcing.eventbus.duration` is
  `eventsourcing.event_handler.duration`, and
  `eventsourcing.eventbus.errors` is
  `eventsourcing.event_handler.errors`. Their Go variables are
  `EventHandlerOperations`, `EventHandlerDuration` and
  `EventHandlerErrors`. `AttrSubscriberName` is removed.
- The `eventsourcing.events.appended` and `eventsourcing.events.loaded`
  metrics no longer carry `eventsourcing.stream.id`. Labelled by stream,
  they made one time series per stream, which grows without bound.
  Queries that group or filter these metrics by stream ID must drop it;
  the store spans still carry the stream ID.

### Added

- `kurrentdb.WithLogger` sets the logger the KurrentDB store reports
  each retried append to, at warn level. It defaults to
  `slog.Default()`.
- The `dashboard` package serves a page that shows every projection's
  progress live: how far each segment is, how far behind, how fast it
  catches up, why a stalled segment stalled, and every instance running
  it, those on standby included. It reads the status runners publish to
  the projection store, so it shows projections wherever they run; mount
  it with `dashboard.New(store, ...)` on any `http.ServeMux`. `WithReset` adds a rebuild button to every projection
  shown, also from a process that does not run it: it requests the
  rebuild through the store and shows it pending until it starts. It
  answers only requests for localhost or an IP address, and for the host
  names given with `WithAllowedHosts`. `go run ./examples/dashboard` starts
  a demo.
- `dashboard.WithEvents` adds an events view to the dashboard: the
  global log, newest first, filtered by event type and stream prefix,
  with each event's payload and metadata. On a store that implements
  `CorrelationLoader`, an event opens its correlation chain as a tree of
  what caused what, across streams.
- `CorrelationLoader`, implemented by the memory, Postgres and SQLite
  stores, loads a correlation chain: every event, across all streams,
  with one `CorrelationID`, in `GlobalPosition` order. It is for
  debugging and auditing what a command set off.
  `eventsourcingtest.CorrelationLoaderAcceptanceTest` checks a store
  against it.
- `EncodeEvent` and `DecodeEvent`, and `EncodeMetadata` and
  `DecodeMetadata` for an envelope's metadata, are the JSON encoding
  every store in this module persists in. A store outside the module
  that calls them writes the same bytes.

### Changed

- The projection runner says "dead-lettered" where it said "skipped"
  for an event whose handler failed under `SkipWhenLive` or
  `SkipAlways`, so the word "skipped" is left to an event a handler
  declines with `SkippedEventError`, which is not a failure. Its warning
  is "projection event dead-lettered", not "projection event skipped",
  and `ErrStreamParked` reads "an earlier event of the stream was
  dead-lettered". Update log searches and alerts on the old text.
  `Runner.DeadLettered` counts these events; `Runner.Skipped`, which
  returns the same count, is deprecated.
- `telemetry` counts a command rejected with a
  `BusinessRuleViolationError` in `eventsourcing.commands.count` with
  `eventsourcing.result="rejected"`, not `"failure"`, so a dashboard
  can tell rejected input from a failing system. Its span was already
  OK. An event handler span no longer carries an empty link when the
  event was saved without a trace.
- `logging.WithCommandLogging` and `CommandLogging` log a command
  rejected with a `BusinessRuleViolationError` at info level, as
  "command rejected", instead of at error level as "command failed".
  `logging.WithEventLogging` logs an event its handler declined with a
  `SkippedEventError` at debug level, as "event skipped" with the
  reason, instead of at error level as "event failed". Neither is a
  failure: the telemetry package already marks both spans OK, and the
  projection runner moves past a skipped event. Alerts on error-level
  logs no longer fire for them.

### Fixed

- The KurrentDB store's `Save` did not retry a write that reached a
  follower instead of the leader, though its doc said it retried
  during a leader election: the client reports that without a gRPC
  status, which was all `Save` checked. It now retries it, on the
  leader the follower named. Each retry used to be printed to stdout
  with `fmt.Printf`; it is now logged, see `WithLogger`.
- A projection under `SkipAlways`, or `SkipWhenLive` while live,
  dead-lettered the events its handler was on when the runner stopped,
  if the handler returned its context's error, and parked their stream
  until `ReplayStream`. Those events are now left for the next run.
- The KurrentDB store's `Save` kept retrying after its context ended,
  until its backoff gave up (30 seconds by default): the client reports
  an expired context as a retryable `DeadlineExceeded`. `Save` now stops
  when the context ends, and its error matches the context's, such as
  `context.DeadlineExceeded`.
- The memory store's `LoadStreamFrom` returned the stored envelopes
  themselves, so a caller changing one changed the store's copy, and
  `ReadAll` copied only the envelope, sharing the event and its
  metadata. Every read now decodes a new copy.
- `CommandBus` ran a command whose context ended while it was queued
  behind another command on its shard, though its `Dispatch` had
  already returned the context's error. On a store that ignores the
  context, such as the memory store, its events were appended. The
  worker now skips such a command. A context that ends while the
  handler runs is still passed to the handler, as before.
- The memory store's `Save` kept the `Version` and `OccurredAt` the
  caller set, where the other stores assign them. A `Save` with
  `Version` left at zero, or two `Any` appends with stale versions,
  stored versions 0 or duplicates, where Postgres stores 1 to n. A
  `NewCommandHandler` that folded such a stream then loaded and saved
  from the wrong `Revision`. `Save` now numbers each event by its
  position in the stream, and fills a zero `OccurredAt` with the
  current time. `AcceptanceTest` no longer sets `Version` on the
  envelopes it saves, so it checks that the store assigns it.

## [0.4.1] - 2026-10-24

### Changed

- The Postgres schema no longer adds columns to tables an earlier
  release created: like the SQLite one, it has the tables as this
  release uses them, and the changelog lists the statements to upgrade.
  When upgrading from before v0.4.0, run this once before applying the
  schema; `IF NOT EXISTS` skips what an earlier upgrade already added:

  ```sql
  ALTER TABLE events ADD COLUMN IF NOT EXISTS correlation_id TEXT NOT NULL DEFAULT '';   -- v0.3.0
  ALTER TABLE events ADD COLUMN IF NOT EXISTS causation_id   TEXT NOT NULL DEFAULT '';   -- v0.3.0
  ALTER TABLE projection_segments ADD COLUMN IF NOT EXISTS ttl_ms BIGINT NOT NULL DEFAULT 15000; -- v0.4.0
  ```

### Fixed

- The stores no longer keep every `ReplayStream` request forever.
  `FinishReplay` deletes a request once every segment tried it without
  an error, together with the earlier finished requests of its stream;
  a failed request is kept until then, or until `Reset`. A stream
  without dead letters records no request: `RequestReplay` returns 0.
  `StoreAcceptanceTest` checks the deleting, so a store outside this
  module that keeps its requests now fails it.
- `Runner.ReplayStream` returns an error a segment on its own instance
  failed with as it was, so `errors.Is` and `errors.As` work on it, as
  they did before 0.4.0. Only an error from a segment on another
  instance comes back as its text.
- A runner only reads replay requests from the store while one of its
  segments holds dead letters, and once after it claims a segment or
  serves a replay, instead of every `PollInterval` regardless. A failed
  read is logged as a warning, once until a read succeeds.

## [0.4.0] - 2026-10-24

### Breaking

- `projection.DeadLetterStore` has four new methods, `RequestReplay`,
  `PendingReplays`, `FinishReplay` and `ReplayResult`, which keep
  `Runner.ReplayStream` requests in the store. Stores outside this
  module must implement them, and `StoreAcceptanceTest` checks them. The
  Postgres and SQLite schemas add the `projection_replays` and
  `projection_replay_segments` tables. `projection.ErrNotActive` is
  removed: `ReplayStream` no longer needs a segment on the instance it
  is called on.
- The telemetry wrapper types drop the package name they repeated:
  `telemetry.TelemetryEventBus` is `telemetry.EventBus`,
  `telemetry.TelemetryStore` is `telemetry.EventStore` and
  `telemetry.TelemetryProjectionStore` is `telemetry.ProjectionStore`.
  The `With…Telemetry` constructors keep their names.
- `projection.NewProbe` takes a `projection.ProbeDefinition`, as
  `NewRunner` takes a `Definition`, instead of a name and options:
  `NewProbe(projection.ProbeDefinition{Name: "task-list", PollInterval: 50 * time.Millisecond}, store)`.
  `ProbeOption`, `WithPollInterval` and `WithClaimTTL` are removed.
  `NewProbe` panics on an empty `Name` or a nil store.
- A claim expires by the ttl its holder claimed it with, not by the
  ttl of the instance trying to take it over; instance rows expire the
  same way. The `projection_segments` and `projection_instances` tables
  gain a `ttl_ms` column. The Postgres schema adds it to an existing
  `projection_segments` itself. For an existing SQLite database, run
  this once before applying the new schema:

  ```sql
  ALTER TABLE projection_segments ADD COLUMN ttl_ms INTEGER NOT NULL DEFAULT 15000;
  ```

  Claims taken before the upgrade count with 15s, the default
  `ClaimTTL`, until they are claimed again.
- `projection.NewRunner` panics when `PollInterval` is not shorter than
  `ClaimTTL`. An idle segment refreshes its claim once per poll, so such
  a runner's claims expired between polls and moved on every one.
- A runner appends a random part to a configured `Definition.Owner`, as
  it already did to the default: `Owner: "orders-7f9c"` runs as
  `orders-7f9c/1a2b3c4d`. Every runner is then an instance of its own,
  so replicas given the same `Owner` split the segments instead of
  holding twice their share. `Status.Owner` and the logs show the full
  value, and `Runner.Owner` returns it.
- `WithRetryStrategy` takes a function that returns a `backoff.BackOff`
  instead of a `BackOff`. Wrap the existing value:
  `WithRetryStrategy(func() backoff.BackOff { return backoff.NewExponentialBackOff() })`.
- `projection.Store` has two new methods. `Heartbeat` records a runner
  as a live instance of its projection and lists the others as
  `projection.Instance`s; `LoadInstances` lists them without recording
  the caller. Stores outside this module must implement both, and
  `projectiontest.StoreAcceptanceTest` checks them.
- The Postgres and SQLite schemas add a `projection_instances` table. Apply
  the new schema before deploying: `Runner.Run` returns an error when its
  first heartbeat keeps failing for `ClaimTTL`.

### Added

- `Probe.Instances` lists a projection's live instances, including those
  on standby that hold no segment, through `Store.LoadInstances`. A
  dashboard or health check can watch them without becoming an
  instance with a share of the segments it never uses.
- The telemetry projection store records `eventsourcing.projection.heartbeats`,
  `eventsourcing.projection.instance.count` and
  `eventsourcing.projection.segment.held`, so a dashboard shows how the
  segments are spread and an alert can catch failing heartbeats.

### Fixed

- Closing a Postgres or SQLite `EventBus` while a handler was busy with
  an event lost that event's position, so the next bus delivered it
  again: the bus wrote positions with the subscriber's context, which
  `Close` cancels. On Postgres a whole batch of up to 100 events was
  rolled back. On SQLite the cancelled statement also made
  `database/sql` drop the one connection `Open` keeps, which threw a
  `:memory:` database away. The bus now runs its own statements under a
  context `Close` does not cancel, for up to five seconds, and handles
  no further event once closed (#181).
- `Runner.ReplayStream` only replayed the segments the instance it was
  called on held, and returned nil when the stream's segment was on
  another instance, leaving the stream parked. With segments spread
  over N instances that was most calls. The request now goes through
  the store, the instance holding each segment with dead letters of the
  stream serves it, and `ReplayStream` waits for all of them and returns
  their errors. It works from any process with the store, even one not
  running the projection.
- A one-off store or log error while `Runner.Run` started (reading the
  head, `Declare` or the first heartbeat) ended `Run`, while the same
  error later was tolerated. `Run` now tries the start again with the
  stall backoff for up to `ClaimTTL`, so a store that keeps failing,
  such as one missing a table, still fails `Run`. A changed segment
  count still fails at once.
- Instances configured with different `ClaimTTL` or `PollInterval`
  values, as during a rollout that changes them, judged each other's
  claims and heartbeats by their own ttl. One with a short ttl took over
  the segments of one that refreshes less often, and deleted its
  instance row, so the instances disagreed on how many there were and
  stopped shedding. `Status.ClaimTTL` now carries a claim's own ttl, and
  `Status.IsLive` uses it.
- A stalled segment kept its claim only until `ClaimTTL` ran out, while
  its retry backoff grows to 30s. Another instance then took the segment
  over and stalled on the same event. The segment now publishes its
  status every `PollInterval` during the backoff, which keeps the claim.
- A rebuild could keep a position from before its wipe: a segment that
  took its claim over while the reset ran kept its new lease, and a
  commit it had landed before the wipe reached the in-memory status.
  `WaitUntil` then returned while that segment's events were missing
  from the read model. The rebuild now retires every other segment's
  lease after the reset.
- A command handler built with `WithRetryStrategy` shared one `BackOff`
  across every command. On a `CommandBus` with several shards that was a
  data race, and commands lost or took each other's retries. Each command
  now gets a `BackOff` of its own from the function.
- The wait between retries ignored the command's context, so a cancelled
  command kept its `CommandBus` shard busy until the wait ended. The
  handler now binds each `BackOff` to the command's context.
- The segments of a projection spread across its instances (#182).
  Before, the first instance to start claimed every segment and the
  others stood by, so more instances added failover but no throughput.
  Now each runner claims up to its share of the segments, S/N rounded
  down or up, and releases the ones above it between batches. An instance
  that starts gets its share without any other stopping, and the segments
  of one that stops or crashes are divided over the rest. A single
  instance still holds every segment.

## [0.3.0] - 2026-10-22

### Breaking

- Correlation and causation are fields of `Envelope`, set by the library,
  instead of a free-text label. `WithCausation` and `CausationFromContext`
  are removed; use `WithCorrelationID`, `CorrelationIDFromContext`,
  `WithCausationID` and `CausationIDFromContext`. `CausationID` is now
  the `EventID` of the event whose handling produced an event, never a
  command type or an automation's name.
- `WithEnvelope` sets the causation ID to the handled event's ID and the
  correlation ID to its `CorrelationID`, so the commands a handler sends
  join that event's chain.
- The telemetry wrappers no longer write `correlation_id` (the trace ID)
  or `causation_id` into `Metadata`; they record the chain as the span
  attributes `eventsourcing.correlation.id` and
  `eventsourcing.causation.id`. `logging.WithEventLogging` logs
  `event_id` and `correlation_id` instead of `causation`.
- The Postgres and SQLite `events` tables gain `correlation_id` and
  `causation_id` columns. The Postgres schema adds them to an existing
  table itself. For an existing SQLite database, run this once before
  applying the new schema, which otherwise fails with
  `no such column: correlation_id`:

  ```sql
  ALTER TABLE events ADD COLUMN correlation_id TEXT NOT NULL DEFAULT '';
  ALTER TABLE events ADD COLUMN causation_id   TEXT NOT NULL DEFAULT '';
  ```

  Rows written through the old telemetry wrapper carry the trace ID in
  their metadata. To keep it as their correlation in Postgres:

  ```sql
  UPDATE events
  SET correlation_id = convert_from(metadata, 'UTF8')::jsonb ->> 'correlation_id'
  WHERE correlation_id = ''
    AND metadata IS NOT NULL
    AND convert_from(metadata, 'UTF8')::jsonb ? 'correlation_id';
  ```

  The old `causation_id` metadata held a label, not an event ID, so it is
  not copied.
- `automation.Definition.Name` is no longer the causation of the work's
  commands.
- Package `file` is removed, as deprecated in v0.2.0. Before upgrading,
  copy a file store's events into SQLite with `sqlite.Import` on v0.2.0.
- `projection.Store` has two more methods, `RequestRebuild` and
  `Rebuilds`, and `Reset` marks the requests it serves as done. The memory,
  Postgres and SQLite stores and the telemetry wrapper implement them; a
  store of your own needs them too. The Postgres and SQLite schemas add a
  `projection_rebuilds` table, which applying the schema creates on an
  existing database.
- `Runner.Rebuild` works from any instance and no longer returns
  `ErrNotActive`. It records a request in the store, which the runner
  holding segment 0 serves wherever it runs, and the request survives
  restarts and claims moving. Before any runner declared the projection
  it returns `ErrUnknownProjection`.
- `automation.Remote` is removed. Pass a `projection.Probe` instead, which
  implements `automation.Dependency`:
  `projection.NewProbe(store, name, projection.WithClaimTTL(claimTTL))`.
- `projection.Store.Reset` now resets every segment of the projection, not
  only the caller's: in one unit of work it runs wipe, moves every
  segment's checkpoint back, keeps the caller's claim and releases the
  others, and it waits for Commits in progress. A store that implements
  `DeadLetterStore` also deletes the projection's dead letters in that
  unit of work. The memory, Postgres and SQLite stores do this; a store
  outside this module must too, and `projectiontest.StoreAcceptanceTest`
  checks it.
- `projection.ErrRebuildSegmented` is removed, as segmented projections
  can now be rebuilt.

### Added

- `SkippedEventError` carries `Expected`, the type a handler built with
  `OnEvent` processes, and `Envelope`, the envelope the skipped event
  arrived in when `WithEnvelope` put one on the handler's ctx. Its message
  names both.
- `Envelope.CorrelationID` and `Envelope.CausationID` record the chain an
  event belongs to: the ID of the chain's first message, and the ID of the
  event whose handling produced it. `NewCommandHandler` copies both from
  the context onto the events it appends, and starts a chain named after
  the first event when the context has none. Postgres and SQLite store
  them in indexed columns, KurrentDB under its `$correlationId` and
  `$causationId` metadata keys (so `$by_correlation_id` works), and the
  memory store as fields.
- `NewCommandHandler` records the command in each event's `Metadata`, as
  `command_type` and a per-call `command_id`.
- `automation.Definition.Chain` returns the chain of the event that put an
  item on the todo list, so the events of its work join that chain.
- `Store.RequestRebuild` asks for a rebuild from any program with the
  store, such as a web process, without running the projection.
  `Status.RebuildRequested` shows a pending one and `Status.ReplayUntil`
  how far a rebuilt segment is replaying. `Runner.CanRebuild` reports
  whether a projection has a Reset.
- Segmented projections rebuild in place. A `Definition.Version` bump or
  `Runner.Rebuild` wipes the read model once and moves every segment back
  to the start, and instances still working a segment are fenced off and
  resume from there. An `EventTypes` change still stalls a segmented
  projection unless `Version` is bumped with it.
- `projection.Probe` follows a projection from its store and name alone,
  for a process that reads a read model another process keeps up to date:
  `WaitUntil` and `IsLive`, with `WithPollInterval` and
  `WithClaimTTL`. Concurrent waits share one read of the store per
  interval, and a failing store delays waits rather than ending them. A
  wait its context ends returns a `*projection.NotReachedError`, whose
  `Behind` names the segment that held it up and whose `StoreErr` holds a
  store failure. `Runner.WaitUntil` returns it too, still matching the
  context's error with `errors.Is`. A `Probe` is an
  `automation.Dependency`.
- `eventsourcingtest.Benchmark` and `projectiontest.Benchmark` measure an
  event store and a projection store with the same code on every backend:
  append throughput on one stream and on 1,000 streams from 32 writers,
  `LoadStream` by stream length, `ReadAll` by page size, projection
  catch-up by segment count, and the time from an append to a live
  projection having processed it. The memory, SQLite, Postgres and
  KurrentDB benchmarks run behind the `bench` build tag; `BENCHMARKS.md`
  explains them and records results.

- `telemetry.WithProjectionStoreTelemetry` traces each projection batch
  and rebuild and counts claims, and `telemetry.ObserveProjection` reports
  a runner's lag, position, phase and skipped events as gauges. Handlers
  wrapped with `WithEventTelemetry` show up as children of the batch.

### Fixed

- A rebuild runs a parked stream through the handler again. Before, the
  dead letters survived the reset and kept the stream parked for the
  whole replay, so even the events applied before the failure were left
  out of the rebuilt read model, and every event of the stream was
  recorded as a dead letter a second time.
- `Runner.ReplayStream` applies an event once when its position carries
  more than one dead letter, as the memory store can leave when a Commit
  fails after recording one.

- A runner whose `Definition.Version` is below the stored one, such as an
  instance of the previous deployment during a rollout, now stands by.
  Before, it rebuilt the projection back to its own version, and old and
  new instances kept resetting each other until the rollout finished.

- A stalled projection segment now publishes `Stalled` and its error to
  the store. Before, other instances kept seeing the phase of its last
  commit, usually `Live`, for as long as the stall lasted, as its claim
  stayed fresh while it retried.

- The stall backoff grows from 0.5s to 30s as documented. Before, every
  retry claimed the segment again, which reset it, so a failing handler
  was retried about twice a second forever.
- `Runner.Nudge` wakes every segment. Before, it woke one, and the others
  waited out their `PollInterval`, so `WaitUntil` after a `Nudge` on a
  segmented projection took up to a full interval.
- `Watch` callbacks run when a segment goes `Live` without applying
  events, such as on a restart with the checkpoint at the head. Before,
  an `automation` waiting on such a projection idled for its `Interval`.
- After `Run` returns, `IsLive` and `WaitUntil` ask the store. Before, the
  stopped runner kept reporting itself as the live owner.
- A `Claim` that fails with a store error no longer makes the runner
  report itself as the segment's owner, so `IsLive` and `WaitUntil` ask
  the store, where the real owner's progress is.
- When a batch is retried event by event, the store's checkpoint now
  moves to the end of the read, past events the segment does not handle.
  Before, it stayed at the last handled event, and waits on the store for
  the scanned positions hung until a new event arrived.
- A rebuild whose reclaim fails after `Store.Reset` committed, and a
  `Rebuild` that returns while its rebuild is still under way on this
  instance, no longer let `WaitUntil` see positions from before the
  wipe. A `Probe` wait no longer answers from statuses read before a
  rebuild by an earlier wait.
- `Store.Reset` keeps the larger of the current `ReplayUntil` and the
  position reached. Before, a rebuild during the replay lowered it, and
  `IsReplaying` reported events already in the log as new.
- `ReplayStream` calls queued behind a replay that lost the claim return
  `ErrNotActive`. Before, they waited until their ctx ended.

## [0.2.0] - 2026-10-18

### Breaking

- `EventStore.LoadFromAll` is removed. Read the global log through the new
  `eventsourcing.GlobalReader` (`ReadAll`, `Head`) instead, which the
  memory, file, Postgres and KurrentDB stores implement. Unlike
  `LoadFromAll`, it guarantees ascending order with no gaps (on the file
  store only with a single writer), pages with `Limit`, filters by event
  type and stream prefix, and reports where to resume with
  `ReadResult.Next`.
- `postgres.NewEventStore` and `kurrentdb.NewEventStore` return
  `*EventStore` instead of `eventsourcing.EventStore`, so callers get
  `GlobalReader` without a type assertion.
- Postgres: every `Save` now takes one advisory lock shared by all appends,
  held from the inserts to the commit. Ids then become visible in the
  order they were assigned, which `GlobalReader` needs, but appends to
  different streams no longer commit in parallel. Write throughput of a
  busy Postgres store goes down; encoding events happens before the lock.
- `Envelope.GlobalVersion` is renamed `GlobalPosition`, and
  `GlobalVersionFromContext` is renamed `GlobalPositionFromContext`: it is
  a position in the global log, like `ReadAll`'s `after` and a projection
  checkpoint, while a version counts events within one stream. The
  logging middleware's `global_version` attribute is now
  `global_position`. The file store and file bus keep `global_version` as
  the JSON name, so existing files still load.
- Package `otel` is renamed `telemetry` and moves to
  `github.com/terraskye/eventsourcing/telemetry`, so it no longer shares
  its name with `go.opentelemetry.io/otel`, which every user imports
  alongside it. Only the import path and the package name change.

- Backends are laid out one package per backend instead of one per
  concern. Each backend package offers `NewEventStore`, `NewEventBus` and,
  where it has one, `NewProjectionStore`:

  | Before | After |
  |---|---|
  | `eventstore/memory.NewMemoryStore` | `memory.NewEventStore` |
  | `eventbus/memory.NewEventBus` | `memory.NewEventBus` |
  | `projection/memory.NewStore` | `memory.NewProjectionStore` |
  | `eventstore/file.NewFileStore` | `file.NewEventStore` |
  | `eventbus/file.NewFileEventBus` | `file.NewEventBus` |
  | `eventstore/postgres.NewEventStore` | `postgres.NewEventStore` |
  | `eventbus/postgres.NewEventBus` | `postgres.NewEventBus` |
  | `projection/postgres.NewStore` | `postgres.NewProjectionStore` |
  | `eventstore/kurrentdb.NewEventStore` | `kurrentdb.NewEventStore` |
  | `eventbus/kurrentdb.NewEventBus` | `kurrentdb.NewEventBus` |

  `postgres.Schema` (also shipped as `postgres/schema.sql`) creates every
  table the package uses, replacing `eventstore/postgres/schema.sql` and
  `eventbus/postgres/schema.sql`.

- `postgres`, `kurrentdb` and `telemetry` are separate Go modules, each
  with its own `go.mod`; their import paths do not change, but each is
  fetched with its own `go get`. The root module keeps the core
  interfaces, `memory`, `file`, `projection` and the acceptance suites,
  and no longer pulls in pgx, the KurrentDB client, gRPC, testcontainers
  or OpenTelemetry. It requires Go 1.24; `postgres` and `kurrentdb`
  require Go 1.25.

### Deprecated

- Package `file`. Use `sqlite` instead; `sqlite.Import` copies a file
  store's events into SQLite. `file` will be removed in a later release.

### Added

- `eventsourcing.GlobalReader`, `ReadOptions` and `ReadResult`, with
  `eventsourcingtest.GlobalReaderAcceptanceTest` to check a store against
  the contract.
- `AppendResult.GlobalPosition`, the global position of the last event
  appended, set by every store.
- Package `projection`: a `Runner` that keeps a read model, described by a
  `projection.Definition`, up to date from the global log, with
  checkpoints, claims across instances, segments, rebuilds, replay
  detection (`IsReplaying`), read-your-writes (`WaitUntil`) and dead
  letters. Stores in `projection/memory` and `projection/postgres`,
  checked by `projectiontest.StoreAcceptanceTest`. A checkpoint records
  which event types it was written for, so changing a projection's
  `EventTypes` rebuilds it, or stalls it with `ErrEventTypesChanged`
  when it cannot rebuild. A skipped event parks its stream: later events
  of the stream are recorded as dead letters instead of applied, until
  `Runner.ReplayStream` applies them in order. The runner logs its
  lifecycle (claims, releases, rebuilds, skipped events, stalls) to
  `Definition.Logger`, `slog.Default()` unless set.
- Package `sqlite`, its own module: an event store, an event bus and a
  projection store in one SQLite database on the pure-Go
  `modernc.org/sqlite` driver, for development, tests that need real
  transactions, and single-process services. It passes the same
  acceptance suites as the Postgres store, in memory and on disk.
- Package `automation` runs Event Modeling automations: `automation.New`
  takes a `Definition[T]` with a todo list to wait for, a `ClaimFunc` that
  leases pending items and a `WorkFunc` for one item, claims only while
  the todo list and `WaitFor` dependencies are live, and reports a
  `Phase` and counts like a projection. `automationtest.ClaimAcceptanceTest`
  checks a todo list's claim. Tutorial 5 is rewritten around it.
- The `telemetry` event store wrapper traces `ReadAll` and `Head`, and
  implements `GlobalReader` only when the store it wraps does.
