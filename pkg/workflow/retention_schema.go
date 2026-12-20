package workflow

import (
	"context"
	"fmt"
)

// Each pair is an independent piece of prior-use evidence. The second
// work_queue entry also preserves an absent parent named by a legacy child.
var retentionSources = []struct{ table, key string }{
	{"workflows", "id"}, {"journal_revs", "workflow_id"}, {"nodes", "workflow_id"},
	{"waits", "workflow_id"}, {"data_kv", "workflow_id"}, {"signals", "workflow_id"},
	{"leases", "workflow_id"}, {"work_queue", "workflow_id"}, {"work_queue", "parent_id"},
	{"ready_runs", "workflow_id"}, {"dispatch_receipts", "workflow_id"}, {"admission_receipts", "workflow_id"},
	{"schedule_decisions", "workflow_id"}, {"attempt_runs", "workflow_id"}, {"node_attempts", "workflow_id"},
	{"attempt_events", "workflow_id"}, {"attempt_resolutions", "workflow_id"}, {"drive_namespace", "workflow_id"},
	{"direct_drives", "workflow_id"}, {"direct_pin_receipts", "workflow_id"}, {"direct_lease_steps", "workflow_id"},
}

func bootstrapRetention(ctx context.Context, q directDB) error {
	for _, s := range retentionSources {
		stmt := fmt.Sprintf("INSERT OR IGNORE INTO retention_legacy SELECT %s FROM %s WHERE %s IS NOT NULL", s.key, s.table, s.key)
		if _, err := q.ExecContext(ctx, stmt); err != nil {
			return classifyTxErr("retention prior use", err)
		}
	}
	return nil
}

