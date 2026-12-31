package mysql

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/terraskye/eventsourcing/projection"
)

var (
	_ projection.Store           = (*ProjectionStore)(nil)
	_ projection.DeadLetterStore = (*ProjectionStore)(nil)
)

// ProjectionStore is the MySQL [projection.Store]. Create it with
// [NewProjectionStore].
//
// Commit locks the segment's row for the whole unit of work, so a Claim by
// another instance waits for the batch to finish instead of taking the
// segment over halfway, and Reset locks every segment row of the projection,
// so it waits for Commits in progress. A Claim waits no longer than
// innodb_lock_wait_timeout, 50 seconds by default, and then returns an
// error. Every call that takes a [projection.Lease] is fenced on its owner
// and epoch.
type ProjectionStore struct {
	db *sql.DB
}

// NewProjectionStore returns a ProjectionStore on db, which must hold the
// tables [Schema] creates and the read model's tables. The transaction of a
// Commit or Reset is the one handlers see through [Tx].
func NewProjectionStore(db *sql.DB) *ProjectionStore {
	return &ProjectionStore{db: db}
}

// Declare implements [projection.Store]: it creates the segment rows for
// name on first use, and verifies the count has not changed since.
//
// The rows go in with one INSERT that fails when any of them exists, so of
// two instances declaring at once one creates all of its rows and the other
// none. The other's INSERT waits for the first to commit, so the count it
// then reads is the first one's.
func (s *ProjectionStore) Declare(ctx context.Context, name string, segments int, replayUntil uint64) error {
	count, err := s.countSegments(ctx, name)
	if err != nil {
		return err
	}

	if count == 0 {
		values := make([]string, segments)
		args := make([]any, 0, 3*segments)

		for i := range segments {
			values[i] = `(?, ?, ?, ` + nowMS + `)`
			args = append(args, name, i, replayUntil)
		}

		_, err := execRetry(ctx, s.db,
			`INSERT INTO projection_segments (name, segment, replay_until, heartbeat) VALUES `+strings.Join(values, ", "),
			args...,
		)
		if err == nil {
			return nil
		}
		if !isMySQLError(err, errDuplicateEntry) {
			return fmt.Errorf("mysql: declare %q: %w", name, err)
		}
		if count, err = s.countSegments(ctx, name); err != nil {
			return err
		}
	}

	if count != segments {
		return projection.ErrSegmentsChanged
	}

	return nil
}

func (s *ProjectionStore) countSegments(ctx context.Context, name string) (int, error) {
	var count int
	if err := s.db.QueryRowContext(ctx, `SELECT COUNT(*) FROM projection_segments WHERE name = ?`, name).Scan(&count); err != nil {
		return 0, fmt.Errorf("mysql: declare %q: count segments: %w", name, err)
	}

	return count, nil
}

// Claim implements [projection.Store]. MySQL has no UPDATE ... RETURNING, so
// it locks the row, decides in Go and updates. A refresh of the current
// claim keeps its epoch; a takeover raises it. Expiry is judged by the
// current claim's own ttl_ms.
func (s *ProjectionStore) Claim(ctx context.Context, l projection.Lease, ttl time.Duration) (projection.Lease, projection.Checkpoint, bool, error) {
	var (
		cp      projection.Checkpoint
		claimed bool
	)
	err := inTx(ctx, s.db, func(tx *sql.Tx) error {
		var (
			owner   sql.NullString
			epoch   uint64
			expired bool
		)
		err := tx.QueryRowContext(ctx, `
			SELECT owner, epoch, heartbeat < `+nowMS+` - ttl_ms, position, version, replay_until, fingerprint
			FROM projection_segments
			WHERE name = ? AND segment = ?
			FOR UPDATE`,
			l.Name, l.Segment,
		).Scan(&owner, &epoch, &expired, &cp.Position, &cp.Version, &cp.ReplayUntil, &cp.Fingerprint)
		if errors.Is(err, sql.ErrNoRows) {
			return nil
		}
		if err != nil {
			return fmt.Errorf("mysql: claim %q segment %d: %w", l.Name, l.Segment, err)
		}

		current := owner.Valid && owner.String == l.Owner && epoch == l.Epoch

		if !current && owner.Valid && !expired {
			return nil
		}

		if !current {
			epoch++
		}

		if _, err := tx.ExecContext(ctx, `
			UPDATE projection_segments
			SET owner = ?, epoch = ?, ttl_ms = ?, heartbeat = `+nowMS+`
			WHERE name = ? AND segment = ?`,
			l.Owner, epoch, ttl.Milliseconds(), l.Name, l.Segment,
		); err != nil {
			return fmt.Errorf("mysql: claim %q segment %d: %w", l.Name, l.Segment, err)
		}

		l.Epoch, claimed = epoch, true
		return nil
	})
	if err != nil || !claimed {
		return projection.Lease{}, projection.Checkpoint{}, false, err
	}

	return l, cp, true, nil
}

