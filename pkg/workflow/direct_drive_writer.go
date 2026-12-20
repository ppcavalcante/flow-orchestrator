package workflow

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"math"
)

// R5b-1 storage hooks. Only the driver will mint this authority, after an
// epoch pin. Empty owner and token mean SP. A renewal does not invalidate
// the driver's journal revision, and intent still permits drain writes.
type directAuthority struct {
	ref    driveRef
	epoch  int64
	digest string
	owner  string
	token  int64
	guard  *leaseGuard
}

type directRevision struct{ writer, journal int64 }
type directOperation int

const (
	directFull directOperation = iota + 1
	directDelta
	directAck
	// A prepared incremental checkpoint uses a complete image. It cannot
	// rely on the raw handle's local shadow after a takeover.
	directIncremental
)

// checkDirectPin runs inside the pinned writer, including for lease steps
// which are installing a *new* token. Journal operations additionally
// require that this token already owns the lease.
func checkDirectPin(ctx context.Context, q directDB, a directAuthority, mp bool) error {
	if q.id != a.ref.WorkflowID {
		return errDirectCorrupt
	}
	if err := a.ref.validate(); err != nil {
		return err
	}
	if err := a.guard.check(); err != nil {
		return err
	}
	if a.epoch <= 0 || a.digest == "" || (mp && (a.token <= 0 || a.owner == "")) || (!mp && (a.token != 0 || a.owner != "")) {
		return ErrFencedOut
	}
	if g := a.guard; g != nil && (g.id != a.ref.WorkflowID || g.owner != a.owner || g.token != FencingToken(a.token)) {
		return ErrFencedOut
	}
	st, err := readDirectStatus(ctx, q, a.ref.WorkflowID)
	if err != nil {
		return err
	}
	if st.Ref != a.ref {
		return errDriveRefStale
	}
	var held bool
	err = q.QueryRowContext(ctx, `SELECT EXISTS(SELECT 1 FROM direct_drives WHERE workflow_id=? AND mode=? AND def_digest=?
   AND active_epoch=? AND active_token IS NULLIF(?,0) AND active_owner IS NULLIF(?,'') AND state<>7 AND w_open=0
   AND NOT EXISTS(SELECT 1 FROM direct_lease_steps WHERE workflow_id=direct_drives.workflow_id))`,
		a.ref.WorkflowID, 1+boolToInt(mp), []byte(a.digest), a.epoch, a.token, a.owner).Scan(&held)
	if err != nil {
		return classifyTxErr("check direct pin", err)
	}
	if !held {
		return ErrFencedOut
	}
	return nil
}

// readDirectRevision refuses an orphaned revision in either direction.
// The first write is the only one allowed to create the anchor.
func readDirectRevision(ctx context.Context, q rowQuerier, id string) (directRevision, error) {
	var r directRevision
	var anchored bool
	var rev sql.NullInt64
	err := q.QueryRowContext(ctx, `SELECT w_rev,EXISTS(SELECT 1 FROM workflows WHERE id=?1),
 (SELECT rev FROM journal_revs WHERE workflow_id=?1)
 FROM direct_drives WHERE workflow_id=?1 AND w_open=0`, id).Scan(&r.writer, &anchored, &rev)
	if errors.Is(err, sql.ErrNoRows) {
		return directRevision{}, errDirectCorrupt
	}
	if err != nil {
		return directRevision{}, classifyTxErr("direct revision", err)
	}
	if rev.Valid != anchored || (r.writer > 0) != anchored || r.writer < rev.Int64 || (rev.Valid && rev.Int64 <= 0) || r.writer < 0 {
		return directRevision{}, errDirectCorrupt
	}
	r.journal = rev.Int64
	return r, nil
}

// The engine owns transaction control. The body is a typed journal or
// mailbox operation, never an application callback. A previous-version
// writer sees only closed rows. This protocol does not sandbox arbitrary
// SQL with permission to forge the entire authorization sequence.
type directWrite struct {
	ledger *attemptWrite
	bind   []attemptNodePolicy
	op     directOperation
	before directRevision
	data   *WorkflowData
	delta  ChangeSet
	ack    []string
	// Draining records already admitted results, compensation and cleanup.
	// Only these writes remain legal after a durable stop.
	drain bool
}

