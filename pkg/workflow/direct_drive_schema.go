package workflow

import (
	"context"
	"database/sql"
	"fmt"
	"strings"
)

// R5b-1. Install the guards after all referenced tables exist. The prefix is
// an optimization. Only kind 2 is exclusive, so old matching raw jobs still run.
const (
	directPrefix       = "wf-drive-"
	featureDirectDrive = "direct_drive.v1"
	sqlDirectBound     = "flow-orchestrator: prepared drive requires direct authority"
)

// State values are shared with direct_drive.go. A cancellation may be pending
// without an owner (before launch, after a park, or on interrupted recovery).
const directSchema = `
CREATE TABLE IF NOT EXISTS drive_namespace(
 workflow_id TEXT PRIMARY KEY CHECK(workflow_id GLOB 'wf-drive-*'),
 kind INTEGER NOT NULL CHECK(kind IN (1,2))
) STRICT, WITHOUT ROWID;
CREATE TABLE IF NOT EXISTS store_identity(
 singleton INTEGER PRIMARY KEY CHECK(singleton=1),
 store_id BLOB NOT NULL CHECK(length(store_id)=16 AND store_id<>zeroblob(16))
) STRICT, WITHOUT ROWID;
CREATE TABLE IF NOT EXISTS direct_drives(
 workflow_id TEXT PRIMARY KEY CHECK(workflow_id GLOB 'wf-drive-?*' AND instr(workflow_id,char(0))=0),
 store_id BLOB NOT NULL CHECK(length(store_id)=16),
 generation INTEGER NOT NULL UNIQUE CHECK(generation>0),
 prepared_at INTEGER NOT NULL,
 mode INTEGER NOT NULL DEFAULT 0 CHECK(mode IN (0,1,2)),
 state INTEGER NOT NULL DEFAULT 1 CHECK(state BETWEEN 1 AND 7),
 epoch INTEGER NOT NULL DEFAULT 0 CHECK(epoch>=0),
 active_epoch INTEGER, active_owner TEXT, active_token INTEGER,
 def_digest BLOB,
 cancel_at INTEGER, cancel_reason INTEGER CHECK(cancel_reason BETWEEN 0 AND 65535),
 stop_trigger INTEGER CHECK(stop_trigger IN (1,2,3)),
 outcome INTEGER CHECK(outcome BETWEEN 1 AND 4), terminal_at INTEGER,
 drained_epoch INTEGER,
 predecessor_unknown INTEGER NOT NULL DEFAULT 0 CHECK(predecessor_unknown IN (0,1)),
 last_renewal INTEGER, renewal_epoch INTEGER, renewal_token INTEGER,
 w_rev INTEGER NOT NULL DEFAULT 0 CHECK(w_rev>=0),
 w_open INTEGER NOT NULL DEFAULT 0 CHECK(w_open IN (0,1)),
 w_op INTEGER, w_journal_rev INTEGER,
 CHECK((cancel_at IS NULL)=(cancel_reason IS NULL)),
 CHECK(cancel_at IS NULL OR (stop_trigger IS NOT NULL AND state IN (5,6,7))),
 CHECK(stop_trigger IS NOT 3 OR cancel_at IS NOT NULL),
 CHECK(state<>5 OR cancel_at IS NOT NULL),
 CHECK(state<>6 OR stop_trigger IS NOT NULL),
 CHECK(stop_trigger IS NULL OR state IN (5,6,7)),
 CHECK(stop_trigger IS NOT 3 OR outcome IS NOT 1),
 CHECK((state=7)=(terminal_at IS NOT NULL) AND (state=7)=(outcome IS NOT NULL)),
 CHECK(drained_epoch IS NULL OR (state=7 AND cancel_at IS NOT NULL AND drained_epoch=epoch)),
 CHECK((mode=0)=(epoch=0) AND (epoch=0)=(def_digest IS NULL)),
 CHECK(epoch>0 OR (state IN (1,5) AND active_epoch IS NULL AND predecessor_unknown=0)),
 CHECK(state<>1 OR (epoch=0 AND stop_trigger IS NULL)),
 CHECK(def_digest IS NULL OR length(def_digest)>0),
 CHECK(active_epoch IS NULL OR (epoch>0 AND active_epoch=epoch AND state IN (2,5,6))),
 CHECK(state<>2 OR active_epoch IS NOT NULL),
 CHECK((active_epoch IS NOT NULL AND mode=2)=(active_token IS NOT NULL)),
 CHECK((active_token IS NULL)=(active_owner IS NULL)),
 CHECK(active_token IS NULL OR (active_token>0 AND length(active_owner)>0)),
 CHECK((last_renewal IS NULL)=(renewal_epoch IS NULL) AND (last_renewal IS NULL)=(renewal_token IS NULL)),
 CHECK(last_renewal IS NULL OR (renewal_epoch IS active_epoch AND renewal_token IS active_token)),
 CHECK((w_open=0 AND w_op IS NULL AND w_journal_rev IS NULL) OR
       (w_open=1 AND w_op IS NOT NULL AND w_op IN (1,2,3) AND w_journal_rev IS NOT NULL
        AND w_journal_rev>=0 AND active_epoch IS NOT NULL))
) STRICT, WITHOUT ROWID;
CREATE INDEX IF NOT EXISTS idx_direct_open ON direct_drives(workflow_id) WHERE w_open=1;
CREATE INDEX IF NOT EXISTS idx_direct_pending ON direct_drives(workflow_id) WHERE state<>7;

CREATE TRIGGER IF NOT EXISTS trg_direct_ns_insert BEFORE INSERT ON drive_namespace
 WHEN EXISTS(SELECT 1 FROM drive_namespace WHERE workflow_id=NEW.workflow_id)
 BEGIN SELECT RAISE(ABORT,'drive namespace is sticky'); END;
CREATE TRIGGER IF NOT EXISTS trg_direct_ns_update BEFORE UPDATE ON drive_namespace
 BEGIN SELECT RAISE(ABORT,'drive namespace is sticky'); END;
CREATE TRIGGER IF NOT EXISTS trg_direct_ns_delete BEFORE DELETE ON drive_namespace
 BEGIN SELECT RAISE(ABORT,'drive namespace is sticky'); END;
CREATE TRIGGER IF NOT EXISTS trg_direct_store_insert BEFORE INSERT ON store_identity
 WHEN EXISTS(SELECT 1 FROM store_identity)
 BEGIN SELECT RAISE(ABORT,'drive identity is immutable'); END;
CREATE TRIGGER IF NOT EXISTS trg_direct_store_update BEFORE UPDATE ON store_identity
 BEGIN SELECT RAISE(ABORT,'drive identity is immutable'); END;
CREATE TRIGGER IF NOT EXISTS trg_direct_store_delete BEFORE DELETE ON store_identity
 BEGIN SELECT RAISE(ABORT,'drive identity is immutable'); END;

CREATE TRIGGER IF NOT EXISTS trg_direct_insert BEFORE INSERT ON direct_drives
 WHEN EXISTS(SELECT 1 FROM direct_drives WHERE workflow_id=NEW.workflow_id OR generation=NEW.generation)
   OR NEW.store_id IS NOT (SELECT store_id FROM store_identity WHERE singleton=1)
   OR (SELECT kind FROM drive_namespace WHERE workflow_id=NEW.workflow_id) IS NOT 2
   OR NOT EXISTS(SELECT 1 FROM engine_features WHERE name='direct_drive.v1')
   OR NEW.epoch<>0 OR NEW.state<>1 OR NEW.w_rev<>0
 BEGIN SELECT RAISE(ABORT,'invalid prepared drive'); END;
CREATE TRIGGER IF NOT EXISTS trg_direct_delete BEFORE DELETE ON direct_drives
 BEGIN SELECT RAISE(ABORT,'direct generation is permanent'); END;

CREATE TRIGGER IF NOT EXISTS trg_direct_update BEFORE UPDATE ON direct_drives
 WHEN OLD.workflow_id IS NOT NEW.workflow_id OR OLD.store_id IS NOT NEW.store_id
   OR OLD.generation IS NOT NEW.generation OR OLD.prepared_at IS NOT NEW.prepared_at
   OR (OLD.w_open=1 AND NEW.w_open=1) OR OLD.state=7 OR (OLD.mode<>0 AND OLD.mode IS NOT NEW.mode)
   OR (OLD.def_digest IS NOT NULL AND OLD.def_digest IS NOT NEW.def_digest)
   OR (OLD.cancel_at IS NOT NULL AND
       (OLD.cancel_at IS NOT NEW.cancel_at OR OLD.cancel_reason IS NOT NEW.cancel_reason))
   OR (OLD.stop_trigger IS NOT NULL AND OLD.stop_trigger IS NOT NEW.stop_trigger)
   OR OLD.predecessor_unknown>NEW.predecessor_unknown
   OR (OLD.state=6 AND NEW.state NOT IN (6,7))
   OR (NEW.epoch=OLD.epoch AND (
       (NEW.active_epoch IS NOT NULL AND (NEW.active_epoch IS NOT OLD.active_epoch
        OR NEW.active_token IS NOT OLD.active_token OR NEW.active_owner IS NOT OLD.active_owner))
       OR (OLD.active_epoch IS NULL AND NEW.state<>OLD.state AND NEW.state<>5)))
   OR (NEW.epoch<>OLD.epoch AND (NEW.epoch<>OLD.epoch+1 OR NEW.active_epoch IS NOT NEW.epoch
       OR (OLD.active_token IS NOT NULL AND NEW.active_token<=OLD.active_token)
       OR (OLD.active_epoch IS NOT NULL AND NEW.predecessor_unknown<>1)))
 BEGIN SELECT RAISE(ABORT,'invalid direct transition'); END;

-- An open or close may change only the writer columns. At rest an intent,
-- heartbeat or pin update cannot create a journal authorization.
CREATE TRIGGER IF NOT EXISTS trg_direct_writer BEFORE UPDATE OF w_open,w_rev,w_op,w_journal_rev ON direct_drives
 WHEN (
    NEW.w_open=OLD.w_open OR NEW.w_rev<>OLD.w_rev+NEW.w_open
    OR NEW.mode<>OLD.mode OR NEW.epoch<>OLD.epoch OR NEW.active_epoch IS NOT OLD.active_epoch
    OR NEW.state<>OLD.state OR NEW.cancel_at IS NOT OLD.cancel_at
    OR NEW.stop_trigger IS NOT OLD.stop_trigger OR NEW.predecessor_unknown<>OLD.predecessor_unknown
    OR NEW.last_renewal IS NOT OLD.last_renewal
    OR (NEW.w_open=1 AND NEW.w_journal_rev IS NOT
        COALESCE((SELECT rev FROM journal_revs WHERE workflow_id=OLD.workflow_id),0))
    OR (OLD.w_open=1 AND OLD.w_journal_rev+(OLD.w_op IN (1,2)) IS NOT
        COALESCE((SELECT rev FROM journal_revs WHERE workflow_id=OLD.workflow_id),0)))
 BEGIN SELECT RAISE(ABORT,'invalid direct writer step'); END;
`

