package workflow

import (
	"context"
	"fmt"
)

// A suppressed DELETE is just as unsafe as a partial cascade. Check direct
// effects here and all indirect effects with total_changes before commit.
func pruneChange(ctx context.Context, q directSQL, want int, stmt string, args ...any) error {
	res, err := q.ExecContext(ctx, stmt, args...)
	if err != nil {
		return err
	}
	n, err := res.RowsAffected()
	if err != nil {
		return err
	}
	if n != int64(want) {
		return fmt.Errorf("%w: retention expected %d rows, changed %d", ErrCorruptData, want, n)
	}
	return nil
}

func (f *familyPlan) retire(ctx context.Context, q directSQL) error {
	n := len(f.members)
	for _, m := range f.members {
		if err := pruneChange(ctx, q, 1, `INSERT INTO retention_scope(id,generation,seq,proof,journal_rev) VALUES(?,?,?,?,?)`, m.id, f.gen, f.seq, m.proof, m.rev); err != nil {
			return err
		}
	}
	// Remove the root proof and delivery links first so normal invalidation
	// triggers have no further effects. Raise the floor before any lease goes.
	for _, op := range []struct {
		count int
		stmt  string
		args  []any
	}{
		{1, "DELETE FROM family_terminals WHERE root=? AND generation=? AND seq=?", []any{f.root, f.gen, f.seq}},
		{n - 1, "DELETE FROM family_delivery WHERE generation=?", []any{f.gen}},
		{n, "DELETE FROM member_terminals WHERE root=? AND generation=?", []any{f.root, f.gen}},
		{n, "DELETE FROM family_manifest WHERE root=? AND generation=?", []any{f.root, f.gen}},
		{1, "UPDATE retention_policy SET token_floor=max(token_floor,?) WHERE singleton=1", []any{f.floor}},
	} {
		if err := pruneChange(ctx, q, op.count, op.stmt, op.args...); err != nil {
			return err
		}
	}
	for i := range f.members {
		m := &f.members[i]
		if err := m.remove(ctx, q); err != nil {
			return err
		}
		if m.history {
			if err := pruneChange(ctx, q, 1, `INSERT INTO retention_expiry(id,generation,terminal_at,promised_ns,retain_until)
 VALUES (?,?,?,?,?)`, m.id, f.gen, f.terminal, f.window, f.until); err != nil {
				return err
			}
		}
		if err := pruneChange(ctx, q, 1, "INSERT INTO retired_ids(id,generation,journal_rev) VALUES(?,?,?)", m.id, f.gen, m.rev); err != nil {
			return err
		}
	}
	if err := pruneChange(ctx, q, n, "DELETE FROM family_members WHERE root=? AND generation=?", f.root, f.gen); err != nil {
		return err
	}
	if err := pruneChange(ctx, q, 1, "DELETE FROM retention_families WHERE root=? AND generation=?", f.root, f.gen); err != nil {
		return err
	}
	return pruneChange(ctx, q, n, "DELETE FROM retention_scope WHERE generation=?", f.gen)
}