func (s *SQLiteStore) writeDirect(ctx context.Context, a directAuthority, w directWrite) error {
	if a.guard != nil && a.guard.s != s {
		return ErrFencedOut
	}
	return s.directImmediate(ctx, a.ref.WorkflowID, a.guard.check, func(q directDB) error {
		return s.writeDirectTx(ctx, q, a, w)
	})
}

// A future stop or settlement can surround this operation in the same
// directImmediate transaction, after checking intent under the writer.
func (s *SQLiteStore) writeDirectTx(ctx context.Context, q directDB, a directAuthority, w directWrite) error {
	if a.guard != nil && a.guard.s != s {
		return ErrFencedOut
	}
	if err := checkDirectPin(ctx, q, a, s.dur.mp); err != nil {
		return err
	}
	id := a.ref.WorkflowID
	pre, err := readDirectRevision(ctx, q, id)
	if err != nil {
		return err
	}
	if pre != w.before {
		return ErrJournalChanged
	}
	if pre.writer == math.MaxInt64 || pre.journal == math.MaxInt64 {
		return errDirectCorrupt
	}
	if w.op < directFull || w.op > directIncremental {
		return ErrValidation
	}
	if w.op != directFull && w.op != directIncremental && pre.journal == 0 {
		return errDirectCorrupt
	}
	if w.op != directAck && (w.data == nil || w.data.GetWorkflowID() != id) {
		return ErrValidation
	}
	if !w.drain {
		var stopped bool
		if err = q.QueryRowContext(ctx, `SELECT stop_trigger IS NOT NULL FROM direct_drives WHERE workflow_id=?`, id).Scan(&stopped); err != nil {
			return classifyTxErr("direct stop", err)
		}
		if stopped {
			return errDirectStopped
		}
	}
	// Both forms of complete image use the full journal authorization.
	if w.op == directIncremental {
		w.op = directFull
	}
	if err = s.openDirectWriter(ctx, q, a, w.op, pre); err != nil {
		return err
	}
	next := pre
	next.writer++
	switch w.op {
	case directFull, directDelta:
		switch {
		case w.bind != nil:
			err = bindAttemptRunTx(ctx, q, id, false, a.digest, w.bind, nil, unixNanoNow())
		case w.ledger != nil:
			err = w.writeAttempts(ctx, q, id)
		default:
			err = w.writeJournal(ctx, q, id)
		}
		if err != nil {
			return err
		}
		next.journal++
	case directAck:
		for _, sig := range w.ack {
			if e := validateSignalID(sig); e != nil {
				return e
			}
			if _, e := q.ExecContext(ctx, `DELETE FROM signals WHERE workflow_id=? AND sig_id=?`, id, sig); e != nil {
				return classifyTxErr("direct ack", e)
			}
			var left bool
			if e := q.QueryRowContext(ctx, `SELECT EXISTS(SELECT 1 FROM signals WHERE workflow_id=? AND sig_id=?)`, id, sig).Scan(&left); e != nil {
				return classifyTxErr("verify direct ack", e)
			}
			if left {
				return errDirectCorrupt
			}
		}
	default:
		return ErrValidation
	}
	if err = execOneRow(ctx, q, "close direct writer", `UPDATE direct_drives SET w_open=0,w_op=NULL,w_journal_rev=NULL
  WHERE workflow_id=? AND active_epoch=? AND w_open=1 AND w_rev=? AND w_op=? AND w_journal_rev=?
  AND (SELECT rev FROM journal_revs WHERE workflow_id=?)=?`, id, a.epoch, next.writer, w.op, pre.journal, id, next.journal); err != nil {
		return err
	}
	got, err := readDirectRevision(ctx, q, id)
	if err != nil {
		return err
	}
	if got != next {
		return errDirectCorrupt
	}
	return checkDirectPin(ctx, q, a, s.dur.mp)
}

