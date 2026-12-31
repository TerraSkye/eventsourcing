package mysql

import (
	"cmp"
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
	"errors"
	"fmt"
	"slices"
	"strings"
	"time"

	"github.com/terraskye/eventsourcing/automation"
)

var _ automation.Store = (*AutomationStore)(nil)

// chunkSize bounds the rows per statement, well below MySQL's 65535
// placeholders.
const chunkSize = 1000

// AutomationStore is the MySQL [automation.Store]. It keeps which instance
// holds each segment of an automation, and the segment's pauses, in the
// automation_segments table; whether the automation is paused in
// automation_controls; and what each instance last reported in
// automation_instances. [Schema] creates all three. Create the store with
// [NewAutomationStore] and pass it as [automation.Definition.Store].
//
// Every instance that uses the same database shares the leases, so a segment
// is worked by one instance at a time. Time is the database's clock, so the
// instances' clocks need not agree.
//
// MySQL 5.7 has no window functions and no RETURNING, so where the Postgres
// store uses those, this one locks the rows and does the work in Go.
type AutomationStore struct {
	db *sql.DB
}

// NewAutomationStore returns an AutomationStore on db, which must hold the
// tables [Schema] creates.
func NewAutomationStore(db *sql.DB) *AutomationStore {
	return &AutomationStore{db: db}
}

// maxKeyLen is the size of the segment_key column in bytes. InnoDB limits
// what an index can hold, so the column cannot take every key.
const maxKeyLen = 512

// columnKey returns what the segment_key column holds for key: key itself,
// or for one that is too long its start and its SHA-256 hash. longKey is
// then what long_key holds.
func columnKey(key string) string {
	if len(key) <= maxKeyLen {
		return key
	}

	sum := sha256.Sum256([]byte(key))
	hash := hex.EncodeToString(sum[:])

	return key[:maxKeyLen-len(hash)] + hash
}

func longKey(key string) any {
	if len(key) <= maxKeyLen {
		return nil
	}

	return key
}

// segment is a candidate row as Acquire reads it.
type segment struct {
	key, group   string
	epoch        int64
	held, paused bool
	firstSeen    int64
	lastServed   sql.NullInt64
	rank         int
}