// The transient lease step is narrower than a journal gap. A prepared pin
// alone would also authorize an old public Renew using the same token.
// Its expected target is consumed by exactly one lease transition.
const directLeaseSchema = `
-- Retain only the last grant nonce. It disambiguates a lost COMMIT
-- response from another claimant publishing the same predicted counters.
CREATE TABLE IF NOT EXISTS direct_pin_receipts(
 workflow_id TEXT PRIMARY KEY, epoch INTEGER NOT NULL CHECK(epoch>0),
 nonce BLOB NOT NULL CHECK(length(nonce)=16)
) STRICT, WITHOUT ROWID;
CREATE TABLE IF NOT EXISTS direct_lease_steps(
 workflow_id TEXT PRIMARY KEY, epoch INTEGER NOT NULL,
 owner TEXT NOT NULL, token INTEGER NOT NULL CHECK(token>0),
 expiry INTEGER NOT NULL, rev INTEGER NOT NULL CHECK(rev>0)
) STRICT, WITHOUT ROWID;
CREATE TRIGGER IF NOT EXISTS trg_direct_step BEFORE INSERT ON direct_lease_steps
 WHEN EXISTS(SELECT 1 FROM direct_lease_steps WHERE workflow_id=NEW.workflow_id)
 OR NOT EXISTS(SELECT 1 FROM direct_drives d WHERE d.workflow_id=NEW.workflow_id AND d.active_epoch=NEW.epoch
   AND d.active_token=NEW.token AND d.w_open=0 AND
   (d.active_owner=NEW.owner OR (NEW.owner='' AND NEW.expiry=0)))
 BEGIN SELECT RAISE(ABORT,'invalid direct lease step'); END;
CREATE TRIGGER IF NOT EXISTS trg_direct_step_keep BEFORE UPDATE ON direct_lease_steps
 BEGIN SELECT RAISE(ABORT,'invalid direct lease step'); END;
`