// openDirectWriter checks the pin and the live lease together. Neither
// a stale pin nor a matching lease on its own can open a journal gap.
func (s *SQLiteStore) openDirectWriter(ctx context.Context, q directDB, a directAuthority, op directOperation, pre directRevision) error {
	id := a.ref.WorkflowID
	if q.id != id {
		return errDirectCorrupt
	}
	res, err := q.ExecContext(ctx, `UPDATE direct_drives SET w_open=1,w_rev=w_rev+1,w_op=?1,w_journal_rev=?2
   WHERE workflow_id=?3 AND store_id=?4 AND generation=?5 AND active_epoch=?6 AND w_rev=?7 AND w_open=0
    AND state<>7 AND def_digest=?8 AND mode=?9
    AND ((mode=1 AND NOT EXISTS(SELECT 1 FROM leases WHERE workflow_id=?3))
      OR (mode=2 AND active_owner=?10 AND active_token=?11 AND EXISTS
        (SELECT 1 FROM leases WHERE workflow_id=?3 AND owner_id=?10 AND fencing_token=?11)))`,
		op, pre.journal, id, a.ref.StoreID[:], a.ref.Generation, a.epoch, pre.writer, []byte(a.digest), 1+boolToInt(s.dur.mp), a.owner, a.token)
	if err != nil {
		return classifyTxErr("open direct writer", err)
	}
	if n, e := res.RowsAffected(); e != nil || n != 1 {
		return ErrFencedOut
	}
	return nil
}

func (w directWrite) writeJournal(ctx context.Context, q directDB, id string) error {
	// A delete/reinsert of workflows would advance journal_revs twice.
	if err := journalWrite(ctx, q, `INSERT INTO workflows(id,rolling_back,trigger_cause,updated_at) VALUES (?,?,?,?)
 ON CONFLICT(id) DO UPDATE SET rolling_back=excluded.rolling_back,trigger_cause=excluded.trigger_cause,updated_at=excluded.updated_at`,
		id, boolToInt(w.data.IsRollingBack()), int64(w.data.TriggerCause()), unixNanoNow()); err != nil {
		return err
	}
	return w.writeRows(ctx, q, id)
}

func (w directWrite) writeRows(ctx context.Context, q directDB, id string) error {
	if w.op == directDelta {
		edits, err := writeDeltaRowsTx(ctx, q, id, w.delta, w.data)
		if err != nil {
			return err
		}
		for _, edit := range edits {
			if !edit.del {
				continue
			}
			var left bool
			if e := q.QueryRowContext(ctx, `SELECT
    (?3 AND EXISTS(SELECT 1 FROM nodes WHERE workflow_id=?1 AND node_name=?2)) OR
    (?4 AND EXISTS(SELECT 1 FROM data_kv WHERE workflow_id=?1 AND key=?2)) OR
    (?5 AND EXISTS(SELECT 1 FROM waits WHERE workflow_id=?1 AND node_name=?2))`,
				id, edit.key, edit.dom == deltaNode, edit.dom == deltaData, edit.dom == deltaWait).Scan(&left); e != nil {
				return classifyTxErr("verify direct deletion", e)
			}
			if left {
				return errDirectCorrupt
			}
		}
		return nil
	}
	for _, stmt := range []string{`DELETE FROM nodes WHERE workflow_id=?`, `DELETE FROM data_kv WHERE workflow_id=?`, `DELETE FROM waits WHERE workflow_id=?`} {
		if _, err := q.ExecContext(ctx, stmt, id); err != nil {
			return classifyTxErr("clear direct journal", err)
		}
	}
	var left bool
	if err := q.QueryRowContext(ctx, `SELECT EXISTS(SELECT 1 FROM nodes WHERE workflow_id=?1)
  OR EXISTS(SELECT 1 FROM data_kv WHERE workflow_id=?1) OR EXISTS(SELECT 1 FROM waits WHERE workflow_id=?1)`, id).Scan(&left); err != nil {
		return classifyTxErr("verify direct clear", err)
	}
	if left {
		return errDirectCorrupt
	}
	return writeFullRowsTx(ctx, q, id, w.data)
}

