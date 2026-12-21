package sqlite_test

import (
	"context"
	"errors"
	"path/filepath"
	"testing"
	"time"

	"github.com/terraskye/eventsourcing/projection"
	"github.com/terraskye/eventsourcing/projection/projectiontest"
	"github.com/terraskye/eventsourcing/sqlite"
)

func TestProjectionStoreAcceptance(t *testing.T) {
	for _, d := range databases {
		t.Run(d.name, func(t *testing.T) {
			projectiontest.StoreAcceptanceTest(t, sqlite.NewProjectionStore(openDB(t, d.path(t))))
		})
	}
}

// TestProjectionStore_WaitsForTheWriteLock makes the calls that run a
// transaction while another connection holds the write lock, on a database
// whose transactions do not begin with it (see openDeferred). A transaction
// that read before its first write would get SQLITE_BUSY at once.
func TestProjectionStore_WaitsForTheWriteLock(t *testing.T) {
	path := filepath.Join(t.TempDir(), "events.db")
	setup := openDB(t, path)
	if _, err := setup.Exec(`CREATE TABLE counter (n INTEGER NOT NULL); INSERT INTO counter VALUES (0)`); err != nil {
		t.Fatalf("create read model: %v", err)
	}
	ctx := t.Context()
	store := sqlite.NewProjectionStore(openDeferred(t, path))
	if err := store.Declare(ctx, "counter", 1, 0); err != nil {
		t.Fatalf("Declare: %v", err)
	}
	lease, _, ok, err := store.Claim(ctx, projection.Lease{Name: "counter", Owner: "test"}, time.Minute)
	if err != nil || !ok {
		t.Fatalf("Claim: ok=%v err=%v", ok, err)
	}
	count := func(ctx context.Context) error {
		_, err := sqlite.Tx(ctx).ExecContext(ctx, `UPDATE counter SET n = n + 1`)
		return err
	}
	// Park a stream and request a replay of it, so that RequestReplay has
	// a dead letter to replay and FinishReplay a replay to finish.
	park := func(ctx context.Context) error {
		return store.SaveDeadLetter(ctx, lease, projection.DeadLetter{Position: 1, StreamID: "parked", EventType: "test.Event", Error: "failed"})
	}
	if err := store.Commit(ctx, lease, projection.Checkpoint{Position: 1}, projection.Status{Phase: projection.Live}, park); err != nil {
		t.Fatalf("Commit: %v", err)
	}
	replay, err := store.RequestReplay(ctx, "counter", "parked")
	if err != nil || replay == 0 {
		t.Fatalf("RequestReplay: replay=%d err=%v", replay, err)
	}

	calls := []struct {
		name string
		call func() error
	}{
		{"Declare", func() error { return store.Declare(ctx, "other", 2, 0) }},
		{"Commit", func() error {
			return store.Commit(ctx, lease, projection.Checkpoint{Position: 2}, projection.Status{Phase: projection.Live}, count)
		}},
		{"RequestReplay", func() error {
			n, err := store.RequestReplay(ctx, "counter", "parked")
			if err == nil && n == 0 {
				err = errors.New("no replay recorded")
			}
			return err
		}},
		{"FinishReplay", func() error { return store.FinishReplay(ctx, lease, replay, "") }},
		{"FailRebuild", func() error { return store.FailRebuild(ctx, lease, 1, "failed") }},
		{"Reset", func() error { return store.Reset(ctx, lease, 1, count) }},
	}
	other := openDeferred(t, path)
	for _, c := range calls {
		t.Run(c.name, func(t *testing.T) {
			holdWriteLock(t, other)
			if err := c.call(); err != nil {
				t.Fatalf("%s: %v", c.name, err)
			}
		})
	}
}
