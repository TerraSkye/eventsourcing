package automation

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"sync"
	"time"

	"github.com/cenkalti/backoff/v4"
	"github.com/google/uuid"
	"github.com/terraskye/eventsourcing"
)

// Default values for [Definition]'s tuning fields.
const (
	DefaultBatchSize    = 10
	DefaultLease        = time.Minute
	DefaultPollInterval = 5 * time.Second
	DefaultConcurrency  = 1
	DefaultMaxSegments  = 32

	// DefaultSegmentTerm is how long a held segment is kept while other
	// segments wait for an owner, before it is given back.
	DefaultSegmentTerm = 30 * time.Second
)

// Phase is what an automation is doing.
type Phase int

const (
	// Starting means [Runner.Run] has not checked its dependencies yet.
	Starting Phase = iota

	// Waiting means a dependency is not live, so the automation does not
	// claim work. [Status.WaitingFor] names the dependency.
	Waiting

	// Idle means the dependencies are live and the last check found
	// nothing to do.
	Idle

	// Working means the automation is processing claimed items.
	Working

	// Stalled means a dependency check or the scheduler failed; the
	// automation backs off and retries. [Status.LastError] has the error.
	Stalled

	// Paused means the automation is paused through its [Store], for every
	// instance: it claims nothing until it is resumed. Batches that were
	// running when it was paused finish.
	Paused
)

// String returns the phase's name.
func (p Phase) String() string {
	switch p {
	case Starting:
		return "starting"
	case Waiting:
		return "waiting"
	case Idle:
		return "idle"
	case Working:
		return "working"
	case Stalled:
		return "stalled"
	case Paused:
		return "paused"
	}
	return fmt.Sprintf("Phase(%d)", int(p))
}

// Status describes what an automation is doing on one instance, as
// reported by [Runner.Status] and published to the [Store]. Its shape
// follows projection.Status, so one dashboard reads both.
type Status struct {
	// Owner identifies the instance; the same ID it holds segments under.
	Owner string

	// Phase is what the automation is doing.
	Phase Phase

	// WaitingFor is the name of the dependency the automation is waiting
	// for while [Waiting], or "" otherwise.
	WaitingFor string

	// Processed counts the items whose work succeeded since the automation
	// started.
	Processed uint64

	// Failed counts the work attempts that returned an error since the
	// automation started.
	Failed uint64

	// Deferred counts the work attempts that returned [Deferred] since the
	// automation started. They are not failures.
	Deferred uint64

	// LastError is the error of the most recent failed check, scheduler
	// call or work attempt, or "" if there was none.
	LastError string

	// Age is how long ago this status was published, by the store's
	// clock. It is only set on a status returned by [Store.LoadStatuses].
	Age time.Duration
}

// Summary is what one [Runner.RunOnce] did.
type Summary struct {
	Processed, Failed, Deferred uint64

	// NextEligible is the earliest time a segment paused by [Deferred]
	// during the run becomes eligible again, or zero when none was
	// paused. It is the pause the scheduler applied, as returned by
	// [Scheduler.Drained], which for the default scheduler is at least
	// the end of the batch's item leases. A scheduler that runs the
	// automation on a timer can use it to decide whether to come back
	// sooner.
	NextEligible time.Time
}

