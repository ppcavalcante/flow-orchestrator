package workflow

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"math"
	"time"
	"unicode/utf8"
)

// A terminal proof is deliberately distinct from the *candidate* stream.
// A child can finish before its parent or vice versa. A discharge cites
// both proof numbers, never the presence/absence of a signal. A re-drive
// of either member revokes this disposition in the same writer.
func terminalDDL() []string {
	ddl := []string{
		`CREATE TABLE member_terminals(
 proof INTEGER PRIMARY KEY AUTOINCREMENT, id TEXT UNIQUE NOT NULL, root TEXT NOT NULL, generation BLOB NOT NULL,
 epoch INTEGER NOT NULL,journal_rev INTEGER NOT NULL,authority TEXT NOT NULL, outcome TEXT NOT NULL,
 lease_token INTEGER NOT NULL, receipt INTEGER NOT NULL, queue_rev INTEGER,
 direct_gen INTEGER,pin_nonce BLOB,drained_epoch INTEGER,attempt_gen INTEGER,
 rollback INTEGER NOT NULL,trigger_cause INTEGER NOT NULL,terminal_at INTEGER NOT NULL,undo_nodes TEXT NOT NULL,clock_epoch INTEGER NOT NULL
) STRICT`,
		`CREATE INDEX member_proofs ON member_terminals(root,generation,terminal_at)`,
		`CREATE INDEX member_proof_clocks ON member_terminals(root,clock_epoch)`,
		`CREATE TABLE family_delivery(
 child TEXT PRIMARY KEY, parent TEXT NOT NULL, generation BLOB NOT NULL,
 child_proof INTEGER, parent_proof INTEGER, CHECK((child_proof IS NULL)=(parent_proof IS NULL))
) STRICT, WITHOUT ROWID`,
		`CREATE INDEX delivery_parent ON family_delivery(parent)`,
		`CREATE TABLE family_terminals(
 seq INTEGER PRIMARY KEY AUTOINCREMENT,root TEXT UNIQUE NOT NULL,generation BLOB NOT NULL,
 family_rev INTEGER NOT NULL,proof INTEGER NOT NULL,journal_rev INTEGER NOT NULL,epoch INTEGER NOT NULL,terminal_at INTEGER NOT NULL,
 retain_until INTEGER NOT NULL,promised_ns INTEGER NOT NULL,policy_rev INTEGER NOT NULL,clock_epoch INTEGER NOT NULL,
 sighted_at INTEGER NOT NULL DEFAULT 0 CHECK(sighted_at=0 OR (clock_epoch<=0 AND sighted_at>=terminal_at))
) STRICT`,
		`CREATE UNIQUE INDEX family_terminal_generation ON family_terminals(generation)`,
		`CREATE INDEX family_terminal_time ON family_terminals(terminal_at,seq,root)`,
		`CREATE TRIGGER trg_retention_obligation AFTER INSERT ON family_members WHEN NEW.id<>NEW.root
 BEGIN
 INSERT INTO family_delivery(child,parent,generation) VALUES(NEW.id,NEW.parent,NEW.generation);
 DELETE FROM member_terminals WHERE id=NEW.parent;
 END`,
		`CREATE TRIGGER trg_retention_revoke AFTER DELETE ON member_terminals
 BEGIN
 DELETE FROM family_terminals WHERE root=OLD.root;
 UPDATE family_delivery SET child_proof=NULL,parent_proof=NULL WHERE child=OLD.id OR parent=OLD.id;
 END`,
		`CREATE TRIGGER trg_retention_preserve BEFORE UPDATE ON retention_families
 WHEN NEW.root<>OLD.root OR NEW.generation<>OLD.generation OR NEW.blocked<OLD.blocked OR NEW.promised_ns<OLD.promised_ns
 OR (OLD.retain_until IS NOT NULL AND (NEW.retain_until IS NULL OR NEW.retain_until<OLD.retain_until))
 BEGIN SELECT RAISE(ABORT,'retention family cannot be reset'); END`,
		`CREATE TRIGGER trg_retention_delivery_lost AFTER DELETE ON family_delivery
 BEGIN DELETE FROM family_terminals WHERE generation=OLD.generation; END`,
		`CREATE TRIGGER trg_retention_delivery_changed AFTER UPDATE ON family_delivery
 BEGIN DELETE FROM family_terminals WHERE generation=OLD.generation; END`,
		`CREATE TRIGGER trg_retention_manifest_lost AFTER DELETE ON family_manifest
 BEGIN DELETE FROM family_terminals WHERE root=OLD.root; END`,
		`CREATE TRIGGER trg_retention_manifest_changed AFTER UPDATE ON family_manifest
 BEGIN DELETE FROM family_terminals WHERE root=OLD.root; END`,
		`CREATE TRIGGER trg_retention_membership_lost AFTER DELETE ON family_members
 BEGIN DELETE FROM member_terminals WHERE id=OLD.id; END`,
		`CREATE TRIGGER trg_retention_revise AFTER UPDATE OF blocked,family_rev,member_count ON retention_families
 BEGIN DELETE FROM family_terminals WHERE root=NEW.root; END`,
		`CREATE TRIGGER trg_retention_enter AFTER UPDATE OF active,epoch ON family_members
 BEGIN DELETE FROM member_terminals WHERE id=NEW.id; END`,
	}
	for _, s := range retentionSources {
		if s.key == "parent_id" {
			continue
		}
		for _, event := range []string{"INSERT", "UPDATE", "DELETE"} {
			side := "NEW"
			if event == "DELETE" {
				side = "OLD"
			}
			// Every key is immutable (see retentionDDL). INSERT also covers
			// REPLACE, whose implicit delete need not invoke a delete trigger.
			ddl = append(ddl, fmt.Sprintf(`CREATE TRIGGER trg_retention_invalidate_%[1]s_%[2]s AFTER %[2]s ON %[1]s
 WHEN EXISTS(SELECT 1 FROM member_terminals WHERE id=%[3]s.%[4]s)
 BEGIN DELETE FROM member_terminals WHERE id=%[3]s.%[4]s; END`, s.table, event, side, s.key))
		}
	}
	return ddl
}

