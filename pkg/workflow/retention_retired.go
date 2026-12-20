package workflow

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"math"
)

// The refusal is independent of every expiring receipt. Keep it separate
// from proof that an owner has been fenced out.
var errRetiredID = fmt.Errorf("%w: permanently retired workflow id", ErrValidation)

const sqlRetiredID = "flow-orchestrator: permanently retired workflow id"
const sqlBadToken = "flow-orchestrator: invalid retention token"

// The marker is the last identity record, never a permission to delete.
// The family writer must raise the floor before removing leases, preserve
// journal_revs, then seal all members before committing. Everything here
// is installed offline, including the admission migration.
func retirementDDL() []string {
	ddl := make([]string, 0, 14+3*len(retentionSources))
	ddl = append(ddl,
		`CREATE TABLE retired_ids(
 id TEXT PRIMARY KEY, generation BLOB NOT NULL CHECK(length(generation)=16),
 journal_rev INTEGER NOT NULL CHECK(journal_rev>=0)
) STRICT, WITHOUT ROWID`,
		`CREATE TRIGGER trg_retired_once BEFORE INSERT ON retired_ids
 WHEN EXISTS(SELECT 1 FROM retired_ids WHERE id=NEW.id)
 OR NEW.journal_rev<>coalesce((SELECT rev FROM journal_revs WHERE workflow_id=NEW.id),0)
 BEGIN SELECT RAISE(ABORT,'invalid retirement identity'); END`,
		`CREATE TRIGGER trg_retired_keep BEFORE DELETE ON retired_ids
 BEGIN SELECT RAISE(ABORT,'permanent retirement'); END`,
		`CREATE TRIGGER trg_retired_freeze BEFORE UPDATE ON retired_ids
 BEGIN SELECT RAISE(ABORT,'permanent retirement'); END`,
		// A join's original proposed ID cannot be recovered from its fingerprint.
		// Older writers omit the column and must fail closed even on a join.
		`CREATE TRIGGER trg_retired_proposal BEFORE INSERT ON admission_receipts
 WHEN NEW.proposed_id IS NULL OR EXISTS(SELECT 1 FROM retired_ids WHERE id=NEW.proposed_id)
 BEGIN SELECT RAISE(ABORT,'`+sqlRetiredID+`'); END`,
		`CREATE TRIGGER trg_retired_request BEFORE INSERT ON admission_receipts
 WHEN EXISTS(SELECT 1 FROM admission_receipts WHERE request_id=NEW.request_id)
 BEGIN SELECT RAISE(ABORT,'duplicate admission request'); END`,
		`CREATE TRIGGER trg_retired_decision BEFORE UPDATE ON admission_receipts
 BEGIN SELECT RAISE(ABORT,'immutable admission receipt'); END`,
		`CREATE INDEX retention_admission_winner ON admission_receipts(workflow_id)`,
		// All physical lease removals fold the token into the floor in
		// the deleting writer. Existing legacy triggers still prevent actual
		// removal until the family writer supplies a scoped authorization.
		`CREATE TRIGGER trg_retired_raise_floor BEFORE DELETE ON leases
 BEGIN
 UPDATE retention_policy SET token_floor=OLD.fencing_token
 WHERE singleton=1 AND token_floor<OLD.fencing_token;
 SELECT CASE WHEN typeof(OLD.fencing_token)<>'integer' OR OLD.fencing_token<0
 OR NOT EXISTS(SELECT 1 FROM retention_policy WHERE singleton=1 AND token_floor>=OLD.fencing_token)
 THEN RAISE(ABORT,'`+sqlBadToken+`') END;
 END`,
		`CREATE TRIGGER trg_retired_lease_first BEFORE INSERT ON leases
 WHEN typeof(NEW.fencing_token)<>'integer' OR NEW.fencing_token<=0
 OR EXISTS(SELECT 1 FROM leases WHERE workflow_id=NEW.workflow_id)
 OR NOT EXISTS(SELECT 1 FROM retention_policy WHERE singleton=1 AND NEW.fencing_token>token_floor)
 BEGIN SELECT RAISE(ABORT,'`+sqlBadToken+`'); END`,
		`CREATE TRIGGER trg_retired_lease_next BEFORE UPDATE OF fencing_token ON leases
 WHEN typeof(NEW.fencing_token)<>'integer' OR NEW.fencing_token<=0
 OR (NEW.fencing_token<>OLD.fencing_token AND NEW.fencing_token<>OLD.fencing_token+1)
 BEGIN SELECT RAISE(ABORT,'`+sqlBadToken+`'); END`,
		`CREATE TRIGGER trg_retired_lease_transfer BEFORE UPDATE OF owner_id ON leases
 WHEN NEW.owner_id<>'' AND NEW.owner_id<>OLD.owner_id AND NEW.fencing_token=OLD.fencing_token
 BEGIN SELECT RAISE(ABORT,'`+sqlBadToken+`'); END`,
		// SQLite REPLACE can remove an old receipt through its other key
		// without firing DELETE triggers. Claims always allocate a fresh key.
		`CREATE TRIGGER trg_retired_claim BEFORE INSERT ON dispatch_receipts
 WHEN EXISTS(SELECT 1 FROM dispatch_receipts WHERE claim_seq=NEW.claim_seq)
 BEGIN SELECT RAISE(ABORT,'duplicate dispatch claim'); END`,
		// A slot collision may append a Duplicate decision. No caller may
		// replace an earlier decision under the sequence or either slot key.
		`CREATE TRIGGER trg_retired_slot BEFORE INSERT ON schedule_decisions
 WHEN EXISTS(SELECT 1 FROM schedule_decisions WHERE schedule_id=NEW.schedule_id AND sequence=NEW.sequence)
 OR (NEW.consumes=1 AND EXISTS(SELECT 1 FROM schedule_decisions WHERE schedule_id=NEW.schedule_id
 AND generation=NEW.generation AND slot=NEW.slot AND consumes=1))
 OR (NEW.consumes=0 AND EXISTS(SELECT 1 FROM schedule_decisions WHERE schedule_id=NEW.schedule_id
 AND generation=NEW.generation AND slot=NEW.slot AND reason=NEW.reason AND consumes=0))
 BEGIN SELECT RAISE(ABORT,'duplicate schedule decision'); END`,
		// Each detail removal advances exactly the two relevant cursors. The
		// existing attempt guards allow this operation only on inactive ledgers.
		`CREATE TRIGGER trg_retired_cursor AFTER DELETE ON attempt_events
 WHEN EXISTS(SELECT 1 FROM attempt_runs WHERE workflow_id=OLD.workflow_id AND active=0)
 BEGIN
 UPDATE node_attempts SET removed_through=OLD.seq
 WHERE workflow_id=OLD.workflow_id AND node_name=OLD.node_name AND removed_through<OLD.seq;
 UPDATE attempt_runs SET removed_through=OLD.seq
 WHERE workflow_id=OLD.workflow_id AND removed_through<OLD.seq;
 SELECT CASE WHEN NOT EXISTS(SELECT 1 FROM node_attempts n JOIN attempt_runs a USING(workflow_id)
 WHERE n.workflow_id=OLD.workflow_id AND n.node_name=OLD.node_name AND n.removed_through>=OLD.seq
 AND a.removed_through>=OLD.seq) THEN RAISE(ABORT,'missing attempt cursor') END;
 END`,
	)
	// A late queue child cannot create an edge into a retired parent.
	// SlotDuplicate is historical evidence of a collision, never a new run.
	for _, source := range retentionSources {
		for _, op := range []string{"INSERT", "UPDATE", "DELETE"} {
			side := "NEW"
			if op == "DELETE" {
				side = "OLD"
			}
			extra := ""
			if op == "DELETE" && (source.table == "admission_receipts" || source.table == "dispatch_receipts") {
				extra = " AND NOT EXISTS(SELECT 1 FROM retention_expiry WHERE id=OLD.workflow_id AND gc_open=1)"
			}
			if source.table == "schedule_decisions" && op == "INSERT" {
				extra = fmt.Sprintf(" AND NEW.reason<>%d", SlotDuplicate)
			}
			ddl = append(ddl, fmt.Sprintf(`CREATE TRIGGER trg_retired_%[1]s_%[2]s_%[3]s BEFORE %[3]s ON %[1]s
 WHEN EXISTS(SELECT 1 FROM retired_ids WHERE id=%[4]s.%[2]s)%[5]s
 BEGIN SELECT RAISE(ABORT,'%[6]s'); END`, source.table, source.key, op, side, extra, sqlRetiredID))
		}
	}
	return ddl
}