// Ordinary stores get only the control tables and their own invariants.
// SQLite compiles the trigger programs into every affected write, even
// when a WHEN clause would skip the trigger at execution time.
//
// Every open runs this, while other handles may be claiming. An installed
// schema needs only reads: CREATE ... IF NOT EXISTS on an existing object
// takes no write lock. So a DEFERRED attempt runs first, and an open never
// queues behind busy writers. An uncontended open that must create something
// upgrades in place. One that loses the upgrade gets SQLITE_BUSY at once: in
// WAL a read transaction's upgrade skips the busy handler, so there is no wait
// cycle (the C1 deadlock concern). It then retries under IMMEDIATE and waits.
func installDirectSchema(ctx context.Context, db *sql.DB) error {
	err := directSchemaTx(ctx, db, "BEGIN DEFERRED")
	if isBusy(err) {
		err = directSchemaTx(ctx, db, "BEGIN IMMEDIATE")
	}
	return err
}

func directSchemaTx(ctx context.Context, db *sql.DB, begin string) error {
	c, err := db.Conn(ctx)
	if err != nil {
		return err
	}
	defer c.Close() //nolint:errcheck // returns the connection to the pool
	if _, err = c.ExecContext(ctx, begin); err != nil {
		return err
	}
	committed := false
	defer func() {
		if !committed {
			_, _ = c.ExecContext(context.Background(), "ROLLBACK") //nolint:errcheck // best-effort on a failed open
		}
	}()
	if err = installDirectSchemaIn(ctx, c); err != nil {
		return err
	}
	if _, err = c.ExecContext(ctx, "COMMIT"); err != nil {
		return err
	}
	committed = true
	return nil
}

