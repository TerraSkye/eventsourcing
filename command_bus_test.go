package eventsourcing

import (
	"context"
	"errors"
	"fmt"
	"hash/fnv"
	"runtime"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

// ---- Test Stubs ----

type testCmd struct {
	ID string
}

func (c testCmd) AggregateID() string { return c.ID }

func (c testCmd) CommandType() string { return "testCmd" }

type testCmd2 struct {
	ID string
}

func (c testCmd2) AggregateID() string { return c.ID }

func (c testCmd2) CommandType() string { return "testCmd2" }

// ---- Tests ----

func TestCommandBus_Success(t *testing.T) {
	bus := NewCommandBus(10, 2)

	Register(bus, func(ctx context.Context, cmd testCmd) (AppendResult, error) {
		return AppendResult{}, nil
	})

	ctx := context.Background()
	_, err := bus.Dispatch(ctx, testCmd{ID: "abc"})

	if err != nil {
		t.Fatalf("expected nil error, got %v", err)
	}

	bus.Stop()
}

func TestCommandBus_NoHandler(t *testing.T) {
	bus := NewCommandBus(10, 1)

	_, err := bus.Dispatch(context.Background(), testCmd{ID: "missing"})

	if err == nil || err.Error() == "" {
		t.Fatalf("expected error for missing handler")
	}

	bus.Stop()
}

func TestCommandBus_HandlerPanic(t *testing.T) {
	bus := NewCommandBus(10, 1)

	Register(bus, func(ctx context.Context, cmd testCmd) (AppendResult, error) {
		panic("boom")
	})

	_, err := bus.Dispatch(context.Background(), testCmd{ID: "x"})

	if err == nil || err.Error() == "" {
		t.Fatalf("expected panic recovery error")
	}

	bus.Stop()
}

// TestCommandBus_HandlerPanicWithError covers the branch where the recovered
// panic value already is an error (as opposed to TestCommandBus_HandlerPanic's
// string panic), so the worker uses it directly instead of wrapping it with
// fmt.Errorf("panic: %v", r).
func TestCommandBus_HandlerPanicWithError(t *testing.T) {
	bus := NewCommandBus(10, 1)

	boom := errors.New("boom")
	Register(bus, func(ctx context.Context, cmd testCmd) (AppendResult, error) {
		panic(boom)
	})

	_, err := bus.Dispatch(context.Background(), testCmd{ID: "x"})
	if err == nil {
		t.Fatalf("expected panic recovery error")
	}
	if !errors.Is(err, boom) {
		t.Fatalf("expected error chain to contain the panicked error, got: %v", err)
	}
	if !errors.Is(err, ErrHandlerPanicked) {
		t.Fatalf("expected error chain to contain ErrHandlerPanicked, got: %v", err)
	}

	bus.Stop()
}

func TestCommandBus_ContextCancelBeforeEnqueue(t *testing.T) {
	bus := NewCommandBus(0, 1) // zero buffer so enqueue blocks

	Register(bus, func(ctx context.Context, cmd testCmd) (AppendResult, error) {
		return AppendResult{}, nil
	})

	// Cancel immediately
	ctx, cancel := context.WithCancel(context.Background())
	cancel()

	_, err := bus.Dispatch(ctx, testCmd{ID: "slow"})
	if !errors.Is(err, context.Canceled) {
		t.Fatalf("expected context.Canceled, got %v", err)
	}

	bus.Stop()
}

func TestCommandBus_ContextCancelWhileWaiting(t *testing.T) {
	bus := NewCommandBus(10, 1)

	Register(bus, func(ctx context.Context, cmd testCmd) (AppendResult, error) {
		time.Sleep(200 * time.Millisecond)
		return AppendResult{}, nil
	})

	ctx, cancel := context.WithTimeout(context.Background(), 50*time.Millisecond)
	defer cancel()

	_, err := bus.Dispatch(ctx, testCmd{ID: "slow-op"})
	if err == nil {
		t.Fatalf("expected timeout error")
	}

	bus.Stop()
}

// TestCommandBus_ContextCancelWhileQueued asserts that a command whose context
// ends while it waits behind another command on its shard is never handled.
// Its Dispatch returns the context's error, so running it anyway would commit
// a command the caller was told failed.
func TestCommandBus_ContextCancelWhileQueued(t *testing.T) {
	bus := NewCommandBus(10, 1)
	defer bus.Stop()

	started := make(chan struct{})
	release := make(chan struct{})
	var handled atomic.Int32
	Register(bus, func(ctx context.Context, cmd testCmd) (AppendResult, error) {
		switch cmd.ID {
		case "blocker":
			close(started)
			<-release // occupy the single worker
		case "queued":
			handled.Add(1)
		}
		return AppendResult{}, nil
	})

	blockerErr := make(chan error, 1)
	go func() {
		_, err := bus.Dispatch(context.Background(), testCmd{ID: "blocker"})
		blockerErr <- err
	}()
	<-started

	ctx, cancel := context.WithCancel(context.Background())
	queuedErr := make(chan error, 1)
	go func() {
		_, err := bus.Dispatch(ctx, testCmd{ID: "queued"})
		queuedErr <- err
	}()

	// Cancel only once the command is in the queue, behind the blocker.
	for len(bus.queues[0]) == 0 {
		runtime.Gosched()
	}
	cancel()
	if err := <-queuedErr; !errors.Is(err, context.Canceled) {
		t.Fatalf("expected context.Canceled, got %v", err)
	}

	close(release)
	if err := <-blockerErr; err != nil {
		t.Fatalf("blocker dispatch: %v", err)
	}

	// The shard handles its commands in order, so once this one returns the
	// worker is past the cancelled one.
	if _, err := bus.Dispatch(context.Background(), testCmd{ID: "after"}); err != nil {
		t.Fatalf("dispatch after cancelled command: %v", err)
	}

	if n := handled.Load(); n != 0 {
		t.Fatalf("handler ran %d times for a cancelled command, want 0", n)
	}
}

func TestRegister_DuplicateHandlerPanics(t *testing.T) {
	bus := NewCommandBus(10, 1)

	Register(bus, func(ctx context.Context, cmd testCmd) (AppendResult, error) {
		return AppendResult{}, nil
	})

	defer func() {
		if r := recover(); r == nil {
			t.Fatalf("expected panic on duplicate handler")
		}
	}()

	Register(bus, func(ctx context.Context, cmd testCmd) (AppendResult, error) {
		return AppendResult{}, nil
	})
}

// TestRegister_HandlerTypeMismatchReturnsError covers Register's generated
// wrapper's own type assertion (cmd.(C)) failing. In normal use this can't
// happen — the worker only ever looks a handler up by the same
// [Command.CommandType] string Register derived it from — so this calls the wrapper directly (fetched via
// handlerFor, bypassing the worker's cmdName-matching) with a command of a
// different concrete type to exercise the defensive check itself.
func TestRegister_HandlerTypeMismatchReturnsError(t *testing.T) {
	bus := NewCommandBus(10, 1)

	Register(bus, func(ctx context.Context, cmd testCmd) (AppendResult, error) {
		return AppendResult{}, nil
	})

	cmdName := testCmd{}.CommandType()
	h, ok := bus.handlerFor(cmdName)
	if !ok {
		t.Fatalf("expected a handler registered for %s", cmdName)
	}

	_, err := h(context.Background(), testCmd2{ID: "mismatched"})
	if err == nil {
		t.Fatalf("expected an error for a command type mismatch")
	}
	if !strings.Contains(err.Error(), "expected command type") {
		t.Fatalf("expected a type-mismatch error, got: %v", err)
	}

	bus.Stop()
}

func TestCommandBus_Stop(t *testing.T) {
	bus := NewCommandBus(10, 1)

	Register(bus, func(ctx context.Context, cmd testCmd) (AppendResult, error) {
		return AppendResult{}, nil
	})

	// Dispatch something before stopping
	_, err := bus.Dispatch(context.Background(), testCmd{ID: "x"})
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}

	bus.Stop()

	// Now dispatch must fail
	_, err = bus.Dispatch(context.Background(), testCmd{ID: "x"})
	if err == nil {
		t.Fatalf("expected error after Stop")
	}
}