// Definition describes an automation: the todo list it works off, the
// projection that keeps that list, how it does the work, and its tuning.
// The zero value for every optional field picks sensible defaults.
//
// An automation is usually a type next to its todo list, in the same
// package: it holds the list, the projection that keeps it and the
// dispatcher its commands go to, and describes itself with a Definition
// method. Work is a method too, so a test calls it without a runner:
//
//	type ShipOrders struct {
//		list *OrdersToShip
//		todo automation.Dependency
//		bus  eventsourcing.Dispatcher
//	}
//
//	func (a *ShipOrders) Definition() automation.Definition[ShippingTodo] {
//		return automation.Definition[ShippingTodo]{
//			Name:       "ship-orders",
//			TodoList:   a.list,
//			Projection: a.todo, // work only while the list is live
//			Work:       a.Work,
//		}
//	}
//
// Where the leases live is main's choice, as it is for the projection
// store, so main sets Store and hands the definition to [NewRunner]:
//
//	ship := shipping.NewShipOrders(list, todoRunner, commandBus).Definition()
//	ship.Store = postgres.NewAutomationStore(pool)
//	go automation.NewRunner(ship).Run(ctx)
//
// That is the whole default: competing consumers over the list, one item
// at a time per instance. Everything else is opt-in, and sits where it
// belongs: a list that implements [Segmented] gets one owner per segment,
// spread over the instances; Concurrency and OrderingKey shape how items of
// one segment run; a [Deferred] return from Work pauses a segment; a
// [Scheduler] replaces the default scheduling entirely.
type Definition[T any] struct {
	// Name identifies the automation in logs, in its [Status], and in the
	// [Store].
	Name string

	// TodoList is the repository the work comes from; see [TodoList]. If
	// it also implements [Segmented], the runner uses that.
	// Required unless Scheduler is set.
	TodoList TodoList[T]

	// Projection is the projection that keeps TodoList. The automation
	// only works while it is live, so it never acts on a list that is
	// still catching up; pass a *projection.Runner when the projection
	// runs in this program, or a *projection.Probe when it runs elsewhere.
	Projection Dependency

	// Store keeps segment leases and pauses for the default scheduler; it
	// decides how far they reach. memory.NewAutomationStore keeps them in
	// this process, which is right for tests and for an automation that
	// runs in one process only; the NewAutomationStore of the
	// sqlite, postgres and mysql packages share them between every process on the
	// same database. Required with TodoList.
	Store Store

	// Scheduler replaces the default scheduling with another source of
	// keyed work; see [Scheduler]. When set, TodoList and Store stay nil,
	// and without a Store the automation publishes no status, cannot be
	// paused with [Store.SetPaused], and does not appear on the dashboard.
	// [Runner.Status] still reports what this instance is doing.
	Scheduler Scheduler[T]

	// Work processes one claimed item; see [WorkFunc].
	Work WorkFunc[T]

	// OrderingKey is a promise about order. Items with the same key are
	// processed in claim order and never overtake each other: not when they
	// run in parallel with other keys, and not when one of them fails,
	// because a failed item holds back the rest of its key until its lease
	// expires. Items with different keys may run at once, up to
	// Concurrency. nil means every item is independent, which is right for
	// work with no chain in it. A constant key makes the whole segment
	// strictly ordered. Typical keys: an order, a product, a payment, a
	// shipment: the entity the target system sees a sequence of updates to.
	//
	// Concurrency is throughput; OrderingKey is the guarantee. With
	// Concurrency 1 and no key, items run one at a time but a failed item
	// does not hold back the next one.
	OrderingKey func(item T) string

	// WaitFor lists projections that must be live, besides Projection,
	// before the automation works. Use it when the work reads other read
	// models that must be up to date for it to decide correctly.
	WaitFor []Dependency

	// Concurrency is how many items of one segment run at once (an
	// unsegmented list is one segment). Items with the same OrderingKey
	// never run at once, whatever Concurrency is. Default
	// [DefaultConcurrency].
	Concurrency int

	// MaxSegments caps the segments this instance holds at once. When
	// most segments are idle it is the throughput setting: held segments
	// times Concurrency bounds the items outstanding. Default
	// [DefaultMaxSegments].
	MaxSegments int

	// BatchSize is how many items are claimed per segment at once. All of
	// them are leased from the moment of the claim, so BatchSize times the
	// time one item takes must stay well below Lease; an item whose lease
	// ran out while it waited in the batch is skipped, not run late.
	// Default [DefaultBatchSize].
	BatchSize int

	// Lease is how long claimed items are reserved for this instance, and
	// the deadline Work's context carries. An item whose work did not lead
	// to its removal from the todo list within the lease is claimed again:
	// too short a lease makes slow work run twice, too long a lease delays
	// the retry after a crash. Default [DefaultLease].
	Lease time.Duration

	// PollInterval is how long an idle automation waits before checking
	// for work again when nothing nudges it. With a todo list in the same
	// program nudges usually come first; with a todo list run elsewhere
	// the interval decides how quickly new work is picked up. Default
	// [DefaultPollInterval].
	PollInterval time.Duration

	// Logger receives the automation's transitions: waiting for a
	// dependency, stalled with its error, failed work, lost segments.
	// Nothing is logged per successful item or while idle. Default
	// slog.Default().
	Logger *slog.Logger
}

