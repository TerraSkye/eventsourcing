# CommandBus

An in-memory, sharded command dispatcher that serialises commands to an aggregate (same shard key, by default the `AggregateID`, always goes to the same shard) and executes them asynchronously via worker goroutines.

## When to use

Use `CommandBus` when you need:
- A single dispatch point for multiple command types.
- Serialised execution per aggregate (prevents concurrent writes to the same stream without optimistic locking).
- Panic recovery in handlers.

For simpler cases, call `CommandHandler[C]` directly without a bus.

---

## NewCommandBus

```go
func NewCommandBus(bufferSize int, shardCount int, opts ...CommandBusOption) *CommandBus
```

| Parameter | Description |
|---|---|
| `bufferSize` | Size of the internal buffered channel per shard. |
| `shardCount` | Number of shards (workers). Values `<= 0` are coerced to `1`. Commands with the same shard key always go to the same shard (FNV hash). |
| `opts` | `WithShardKey` sets the key commands are routed on; the default is the `AggregateID`. |

Each shard runs one command at a time, so a slow handler holds up every command queued on its shard, for any aggregate. This includes a handler waiting between retries: keep `WithRetryStrategy` short on handlers you register here. See [Retry behind a CommandBus](../explanation/concurrency.md#retry-behind-a-commandbus).

```go
bus := eventsourcing.NewCommandBus(100, 4)
```

---

## Register

```go
func Register[C Command](b *CommandBus, handler CommandHandler[C])
```

Registers a typed handler under `C`'s `CommandType()`, read off the zero value of `C`. **Panics** if a handler is already registered for the same command type.

The middleware chain is applied here, at registration time — so call [`Use()`](../how-to/use-middleware.md) before `Register`. `Register` is safe to call on a bus that is already dispatching, though wiring every handler during startup is the expected pattern.

```go
eventsourcing.Register(bus, createTaskHandler)
eventsourcing.Register(bus, completeTaskHandler)
```

---

## Dispatch

```go
func (b *CommandBus) Dispatch(ctx context.Context, cmd Command) (AppendResult, error)
```

Enqueues the command and blocks until it is processed. Respects context cancellation.

Returns `ErrCommandBusClosed` if `Stop` has been called.

```go
result, err := bus.Dispatch(ctx, CreateTask{...})
```

---

## Stop

```go
func (b *CommandBus) Stop()
```

Stops accepting new commands, lets the workers finish whatever is already queued, and waits for all in-flight commands to complete before returning. Call this during graceful shutdown.

A `Dispatch` racing `Stop` either completes normally or returns `ErrCommandBusClosed` — it never panics. `Stop` is idempotent and safe to call concurrently, but the bus cannot be restarted afterwards.

```go
defer bus.Stop()
```

Because `Stop` waits for in-flight commands, it is safe to tear down the event store immediately after it returns.

---

## Dispatcher interface

```go
type Dispatcher interface {
    Dispatch(ctx context.Context, cmd Command) (AppendResult, error)
}
```

`CommandBus` implements `Dispatcher`. Use this interface in your HTTP handlers to decouple them from the bus implementation.

---

## Sharding behaviour

Commands are routed to a shard using FNV-1a hash of their shard key modulo `shardCount`. The shard key is `AggregateID()` unless `WithShardKey` sets another. All commands with the same key are processed sequentially within their shard, eliminating optimistic locking conflicts for most workloads.

### WithShardKey

```go
type ShardKey func(ctx context.Context, cmd Command) string

func WithShardKey(key ShardKey) CommandBusOption
func AggregateShardKey(ctx context.Context, cmd Command) string
```

Use it when the `AggregateID` alone does not name the stream a command writes to. A `StreamNamer` that adds a tenant from the context is the usual case: every tenant's commands for the same `AggregateID` then write to their own stream, but by default they share a shard and wait for each other. A key with the tenant gives each tenant its own place in the queue:

```go
bus := eventsourcing.NewCommandBus(100, 4, eventsourcing.WithShardKey(
	func(ctx context.Context, cmd eventsourcing.Command) string {
		return tenantFrom(ctx) + "/" + cmd.AggregateID()
	},
))
```

Give every command that writes to the same stream the same key. Commands for one stream with different keys can run at the same time and conflict on save. A nil key keeps `AggregateShardKey`, the default.

The function returns the key, not a shard number: the bus does the hashing. It is not related to `automation.ShardKey`, which returns the bucket. `Dispatch` calls it on the caller's goroutine, so it must be safe for concurrent use, and a panic in it reaches the caller.

Set `shardCount` to a value that matches your expected concurrency. A good starting point is the number of CPU cores.