// Commit implements [projection.Store]. It runs fn in a transaction that
// first locks the segment's row and checks l still holds it; fn reaches that
// transaction with [Tx]. A deadlock is not retried here, as that would run
// the handlers again. Commit returns the handler's error, and the runner
// treats a deadlock like any other: it applies the batch's events one by
// one, and an event that fails again falls under
// [projection.Definition.OnError].
func (s *ProjectionStore) Commit(ctx context.Context, l projection.Lease, cp projection.Checkpoint, status projection.Status, fn func(ctx context.Context) error) error {
	return runTx(ctx, s.db, func(tx *sql.Tx) error {
		if err := lockOwned(ctx, tx, l); err != nil {
			return err
		}
		if err := callInTx(ctx, tx, fn); err != nil {
			return err
		}

		if _, err := tx.ExecContext(ctx, `
			UPDATE projection_segments
			SET position = ?, version = ?, replay_until = ?, fingerprint = ?,
			    phase = ?, head = ?, last_error = ?, heartbeat = `+nowMS+`
			WHERE name = ? AND segment = ?`,
			cp.Position, cp.Version, cp.ReplayUntil, cp.Fingerprint,
			status.Phase.String(), status.Head, nullText(status.LastError),
			l.Name, l.Segment,
		); err != nil {
			return fmt.Errorf("mysql: store checkpoint of %q segment %d: %w", l.Name, l.Segment, err)
		}

		return nil
	})
}

// Reset implements [projection.Store], in one transaction that first locks
// every segment row of the projection in segment order: Commits in progress
// finish first, and concurrent Resets cannot deadlock. wipe reaches the
// transaction with [Tx]. MySQL evaluates the SET assignments left to right,
// so replay_until takes the position before it is zeroed.
//
// A Commit can hold its row for longer than innodb_lock_wait_timeout. Reset
// then starts over and waits again, until ctx ends. It only does so while it
// is locking the rows, so wipe runs once.
func (s *ProjectionStore) Reset(ctx context.Context, l projection.Lease, newVersion int, wipe func(ctx context.Context) error) error {
	for {
		locked := false
		err := runTx(ctx, s.db, func(tx *sql.Tx) error {
			rows, err := tx.QueryContext(ctx, `
				SELECT segment, owner, epoch FROM projection_segments
				WHERE name = ? ORDER BY segment FOR UPDATE`,
				l.Name,
			)
			if err != nil {
				return fmt.Errorf("mysql: lock segments of %q: %w", l.Name, err)
			}

			held := false

			for rows.Next() {
				var (
					segment int
					owner   sql.NullString
					epoch   uint64
				)
				if err := rows.Scan(&segment, &owner, &epoch); err != nil {
					_ = rows.Close()
					return fmt.Errorf("mysql: lock segments of %q: %w", l.Name, err)
				}

				held = held || segment == l.Segment && owner.Valid && owner.String == l.Owner && epoch == l.Epoch
			}
			if err := errors.Join(rows.Err(), rows.Close()); err != nil {
				return fmt.Errorf("mysql: lock segments of %q: %w", l.Name, err)
			}

			if !held {
				return projection.ErrClaimLost
			}
			locked = true

			if err := callInTx(ctx, tx, wipe); err != nil {
				return err
			}

			if _, err := tx.ExecContext(ctx, `
				UPDATE projection_segments
				SET replay_until = GREATEST(replay_until, position), position = 0, version = ?, fingerprint = '',
				    head = 0, last_error = NULL,
				    phase = IF(segment = ?, 'starting', 'standby'),
				    owner = IF(segment = ?, owner, NULL),
				    heartbeat = IF(segment = ?, `+nowMS+`, heartbeat)
				WHERE name = ?`,
				newVersion, l.Segment, l.Segment, l.Segment, l.Name,
			); err != nil {
				return fmt.Errorf("mysql: reset checkpoints of %q: %w", l.Name, err)
			}
			if _, err := tx.ExecContext(ctx, `DELETE FROM projection_dead_letters WHERE projection = ?`, l.Name); err != nil {
				return fmt.Errorf("mysql: clear dead letters of %q: %w", l.Name, err)
			}

			// Their segments' rows go with them, by ON DELETE CASCADE.
			if _, err := tx.ExecContext(ctx, `DELETE FROM projection_replays WHERE name = ?`, l.Name); err != nil {
				return fmt.Errorf("mysql: clear replay requests of %q: %w", l.Name, err)
			}

			// Every rebuild requested so far is served by this one. A request
			// made after this statement waits for the row and stays pending.
			if _, err := tx.ExecContext(ctx, `UPDATE projection_rebuilds SET done = requested WHERE name = ?`, l.Name); err != nil {
				return fmt.Errorf("mysql: mark rebuild requests of %q done: %w", l.Name, err)
			}

			return nil
		})
		if locked || !isMySQLError(err, errLockWaitTimeout) || ctx.Err() != nil {
			return err
		}
	}
}

