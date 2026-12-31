package mysql

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"math"
	"strings"
	"time"

	"github.com/google/uuid"
	"github.com/terraskye/eventsourcing"
)

var (
	_ eventsourcing.EventStore        = (*EventStore)(nil)
	_ eventsourcing.GlobalReader      = (*EventStore)(nil)
	_ eventsourcing.CorrelationLoader = (*EventStore)(nil)
	_ eventsourcing.BackwardReader    = (*EventStore)(nil)
)

// defaultReadLimit is the page size ReadAll uses when ReadOptions.Limit is
// not set.
const defaultReadLimit = 500

const selectEvents = `
	SELECT id, event_id, stream_id, stream_position, event_type, payload, metadata, occurred_at, correlation_id, causation_id
	FROM events`

// likeEscaper escapes a stream prefix for LIKE ... ESCAPE '|', so % and _ in
// it match literally. The backslash, LIKE's default, is no escape under the
// SQL mode NO_BACKSLASH_ESCAPES.
var likeEscaper = strings.NewReplacer(`|`, `||`, `%`, `|%`, `_`, `|_`)

// EventStore is a MySQL-backed [eventsourcing.EventStore] that also
// implements [eventsourcing.GlobalReader] and
// [eventsourcing.CorrelationLoader]. The events table's id column is the
// GlobalPosition that [EventStore.ReadAll] orders by. Create one with
// [NewEventStore].
type EventStore struct {
	db *sql.DB
}

// NewEventStore returns an [EventStore] on db, which must hold the tables
// [Schema] creates.
func NewEventStore(db *sql.DB) *EventStore {
	return &EventStore{db: db}
}

