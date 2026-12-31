//go:build integration

package mysql_test

import (
	"encoding/json"
	"errors"
	"fmt"
	"math"
	"sync"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/terraskye/eventsourcing"
	"github.com/terraskye/eventsourcing/eventsourcingtest"
	"github.com/terraskye/eventsourcing/mysql"
)

// The store upholds the EventStore contract.
func TestAcceptance(t *testing.T) {
	onEachServer(t, func(t *testing.T, s *server) {
		eventsourcingtest.AcceptanceTest(t, mysql.NewEventStore(s.newDB(t, nil)))
	})
}

// The store upholds the GlobalReader contract.
func TestGlobalReaderAcceptance(t *testing.T) {
	onEachServer(t, func(t *testing.T, s *server) {
		store := mysql.NewEventStore(s.newDB(t, nil))
		eventsourcingtest.GlobalReaderAcceptanceTest(t, store, store)
	})
}

// The store upholds the BackwardReader contract.
func TestBackwardReaderAcceptance(t *testing.T) {
	onEachServer(t, func(t *testing.T, s *server) {
		store := mysql.NewEventStore(s.newDB(t, nil))
		eventsourcingtest.BackwardReaderAcceptanceTest(t, store, store)
	})
}

// The store upholds the CorrelationLoader contract.
func TestCorrelationLoaderAcceptance(t *testing.T) {
	onEachServer(t, func(t *testing.T, s *server) {
		store := mysql.NewEventStore(s.newDB(t, nil))
		eventsourcingtest.CorrelationLoaderAcceptanceTest(t, store, store)
	})
}

// The contracts also hold with client-side placeholder interpolation and
// in an SQL mode where the backslash is no escape character.
func TestAcceptance_InterpolatedWithoutBackslashEscapes(t *testing.T) {
	onEachServer(t, func(t *testing.T, s *server) {
		store := mysql.NewEventStore(s.newDB(t, map[string]string{
			"interpolateParams": "true",
			"sql_mode":          "'STRICT_TRANS_TABLES,NO_BACKSLASH_ESCAPES'",
		}))
		eventsourcingtest.AcceptanceTest(t, store)
		eventsourcingtest.GlobalReaderAcceptanceTest(t, store, store)
	})
}

