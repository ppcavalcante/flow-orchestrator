package workflow

import (
	"context"
	"crypto/rand"
	"database/sql"
	"database/sql/driver"
	"errors"
	"fmt"
	"math"
	"math/big"
	"strings"
	"time"
	"unicode/utf8"
)

// Internal identity behind DriveRef. A physical clone retains the same logical identity.
type driveRef struct {
	StoreID    [16]byte
	WorkflowID string
	Generation uint64
}

var (
	errDirectDriveBound = fmt.Errorf("%w: %s", ErrValidation, sqlDirectBound)
	errDriveRefStale    = fmt.Errorf("%w: stale direct drive reference", ErrValidation)
	errDirectStopped    = errors.New("direct drive stopped before forward checkpoint")
	errDirectCommit     = errors.New("unconfirmed direct drive commit")
	errDirectCorrupt    = fmt.Errorf("%w: inconsistent direct drive", ErrCorruptData)
)

type directState int

const (
	directPrepared directState = iota + 1
	directActive
	directParked
	directInterrupted
	directCancelling
	directStopping // hard halt or rollback: only the journal marker authorizes undo
	directSettled
)

type directStatus struct {
	// A corrupt discovery entry carries only a cursor ID, never a usable ref.
	Corrupt                                                bool
	Ref                                                    driveRef
	State                                                  directState
	Active                                                 bool
	Epoch, DrainedEpoch                                    int64
	CancelRequested, Drained, Terminal, PredecessorUnknown bool
	Reason                                                 uint16
	StopTrigger, Outcome                                   int64
	NextWake                                               time.Time
	Indeterminate                                          bool
	LastRenewal                                            time.Time
}

func validateDirectID(id string) error {
	if !strings.HasPrefix(id, directPrefix) || len(id) == len(directPrefix) || !utf8.ValidString(id) || strings.IndexByte(id, 0) >= 0 {
		return fmt.Errorf("%w: prepared drive needs a %s prefix and nonempty UTF-8 suffix", ErrValidation, directPrefix)
	}
	return validateWorkflowID(id)
}

func (r driveRef) validate() error {
	if r.StoreID == [16]byte{} || r.Generation == 0 || r.Generation > math.MaxInt64 || validateDirectID(r.WorkflowID) != nil {
		return errDriveRefStale
	}
	return nil
}

// directDB deliberately omits transaction control from the writer callbacks.
type directSQL interface {
	sqliteWorkflowQueryer
	sqlExecer
}

// Each writer is scoped to a single ID. The only two paths that open
// authorizations check this scope before issuing any DML.
type directDB struct {
	directSQL
	id string
}

// directImmediate takes the writer on SP as well as MP before reading any
// authority. No callback runs without the lock. A failed COMMIT is ambiguous.
// Never return a connection with an outstanding transaction to the pool.
func (s *SQLiteStore) directImmediate(ctx context.Context, id string, authorize func() error, fn func(directDB) error) (err error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.directImmediateLocked(ctx, id, authorize, fn, false)
}