// Runner processes the items of a todo list: it asks its scheduler for
// work, runs the work for each item, and repeats. Create one with
// [NewRunner] and start it with [Runner.Run], or run it to completion with
// [Runner.RunOnce].
type Runner[T any] struct {
	d       Definition[T]
	sched   Scheduler[T]
	waitFor []Dependency
	nudge   chan struct{}
	owner   string // this instance, in the Store and on a dashboard

	mu     sync.Mutex
	status Status

	// The last status published to the Store, and when; only the loop of
	// Run or RunOnce touches these.
	published   Status
	publishedAt time.Time
}

// publishEvery is how often a runner publishes its status while nothing
// changes. A phase change is published at once: before the runner waits or
// backs off, and when it leaves the loop.
const publishEvery = time.Second

// NewRunner creates the runner d describes.
//
// It panics on wiring mistakes: an empty Name; a nil Projection or Work;
// neither TodoList nor Scheduler, or both; a TodoList without a Store. It
// logs once which capabilities it found on the list, so a list that was
// meant to be segmented but is not shows up at startup rather than in
// production.
func NewRunner[T any](d Definition[T]) *Runner[T] {
	switch {
	case d.Name == "":
		panic("automation: Definition.Name is required")
	case d.Projection == nil:
		panic(fmt.Sprintf("automation %q: Projection is required", d.Name))
	case d.Work == nil:
		panic(fmt.Sprintf("automation %q: Work is required", d.Name))
	case d.Scheduler == nil && d.TodoList == nil:
		panic(fmt.Sprintf("automation %q: TodoList or Scheduler is required", d.Name))
	case d.Scheduler != nil && (d.TodoList != nil || d.Store != nil):
		panic(fmt.Sprintf("automation %q: Scheduler excludes TodoList and Store", d.Name))
	case d.TodoList != nil && d.Store == nil:
		panic(fmt.Sprintf("automation %q: Store is required with TodoList; "+
			"use memory.NewAutomationStore for one process", d.Name))
	}
	if d.BatchSize <= 0 {
		d.BatchSize = DefaultBatchSize
	}
	if d.Lease <= 0 {
		d.Lease = DefaultLease
	}
	if d.PollInterval <= 0 {
		d.PollInterval = DefaultPollInterval
	}
	if d.Concurrency <= 0 {
		d.Concurrency = DefaultConcurrency
	}
	if d.MaxSegments <= 0 {
		d.MaxSegments = DefaultMaxSegments
	}
	if d.Logger == nil {
		d.Logger = slog.Default()
	}
	owner := uuid.NewString()
	sched := d.Scheduler
	if sched == nil {
		cs := newClaimScheduler(d, owner)
		d.Logger.LogAttrs(context.Background(), slog.LevelInfo, "automation configured",
			slog.String("automation", d.Name), slog.String("list", cs.capabilities()),
			slog.Int("concurrency", d.Concurrency), slog.Int("max_segments", d.MaxSegments))
		sched = cs
	}
	return &Runner[T]{
		d:       d,
		owner:   owner,
		sched:   sched,
		waitFor: append([]Dependency{d.Projection}, d.WaitFor...),
		nudge:   make(chan struct{}, 1),
	}
}

// Name returns the automation's name.
func (r *Runner[T]) Name() string { return r.d.Name }