// Acquire implements [automation.Store]. It runs in one transaction that
// records the candidates and locks their rows, in key order so that
// instances acquiring at once wait for each other instead of deadlocking; it
// then orders them for fairness and grants the first eligible ones.
func (s *AutomationStore) Acquire(ctx context.Context, name, owner string, candidates []automation.Segment, max int, ttl time.Duration) (automation.AcquireResult, error) {
	var res automation.AcquireResult

	// Drop repeated keys, keeping the first, as memory.AutomationStore does,
	// and sort the rest by column key: the order Acquire locks rows in.
	seen := make(map[string]bool, len(candidates))
	cands := make([]automation.Segment, 0, len(candidates))

	for _, candidate := range candidates {
		if !seen[candidate.Key] {
			seen[candidate.Key] = true
			cands = append(cands, candidate)
		}
	}

	slices.SortFunc(cands, func(a, b automation.Segment) int { return strings.Compare(columnKey(a.Key), columnKey(b.Key)) })

	if len(cands) == 0 {
		return res, nil
	}

	// Acquires of one automation take turns on its control row: instances
	// that insert the same new candidates at once deadlock on InnoDB's gap
	// locks otherwise. The row is created on its own, outside the
	// transaction, so that creating it takes no lock that would be held
	// until the candidates are in.
	if _, err := execRetry(ctx, s.db, `
		INSERT INTO automation_controls (name) VALUES (?)
		ON DUPLICATE KEY UPDATE name = name`,
		name,
	); err != nil {
		return res, fmt.Errorf("mysql: acquire %q: record automation: %w", name, err)
	}

	err := inTx(ctx, s.db, func(tx *sql.Tx) error {
		// The transaction is retried on a deadlock, so start over.
		res = automation.AcquireResult{}
		if _, err := tx.ExecContext(ctx, `SELECT 1 FROM automation_controls WHERE name = ? FOR UPDATE`, name); err != nil {
			return fmt.Errorf("lock automation: %w", err)
		}

		var now int64
		if err := tx.QueryRowContext(ctx, `SELECT `+nowMS).Scan(&now); err != nil {
			return fmt.Errorf("read clock: %w", err)
		}

		// ON DUPLICATE KEY UPDATE locks an existing row too. A candidate
		// without a group keeps the group it was recorded with.
		for chunk := range slices.Chunk(cands, chunkSize) {
			args := make([]any, 0, 5*len(chunk))

			for _, c := range chunk {
				args = append(args, name, columnKey(c.Key), longKey(c.Key), c.Group, now)
			}

			if _, err := tx.ExecContext(ctx, `
				INSERT INTO automation_segments (name, segment_key, long_key, group_key, first_seen)
				VALUES `+strings.Repeat(",(?, ?, ?, ?, ?)", len(chunk))[1:]+`
				ON DUPLICATE KEY UPDATE group_key = IF(VALUES(group_key) <> '', VALUES(group_key), group_key)`,
				args...,
			); err != nil {
				return fmt.Errorf("record candidates: %w", err)
			}
		}

		// The insert has locked every row, and this is the transaction's
		// first plain read, which is when InnoDB takes its snapshot: it sees
		// the latest rows, and nobody changes them until commit. A FOR UPDATE
		// here would ask for the gaps too, a new lock that queues behind a
		// Renew or Release already waiting for one of the rows, and deadlock.
		var segs []segment

		for chunk := range slices.Chunk(cands, chunkSize) {
			args := make([]any, 0, 1+len(chunk))
			args = append(args, name)

			for _, c := range chunk {
				args = append(args, columnKey(c.Key))
			}

			rows, err := tx.QueryContext(ctx, `
				SELECT COALESCE(long_key, segment_key), group_key, epoch,
				       owner <> '' AND lease_until > `+nowMS+`,
				       paused_until > `+nowMS+`,
				       first_seen, last_served
				FROM automation_segments
				WHERE name = ? AND segment_key IN (`+strings.Repeat(",?", len(chunk))[1:]+`)
				ORDER BY segment_key`,
				args...,
			)
			if err != nil {
				return fmt.Errorf("read candidates: %w", err)
			}

			for rows.Next() {
				var sg segment
				if err := rows.Scan(&sg.key, &sg.group, &sg.epoch, &sg.held, &sg.paused, &sg.firstSeen, &sg.lastServed); err != nil {
					rows.Close()
					return fmt.Errorf("read candidates: %w", err)
				}

				segs = append(segs, sg)
			}

			rows.Close()
			if err := rows.Err(); err != nil {
				return fmt.Errorf("read candidates: %w", err)
			}
		}

		// The fairness order of automation.Store, which the reference stores
		// compute with window functions: round-robin across groups by each
		// group's last turn (the latest last_served of its keys, else its
		// earliest first_seen), and within a group by how long each key has
		// waited. Ordering by the rank within the group first makes a
		// multi-grant interleave groups.
		waited := func(sg segment) int64 {
			if sg.lastServed.Valid {
				return sg.lastServed.Int64
			}

			return sg.firstSeen
		}

		slices.SortFunc(segs, func(a, b segment) int {
			return cmp.Or(strings.Compare(a.group, b.group), cmp.Compare(waited(a), waited(b)), strings.Compare(a.key, b.key))
		})
		turn, firstSeen := map[string]int64{}, map[string]int64{}

		for i := range segs {
			sg := &segs[i]

			if i > 0 && segs[i-1].group == sg.group {
				sg.rank = segs[i-1].rank + 1
			}

			if sg.lastServed.Valid && sg.lastServed.Int64 > turn[sg.group] {
				turn[sg.group] = sg.lastServed.Int64
			}

			if f, ok := firstSeen[sg.group]; !ok || sg.firstSeen < f {
				firstSeen[sg.group] = sg.firstSeen
			}
		}

		for g, f := range firstSeen {
			if _, ok := turn[g]; !ok {
				turn[g] = f
			}
		}

		slices.SortFunc(segs, func(a, b segment) int {
			return cmp.Or(cmp.Compare(a.rank, b.rank), cmp.Compare(turn[a.group], turn[b.group]),
				strings.Compare(a.group, b.group), strings.Compare(a.key, b.key))
		})

		var grant []segment

		for _, sg := range segs {
			switch {
			case sg.paused:
			case sg.held:
				res.Active++
			case len(grant) < max:
				res.Active++
				grant = append(grant, sg)
			default:
				res.Active++
				res.Eligible++
			}
		}

		if len(grant) == 0 {
			return nil
		}

		// The rows are locked, so each grant's epoch is the one read plus
		// one.
		args := make([]any, 0, 3+len(grant))
		args = append(args, owner, ttl.Milliseconds(), name)

		for _, sg := range grant {
			args = append(args, columnKey(sg.key))
		}

		if _, err := tx.ExecContext(ctx, `
			UPDATE automation_segments
			SET owner = ?, epoch = epoch + 1, lease_until = `+nowMS+` + ?
			WHERE name = ? AND segment_key IN (`+strings.Repeat(",?", len(grant))[1:]+`)`,
			args...,
		); err != nil {
			return fmt.Errorf("grant: %w", err)
		}

		for _, sg := range grant {
			res.Granted = append(res.Granted, automation.SegmentLease{Name: name, Key: sg.key, Owner: owner, Epoch: uint64(sg.epoch + 1)})
		}

		return nil
	})
	if err != nil {
		return automation.AcquireResult{}, fmt.Errorf("mysql: acquire %q: %w", name, err)
	}

	return res, nil
}