// lockOwned locks l's segment row for the rest of tx, or returns
// [projection.ErrClaimLost] when l is not the segment's current claim. A
// fenced UPDATE alone cannot tell: MySQL reports the rows it changed, not
// the rows it matched, so an update that writes the values already there
// would read as a lost claim.
func lockOwned(ctx context.Context, tx *sql.Tx, l projection.Lease) error {
	var (
		owner sql.NullString
		epoch uint64
	)
	err := tx.QueryRowContext(ctx, `
		SELECT owner, epoch FROM projection_segments
		WHERE name = ? AND segment = ? FOR UPDATE`,
		l.Name, l.Segment,
	).Scan(&owner, &epoch)
	if errors.Is(err, sql.ErrNoRows) {
		return projection.ErrClaimLost
	}
	if err != nil {
		return fmt.Errorf("mysql: lock %q segment %d: %w", l.Name, l.Segment, err)
	}

	if !owner.Valid || owner.String != l.Owner || epoch != l.Epoch {
		return projection.ErrClaimLost
	}

	return nil
}

// Release implements [projection.Store].
func (s *ProjectionStore) Release(ctx context.Context, l projection.Lease) error {
	if _, err := execRetry(ctx, s.db, `
		UPDATE projection_segments
		SET owner = NULL, phase = 'standby'
		WHERE name = ? AND segment = ? AND owner = ? AND epoch = ?`,
		l.Name, l.Segment, l.Owner, l.Epoch,
	); err != nil {
		return fmt.Errorf("mysql: release %q segment %d: %w", l.Name, l.Segment, err)
	}

	return nil
}

// SaveStatus implements [projection.Store], fenced by locking l's segment
// row as Commit does.
func (s *ProjectionStore) SaveStatus(ctx context.Context, l projection.Lease, status projection.Status) error {
	return inTx(ctx, s.db, func(tx *sql.Tx) error {
		if err := lockOwned(ctx, tx, l); err != nil {
			return err
		}

		if _, err := tx.ExecContext(ctx, `
			UPDATE projection_segments
			SET phase = ?, head = ?, last_error = ?, heartbeat = `+nowMS+`
			WHERE name = ? AND segment = ?`,
			status.Phase.String(), status.Head, nullText(status.LastError), l.Name, l.Segment,
		); err != nil {
			return fmt.Errorf("mysql: save status of %q segment %d: %w", l.Name, l.Segment, err)
		}

		return nil
	})
}