func TestCommandBus_ShardDeterministic(t *testing.T) {
	bus := NewCommandBus(10, 3)

	ctx := context.Background()
	s1 := bus.selectShard(ctx, testCmd{ID: "abc"})
	s2 := bus.selectShard(ctx, testCmd{ID: "abc"})
	s3 := bus.selectShard(ctx, testCmd{ID: "xyz"})

	if s1 != s2 {
		t.Fatalf("shard hashing not deterministic")
	}
	if s1 == s3 {
		t.Fatalf("different IDs should likely map to different shards")
	}

	bus.Stop()
}

func TestNewCommandBus(t *testing.T) {
	type args struct {
		bufferSize int
		shardCount int
	}
	tests := []struct {
		name string
		args args
		want int
	}{
		{
			name: "a minimum of 1 shard is present",
			args: args{
				bufferSize: 1,
				shardCount: 0,
			},
			want: 1,
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got := NewCommandBus(tt.args.bufferSize, tt.args.shardCount).shardCount
			if got != tt.want {
				t.Errorf("NewCommandBus(%v, %v).shardCount = %v, want %v", tt.args.bufferSize, tt.args.shardCount, got, tt.want)
			}
		})
	}
}

type stopProbeCmd struct{ ID string }

func (c stopProbeCmd) AggregateID() string { return c.ID }