// Only the drive or settlement that proved the disposition calls this.
// Every query below shares its writer. An inconclusive disposition is a
// successful engine operation with no pruning evidence.
type terminalProof struct {
	store                 *SQLiteStore
	dag                   *DAG
	authority, outcome    string
	epoch, token, receipt int64
	nonce                 []byte
	rollback              bool
}

func publishMember(ctx context.Context, q directSQL, id string, p terminalProof, now time.Time) error {
	// Keep invalidation in the outer writer. Optional proof failure must
	// never roll back a successful disposition. If SQLite aborted the entire
	// transaction or cannot restore the savepoint the writer must fail.
	if _, err := q.ExecContext(ctx, "SAVEPOINT retention_publish"); err != nil {
		return nil
	}
	if err := recordMember(ctx, q, id, p, now); err != nil {
		if _, restore := q.ExecContext(ctx, "ROLLBACK TO retention_publish"); restore != nil {
			return errors.Join(err, restore)
		}
	}
	_, err := q.ExecContext(ctx, "RELEASE retention_publish")
	return err
}

func recordMember(ctx context.Context, q directSQL, id string, p terminalProof, now time.Time) error {
	if p.authority == "prepared" {
		if err := checkRetryLink(ctx, q, id, true); err != nil {
			return err
		}
	}
	// Check the persisted partition independently of the in-memory DAG
	// result. Only nodes declaring undo are obligations.
	undo := "[]"
	if p.rollback {
		if p.dag == nil {
			return nil
		}
		names := make([]string, 0)
		for name, n := range p.dag.nodes {
			if n.compensation != nil {
				if !utf8.ValidString(name) {
					return nil
				}
				names = append(names, name)
			}
		}
		encoded, err := json.Marshal(names)
		if err != nil {
			return err
		}
		undo = string(encoded)
		var pending bool
		if err = q.QueryRowContext(ctx, `SELECT EXISTS(SELECT 1 FROM nodes n JOIN json_each(?) j ON n.node_name=j.value
 WHERE n.workflow_id=? AND n.status='completed')`, string(encoded), id).Scan(&pending); err != nil {
			return err
		}
		if pending {
			return nil
		}
	}
	t := now.UnixNano()
	if !time.Unix(0, t).Equal(now) || t <= 0 {
		return nil
	}
	t, epoch, err := p.store.dateProof(ctx, q, t)
	if err != nil {
		return err
	}
	res, err := q.ExecContext(ctx, `INSERT INTO member_terminals(`+memberProofColumns+`)`+memberEvidence, id, p.epoch, p.authority, p.outcome, p.receipt, t, p.token, p.rollback, p.nonce, undo, epoch)
	if err != nil {
		return classifyTxErr("terminal evidence", err)
	}
	n, err := res.RowsAffected()
	if err != nil || n == 0 {
		return err
	}
	return publishFamily(ctx, q, id)
}