func installDirectSchemaIn(ctx context.Context, tx *sql.Conn) error {
	if _, err := tx.ExecContext(ctx, directSchema+directLeaseSchema); err != nil {
		return err
	}
	var err error
	var enabled, bound, scoped bool
	if err = tx.QueryRowContext(ctx, `SELECT EXISTS(SELECT 1 FROM engine_features WHERE name=?),
 EXISTS(SELECT 1 FROM direct_drives), EXISTS(SELECT 1 FROM engine_features WHERE name=?)`, featureDirectDrive, featureRetention).Scan(&enabled, &bound, &scoped); err != nil {
		return err
	}
	if bound && !enabled {
		return errDirectCorrupt
	}
	if enabled {
		if err = installDirectGuards(ctx, tx, scoped); err != nil {
			return err
		}
	}
	// M26 R5: the lazily installed saga-debt guard rides the same read-first transaction.
	return installSagaDebtGuard(ctx, tx, false)
}

// The first Prepare installs these persistent guards under the same writer
// lock as freshness, the feature bit and membership. Old connections see
// SQLite's schema change before they can write. Check the actual definition,
// since IF NOT EXISTS accepts a same-name trigger with a different body.
func installDirectGuards(ctx context.Context, q directSQL, scoped bool) error {
	upgraded, err := directAttemptEnabled(ctx, q)
	if err != nil {
		return err
	}
	return verifyDirectGuards(ctx, q, scoped, upgraded)
}
func verifyDirectGuards(ctx context.Context, q directSQL, scoped, upgraded bool) error {
	for _, ddl := range driveGuards(upgraded) {
		if scoped {
			ddl = scopedDirectGuard(ddl, upgraded)
		}
		if _, err := q.ExecContext(ctx, ddl); err != nil {
			return classifyTxErr("install direct guard", err)
		}
		var ok bool
		// sqlite_schema omits IF NOT EXISTS and the terminating semicolon.
		canonical := strings.Replace(ddl, " IF NOT EXISTS", "", 1)
		if err := q.QueryRowContext(ctx, `SELECT EXISTS(SELECT 1 FROM sqlite_schema WHERE type='trigger' AND sql=?)`, canonical).Scan(&ok); err != nil {
			return classifyTxErr("verify direct guard", err)
		}
		if !ok {
			return errDirectCorrupt
		}
	}
	return nil
}