// LoadStatuses implements [projection.Store].
func (s *ProjectionStore) LoadStatuses(ctx context.Context, name string) ([]projection.Status, error) {
	rows, err := s.db.QueryContext(ctx, `
		SELECT s.segment, s.phase, s.position, s.version, s.head, s.last_error, s.owner,
		       `+nowMS+` - s.heartbeat, s.ttl_ms, s.replay_until, COALESCE(r.requested > r.done, FALSE)
		FROM projection_segments s
		LEFT JOIN projection_rebuilds r ON r.name = s.name
		WHERE s.name = ?
		ORDER BY s.segment`,
		name,
	)
	if err != nil {
		return nil, fmt.Errorf("mysql: load statuses of %q: %w", name, err)
	}
	defer rows.Close()

	var out []projection.Status

	for rows.Next() {
		var (
			st      projection.Status
			phase   string
			lastErr sql.NullString
			owner   sql.NullString
			ageMS   int64
			ttlMS   int64
		)
		if err := rows.Scan(&st.Segment, &phase, &st.Position, &st.Version, &st.Head, &lastErr, &owner, &ageMS, &ttlMS, &st.ReplayUntil, &st.RebuildRequested); err != nil {
			return nil, fmt.Errorf("mysql: load statuses of %q: %w", name, err)
		}

		switch phase {
		case "standby":
			st.Phase = projection.Standby
		case "catching_up":
			st.Phase = projection.CatchingUp
		case "live":
			st.Phase = projection.Live
		case "stalled":
			st.Phase = projection.Stalled
		default:
			st.Phase = projection.Starting
		}

		st.LastError = lastErr.String
		st.Owner = owner.String

		if owner.Valid {
			st.ClaimTTL = time.Duration(ttlMS) * time.Millisecond
		}

		st.Age = time.Duration(max(ageMS, 0)) * time.Millisecond
		out = append(out, st)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("mysql: load statuses of %q: %w", name, err)
	}

	return out, nil
}

// Heartbeat implements [projection.Store]. Its three statements run on their
// own instead of in one transaction: the expiry DELETE locks every row of
// name it scans, and inside a transaction that also holds the caller's
// upserted row, two instances beating at once would deadlock. Each statement
// is correct on its own, and the read filters by ttl itself.
func (s *ProjectionStore) Heartbeat(ctx context.Context, name, owner string, version int, ttl time.Duration) ([]projection.Instance, error) {
	if ttl == 0 {
		if _, err := execRetry(ctx, s.db, `DELETE FROM projection_instances WHERE name = ? AND owner = ?`, name, owner); err != nil {
			return nil, fmt.Errorf("mysql: leave %q as %q: %w", name, owner, err)
		}

		return nil, nil
	}

	if _, err := execRetry(ctx, s.db, `
		INSERT INTO projection_instances (name, owner, version, heartbeat, ttl_ms)
		VALUES (?, ?, ?, `+nowMS+`, ?)
		ON DUPLICATE KEY UPDATE version = VALUES(version), heartbeat = VALUES(heartbeat), ttl_ms = VALUES(ttl_ms)`,
		name, owner, version, ttl.Milliseconds(),
	); err != nil {
		return nil, fmt.Errorf("mysql: heartbeat %q as %q: %w", name, owner, err)
	}

	if _, err := execRetry(ctx, s.db,
		`DELETE FROM projection_instances WHERE name = ? AND heartbeat < `+nowMS+` - ttl_ms`, name,
	); err != nil {
		return nil, fmt.Errorf("mysql: heartbeat %q as %q: delete expired instances: %w", name, owner, err)
	}

	out, err := s.LoadInstances(ctx, name)
	if err != nil {
		return nil, fmt.Errorf("mysql: heartbeat %q as %q: %w", name, owner, err)
	}

	return out, nil
}