// Save appends events to the stream they share, enforcing the concurrency
// check described by revision, in one transaction. On success
// NextExpectedVersion is the stream's new length and GlobalPosition the id
// of the last event appended.
//
// Every Save first locks the single row of event_append_lock and holds it
// until it commits. InnoDB assigns an AUTO_INCREMENT id at INSERT, but the
// row becomes visible at COMMIT: without the lock, one append could commit
// id 52 while another still holds 51, and a reader that moved past 52 would
// never see 51. With it, appends assign ids and commit one at a time, so ids
// become visible in order and ReadAll needs no visibility filter. The price
// is that appends to different streams do not commit in parallel. The lock
// also serializes appends to one stream, so the revision check cannot race;
// the unique key on (stream_id, stream_position) stays as a safety net.
func (s *EventStore) Save(ctx context.Context, events []eventsourcing.Envelope, revision eventsourcing.StreamState) (eventsourcing.AppendResult, error) {
	if len(events) == 0 {
		return eventsourcing.AppendResult{}, nil
	}

	streamID := events[0].StreamID
	result := eventsourcing.AppendResult{StreamID: streamID}

	for i, e := range events {
		if e.StreamID != streamID {
			return result, fmt.Errorf("save events to stream %q: %w: event %d has different stream ID %q",
				streamID, eventsourcing.ErrInvalidEventBatch, i, e.StreamID)
		}

		if e.EventID == uuid.Nil {
			return result, fmt.Errorf("save events to stream %q: %w: event %d has no event ID",
				streamID, eventsourcing.ErrInvalidEventBatch, i)
		}
	}

	// Encode before the transaction, so the append lock covers only the
	// database work.
	type row struct {
		eventID, eventType, payload, metadata string
		occurredAt                            int64
		correlationID, causationID            string
	}

	rows := make([]row, len(events))

	for i, e := range events {
		payload, err := eventsourcing.EncodeEvent(e.Event)
		if err != nil {
			return result, fmt.Errorf("save events to stream %q: event %d: %w", streamID, i, err)
		}

		metadata, err := eventsourcing.EncodeMetadata(e.Metadata)
		if err != nil {
			return result, fmt.Errorf("save events to stream %q: event %d: %w", streamID, i, err)
		}

		occurredAt := e.OccurredAt

		if occurredAt.IsZero() {
			occurredAt = time.Now()
		}

		rows[i] = row{e.EventID.String(), e.Event.EventType(), string(payload), string(metadata), occurredAt.UnixNano(), e.CorrelationID, e.CausationID}
	}

	err := inTx(ctx, s.db, func(tx *sql.Tx) error {
		var lock int
		err := tx.QueryRowContext(ctx, "SELECT id FROM event_append_lock WHERE id = 1 FOR UPDATE").Scan(&lock)
		if errors.Is(err, sql.ErrNoRows) {
			// Without the row nothing serializes appends.
			return fmt.Errorf("save events to stream %q: event_append_lock has no row with id 1; apply Schema", streamID)
		}
		if err != nil {
			return fmt.Errorf("save events to stream %q: acquire append lock: %w", streamID, err)
		}

		// A locking read sees the latest committed version, whatever the
		// transaction's snapshot.
		var current uint64
		if err := tx.QueryRowContext(ctx,
			"SELECT COALESCE(MAX(stream_position), 0) FROM events WHERE stream_id = ? LOCK IN SHARE MODE", streamID,
		).Scan(&current); err != nil {
			return fmt.Errorf("save events to stream %q: get stream version: %w", streamID, err)
		}

		switch rev := revision.(type) {
		case eventsourcing.Any:
			// no check
		case eventsourcing.NoStream:
			if current != 0 {
				return fmt.Errorf("stream %q: already exists: %w", streamID, eventsourcing.ErrStreamExists)
			}
		case eventsourcing.StreamExists:
			if current == 0 {
				return fmt.Errorf("stream %q: does not exist: %w", streamID, eventsourcing.ErrStreamNotFound)
			}
		case eventsourcing.Revision:
			if current != uint64(rev) {
				return &eventsourcing.StreamRevisionConflictError{
					Stream:           streamID,
					ExpectedRevision: rev,
					ActualRevision:   eventsourcing.Revision(current),
				}
			}
		default:
			return fmt.Errorf("unsupported revision type for stream %s: %w", streamID, eventsourcing.ErrInvalidRevision)
		}

		for i, r := range rows {
			res, err := tx.ExecContext(ctx, `
				INSERT INTO events (event_id, stream_id, stream_position, event_type, payload, metadata, occurred_at, correlation_id, causation_id)
				VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?)`,
				r.eventID, streamID, current+uint64(i)+1, r.eventType, r.payload, r.metadata, r.occurredAt, r.correlationID, r.causationID,
			)
			if err != nil {
				if isMySQLError(err, errDuplicateEntry) {
					return &eventsourcing.StreamRevisionConflictError{
						Stream:           streamID,
						ExpectedRevision: revision,
						ActualRevision:   eventsourcing.Revision(current),
					}
				}

				return fmt.Errorf("save events to stream %q: insert event %d: %w", streamID, i, err)
			}

			id, err := res.LastInsertId()
			if err != nil {
				return fmt.Errorf("save events to stream %q: insert event %d: %w", streamID, i, err)
			}

			result.GlobalPosition = uint64(id)
		}

		result.NextExpectedVersion = current + uint64(len(rows))

		return nil
	})
	if err != nil {
		return eventsourcing.AppendResult{StreamID: streamID}, err
	}

	return result, nil
}

// LoadStream returns an iterator over every event in the stream, oldest
// first. It returns an error wrapping [eventsourcing.ErrStreamNotFound] if
// the stream does not exist. The events are read in full before it returns.
func (s *EventStore) LoadStream(ctx context.Context, id string) (*eventsourcing.Iterator[*eventsourcing.Envelope], error) {
	envs, err := s.query(ctx, selectEvents+" WHERE stream_id = ? ORDER BY stream_position", id)
	if err != nil {
		return nil, fmt.Errorf("load stream %q: %w", id, err)
	}

	if len(envs) == 0 {
		return nil, fmt.Errorf("load stream %q: %w", id, eventsourcing.ErrStreamNotFound)
	}

	return eventsourcing.NewSliceIterator(ctx, envs), nil
}