func (m *memberPlan) remove(ctx context.Context, q directSQL) error {
	// Pre-advance once per distinct cursor. The per-event backstop now
	// verifies these bounds without depending on SQLite DELETE order.
	if m.nodes > 0 {
		const tail = "(SELECT max(seq) FROM attempt_events WHERE workflow_id=?1 AND node_name=a.node_name)"
		if err := pruneChange(ctx, q, m.nodes, "UPDATE node_attempts AS a SET removed_through="+tail+" WHERE workflow_id=?1 AND removed_through<"+tail, m.id); err != nil {
			return err
		}
	}
	if m.run > 0 {
		const tail = "(SELECT max(seq) FROM attempt_events WHERE workflow_id=?1)"
		if err := pruneChange(ctx, q, m.run, "UPDATE attempt_runs SET removed_through="+tail+" WHERE workflow_id=?1 AND removed_through<"+tail, m.id); err != nil {
			return err
		}
	}
	for i, table := range purgeTables {
		if m.counts[i] == 0 {
			continue
		}
		if err := pruneChange(ctx, q, m.counts[i], "DELETE FROM "+table+" WHERE "+purgeKey(table)+"=?", m.id); err != nil {
			return err
		}
		if table == "workflows" {
			m.rev++
		}
	}
	var remaining bool
	if err := q.QueryRowContext(ctx, `SELECT EXISTS(SELECT 1 FROM leases WHERE workflow_id=?1)
 OR EXISTS(SELECT 1 FROM workflows WHERE id=?1) OR EXISTS(SELECT 1 FROM work_queue WHERE workflow_id=?1)
 OR EXISTS(SELECT 1 FROM ready_runs WHERE workflow_id=?1) OR EXISTS(SELECT 1 FROM attempt_events WHERE workflow_id=?1)
 OR EXISTS(SELECT 1 FROM waits WHERE workflow_id=?1) OR EXISTS(SELECT 1 FROM signals WHERE workflow_id=?1)
 OR EXISTS(SELECT 1 FROM nodes WHERE workflow_id=?1) OR EXISTS(SELECT 1 FROM data_kv WHERE workflow_id=?1)`, m.id).Scan(&remaining); err != nil {
		return err
	}
	if remaining {
		return ErrCorruptData
	}
	return nil
}

// Expiry is independent of family removal. Large receipt sets drain in
// chunks. Leave the cursor immediately before the partial winner.
func expireStep(ctx context.Context, q directSQL, step *pruneStep, left int, gen []byte, window, until int64, due bool) error {
	id := step.after.id
	dry := step.before.options.DryRun
	var safe bool
	if err := q.QueryRowContext(ctx, `SELECT EXISTS(SELECT 1 FROM retired_ids WHERE id=?1 AND generation=?2)
 AND NOT EXISTS(SELECT 1 FROM work_queue WHERE workflow_id=?1)
 AND NOT EXISTS(SELECT 1 FROM leases WHERE workflow_id=?1)
 AND NOT EXISTS(SELECT 1 FROM dispatch_receipts WHERE workflow_id=?1 AND disposition IN(0,8))`, id, gen).Scan(&safe); err != nil {
		return err
	}
	if !safe {
		return ErrCorruptData
	}
	step.rows++
	if !dry {
		if err := pruneChange(ctx, q, 1, `UPDATE retention_expiry SET promised_ns=?,retain_until=?,gc_open=?
 WHERE id=? AND generation=? AND seq=? AND gc_open=0`, window, until, due, id, gen, step.after.last); err != nil {
			return err
		}
	}
	if !due {
		return nil
	}
	step.rows++
	more := false
	for _, table := range []string{"dispatch_receipts", "admission_receipts"} {
		room := left - step.rows
		var n int
		if err := q.QueryRowContext(ctx, "SELECT count(*) FROM (SELECT 1 FROM "+table+" WHERE workflow_id=? LIMIT ?)", id, room+1).Scan(&n); err != nil {
			return err
		} //nolint:gosec // fixed tables
		more = n > room
		n = min(n, room)
		if !dry && n > 0 {
			if err := pruneChange(ctx, q, n, "DELETE FROM "+table+" WHERE rowid IN (SELECT rowid FROM "+table+" WHERE workflow_id=? LIMIT ?)", id, n); err != nil {
				return err
			}
		}
		step.expired += n
		step.rows += n
		if more {
			break
		}
	}
	stmt := "DELETE FROM retention_expiry WHERE id=? AND gc_open=1"
	if more {
		step.after = step.before
		stmt = "UPDATE retention_expiry SET gc_open=0 WHERE id=? AND gc_open=1"
	}
	if dry {
		return nil
	}
	return pruneChange(ctx, q, 1, stmt, id)
}