// firstToken runs under the same writer as the absent-row insert. The
// floor does not constrain an existing lease, even on a different ID.
func (s *SQLiteStore) firstToken(ctx context.Context, q rowQuerier) (int64, error) {
	if !s.retention {
		return 1, nil
	}
	var floor int64
	if err := q.QueryRowContext(ctx, "SELECT token_floor FROM retention_policy WHERE singleton=1 AND token_floor>=cutover_token").Scan(&floor); err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return 0, ErrCorruptData
		}
		return 0, classifyTxErr("retention floor", err)
	}
	if floor < 0 || floor == math.MaxInt64 {
		return 0, ErrCorruptData
	}
	return floor + 1, nil
}

func liveID(ctx context.Context, q rowQuerier, id string) error {
	var bound bool
	err := q.QueryRowContext(ctx, `SELECT EXISTS(SELECT 1 FROM attempt_runs WHERE workflow_id=?1)
 FROM retired_ids WHERE id=?1`, id).Scan(&bound)
	switch {
	case errors.Is(err, sql.ErrNoRows):
		return nil
	case err != nil:
		return classifyTxErr("retired workflow", err)
	case bound:
		return errors.Join(errRetiredID, ErrAttemptRunBound)
	default:
		return errRetiredID
	}
}

// forgetRetiredLocked is also the local eviction hook for the family
// writer on commit or uncertain commit. Never forgive a store-wide barrier.
func (s *SQLiteStore) forgetRetiredLocked(id string) {
	delete(s.familyPins, id)
	delete(s.shadow, id)
	delete(s.shadowRev, id)
	delete(s.ckptCount, id)
	delete(s.barrierGen, id)
	delete(s.ownRev, id)
	delete(s.tokenState, id)
	delete(s.claimSeqs, id)
	s.bounds.dropRun(id)
}

