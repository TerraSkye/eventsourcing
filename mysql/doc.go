// Package mysql keeps events and projections in MySQL: an event store, a
// projection store and an automation store that share one database.
//
// Open the database with github.com/go-sql-driver/mysql and create the
// tables, with [CreateTables] or by adding [Schema] to your migrations:
//
//	db, err := sql.Open("mysql", dsn)
//	if err != nil {
//		return err
//	}
//	if err := mysql.CreateTables(ctx, db); err != nil {
//		return err
//	}
//	store := mysql.NewEventStore(db)
//
// The package needs InnoDB and a strict SQL mode, both MySQL's defaults:
// without strict mode MySQL cuts off a stream ID that is too long instead
// of refusing it. It is tested on MySQL 5.7 and 8.4. MariaDB is not tested.
//
// # Projections
//
// Each projection Commit runs in one transaction, so the read model's
// writes and the checkpoint move land together. Handlers reach the batch's
// transaction with [Tx]:
//
//	func handle(ctx context.Context, event eventsourcing.Event) error {
//		switch e := event.(type) {
//		case *events.TaskCreated:
//			_, err := mysql.Tx(ctx).ExecContext(ctx,
//				`INSERT INTO tasks (id, title) VALUES (?, ?)`, e.TaskID, e.Title)
//			return err
//		}
//		return nil
//	}
//
// The read model's tables must live on the same server as the tables
// [Schema] creates, since they are written in one transaction.
//
// MySQL can end that transaction by itself. A deadlock rolls all of it
// back, so return the errors Tx gives you rather than carry on. DDL commits
// it, and TRUNCATE counts as DDL: empty a table in a Reset function with
// DELETE. When a function carried on after either, the store refuses to
// move the checkpoint and returns an error; what the function wrote after
// the transaction ended, or before a DDL statement, stays written.
//
// # One primary
//
// Appends take turns on a row lock, which keeps the global log free of
// gaps. That lock holds on one server: append to, and read the log from, a
// single primary. A replica that applies transactions in parallel without
// replica_preserve_commit_order can show positions out of order, and a
// multi-primary cluster does not share row locks between its members.
package mysql