// A stream prefix matches literally, whether the SQL mode makes the
// backslash an escape character or not.
func TestReadAll_PrefixIsLiteral(t *testing.T) {
	onEachServer(t, func(t *testing.T, s *server) {
		for _, mode := range []string{"'STRICT_TRANS_TABLES'", "'STRICT_TRANS_TABLES,NO_BACKSLASH_ESCAPES'"} {
			store := mysql.NewEventStore(s.newDB(t, map[string]string{"sql_mode": mode}))
			for _, id := range []string{`a_1`, `ab1`, `a%1`, `a|1`, `a\1`} {
				if _, err := store.Save(t.Context(), []eventsourcing.Envelope{newEnvelope(id)}, eventsourcing.NoStream{}); err != nil {
					t.Fatalf("Save: %v", err)
				}
			}
			for prefix, want := range map[string]string{`a_`: `a_1`, `a%`: `a%1`, `a|`: `a|1`, `a\`: `a\1`} {
				res, err := store.ReadAll(t.Context(), 0, eventsourcing.ReadOptions{StreamPrefixes: []string{prefix}})
				if err != nil {
					t.Fatalf("ReadAll: %v", err)
				}
				if len(res.Events) != 1 || res.Events[0].StreamID != want {
					t.Errorf("sql_mode %s: prefix %q matched %d events, want only %q", mode, prefix, len(res.Events), want)
				}
			}
		}
	})
}

// Stream IDs that differ only in trailing spaces or case are different
// streams, each with its own versions.
func TestSave_StreamIDsCompareByteWise(t *testing.T) {
	onEachServer(t, func(t *testing.T, s *server) {
		store := mysql.NewEventStore(s.newDB(t, nil))
		for _, id := range []string{"order-1", "order-1 ", "Order-1"} {
			if _, err := store.Save(t.Context(), []eventsourcing.Envelope{newEnvelope(id)}, eventsourcing.NoStream{}); err != nil {
				t.Errorf("Save to new stream %q: %v", id, err)
			}
		}
	})
}

// A stream ID longer than the column is refused, not cut off.
func TestSave_StreamIDTooLong(t *testing.T) {
	onEachServer(t, func(t *testing.T, s *server) {
		store := mysql.NewEventStore(s.newDB(t, nil))
		id := fmt.Sprintf("%0513d", 1)
		if _, err := store.Save(t.Context(), []eventsourcing.Envelope{newEnvelope(id)}, eventsourcing.Any{}); err == nil {
			t.Fatal("Save with a stream ID of 513 bytes succeeded, want an error")
		}
	})
}

type amountSet struct {
	ID     string
	Amount json.Number
}

func (e *amountSet) AggregateID() string { return e.ID }
func (e *amountSet) EventType() string   { return "mysql_test.AmountSet" }

// A payload comes back as the bytes it was saved as, so a number with more
// digits than a float64 holds keeps all of them.
func TestSave_KeepsLongNumbers(t *testing.T) {
	eventsourcing.RegisterEvent(&amountSet{})
	onEachServer(t, func(t *testing.T, s *server) {
		store := mysql.NewEventStore(s.newDB(t, nil))
		const amount = json.Number("12345678901234567890123.4567890")
		if _, err := store.Save(t.Context(), []eventsourcing.Envelope{{
			EventID: uuid.New(), StreamID: "a", Event: &amountSet{ID: "a", Amount: amount},
		}}, eventsourcing.Any{}); err != nil {
			t.Fatalf("Save: %v", err)
		}
		it, err := store.LoadStream(t.Context(), "a")
		if err != nil {
			t.Fatalf("LoadStream: %v", err)
		}
		envs, err := it.All()
		if err != nil {
			t.Fatalf("read stream: %v", err)
		}
		if got := envs[0].Event.(*amountSet).Amount; got != amount {
			t.Fatalf("amount = %s, want %s", got, amount)
		}
	})
}

// Save refuses to append when the append lock's row is missing, since
// nothing would keep concurrent appends in order.
func TestSave_WithoutAppendLockRow(t *testing.T) {
	onEachServer(t, func(t *testing.T, s *server) {
		db := s.newDB(t, nil)
		if _, err := db.ExecContext(t.Context(), `DELETE FROM event_append_lock`); err != nil {
			t.Fatal(err)
		}
		if _, err := mysql.NewEventStore(db).Save(t.Context(), []eventsourcing.Envelope{newEnvelope("a")}, eventsourcing.Any{}); err == nil {
			t.Fatal("Save without the append lock's row succeeded, want an error")
		}
	})
}

// An append that has taken an id but not committed holds back every later
// append, so no id becomes visible before a lower one.
func TestReadAll_AppendsBecomeVisibleInIDOrder(t *testing.T) {
	onEachServer(t, func(t *testing.T, s *server) {
		db := s.newDB(t, nil)
		store := mysql.NewEventStore(db)
		ctx := t.Context()

		// An append in progress, following Save's protocol by hand.
		tx, err := db.BeginTx(ctx, nil)
		if err != nil {
			t.Fatal(err)
		}
		defer tx.Rollback() //nolint:errcheck
		if _, err := tx.ExecContext(ctx, `SELECT id FROM event_append_lock WHERE id = 1 FOR UPDATE`); err != nil {
			t.Fatal(err)
		}
		if _, err := tx.ExecContext(ctx, `
			INSERT INTO events (event_id, stream_id, stream_position, event_type, payload, metadata, occurred_at)
			VALUES (?, 'a', 1, 'mysql_test.TaskCreated', '{"ID":"a"}', '{}', 0)`, uuid.NewString()); err != nil {
			t.Fatal(err)
		}

		saved := make(chan error, 1)
		go func() {
			_, err := store.Save(ctx, []eventsourcing.Envelope{newEnvelope("b")}, eventsourcing.Any{})
			saved <- err
		}()
		select {
		case err := <-saved:
			t.Fatalf("Save completed (err = %v) while another append was in progress", err)
		case <-time.After(300 * time.Millisecond):
		}
		if res, err := store.ReadAll(ctx, 0, eventsourcing.ReadOptions{}); err != nil || len(res.Events) != 0 {
			t.Fatalf("ReadAll = %d events, %v while id 1 is uncommitted; want 0", len(res.Events), err)
		}

		if err := tx.Commit(); err != nil {
			t.Fatal(err)
		}
		if err := <-saved; err != nil {
			t.Fatalf("Save: %v", err)
		}
		res, err := store.ReadAll(ctx, 0, eventsourcing.ReadOptions{})
		if err != nil || len(res.Events) != 2 || res.Events[0].StreamID != "a" || res.Events[1].StreamID != "b" {
			t.Fatalf("ReadAll = %v, %v; want a's event, then b's", res.Events, err)
		}
	})
}

// A reader that follows the log while many streams are appended to sees
// every event once, in ascending order, with no version missing.
func TestReadAll_FollowsConcurrentAppends(t *testing.T) {
	onEachServer(t, func(t *testing.T, s *server) {
		store := mysql.NewEventStore(s.newDB(t, nil))
		const streams, batches, batchSize = 16, 15, 3
		var wg sync.WaitGroup
		for i := range streams {
			wg.Add(1)
			go func() {
				defer wg.Done()
				id := fmt.Sprintf("stream-%d", i)
				for range batches {
					envs := []eventsourcing.Envelope{newEnvelope(id), newEnvelope(id), newEnvelope(id)}
					if _, err := store.Save(t.Context(), envs[:batchSize], eventsourcing.Any{}); err != nil {
						t.Errorf("Save: %v", err)
						return
					}
				}
			}()
		}
		done := make(chan struct{})
		go func() { wg.Wait(); close(done) }()

		var after, last uint64
		versions, seen := map[string]uint64{}, 0
		for finished := false; ; {
			res, err := store.ReadAll(t.Context(), after, eventsourcing.ReadOptions{Limit: 7})
			if err != nil {
				t.Fatalf("ReadAll: %v", err)
			}
			for _, env := range res.Events {
				if env.GlobalPosition <= last || env.Version != versions[env.StreamID]+1 {
					t.Fatalf("read %s version %d at %d after version %d at %d", env.StreamID, env.Version, env.GlobalPosition, versions[env.StreamID], last)
				}
				last, versions[env.StreamID] = env.GlobalPosition, env.Version
				seen++
			}
			after = res.Next
			if res.AtEnd {
				if finished {
					break
				}
				select {
				case <-done:
					finished = true // read once more, for what landed meanwhile
				default:
				}
			}
		}
		if want := streams * batches * batchSize; seen != want {
			t.Fatalf("read %d events, want %d", seen, want)
		}
	})
}

// Of concurrent appends that expect the same revision exactly one lands;
// the others get a revision conflict.
func TestSave_ConcurrentAtOneRevision(t *testing.T) {
	onEachServer(t, func(t *testing.T, s *server) {
		store := mysql.NewEventStore(s.newDB(t, nil))
		errs := make([]error, 16)
		var wg sync.WaitGroup
		for i := range errs {
			wg.Add(1)
			go func() {
				defer wg.Done()
				_, errs[i] = store.Save(t.Context(), []eventsourcing.Envelope{newEnvelope("a")}, eventsourcing.Revision(0))
			}()
		}
		wg.Wait()
		won := 0
		for _, err := range errs {
			var conflict *eventsourcing.StreamRevisionConflictError
			if err == nil {
				won++
			} else if !errors.As(err, &conflict) {
				t.Errorf("Save: %v, want a revision conflict", err)
			}
		}
		if won != 1 {
			t.Fatalf("%d appends landed, want 1", won)
		}
	})
}

// A position above the largest int64 is refused.
func TestReadAll_HugePosition(t *testing.T) {
	onEachServer(t, func(t *testing.T, s *server) {
		store := mysql.NewEventStore(s.newDB(t, nil))
		if _, err := store.ReadAll(t.Context(), math.MaxUint64, eventsourcing.ReadOptions{}); !errors.Is(err, eventsourcing.ErrInvalidRevision) {
			t.Fatalf("ReadAll(after MaxUint64): %v, want ErrInvalidRevision", err)
		}
	})
}
