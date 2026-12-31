//go:build integration

package mysql_test

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/terraskye/eventsourcing"
	"github.com/terraskye/eventsourcing/mysql"
	"github.com/terraskye/eventsourcing/projection"
	"github.com/terraskye/eventsourcing/projection/projectiontest"
)

// The store upholds the projection.Store and DeadLetterStore contracts.
func TestStoreAcceptance(t *testing.T) {
	onEachServer(t, func(t *testing.T, s *server) {
		projectiontest.StoreAcceptanceTest(t, mysql.NewProjectionStore(s.newDB(t, nil)))
	})
}

// A Claim made while a Commit runs longer than the claim's ttl waits for
// the batch, and is refused once it commits: the batch's heartbeat is the
// time of its write, not the start of its transaction.
func TestCommit_BatchLongerThanTTLKeepsClaim(t *testing.T) {
	onEachServer(t, func(t *testing.T, s *server) {
		store := mysql.NewProjectionStore(s.newDB(t, nil))
		const ttl = 300 * time.Millisecond
		l := claimed(t, store)
		l, _, ok, err := store.Claim(t.Context(), l, ttl)
		if err != nil || !ok {
			t.Fatalf("Claim(a) = %v, %v", ok, err)
		}
		taken := make(chan bool, 1)
		err = store.Commit(t.Context(), l, projection.Checkpoint{Position: 1}, projection.Status{}, func(context.Context) error {
			go func() {
				time.Sleep(2 * ttl) // the claim has expired by now
				_, _, ok, err := store.Claim(t.Context(), projection.Lease{Name: "tasks", Owner: "b"}, ttl)
				if err != nil {
					t.Errorf("Claim(b): %v", err)
				}
				taken <- ok
			}()
			time.Sleep(4 * ttl)
			return nil
		})
		if err != nil {
			t.Fatalf("Commit of the long batch: %v", err)
		}
		if <-taken {
			t.Fatal("Claim(b) was granted right after a long batch committed, want it refused")
		}
	})
}

// A handler that fails halfway through a batch rolls back the batch's
// writes, so after the retry every event has produced exactly one row.
func TestRunner_HandlerWritesAreExactlyOnce(t *testing.T) {
	onEachServer(t, func(t *testing.T, s *server) {
		db := s.newDB(t, nil)
		mustExec(t, db, `CREATE TABLE tasks (id VARCHAR(64) NOT NULL)`)
		store := mysql.NewEventStore(db)
		var last uint64
		for _, id := range []string{"1", "2", "3"} {
			res, err := store.Save(t.Context(), []eventsourcing.Envelope{newEnvelope(id)}, eventsourcing.NoStream{})
			if err != nil {
				t.Fatalf("Save: %v", err)
			}
			last = res.GlobalPosition
		}

		var failed atomic.Bool
		r := projection.NewRunner(projection.Definition{
			Name: "tasks",
			Handler: eventsourcing.NewEventHandlerFunc(func(ctx context.Context, e eventsourcing.Event) error {
				id := e.AggregateID()
				if _, err := mysql.Tx(ctx).ExecContext(ctx, `INSERT INTO tasks (id) VALUES (?)`, id); err != nil {
					return err
				}
				if id == "2" && failed.CompareAndSwap(false, true) {
					return errors.New("boom")
				}
				return nil
			}),
			EventTypes:   []string{"mysql_test.TaskCreated"},
			PollInterval: 10 * time.Millisecond,
			ClaimTTL:     time.Second,
		}, store, mysql.NewProjectionStore(db))

		ctx, cancel := context.WithCancel(t.Context())
		done := make(chan struct{})
		go func() { _ = r.Run(ctx); close(done) }()
		defer func() { cancel(); <-done }()
		waitCtx, waitCancel := context.WithTimeout(t.Context(), 10*time.Second)
		defer waitCancel()
		if err := r.WaitUntil(waitCtx, last); err != nil {
			t.Fatalf("WaitUntil: %v", err)
		}
		if !failed.Load() {
			t.Fatal("the handler never failed; the test did not exercise a rollback")
		}
		var rows, distinct int
		if err := db.QueryRowContext(t.Context(), `SELECT COUNT(*), COUNT(DISTINCT id) FROM tasks`).Scan(&rows, &distinct); err != nil {
			t.Fatal(err)
		}
		if rows != 3 || distinct != 3 {
			t.Fatalf("%d rows for %d tasks, want 3 for 3", rows, distinct)
		}
	})
}

// Of two instances that declare a new projection with different segment
// counts at once, one succeeds and the other gets ErrSegmentsChanged.
func TestDeclare_ConcurrentWithDifferentCounts(t *testing.T) {
	onEachServer(t, func(t *testing.T, s *server) {
		store := mysql.NewProjectionStore(s.newDB(t, nil))
		for round := range 30 {
			name := fmt.Sprintf("round-%d", round)
			counts := []int{4, 8}
			errs := make([]error, len(counts))
			var wg sync.WaitGroup
			for i, n := range counts {
				wg.Add(1)
				go func() {
					defer wg.Done()
					errs[i] = store.Declare(t.Context(), name, n, 0)
				}()
			}
			wg.Wait()
			won := slices.Index(errs, nil)
			if won < 0 || !errors.Is(errs[1-won], projection.ErrSegmentsChanged) {
				t.Fatalf("Declare = %v, want one nil and one ErrSegmentsChanged", errs)
			}
			if sts, err := store.LoadStatuses(t.Context(), name); err != nil || len(sts) != counts[won] {
				t.Fatalf("%d segments (err %v), want the %d of the instance that succeeded", len(sts), err, counts[won])
			}
		}
	})
}

