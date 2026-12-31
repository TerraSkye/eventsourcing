//go:build integration || bench

package mysql_test

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"log"
	"os"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	driver "github.com/go-sql-driver/mysql"
	"github.com/google/uuid"
	"github.com/terraskye/eventsourcing"
	"github.com/terraskye/eventsourcing/mysql"
	"github.com/testcontainers/testcontainers-go"
	tcmysql "github.com/testcontainers/testcontainers-go/modules/mysql"
)

type taskCreated struct {
	ID string
}

func (e *taskCreated) AggregateID() string { return e.ID }
func (e *taskCreated) EventType() string   { return "mysql_test.TaskCreated" }

// server is a MySQL container every test in the package shares; each test
// gets a database of its own on it from newDB.
type server struct {
	image string
	ctr   *tcmysql.MySQLContainer
	dsn   string // as root
}

// servers holds the oldest version the package supports and the current
// LTS release.
var servers = []*server{{image: "mysql:5.7"}, {image: "mysql:8.4"}}

var databases atomic.Int64

func TestMain(m *testing.M) {
	eventsourcing.RegisterEvent(&taskCreated{})
	os.Exit(run(m))
}

func run(m *testing.M) int {
	ctx := context.Background()
	errs := make([]error, len(servers))
	var wg sync.WaitGroup
	for i, s := range servers {
		wg.Add(1)
		go func() {
			defer wg.Done()
			errs[i] = s.start(ctx)
		}()
	}
	wg.Wait()
	defer func() {
		for _, s := range servers {
			_ = testcontainers.TerminateContainer(s.ctr)
		}
	}()
	if err := errors.Join(errs...); err != nil {
		log.Print(err)
		return 1
	}
	return m.Run()
}

func (s *server) start(ctx context.Context) error {
	var err error
	if s.ctr, err = tcmysql.Run(ctx, s.image, tcmysql.WithUsername("root")); err != nil {
		return fmt.Errorf("start %s: %w", s.image, err)
	}
	if s.dsn, err = s.ctr.ConnectionString(ctx); err != nil {
		return fmt.Errorf("connection string of %s: %w", s.image, err)
	}
	return nil
}

// onEachServer runs test as a subtest on every server, the servers side by
// side.
func onEachServer(t *testing.T, test func(t *testing.T, s *server)) {
	t.Helper()
	for _, s := range servers {
		t.Run(s.image, func(t *testing.T) {
			t.Parallel()
			test(t, s)
		})
	}
}

// newDB creates a database with the package's tables, dropped when the
// test ends. params are added to the DSN, as system variables of every
// session.
func (s *server) newDB(tb testing.TB, params map[string]string) *sql.DB {
	tb.Helper()
	ctx := context.Background()
	cfg, err := driver.ParseDSN(s.dsn)
	if err != nil {
		tb.Fatalf("parse DSN: %v", err)
	}
	name := fmt.Sprintf("es_%d", databases.Add(1))
	cfg.DBName = ""
	root, err := sql.Open("mysql", cfg.FormatDSN())
	if err != nil {
		tb.Fatalf("connect: %v", err)
	}
	if _, err := root.ExecContext(ctx, "CREATE DATABASE "+name); err != nil {
		tb.Fatalf("create database: %v", err)
	}
	tb.Cleanup(func() {
		_, _ = root.ExecContext(ctx, "DROP DATABASE "+name)
		_ = root.Close()
	})

	cfg.DBName, cfg.Params = name, params
	db, err := sql.Open("mysql", cfg.FormatDSN())
	if err != nil {
		tb.Fatalf("connect: %v", err)
	}
	tb.Cleanup(func() { _ = db.Close() })
	db.SetMaxOpenConns(64)
	db.SetMaxIdleConns(64)
	if err := mysql.CreateTables(ctx, db); err != nil {
		tb.Fatal(err)
	}
	return db
}

func newEnvelope(streamID string) eventsourcing.Envelope {
	return eventsourcing.Envelope{
		EventID:    uuid.New(),
		StreamID:   streamID,
		Event:      &taskCreated{ID: streamID},
		OccurredAt: time.Now(),
	}
}
