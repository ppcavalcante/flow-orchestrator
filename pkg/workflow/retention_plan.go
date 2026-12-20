package workflow

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"math"
	"strings"
)

var (
	errLargeFamily = errors.New("family exceeds the page limit")
	errIneligible  = errors.New("incomplete terminal evidence")
)

// Order matters. Consume the ready discriminator before its protected
// queue row and lease. Delete children of the anchor before the anchor.
var purgeTables = [...]string{"ready_runs", "attempt_events", "signals", "waits", "nodes", "data_kv", "workflows", "work_queue", "leases"}

type memberPlan struct {
	id                string
	proof, rev, token int64
	counts            [len(purgeTables)]int
	nodes, run        int
	history           bool
}
type familyPlan struct {
	root                                string
	gen                                 []byte
	seq, terminal, window, until, floor int64
	members                             []memberPlan
	cost                                int
}

// Limit first. The enclosing count sees at most budget+1 rows, including
// for corrupt descriptors which understate the size. All probes use an
// equality prefix on a primary key or a permanent covering index.
func limitedRows(ctx context.Context, q rowQuerier, table, key string, id any, budget int) (int, error) {
	var n int
	stmt := "SELECT count(*) FROM (SELECT 1 FROM " + table + " WHERE " + key + "=? LIMIT ?)"
	if err := q.QueryRowContext(ctx, stmt, id, budget+1).Scan(&n); err != nil {
		return 0, err
	} //nolint:gosec // engine constants
	if n > budget {
		return 0, errLargeFamily
	}
	return n, nil
}