// Publication preserves the strongest absolute and relative promises.
// Overflow deliberately leaves the family ineligible. Time trust and
// retirement are separate steps. These records never authorize deletion.
func publishFamily(ctx context.Context, q directSQL, id string) error {
	var root string
	var t, window, epoch int64
	if err := q.QueryRowContext(ctx, `SELECT f.root,
 (SELECT max(terminal_at) FROM member_terminals WHERE root=f.root),
 (SELECT min(clock_epoch) FROM member_terminals WHERE root=f.root),max(f.promised_ns,p.receipt_ns,p.min_ns)
 FROM retention_families f JOIN member_terminals m ON m.root=f.root CROSS JOIN retention_policy p WHERE m.id=?`, id).Scan(&root, &t, &epoch, &window); err != nil {
		return err
	}
	// The most negative stamp identifies the latest unverified member.
	// Keep the promised duration, but extend an absolute deadline only
	// when every member has a trusted timestamp.
	var deadline any
	if epoch > 0 && t > math.MaxInt64-window {
		return execOneRow(ctx, q, "unrepresentable retention promise", `UPDATE retention_families SET blocked=1 WHERE root=?`, root)
	}
	if epoch > 0 {
		deadline = t + window
	}
	if err := execOneRow(ctx, q, "retain terminal promise", `UPDATE retention_families SET
 promised_ns=?1,retain_until=CASE WHEN ?2 IS NULL THEN retain_until ELSE max(coalesce(retain_until,0),?2) END
 WHERE root=?3`, window, deadline, root); err != nil {
		return err
	}
	// A terminal parent's final disposition discharges this exact result.
	// Re-entry must revoke that proof before loading or using a child again.
	if _, err := q.ExecContext(ctx, `UPDATE family_delivery AS e SET
 (child_proof,parent_proof)=(SELECT c.proof,p.proof FROM member_terminals c JOIN member_terminals p
 ON p.id=e.parent AND p.generation=e.generation WHERE c.id=e.child AND c.generation=e.generation)
 WHERE child=?1 OR parent=?1`, id); err != nil {
		return classifyTxErr("record terminal discharge", err)
	}
	_, err := q.ExecContext(ctx, `INSERT INTO family_terminals(root,generation,family_rev,proof,journal_rev,epoch,terminal_at,retain_until,promised_ns,policy_rev,clock_epoch)
 SELECT f.root,f.generation,f.family_rev,r.proof,r.journal_rev,r.epoch,?2,coalesce(f.retain_until,0),f.promised_ns,p.rev,?3
 FROM retention_families f JOIN member_terminals r ON r.id=f.root AND r.generation=f.generation CROSS JOIN retention_policy p
 WHERE f.root=?1 AND f.blocked=0 AND f.member_count=f.family_rev
 AND f.member_count=(SELECT count(*) FROM family_members WHERE root=f.root)
 AND f.member_count=(SELECT count(*) FROM family_manifest WHERE root=f.root)
 AND f.member_count=(SELECT count(*) FROM family_members m JOIN family_manifest h
 ON h.id=m.id AND h.root=m.root AND h.generation=m.generation AND h.parent=m.parent
 AND h.kind=m.kind AND h.edge=m.edge AND h.branch=m.branch
 JOIN member_terminals c ON c.id=m.id AND c.generation=m.generation AND c.root=m.root
 JOIN member_terminals a ON a.id=m.parent AND a.generation=m.generation
 LEFT JOIN family_delivery e ON e.child=m.id AND e.parent=m.parent AND e.generation=m.generation
 LEFT JOIN work_queue w ON w.workflow_id=m.id
 WHERE m.root=f.root AND m.generation=f.generation AND m.active=0
 AND NOT EXISTS(SELECT 1 FROM retired_ids WHERE id=m.id)
 AND (m.id=f.root OR (e.parent_proof=a.proof AND e.child_proof=c.proof))
 AND (m.kind<>'queued' OR (w.parent_id=m.parent AND w.parent_signal=m.edge)))
 AND NOT EXISTS(SELECT 1 FROM family_members m JOIN work_queue w ON w.parent_id=m.id WHERE m.root=f.root
 AND NOT EXISTS(SELECT 1 FROM family_members c WHERE c.id=w.workflow_id AND c.parent=m.id
 AND c.kind='queued' AND c.edge=w.parent_signal AND c.generation=f.generation))`, root, t, epoch)
	if err != nil {
		return classifyTxErr("publish terminal family", err)
	}
	return nil
}