// Retention cleanup uses the normal busy handler. Shorten it only for an
// earlier caller deadline, since BEGIN itself runs without cancellation.
func (s *SQLiteStore) directImmediateLocked(ctx context.Context, id string, authorize func() error, fn func(directDB) error, limitBusy bool) (err error) {
	c, err := s.db.Conn(ctx)
	if err != nil {
		return classifyTxErr("direct pin", err)
	}
	defer c.Close()                                                               //nolint:errcheck // return the pin
	discard := func() { _ = c.Raw(func(any) error { return driver.ErrBadConn }) } //nolint:errcheck // poison the connection
	if deadline, ok := ctx.Deadline(); limitBusy && ok && time.Until(deadline) < 5*time.Second {
		ms := max(int64(1), time.Until(deadline).Milliseconds()+1)
		defer func() {
			if _, e := c.ExecContext(context.Background(), "PRAGMA busy_timeout=5000"); e != nil {
				discard()
			}
		}()
		if _, e := c.ExecContext(ctx, fmt.Sprintf("PRAGMA busy_timeout=%d", ms)); e != nil {
			return classifyTxErr("retention cleanup budget", e)
		}
	}
	if err = pinFullSync(ctx, c); err != nil {
		discard()
		return err
	}
	committed := false
	if !s.dur.strict {
		defer func() {
			if _, e := c.ExecContext(context.Background(), "PRAGMA synchronous=NORMAL"); e != nil {
				discard()
				if committed {
					err = fmt.Errorf("%w: %w", errFullTxCleanup, e)
				}
			}
		}()
	}
	if err = ctx.Err(); err != nil {
		return err
	}
	if _, err = c.ExecContext(context.Background(), "BEGIN IMMEDIATE"); err != nil {
		return classifyTxErr("direct begin", err)
	}
	defer func() {
		if !committed {
			if _, e := c.ExecContext(context.Background(), "ROLLBACK"); e != nil {
				discard()
			}
		}
	}()
	if err = s.liveLocked(ctx, c, id, authorize != nil); err != nil {
		return err
	}
	if err = fn(directDB{directSQL: c, id: id}); err != nil {
		return err
	}
	// Even a callback that ignored a failed write cannot publish its gap.
	// Both operations must have consumed their authorization before commit.
	var open bool
	query := `SELECT EXISTS(SELECT 1 FROM direct_drives WHERE workflow_id=?1 AND w_open=1)
 OR EXISTS(SELECT 1 FROM direct_lease_steps WHERE workflow_id=?1)`
	if strings.HasPrefix(id, directPrefix) {
		query += ` OR EXISTS(SELECT 1 FROM attempt_runs ar LEFT JOIN workflows j ON j.id=ar.workflow_id
 WHERE ar.workflow_id=?1 AND ar.active=1 AND ar.committed_rev IS NOT j.attempt_rev)`
	}
	if err = c.QueryRowContext(ctx, query, id).Scan(&open); err != nil {
		return classifyTxErr("verify closed direct writers", err)
	}
	if open {
		return errDirectCorrupt
	}
	if s.barrierOwed {
		if err = execOneRow(ctx, c, "direct barrier", `INSERT INTO durability_barrier(id,n) VALUES (1,1) ON CONFLICT(id) DO UPDATE SET n=n+1`); err != nil {
			return err
		}
	}
	if err = ctx.Err(); err != nil {
		return err
	}
	if authorize != nil {
		if err = authorize(); err != nil {
			return err
		}
	}
	if _, err = c.ExecContext(context.Background(), "COMMIT"); err != nil {
		return fmt.Errorf("%w: %w", errDirectCommit, classifyTxErr("direct commit", err))
	}
	committed = true
	s.barrierOwed = false
	return nil
}

// A raw invocation can have external effects before its first checkpoint.
// Permanently arbitrate *only* matching SQLite ids before that window.
func (w *Workflow) reserveRawStart(ctx context.Context) error {
	id := w.WorkflowID
	// A promoted backingStore method can panic on a typed-nil wrapper.
	// Keep the same refusal as acquireDriveGrant before inspecting it.
	if w.Store != nil && interfaceHoldsNil(w.Store) {
		return fmt.Errorf("%w: Workflow.Store holds a typed-nil store value", ErrValidation)
	}
	if store := backingSQLite(w.Store); store != nil && store.retention {
		if err := store.liveEntry(ctx, id, false); err != nil {
			return err
		}
	}

	if !strings.HasPrefix(id, directPrefix) {
		return nil
	}
	switch w.Store.(type) {
	case nil, *InMemoryStore, *JSONFileStore, *FlatBuffersStore:
		return nil
	}
	if err := w.checkGraph(); err != nil {
		return err
	}
	s := backingSQLite(w.Store)
	if s == nil {
		return fmt.Errorf("%w: %s IDs require a known backing store", ErrValidation, directPrefix)
	}
	if err := validateWorkflowID(id); err != nil {
		return err
	}
	err := s.directImmediate(ctx, id, nil, func(q directDB) error {
		kind, e := directKind(ctx, q, id)
		if e != nil {
			return e
		}
		switch kind {
		case 1:
			return nil
		case 2:
			return errDirectDriveBound
		default:
			if s.retention {
				if e = enrollRoot(ctx, q, id, "raw"); e != nil {
					return e
				}
			}
			return execOneRow(ctx, q, "reserve raw drive", `INSERT INTO drive_namespace(workflow_id,kind) VALUES (?,1)`, id)
		}
	})
	if errors.Is(err, errFullTxCleanup) {
		return nil
	}
	return err
}