func (c stopProbeCmd) CommandType() string { return "stopProbeCmd" }

// TestCommandBus_StopDoesNotPanicPendingDispatch asserts that a Dispatch parked
// on the queue send when Stop runs is either processed or fails with
// ErrCommandBusClosed. It must never panic the sender, which is what closing the
// shard queues used to do.
func TestCommandBus_StopDoesNotPanicPendingDispatch(t *testing.T) {
	// Unbuffered queue, single shard: every Dispatch beyond the one the worker
	// picked up parks on the channel send.
	bus := NewCommandBus(0, 1)

	release := make(chan struct{})
	var once sync.Once
	Register(bus, func(ctx context.Context, cmd stopProbeCmd) (AppendResult, error) {
		<-release // occupy the single worker
		return AppendResult{}, nil
	})

	const dispatchers = 32
	var wg sync.WaitGroup
	errCh := make(chan error, dispatchers)

	for i := 0; i < dispatchers; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			_, err := bus.Dispatch(context.Background(), stopProbeCmd{ID: "agg-1"})
			errCh <- err
		}()
	}

	// Give the dispatchers time to block on the queue send.
	time.Sleep(100 * time.Millisecond)

	go func() {
		// Let Stop's wg.Wait() finish once it gets there.
		time.Sleep(200 * time.Millisecond)
		once.Do(func() { close(release) })
	}()

	bus.Stop() // must not panic the senders parked on the queue

	wg.Wait()
	close(errCh)

	for err := range errCh {
		if err != nil && !errors.Is(err, ErrCommandBusClosed) {
			t.Fatalf("unexpected dispatch error: %v", err)
		}
	}
}

// TestCommandBus_StopIsIdempotent guards the sync.Once around close(stopCh); a
// second Stop used to panic with "close of closed channel".
func TestCommandBus_StopIsIdempotent(t *testing.T) {
	bus := NewCommandBus(10, 1)

	Register(bus, func(ctx context.Context, cmd testCmd) (AppendResult, error) {
		return AppendResult{}, nil
	})

	bus.Stop()
	bus.Stop() // must not panic
}

// Command types used only by TestCommandBus_RegisterWhileDispatching. Each
// Register call writes a new key into bus.handlers, which is what used to race
// with the worker goroutine's read.
type raceCmdA struct{ ID string }

func (c raceCmdA) AggregateID() string { return c.ID }

func (c raceCmdA) CommandType() string { return "raceCmdA" }

type raceCmdB struct{ ID string }

func (c raceCmdB) AggregateID() string { return c.ID }

func (c raceCmdB) CommandType() string { return "raceCmdB" }

type raceCmdC struct{ ID string }

func (c raceCmdC) AggregateID() string { return c.ID }

func (c raceCmdC) CommandType() string { return "raceCmdC" }

type raceCmdD struct{ ID string }

func (c raceCmdD) AggregateID() string { return c.ID }

func (c raceCmdD) CommandType() string { return "raceCmdD" }

type raceCmdE struct{ ID string }

func (c raceCmdE) AggregateID() string { return c.ID }

func (c raceCmdE) CommandType() string { return "raceCmdE" }

