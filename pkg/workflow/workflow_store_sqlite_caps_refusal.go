package workflow

// A SPECIFIC run refused by a concurrency cap reports WHY (requested by codex-dojo, 2026-09-24). A plain
// ran=false,err=nil left a cap-blocked scheduled run indistinguishable from "absent" and took hours to diagnose.
// Only the specific-run drives (RunSpecific/ClaimSpecific and their ForHost variants) return it: a request for
// ONE run that is admissible except for the cap is a refusal worth naming. RunNext/ClaimNext/Pool keep
// ran=false,nil — for an any-row scan "nothing admissible now" is the normal backoff signal, not an error.

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"strings"
)

// ErrAtCapacity is the errors.Is sentinel for a specific run refused by a concurrency cap. It is BACKPRESSURE,
// not a failure: the run stays pending and untouched (no attempt consumed) and is admissible once a slot frees.
var ErrAtCapacity = errors.New("run refused: concurrency cap reached")

// Cap scopes reported by CapacityError.Scope.
const (
	CapScopeType   = "type"   // the per-type cap (Caps.PerType[type]) is full
	CapScopeGlobal = "global" // the global cap (Caps.Global) is full
)

// maxCapHolders bounds CapacityError.Holders so a refusal never becomes an unbounded read.
const maxCapHolders = 16

// CapacityError is the typed reason a specific run was refused by a cap. Holders are the runs currently
// occupying the full scope's running slots (claimed, not parked, and not a dead host's lapsed host-bound claim —
// exactly what the cap counts), oldest transition first, at most maxCapHolders. It unwraps to ErrAtCapacity.
type CapacityError struct {
	WorkflowID string   // the refused run
	Type       string   // its dispatch type
	Scope      string   // CapScopeType or CapScopeGlobal
	Limit      int      // the full cap's configured limit
	Holders    []string // runs holding the slots (bounded)
}

func (e *CapacityError) Error() string {
	return fmt.Sprintf("run %q (type %q) refused: %s cap %d reached; slots held by [%s]",
		e.WorkflowID, e.Type, e.Scope, e.Limit, strings.Join(e.Holders, ", "))
}

// Unwrap makes errors.Is(err, ErrAtCapacity) hold.
func (e *CapacityError) Unwrap() error { return ErrAtCapacity }

// capacityRefusal builds the reason for a candidate the cap gate just skipped, inside the SAME claim txn (so it
// reports the state that caused the refusal). It re-checks per-type then global in the gate's order, using the
// gate's exact running-slot predicate. Cold path: only reached for a specific requested run that was refused.
// ok=false means no cap is actually full (defensive; the caller then falls back to ErrNoWork).
func (s *SQLiteStore) capacityRefusal(ctx context.Context, tx *sql.Tx, typ, wf string, now int64) (ce *CapacityError, ok bool, err error) {
	const running = `state='claimed' AND parked IS NULL AND workflow_id<>?
		 AND NOT (owner_host IS NOT NULL AND EXISTS (SELECT 1 FROM leases l WHERE l.workflow_id = work_queue.workflow_id AND l.expiry < ?))`
	scope, limit, where, args := "", 0, "", []interface{}{wf, now}
	if l, capped := s.caps.capForType(typ); capped {
		var n int
		if err := tx.QueryRowContext(ctx, `SELECT COUNT(*) FROM work_queue WHERE `+running+` AND type=?`, wf, now, typ).Scan(&n); err != nil {
			return nil, false, classifyTxErr("cap refusal count (type)", err)
		}
		if n >= l {
			scope, limit, where, args = CapScopeType, l, ` AND type=?`, append(args, typ)
		}
	}
	if scope == "" {
		l, capped := s.caps.globalCap()
		if !capped {
			return nil, false, nil // not actually cap-blocked
		}
		scope, limit = CapScopeGlobal, l
	}
	// Fragments are constant SQL with ?-placeholders only; every value is bound via args.
	rows, err := tx.QueryContext(ctx,
		`SELECT workflow_id FROM work_queue WHERE `+running+where+` ORDER BY updated_at, workflow_id LIMIT ?`, //nolint:gosec // G202: placeholder-only fragments
		append(args, maxCapHolders)...)
	if err != nil {
		return nil, false, classifyTxErr("cap refusal holders", err)
	}
	defer rows.Close() //nolint:errcheck // read-only
	ce = &CapacityError{WorkflowID: wf, Type: typ, Scope: scope, Limit: limit}
	for rows.Next() {
		var id string
		if err := rows.Scan(&id); err != nil {
			return nil, false, fmt.Errorf("%w: scan cap holder: %w", ErrCorruptData, err)
		}
		ce.Holders = append(ce.Holders, id)
	}
	if err := rows.Err(); err != nil {
		return nil, false, fmt.Errorf("%w: cap holder rows: %w", ErrCorruptData, err)
	}
	return ce, true, nil
}