// All SQL identifiers come from the engine schema. Install only under
// exclusive cutover. No IF NOT EXISTS: a partial installation is a fault.
func retentionDDL() []string {
	ddl := []string{
		`CREATE TABLE retention_policy(
 singleton INTEGER PRIMARY KEY CHECK(singleton=1), cutover_token INTEGER NOT NULL CHECK(cutover_token>=0),
 token_floor INTEGER NOT NULL CHECK(token_floor>=cutover_token),
 min_ns INTEGER NOT NULL CHECK(min_ns>=86400000000000),
 receipt_ns INTEGER NOT NULL CHECK(receipt_ns>=min_ns),
 step_ns INTEGER NOT NULL CHECK(step_ns>0), rev INTEGER NOT NULL DEFAULT 1 CHECK(rev>0)
) STRICT`,
		`CREATE TRIGGER trg_retention_policy_sticky BEFORE DELETE ON retention_policy
 BEGIN SELECT RAISE(ABORT,'retention is permanent'); END`,
		`CREATE TRIGGER trg_retention_policy_once BEFORE INSERT ON retention_policy WHEN EXISTS(SELECT 1 FROM retention_policy)
 BEGIN SELECT RAISE(ABORT,'retention already enabled'); END`,
		`CREATE TRIGGER trg_retention_feature_sticky BEFORE DELETE ON engine_features WHEN OLD.name='retention.v1'
 BEGIN SELECT RAISE(ABORT,'retention is permanent'); END`,
		`CREATE TRIGGER trg_retention_feature_keep BEFORE UPDATE ON engine_features WHEN OLD.name='retention.v1'
 BEGIN SELECT RAISE(ABORT,'retention is permanent'); END`,
		`CREATE TRIGGER trg_retention_policy BEFORE UPDATE ON retention_policy
 WHEN NEW.min_ns<OLD.min_ns OR NEW.receipt_ns<OLD.receipt_ns OR NEW.step_ns<>OLD.step_ns
 OR NEW.token_floor<OLD.token_floor OR NEW.cutover_token<>OLD.cutover_token
 OR (NEW.rev<>OLD.rev+1 AND NOT (NEW.rev=OLD.rev AND NEW.token_floor>=OLD.token_floor
 AND NEW.min_ns=OLD.min_ns AND NEW.receipt_ns=OLD.receipt_ns))
 BEGIN SELECT RAISE(ABORT,'invalid retention policy change'); END`,
		`CREATE TABLE retention_legacy(id TEXT PRIMARY KEY) STRICT, WITHOUT ROWID`,
		`CREATE TABLE retention_families(
 root TEXT PRIMARY KEY, generation BLOB NOT NULL UNIQUE CHECK(length(generation)=16),
 member_count INTEGER NOT NULL DEFAULT 0, family_rev INTEGER NOT NULL DEFAULT 0,
 blocked INTEGER NOT NULL DEFAULT 0 CHECK(blocked IN(0,1)),
 promised_ns INTEGER NOT NULL DEFAULT 0, retain_until INTEGER
) STRICT, WITHOUT ROWID`,
		`CREATE TABLE family_members(
 id TEXT PRIMARY KEY, root TEXT NOT NULL, generation BLOB NOT NULL,
 parent TEXT NOT NULL, kind TEXT NOT NULL, edge TEXT NOT NULL, branch INTEGER NOT NULL,
 epoch INTEGER NOT NULL DEFAULT 0 CHECK(epoch>=0), active INTEGER NOT NULL DEFAULT 0 CHECK(active IN(0,1)),
 pin_handle TEXT, pin_owner TEXT, pin_token INTEGER, pin_source TEXT, pin_grant INTEGER,
 CHECK((active=0 AND pin_handle IS NULL AND pin_owner IS NULL AND pin_token IS NULL AND pin_source IS NULL AND pin_grant IS NULL)
 OR (active=1 AND pin_handle IS NOT NULL AND pin_owner IS NOT NULL AND pin_token>=0 AND pin_token IS NOT NULL AND pin_source IS NOT NULL AND pin_grant IS NOT NULL AND pin_grant>=0)),
 CHECK((id=root AND parent=id AND kind IN('raw','prepared','queue') AND edge='' AND branch=-1)
 OR (id<>root AND parent<>id AND kind IN('inline','fan','manual','queued') AND edge<>''))
) STRICT, WITHOUT ROWID`,
		`CREATE INDEX family_pin_source ON family_members(pin_source) WHERE active=1`,
		`CREATE INDEX family_reverse ON family_members(parent,kind,edge,branch)`,
		`CREATE INDEX family_by_root ON family_members(root,generation,id)`,
		// Independent immutable manifest also gives each edge its enrollment revision.
		`CREATE TABLE family_manifest(
 root TEXT NOT NULL,generation BLOB NOT NULL,ordinal INTEGER NOT NULL,id TEXT UNIQUE NOT NULL,
 parent TEXT NOT NULL,kind TEXT NOT NULL,edge TEXT NOT NULL,branch INTEGER NOT NULL,
 PRIMARY KEY(root,ordinal)
) STRICT, WITHOUT ROWID`,
		`CREATE TRIGGER trg_retention_join BEFORE INSERT ON family_members
 WHEN EXISTS(SELECT 1 FROM retired_ids WHERE id=NEW.id OR id=NEW.parent) OR EXISTS(SELECT 1 FROM retention_legacy WHERE id=NEW.id)
 OR EXISTS(SELECT 1 FROM family_members WHERE id=NEW.id)
 OR NOT EXISTS(SELECT 1 FROM retention_families f WHERE f.root=NEW.root AND f.generation=NEW.generation
 AND ((NEW.root=NEW.id AND f.member_count=0) OR (NEW.root<>NEW.id AND EXISTS(
 SELECT 1 FROM family_members p WHERE p.id=NEW.parent AND p.root=f.root AND p.generation=f.generation))))
 BEGIN SELECT RAISE(ABORT,'unproven retention edge'); END`,
		`CREATE TRIGGER trg_retention_edge BEFORE UPDATE OF id,parent,root,generation,kind,edge,branch ON family_members
 BEGIN SELECT RAISE(ABORT,'immutable retention edge'); END`,
		`CREATE TRIGGER trg_retention_member AFTER INSERT ON family_members
 BEGIN
 UPDATE retention_families SET member_count=member_count+1,family_rev=family_rev+1 WHERE root=NEW.root;
 INSERT INTO family_manifest SELECT NEW.root,NEW.generation,family_rev,NEW.id,NEW.parent,NEW.kind,NEW.edge,NEW.branch
 FROM retention_families WHERE root=NEW.root;
 END`,
		`CREATE TRIGGER trg_retention_queue_edge BEFORE UPDATE OF workflow_id,parent_id,parent_signal ON work_queue
 WHEN OLD.workflow_id IS NOT NEW.workflow_id OR OLD.parent_id IS NOT NEW.parent_id OR OLD.parent_signal IS NOT NEW.parent_signal
 BEGIN SELECT RAISE(ABORT,'immutable queue ancestry'); END`,
		// ON CONFLICT DO NOTHING does not run AFTER INSERT. Validate a repeated
		// submission before the conflict handler can hide a different edge.
		`CREATE TRIGGER trg_retention_duplicate BEFORE INSERT ON work_queue
 WHEN EXISTS(SELECT 1 FROM work_queue w WHERE w.workflow_id=NEW.workflow_id AND
 (w.parent_id IS NOT NEW.parent_id OR w.parent_signal IS NOT NEW.parent_signal))
 OR EXISTS(SELECT 1 FROM family_members m WHERE m.id=NEW.workflow_id AND NOT coalesce((
 (NEW.parent_id IS NULL AND m.kind='queue' AND m.root=m.id) OR
 m.kind='raw' OR (m.kind='queued' AND m.parent=NEW.parent_id AND m.edge=NEW.parent_signal AND EXISTS(
 SELECT 1 FROM family_members p WHERE p.id=NEW.parent_id AND p.root=m.root AND p.generation=m.generation))),0))
 BEGIN SELECT RAISE(ABORT,'conflicting queue ancestry'); END`,
		// Capture all five submission forms in the insert itself, including
		// autocommit Enqueue and the scheduler's larger transaction.
		`CREATE TRIGGER trg_retention_enqueue AFTER INSERT ON work_queue
 BEGIN
 -- Claim may have enrolled a raw root before its later enqueue.
 -- Keep the immutable manifest, exclude both incompatible families.
 UPDATE retention_families SET blocked=1 WHERE root=NEW.workflow_id
 AND EXISTS(SELECT 1 FROM family_members WHERE id=NEW.workflow_id AND kind='raw');
 INSERT INTO retention_families(root,generation)
 SELECT NEW.workflow_id,randomblob(16) FROM retention_policy
 WHERE NEW.parent_id IS NULL AND NEW.parent_signal IS NULL AND NEW.state='pending'
 AND NOT EXISTS(SELECT 1 FROM family_members WHERE id=NEW.workflow_id)
 AND NEW.workflow_id NOT GLOB 'sub:*' AND NEW.workflow_id NOT GLOB 'fan:*'
 AND NOT EXISTS(SELECT 1 FROM retention_legacy WHERE id=NEW.workflow_id);
 INSERT INTO family_members(id,root,generation,parent,kind,edge,branch)
 SELECT root,root,generation,root,'queue','',-1 FROM retention_families
 WHERE root=NEW.workflow_id AND member_count=0 AND NEW.parent_id IS NULL;
 INSERT INTO family_members(id,root,generation,parent,kind,edge,branch)
 SELECT NEW.workflow_id,p.root,p.generation,p.id,'queued',NEW.parent_signal,-1 FROM family_members p
 WHERE p.id=NEW.parent_id AND NEW.parent_signal<>'' AND NEW.state='pending'
 AND NOT EXISTS(SELECT 1 FROM family_members WHERE id=NEW.workflow_id)
 AND NOT EXISTS(SELECT 1 FROM retention_legacy WHERE id=NEW.workflow_id);
 UPDATE retention_families SET blocked=1 WHERE root=(SELECT root FROM family_members WHERE id=NEW.parent_id)
 AND NOT EXISTS(SELECT 1 FROM family_members WHERE id=NEW.workflow_id AND parent=NEW.parent_id AND kind='queued');
 INSERT INTO retention_legacy SELECT NEW.workflow_id WHERE NOT EXISTS(SELECT 1 FROM family_members WHERE id=NEW.workflow_id) ON CONFLICT DO NOTHING;
 INSERT INTO retention_legacy SELECT NEW.parent_id WHERE NEW.parent_id IS NOT NULL
 AND NOT EXISTS(SELECT 1 FROM family_members WHERE id=NEW.parent_id) ON CONFLICT DO NOTHING;
 END`,
	}
	for _, s := range retentionSources {
		if s.table == "work_queue" {
			continue
		}
		ddl = append(ddl, fmt.Sprintf(`CREATE TRIGGER trg_retention_key_%[1]s BEFORE UPDATE OF %[2]s ON %[1]s
 WHEN NEW.%[2]s IS NOT OLD.%[2]s BEGIN SELECT RAISE(ABORT,'immutable workflow id'); END`, s.table, s.key))
		ddl = append(ddl, fmt.Sprintf(`CREATE TRIGGER trg_retention_seen_%[1]s AFTER INSERT ON %[1]s
 WHEN NEW.%[2]s IS NOT NULL AND NOT EXISTS(SELECT 1 FROM family_members WHERE id=NEW.%[2]s)
 BEGIN INSERT INTO retention_legacy VALUES(NEW.%[2]s) ON CONFLICT DO NOTHING; END`, s.table, s.key))
	}
	// A fresh claim fences an abandoned raw drive in the granting writer.
	for _, op := range []string{"INSERT", "UPDATE OF fencing_token"} {
		ddl = append(ddl, fmt.Sprintf(`CREATE TRIGGER trg_retention_takeover_%s AFTER %s ON leases
 WHEN EXISTS(SELECT 1 FROM family_members WHERE active=1 AND ((id=NEW.workflow_id AND pin_token<NEW.fencing_token) OR (pin_source=NEW.workflow_id AND pin_grant<NEW.fencing_token)))
 BEGIN UPDATE family_members SET active=0,pin_handle=NULL,pin_owner=NULL,pin_token=NULL,pin_source=NULL,pin_grant=NULL
 WHERE active=1 AND ((id=NEW.workflow_id AND pin_token<NEW.fencing_token) OR (pin_source=NEW.workflow_id AND pin_grant<NEW.fencing_token)); END`, op[:6], op))
	}
	ddl = append(ddl, terminalDDL()...)
	ddl = append(ddl, purgeDDL()...)
	return append(ddl, retirementDDL()...)
}