// TestCommandBus_RegisterWhileDispatching asserts the concurrency contract the
// CommandBus godoc promises: the type carries "synchronization mechanisms for
// safe concurrent access" and Dispatch "is safe to call concurrently".
// Registering a handler on a live bus while commands are in flight must
// therefore be race-free. The worker's map read used to be unguarded, which
// aborted the process with "fatal error: concurrent map read and map write".
func TestCommandBus_RegisterWhileDispatching(t *testing.T) {
	for i := 0; i < 50; i++ {
		bus := NewCommandBus(64, 1)

		Register(bus, func(ctx context.Context, cmd raceCmdA) (AppendResult, error) {
			return AppendResult{}, nil
		})

		// Keep the worker busy reading b.handlers, and signal once it is
		// actually draining the queue so the registrations below overlap it.
		var wg sync.WaitGroup
		running := make(chan struct{})
		stop := make(chan struct{})
		wg.Add(1)
		go func() {
			defer wg.Done()
			var once sync.Once
			for {
				select {
				case <-stop:
					return
				default:
				}
				if _, err := bus.Dispatch(context.Background(), raceCmdA{ID: "a"}); err != nil {
					return
				}
				once.Do(func() { close(running) })
			}
		}()

		<-running

		// Concurrently register further handlers, each writing b.handlers.
		Register(bus, func(ctx context.Context, cmd raceCmdB) (AppendResult, error) {
			return AppendResult{}, nil
		})
		Register(bus, func(ctx context.Context, cmd raceCmdC) (AppendResult, error) {
			return AppendResult{}, nil
		})
		Register(bus, func(ctx context.Context, cmd raceCmdD) (AppendResult, error) {
			return AppendResult{}, nil
		})
		Register(bus, func(ctx context.Context, cmd raceCmdE) (AppendResult, error) {
			return AppendResult{}, nil
		})

		close(stop)
		wg.Wait()
		bus.Stop()
	}
}

type benchCmd struct{ ID string }

func (c benchCmd) AggregateID() string { return c.ID }

func (c benchCmd) CommandType() string { return "benchCmd" }

// benchmarkDispatch measures end-to-end Dispatch throughput. Dispatch is
// synchronous, so this covers the whole round trip: the stopCh check and wg.Add
// under b.mu, the queue send, worker pickup, the handler, and the response
// receive.
func benchmarkDispatch(b *testing.B, shards, parallelism int) {
	bus := NewCommandBus(1024, shards)
	defer bus.Stop()

	Register(bus, func(ctx context.Context, cmd benchCmd) (AppendResult, error) {
		return AppendResult{}, nil
	})

	ids := make([]string, 512)
	for i := range ids {
		ids[i] = "agg-" + strconv.Itoa(i)
	}

	ctx := context.Background()
	if parallelism > 0 {
		b.SetParallelism(parallelism)
	}
	b.ResetTimer()
	b.RunParallel(func(pb *testing.PB) {
		i := 0
		for pb.Next() {
			if _, err := bus.Dispatch(ctx, benchCmd{ID: ids[i%len(ids)]}); err != nil {
				b.Fatal(err)
			}
			i++
		}
	})
}

func BenchmarkCommandBusDispatchShards1(b *testing.B)  { benchmarkDispatch(b, 1, 0) }
func BenchmarkCommandBusDispatchShards8(b *testing.B)  { benchmarkDispatch(b, 8, 0) }
func BenchmarkCommandBusDispatchShards32(b *testing.B) { benchmarkDispatch(b, 32, 0) }

// BenchmarkCommandBusDispatchContended oversubscribes GOMAXPROCS 32x so every
// dispatcher contends for the b.mu that orders wg.Add against Stop's wg.Wait.
func BenchmarkCommandBusDispatchContended(b *testing.B) { benchmarkDispatch(b, 16, 32) }

type bufferedRaceCmd struct{ ID string }

func (c bufferedRaceCmd) AggregateID() string { return c.ID }

func (c bufferedRaceCmd) CommandType() string { return "bufferedRaceCmd" }

