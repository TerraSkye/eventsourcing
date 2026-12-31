//go:build integration

package mysql_test

import (
	"context"
	"errors"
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