// LoadInstances implements [projection.Store]: it reads the rows whose own
// ttl has not passed, with the number of segments each one claims.
func (s *ProjectionStore) LoadInstances(ctx context.Context, name string) ([]projection.Instance, error) {
	rows, err := s.db.QueryContext(ctx, `
		SELECT m.owner, m.version, `+nowMS+` - m.heartbeat,
		       (SELECT COUNT(*) FROM projection_segments s WHERE s.name = m.name AND s.owner = m.owner)
		FROM projection_instances m
		WHERE m.name = ? AND m.heartbeat >= `+nowMS+` - m.ttl_ms
		ORDER BY m.owner`,
		name,
	)
	if err != nil {
		return nil, fmt.Errorf("mysql: load instances of %q: %w", name, err)
	}
	defer rows.Close()
	var out []projection.Instance

	for rows.Next() {
		var (
			m     projection.Instance
			ageMS int64
		)
		if err := rows.Scan(&m.Owner, &m.Version, &ageMS, &m.Segments); err != nil {
			return nil, fmt.Errorf("mysql: load instances of %q: %w", name, err)
		}

		m.Age = time.Duration(max(ageMS, 0)) * time.Millisecond
		out = append(out, m)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("mysql: load instances of %q: %w", name, err)
	}

	return out, nil
}

// RequestRebuild implements [projection.Store]. Without RETURNING, it reads
// the count back in the transaction that raised it. The check for the
// projection is a plain read: INSERT ... SELECT would share-lock the segment
// rows and make the request wait for every batch in progress.
func (s *ProjectionStore) RequestRebuild(ctx context.Context, name string) (uint64, error) {
	var n uint64
	err := inTx(ctx, s.db, func(tx *sql.Tx) error {
		var declared bool
		if err := tx.QueryRowContext(ctx,
			`SELECT EXISTS (SELECT 1 FROM projection_segments WHERE name = ?)`, name,
		).Scan(&declared); err != nil {
			return fmt.Errorf("mysql: request rebuild of %q: %w", name, err)
		}

		if !declared {
			return projection.ErrUnknownProjection
		}

		if _, err := tx.ExecContext(ctx, `
			INSERT INTO projection_rebuilds (name, requested) VALUES (?, 1)
			ON DUPLICATE KEY UPDATE requested = requested + 1`,
			name,
		); err != nil {
			return fmt.Errorf("mysql: request rebuild of %q: %w", name, err)
		}
		if err := tx.QueryRowContext(ctx, `SELECT requested FROM projection_rebuilds WHERE name = ?`, name).Scan(&n); err != nil {
			return fmt.Errorf("mysql: request rebuild of %q: %w", name, err)
		}

		return nil
	})
	return n, err
}

// Rebuilds implements [projection.Store].
func (s *ProjectionStore) Rebuilds(ctx context.Context, name string) (requested, done uint64, err error) {
	err = s.db.QueryRowContext(ctx, `SELECT requested, done FROM projection_rebuilds WHERE name = ?`, name).Scan(&requested, &done)
	if errors.Is(err, sql.ErrNoRows) {
		return 0, 0, nil
	}
	if err != nil {
		return 0, 0, fmt.Errorf("mysql: read rebuild requests of %q: %w", name, err)
	}

	return requested, done, nil
}

// FailRebuild implements [projection.Store], fenced by locking l's segment
// row as Commit does.
func (s *ProjectionStore) FailRebuild(ctx context.Context, l projection.Lease, requested uint64, errMsg string) error {
	return inTx(ctx, s.db, func(tx *sql.Tx) error {
		if err := lockOwned(ctx, tx, l); err != nil {
			return err
		}

		if _, err := tx.ExecContext(ctx,
			`UPDATE projection_rebuilds SET failed = ?, error = ? WHERE name = ? AND failed <= ?`,
			requested, text(errMsg), l.Name, requested,
		); err != nil {
			return fmt.Errorf("mysql: fail rebuild %d of %q: %w", requested, l.Name, err)
		}

		return nil
	})
}

// RebuildFailure implements [projection.Store].
func (s *ProjectionStore) RebuildFailure(ctx context.Context, name string) (failed uint64, errMsg string, err error) {
	var msg sql.NullString
	err = s.db.QueryRowContext(ctx, `SELECT failed, error FROM projection_rebuilds WHERE name = ?`, name).Scan(&failed, &msg)
	if errors.Is(err, sql.ErrNoRows) {
		return 0, "", nil
	}
	if err != nil {
		return 0, "", fmt.Errorf("mysql: read rebuild failure of %q: %w", name, err)
	}

	return failed, msg.String, nil
}