// TestCommandBus_BufferedStopRaceHangsDispatch probes a race between Dispatch
// and Stop on a *buffered* shard queue (bufferSize > 0, the configuration the
// NewCommandBus doc example itself uses).
//
// Dispatch's enqueue step is a select between sending on the shard channel
// and stopCh. Once Stop closes stopCh, the worker can observe the (still
// empty) queue and exit for good -- but a Dispatch goroutine that already
// passed its *earlier* stopCh check (and so already counted itself in b.wg)
// can still reach the enqueue select afterward. With a buffered channel, the
// send there succeeds even with zero readers, so Go's select can pick the
// send case instead of the also-ready stopCh case. The command is then
// buffered forever in an abandoned channel: no worker will ever read it, so
// a Dispatch called with a context that has no deadline (context.Background,
// extremely common) blocks forever on <-responseCh, and Stop's wg.Wait()
// blocks forever right alongside it, since that Dispatch call's wg.Done
// (deferred) never runs.
//
// This test hammers that window across many independent buses/goroutines and
// fails if Stop (or the racing Dispatch) is ever still blocked after a
// generous deadline -- something that should be impossible per the Stop doc
// comment ("Dispatch racing Stop either completes normally or fails with an
// error wrapping ErrCommandBusClosed").
func TestCommandBus_BufferedStopRaceHangsDispatch(t *testing.T) {
	const trials = 2000

	for i := range trials {
		bus := NewCommandBus(1, 1) // buffered shard queue, matches doc example shape
		Register(bus, func(ctx context.Context, cmd bufferedRaceCmd) (AppendResult, error) {
			return AppendResult{}, nil
		})

		var dispatchDone int32
		go func() {
			_, _ = bus.Dispatch(context.Background(), bufferedRaceCmd{ID: fmt.Sprintf("agg-%d", i)})
			atomic.StoreInt32(&dispatchDone, 1)
		}()

		stopDone := make(chan struct{})
		go func() {
			bus.Stop()
			close(stopDone)
		}()

		select {
		case <-stopDone:
		case <-time.After(500 * time.Millisecond):
			t.Fatalf("trial %d: bus.Stop() hung -- a Dispatch is stuck holding wg after its command was "+
				"enqueued into a shard channel whose worker already exited (dispatchDone=%d)",
				i, atomic.LoadInt32(&dispatchDone))
		}

		if atomic.LoadInt32(&dispatchDone) == 0 {
			// Stop() returned (so wg reached zero) yet the dispatch goroutine
			// hasn't flipped its flag -- give it a brief grace period for the
			// scheduler, then fail if it's still not done.
			deadline := time.After(1500 * time.Millisecond)
			for atomic.LoadInt32(&dispatchDone) == 0 {
				select {
				case <-deadline:
					t.Fatalf("trial %d: bus.Stop() returned but the concurrent Dispatch never returned", i)
				default:
					time.Sleep(time.Millisecond)
				}
			}
		}
	}
}

// TestCommandBus_BufferedStopRaceParallel is the same probe run with many
// concurrent goroutines per trial to widen the scheduling window further.
func TestCommandBus_BufferedStopRaceParallel(t *testing.T) {
	const trials = 50
	const dispatchersPerTrial = 20

	for i := 0; i < trials; i++ {
		bus := NewCommandBus(dispatchersPerTrial, 1)
		Register(bus, func(ctx context.Context, cmd bufferedRaceCmd) (AppendResult, error) {
			return AppendResult{}, nil
		})

		var wg sync.WaitGroup
		for d := 0; d < dispatchersPerTrial; d++ {
			wg.Add(1)
			go func(d int) {
				defer wg.Done()
				_, _ = bus.Dispatch(context.Background(), bufferedRaceCmd{ID: fmt.Sprintf("agg-%d-%d", i, d)})
			}(d)
		}

		stopDone := make(chan struct{})
		go func() {
			bus.Stop()
			close(stopDone)
		}()

		select {
		case <-stopDone:
		case <-time.After(1 * time.Second):
			t.Fatalf("trial %d: bus.Stop() hung with %d concurrent dispatchers racing it", i, dispatchersPerTrial)
		}

		waitDone := make(chan struct{})
		go func() {
			wg.Wait()
			close(waitDone)
		}()
		select {
		case <-waitDone:
		case <-time.After(1 * time.Second):
			t.Fatalf("trial %d: a Dispatch call never returned after Stop completed", i)
		}
	}
}

// selectShard converted the 32-bit FNV hash to int before taking the modulus.
// Where int is 32 bits wide, a hash of 1<<31 or more became negative, so did
// the shard index, and Dispatch panicked indexing b.queues. The negative
// case only occurs on 32-bit platforms; run with GOARCH=386 to exercise it.
func TestCommandBus_SelectShardInRangeForHighHashes(t *testing.T) {
	bus := NewCommandBus(1, 3)
	defer bus.Stop()

	checked := 0
	for i := 0; checked < 100; i++ {
		id := "aggregate-" + strconv.Itoa(i)
		h := fnv.New32a()
		h.Write([]byte(id))
		if h.Sum32() < 1<<31 {
			continue
		}
		checked++

		if shard := bus.selectShard(context.Background(), testCmd{ID: id}); shard < 0 || shard >= bus.shardCount {
			t.Fatalf("selectShard(%q) = %d, want a shard in [0, %d)", id, shard, bus.shardCount)
		}
	}
}