// Run works until ctx is done, and then returns ctx.Err().
//
// Each round, Run checks that every dependency is live and asks the
// scheduler for work. Each batch runs in its own goroutine, Concurrency
// items at a time, one at a time per OrderingKey, and on its own: when a
// batch finishes, its segment can be claimed for again at once, while the
// batches of other segments are still running. If work was found, the
// next round starts right away; otherwise Run waits for the poll interval,
// a nudge, or a batch to finish. A dependency that is not live makes Run wait
// ([Waiting]); a failing check or scheduler call makes it back off from
// 0.5s up to 30s ([Stalled]); a failing work call is counted and logged,
// and its item comes back once its lease expires. Run never gives up.
//
// When a dependency implements [Watcher], Run registers the runner's
// Nudge with it, so the automation wakes up when the todo list changes.
// Call Run once per Runner. When ctx is done, Run waits for the running
// batches to stop, closes the scheduler, withdraws the status it published
// so the instance leaves [Store.LoadStatuses] at once, and returns.
func (r *Runner[T]) Run(ctx context.Context) error {
	f := &flight{}
	defer r.withdrawStatus(ctx)
	defer r.closeScheduler(ctx)
	defer f.wg.Wait()
	for _, dep := range r.waitFor {
		if w, ok := dep.(Watcher); ok {
			w.Watch(r.Nudge)
		}
	}

	retry := newRetryBackOff()
	released := false // segments given back for a pause
	for ctx.Err() == nil {
		r.saveStatus(ctx)
		paused, err := r.paused(ctx)
		if err != nil {
			r.stall(ctx, fmt.Errorf("check pause: %w", err), retry)
			continue
		}
		if paused {
			r.setPhase(Paused, "")
			// Give the segments back once the running batches are done,
			// so they are not held for nothing while paused.
			if !released && f.running() == 0 {
				r.closeScheduler(ctx)
				released = true
			}
			r.wait(ctx)
			continue
		}
		released = false

		dep, err := r.notLive(ctx)
		switch {
		case err != nil:
			r.stall(ctx, fmt.Errorf("check %s: %w", dep, err), retry)
			continue
		case dep != "":
			r.setWaiting(ctx, dep)
			r.wait(ctx)
			continue
		}

		batches, err := r.sched.Next(ctx)
		if err != nil {
			if ctx.Err() != nil {
				break
			}
			r.stall(ctx, fmt.Errorf("schedule: %w", err), retry)
			continue
		}
		retry.Reset()
		for _, b := range batches {
			r.start(ctx, f, b)
		}
		if len(batches) > 0 {
			r.setPhase(Working, "")
			continue
		}
		if f.running() > 0 {
			r.setPhase(Working, "")
		} else {
			r.setPhase(Idle, "")
		}
		r.wait(ctx)
	}
	return ctx.Err()
}

// RunOnce works until nothing is eligible, then gives every segment back
// and returns what it did. A paused automation does nothing and returns at
// once. It is the entry point for an automation that a timer or a cron job
// starts: claim and work whatever is pending, then stop. A dependency that
// is not live makes RunOnce wait for it; a failing check or scheduler call
// ends the run with that error; a failing work call is counted and its
// item comes back once its lease expires.
//
// RunOnce is done when the scheduler has nothing more, no batch is still
// running, and none finished since the scheduler was last asked, since a
// finished batch can leave its segment with more work.
func (r *Runner[T]) RunOnce(ctx context.Context) (Summary, error) {
	defer r.closeScheduler(ctx)
	f := &flight{}
	defer func() { r.saveStatusNow(context.WithoutCancel(ctx)) }()
	for {
		if err := ctx.Err(); err != nil {
			return f.finish(), err
		}
		r.saveStatus(ctx)
		paused, err := r.paused(ctx)
		if err != nil {
			r.setPhase(Stalled, err.Error())
			return f.finish(), fmt.Errorf("check pause: %w", err)
		}
		if paused {
			r.setPhase(Paused, "")
			return f.finish(), nil
		}
		dep, err := r.notLive(ctx)
		switch {
		case err != nil:
			r.setPhase(Stalled, err.Error())
			return f.finish(), fmt.Errorf("check %s: %w", dep, err)
		case dep != "":
			r.setWaiting(ctx, dep)
			r.wait(ctx)
			continue
		}

		drained := f.drainedCount()
		batches, err := r.sched.Next(ctx)
		if err != nil {
			r.setPhase(Stalled, err.Error())
			return f.finish(), fmt.Errorf("schedule: %w", err)
		}
		for _, b := range batches {
			r.start(ctx, f, b)
		}
		if len(batches) > 0 {
			r.setPhase(Working, "")
			continue
		}
		if f.running() == 0 && f.drainedCount() == drained {
			r.setPhase(Idle, "")
			return f.finish(), nil
		}
		r.wait(ctx) // a finishing batch nudges
	}
}

func (s *Summary) add(o Summary) {
	s.Processed += o.Processed
	s.Failed += o.Failed
	s.Deferred += o.Deferred
	if !o.NextEligible.IsZero() && (s.NextEligible.IsZero() || o.NextEligible.Before(s.NextEligible)) {
		s.NextEligible = o.NextEligible
	}
}

// paused reports whether the automation is paused through its Store. An
// automation with its own Scheduler has no Store and is never paused.
func (r *Runner[T]) paused(ctx context.Context) (bool, error) {
	if r.d.Store == nil {
		return false, nil
	}
	return r.d.Store.Paused(ctx, r.d.Name)
}

