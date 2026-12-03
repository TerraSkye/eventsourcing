package sqlite_test

import (
	"database/sql"
	"path/filepath"
	"sync"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/terraskye/eventsourcing"
	"github.com/terraskye/eventsourcing/eventsourcingtest"
	"github.com/terraskye/eventsourcing/sqlite"
)

// databases lists the two ways the package is used: in memory, as in
// tests, and in a file, as in development and single-process production.
var databases = []struct {
	name string
	path func(t *testing.T) string
}{
	{"Memory", func(*testing.T) string { return ":memory:" }},
	{"File", func(t *testing.T) string { return filepath.Join(t.TempDir(), "events.db") }},
}

// openDB opens a database at path with the schema applied, closed when the
// test ends.
func openDB(t *testing.T, path string) *sql.DB {
	t.Helper()
	db, err := sqlite.Open(path)
	if err != nil {
		t.Fatalf("Open(%q): %v", path, err)
	}
	t.Cleanup(func() { db.Close() })
	if _, err := db.ExecContext(t.Context(), sqlite.Schema); err != nil {
		t.Fatalf("apply schema: %v", err)
	}
	return db
}

func TestAcceptance(t *testing.T) {
	for _, d := range databases {
		t.Run(d.name, func(t *testing.T) {
			eventsourcingtest.AcceptanceTest(t, sqlite.NewEventStore(openDB(t, d.path(t))))
		})
	}
}

func TestGlobalReaderAcceptance(t *testing.T) {
	for _, d := range databases {
		t.Run(d.name, func(t *testing.T) {
			store := sqlite.NewEventStore(openDB(t, d.path(t)))
			eventsourcingtest.GlobalReaderAcceptanceTest(t, store, store)
		})
	}
}

func TestBackwardReaderAcceptance(t *testing.T) {
	for _, d := range databases {
		t.Run(d.name, func(t *testing.T) {
			store := sqlite.NewEventStore(openDB(t, d.path(t)))
			eventsourcingtest.BackwardReaderAcceptanceTest(t, store, store)
		})
	}
}

func TestCorrelationLoaderAcceptance(t *testing.T) {
	for _, d := range databases {
		t.Run(d.name, func(t *testing.T) {
			store := sqlite.NewEventStore(openDB(t, d.path(t)))
			eventsourcingtest.CorrelationLoaderAcceptanceTest(t, store, store)
		})
	}
}

func TestOpen_SchemaIsIdempotent(t *testing.T) {
	db := openDB(t, ":memory:")
	if _, err := db.ExecContext(t.Context(), sqlite.Schema); err != nil {
		t.Fatalf("applying the schema a second time: %v", err)
	}
}

// openDeferred opens the database file at path, which holds the schema, as
// a driver other than the one [sqlite.Open] configures does: a pool of
// several connections whose transactions take the write lock at their
// first write instead of when they begin. A remote libSQL server behaves
// this way. The busy timeout makes a writer wait for the lock where SQLite
// lets it.
func openDeferred(t *testing.T, path string) *sql.DB {
	t.Helper()
	db, err := sql.Open("sqlite", "file:"+path+"?_pragma=journal_mode(WAL)&_pragma=busy_timeout(5000)")
	if err != nil {
		t.Fatalf("open: %v", err)
	}
	t.Cleanup(func() { db.Close() })
	return db
}

// holdWriteLock takes the write lock of db's database in a transaction of
// its own and gives it back a little later, so a writer on another
// connection meets a lock that is held and has to wait for it.
func holdWriteLock(t *testing.T, db *sql.DB) {
	t.Helper()
	tx, err := db.Begin()
	if err != nil {
		t.Fatalf("begin: %v", err)
	}
	if _, err := tx.Exec(`DELETE FROM projection_dead_letters WHERE false`); err != nil {
		t.Fatalf("take the write lock: %v", err)
	}
	done := make(chan error, 1)
	go func() {
		time.Sleep(100 * time.Millisecond)
		done <- tx.Commit()
	}()
	t.Cleanup(func() {
		if err := <-done; err != nil {
			t.Errorf("release the write lock: %v", err)
		}
	})
}

