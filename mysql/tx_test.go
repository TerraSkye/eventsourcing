//go:build integration

package mysql_test

import (
	"context"
	"database/sql"
	"errors"
	"testing"
	"time"

	driver "github.com/go-sql-driver/mysql"
	"github.com/terraskye/eventsourcing/mysql"
	"github.com/terraskye/eventsourcing/projection"
)

// claimed declares a projection with one segment and claims it.
func claimed(t *testing.T, store *mysql.ProjectionStore) projection.Lease {
	t.Helper()
	if err := store.Declare(t.Context(), "tasks", 1, 0); err != nil {
		t.Fatalf("Declare: %v", err)
	}
	l, _, ok, err := store.Claim(t.Context(), projection.Lease{Name: "tasks", Owner: "a"}, time.Minute)
	if err != nil || !ok {
		t.Fatalf("Claim = %v, %v", ok, err)
	}
	return l
}

func position(t *testing.T, store *mysql.ProjectionStore) uint64 {
	t.Helper()
	sts, err := store.LoadStatuses(t.Context(), "tasks")
	if err != nil {
		t.Fatalf("LoadStatuses: %v", err)
	}
	return sts[0].Position
}

func mustExec(t *testing.T, db *sql.DB, query string) {
	t.Helper()
	if _, err := db.ExecContext(t.Context(), query); err != nil {
		t.Fatalf("%s: %v", query, err)
	}
}

// A deadlock rolls back every write of the batch, so Commit does not move
// the checkpoint even when the handler ignores the deadlock error.
func TestCommit_HandlerIgnoresDeadlock(t *testing.T) {
	onEachServer(t, func(t *testing.T, s *server) {
		db := s.newDB(t, nil)
		mustExec(t, db, `CREATE TABLE tasks (id INT PRIMARY KEY, n INT NOT NULL)`)
		mustExec(t, db, `INSERT INTO tasks VALUES (1, 0), (2, 0), (3, 0), (4, 0), (5, 0), (6, 0)`)
		store := mysql.NewProjectionStore(db)
		l := claimed(t, store)

		err := store.Commit(t.Context(), l, projection.Checkpoint{Position: 7}, projection.Status{}, func(ctx context.Context) error {
			tx := mysql.Tx(ctx)
			if _, err := tx.ExecContext(ctx, `UPDATE tasks SET n = 1 WHERE id = 1`); err != nil {
				return err
			}
			// The other transaction changes more rows, so InnoDB picks this
			// one as the victim.
			other, err := db.BeginTx(ctx, nil)
			if err != nil {
				return err
			}
			defer other.Rollback() //nolint:errcheck
			if _, err := other.ExecContext(ctx, `UPDATE tasks SET n = 2 WHERE id > 1`); err != nil {
				return err
			}
			blocked := make(chan error, 1)
			go func() {
				_, err := other.ExecContext(ctx, `UPDATE tasks SET n = 2 WHERE id = 1`)
				blocked <- err
			}()
			time.Sleep(200 * time.Millisecond)
			_, err = tx.ExecContext(ctx, `UPDATE tasks SET n = 1 WHERE id = 2`)
			var myErr *driver.MySQLError
			if !errors.As(err, &myErr) || myErr.Number != 1213 {
				t.Errorf("handler's update: %v, want a deadlock", err)
			}
			<-blocked
			return nil // the deadlock is ignored
		})
		if err == nil {
			t.Error("Commit succeeded after a deadlock rolled the batch back, want an error")
		}
		if pos := position(t, store); pos != 0 {
			t.Errorf("checkpoint = %d, want 0", pos)
		}
	})
}

// TRUNCATE commits the transaction it runs in, so a Reset whose wipe uses
// it fails and leaves the checkpoint where it was.
func TestReset_WipeTruncates(t *testing.T) {
	onEachServer(t, func(t *testing.T, s *server) {
		db := s.newDB(t, nil)
		mustExec(t, db, `CREATE TABLE tasks (id INT PRIMARY KEY)`)
		store := mysql.NewProjectionStore(db)
		l := claimed(t, store)
		if err := store.Commit(t.Context(), l, projection.Checkpoint{Position: 7}, projection.Status{}, func(context.Context) error { return nil }); err != nil {
			t.Fatalf("Commit: %v", err)
		}
		if err := store.Reset(t.Context(), l, 2, func(ctx context.Context) error {
			_, err := mysql.Tx(ctx).ExecContext(ctx, `TRUNCATE tasks`)
			return err
		}); err == nil {
			t.Error("Reset succeeded although its transaction ended halfway, want an error")
		}
		if pos := position(t, store); pos != 7 {
			t.Errorf("checkpoint = %d, want 7", pos)
		}
	})
}

// A claim expires after its ttl also while the session time zone's clock
// goes back an hour at the end of daylight saving time.
func TestClaim_ExpiresAcrossDaylightSavingEnd(t *testing.T) {
	onEachServer(t, func(t *testing.T, s *server) {
		db := s.newDB(t, map[string]string{"time_zone": "'Europe/Amsterdam'"})
		db.SetMaxOpenConns(1) // the session whose clock the test sets
		store := mysql.NewProjectionStore(db)
		end := time.Date(2026, time.October, 25, 1, 0, 0, 0, time.UTC).Unix()

		setClock := func(unix int64) {
			t.Helper()
			if _, err := db.ExecContext(t.Context(), `SET timestamp = ?`, unix); err != nil {
				t.Fatalf("set clock: %v", err)
			}
		}
		setClock(end - 30)
		claimed(t, store) // by a, for a minute
		setClock(end + 60)
		_, _, ok, err := store.Claim(t.Context(), projection.Lease{Name: "tasks", Owner: "b"}, time.Minute)
		if err != nil || !ok {
			t.Fatalf("Claim 90s into a claim of 60s = %v, %v; want it granted", ok, err)
		}
	})
}