type shardTenantKey struct{}

// tenantShardKey routes on a tenant from ctx plus the AggregateID, the way
// an application whose StreamNamer adds the tenant would.
func tenantShardKey(ctx context.Context, cmd Command) string {
	tenant, _ := ctx.Value(shardTenantKey{}).(string)
	return tenant + "/" + cmd.AggregateID()
}

// TestCommandBus_WithShardKey covers two tenants sending a command for the
// same AggregateID while the first is still running. With a shard key that
// includes the tenant, the second runs at once; with the default key both
// share a shard, so the second waits behind the first.
func TestCommandBus_WithShardKey(t *testing.T) {
	ctxA := context.WithValue(context.Background(), shardTenantKey{}, "a")
	cmd := testCmd{ID: "settings"}

	// A second tenant whose key lands on another shard than tenant a's. The
	// bus that picks it routes on the tenant, whatever key a subtest uses.
	picker := NewCommandBus(10, 16, WithShardKey(tenantShardKey))
	defer picker.Stop()
	var ctxB context.Context
	for i := 0; ctxB == nil; i++ {
		c := context.WithValue(context.Background(), shardTenantKey{}, "b"+strconv.Itoa(i))
		if picker.selectShard(c, cmd) != picker.selectShard(ctxA, cmd) {
			ctxB = c
		}
	}

	run := func(t *testing.T, opts ...CommandBusOption) (secondErr error) {
		t.Helper()
		bus := NewCommandBus(10, 16, opts...)
		defer bus.Stop()

		started, release := make(chan struct{}), make(chan struct{})
		Register(bus, func(ctx context.Context, _ testCmd) (AppendResult, error) {
			if ctx.Value(shardTenantKey{}) == "a" {
				close(started)
				<-release
			}
			return AppendResult{}, nil
		})

		firstDone := make(chan error, 1)
		go func() { _, err := bus.Dispatch(ctxA, cmd); firstDone <- err }()
		<-started

		ctx, cancel := context.WithTimeout(ctxB, 200*time.Millisecond)
		defer cancel()
		_, secondErr = bus.Dispatch(ctx, cmd)

		close(release)
		if err := <-firstDone; err != nil {
			t.Fatalf("first Dispatch() error = %v", err)
		}
		return secondErr
	}

	t.Run("a shard key with the tenant runs the second tenant at once", func(t *testing.T) {
		if err := run(t, WithShardKey(tenantShardKey)); err != nil {
			t.Errorf("second Dispatch() error = %v, want nil", err)
		}
	})

	t.Run("the default key makes the second tenant wait", func(t *testing.T) {
		if err := run(t); !errors.Is(err, context.DeadlineExceeded) {
			t.Errorf("second Dispatch() error = %v, want context.DeadlineExceeded", err)
		}
	})

	t.Run("a nil key keeps the default", func(t *testing.T) {
		if err := run(t, WithShardKey(nil)); !errors.Is(err, context.DeadlineExceeded) {
			t.Errorf("second Dispatch() error = %v, want context.DeadlineExceeded", err)
		}
	})
}

// TestCommandBus_ShardKeyPanic covers a shard key that panics, for instance
// because ctx carries no tenant. The panic reaches the caller of Dispatch,
// and a caller that recovers it can still stop the bus.
func TestCommandBus_ShardKeyPanic(t *testing.T) {
	bus := NewCommandBus(10, 4, WithShardKey(func(context.Context, Command) string {
		panic("no tenant in context")
	}))

	func() {
		defer func() {
			if r := recover(); r != "no tenant in context" {
				t.Errorf("recover() = %v, want the shard key's panic", r)
			}
		}()
		_, _ = bus.Dispatch(context.Background(), testCmd{ID: "settings"})
	}()

	stopped := make(chan struct{})
	go func() { bus.Stop(); close(stopped) }()
	select {
	case <-stopped:
	case <-time.After(2 * time.Second):
		t.Fatal("Stop() did not return after a shard key panicked")
	}
}
