package workflow

import (
	"context"
	"fmt"
	"strings"
)

// The legacy guards stay effective except for the exact rows authorized
// by the family writer. Bind the authorization before invalidating proof.
// The writer must consume all authorizations before commit.
func purgeDDL() []string {
	return []string{
		`CREATE TABLE retention_clock(
 singleton INTEGER PRIMARY KEY CHECK(singleton=1), instance BLOB NOT NULL CHECK(length(instance)=16),
 cursor_key BLOB NOT NULL CHECK(length(cursor_key)=32),
 epoch INTEGER NOT NULL DEFAULT 0, suspended INTEGER NOT NULL DEFAULT 1,
 confirmed INTEGER NOT NULL DEFAULT 0, high INTEGER NOT NULL DEFAULT 0,
 process BLOB, base INTEGER NOT NULL DEFAULT 0
 ) STRICT`,
		`CREATE TABLE retention_scope(
 id TEXT PRIMARY KEY, generation BLOB NOT NULL, seq INTEGER NOT NULL, proof INTEGER NOT NULL,
 journal_rev INTEGER NOT NULL
 ) STRICT, WITHOUT ROWID`,
		`CREATE TRIGGER trg_gc_scope BEFORE INSERT ON retention_scope
 WHEN NOT EXISTS(SELECT 1 FROM member_terminals m JOIN family_terminals f USING(root,generation)
 WHERE m.id=NEW.id AND m.generation=NEW.generation AND m.journal_rev=NEW.journal_rev
 AND m.proof=NEW.proof AND f.seq=NEW.seq)
 BEGIN SELECT RAISE(ABORT,'invalid purge scope'); END`,
		`CREATE TABLE retention_expiry(
 seq INTEGER PRIMARY KEY AUTOINCREMENT, id TEXT NOT NULL UNIQUE, generation BLOB NOT NULL,
 terminal_at INTEGER NOT NULL, promised_ns INTEGER NOT NULL, retain_until INTEGER NOT NULL,
 gc_open INTEGER NOT NULL DEFAULT 0 CHECK(gc_open IN (0,1))
 ) STRICT`,
		`CREATE INDEX retention_gc_open ON retention_expiry(gc_open) WHERE gc_open=1`,
		`CREATE INDEX retention_wq_parent ON work_queue(parent_id,workflow_id)`,
		`CREATE INDEX retention_claim_last ON dispatch_receipts(workflow_id,claim_seq)`,
		`CREATE INDEX retention_claim_disposition ON dispatch_receipts(workflow_id,disposition)`,
		`CREATE INDEX retention_bad_claim ON dispatch_receipts(workflow_id) WHERE disposition NOT BETWEEN 2 AND 7
 OR token<=0 OR owner_id='' OR executed NOT IN(0,1)`,
		`CREATE INDEX retention_event_tail ON attempt_events(workflow_id,node_name,seq DESC)`,
		`CREATE INDEX retention_manifest_parent ON family_manifest(parent,root)`,
		`CREATE INDEX retention_edge_generation ON family_delivery(generation)`,
		`CREATE TRIGGER trg_ready_runs_keep BEFORE DELETE ON ready_runs
 WHEN NOT EXISTS(SELECT 1 FROM retention_scope WHERE id=OLD.workflow_id)
 BEGIN SELECT RAISE(ABORT, '` + sqlReadyRunManagedMsg + `'); END`,
		`CREATE TRIGGER trg_leases_delete_expires AFTER DELETE ON leases
 WHEN NOT (` + legacyScheduleCollisionSQL + `) AND NOT EXISTS(SELECT 1 FROM retention_scope WHERE id=OLD.workflow_id)
 BEGIN INSERT INTO leases(workflow_id,owner_id,expiry,fencing_token,lease_rev)
 VALUES(OLD.workflow_id,'',0,OLD.fencing_token,OLD.lease_rev+1); END`,
	}
}

