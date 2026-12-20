package workflow

import (
	"context"
	"fmt"
	"strings"
)

const featureDirectAttempt = "direct_attempt.v1"

// The binding survives every subsequent epoch, including retirement.
const directAttemptMarker = `CREATE TRIGGER trg_direct_attempt_marker BEFORE UPDATE OF attempt_gen ON direct_drives
 WHEN OLD.attempt_gen IS NOT NULL OR NEW.attempt_gen IS NOT 1 OR OLD.epoch<>0 OR NEW.epoch<>1 OR NEW.mode<>1
 BEGIN SELECT RAISE(ABORT,'invalid prepared attempt generation'); END`

func directAttemptEnabled(ctx context.Context, q rowQuerier) (bool, error) {
	var on, col, guard bool
	err := q.QueryRowContext(ctx, `SELECT EXISTS(SELECT 1 FROM engine_features WHERE name=?),
 EXISTS(SELECT 1 FROM pragma_table_info('direct_drives') WHERE name='attempt_gen' AND type='INTEGER'),
 EXISTS(SELECT 1 FROM sqlite_schema WHERE sql=?)`, featureDirectAttempt, directAttemptMarker).Scan(&on, &col, &guard)
	if err != nil {
		return false, classifyTxErr("prepared attempt feature", err)
	}
	if on != col || on != guard {
		return false, errDirectCorrupt
	}
	return on, nil
}

// Only the first prepared durable pin upgrades the guards. Match the exact
// prior definitions, including the scoped variants on a retention store.
func (s *SQLiteStore) enableDirectAttempt(ctx context.Context, q directDB) error {
	on, err := directAttemptEnabled(ctx, q)
	if err != nil || on {
		return err
	}
	before, after := directGuards(), driveGuards(true)
	for i, ddl := range before {
		if ddl == after[i] {
			continue
		}
		if s.retention {
			ddl = scopedDirectGuard(ddl, false)
		}
		name := strings.Fields(ddl)[5]
		var ok bool
		if err = q.QueryRowContext(ctx, `SELECT EXISTS(SELECT 1 FROM sqlite_schema WHERE name=? AND sql=?)`, name, strings.Replace(ddl, " IF NOT EXISTS", "", 1)).Scan(&ok); err != nil {
			return classifyTxErr("read prepared guard", err)
		}
		if !ok {
			return fmt.Errorf("%w: unexpected %s", errDirectCorrupt, name)
		}
		if _, err = q.ExecContext(ctx, "DROP TRIGGER "+name); err != nil {
			return classifyTxErr("replace prepared guard", err)
		} //nolint:gosec // static trigger names
	}
	if _, err = q.ExecContext(ctx, `ALTER TABLE direct_drives ADD COLUMN attempt_gen INTEGER CHECK(attempt_gen IS NULL OR attempt_gen=1);`+directAttemptMarker); err != nil {
		return classifyTxErr("prepared attempt schema", err)
	}
	if err = enableEngineFeature(ctx, q, featureDirectAttempt); err != nil {
		return err
	}
	if err = installDirectGuards(ctx, q, s.retention); err != nil {
		return err
	}
	on, err = directAttemptEnabled(ctx, q)
	if err == nil && !on {
		return errDirectCorrupt
	}
	return err
}

// These permissions narrow the prepared side of a write. The R4 guards
// independently enforce the gap, exact state changes and event discipline.
func directAttemptPermission(table, event string) string {
	const writer = `d.mode=1 AND d.active_epoch=d.epoch AND d.w_open=1 AND d.w_op IN (1,2)`
	var cond string
	switch table + "." + event {
	case "attempt_runs.INSERT":
		cond = writer + ` AND d.w_op=1 AND d.epoch=1 AND d.w_rev=1 AND NEW.generation=d.attempt_gen AND NEW.queued=0 AND CAST(NEW.digest AS BLOB)=d.def_digest`
	case "attempt_runs.UPDATE":
		cond = writer + ` AND d.attempt_gen=OLD.generation AND OLD.queued=0 AND NEW.committed_rev=OLD.committed_rev+1 AND NEW.removed_through=OLD.removed_through`
	case "attempt_events.DELETE":
		// Distinct spelling from v1 ("0") forces guard migration. Only
		// the retention_scope variant may authorize detail deletion.
		return "0=1"
	case "node_attempts.INSERT", "node_attempts.UPDATE", "attempt_events.INSERT", "attempt_resolutions.UPDATE":
		cond = writer + ` AND EXISTS(SELECT 1 FROM attempt_runs ar WHERE ar.workflow_id=d.workflow_id AND ar.generation=d.attempt_gen AND ar.active=1 AND ar.queued=0)`
	case "attempt_resolutions.INSERT":
		cond = `d.mode=1 AND d.state<>7 AND d.w_open=0 AND d.stop_trigger IS NULL AND d.cancel_at IS NULL
 AND d.attempt_gen=NEW.generation AND EXISTS(SELECT 1 FROM node_attempts n WHERE n.workflow_id=d.workflow_id
 AND n.node_name=NEW.node_name AND n.state=7 AND n.used=n.max_attempts AND n.used=NEW.attempt AND n.reserved=0)`
	default:
		return "0"
	}
	return "EXISTS(SELECT 1 FROM direct_drives d WHERE d.workflow_id=NEW.workflow_id AND " + cond + ")"
}

// checkRetryLink verifies the optional marker in both directions. The first
// durable pin installs the column. Never prepare SQL using it on a v1 store.
func checkRetryLink(ctx context.Context, q rowQuerier, id string, terminal bool) error {
	var enabled, bound bool
	err := q.QueryRowContext(ctx, `SELECT EXISTS(SELECT 1 FROM engine_features WHERE name=?1),
 EXISTS(SELECT 1 FROM attempt_runs WHERE workflow_id=?2)`, featureDirectAttempt, id).Scan(&enabled, &bound)
	if err != nil {
		return classifyTxErr("prepared attempt link", err)
	}
	if !enabled {
		if bound {
			return errDirectCorrupt
		}
		return nil
	}
	var ok bool
	err = q.QueryRowContext(ctx, `SELECT CASE WHEN ?2 THEN ?3 AND d.attempt_gen IS 1 AND EXISTS(
 SELECT 1 FROM attempt_runs a WHERE a.workflow_id=d.workflow_id AND a.generation=d.attempt_gen AND a.active=0 AND a.queued=0 AND CAST(a.digest AS BLOB)=d.def_digest)
 ELSE d.attempt_gen IS NULL END FROM direct_drives d WHERE d.workflow_id=?1`, id, bound, terminal).Scan(&ok)
	if err != nil {
		return classifyTxErr("prepared generation", err)
	}
	if !ok {
		return errDirectCorrupt
	}
	return nil
}