// LoadStreamFrom returns an iterator over the stream's events after version.
// eventsourcing.NoStream requires the stream not to exist,
// eventsourcing.StreamExists requires that it does, eventsourcing.Any reads
// the whole stream, and a Revision of n returns the events after the n-th.
func (s *EventStore) LoadStreamFrom(ctx context.Context, id string, version eventsourcing.StreamState) (*eventsourcing.Iterator[*eventsourcing.Envelope], error) {
	switch version.(type) {
	case eventsourcing.NoStream:
		var exists bool
		if err := s.db.QueryRowContext(ctx, "SELECT EXISTS(SELECT 1 FROM events WHERE stream_id = ?)", id).Scan(&exists); err != nil {
			return nil, fmt.Errorf("load stream %q: check existence: %w", id, err)
		}

		if exists {
			return nil, fmt.Errorf("load stream %q: expected empty stream: %w", id, eventsourcing.ErrStreamExists)
		}

		return eventsourcing.NewSliceIterator(ctx, []*eventsourcing.Envelope{}), nil

	case eventsourcing.StreamExists:
		envs, err := s.query(ctx, selectEvents+" WHERE stream_id = ? ORDER BY stream_position", id)
		if err != nil {
			return nil, fmt.Errorf("load stream %q: %w", id, err)
		}

		if len(envs) == 0 {
			return nil, fmt.Errorf("load stream %q: expected existing stream: %w", id, eventsourcing.ErrStreamNotFound)
		}

		return eventsourcing.NewSliceIterator(ctx, envs), nil

	case eventsourcing.Any:
		envs, err := s.query(ctx, selectEvents+" WHERE stream_id = ? ORDER BY stream_position", id)
		if err != nil {
			return nil, fmt.Errorf("load stream %q: %w", id, err)
		}

		return eventsourcing.NewSliceIterator(ctx, envs), nil

	default:
		envs, err := s.query(ctx, selectEvents+" WHERE stream_id = ? AND stream_position > ? ORDER BY stream_position",
			id, version.ToRawInt64())
		if err != nil {
			return nil, fmt.Errorf("load stream %q: %w", id, err)
		}

		return eventsourcing.NewSliceIterator(ctx, envs), nil
	}
}

// LoadCorrelation implements [eventsourcing.CorrelationLoader]. Like
// LoadStream, it reads the events in full before it returns.
func (s *EventStore) LoadCorrelation(ctx context.Context, id string) (*eventsourcing.Iterator[*eventsourcing.Envelope], error) {
	if id == "" {
		return nil, fmt.Errorf("load correlation: %w", eventsourcing.ErrEmptyCorrelationID)
	}

	envs, err := s.query(ctx, selectEvents+" WHERE correlation_id = ? ORDER BY id", id)
	if err != nil {
		return nil, fmt.Errorf("load correlation %q: %w", id, err)
	}

	return eventsourcing.NewSliceIterator(ctx, envs), nil
}

// ReadAll implements [eventsourcing.GlobalReader]. Filters run in SQL: event
// types match exactly, and stream prefixes through an escaped LIKE, so % and
// _ in a prefix are not wildcards.
//
// Because Save commits appends one at a time in id order, every id up to the
// highest visible one is either committed or permanently abandoned by a
// rollback, so ReadAll reads up to that id without a visibility filter.
func (s *EventStore) ReadAll(ctx context.Context, after uint64, opts eventsourcing.ReadOptions) (eventsourcing.ReadResult, error) {
	if after > math.MaxInt64 {
		return eventsourcing.ReadResult{}, fmt.Errorf("%w: read all after %d", eventsourcing.ErrInvalidRevision, after)
	}

	limit := opts.Limit

	if limit <= 0 {
		limit = defaultReadLimit
	}

	// Pin the head first and read no further than it, so Next and AtEnd
	// describe the same point in the log even if appends land in between.
	head, err := s.Head(ctx)
	if err != nil {
		return eventsourcing.ReadResult{}, fmt.Errorf("read all: %w", err)
	}

	res := eventsourcing.ReadResult{Next: max(after, head), AtEnd: true}

	if head <= after {
		return res, nil
	}

	where, args := filterSQL(" WHERE id > ? AND id <= ?", []any{after, head}, opts)
	res.Events, err = s.query(ctx, selectEvents+where+" ORDER BY id LIMIT ?", append(args, limit)...)
	if err != nil {
		return eventsourcing.ReadResult{}, fmt.Errorf("read all: %w", err)
	}

	// A full page may stop short of the head; anything less means every row
	// up to the head was scanned.
	if len(res.Events) == limit {
		res.Next = res.Events[len(res.Events)-1].GlobalPosition
		res.AtEnd = res.Next >= head
	}

	return res, nil
}