// Derive the scoped variants from the same definitions used by the lazy
// installer. The only permitted anchor change is the delete-trigger UPSERT.
func scopedDirectGuard(ddl string, upgraded bool) string {
	var key string
	switch strings.Fields(ddl)[5] {
	case "trg_direct_attempt_events_workflow_id_DELETE", "trg_direct_node_attempts_workflow_id_UPDATE", "trg_direct_attempt_runs_workflow_id_UPDATE":
		if !upgraded {
			return ddl
		}
		key = "OLD.workflow_id AND EXISTS(SELECT 1 FROM attempt_runs ar WHERE ar.workflow_id=OLD.workflow_id AND ar.active=0 AND ar.queued=0)"
		if !strings.Contains(ddl, "_DELETE") {
			key += " AND OLD.workflow_id=NEW.workflow_id AND NEW.removed_through>OLD.removed_through"
		}
		return strings.Replace(ddl, "THEN NOT COALESCE((", "THEN NOT EXISTS(SELECT 1 FROM retention_scope WHERE id="+key+") AND NOT COALESCE((", 1)
	case "trg_direct_workflows_id_DELETE":
		key = "OLD.id"
	case "trg_direct_nodes_workflow_id_DELETE", "trg_direct_waits_workflow_id_DELETE", "trg_direct_signals_workflow_id_DELETE", "trg_direct_data_kv_workflow_id_DELETE", "trg_direct_leases_workflow_id_DELETE":
		key = "OLD.workflow_id"
	case "trg_direct_journal_revs_workflow_id_INSERT":
		key = "NEW.workflow_id AND NEW.rev=1 AND journal_rev>0"
	case "trg_direct_journal_revs_workflow_id_UPDATE":
		key = "OLD.workflow_id AND NEW.workflow_id=OLD.workflow_id AND OLD.rev=journal_rev AND NEW.rev=OLD.rev+1"
	default:
		return ddl
	}
	return strings.Replace(ddl, "WHEN CASE WHEN", "WHEN NOT EXISTS(SELECT 1 FROM retention_scope WHERE id="+key+") AND CASE WHEN", 1)
}

func migratePurgeGuards(ctx context.Context, q directSQL) error {
	drop := func(name, want string) error {
		var got string
		if e := q.QueryRowContext(ctx, "SELECT sql FROM sqlite_schema WHERE name=?", name).Scan(&got); e != nil {
			return e
		}
		if got != strings.Replace(want, " IF NOT EXISTS", "", 1) {
			return fmt.Errorf("%w: unexpected guard %s", ErrCorruptData, name)
		}
		_, err := q.ExecContext(ctx, "DROP TRIGGER "+name) //nolint:gosec // names from engine definitions
		return err
	}
	for name, schema := range map[string]string{"trg_ready_runs_keep": readyRunSchema, "trg_leases_delete_expires": leaseFenceSchema} {
		_, tail, ok := strings.Cut(schema, "CREATE TRIGGER IF NOT EXISTS "+name)
		if !ok {
			return ErrCorruptData
		}
		body, _, ok := strings.Cut(tail, "END;")
		if !ok {
			return ErrCorruptData
		}
		if err := drop(name, "CREATE TRIGGER "+name+body+"END"); err != nil {
			return err
		}
	}
	var prepared bool
	if err := q.QueryRowContext(ctx, "SELECT EXISTS(SELECT 1 FROM engine_features WHERE name=?)", featureDirectDrive).Scan(&prepared); err != nil {
		return err
	}
	if prepared {
		upgraded, err := directAttemptEnabled(ctx, q)
		if err != nil {
			return err
		}
		for _, ddl := range driveGuards(upgraded) {
			if scopedDirectGuard(ddl, upgraded) != ddl {
				if err := drop(strings.Fields(ddl)[5], ddl); err != nil {
					return err
				}
			}
		}
	}
	return nil
}