// SaveDeadLetter implements [projection.DeadLetterStore]. It is called
// inside the Commit that moves the checkpoint past the event, and writes
// through that Commit's transaction.
func (s *ProjectionStore) SaveDeadLetter(ctx context.Context, l projection.Lease, d projection.DeadLetter) error {
	tx, ok := ctx.Value(txKey{}).(*sql.Tx)
	if !ok {
		return errors.New("mysql: SaveDeadLetter called outside a ProjectionStore commit")
	}

	if _, err := tx.ExecContext(ctx, `
		INSERT INTO projection_dead_letters (projection, segment, global_position, stream_id, event_type, error, skipped_at)
		VALUES (?, ?, ?, ?, ?, ?, `+nowMS+`)`,
		l.Name, l.Segment, d.Position, d.StreamID, d.EventType, text(d.Error),
	); err != nil {
		return fmt.Errorf("mysql: save dead letter of %q segment %d at %d: %w", l.Name, l.Segment, d.Position, err)
	}

	return nil
}

// LoadDeadLetters implements [projection.DeadLetterStore].
func (s *ProjectionStore) LoadDeadLetters(ctx context.Context, name string, segment int) ([]projection.DeadLetter, error) {
	rows, err := s.db.QueryContext(ctx, `
		SELECT global_position, stream_id, event_type, error
		FROM projection_dead_letters
		WHERE projection = ? AND segment = ?
		ORDER BY global_position`,
		name, segment,
	)
	if err != nil {
		return nil, fmt.Errorf("mysql: load dead letters of %q segment %d: %w", name, segment, err)
	}
	defer rows.Close()
	var out []projection.DeadLetter

	for rows.Next() {
		var d projection.DeadLetter
		if err := rows.Scan(&d.Position, &d.StreamID, &d.EventType, &d.Error); err != nil {
			return nil, fmt.Errorf("mysql: load dead letters of %q segment %d: %w", name, segment, err)
		}

		out = append(out, d)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("mysql: load dead letters of %q segment %d: %w", name, segment, err)
	}

	return out, nil
}

// DeleteDeadLetter implements [projection.DeadLetterStore]. It is called
// inside the Commit that applies the event again, and writes through that
// Commit's transaction.
func (s *ProjectionStore) DeleteDeadLetter(ctx context.Context, l projection.Lease, position uint64) error {
	tx, ok := ctx.Value(txKey{}).(*sql.Tx)
	if !ok {
		return errors.New("mysql: DeleteDeadLetter called outside a ProjectionStore commit")
	}

	if _, err := tx.ExecContext(ctx, `
		DELETE FROM projection_dead_letters
		WHERE projection = ? AND segment = ? AND global_position = ?`,
		l.Name, l.Segment, position,
	); err != nil {
		return fmt.Errorf("mysql: delete dead letter of %q segment %d at %d: %w", l.Name, l.Segment, position, err)
	}

	return nil
}