// TestSave_WaitsForTheWriteLock appends while another connection holds
// the write lock, on a database whose transactions do not begin with it.
// A Save that read the stream before its first write would get SQLITE_BUSY
// at once, whatever the busy timeout.
func TestSave_WaitsForTheWriteLock(t *testing.T) {
	path := filepath.Join(t.TempDir(), "events.db")
	openDB(t, path)
	store := sqlite.NewEventStore(openDeferred(t, path))
	appendEvents(t, store, "a", &taskCreated{ID: "a"})

	holdWriteLock(t, openDeferred(t, path))
	env := eventsourcing.Envelope{EventID: uuid.New(), StreamID: "a", Event: &taskDone{ID: "a"}, OccurredAt: time.Now()}
	res, err := store.Save(t.Context(), []eventsourcing.Envelope{env}, eventsourcing.Revision(1))
	if err != nil {
		t.Fatalf("Save: %v", err)
	}
	if res.NextExpectedVersion != 2 {
		t.Errorf("NextExpectedVersion = %d, want 2", res.NextExpectedVersion)
	}
}

// TestSave_ConcurrentWriters appends from two pools at once, as two
// processes on one database do, with transactions that do not begin with
// the write lock. No append may fail: each waits for the lock, and none
// reads the stream before it has it.
func TestSave_ConcurrentWriters(t *testing.T) {
	path := filepath.Join(t.TempDir(), "events.db")
	openDB(t, path)
	stores := []*sqlite.EventStore{
		sqlite.NewEventStore(openDeferred(t, path)),
		sqlite.NewEventStore(openDeferred(t, path)),
	}

	const writers, saves = 4, 10
	errs := make(chan error, len(stores)*writers*saves)
	var wg sync.WaitGroup
	for _, store := range stores {
		for range writers {
			wg.Add(1)
			go func() {
				defer wg.Done()
				for range saves {
					env := eventsourcing.Envelope{EventID: uuid.New(), StreamID: "shared", Event: &taskCreated{ID: "shared"}, OccurredAt: time.Now()}
					if _, err := store.Save(t.Context(), []eventsourcing.Envelope{env}, eventsourcing.Any{}); err != nil {
						errs <- err
					}
				}
			}()
		}
	}
	wg.Wait()
	close(errs)
	failed := 0
	for err := range errs {
		if failed++; failed <= 3 {
			t.Errorf("Save: %v", err)
		}
	}
	if failed > 3 {
		t.Errorf("and %d more", failed-3)
	}
	it, err := stores[0].LoadStream(t.Context(), "shared")
	if err != nil {
		t.Fatalf("LoadStream: %v", err)
	}
	envs, err := it.All()
	if err != nil {
		t.Fatalf("LoadStream: %v", err)
	}
	if want := len(stores) * writers * saves; len(envs) != want {
		t.Fatalf("stream has %d events, want %d", len(envs), want)
	}
	for i, env := range envs {
		if env.Version != uint64(i+1) {
			t.Fatalf("event %d has stream position %d", i, env.Version)
		}
	}
}

// TestSave_FailedRevisionCheckLeavesNoGap checks that the insert Save makes
// before it checks the revision is rolled back with its global position.
func TestSave_FailedRevisionCheckLeavesNoGap(t *testing.T) {
	store := sqlite.NewEventStore(openDB(t, ":memory:"))
	first := appendEvents(t, store, "a", &taskCreated{ID: "a"})
	env := eventsourcing.Envelope{EventID: uuid.New(), StreamID: "a", Event: &taskDone{ID: "a"}, OccurredAt: time.Now()}
	for _, revision := range []eventsourcing.StreamState{eventsourcing.NoStream{}, eventsourcing.Revision(5)} {
		if _, err := store.Save(t.Context(), []eventsourcing.Envelope{env, env}, revision); err == nil {
			t.Fatalf("Save at %v: no error", revision)
		}
	}
	if next := appendEvents(t, store, "b", &taskCreated{ID: "b"}); next != first+1 {
		t.Errorf("global position after two refused appends = %d, want %d", next, first+1)
	}
}
