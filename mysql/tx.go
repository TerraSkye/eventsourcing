package mysql

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"strings"

	"github.com/go-sql-driver/mysql"
)

// The MySQL error numbers the package acts on.
const (
	errDuplicateEntry  = 1062
	errLockWaitTimeout = 1205
	errDeadlock        = 1213
	errNoSuchSavepoint = 1305
)

// maxAttempts is how often a transaction or statement of the package's own
// runs in total when InnoDB keeps picking it as a deadlock's victim.
const maxAttempts = 6

// nowMS is the database clock as Unix milliseconds, so instances whose
// clocks differ agree on leases, pauses and heartbeats. It is the start of
// the statement, not of the transaction, so a heartbeat written at the end
// of a long batch is the time of that write. UTC_TIMESTAMP does not depend
// on the session time zone; UNIX_TIMESTAMP(NOW()) does, and goes back an
// hour when daylight saving time ends.
const nowMS = `(TIMESTAMPDIFF(MICROSECOND, '1970-01-01 00:00:00', UTC_TIMESTAMP(6)) DIV 1000)`

func isMySQLError(err error, number uint16) bool {
	var myErr *mysql.MySQLError
	return errors.As(err, &myErr) && myErr.Number == number
}

// inTx runs fn in a transaction and commits it when fn returns nil. A
// deadlock rolls back all of it, so inTx then runs fn again: fn must set
// its results anew on every call, and must not run a caller's code.
func inTx(ctx context.Context, db *sql.DB, fn func(tx *sql.Tx) error) error {
	return retryDeadlock(ctx, func() error { return runTx(ctx, db, fn) })
}

// execRetry runs one statement in a transaction of its own, again when it
// is a deadlock's victim.
func execRetry(ctx context.Context, db *sql.DB, query string, args ...any) (sql.Result, error) {
	var res sql.Result
	err := retryDeadlock(ctx, func() (err error) {
		res, err = db.ExecContext(ctx, query, args...)
		return err
	})
	return res, err
}

func retryDeadlock(ctx context.Context, fn func() error) error {
	for attempt := 1; ; attempt++ {
		err := fn()
		if !isMySQLError(err, errDeadlock) || attempt == maxAttempts || ctx.Err() != nil {
			return err
		}
	}
}

// runTx runs fn once in a transaction, committing it when fn returns nil
// and rolling it back otherwise. fn's own errors are returned unchanged.
func runTx(ctx context.Context, db *sql.DB, fn func(tx *sql.Tx) error) error {
	tx, err := db.BeginTx(ctx, nil)
	if err != nil {
		return fmt.Errorf("mysql: begin transaction: %w", err)
	}
	// Rollback after Commit is a no-op.
	defer func() { _ = tx.Rollback() }()
	if err := fn(tx); err != nil {
		return err
	}
	if err := tx.Commit(); err != nil {
		return fmt.Errorf("mysql: commit transaction: %w", err)
	}
	return nil
}

// text returns s for a text column. MySQL refuses invalid UTF-8 there, which
// an error message can hold, so text replaces it.
func text(s string) string { return strings.ToValidUTF8(s, "\uFFFD") }

// nullText is text for a column that is NULL when there is none.
func nullText(s string) any {
	if s == "" {
		return nil
	}
	return text(s)
}

type txKey struct{}

// Tx returns the transaction a [projection.Runner] opened for the batch
// being processed under ctx. Handlers and reset functions write the read
// model through it, so their writes commit together with the checkpoint.
//
// A handler must return the errors it gets from the transaction, and must
// not run DDL, TRUNCATE included, through it; see the package docs.
//
// Tx panics if ctx carries no transaction, which means it was called
// outside a projection that uses [ProjectionStore]: a wiring mistake, not a
// condition to handle at run time.
func Tx(ctx context.Context) *sql.Tx {
	tx, ok := ctx.Value(txKey{}).(*sql.Tx)
	if !ok {
		panic("mysql: Tx called outside a ProjectionStore commit; wiring mistake")
	}
	return tx
}

// callInTx calls a handler or reset function with a context that carries
// tx, and fails if tx has ended by the time fn returns nil. MySQL ends a
// transaction without the client asking: a deadlock rolls all of it back,
// and DDL commits it. The connection then runs every later statement on its
// own, so storing the checkpoint would succeed without the batch's writes.
// A savepoint does not outlive its transaction, so releasing it tells.
func callInTx(ctx context.Context, tx *sql.Tx, fn func(ctx context.Context) error) error {
	if _, err := tx.ExecContext(ctx, `SAVEPOINT eventsourcing_batch`); err != nil {
		return fmt.Errorf("mysql: set savepoint: %w", err)
	}
	if err := fn(context.WithValue(ctx, txKey{}, tx)); err != nil {
		return err
	}
	_, err := tx.ExecContext(ctx, `RELEASE SAVEPOINT eventsourcing_batch`)
	if isMySQLError(err, errNoSuchSavepoint) {
		return fmt.Errorf("mysql: the transaction ended before the function using it returned: "+
			"it ignored a deadlock error, or ran a statement that commits implicitly, such as TRUNCATE: %w", err)
	}
	if err != nil {
		return fmt.Errorf("mysql: release savepoint: %w", err)
	}
	return nil
}