// saveStatus writes the status to the Store when the phase changed since the
// last write, or publishEvery has passed. A failed write is logged; the
// automation goes on. Nothing is written once ctx is done: Run then
// withdraws the status instead.
func (r *Runner[T]) saveStatus(ctx context.Context) {
	if r.d.Store == nil || ctx.Err() != nil {
		return
	}
	st := r.Status()
	if st.Phase == r.published.Phase && st.WaitingFor == r.published.WaitingFor &&
		time.Since(r.publishedAt) < publishEvery {
		return
	}
	r.writeStatus(ctx, st, r.statusTTL())
}

// saveStatusNow writes the status regardless of when it was last written.
func (r *Runner[T]) saveStatusNow(ctx context.Context) {
	if r.d.Store != nil {
		r.writeStatus(ctx, r.Status(), r.statusTTL())
	}
}

// withdrawStatus publishes the status with no ttl, so the instance leaves
// LoadStatuses at once instead of when its last status expires. It uses
// its own short context, since ctx is done when Run stops.
func (r *Runner[T]) withdrawStatus(ctx context.Context) {
	if r.d.Store != nil {
		r.writeStatus(context.WithoutCancel(ctx), r.Status(), 0)
	}
}

// statusTTL is how long a published status stays live: three poll
// intervals, since a runner that waits between polls publishes once per
// poll. A stall sleeps longer than that and adds its sleep, see stall.
func (r *Runner[T]) statusTTL() time.Duration {
	return 3 * max(r.d.PollInterval, publishEvery)
}

func (r *Runner[T]) writeStatus(ctx context.Context, st Status, ttl time.Duration) {
	pctx, cancel := context.WithTimeout(ctx, 5*time.Second)
	defer cancel()
	if err := r.d.Store.SaveStatus(pctx, r.d.Name, st, ttl); err != nil {
		r.d.Logger.LogAttrs(ctx, slog.LevelWarn, "automation status publish failed",
			slog.String("automation", r.d.Name), slog.String("error", err.Error()))
		return
	}
	r.published, r.publishedAt = st, time.Now()
}

// closeScheduler gives the scheduler a short, uncancelled context to
// release what it holds.
func (r *Runner[T]) closeScheduler(ctx context.Context) {
	cctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 5*time.Second)
	defer cancel()
	if err := r.sched.Close(cctx); err != nil {
		r.d.Logger.LogAttrs(cctx, slog.LevelWarn, "automation scheduler close failed",
			slog.String("automation", r.d.Name), slog.String("error", err.Error()))
	}
}

// notLive returns the name of the first dependency that is not live, or
// "" when all are. err is set when a dependency could not be checked; the
// name is then that dependency's.
func (r *Runner[T]) notLive(ctx context.Context) (string, error) {
	for _, dep := range r.waitFor {
		live, err := dep.IsLive(ctx)
		if err != nil {
			return dep.Name(), err
		}
		if !live {
			return dep.Name(), nil
		}
	}
	return "", nil
}

// flight is the batches a Run or RunOnce has started and not yet seen
// finish, and the summary of those that have.
type flight struct {
	wg      sync.WaitGroup
	mu      sync.Mutex
	active  int
	drained uint64 // batches finished so far
	sum     Summary
}

func (f *flight) running() int {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.active
}

func (f *flight) drainedCount() uint64 {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.drained
}

// finish waits for every batch and returns the summary of them all.
func (f *flight) finish() Summary {
	f.wg.Wait()
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.sum
}

// start runs b in its own goroutine. When it finishes, the scheduler hears
// that the segment drained and the runner is nudged, so the segment can be
// claimed for again without waiting for the other running batches.
func (r *Runner[T]) start(ctx context.Context, f *flight, b Batch[T]) {
	f.mu.Lock()
	f.active++
	f.mu.Unlock()
	f.wg.Add(1)
	go func() {
		defer f.wg.Done()
		s := r.runBatch(ctx, b)

		// The segment must be given back even when the run is stopping,
		// with any pause it asked for, so this does not use ctx.
		dctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 5*time.Second)
		until, err := r.sched.Drained(dctx, b.Key)
		if err != nil {
			r.d.Logger.LogAttrs(dctx, slog.LevelWarn, "automation scheduler drained failed",
				slog.String("automation", r.d.Name), slog.String("segment", b.Key), slog.String("error", err.Error()))
		}
		if !until.IsZero() {
			s.NextEligible = until
		}
		cancel()

		f.mu.Lock()
		f.active--
		f.drained++
		f.sum.add(s)
		f.mu.Unlock()
		r.Nudge()
	}()
}

