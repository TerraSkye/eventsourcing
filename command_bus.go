package eventsourcing

import (
	"context"
	"errors"
	"fmt"
	"hash/fnv"
	"sync"
)

// Dispatcher has the same signature as [CommandBus.Dispatch], for code that
// wants to depend on the dispatch behavior without depending on *CommandBus
// itself.
type Dispatcher interface {
	Dispatch(ctx context.Context, cmd Command) (AppendResult, error)
}

// queuedCommand is a command enqueued on a [CommandBus] shard, carrying the
// context to honor for cancellation and the channel to deliver the result on.
type queuedCommand struct {
	Ctx        context.Context
	Command    Command
	ResponseCh chan<- commandResult
}

// commandResult is the outcome of processing a queuedCommand: the resulting
// [AppendResult] and any error from the handler.
type commandResult struct {
	Result AppendResult
	Err    error
}

// ShardKey returns the key a [CommandBus] routes cmd on. Commands with the
// same key go to the same shard and run one at a time; commands with
// different keys may run at the same time. It returns the key itself, which
// the bus hashes to a shard, not a shard number as automation.ShardKey does.
type ShardKey func(ctx context.Context, cmd Command) string

// aggregateShardKey is the [ShardKey] a [CommandBus] uses unless
// [WithShardKey] sets another: the command's [Command.AggregateID].
func aggregateShardKey(_ context.Context, cmd Command) string {
	return cmd.AggregateID()
}

// CommandBusOption configures a [CommandBus] built by [NewCommandBus].
type CommandBusOption func(*CommandBus)

// WithShardKey sets the [ShardKey] a [CommandBus] routes commands on, in
// place of the default, [Command.AggregateID]. Use it when the AggregateID
// alone does not name the stream a command writes to, for instance when a
// [StreamNamer] adds a tenant from ctx: two tenants' commands with the same
// AggregateID would otherwise share a shard and wait for each other.
//
// Give every command that writes to the same stream the same key, or the
// bus no longer runs them one at a time and they can conflict on save.
// A nil key leaves the default in place.
//
// Usage:
//
//	bus := NewCommandBus(100, 4, WithShardKey(func(ctx context.Context, cmd Command) string {
//		return tenantFrom(ctx) + "/" + cmd.AggregateID()
//	}))
func WithShardKey(key ShardKey) CommandBusOption {
	return func(b *CommandBus) {
		if key != nil {
			b.shardKey = key
		}
	}
}

// CommandBus is an in-memory, type-safe command dispatcher. It keeps a
// registry of command type names to handlers, sharded queues of incoming
// commands, and the synchronization needed for concurrent [Dispatch] and
// [Register] calls. Commands with the same shard key (by default the
// aggregate, see [WithShardKey]) are always routed to the same shard and
// processed one at a time, [Stop] waits for in-flight
// dispatches to finish, and a handler panic is recovered rather than
// crashing the bus.
//
// A shard serves many aggregates, so a slow handler delays every command
// queued on its shard. This includes a handler waiting between retries; see
// [WithRetryStrategy].
type CommandBus struct {
	handlers    map[string]CommandHandler[Command]
	queues      []chan queuedCommand
	stopCh      chan struct{}
	drainCh     chan struct{}
	stopOnce    sync.Once
	drainOnce   sync.Once
	wg          sync.WaitGroup
	enqueueWG   sync.WaitGroup
	mu          sync.RWMutex
	shardCount  int
	shardKey    ShardKey
	middlewares []CommandHandlerMiddleware
}

// NewCommandBus returns a [CommandBus] with shardCount shards, each with a
// worker goroutine already running and a queue buffering up to bufferSize
// commands. shardCount is clamped to at least 1. Commands are routed on
// their AggregateID unless [WithShardKey] sets another key.
//
// Example:
//
//	bus := NewCommandBus(100, 4)
func NewCommandBus(bufferSize int, shardCount int, opts ...CommandBusOption) *CommandBus {

	if shardCount <= 0 {
		shardCount = 1
	}

	bus := &CommandBus{
		queues:      make([]chan queuedCommand, shardCount),
		handlers:    make(map[string]CommandHandler[Command]),
		middlewares: make([]CommandHandlerMiddleware, 0),
		stopCh:      make(chan struct{}),
		drainCh:     make(chan struct{}),
		shardCount:  shardCount,
		shardKey:    aggregateShardKey,
	}
	for _, opt := range opts {
		opt(bus)
	}

	for i := 0; i < shardCount; i++ {
		bus.queues[i] = make(chan queuedCommand, bufferSize)
		go bus.worker(bus.queues[i])
	}

	return bus
}