func directKind(ctx context.Context, q rowQuerier, id string) (int, error) {
	var kind int
	var bound bool
	err := q.QueryRowContext(ctx, `SELECT coalesce((SELECT kind FROM drive_namespace WHERE workflow_id=?1),0),
 EXISTS(SELECT 1 FROM direct_drives WHERE workflow_id=?1)`, id).Scan(&kind, &bound)
	if err != nil {
		return 0, classifyTxErr("direct membership", err)
	}
	if (kind == 2) != bound || kind < 0 || kind > 2 {
		return 0, errDirectCorrupt
	}
	return kind, nil
}

// The Go refusal covers no-op paths too. Storage triggers still arbitrate
// writes racing Prepare and pre-opened connections.
func refuseDirect(ctx context.Context, q rowQuerier, id string) error {
	if !strings.HasPrefix(id, directPrefix) {
		return nil
	}
	kind, err := directKind(ctx, q, id)
	if err != nil {
		return err
	}
	if kind == 2 {
		return errDirectDriveBound
	}
	return nil
}

const directPriorUse = `SELECT
 EXISTS(SELECT 1 FROM workflows WHERE id=?1) OR EXISTS(SELECT 1 FROM journal_revs WHERE workflow_id=?1)
 OR EXISTS(SELECT 1 FROM nodes WHERE workflow_id=?1) OR EXISTS(SELECT 1 FROM waits WHERE workflow_id=?1)
 OR EXISTS(SELECT 1 FROM data_kv WHERE workflow_id=?1) OR EXISTS(SELECT 1 FROM leases WHERE workflow_id=?1)
 OR EXISTS(SELECT 1 FROM attempt_runs WHERE workflow_id=?1) OR EXISTS(SELECT 1 FROM node_attempts WHERE workflow_id=?1)
 OR EXISTS(SELECT 1 FROM attempt_events WHERE workflow_id=?1) OR EXISTS(SELECT 1 FROM attempt_resolutions WHERE workflow_id=?1)
 OR EXISTS(SELECT 1 FROM ready_runs WHERE workflow_id=?1) OR EXISTS(SELECT 1 FROM work_queue WHERE workflow_id=?1 OR parent_id=?1)
 OR EXISTS(SELECT 1 FROM dispatch_receipts WHERE workflow_id=?1) OR EXISTS(SELECT 1 FROM admission_receipts WHERE workflow_id=?1)
 OR EXISTS(SELECT 1 FROM schedule_decisions WHERE workflow_id=?1)
 OR EXISTS(SELECT 1 FROM direct_pin_receipts WHERE workflow_id=?1)`

// Issue the singleton exactly once. Never repair missing identity underneath
// an existing generation. The caller holds the writer through publication.
func directIdentity(ctx context.Context, q directDB) ([]byte, error) {
	var b []byte
	var enabled bool
	err := q.QueryRowContext(ctx, `SELECT store_id,EXISTS(SELECT 1 FROM engine_features WHERE name='direct_drive.v1') FROM store_identity WHERE singleton=1`).Scan(&b, &enabled)
	if err == nil && !enabled {
		return nil, errDirectCorrupt
	}
	if errors.Is(err, sql.ErrNoRows) {
		b = make([]byte, 16)
		if _, err = rand.Read(b); err != nil {
			return nil, err
		}
		err = execOneRow(ctx, q, "create store identity", `INSERT INTO store_identity SELECT 1,?
   WHERE NOT EXISTS(SELECT 1 FROM direct_drives) AND NOT EXISTS(SELECT 1 FROM engine_features WHERE name='direct_drive.v1')`, b)
	}
	if err != nil {
		return nil, err
	}
	if len(b) != 16 || [16]byte(b) == [16]byte{} {
		return nil, errDirectCorrupt
	}
	return b, nil
}