// The table and column names and all predicates are engine constants.
// Use CASE so ordinary IDs skip membership lookups even on old connections.
func directGuards() []string { return driveGuards(false) }
func driveGuards(upgraded bool) []string {
	guards := make([]string, 0, 51)
	guard := func(table, key, event, allow string) {
		member := func(side string) string {
			id := side + "." + key
			return `(CASE WHEN ` + id + ` GLOB 'wf-drive-*' THEN EXISTS(
   SELECT 1 FROM drive_namespace n WHERE n.workflow_id=` + id + ` AND n.kind=2) ELSE 0 END)`
		}
		var check string
		switch event {
		case "INSERT":
			check = member("NEW")
		case "DELETE":
			check = member("OLD")
		case "UPDATE":
			check = "(" + member("OLD") + " OR " + member("NEW") + ")"
			allow = "OLD." + key + " IS NEW." + key + " AND (" + allow + ")"
		}
		guards = append(guards, fmt.Sprintf(`CREATE TRIGGER IF NOT EXISTS trg_direct_%s_%s_%s BEFORE %s ON %s
    WHEN CASE WHEN %s THEN NOT COALESCE((%s),0) ELSE 0 END
    BEGIN SELECT RAISE(ABORT,'%s'); END`, table, key, event, event, table, check, allow, sqlDirectBound))
	}
	for _, table := range []string{"work_queue", "ready_runs", "attempt_runs", "node_attempts", "attempt_events", "attempt_resolutions",
		"admission_receipts", "dispatch_receipts", "schedule_decisions"} {
		for _, event := range []string{"INSERT", "UPDATE", "DELETE"} {
			allow := "0"
			if upgraded {
				allow = directAttemptPermission(table, event)
			}
			guard(table, "workflow_id", event, allow)
		}
	}
	for _, event := range []string{"INSERT", "UPDATE", "DELETE"} {
		guard("work_queue", "parent_id", event, "0")
		side := "NEW"
		if event == "DELETE" {
			side = "OLD"
		}
		for _, table := range []string{"workflows", "journal_revs", "nodes", "data_kv", "waits"} {
			key := "workflow_id"
			if table == "workflows" {
				key = "id"
			}
			allow := `EXISTS(SELECT 1 FROM direct_drives d WHERE d.workflow_id=` + side + "." + key + ` AND d.w_open=1 AND d.w_op IN (1,2)`
			switch {
			case event == "DELETE" && (table == "workflows" || table == "journal_revs"):
				allow += " AND 0"
			case table == "journal_revs" && event == "UPDATE":
				allow += " AND OLD.rev=d.w_journal_rev AND NEW.rev=OLD.rev+1"
			case table == "journal_revs":
				// The existing workflow trigger proposes rev 1 even on the UPSERT
				// conflict arm. Only an actual first insert may start from zero.
				allow += " AND NEW.rev=1 AND (d.w_journal_rev=0 OR EXISTS(SELECT 1 FROM journal_revs WHERE workflow_id=NEW.workflow_id AND rev=d.w_journal_rev))"
			}
			guard(table, key, event, allow+")")
		}
		if event == "DELETE" {
			guard("leases", "workflow_id", event, "0")
			guard("signals", "workflow_id", event, `EXISTS(SELECT 1 FROM direct_drives d WHERE d.workflow_id=OLD.workflow_id AND d.w_open=1 AND d.w_op=3)`)
		} else {
			extra := ""
			if upgraded {
				extra = " AND (d.attempt_gen IS NULL OR d.stop_trigger IS NULL)"
			}
			guard("signals", "workflow_id", event, `EXISTS(SELECT 1 FROM direct_drives d WHERE d.workflow_id=NEW.workflow_id AND d.cancel_at IS NULL AND d.state<>7 AND d.w_open=0`+extra+")")
			guard("leases", "workflow_id", event, `EXISTS(SELECT 1 FROM direct_lease_steps x WHERE x.workflow_id=NEW.workflow_id AND
    x.owner=NEW.owner_id AND x.token=NEW.fencing_token AND x.expiry=NEW.expiry AND x.rev=NEW.lease_rev)`)
		}
	}
	return guards
}
