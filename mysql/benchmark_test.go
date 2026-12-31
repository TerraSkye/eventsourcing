//go:build bench

package mysql_test

import (
	"context"
	"testing"

	"github.com/terraskye/eventsourcing"
	"github.com/terraskye/eventsourcing/eventsourcingtest"
	"github.com/terraskye/eventsourcing/mysql"
	"github.com/terraskye/eventsourcing/projection"
	"github.com/terraskye/eventsourcing/projection/projectiontest"
)

func BenchmarkEventStore(b *testing.B) {
	for _, s := range servers {
		b.Run(s.image, func(b *testing.B) {
			eventsourcingtest.Benchmark(b, func(b *testing.B) eventsourcing.EventStore {
				return mysql.NewEventStore(s.newDB(b, nil))
			})
		})
	}
}

func BenchmarkProjection(b *testing.B) {
	for _, s := range servers {
		b.Run(s.image, func(b *testing.B) {
			projectiontest.Benchmark(b, func(b *testing.B) (eventsourcing.EventStore, projection.Store, eventsourcing.EventHandler) {
				db := s.newDB(b, nil)
				if _, err := db.ExecContext(b.Context(), benchmarkRowsSchema); err != nil {
					b.Fatalf("create benchmark_rows: %v", err)
				}
				return mysql.NewEventStore(db), mysql.NewProjectionStore(db), eventsourcing.NewEventHandlerFunc(writeBenchmarkRow)
			})
		})
	}
}

// benchmarkRowsSchema is the benchmark's read model: one row per stream,
// holding the version last applied.
const benchmarkRowsSchema = `CREATE TABLE benchmark_rows (
	stream_id VARBINARY(512) PRIMARY KEY,
	version   BIGINT NOT NULL
)`

// writeBenchmarkRow upserts the event's stream row in the projection's
// transaction, as a real projection writes its read model.
func writeBenchmarkRow(ctx context.Context, _ eventsourcing.Event) error {
	_, err := mysql.Tx(ctx).ExecContext(ctx,
		`INSERT INTO benchmark_rows (stream_id, version) VALUES (?, ?)
		 ON DUPLICATE KEY UPDATE version = VALUES(version)`,
		eventsourcing.StreamIDFromContext(ctx), int64(eventsourcing.VersionFromContext(ctx)))
	return err
}