// batchRun is the dispatch state of one segment's batch: a queue per
// ordering key, the keys in flight, and the keys parked by a failure.
type batchRun[T any] struct {
	mu      sync.Mutex
	order   []string // ordering keys in first-appearance order
	queues  map[string][]Item[T]
	inUse   map[string]bool
	parked  map[string]bool
	stopped bool // a deferral: start nothing more
	active  int
	sum     Summary
}

// runBatch runs b's items Concurrency at a time, never two of the same
// ordering key at once, in claim order within an ordering key. A failed item
// parks its ordering key for the rest of the batch, so a later item of the
// same chain cannot overtake it; a deferral stops the batch.
func (r *Runner[T]) runBatch(ctx context.Context, b Batch[T]) Summary {
	run := &batchRun[T]{queues: map[string][]Item[T]{}, inUse: map[string]bool{}, parked: map[string]bool{}}
	for i, it := range b.Items {
		sk := fmt.Sprint(i) // no OrderingKey: every item is its own chain
		if r.d.OrderingKey != nil {
			sk = r.d.OrderingKey(it.Value)
		}
		if _, ok := run.queues[sk]; !ok {
			run.order = append(run.order, sk)
		}
		run.queues[sk] = append(run.queues[sk], it)
	}

	finished := make(chan struct{}, len(b.Items))
	for {
		run.mu.Lock()
		sk, item, ok := run.next(r.d.Concurrency)
		if !ok {
			if run.active == 0 {
				run.mu.Unlock()
				break
			}
			run.mu.Unlock()
			<-finished
			continue
		}
		run.inUse[sk] = true
		run.active++
		run.mu.Unlock()

		go func() {
			out, ok := r.work(ctx, item)
			run.mu.Lock()
			run.inUse[sk] = false
			run.active--
			if !ok {
				run.stopped = true // the run is ending: start nothing more
			} else {
				switch out.Kind {
				case Done:
					run.sum.Processed++
				case Failed:
					run.sum.Failed++
					run.parked[sk] = true
				case DeferredOutcome:
					run.sum.Deferred++
					run.stopped = true
					if run.sum.NextEligible.IsZero() || out.Until.Before(run.sum.NextEligible) {
						run.sum.NextEligible = out.Until
					}
				}
			}
			run.mu.Unlock()
			finished <- struct{}{}
		}()
	}
	return run.sum
}

// next picks the head of the oldest-waiting queue whose ordering key is free
// and not parked, if a slot is free and the batch has not stopped. Called
// with the lock held.
func (b *batchRun[T]) next(concurrency int) (string, Item[T], bool) {
	var zero Item[T]
	if b.stopped || b.active >= concurrency {
		return "", zero, false
	}
	for _, sk := range b.order {
		q := b.queues[sk]
		if len(q) == 0 || b.inUse[sk] || b.parked[sk] {
			continue
		}
		b.queues[sk] = q[1:]
		return sk, q[0], true
	}
	return "", zero, false
}

// work runs Work for one item within its lease, reports the outcome to the
// scheduler and the status, and returns it. ok is false when the run is
// stopping (ctx cancelled): then there is no outcome, nothing is counted,
// and nothing is reported.
func (r *Runner[T]) work(ctx context.Context, item Item[T]) (Outcome, bool) {
	var out Outcome
	if !item.Deadline.IsZero() && !item.Deadline.After(time.Now()) {
		out = Outcome{Kind: Failed, Err: errors.New("lease expired before work started")}
	} else {
		wctx := ctx
		if !item.Deadline.IsZero() {
			var cancel context.CancelFunc
			wctx, cancel = context.WithDeadline(ctx, item.Deadline)
			defer cancel()
		}
		// Every item starts from no chain, so it does not inherit the one
		// Run's ctx carries; Work sets the item's own.
		wctx = eventsourcing.WithCausationID(eventsourcing.WithCorrelationID(wctx, ""), "")

		err := r.d.Work(wctx, item.Value)
		if err != nil && ctx.Err() != nil && errors.Is(err, ctx.Err()) {
			return Outcome{}, false // stopping, not failing
		}
		out = classify(err, r.d.Lease)
	}

	if err := r.sched.Done(ctx, item, out); err != nil {
		r.d.Logger.LogAttrs(ctx, slog.LevelWarn, "automation scheduler done failed",
			slog.String("automation", r.d.Name), slog.String("segment", item.Key), slog.String("error", err.Error()))
	}

	r.mu.Lock()
	defer r.mu.Unlock()
	switch out.Kind {
	case Done:
		r.status.Processed++
	case DeferredOutcome:
		r.status.Deferred++
	case Failed:
		r.status.Failed++
		r.status.LastError = out.Err.Error()
		r.d.Logger.LogAttrs(ctx, slog.LevelWarn, "automation work failed",
			slog.String("automation", r.d.Name), slog.String("segment", item.Key), slog.String("error", out.Err.Error()))
	}
	return out, true
}