func newDirectGeneration(ctx context.Context, q rowQuerier) (int64, error) {
	for {
		n, err := rand.Int(rand.Reader, big.NewInt(math.MaxInt64))
		if err != nil {
			return 0, err
		}
		gen := n.Int64() + 1
		var exists bool
		if err = q.QueryRowContext(ctx, `SELECT EXISTS(SELECT 1 FROM direct_drives WHERE generation=?)`, gen).Scan(&exists); err != nil {
			return 0, classifyTxErr("direct generation", err)
		}
		if !exists {
			return gen, nil
		}
	}
}

func (s *SQLiteStore) prepareDirectDrive(ctx context.Context, id string) (driveRef, error) {
	if err := validateDirectID(id); err != nil {
		return driveRef{}, err
	}
	// The live-only writer refuses a pruned ID. The immutable terminal
	// reference is still replayable without acquiring that writer.
	var activeRef driveRef
	if s.retention {
		st, err := readDirectStatus(ctx, s.db, id)
		if err == nil {
			if st.Terminal {
				return st.Ref, nil
			}
			activeRef = st.Ref
		} else if !errors.Is(err, errDriveRefStale) {
			return driveRef{}, err
		}
	}
	var ref driveRef
	err := s.directImmediate(ctx, id, nil, func(q directDB) error {
		kind, e := directKind(ctx, q, id)
		if e != nil {
			return e
		}
		if kind == 2 {
			st, er := readDirectStatus(ctx, q, id)
			ref = st.Ref
			return er
		}
		var used bool
		if e = q.QueryRowContext(ctx, directPriorUse, id).Scan(&used); e != nil {
			return classifyTxErr("prepare direct", e)
		}
		if kind != 0 || used {
			return fmt.Errorf("%w: direct drive needs a fresh workflow id", ErrValidation)
		}
		var first bool
		if e = q.QueryRowContext(ctx, `SELECT NOT EXISTS(SELECT 1 FROM store_identity)`).Scan(&first); e != nil {
			return classifyTxErr("direct identity presence", e)
		}
		if first {
			if e = installDirectGuards(ctx, q, s.retention); e != nil {
				return e
			}
		}
		sid, e := directIdentity(ctx, q)
		if e != nil {
			return e
		}
		gen, e := newDirectGeneration(ctx, q)
		if e != nil {
			return e
		}
		if e = enableEngineFeature(ctx, q, featureDirectDrive); e != nil {
			return e
		}
		var enabled bool
		if e = q.QueryRowContext(ctx, `SELECT EXISTS(SELECT 1 FROM engine_features WHERE name=?)`, featureDirectDrive).Scan(&enabled); e != nil {
			return classifyTxErr("verify direct feature", e)
		}
		if !enabled {
			return errDirectCorrupt
		}
		if s.retention {
			if e = enrollRoot(ctx, q, id, "prepared"); e != nil {
				return e
			}
		}
		if e = execOneRow(ctx, q, "reserve prepared id", `INSERT INTO drive_namespace(workflow_id,kind) VALUES (?,2)`, id); e != nil {
			return e
		}
		if e = execOneRow(ctx, q, "prepare direct", `INSERT INTO direct_drives(workflow_id,store_id,generation,prepared_at) VALUES (?,?,?,?)`, id, sid, gen, unixNanoNow()); e != nil {
			return e
		}
		ref = driveRef{[16]byte(sid), id, uint64(gen)} //nolint:gosec // positive generation
		st, e := readDirectStatus(ctx, q, id)
		if e != nil {
			return e
		}
		if st.Ref != ref || st.State != directPrepared {
			return errDirectCorrupt
		}
		return nil
	})
	if errors.Is(err, errRetiredID) && activeRef != (driveRef{}) {
		// Settlement and pruning won after the initial read.
		if st, e := s.driveStatus(ctx, activeRef); e == nil && st.Terminal {
			return st.Ref, nil
		}
	}
	if errors.Is(err, errDirectCommit) {
		if st, e := readDirectStatus(ctx, s.db, id); e == nil {
			return st.Ref, nil
		}
	}
	if err != nil && !errors.Is(err, errFullTxCleanup) {
		return driveRef{}, err
	}
	return ref, nil
}