// These are the only two terminal flips outside settlement that can
// discharge a run without a current claimant. Claim-time cancellation
// leaves an unproven owner. It only invalidates.
func (s *SQLiteStore) retentionFlip(ctx context.Context, id, to, authority, stmt string, args ...any) (sql.Result, error) {
	if !s.retention {
		return s.db.ExecContext(ctx, stmt, args...)
	}
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return nil, err
	}
	defer tx.Rollback() //nolint:errcheck // no-op after commit
	if err = s.liveLocked(ctx, tx, id, false); err != nil {
		return nil, err
	}
	res, err := tx.ExecContext(ctx, stmt, args...)
	if err != nil {
		return nil, err
	}
	n, err := res.RowsAffected()
	if err != nil {
		return nil, err
	}
	if n == 1 {
		if err = publishMember(ctx, tx, id, terminalProof{store: s, authority: authority, outcome: to}, s.clock.Now()); err != nil {
			return nil, err
		}
	}
	return res, tx.Commit()
}

// An enrolled ready cancellation can relinquish only its own recorded lease.
func mayReleaseCancel(ctx context.Context, q rowQuerier, workflowID string, seq int64) (bool, error) {
	var releaseCancel bool
	if err := q.QueryRowContext(ctx, `SELECT EXISTS(SELECT 1 FROM family_members m JOIN leases l ON m.id=l.workflow_id
   JOIN dispatch_receipts r ON r.workflow_id=m.id AND l.owner_id=r.owner_id AND l.fencing_token=r.token
   WHERE m.id=? AND r.claim_seq=? AND l.owner_id<>'')`, workflowID, seq).Scan(&releaseCancel); err != nil {
		return false, classifyTxErr("retention cancellation owner", err)
	}
	return releaseCancel, nil
}

// The planner recomputes this exact projection inside the deleting writer.
const memberProofColumns = `id,root,generation,epoch,journal_rev,authority,outcome,lease_token,receipt,queue_rev,
 direct_gen,pin_nonce,drained_epoch,attempt_gen,rollback,trigger_cause,terminal_at,undo_nodes,clock_epoch`
