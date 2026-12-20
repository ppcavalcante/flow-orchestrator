package workflow

import (
	"context"
	"crypto/rand"
	"database/sql"
	"errors"
	"fmt"
	"time"
)

const featureRetention = "retention.v1"
const retentionFloor = 24 * time.Hour

type retentionPolicy = RetentionPolicy

func (p RetentionPolicy) normalized() (retentionPolicy, error) {
	if p.MinRetention == 0 {
		p.MinRetention = retentionFloor
	}
	if p.ReceiptRetention == 0 {
		p.ReceiptRetention = p.MinRetention
	}
	if p.MaxClockStep == 0 {
		p.MaxClockStep = time.Hour
	}
	if p.MinRetention < retentionFloor || p.ReceiptRetention < p.MinRetention || p.MaxClockStep < time.Second || p.MaxClockStep > 24*time.Hour {
		return p, fmt.Errorf("%w: invalid retention policy", ErrValidation)
	}
	return p, nil
}

// enableRetention is an offline operation. Return the immutable cutover
// token high-water mark, including leases already released at activation.
// Drain drives and close ALL handles first. An ordinary opener unable to
// read or flock the directory may outlive exclusive activation. Seen and
// invalidation triggers cover its SQL and publication checks journal
// revisions, but none can stop effects before an old handle's first write.
func enableRetention(ctx context.Context, path string, policy retentionPolicy) (int64, error) {
	p, err := policy.normalized()
	if err != nil {
		return 0, err
	}
	s, err := openRetentionStore(path, true)
	if err != nil {
		return 0, err
	}
	defer s.Close() //nolint:errcheck,gosec // dedicated administrative handle
	var high int64
	err = s.directImmediate(ctx, "", nil, func(q directDB) error {
		if !s.retention {
			if _, e := q.ExecContext(ctx, "ALTER TABLE admission_receipts ADD COLUMN proposed_id TEXT"); e != nil {
				return classifyTxErr("retention proposal", e)
			}

			if e := migratePurgeGuards(ctx, q); e != nil {
				return e
			}
			for _, ddl := range retentionDDL() {
				if _, e := q.ExecContext(ctx, ddl); e != nil {
					return classifyTxErr("retention schema", e)
				}
			}
			var secret [32]byte
			rand.Read(secret[:])
			if e := execOneRow(ctx, q, "initialize clock", "INSERT INTO retention_clock(singleton,instance,cursor_key) VALUES(1,randomblob(16),?)", secret[:]); e != nil {
				return e
			}
			var prepared bool
			if e := q.QueryRowContext(ctx, "SELECT EXISTS(SELECT 1 FROM engine_features WHERE name=?)", featureDirectDrive).Scan(&prepared); e != nil {
				return e
			}
			if prepared {
				if e := installDirectGuards(ctx, q, true); e != nil {
					return e
				}
			}
			var malformed bool
			if e := q.QueryRowContext(ctx, `SELECT EXISTS(SELECT 1 FROM leases
 WHERE typeof(fencing_token)<>'integer' OR fencing_token<=0)`).Scan(&malformed); e != nil {
				return classifyTxErr("retention lease census", e)
			}
			if malformed {
				return ErrCorruptData
			}
			if e := bootstrapRetention(ctx, q); e != nil {
				return e
			}
			if e := execOneRow(ctx, q, "activate retention", `INSERT INTO retention_policy(singleton,cutover_token,token_floor,min_ns,receipt_ns,step_ns)
     SELECT 1,coalesce(max(fencing_token),0),coalesce(max(fencing_token),0),?,?,? FROM leases`, p.MinRetention, p.ReceiptRetention, p.MaxClockStep); e != nil {
				return e
			}
			if e := enableEngineFeature(ctx, q, featureRetention); e != nil {
				return e
			}
		}
		var old retentionPolicy
		if e := q.QueryRowContext(ctx, `SELECT cutover_token,min_ns,receipt_ns,step_ns FROM retention_policy WHERE singleton=1`).Scan(&high, &old.MinRetention, &old.ReceiptRetention, &old.MaxClockStep); e != nil {
			return e
		}
		if old.MinRetention > p.MinRetention || old.ReceiptRetention > p.ReceiptRetention || old.MaxClockStep != p.MaxClockStep {
			return fmt.Errorf("%w: retention promises cannot shrink and clock policy is immutable", ErrValidation)
		}
		if old != p {
			if e := execOneRow(ctx, q, "increase retention", `UPDATE retention_policy SET rev=rev+1,min_ns=?,receipt_ns=? WHERE singleton=1`, p.MinRetention, p.ReceiptRetention); e != nil {
				return e
			}
		}
		on, e := verifyRetention(ctx, q)
		if e != nil {
			return e
		}
		if !on {
			return ErrCorruptData
		}
		return nil
	})
	if err != nil && !errors.Is(err, errFullTxCleanup) {
		return 0, err
	}
	return high, err
}

func verifyRetention(ctx context.Context, q rowQuerier) (bool, error) {
	var on, present bool
	if err := q.QueryRowContext(ctx, `SELECT EXISTS(SELECT 1 FROM engine_features WHERE name=?),
 EXISTS(SELECT 1 FROM sqlite_schema WHERE name='retention_policy')`, featureRetention).Scan(&on, &present); err != nil {
		return false, err
	}
	if present != on {
		return false, fmt.Errorf("%w: retention feature mismatch", ErrCorruptData)
	}
	if !on {
		return false, nil
	}
	for _, ddl := range retentionDDL() {
		var one int
		if err := q.QueryRowContext(ctx, "SELECT 1 FROM sqlite_schema WHERE sql=?", ddl).Scan(&one); err != nil {
			if errors.Is(err, sql.ErrNoRows) {
				return false, fmt.Errorf("%w: retention schema mismatch: %.64s", ErrCorruptData, ddl)
			}
			return false, err
		}
	}
	var valid bool
	if err := q.QueryRowContext(ctx, `SELECT EXISTS(SELECT 1 FROM retention_policy WHERE singleton=1 AND min_ns>=? AND receipt_ns>=min_ns AND step_ns BETWEEN ? AND ? AND cutover_token>=0 AND token_floor>=cutover_token)
 AND NOT EXISTS(SELECT 1 FROM retention_scope)
 AND NOT EXISTS(SELECT 1 FROM retention_expiry WHERE gc_open=1)
 AND EXISTS(SELECT 1 FROM retention_clock WHERE singleton=1)
 AND EXISTS(SELECT 1 FROM pragma_table_info('admission_receipts') WHERE name='proposed_id' AND type='TEXT')`, retentionFloor, time.Second, 24*time.Hour).Scan(&valid); err != nil {
		return false, err
	}
	if !valid {
		return false, ErrCorruptData
	}
	return true, nil
}
