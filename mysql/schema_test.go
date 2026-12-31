//go:build integration

package mysql_test

import (
	"testing"

	"github.com/terraskye/eventsourcing/mysql"
)

// CreateTables is idempotent: a second run succeeds and leaves the one row
// of the append lock.
func TestCreateTables_Twice(t *testing.T) {
	onEachServer(t, func(t *testing.T, s *server) {
		db := s.newDB(t, nil)
		if err := mysql.CreateTables(t.Context(), db); err != nil {
			t.Fatalf("second CreateTables: %v", err)
		}
		var n int
		if err := db.QueryRowContext(t.Context(), `SELECT COUNT(*) FROM event_append_lock`).Scan(&n); err != nil || n != 1 {
			t.Fatalf("event_append_lock holds %d rows (err %v), want 1", n, err)
		}
	})
}

// Schema runs in one Exec on a connection with multiStatements=true.
func TestSchema_MultiStatements(t *testing.T) {
	onEachServer(t, func(t *testing.T, s *server) {
		db := s.newDB(t, map[string]string{"multiStatements": "true"})
		if _, err := db.ExecContext(t.Context(), mysql.Schema); err != nil {
			t.Fatalf("Schema: %v", err)
		}
	})
}