// One snapshot verifies the reference and feature alongside the status. A gap
// observed by a reader cannot belong to an in-flight writer.
const directStatusQuery = `SELECT d.workflow_id,d.store_id,d.generation,d.state,d.epoch,d.active_epoch IS NOT NULL,d.drained_epoch,
 d.cancel_at,d.cancel_reason,d.stop_trigger,d.outcome,d.predecessor_unknown,
 CASE WHEN renewal_epoch=active_epoch AND renewal_token=active_token THEN last_renewal END,
 (SELECT min(fire_at) FROM waits WHERE workflow_id=d.workflow_id),
 EXISTS(SELECT 1 FROM node_attempts WHERE workflow_id=d.workflow_id AND state IN (7,8)),
 (d.w_open=0 AND i.store_id IS d.store_id AND n.kind IS 2 AND
 NOT EXISTS(SELECT 1 FROM direct_lease_steps WHERE workflow_id=d.workflow_id) AND
 EXISTS(SELECT 1 FROM engine_features WHERE name='direct_drive.v1'))
 FROM direct_drives d LEFT JOIN store_identity i ON i.singleton=1
 LEFT JOIN drive_namespace n ON n.workflow_id=d.workflow_id `

type directScanner interface{ Scan(...any) error }

func scanDirectStatus(row directScanner, discovery bool) (directStatus, error) {
	var st directStatus
	var sid []byte
	var drained, at, reason, stop, outcome, last, wake sql.NullInt64
	var valid bool
	err := row.Scan(&st.Ref.WorkflowID, &sid, &st.Ref.Generation, &st.State, &st.Epoch, &st.Active, &drained, &at, &reason, &stop, &outcome, &st.PredecessorUnknown, &last, &wake, &st.Indeterminate, &valid)
	if wake.Valid {
		st.NextWake = time.Unix(0, wake.Int64).UTC()
	}
	if errors.Is(err, sql.ErrNoRows) {
		return directStatus{}, errDriveRefStale
	}
	if err != nil {
		return directStatus{}, classifyTxErr("direct status", err)
	}
	invalid := func() (directStatus, error) {
		if discovery && st.Ref.WorkflowID != "" {
			return directStatus{Corrupt: true, Ref: driveRef{WorkflowID: st.Ref.WorkflowID}}, nil
		}
		return directStatus{}, errDirectCorrupt
	}
	if !valid || len(sid) != 16 || at.Valid != reason.Valid || reason.Int64 < 0 || reason.Int64 > math.MaxUint16 ||
		st.State < directPrepared || st.State > directSettled ||
		(st.Active && st.State != directActive && st.State != directCancelling && st.State != directStopping) ||
		((st.State == directParked || st.State == directInterrupted) && st.Epoch == 0) ||
		(st.State == directActive && !st.Active) ||
		(at.Valid && (!stop.Valid || (st.State != directCancelling && st.State != directStopping && st.State != directSettled))) ||
		(st.State == directCancelling && !at.Valid) || (st.State == directSettled) != outcome.Valid ||
		(drained.Valid && (!at.Valid || drained.Int64 != st.Epoch || !outcome.Valid)) {
		return invalid()
	}
	st.Ref.StoreID = [16]byte(sid)
	if st.Ref.validate() != nil {
		return invalid()
	}
	st.CancelRequested, st.Reason = at.Valid, uint16(reason.Int64) //nolint:gosec // checked above
	st.Drained, st.DrainedEpoch = drained.Valid, drained.Int64
	st.Terminal, st.Outcome, st.StopTrigger = outcome.Valid, outcome.Int64, stop.Int64
	if last.Valid {
		st.LastRenewal = time.Unix(0, last.Int64).UTC()
	}
	return st, nil
}