// RequestReplay implements [projection.DeadLetterStore], in one transaction
// that records the request and a row for each segment holding dead letters
// of streamID. The segments are read first, with a plain read, so the
// transaction takes no locks on the dead letters a concurrent Reset deletes.
func (s *ProjectionStore) RequestReplay(ctx context.Context, name, streamID string) (uint64, error) {
	var n uint64
	err := inTx(ctx, s.db, func(tx *sql.Tx) error {
		var declared bool
		if err := tx.QueryRowContext(ctx,
			`SELECT EXISTS (SELECT 1 FROM projection_segments WHERE name = ?)`, name,
		).Scan(&declared); err != nil {
			return fmt.Errorf("mysql: request replay of %q stream %q: %w", name, streamID, err)
		}

		if !declared {
			return projection.ErrUnknownProjection
		}

		rows, err := tx.QueryContext(ctx,
			`SELECT DISTINCT segment FROM projection_dead_letters WHERE projection = ? AND stream_id = ? ORDER BY segment`,
			name, streamID,
		)
		if err != nil {
			return fmt.Errorf("mysql: request replay of %q stream %q: %w", name, streamID, err)
		}

		var segments []int

		for rows.Next() {
			var segment int
			if err := rows.Scan(&segment); err != nil {
				_ = rows.Close()
				return fmt.Errorf("mysql: request replay of %q stream %q: %w", name, streamID, err)
			}

			segments = append(segments, segment)
		}
		if err := errors.Join(rows.Err(), rows.Close()); err != nil {
			return fmt.Errorf("mysql: request replay of %q stream %q: %w", name, streamID, err)
		}

		if len(segments) == 0 {
			return nil
		}

		// Not an AUTO_INCREMENT: MySQL 5.7 forgets that counter when it
		// restarts and hands out the numbers of deleted requests again, while
		// a caller may still wait for one.
		if _, err := tx.ExecContext(ctx, `UPDATE projection_replay_counter SET last = last + 1 WHERE id = 1`); err != nil {
			return fmt.Errorf("mysql: request replay of %q stream %q: %w", name, streamID, err)
		}

		var id uint64
		err = tx.QueryRowContext(ctx, `SELECT last FROM projection_replay_counter WHERE id = 1 FOR UPDATE`).Scan(&id)
		if errors.Is(err, sql.ErrNoRows) {
			return fmt.Errorf("mysql: request replay of %q stream %q: projection_replay_counter has no row with id 1; apply Schema", name, streamID)
		}
		if err != nil {
			return fmt.Errorf("mysql: request replay of %q stream %q: %w", name, streamID, err)
		}

		if _, err := tx.ExecContext(ctx, `INSERT INTO projection_replays (id, name, stream_id) VALUES (?, ?, ?)`, id, name, streamID); err != nil {
			return fmt.Errorf("mysql: request replay of %q stream %q: %w", name, streamID, err)
		}

		values := make([]string, len(segments))
		args := make([]any, 0, 2*len(segments))

		for i, segment := range segments {
			values[i] = `(?, ?)`
			args = append(args, id, segment)
		}

		if _, err := tx.ExecContext(ctx,
			`INSERT INTO projection_replay_segments (replay, segment) VALUES `+strings.Join(values, ", "), args...,
		); err != nil {
			return fmt.Errorf("mysql: request replay of %q stream %q: %w", name, streamID, err)
		}

		n = id
		return nil
	})
	return n, err
}

// PendingReplays implements [projection.DeadLetterStore].
func (s *ProjectionStore) PendingReplays(ctx context.Context, name string) ([]projection.Replay, error) {
	rows, err := s.db.QueryContext(ctx, `
		SELECT r.id, r.stream_id, s.segment
		FROM projection_replays r JOIN projection_replay_segments s ON s.replay = r.id
		WHERE r.name = ? AND NOT s.done
		ORDER BY r.id, s.segment`,
		name,
	)
	if err != nil {
		return nil, fmt.Errorf("mysql: load replay requests of %q: %w", name, err)
	}
	defer rows.Close()
	var out []projection.Replay

	for rows.Next() {
		var rp projection.Replay
		if err := rows.Scan(&rp.Number, &rp.StreamID, &rp.Segment); err != nil {
			return nil, fmt.Errorf("mysql: load replay requests of %q: %w", name, err)
		}

		out = append(out, rp)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("mysql: load replay requests of %q: %w", name, err)
	}

	return out, nil
}