// classify turns Work's return into an outcome: nil is Done, a
// DeferredError is a deferral (a zero Until means lease from now), any
// other error is Failed.
func classify(err error, lease time.Duration) Outcome {
	if err == nil {
		return Outcome{Kind: Done}
	}
	var d *DeferredError
	if errors.As(err, &d) {
		until := d.Until
		if until.IsZero() {
			until = time.Now().Add(lease)
		}
		return Outcome{Kind: DeferredOutcome, Until: until}
	}
	return Outcome{Kind: Failed, Err: err}
}

// stall reports err, logs it, publishes the Stalled phase and backs off.
// The status is published before the sleep, live for the sleep on top of
// the usual ttl: the backoff grows well past the ttl, and a status that
// expired while the runner slept would show the instance as gone during
// the outage it is reporting.
func (r *Runner[T]) stall(ctx context.Context, err error, retry *backoff.ExponentialBackOff) {
	r.setPhase(Stalled, err.Error())
	wait := retry.NextBackOff()
	r.d.Logger.LogAttrs(ctx, slog.LevelError, "automation stalled",
		slog.String("automation", r.d.Name), slog.String("error", err.Error()), slog.Duration("retry_in", wait))
	if r.d.Store != nil && ctx.Err() == nil {
		r.writeStatus(ctx, r.Status(), r.statusTTL()+wait)
	}
	sleepCtx(ctx, wait)
}

// setWaiting records that the automation waits for dep, logging the
// change once.
func (r *Runner[T]) setWaiting(ctx context.Context, dep string) {
	r.mu.Lock()
	changed := r.status.Phase != Waiting || r.status.WaitingFor != dep
	r.status.Phase = Waiting
	r.status.WaitingFor = dep
	r.mu.Unlock()
	if changed {
		r.d.Logger.LogAttrs(ctx, slog.LevelInfo, "automation waiting for dependency",
			slog.String("automation", r.d.Name), slog.String("dependency", dep))
	}
}

// setPhase moves the automation to p. lastErr replaces LastError when it
// is not empty.
func (r *Runner[T]) setPhase(p Phase, lastErr string) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.status.Phase = p
	r.status.WaitingFor = ""
	if lastErr != "" {
		r.status.LastError = lastErr
	}
}

// wait publishes the status, so a phase set just before is seen at once
// rather than after the wait, and then blocks until a nudge, the poll
// interval, or ctx is done.
func (r *Runner[T]) wait(ctx context.Context) {
	r.saveStatus(ctx)
	t := time.NewTimer(r.d.PollInterval)
	defer t.Stop()
	select {
	case <-ctx.Done():
	case <-r.nudge:
	case <-t.C:
	}
}

// Nudge asks the automation to check for work now instead of at its next
// poll. It never blocks, and nudges coalesce. A nudge while a dependency
// is not live has no effect beyond checking that again.
func (r *Runner[T]) Nudge() {
	select {
	case r.nudge <- struct{}{}:
	default: // a nudge is already pending
	}
}

// Status returns what the automation is doing on this instance.
func (r *Runner[T]) Status() Status {
	r.mu.Lock()
	defer r.mu.Unlock()
	st := r.status
	st.Owner = r.owner
	return st
}

// sleepCtx waits for d or until ctx is done, whichever comes first.
func sleepCtx(ctx context.Context, d time.Duration) {
	t := time.NewTimer(d)
	defer t.Stop()
	select {
	case <-ctx.Done():
	case <-t.C:
	}
}

// newRetryBackOff returns the capped exponential delay used while the
// automation is stalled, the same as a stalled projection's: 0.5s growing
// to 30s, jittered, never giving up.
func newRetryBackOff() *backoff.ExponentialBackOff {
	return backoff.NewExponentialBackOff(
		backoff.WithInitialInterval(500*time.Millisecond),
		backoff.WithMultiplier(2),
		backoff.WithMaxInterval(30*time.Second),
		backoff.WithMaxElapsedTime(0),
	)
}