func readDirectStatus(ctx context.Context, q rowQuerier, id string) (directStatus, error) {
	return scanDirectStatus(q.QueryRowContext(ctx, directStatusQuery+`WHERE d.workflow_id=?`, id), false)
}

func (s *SQLiteStore) driveStatus(ctx context.Context, r driveRef) (directStatus, error) {
	if err := r.validate(); err != nil {
		return directStatus{}, err
	}
	return readDirectRef(ctx, s.db, r)
}

// Distinguish a missing generation from the wrong database, including one
// that has never been prepared. Valid references still cost one snapshot.
func readDirectRef(ctx context.Context, q rowQuerier, r driveRef) (directStatus, error) {
	st, err := readDirectStatus(ctx, q, r.WorkflowID)
	if errors.Is(err, errDriveRefStale) {
		var same bool
		if e := q.QueryRowContext(ctx, `SELECT EXISTS(SELECT 1 FROM store_identity WHERE singleton=1 AND store_id=?)`, r.StoreID[:]).Scan(&same); e != nil {
			return directStatus{}, classifyTxErr("check drive database", e)
		}
		if !same {
			return directStatus{}, ErrDriveStoreMismatch
		}
	}
	if err != nil {
		return directStatus{}, err
	}
	if st.Ref.StoreID != r.StoreID {
		return directStatus{}, ErrDriveStoreMismatch
	}
	if st.Ref != r {
		return directStatus{}, errDriveRefStale
	}
	return st, nil
}

func (s *SQLiteStore) listDrives(ctx context.Context, after string, limit int) ([]directStatus, error) {
	if limit <= 0 || limit > 1000 {
		return nil, fmt.Errorf("%w: direct page limit must be 1..1000", ErrValidation)
	}
	rows, err := s.db.QueryContext(ctx, directStatusQuery+`WHERE d.state<>7 AND d.workflow_id>? ORDER BY d.workflow_id LIMIT ?`, after, limit)
	if err != nil {
		return nil, classifyTxErr("list direct drives", err)
	}
	defer rows.Close() //nolint:errcheck // read only
	out := make([]directStatus, 0, limit)
	for rows.Next() {
		st, e := scanDirectStatus(rows, true)
		if e != nil {
			return nil, e
		}
		out = append(out, st)
	}
	return out, rows.Err()
}

func (s *SQLiteStore) requestCancel(ctx context.Context, r driveRef, reason uint16) (directStatus, error) {
	if err := r.validate(); err != nil {
		return directStatus{}, err
	}
	// Read settled cancellation replies before entering the live-only writer.
	if s.retention {
		if current, e := s.driveStatus(ctx, r); e != nil || current.Terminal {
			return current, e
		}
	}
	var st directStatus
	err := s.directImmediate(ctx, r.WorkflowID, nil, func(q directDB) error {
		var e error
		st, e = readDirectRef(ctx, q, r)
		if e != nil {
			return e
		}
		if st.Terminal || st.CancelRequested {
			return nil
		}
		if e = execOneRow(ctx, q, "direct cancel", `UPDATE direct_drives
   SET cancel_at=?, cancel_reason=?, stop_trigger=COALESCE(stop_trigger,3),
       state=CASE WHEN state=6 THEN 6 ELSE 5 END
   WHERE workflow_id=? AND store_id=? AND generation=? AND cancel_at IS NULL AND state<>7 AND w_open=0`,
			unixNanoNow(), reason, r.WorkflowID, r.StoreID[:], r.Generation); e != nil {
			return e
		}
		st, e = readDirectStatus(ctx, q, r.WorkflowID)
		if e != nil {
			return e
		}
		if st.Ref != r || !st.CancelRequested || st.Reason != reason {
			return errDirectCorrupt
		}
		return nil
	})
	if errors.Is(err, errDirectCommit) || errors.Is(err, errRetiredID) {
		if current, e := s.driveStatus(ctx, r); e == nil && (current.Terminal || (current.CancelRequested && errors.Is(err, errDirectCommit))) {
			return current, nil
		}
	}
	if err != nil && !errors.Is(err, errFullTxCleanup) {
		return directStatus{}, err
	}
	return st, nil
}