// Renew implements [automation.Store]. A lease is renewed only while its
// owner and epoch are current and it has not expired.
func (s *AutomationStore) Renew(ctx context.Context, held []automation.SegmentLease, ttl time.Duration) ([]automation.SegmentLease, error) {
	lost, err := s.fenced(ctx, held, true, func(tx *sql.Tx, i int) error {
		_, err := tx.ExecContext(ctx, `
			UPDATE automation_segments SET lease_until = `+nowMS+` + ?
			WHERE name = ? AND segment_key = ?`,
			ttl.Milliseconds(), held[i].Name, columnKey(held[i].Key),
		)
		return err
	})
	if err != nil {
		return nil, fmt.Errorf("mysql: renew: %w", err)
	}

	return lost, nil
}

// Release implements [automation.Store]. Each release is fenced on owner and
// epoch; a lost one changes nothing.
func (s *AutomationStore) Release(ctx context.Context, rel []automation.ReleaseRequest) ([]automation.SegmentLease, error) {
	leases := make([]automation.SegmentLease, len(rel))

	for i, rr := range rel {
		leases[i] = rr.Lease
	}

	lost, err := s.fenced(ctx, leases, false, func(tx *sql.Tx, i int) error {
		rr := rel[i]
		_, err := tx.ExecContext(ctx, `
			UPDATE automation_segments
			SET owner = '', lease_until = 0,
			    paused_until = IF(? > 0, GREATEST(paused_until, `+nowMS+` + ?), paused_until),
			    last_served = IF(?, `+nowMS+`, last_served)
			WHERE name = ? AND segment_key = ?`,
			rr.DeferFor.Milliseconds(), rr.DeferFor.Milliseconds(), rr.Served, rr.Lease.Name, columnKey(rr.Lease.Key),
		)
		return err
	})
	if err != nil {
		return nil, fmt.Errorf("mysql: release: %w", err)
	}

	return lost, nil
}

