package mysql

import (
	"context"
	"database/sql"
	_ "embed"
	"fmt"
	"strings"
)

// Schema creates every table the package uses: the events and
// event_append_lock tables of [EventStore], the projection_ tables of
// [ProjectionStore] and the automation_ tables of [AutomationStore]. It is
// idempotent; run it with your migrations, or once at startup with
// [CreateTables]. The same SQL ships as schema.sql in this package's
// directory.
//
// It holds several statements, which the driver only accepts in one Exec
// when the DSN sets multiStatements=true. CreateTables needs no such
// option.
//
// Schema has the tables as this release uses them, and only creates what
// is missing: it adds no column to a table an earlier release created.
// The changelog lists the ALTER TABLE statements to run when upgrading.
//
//go:embed schema.sql
var Schema string

// CreateTables runs the statements of [Schema] on db one by one. MySQL
// commits each CREATE TABLE on its own, so a failure can leave the tables
// before it in place; calling CreateTables again creates the rest.
func CreateTables(ctx context.Context, db *sql.DB) error {
	// No comment or value in schema.sql ends a line with a semicolon.
	for _, stmt := range strings.Split(Schema, ";\n") {
		if strings.TrimSpace(stmt) == "" {
			continue
		}
		if _, err := db.ExecContext(ctx, stmt); err != nil {
			return fmt.Errorf("mysql: create tables: %w", err)
		}
	}
	return nil
}
