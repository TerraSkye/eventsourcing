# mysql

An event store, a projection store and an automation store in one MySQL database, built on `database/sql` and [go-sql-driver/mysql](https://github.com/go-sql-driver/mysql). Durable, with optimistic concurrency, and safe for several processes that share the log.

It is tested on MySQL 5.7 and 8.4, and its SQL uses nothing newer than 5.7. MariaDB is not tested.

## Package

```
github.com/terraskye/eventsourcing/mysql
```

The package is its own Go module: `go get github.com/terraskye/eventsourcing/mysql`. It requires Go 1.25.

## Open and create the tables

```go
db, err := sql.Open("mysql", dsn)
if err != nil {
    log.Fatal(err)
}
defer db.Close()

if err := mysql.CreateTables(ctx, db); err != nil {
    log.Fatal(err)
}
```

`CreateTables` runs `mysql.Schema` (also shipped as `mysql/schema.sql`) one statement at a time and is idempotent. To run `Schema` in a single `Exec` instead, the DSN needs `multiStatements=true`. The schema has the tables as this release uses them, and adds no column to a table an earlier release created: when upgrading, run the `ALTER TABLE` statements the changelog lists for each release in between.

If you copy the SQL into your migrations, keep the two `INSERT` statements: `Save` fails without the row in `event_append_lock`, and `ReplayStream` without the one in `projection_replay_counter`.

The server needs InnoDB and a strict SQL mode, both MySQL's defaults.

## Constructors

```go
func CreateTables(ctx context.Context, db *sql.DB) error
func NewEventStore(db *sql.DB) *EventStore
func NewProjectionStore(db *sql.DB) *ProjectionStore
func NewAutomationStore(db *sql.DB) *AutomationStore
func Tx(ctx context.Context) *sql.Tx
```

They share `db`, which belongs to the caller: `EventStore.Close` does not close it.

## Event store

`EventStore` implements `EventStore`, `GlobalReader`, `BackwardReader` and `CorrelationLoader`.

- `Save` locks the one row of `event_append_lock` until it commits. Ids are assigned at `INSERT` but become visible at `COMMIT`; with the lock they become visible in order, so `ReadAll` never skips an event. The price is that appends to different streams do not commit in parallel.
- All `StreamState` variants are supported. A version mismatch returns a `StreamRevisionConflictError`.
- Streams are read in full before `LoadStream` returns.
- Stream IDs, event types and correlation IDs are `VARBINARY` columns, so they compare byte by byte: `order-1` and `order-1 ` are two streams. A stream ID holds at most 512 bytes, an event type, correlation ID or causation ID 255.
- Payload and metadata are `LONGBLOB` columns holding the encoded JSON. A `JSON` column would reorder keys and round numbers with more digits than a double holds. To query a payload by hand, use `CONVERT(payload USING utf8mb4)`.

## Projection store

`ProjectionStore` runs every batch in one transaction, so a handler's writes and the checkpoint commit together: exactly-once for writes made through `mysql.Tx(ctx)`. It locks the segment's row for the whole batch, so a slow batch delays a takeover rather than losing its work. Claims are fenced by owner and epoch, and time is the database's clock in UTC. A rebuild waits for batches in progress, also past `innodb_lock_wait_timeout`. A projection name holds at most 255 bytes.

!!! warning "Do not outlive the transaction"
    MySQL can end a transaction without being asked. A deadlock rolls back **all** of it, so a handler must return the errors it gets from `mysql.Tx(ctx)`. DDL commits it, and `TRUNCATE` counts as DDL, so empty a table in `Reset` with `DELETE`. When a handler or `Reset` carries on after either, the store returns an error and does not move the checkpoint, but what was written outside the transaction stays.

## Automation store

`AutomationStore` implements `automation.Store` on the `automation_segments` table, so the instances of an automation that share the database divide its segments between them. Leases are fenced by owner and epoch, and time is the database's clock. The pause set with `SetPaused` lives in `automation_controls`, and each instance's published status in `automation_instances`.

## Limitations

- Append to, and read the log from, one primary. A replica that applies transactions in parallel without `replica_preserve_commit_order` can show positions out of order, and the members of a multi-primary cluster do not share row locks.
- Events are inserted one `INSERT` at a time inside the transaction, which is not tuned for bulk imports.
- There is no push delivery: a [projection runner](../../how-to/cached-projection.md) polls the store through `GlobalReader`.