// fenced runs update, in one transaction, for each lease in ls that its
// owner still holds, and returns the others in the order of ls; with live,
// an expired lease is lost too. It locks the rows in key order, as Acquire
// does, so that calls that meet wait for each other instead of deadlocking.
// The fence is a locking read rather than the UPDATE's own WHERE, because
// MySQL counts an UPDATE that leaves a row as it was, such as a renewal in
// the same millisecond, as affecting no rows.
func (s *AutomationStore) fenced(ctx context.Context, ls []automation.SegmentLease, live bool, update func(tx *sql.Tx, i int) error) ([]automation.SegmentLease, error) {
	order := make([]int, len(ls))

	for i := range order {
		order[i] = i
	}

	slices.SortFunc(order, func(a, b int) int {
		return cmp.Or(strings.Compare(ls[a].Name, ls[b].Name), strings.Compare(columnKey(ls[a].Key), columnKey(ls[b].Key)))
	})
	var lost []automation.SegmentLease
	err := inTx(ctx, s.db, func(tx *sql.Tx) error {
		held := make([]bool, len(ls))

		for _, i := range order {
			l := ls[i]
			var alive bool
			err := tx.QueryRowContext(ctx, `
				SELECT lease_until > `+nowMS+` FROM automation_segments
				WHERE name = ? AND segment_key = ? AND owner = ? AND epoch = ?
				FOR UPDATE`,
				l.Name, columnKey(l.Key), l.Owner, int64(l.Epoch),
			).Scan(&alive)
			if errors.Is(err, sql.ErrNoRows) || err == nil && live && !alive {
				continue
			}
			if err != nil {
				return fmt.Errorf("%q segment %q: %w", l.Name, l.Key, err)
			}
			if err := update(tx, i); err != nil {
				return fmt.Errorf("%q segment %q: %w", l.Name, l.Key, err)
			}

			held[i] = true
		}

		lost = nil

		for i, l := range ls {
			if !held[i] {
				lost = append(lost, l)
			}
		}

		return nil
	})
	if err != nil {
		return nil, err
	}

	return lost, nil
}

// Defer implements [automation.Store]. It records key if it is new, and
// keeps a longer pause that is already set.
func (s *AutomationStore) Defer(ctx context.Context, name, key string, d time.Duration) error {
	if _, err := execRetry(ctx, s.db, `
		INSERT INTO automation_segments (name, segment_key, long_key, group_key, first_seen, paused_until)
		VALUES (?, ?, ?, '', `+nowMS+`, `+nowMS+` + ?)
		ON DUPLICATE KEY UPDATE paused_until = GREATEST(paused_until, VALUES(paused_until))`,
		name, columnKey(key), longKey(key), d.Milliseconds(),
	); err != nil {
		return fmt.Errorf("mysql: defer %q segment %q: %w", name, key, err)
	}

	return nil
}

// DeferredFor implements [automation.Store].
func (s *AutomationStore) DeferredFor(ctx context.Context, name, key string) (time.Duration, error) {
	var ms int64
	err := s.db.QueryRowContext(ctx, `
		SELECT GREATEST(paused_until - `+nowMS+`, 0) FROM automation_segments
		WHERE name = ? AND segment_key = ?`,
		name, columnKey(key),
	).Scan(&ms)
	if errors.Is(err, sql.ErrNoRows) {
		return 0, nil
	}
	if err != nil {
		return 0, fmt.Errorf("mysql: deferred for %q segment %q: %w", name, key, err)
	}

	return time.Duration(ms) * time.Millisecond, nil
}

// SetPaused implements [automation.Store].
func (s *AutomationStore) SetPaused(ctx context.Context, name string, paused bool) error {
	if _, err := execRetry(ctx, s.db, `
		INSERT INTO automation_controls (name, paused) VALUES (?, ?)
		ON DUPLICATE KEY UPDATE paused = VALUES(paused)`,
		name, paused,
	); err != nil {
		return fmt.Errorf("mysql: set paused %q: %w", name, err)
	}

	return nil
}

// Paused implements [automation.Store].
func (s *AutomationStore) Paused(ctx context.Context, name string) (bool, error) {
	var paused bool
	err := s.db.QueryRowContext(ctx, `SELECT paused FROM automation_controls WHERE name = ?`, name).Scan(&paused)
	if errors.Is(err, sql.ErrNoRows) {
		return false, nil
	}
	if err != nil {
		return false, fmt.Errorf("mysql: paused %q: %w", name, err)
	}

	return paused, nil
}