func (f *familyPlan) inspect(ctx context.Context, q sqliteWorkflowQueryer, limit int) error {
	var size int
	var window, until int64
	err := q.QueryRowContext(ctx, `SELECT a.member_count,a.promised_ns,coalesce(a.retain_until,0)
 FROM retention_families a JOIN family_terminals t USING(root,generation)
 JOIN member_terminals m ON m.id=t.root AND m.generation=t.generation
 WHERE a.root=? AND a.generation=? AND t.seq=? AND a.blocked=0 AND a.member_count>0
 AND a.member_count=a.family_rev AND a.family_rev=t.family_rev
 AND t.clock_epoch=(SELECT min(clock_epoch) FROM member_terminals WHERE root=a.root)
 AND t.proof=m.proof AND t.epoch=m.epoch AND t.journal_rev=m.journal_rev
 AND t.promised_ns<=a.promised_ns AND t.retain_until<=coalesce(a.retain_until,0)`, f.root, f.gen, f.seq).Scan(&size, &window, &until)
	if errors.Is(err, sql.ErrNoRows) {
		return errIneligible
	}
	if err != nil {
		return err
	}
	if size > limit/7 {
		return errLargeFamily
	}
	f.window = max(f.window, window)
	f.until = max(f.until, until)
	// Scope insert and removal, marker, membership, manifest and proof per
	// member, n-1 delivery links, root proof, family row and one floor write.
	f.cost = 7*size + 2
	for _, probe := range []struct {
		table, key string
		value      any
		want       int
	}{
		{"family_members", "root", f.root, size}, {"family_manifest", "root", f.root, size},
		{"member_terminals", "root", f.root, size}, {"family_delivery", "generation", f.gen, size - 1},
	} {
		got, e := limitedRows(ctx, q, probe.table, probe.key, probe.value, probe.want)
		if e != nil {
			return e
		}
		if got != probe.want {
			return errIneligible
		}
	}
	// The parent must precede its child in the immutable enrollment log.
	// This rules out disconnected cycles even if all edge counts match.
	rows, err := q.QueryContext(ctx, `SELECT m.id,p.proof,p.journal_rev,p.lease_token,p.terminal_at
 FROM family_manifest h JOIN family_members m ON m.id=h.id AND m.generation=h.generation AND m.root=h.root
 AND m.parent=h.parent AND m.edge=h.edge AND m.kind=h.kind AND m.branch=h.branch
 JOIN member_terminals p ON p.id=m.id AND p.generation=m.generation AND p.root=m.root
 JOIN family_manifest a ON a.id=m.parent AND a.generation=m.generation AND a.root=m.root
 JOIN member_terminals b ON b.id=m.parent AND b.generation=m.generation AND b.root=m.root
 LEFT JOIN family_delivery d ON d.child=m.id
 LEFT JOIN work_queue w ON w.workflow_id=m.id
 WHERE h.root=?1 AND h.generation=?2 AND h.ordinal BETWEEN 1 AND ?3 AND m.active=0
 AND ((h.ordinal=1 AND m.id=h.root AND m.parent=m.id AND d.child IS NULL)
 OR (h.ordinal>1 AND a.ordinal<h.ordinal AND d.parent=m.parent AND d.generation=m.generation
 AND d.parent_proof=b.proof AND d.child_proof=p.proof))
 AND (m.kind<>'queued' OR (w.parent_id=m.parent AND w.parent_signal=m.edge))
 AND (m.kind<>'queue' OR (w.parent_id IS NULL AND w.parent_signal IS NULL))
 AND NOT EXISTS(SELECT 1 FROM retention_legacy WHERE id=m.id)
 AND NOT EXISTS(SELECT 1 FROM retired_ids WHERE id=m.id)
 AND NOT EXISTS(SELECT 1 FROM family_manifest x WHERE x.parent=m.id AND (x.generation<>m.generation OR x.root<>m.root))
 AND NOT EXISTS(SELECT 1 FROM family_members x WHERE x.parent=m.id AND (x.generation<>m.generation OR x.root<>m.root))
 AND NOT EXISTS(SELECT 1 FROM family_delivery x WHERE x.parent=m.id AND x.generation<>m.generation)
 AND NOT EXISTS(SELECT 1 FROM work_queue x WHERE x.parent_id=m.id AND NOT EXISTS(
 SELECT 1 FROM family_members c WHERE c.parent=m.id AND c.id=x.workflow_id AND c.kind='queued'
 AND c.generation=m.generation AND c.edge=x.parent_signal))
 ORDER BY h.ordinal`, f.root, f.gen, size)
	if err != nil {
		return err
	}
	defer rows.Close() //nolint:errcheck // read cursor
	var latest int64
	for rows.Next() {
		var m memberPlan
		var t int64
		if e := rows.Scan(&m.id, &m.proof, &m.rev, &m.token, &t); e != nil {
			return e
		}
		if t <= 0 || m.id == "" || strings.HasPrefix(m.id, scheduleLeasePrefix) || m.rev < 0 || m.rev == math.MaxInt64 || m.token < 0 {
			return errIneligible
		}
		latest = max(latest, t)
		f.members = append(f.members, m)
		f.floor = max(f.floor, m.token)
	}
	if err = rows.Err(); err != nil {
		return err
	}
	if len(f.members) != size || latest != f.terminal {
		return errIneligible
	}
	ledgerBudget := limit
	for i := range f.members {
		m := &f.members[i]
		for j, table := range purgeTables {
			if f.cost > limit {
				return errLargeFamily
			}
			n, e := limitedRows(ctx, q, table, purgeKey(table), m.id, limit-f.cost)
			if e != nil {
				return e
			}
			m.counts[j] = n
			f.cost += n
			if table == "workflows" {
				f.cost += n
			} // journal_revs advances even on DELETE
		}
		for _, table := range []string{"node_attempts", "attempt_resolutions"} {
			n, e := limitedRows(ctx, q, table, "workflow_id", m.id, ledgerBudget)
			if e != nil {
				return e
			}
			ledgerBudget -= n
		}
		if e := m.validate(ctx, q); e != nil {
			return e
		}
		f.cost += m.nodes + m.run + int(boolToInt(m.history))
	}
	return nil
}

func purgeKey(table string) string {
	if table == "workflows" {
		return "id"
	}
	return "workflow_id"
}