// Dispatch enqueues cmd for the handler registered for its type and blocks
// until that handler returns. Commands with the same shard key (see
// [WithShardKey]) are routed to the same shard, and each shard is drained by a
// single worker, so they are never handled concurrently. Dispatch itself is
// safe to call concurrently, so a [ShardKey] must be too. It runs on the
// caller's goroutine, and a panic in it reaches the caller.
//
// The returned [AppendResult] carries the outcome of the append. The error is
// non-nil if ctx is cancelled before the command is enqueued or before the
// result arrives, if no handler is registered for the command's type, if the
// handler returns an error or panics, or if the bus has been stopped. Once the
// bus is stopped the error wraps [ErrCommandBusClosed], including for a call
// already parked waiting to enqueue.
func (b *CommandBus) Dispatch(ctx context.Context, cmd Command) (AppendResult, error) {
	// The shard key is application code and may panic. Call it before
	// registering as in-flight: a panic between enqueueWG's Add and Done would
	// leave Stop waiting forever.
	shard := b.selectShard(ctx, cmd)

	// Registering as in-flight must be atomic with the stopCh check: sync.WaitGroup
	// forbids an Add that races a Wait, and Stop calls Wait as soon as it has closed
	// stopCh. Stop takes the write lock to close, so it waits out every reader here
	// and every Add happens-before the close. Concurrent dispatches hold the read
	// lock together and do not serialize.
	//
	// enqueueWG is a second, narrower counter covering only the enqueue
	// attempt below, not the full dispatch. Stop waits for it to drain before
	// telling workers it's safe to exit: since this Add is under the same
	// lock as the stopCh check, Stop cannot observe enqueueWG at zero while a
	// Dispatch that saw stopCh open is still able to reach the send below, so
	// a worker can never disappear out from under a send already in flight.
	// The enqueue select itself deliberately stays lock-free -- it can block
	// on a full channel, and it must stay reachable by Stop's stopCh close so
	// a Dispatch stuck waiting for buffer space is not left waiting on a
	// worker that may itself be stuck.
	b.mu.RLock()
	select {
	case <-b.stopCh:
		b.mu.RUnlock()
		return AppendResult{}, fmt.Errorf("dispatch command %T for aggregate %q: %w", cmd, cmd.AggregateID(), ErrCommandBusClosed)
	default:
	}
	b.wg.Add(1)
	b.enqueueWG.Add(1)
	b.mu.RUnlock()
	defer b.wg.Done()

	responseCh := make(chan commandResult, 1)

	// Enqueue the command with the response channel
	select {
	case b.queues[shard] <- queuedCommand{Ctx: ctx, Command: cmd, ResponseCh: responseCh}:
		b.enqueueWG.Done()
		// Wait for processing result
	case <-b.stopCh:
		b.enqueueWG.Done()
		return AppendResult{}, fmt.Errorf("dispatch command %T for aggregate %q: %w", cmd, cmd.AggregateID(), ErrCommandBusClosed)
	case <-ctx.Done():
		b.enqueueWG.Done()
		return AppendResult{}, fmt.Errorf("dispatch command %T for aggregate %q: %w", cmd, cmd.AggregateID(), ctx.Err()) // Context timeout before enqueueing
	}

	select {
	case result := <-responseCh:
		if result.Err != nil {
			return result.Result, fmt.Errorf("dispatch command %T for aggregate %q: %w", cmd, cmd.AggregateID(), result.Err)
		}
		return result.Result, nil
	case <-ctx.Done():
		return AppendResult{}, fmt.Errorf("dispatch command %T for aggregate %q: %w", cmd, cmd.AggregateID(), ctx.Err()) // Context timeout/cancellation
	}
}