const memberEvidence = ` SELECT m.id,m.root,m.generation,?2,coalesce(j.rev,0),?3,?4,coalesce(l.fencing_token,0),?5,w.wq_rev,
 d.generation,p.nonce,d.drained_epoch,a.generation,coalesce(jr.rolling_back,0),coalesce(jr.trigger_cause,0),?6,?10,?11
 FROM family_members m JOIN retention_families f ON f.root=m.root AND f.generation=m.generation
 LEFT JOIN journal_revs j ON j.workflow_id=m.id
 LEFT JOIN workflows jr ON jr.id=m.id
 LEFT JOIN leases l ON l.workflow_id=m.id
 LEFT JOIN direct_drives d ON d.workflow_id=m.id
 LEFT JOIN direct_pin_receipts p ON p.workflow_id=m.id
 LEFT JOIN work_queue w ON w.workflow_id=m.id
 LEFT JOIN attempt_runs a ON a.workflow_id=m.id
 WHERE m.id=?1 AND m.active=0 AND f.blocked=0
 AND (l.workflow_id IS NULL OR (l.owner_id='' AND l.expiry=0))
 AND ((?7=0 AND ?3<>'raw') OR ?7=coalesce(l.fencing_token,0))
 AND (coalesce(jr.rolling_back,0)=0 OR (?8=1 AND jr.trigger_cause BETWEEN 1 AND 3))
 AND coalesce(jr.saga_debt,0)=0
 AND NOT EXISTS(SELECT 1 FROM waits WHERE workflow_id=m.id)
 AND NOT EXISTS(SELECT 1 FROM direct_lease_steps WHERE workflow_id=m.id)
 AND NOT EXISTS(SELECT 1 FROM dispatch_receipts WHERE workflow_id=m.id AND disposition IN (0,8))
 AND NOT EXISTS(SELECT 1 FROM attempt_resolutions WHERE workflow_id=m.id AND state=1)
 AND NOT EXISTS(SELECT 1 FROM node_attempts WHERE workflow_id=m.id AND (reserved<>0 OR state IN(2,3,7)))
 AND ((a.workflow_id IS NULL AND NOT EXISTS(SELECT 1 FROM node_attempts WHERE workflow_id=m.id))
   OR (a.active=0 AND a.committed_rev=jr.attempt_rev AND a.node_count>0 AND length(a.manifest)>0
    AND a.node_count=(SELECT count(*) FROM node_attempts WHERE workflow_id=m.id)))
 AND ((jr.id IS NOT NULL AND j.rev>0) OR ((w.state IN('failed','cancelled') OR (w.state='done' AND m.root=m.id AND ?3 IN ('settlement','unowned'))) AND jr.id IS NULL AND j.workflow_id IS NULL))
 AND (
  (?3='raw' AND m.kind IN('raw','inline','fan','manual') AND m.epoch=?2 AND d.workflow_id IS NULL
    AND p.workflow_id IS NULL AND w.workflow_id IS NULL AND coalesce(a.queued,0)=0)
  OR (?3='prepared' AND m.kind='prepared' AND d.state=7 AND d.w_open=0 AND d.active_epoch IS NULL
    AND d.predecessor_unknown=0 AND d.epoch=?2 AND p.epoch=?2 AND p.nonce=?9
    AND (d.cancel_at IS NULL OR d.drained_epoch=d.epoch) AND w.workflow_id IS NULL AND (a.workflow_id IS NULL OR (a.queued=0 AND a.generation=1 AND CAST(a.digest AS BLOB)=d.def_digest)))
  OR (m.kind IN('queue','queued') AND w.state=?4 AND w.parked IS NULL AND w.park_reason IS NULL
    AND d.workflow_id IS NULL AND p.workflow_id IS NULL AND coalesce(a.queued,1)=1
    AND ((?3='pending-cancel' AND w.state='cancelled' AND w.attempts=0 AND jr.id IS NULL
        AND NOT EXISTS(SELECT 1 FROM dispatch_receipts WHERE workflow_id=m.id))
     OR (?3='settlement' AND ?5>0 AND EXISTS(SELECT 1 FROM dispatch_receipts r WHERE r.workflow_id=m.id
          AND r.claim_seq=?5 AND r.token=l.fencing_token AND r.disposition=CASE w.state WHEN 'done' THEN 2 WHEN 'failed' THEN 3 WHEN 'cancelled' THEN 4 END)
          AND NOT EXISTS(SELECT 1 FROM dispatch_receipts WHERE workflow_id=m.id AND claim_seq>?5))
     OR (?3='unowned' AND NOT EXISTS(SELECT 1 FROM dispatch_receipts WHERE workflow_id=m.id))))
 )`