func (m *memberPlan) validate(ctx context.Context, q sqliteWorkflowQueryer) error {
	var authority, outcome, undo string
	var epoch, receipt, t, rollback, stamp int64
	var nonce []byte
	var attempt sql.NullInt64
	if err := q.QueryRowContext(ctx, `SELECT authority,outcome,epoch,receipt,terminal_at,rollback,pin_nonce,attempt_gen,undo_nodes,clock_epoch,
 EXISTS(SELECT 1 FROM admission_receipts WHERE workflow_id=?1) OR EXISTS(SELECT 1 FROM dispatch_receipts WHERE workflow_id=?1)
 FROM member_terminals WHERE id=?1 AND proof=?2`, m.id, m.proof).Scan(&authority, &outcome, &epoch, &receipt, &t, &rollback, &nonce, &attempt, &undo, &stamp, &m.history); err != nil {
		return err
	}
	// EXCEPT is NULL-safe across all columns. The current row must still
	// be obtainable from the same authoritative settlement and incarnation.
	// memberEvidence refuses saga debt (M26 R5), so a run that owes a
	// rollback is ineligible here, never corrupt.
	var ok bool
	if err := q.QueryRowContext(ctx, `SELECT NOT EXISTS(SELECT `+memberProofColumns+` FROM member_terminals WHERE id=?1
 EXCEPT `+memberEvidence+`)`, m.id, epoch, authority, outcome, receipt, t, m.token, rollback, nonce, undo, stamp).Scan(&ok); err != nil {
		return err
	}
	if !ok {
		return errIneligible
	}
	if err := q.QueryRowContext(ctx, `SELECT
 NOT EXISTS(SELECT 1 FROM dispatch_receipts INDEXED BY retention_bad_claim WHERE workflow_id=?1 AND (disposition NOT BETWEEN 2 AND 7
 OR token<=0 OR owner_id='' OR executed NOT IN(0,1)))
 AND NOT EXISTS(SELECT 1 FROM json_each(?2) j CROSS JOIN nodes n ON n.node_name=j.value
 WHERE n.workflow_id=?1 AND n.status='completed')
 AND (?3=0 OR ?5<>'settlement' OR EXISTS(SELECT 1 FROM ready_runs WHERE workflow_id=?1 AND retry=1 AND capability=?6))
 AND NOT EXISTS(SELECT 1 FROM ready_runs WHERE workflow_id=?1 AND
 (retry<>?3 OR NOT EXISTS(SELECT 1 FROM work_queue WHERE workflow_id=?1)))
 AND NOT EXISTS(SELECT 1 FROM work_queue w WHERE w.workflow_id=?1 AND
 (state NOT IN ('done','cancelled','failed') OR
 (sched_id IS NOT NULL AND NOT EXISTS(SELECT 1 FROM schedule_decisions d WHERE d.schedule_id=w.sched_id
 AND d.sequence=w.sched_seq AND d.workflow_id=?1 AND d.consumes=1 AND d.reason=?4))))
 AND NOT EXISTS(SELECT 1 FROM family_members WHERE pin_source=?1 AND active=1)
 AND NOT EXISTS(SELECT 1 FROM drive_namespace WHERE workflow_id=?1 AND kind=2 AND ?5<>'prepared')`,
		m.id, undo, boolToInt(attempt.Valid), SlotCreated, authority, readyCapQueue).Scan(&ok); err != nil {
		return err
	}
	if !ok {
		return errIneligible
	}
	if authority == "prepared" {
		if err := checkRetryLink(ctx, q, m.id, true); err != nil {
			return err
		}
		st, e := readDirectStatus(ctx, q, m.id)
		if e != nil {
			return e
		}
		if !st.Terminal || st.Active || st.PredecessorUnknown || st.CancelRequested && !st.Drained || fmt.Sprint(st.Outcome) != outcome || len(nonce) != 16 {
			return errIneligible
		}
	}
	if !attempt.Valid {
		if err := q.QueryRowContext(ctx, `SELECT EXISTS(SELECT 1 FROM attempt_events WHERE workflow_id=?1)
 OR EXISTS(SELECT 1 FROM attempt_resolutions WHERE workflow_id=?1)`, m.id).Scan(&ok); err != nil {
			return err
		}
		if ok {
			return errIneligible
		}
		return nil
	}
	ob, err := boundObligations(ctx, q, m.id, int64(boolToInt(authority == "settlement")), nil)
	if err != nil {
		return err
	}
	if !ob.retired || ob.any() {
		return errIneligible
	}
	if err = q.QueryRowContext(ctx, `SELECT
 NOT EXISTS(SELECT 1 FROM attempt_resolutions r WHERE r.workflow_id=?1 AND
 (r.generation<>?2 OR r.state NOT IN (2,3) OR (r.state=2)<>(r.applied_seq>0) OR NOT EXISTS(
 SELECT 1 FROM node_attempts n WHERE n.workflow_id=?1 AND n.node_name=r.node_name AND n.used=r.attempt)))
 AND NOT EXISTS(SELECT 1 FROM attempt_events e WHERE e.workflow_id=?1 AND NOT EXISTS(
 SELECT 1 FROM node_attempts n WHERE n.workflow_id=?1 AND n.node_name=e.node_name AND n.last_seq>=e.seq)),
 (SELECT count(*) FROM node_attempts n WHERE n.workflow_id=?1 AND n.removed_through<
 (SELECT max(seq) FROM attempt_events WHERE workflow_id=?1 AND node_name=n.node_name)),
 (SELECT count(*) FROM attempt_runs WHERE workflow_id=?1 AND removed_through<
 (SELECT max(seq) FROM attempt_events WHERE workflow_id=?1))`, m.id, attempt.Int64).Scan(&ok, &m.nodes, &m.run); err != nil {
		return err
	}
	if !ok {
		return errIneligible
	}
	return nil
}