// SaveStatus implements [automation.Store]. It also deletes the name's
// expired statuses, so instances that stopped do not pile up, and deletes
// the owner's status outright on a ttl of 0. The two statements run on their
// own instead of in one transaction: the DELETE locks every row of name it
// scans and the gaps between them, so instances that held on to those locks
// while writing their own row would deadlock.
func (s *AutomationStore) SaveStatus(ctx context.Context, name string, st automation.Status, ttl time.Duration) error {
	if _, err := execRetry(ctx, s.db, `
		DELETE FROM automation_instances
		WHERE name = ? AND (heartbeat + ttl_ms < `+nowMS+` OR owner = ? AND ? <= 0)`,
		name, st.Owner, ttl.Milliseconds(),
	); err != nil {
		return fmt.Errorf("mysql: save status %q: expire: %w", name, err)
	}
	if ttl <= 0 {
		return nil
	}
	if _, err := execRetry(ctx, s.db, `
		INSERT INTO automation_instances
		    (name, owner, phase, waiting_for, processed, failed, deferred, last_error, heartbeat, ttl_ms)
		VALUES (?, ?, ?, ?, ?, ?, ?, ?, `+nowMS+`, ?)
		ON DUPLICATE KEY UPDATE
		    phase = VALUES(phase), waiting_for = VALUES(waiting_for),
		    processed = VALUES(processed), failed = VALUES(failed), deferred = VALUES(deferred),
		    last_error = VALUES(last_error), heartbeat = VALUES(heartbeat), ttl_ms = VALUES(ttl_ms)`,
		name, st.Owner, int(st.Phase), text(st.WaitingFor), int64(st.Processed), int64(st.Failed), int64(st.Deferred),
		text(st.LastError), ttl.Milliseconds(),
	); err != nil {
		return fmt.Errorf("mysql: save status %q: %w", name, err)
	}
	return nil
}

// LoadStatuses implements [automation.Store].
func (s *AutomationStore) LoadStatuses(ctx context.Context, name string) ([]automation.Status, error) {
	rows, err := s.db.QueryContext(ctx, `
		SELECT owner, phase, waiting_for, processed, failed, deferred, last_error, `+nowMS+` - heartbeat
		FROM automation_instances
		WHERE name = ? AND heartbeat + ttl_ms >= `+nowMS+`
		ORDER BY owner`,
		name,
	)
	if err != nil {
		return nil, fmt.Errorf("mysql: load statuses %q: %w", name, err)
	}
	defer rows.Close()
	out := []automation.Status{}

	for rows.Next() {
		var (
			st                          automation.Status
			phase                       int
			processed, failed, deferred int64
			ageMS                       int64
		)
		if err := rows.Scan(&st.Owner, &phase, &st.WaitingFor, &processed, &failed, &deferred, &st.LastError, &ageMS); err != nil {
			return nil, fmt.Errorf("mysql: load statuses %q: %w", name, err)
		}

		st.Phase = automation.Phase(phase)
		st.Processed, st.Failed, st.Deferred = uint64(processed), uint64(failed), uint64(deferred)
		st.Age = time.Duration(ageMS) * time.Millisecond
		out = append(out, st)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("mysql: load statuses %q: %w", name, err)
	}

	return out, nil
}

// LoadSegments implements [automation.Store].
func (s *AutomationStore) LoadSegments(ctx context.Context, name string) ([]automation.SegmentState, error) {
	rows, err := s.db.QueryContext(ctx, `
		SELECT COALESCE(long_key, segment_key), group_key,
		       IF(owner <> '' AND lease_until > `+nowMS+`, owner, ''),
		       GREATEST(paused_until - `+nowMS+`, 0)
		FROM automation_segments
		WHERE name = ?`,
		name,
	)
	if err != nil {
		return nil, fmt.Errorf("mysql: load segments %q: %w", name, err)
	}
	defer rows.Close()
	out := []automation.SegmentState{}

	for rows.Next() {
		var (
			seg     automation.SegmentState
			pauseMS int64
		)
		if err := rows.Scan(&seg.Key, &seg.Group, &seg.Owner, &pauseMS); err != nil {
			return nil, fmt.Errorf("mysql: load segments %q: %w", name, err)
		}

		seg.PausedFor = time.Duration(pauseMS) * time.Millisecond
		out = append(out, seg)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("mysql: load segments %q: %w", name, err)
	}

	// MySQL sorts on the first max_sort_length bytes only.
	slices.SortFunc(out, func(a, b automation.SegmentState) int { return strings.Compare(a.Key, b.Key) })

	return out, nil
}