// worker processes commands from a single shard's queue. It exits on drainCh
// rather than stopCh: drainCh only closes once Stop has confirmed, via
// enqueueWG, that no Dispatch can possibly send to this queue again, so a
// command already sitting in the buffer at that point is guaranteed to still
// be picked up here rather than abandoned in a channel nothing reads.
func (b *CommandBus) worker(queue chan queuedCommand) {

	for {
		var cmd queuedCommand

		select {
		case cmd = <-queue:
		case <-b.drainCh:
			// drain whatever is still queued, then exit
			select {
			case cmd = <-queue:
			default:
				return
			}
		}

		// Skip a command whose context ended while it was queued: its Dispatch
		// has already returned, or is about to return, ctx.Err(), so running the
		// handler would commit a command the caller was told failed. A context
		// that ends once the handler is running is left to the handler, which
		// receives it and passes it on to the store.
		if err := cmd.Ctx.Err(); err != nil {
			cmd.ResponseCh <- commandResult{Result: AppendResult{}, Err: err}
			continue
		}

		h, exists := b.handlerFor(cmd.Command.CommandType())

		if !exists {
			cmd.ResponseCh <- commandResult{
				Result: AppendResult{},
				Err: fmt.Errorf(
					"dispatch command %s for aggregate %q: %w",
					cmd.Command.CommandType(), cmd.Command.AggregateID(), ErrHandlerNotRegistered,
				),
			}
			continue
		}

		func() {
			defer func() {
				if r := recover(); r != nil {

					var panicErr error

					if e, ok := r.(error); ok {
						panicErr = e
					} else {
						panicErr = fmt.Errorf("panic: %v", r)
					}

					err := errors.Join(panicErr, ErrHandlerPanicked)

					cmd.ResponseCh <- commandResult{
						Result: AppendResult{},
						//TODO improve the error. should it just be "UnrecoverableErr when handling Command ?
						Err: fmt.Errorf(
							"handling command %s for aggregate %q: %w",
							cmd.Command.CommandType(), cmd.Command.AggregateID(), err,
						),
					}
				}
			}()

			res, err := h(cmd.Ctx, cmd.Command)
			cmd.ResponseCh <- commandResult{Result: res, Err: err}
		}()
	}
}

// handlerFor returns the handler registered for cmdName, and reports whether one
// exists. The lock is held only for the map lookup, never for the handler call,
// so a slow handler cannot block Register.
func (b *CommandBus) handlerFor(cmdName string) (CommandHandler[Command], bool) {
	b.mu.RLock()
	defer b.mu.RUnlock()
	h, ok := b.handlers[cmdName]
	return h, ok
}

// selectShard returns the index of the queue cmd goes to: the hash of its
// [ShardKey] modulo the shard count. The modulus is taken in uint64 so the
// result is never negative: converting the 32-bit hash to int first
// sign-flips it on platforms where int is 32 bits wide.
func (b *CommandBus) selectShard(ctx context.Context, cmd Command) int {
	hash := fnv.New32a()
	hash.Write([]byte(b.shardKey(ctx, cmd)))
	return int(uint64(hash.Sum32()) % uint64(b.shardCount))
}

// Register installs handler as the handler for command type C on b. The
// registration key is C's [Command.CommandType], so there are no manual type
// strings to keep in sync. Register panics with
// [ErrDuplicateHandler] if a handler for C is already registered.
//
// The middleware chain is applied here, at registration time, from the
// middlewares added via [CommandBus.Use] up to this point — so call Use first.
// Register is safe to call on a bus that is already dispatching, though wiring
// every handler during startup is the expected pattern.
//
// Example:
//
//	Register(bus, fooHandler)
func Register[C Command](b *CommandBus, handler CommandHandler[C]) {
	var zero C
	cmdName := zero.CommandType()
	b.mu.Lock()
	defer b.mu.Unlock()

	if _, exists := b.handlers[cmdName]; exists {
		panic(fmt.Errorf("handler already registered for command type %s %w", cmdName, ErrDuplicateHandler))
	}

	h := CommandHandler[Command](func(ctx context.Context, cmd Command) (AppendResult, error) {
		c, ok := cmd.(C)
		if !ok {
			return AppendResult{}, fmt.Errorf("expected command type %s but got %T", cmdName, cmd)
		}
		return handler(ctx, c)
	})
	for i := len(b.middlewares) - 1; i >= 0; i-- {
		h = b.middlewares[i](h)
	}
	b.handlers[cmdName] = h
}

// Stop shuts down the bus. It stops accepting new commands, lets the workers
// finish whatever is already queued, and waits for every in-flight [CommandBus.Dispatch]
// to return before it does.
//
// A Dispatch racing Stop either completes normally or fails with an error
// wrapping [ErrCommandBusClosed]; it never panics. Stop is idempotent and safe
// to call concurrently, but the bus cannot be restarted afterwards.
func (b *CommandBus) Stop() {
	// Close under b.mu so it cannot land between Dispatch's stopCh check and its
	// wg/enqueueWG Add. Once this returns, every subsequent Dispatch observes
	// stopCh closed and bails out without touching either WaitGroup, so both
	// see a final count.
	b.mu.Lock()
	b.stopOnce.Do(func() { close(b.stopCh) })
	b.mu.Unlock()

	// Every Dispatch that got past the check above either sends on its shard
	// queue, or bails out via stopCh/ctx.Done, before it calls enqueueWG.Done.
	// Once this returns, no send to any shard queue can ever happen again, so
	// it's safe to let the workers drain what's left and exit.
	b.enqueueWG.Wait()
	b.drainOnce.Do(func() { close(b.drainCh) })

	b.wg.Wait()
}