// A projection name longer than the column is refused, not cut off.
func TestDeclare_NameTooLong(t *testing.T) {
	onEachServer(t, func(t *testing.T, s *server) {
		store := mysql.NewProjectionStore(s.newDB(t, nil))
		if err := store.Declare(t.Context(), strings.Repeat("p", 256), 1, 0); err == nil {
			t.Fatal("Declare with a name of 256 bytes succeeded, want an error")
		}
	})
}

// Error messages that are not valid UTF-8 are stored with the invalid bytes
// replaced, wherever the store keeps one.
func TestProjectionStore_ErrorsWithInvalidUTF8(t *testing.T) {
	onEachServer(t, func(t *testing.T, s *server) {
		store := mysql.NewProjectionStore(s.newDB(t, nil))
		l := claimed(t, store)
		const bad, want = "bad \xff token", "bad \uFFFD token"

		if err := store.Commit(t.Context(), l, projection.Checkpoint{Position: 1}, projection.Status{LastError: bad}, func(ctx context.Context) error {
			return store.SaveDeadLetter(ctx, l, projection.DeadLetter{Position: 1, StreamID: "a", EventType: "e", Error: bad})
		}); err != nil {
			t.Fatalf("Commit: %v", err)
		}
		if dls, err := store.LoadDeadLetters(t.Context(), l.Name, 0); err != nil || len(dls) != 1 || dls[0].Error != want {
			t.Errorf("LoadDeadLetters = %v, %v; want one with error %q", dls, err, want)
		}
		if err := store.SaveStatus(t.Context(), l, projection.Status{LastError: bad}); err != nil {
			t.Errorf("SaveStatus: %v", err)
		}
		if sts, err := store.LoadStatuses(t.Context(), l.Name); err != nil || sts[0].LastError != want {
			t.Errorf("LoadStatuses = %v, %v; want error %q", sts, err, want)
		}
		n, err := store.RequestRebuild(t.Context(), l.Name)
		if err != nil {
			t.Fatalf("RequestRebuild: %v", err)
		}
		if err := store.FailRebuild(t.Context(), l, n, bad); err != nil {
			t.Errorf("FailRebuild: %v", err)
		}
		number, err := store.RequestReplay(t.Context(), l.Name, "a")
		if err != nil {
			t.Fatalf("RequestReplay: %v", err)
		}
		if err := store.FinishReplay(t.Context(), l, number, bad); err != nil {
			t.Errorf("FinishReplay: %v", err)
		}
	})
}

// Reset waits for a batch of another segment that runs longer than
// innodb_lock_wait_timeout, and wipes once.
func TestReset_WaitsPastLockWaitTimeout(t *testing.T) {
	onEachServer(t, func(t *testing.T, s *server) {
		store := mysql.NewProjectionStore(s.newDB(t, map[string]string{"innodb_lock_wait_timeout": "1"}))
		if err := store.Declare(t.Context(), "tasks", 2, 0); err != nil {
			t.Fatalf("Declare: %v", err)
		}
		var ls [2]projection.Lease
		for i := range ls {
			l, _, ok, err := store.Claim(t.Context(), projection.Lease{Name: "tasks", Segment: i, Owner: "a"}, time.Minute)
			if err != nil || !ok {
				t.Fatalf("Claim = %v, %v", ok, err)
			}
			ls[i] = l
		}

		var committed atomic.Bool
		wipes := 0
		reset := make(chan error, 1)
		err := store.Commit(t.Context(), ls[1], projection.Checkpoint{Position: 1}, projection.Status{}, func(context.Context) error {
			go func() {
				reset <- store.Reset(t.Context(), ls[0], 2, func(context.Context) error {
					wipes++
					if !committed.Load() {
						t.Error("wipe ran while a batch was in progress")
					}
					return nil
				})
			}()
			time.Sleep(3 * time.Second)
			committed.Store(true)
			return nil
		})
		if err != nil {
			t.Fatalf("Commit: %v", err)
		}
		if err := <-reset; err != nil || wipes != 1 {
			t.Fatalf("Reset = %v after %d wipes, want nil after 1", err, wipes)
		}
	})
}

// Replay numbers are never handed out twice, also when the server forgets
// its AUTO_INCREMENT counters, as MySQL 5.7 does when it restarts.
func TestRequestReplay_NumbersAreNotReused(t *testing.T) {
	onEachServer(t, func(t *testing.T, s *server) {
		db := s.newDB(t, nil)
		store := mysql.NewProjectionStore(db)
		l := claimed(t, store)
		if err := store.Commit(t.Context(), l, projection.Checkpoint{Position: 1}, projection.Status{}, func(ctx context.Context) error {
			return store.SaveDeadLetter(ctx, l, projection.DeadLetter{Position: 1, StreamID: "a", EventType: "e", Error: "boom"})
		}); err != nil {
			t.Fatalf("Commit: %v", err)
		}
		first, err := store.RequestReplay(t.Context(), l.Name, "a")
		if err != nil {
			t.Fatalf("RequestReplay: %v", err)
		}
		if err := store.FinishReplay(t.Context(), l, first, ""); err != nil {
			t.Fatalf("FinishReplay: %v", err)
		}
		// Sets a counter to one past the highest row left, as a restart does.
		mustExec(t, db, `ALTER TABLE projection_replays AUTO_INCREMENT = 1`)
		second, err := store.RequestReplay(t.Context(), l.Name, "a")
		if err != nil {
			t.Fatalf("RequestReplay: %v", err)
		}
		if second <= first {
			t.Fatalf("second request got number %d after %d", second, first)
		}
	})
}