// The writer must repeat the check in its transaction. Preflights cover
// even no-op requests and reject a stale grant before an effect.
func (s *SQLiteStore) liveLocked(ctx context.Context, q rowQuerier, id string, owner bool) error {
	if !s.retention || id == "" {
		return nil
	}
	err := liveID(ctx, q, id)
	if errors.Is(err, errRetiredID) {
		s.forgetRetiredLocked(id)
		if owner {
			return ErrFencedOut
		}
	}
	return err
}

func (s *SQLiteStore) liveEntry(ctx context.Context, id string, owner bool) error {
	if !s.retention || id == "" {
		return nil
	}
	if ctx == nil {
		ctx = context.Background()
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.liveLocked(ctx, s.db, id, owner)
}

func (s *SQLiteStore) rawEntry(ctx context.Context, id string) error {
	if err := s.liveEntry(ctx, id, false); err != nil {
		return err
	}
	return refuseDirect(ctx, s.db, id)
}

// In particular, a deleted lease must never satisfy an inherited
// generation-zero "unowned" condition. Check in the same writer.
func (s *SQLiteStore) checkLiveCondsLocked(ctx context.Context, q rowQuerier, conds []fenceCond) error {
	if s.retention {
		for _, c := range conds {
			if err := s.liveLocked(ctx, q, c.id, true); err != nil {
				return err
			}
		}
	}
	return checkCondsLocked(ctx, q, conds)
}