type directLeaseOp int

const (
	directAcquire directLeaseOp = iota + 1
	directRenew
	directRelease
)

// directLeaseTx is the narrow lease step of a prepared MP transaction.
// For acquisition the driver has staged the new pin in this same writer.
// For release the driver clears the pin only after this step succeeds.
// Renewal and release require the exact owner even on a lapsed lease.
func (s *SQLiteStore) directLeaseTx(ctx context.Context, q directDB, a directAuthority, op directLeaseOp) error {
	if !s.dur.mp || (a.guard != nil && a.guard.s != s) {
		return ErrFencedOut
	}
	if err := checkDirectPin(ctx, q, a, true); err != nil {
		return err
	}
	var owner string
	var token, expiry, rev int64
	id := a.ref.WorkflowID
	err := q.QueryRowContext(ctx, `SELECT owner_id,fencing_token,expiry,lease_rev FROM leases WHERE workflow_id=?`, id).Scan(&owner, &token, &expiry, &rev)
	first := errors.Is(err, sql.ErrNoRows)
	if err != nil && !first {
		return classifyTxErr("read direct lease", err)
	}
	if (first && a.epoch != 1) || (!first && (token <= 0 || rev <= 0 || rev == math.MaxInt64)) {
		return errDirectCorrupt
	}
	wall := s.clock.Now()
	target := a.owner
	var until int64
	if op != directRelease {
		until, err = s.checkedExpiry(wall)
		if err != nil {
			return err
		}
	}
	switch op {
	case directAcquire:
		if first {
			next, e := s.firstToken(ctx, q)
			if e != nil {
				return e
			}
			token = next - 1
		}

		// Match claimLocked(fresh=true), including same-owner refresh.
		if !first && owner != "" && owner != a.owner && expiry > wall.UnixNano() {
			return ErrClaimLost
		}
		if token == math.MaxInt64 || a.token != token+1 {
			return ErrFencedOut
		}
	case directRenew, directRelease:
		if first || owner != a.owner || token != a.token {
			return ErrFencedOut
		}
		if op == directRelease {
			target = ""
		}
	default:
		return ErrValidation
	}
	rev++
	if err = execOneRow(ctx, q, "authorize direct lease", `INSERT INTO direct_lease_steps(workflow_id,epoch,owner,token,expiry,rev)
  VALUES(?,?,?,?,?,?)`, id, a.epoch, target, a.token, until, rev); err != nil {
		return err
	}
	if first {
		err = execOneRow(ctx, q, "insert direct lease", `INSERT INTO leases(workflow_id,owner_id,fencing_token,expiry,lease_rev) VALUES(?,?,?,?,?)`, id, target, a.token, until, rev)
	} else {
		err = execOneRow(ctx, q, "update direct lease", `UPDATE leases SET owner_id=?,fencing_token=?,expiry=?,lease_rev=?
   WHERE workflow_id=? AND owner_id=? AND fencing_token=? AND lease_rev=?`, target, a.token, until, rev, id, owner, token, rev-1)
	}
	if err != nil {
		return err
	}
	if err = execOneRow(ctx, q, "verify direct lease", `DELETE FROM direct_lease_steps WHERE workflow_id=?1 AND epoch=?2
  AND EXISTS(SELECT 1 FROM leases WHERE workflow_id=?1 AND owner_id=?3 AND fencing_token=?4 AND expiry=?5 AND lease_rev=?6)`,
		id, a.epoch, target, a.token, until, rev); err != nil {
		return err
	}
	if op == directRenew {
		if err = execOneRow(ctx, q, "stamp direct renewal", `UPDATE direct_drives SET last_renewal=?,renewal_epoch=active_epoch,renewal_token=active_token
   WHERE workflow_id=? AND active_epoch=? AND active_token=? AND active_owner=?`, wall.UnixNano(), id, a.epoch, a.token, a.owner); err != nil {
			return err
		}
	}
	if err = checkDirectPin(ctx, q, a, true); err != nil {
		return fmt.Errorf("direct lease verification: %w", err)
	}
	return nil
}