// ReadAllBackwards implements [eventsourcing.BackwardReader], with the same
// filters as ReadAll. Appends commit in id order, so the rows below any
// visible id are as final as ReadAll needs them to be.
func (s *EventStore) ReadAllBackwards(ctx context.Context, before uint64, opts eventsourcing.ReadOptions) (eventsourcing.ReadResult, error) {
	if before > math.MaxInt64 {
		return eventsourcing.ReadResult{}, fmt.Errorf("%w: read all before %d", eventsourcing.ErrInvalidRevision, before)
	}

	limit := opts.Limit

	if limit <= 0 {
		limit = defaultReadLimit
	}

	cond, args := " WHERE id > 0", []any(nil)

	if before > 0 {
		cond, args = " WHERE id < ?", []any{before}
	}

	where, args := filterSQL(cond, args, opts)
	envs, err := s.query(ctx, selectEvents+where+" ORDER BY id DESC LIMIT ?", append(args, limit)...)
	if err != nil {
		return eventsourcing.ReadResult{}, fmt.Errorf("read all backwards: %w", err)
	}

	// A full page stops at its oldest event; anything less means every row
	// down to the start of the log was scanned.
	res := eventsourcing.ReadResult{Events: envs, Next: before, AtEnd: len(envs) < limit}

	if len(envs) > 0 {
		res.Next = envs[len(envs)-1].GlobalPosition
	}

	return res, nil
}

// filterSQL returns the WHERE clause cond, whose placeholders take args,
// extended with the conditions for opts' filters, and the arguments for all
// of it.
func filterSQL(cond string, args []any, opts eventsourcing.ReadOptions) (string, []any) {
	var where strings.Builder

	where.WriteString(cond)

	if len(opts.EventTypes) > 0 {
		where.WriteString(" AND event_type IN (?" + strings.Repeat(", ?", len(opts.EventTypes)-1) + ")")

		for _, t := range opts.EventTypes {
			args = append(args, t)
		}
	}

	if len(opts.StreamPrefixes) > 0 {
		where.WriteString(" AND (stream_id LIKE ? ESCAPE '|'" + strings.Repeat(" OR stream_id LIKE ? ESCAPE '|'", len(opts.StreamPrefixes)-1) + ")")

		for _, p := range opts.StreamPrefixes {
			args = append(args, likeEscaper.Replace(p)+"%")
		}
	}

	return where.String(), args
}

// Head implements [eventsourcing.GlobalReader]: the highest id in the events
// table, or 0 if it is empty.
func (s *EventStore) Head(ctx context.Context) (uint64, error) {
	var head uint64
	if err := s.db.QueryRowContext(ctx, "SELECT COALESCE(MAX(id), 0) FROM events").Scan(&head); err != nil {
		return 0, fmt.Errorf("head: %w", err)
	}

	return head, nil
}

// Close does nothing: the *sql.DB belongs to the caller, who may share it
// with a [ProjectionStore], and closes it when done.
func (s *EventStore) Close() error {
	return nil
}

// query runs a SELECT built on selectEvents and returns every row, decoded.
func (s *EventStore) query(ctx context.Context, query string, args ...any) ([]*eventsourcing.Envelope, error) {
	rows, err := s.db.QueryContext(ctx, query, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()

	var envs []*eventsourcing.Envelope

	for rows.Next() {
		var (
			env        eventsourcing.Envelope
			eventID    string
			eventType  string
			payload    []byte
			metadata   []byte
			occurredAt int64
		)

		if err := rows.Scan(&env.GlobalPosition, &eventID, &env.StreamID, &env.Version, &eventType, &payload, &metadata,
			&occurredAt, &env.CorrelationID, &env.CausationID); err != nil {
			return nil, fmt.Errorf("scan envelope: %w", err)
		}
		if env.EventID, err = uuid.Parse(eventID); err != nil {
			return nil, fmt.Errorf("scan envelope: event id %q: %w", eventID, err)
		}
		if env.Event, err = eventsourcing.DecodeEvent(eventType, payload); err != nil {
			return nil, fmt.Errorf("scan envelope %d: %w", env.GlobalPosition, err)
		}
		if env.Metadata, err = eventsourcing.DecodeMetadata(metadata); err != nil {
			return nil, fmt.Errorf("scan envelope %d: %w", env.GlobalPosition, err)
		}

		env.OccurredAt = time.Unix(0, occurredAt)
		envs = append(envs, &env)
	}

	return envs, rows.Err()
}