// FinishReplay implements [projection.DeadLetterStore], fenced by locking
// l's segment row as Commit does. It locks the request's row too, so of two
// segments finishing it at once, the second sees the first one done; its
// later reads lock as well, because a plain read would see the snapshot the
// transaction started with. MySQL cannot delete from a table it reads in the
// same statement's subquery, so the finished requests are selected first and
// deleted by id.
func (s *ProjectionStore) FinishReplay(ctx context.Context, l projection.Lease, number uint64, errMsg string) error {
	return inTx(ctx, s.db, func(tx *sql.Tx) error {
		if err := lockOwned(ctx, tx, l); err != nil {
			return err
		}

		var streamID string
		err := tx.QueryRowContext(ctx,
			`SELECT stream_id FROM projection_replays WHERE id = ? AND name = ? FOR UPDATE`, number, l.Name,
		).Scan(&streamID)
		if errors.Is(err, sql.ErrNoRows) {
			return nil // deleted by Reset
		}
		if err != nil {
			return fmt.Errorf("mysql: finish replay %d of %q segment %d: %w", number, l.Name, l.Segment, err)
		}

		if _, err := tx.ExecContext(ctx,
			`UPDATE projection_replay_segments SET done = TRUE, error = ? WHERE replay = ? AND segment = ?`,
			nullText(errMsg), number, l.Segment,
		); err != nil {
			return fmt.Errorf("mysql: finish replay %d of %q segment %d: %w", number, l.Name, l.Segment, err)
		}

		// Once every segment tried it without an error, delete it and the
		// earlier requests of its stream that are finished.
		var open int
		if err := tx.QueryRowContext(ctx, `
			SELECT COUNT(*) FROM projection_replay_segments
			WHERE replay = ? AND (NOT done OR error IS NOT NULL)
			LOCK IN SHARE MODE`,
			number,
		).Scan(&open); err != nil {
			return fmt.Errorf("mysql: finish replay %d of %q segment %d: %w", number, l.Name, l.Segment, err)
		}

		if open != 0 {
			return nil
		}

		rows, err := tx.QueryContext(ctx, `
			SELECT r.id FROM projection_replays r
			WHERE r.name = ? AND r.stream_id = ? AND r.id <= ?
			  AND NOT EXISTS (SELECT 1 FROM projection_replay_segments s WHERE s.replay = r.id AND NOT s.done)
			FOR UPDATE`,
			l.Name, streamID, number,
		)
		if err != nil {
			return fmt.Errorf("mysql: finish replay %d of %q segment %d: %w", number, l.Name, l.Segment, err)
		}

		var ids []any

		for rows.Next() {
			var id uint64
			if err := rows.Scan(&id); err != nil {
				_ = rows.Close()
				return fmt.Errorf("mysql: finish replay %d of %q segment %d: %w", number, l.Name, l.Segment, err)
			}

			ids = append(ids, id)
		}
		if err := errors.Join(rows.Err(), rows.Close()); err != nil {
			return fmt.Errorf("mysql: finish replay %d of %q segment %d: %w", number, l.Name, l.Segment, err)
		}

		// The request itself is always among them, as every segment of it is
		// done.
		if _, err := tx.ExecContext(ctx,
			`DELETE FROM projection_replays WHERE id IN (?`+strings.Repeat(`, ?`, len(ids)-1)+`)`, ids...,
		); err != nil {
			return fmt.Errorf("mysql: finish replay %d of %q segment %d: delete finished requests: %w", number, l.Name, l.Segment, err)
		}

		return nil
	})
}

// ReplayResult implements [projection.DeadLetterStore].
func (s *ProjectionStore) ReplayResult(ctx context.Context, name string, number uint64) (int, []string, error) {
	rows, err := s.db.QueryContext(ctx, `
		SELECT s.done, s.error
		FROM projection_replays r JOIN projection_replay_segments s ON s.replay = r.id
		WHERE r.name = ? AND r.id = ?
		ORDER BY s.segment`,
		name, number,
	)
	if err != nil {
		return 0, nil, fmt.Errorf("mysql: read replay %d of %q: %w", number, name, err)
	}
	defer rows.Close()
	pending, errs := 0, []string(nil)

	for rows.Next() {
		var (
			done bool
			msg  sql.NullString
		)
		if err := rows.Scan(&done, &msg); err != nil {
			return 0, nil, fmt.Errorf("mysql: read replay %d of %q: %w", number, name, err)
		}

		switch {
		case !done:
			pending++
		case msg.Valid:
			errs = append(errs, msg.String)
		}
	}
	if err := rows.Err(); err != nil {
		return 0, nil, fmt.Errorf("mysql: read replay %d of %q: %w", number, name, err)
	}

	return pending, errs, nil
}
