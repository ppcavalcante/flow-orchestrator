package workflow

// M16 ph74 — the multi-process foundation: the ClaimStore/Leaser interface CONTRACT (defined
// here, implemented by ph75, wired by ph76), the FencingToken type, the WithMultiProcess opt-in,
// and the fencing-token CAS that rides the checkpoint IMMEDIATE txn.
//
// SAFETY MODEL (DEC-M16-D3, the inversion — load-bearing): the wall-clock lease `expiry` is a
// pure LIVENESS heuristic (it decides WHEN a lapsed workflow is offered for re-claim). It is
// NEVER a safety mechanism — a paused-but-alive worker is indistinguishable from a dead one by
// clock alone. The monotonic, DB-issued `fencing_token` is the SOLE safety arbiter: it decides
// WHOSE write wins. The CAS below re-reads the durable fencing_token inside the same
// BEGIN IMMEDIATE txn as the checkpoint write and rejects a stale-token write — so a superseded
// (re-claimed-past) zombie can never land a write, no matter what the clock says.

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"math"
	"net/url"
	"strings"
	"time"

	sqlite "modernc.org/sqlite"
	sqlite3lib "modernc.org/sqlite/lib"
)

// FencingToken is a monotonic, DB-issued claim token — the sole cross-process safety arbiter
// (DEC-M16-D3). It is NEVER a timestamp. Zero means "no claim held".
type FencingToken int64

// M16 competing-consumers sentinels.
var (
	// ErrFencedOut — a write (or renew) attempted under a fencing token that a re-claim has
	// superseded. The zombie's write is rejected; its drive must abort. (DEC-M16-D7 z1)
	ErrFencedOut = errors.New("fenced out: stale claim token")
	// ErrClaimLost — a claim the caller did not win (a live lease is held by another owner).
	ErrClaimLost = errors.New("claim lost: workflow owned by another worker")
	// ErrBusy — a write txn could not acquire the SQLite write lock within busy_timeout (SQLITE_BUSY;
	// writer starvation under cross-process contention). TRANSIENT: a caller MAY retry/back off — it is
	// errors.Is-DISTINCT from ErrFencedOut (superseded, do NOT retry) so a competing consumer knows
	// retry-vs-abort. Only reachable in multi-process mode (the single-process single-conn lease never
	// contends). (MP-05, MAJOR-5.)
	ErrBusy = errors.New("sqlite busy: write lock contended past busy_timeout")
)

// isBusy reports whether a driver error is a SQLITE_BUSY (or a BUSY-family code) — the
// write-lock-contended-past-busy_timeout signal. modernc/sqlite DOES expose a typed error
// (*sqlite.Error with Code()), so the SOUND check is errors.As + a low-byte code compare
// (SQLITE_BUSY plus the extended BUSY_* codes all share the low byte 5). We mask the low byte to
// catch the family (e.g. SQLITE_BUSY_SNAPSHOT == SQLITE_BUSY | (n<<8)). A string fallback covers a
// busy error that lost its type across a wrap boundary — but keyed ONLY on the unambiguous
// "SQLITE_BUSY" token (NOT a bare "(5)" substring, which false-positives on any error text
// containing "(5)", e.g. a real IO fault "disk I/O error (5)").
func isBusy(err error) bool {
	if err == nil {
		return false
	}
	var se *sqlite.Error
	if errors.As(err, &se) {
		return se.Code()&0xFF == sqlite3lib.SQLITE_BUSY
	}
	// Typed error lost across a wrap — fall back to the unambiguous token only.
	return strings.Contains(err.Error(), "SQLITE_BUSY")
}

// classifyTxErr maps a raw write-txn error to a typed sentinel: ErrBusy for a SQLITE_BUSY (transient,
// retryable), else ErrIO (opaque). The %w chain preserves the raw driver error for diagnosis while
// making the class errors.Is-reachable at the Execute return.
func classifyTxErr(op string, err error) error {
	if errors.Is(err, errRetiredID) {
		return err
	}
	if strings.Contains(err.Error(), sqlRetiredID) {
		return fmt.Errorf("%w: %s: %w", errRetiredID, op, err)
	}
	if strings.Contains(err.Error(), sqlBadToken) {
		return fmt.Errorf("%w: %s: %w", ErrCorruptData, op, err)
	}
	if strings.Contains(err.Error(), sqlDirectBound) {
		return fmt.Errorf("%w: %s: %w", errDirectDriveBound, op, err)
	}
	if strings.Contains(err.Error(), "invalid direct writer step") || strings.Contains(err.Error(), "invalid direct lease step") {
		return fmt.Errorf("%w: %s: %w", errDirectCorrupt, op, err)
	}
	if isBusy(err) {
		return fmt.Errorf("%w: %s: %w", ErrBusy, op, err)
	}
	if isAttemptBoundErr(err) { // an attempt-ledger guard trigger (M26 R4): the run is bound to its ledger
		return fmt.Errorf("%w: %s: %w", ErrAttemptRunBound, op, err)
	}
	if strings.Contains(err.Error(), sqlReadyRunManagedMsg) { // a ready-run guard trigger: the run is managed
		return fmt.Errorf("%w: %s: %w", ErrReadyRunManaged, op, err)
	}
	if strings.Contains(err.Error(), sqlSagaDebtMsg) { // trg_wq_saga_debt_not_terminal: the run owes a saga rollback
		return fmt.Errorf("%w: %s: %w", errSagaDebtOwed, op, err)
	}
	if strings.Contains(err.Error(), sqlReadyMarkerMsg) { // a write that would clear a managed rollback marker
		return fmt.Errorf("%w: %s: %w", ErrValidation, op, err)
	}
	if strings.Contains(err.Error(), sqlReservedIDMsg) { // trg_wq_reserved_lease_prefix: a caller error, not IO
		return fmt.Errorf("%w: %s: workflow id uses the reserved %q prefix: %w", ErrValidation, op, scheduleLeasePrefix, err)
	}
	return fmt.Errorf("%w: %s: %w", ErrIO, op, err)
}

// ClaimStore is the additive, optional cross-process competing-consumers interface (M16). A
// SQLiteStore opened WithMultiProcess implements it; type-assert like Checkpointer/WorkflowQuery.
// The frozen 4-method WorkflowStore base is UNTOUCHED. ph74 defines this contract + wires the
// token→CAS plumbing; ph75 implements the claim POLICY; ph76 wires it into the executor — so the
// interface does NOT churn across phases.
//
// Ownership model: N worker processes share one DB file; each Claims a distinct workflow and
// drives it to a checkpoint. No two live workers ever execute one workflow; a dead/slow worker's
// claim becomes re-claimable via lease expiry (liveness) + fencing (safety).
type ClaimStore interface {
	// Claim acquires — or re-claims a lapsed — durable lease for workflowID on behalf of ownerID
	// (an opaque process identity), returning a fresh monotonic FencingToken. INSERT-or-CAS: the
	// lease row may not exist yet (a never-run workflow — the z4 initial-claim case). Returns
	// ErrClaimLost if a LIVE lease is held by a different owner.
	//
	// ctx bounds the claim (AUD-034 / P-10). Claim is the BUSIEST cross-process contention point —
	// every worker claims, and all serialize on the one BEGIN IMMEDIATE write lock — so a loser can
	// wait out busy_timeout inside a single call. Passing the caller's request context lets a
	// cancelled/timed-out request abandon the wait instead of the claim outliving it on
	// context.Background. (Renew/Release are deliberately NOT ctx-bound: they are background
	// lifecycle + best-effort cleanup that must complete even when a drive's ctx is already done.)
	Claim(ctx context.Context, workflowID, ownerID string) (FencingToken, error)

	// Renew extends the lease's expiry under the held token (DEC-M16-D4 explicit lifecycle;
	// ph76 calls it). Returns ErrFencedOut if the token was superseded by a re-claim — the drive
	// has been taken over and MUST abort, never continue uninsured. (Checkpoints ALSO bump expiry
	// automatically inside their CAS txn — renew-on-checkpoint — so Renew is for the explicit
	// out-of-band lifecycle, not the only renewal path.)
	Renew(workflowID string, token FencingToken) error

	// Release drops the lease iff the caller still holds token (best-effort clean handoff so a
	// successor need not wait for expiry). A no-op if the token was already superseded.
	Release(workflowID string, token FencingToken) error
}

// openSQLiteDB opens the modernc SQLite DB. Its DSN carries the connection-local settings, which the driver applies to
// EVERY connection it opens — so a connection the pool replaces (after a driver error, say) is configured exactly like
// the first: busy_timeout, the durability mode's synchronous level, and fullfsync=1 (darwin's power-loss guarantee).
// They change nothing in the database file, so they may precede the engine-feature check; the persistent
// journal_mode=WAL is still set once, after it (NewSQLiteStore). Multi-process mode adds the M16 `_txlock=immediate`
// (C1). Preserve existing queries. modernc only recognizes a query when the first
// question mark comes after at least one byte, so use a file URI for a temporary
// database or a literal filename starting with '?'.
func openSQLiteDB(path string, dur sqliteDurability) (*sql.DB, error) {
	sep := "?"
	switch {
	case path == "":
		path = "file:"
	case strings.HasPrefix(path, "?"):
		path = "file:" + url.PathEscape(path)
	case strings.Contains(path, "?"):
		// The driver sorts all _pragma values and reads only the first
		// _txlock. Appending our settings cannot override other values.
		_, query, _ := strings.Cut(path, "?")
		params, err := url.ParseQuery(query)
		if err != nil {
			return nil, fmt.Errorf("%w: malformed SQLite query", ErrValidation)
		}
		// The driver runs _pragma values on every connection, sorted (not in DSN order) and before the
		// engine-feature check, so a caller's pragma could override the store's settings on a replaced connection
		// or change the file (journal_mode) before a refused open. Classifying SQLite's pragma grammar safely is not
		// worth it: every caller _pragma is refused. Other query options are kept.
		if params.Has("_pragma") {
			return nil, fmt.Errorf("%w: a SQLiteStore path may not carry _pragma options; the store sets its own connection settings", ErrValidation)
		}
		if dur.mp && params.Has("_txlock") && !strings.EqualFold(params.Get("_txlock"), "immediate") {
			return nil, fmt.Errorf("%w: a multi-process SQLite store requires _txlock=immediate", ErrValidation)
		}
		sep = "&"
	}
	dsn := path + sep + dur.dsnParams()
	driverName := dur.driverName
	if driverName == "" {
		driverName = "sqlite" // production default: the real modernc driver (unchanged).
	}
	return sql.Open(driverName, dsn) //nolint:gosec // G703: `path` is trusted store-construction input, not request-derived; only a hardcoded DSN suffix is added. driverName is "" (real driver) in production; a test-only fault driver otherwise.
}

// WithMultiProcess opts a SQLiteStore into M16 cross-process mode: the DSN opens with
// _txlock=immediate (C1 — DEFERRED txns deadlock on lock-upgrade with 2 OS-process writers) and
// the fencing-token CAS is enabled on every checkpoint write path. Default (without this option)
// is the M15 single-process store, byte-for-byte unchanged. Compose with WithSQLiteDurability.
func WithMultiProcess() SQLiteOption {
	return func(d *sqliteDurability) { d.mp = true }
}

// WithLeaseTTL sets the multi-process lease duration — the LIVENESS heuristic that decides when a
// lapsed workflow becomes re-claimable (DEC-M16-D3; it is NEVER a safety mechanism, the fencing
// token is). Size it ABOVE your longest expected level compute: a single level whose compute
// exceeds leaseTTL may be re-claimed by another worker and its work fenced + redone — never
// double-committed (the ph76 D4 operator contract). No effect on a single-process store (the lease
// path only engages under WithMultiProcess). A leaseTTL <= 0 falls back to defaultLeaseTTL (30s).
// Off the hot path (updated_at stays on unixNanoNow) — det-tax is unaffected.
func WithLeaseTTL(d time.Duration) SQLiteOption {
	return func(sd *sqliteDurability) { sd.leaseTTL = d }
}

// withSQLiteClock injects the lease-liveness clock (test-only; production uses SystemClock).
// Unexported: the injectable clock exists so lease-lapse is deterministically testable
// (FakeClock), NOT as a public knob — DEC-M16-D3 keeps the clock a liveness heuristic only.
func withSQLiteClock(c Clock) SQLiteOption {
	return func(d *sqliteDurability) { d.clock = c }
}

// withSQLiteDriverName overrides the database/sql driver the store opens (TEST-ONLY, unexported;
// default "" → the real "sqlite" modernc driver, production byte-unchanged). A fault-injecting
// test driver registers under a distinct name so the store's error branches (Exec/Query/Commit
// failure, fsync failure) can be exercised — task #126 coverage sweep. Never a production knob.
func withSQLiteDriverName(name string) SQLiteOption {
	return func(d *sqliteDurability) { d.driverName = name }
}

// withSQLiteLeaseTTL sets the lease duration (test-only; ph76 owns the production TTL/cadence).
func withSQLiteLeaseTTL(ttl time.Duration) SQLiteOption {
	return func(d *sqliteDurability) { d.leaseTTL = ttl }
}

// setToken records the fencing token this process holds for a workflow (called by ph75's Claim).
// Guarded by mu (uniform with shadow/ckptCount).
func (s *SQLiteStore) setToken(workflowID string, token FencingToken) {
	s.mu.Lock()
	if s.tokenState[workflowID] != token {
		delete(s.claimSeqs, workflowID) // a new token ends the handle's queue claim
	}
	s.tokenState[workflowID] = token
	s.mu.Unlock()
}

// clearToken drops this process's held token for a workflow (called by ph75's Release).
func (s *SQLiteStore) clearToken(workflowID string) {
	s.mu.Lock()
	delete(s.tokenState, workflowID)
	s.mu.Unlock()
}

// heldToken returns the token this process holds for a workflow (0 = none). Takes mu itself (for callers
// outside a held-lock section, e.g. MarkDone/MarkFailed's lease-release, ph82).
func (s *SQLiteStore) heldToken(workflowID string) FencingToken {
	s.mu.Lock()
	defer s.mu.Unlock()
	// Do not downgrade a cached claim to an unfenced operation on I/O error.
	// The writer rechecks identity before it can commit.
	if err := s.liveLocked(context.Background(), s.db, workflowID, true); errors.Is(err, ErrFencedOut) {
		return 0
	}
	return s.tokenState[workflowID]
}

// heldTokenLocked returns the token this process holds for a workflow (0 = none). Caller holds mu.
func (s *SQLiteStore) heldTokenLocked(workflowID string) FencingToken {
	return s.tokenState[workflowID]
}

// checkFencingLocked is the FENCING CAS — the load-bearing safety check. Called INSIDE a
// checkpoint's BEGIN IMMEDIATE txn (so the check and the subsequent write are atomic under the
// write lock). It re-reads the lease's current fencing_token and rejects the write if this
// process's held token is STALE (strictly less than the durable current token — a re-claim
// bumped it). On success in mp mode it ALSO renews the lease expiry (renew-on-checkpoint,
// DEC-M16-D4) under the held token.
//
// No-op (returns nil) when:
//   - the store is single-process (dur.mp == false) — the M15 path is untouched; OR
//   - this process holds no token for the workflow (held == 0) — a non-claimed drive (e.g. the
//     single-process default even on an mp store, or a Save outside any claim). The lease table
//     is simply absent of a row → nothing to fence against.
//
// SEED-THE-BREAK anchor: the `held < current` predicate is THE guard. Removing it lets a stale
// zombie write land → the store-level bite reddens (guard-must-bite; the ph74 hard bar).
func (s *SQLiteStore) checkFencingLocked(ctx context.Context, tx *sql.Tx, workflowID string, f driveFence) error {
	return s.checkFencing(ctx, tx, workflowID, f, nil)
}

// anchorRev is the journal revision a queued ready run's journal write starts from (managed=false: not such a write).
type anchorRev struct {
	managed bool
	pre     int64
}

// checkJournalFencingLocked is checkFencingLocked for a journal write (M26 R3d-2a). For a queue drive's write it also
// records the drive's sticky facts in this transaction and returns the journal revision before the write, which
// checkAnchorRevLocked requires the anchor write to have advanced by exactly one.
//
// An existing journal of a managed run must carry a positive revision: one that was lost would otherwise be recreated
// by this write at a value an earlier rollback proof already names. Only a run with no journal yet starts from zero.
func (s *SQLiteStore) checkJournalFencingLocked(ctx context.Context, tx *sql.Tx, workflowID string, f driveFence, d *WorkflowData) (anchorRev, error) {
	if err := s.checkFencing(ctx, tx, workflowID, f, d); err != nil {
		return anchorRev{}, err
	}
	if f.queue == nil {
		return anchorRev{}, nil
	}
	var (
		anchored int
		rev      sql.NullInt64
	)
	if err := tx.QueryRowContext(ctx, `SELECT EXISTS (SELECT 1 FROM workflows WHERE id = ?1),
		(SELECT rev FROM journal_revs WHERE workflow_id = ?1)`, workflowID).Scan(&anchored, &rev); err != nil {
		return anchorRev{}, classifyTxErr("journal revision", err)
	}
	switch {
	case anchored == 1 && (!rev.Valid || rev.Int64 <= 0):
		return anchorRev{}, fmt.Errorf("%w: the journal of ready run %q has no positive revision", ErrCorruptData, workflowID)
	case rev.Valid && rev.Int64 < 0:
		return anchorRev{}, fmt.Errorf("%w: ready run %q has a negative journal revision", ErrCorruptData, workflowID)
	}
	return anchorRev{managed: true, pre: rev.Int64}, nil
}

// checkAnchorRevLocked confirms that a queued ready run's anchor write advanced its journal revision by exactly one.
// A revision that did not move would leave an earlier rollback proof valid over a changed journal.
func checkAnchorRevLocked(ctx context.Context, tx rowQuerier, workflowID string, ar anchorRev) error {
	if !ar.managed {
		return nil
	}
	rev, err := readJournalRev(ctx, tx, workflowID)
	if err != nil {
		return err
	}
	if rev != ar.pre+1 {
		return fmt.Errorf("%w: the journal revision of %q moved from %d to %d on one write", ErrCorruptData, workflowID, ar.pre, rev)
	}
	return nil
}

// checkFencing is checkFencingLocked; d is the snapshot of a journal write, nil otherwise (see checkQueueAuthorityLocked).
func (s *SQLiteStore) checkFencing(ctx context.Context, tx *sql.Tx, workflowID string, f driveFence, d *WorkflowData) error {
	if err := s.liveLocked(ctx, tx, workflowID, f.bound || f.family != nil || f.queue != nil); err != nil {
		return f.latchOnFail(err)
	}
	if s.retention && f.family == nil && d != nil {
		var active bool
		if err := tx.QueryRowContext(ctx, "SELECT EXISTS(SELECT 1 FROM family_members WHERE id=? AND active=1)", workflowID).Scan(&active); err != nil {
			return err
		}
		if active {
			return errFamilyPinned
		}
	}
	if f.family != nil {
		if err := f.family.check(ctx, tx, workflowID); err != nil {
			return err
		}
	}
	// M26 R5a-1: a claimed drive that lost assurance of its lease writes nothing (checked again before COMMIT).
	if err := f.checkGuards(); err != nil {
		return err
	}
	// M26 R3d-2a: a queued ready run's journal is written only by its queue drive, under its exact claim — checked here,
	// in the write's own transaction, on every handle (a single-process handle included).
	managed, err := isReadyManaged(ctx, tx, workflowID)
	if err != nil {
		return err
	}
	if managed || f.queue != nil {
		return s.checkQueueAuthorityLocked(ctx, tx, workflowID, f, managed, d)
	}
	if !s.dur.mp {
		return nil // single-process: no fencing.
	}
	if f.bound { // a drive's write: every condition it was bound to must still hold (see driveFence)
		if n := len(f.conds); n > 0 && f.conds[n-1].id != workflowID {
			return fmt.Errorf("%w: a write of %q under the fence of the drive of %q", ErrValidation, workflowID, f.conds[n-1].id)
		}
		if err := s.checkLiveCondsLocked(ctx, tx, f.conds); err != nil {
			return f.latchOnFail(err)
		}
		if f.token == 0 {
			return nil // a drive holding no claim has no lease to renew
		}
		// Renew-on-checkpoint (DEC-M16-D4) under the drive's own claim; ancestors' leases are their drives' to renew.
		if f.guard != nil {
			expiry, err := s.checkedExpiry(s.clock.Now())
			if err != nil {
				return f.guard.lose(fmt.Errorf("%w: %w", errLeaseUncertain, err))
			}
			res, err := tx.ExecContext(ctx, `UPDATE leases SET expiry = ?, lease_rev = lease_rev + 1 WHERE workflow_id = ? AND fencing_token = ? AND owner_id = ?`, expiry, workflowID, f.token, f.guard.owner)
			if err != nil {
				return err
			}
			n, err := res.RowsAffected()
			if err != nil {
				return f.guard.lose(errLeaseUncertain)
			}
			if n != 1 {
				return f.guard.lose(f.guard.refusedGrant(tx))
			}
			return nil
		}
		_, err := tx.ExecContext(ctx,
			`UPDATE leases SET expiry = ?, lease_rev = lease_rev + 1 WHERE workflow_id = ? AND fencing_token = ?`,
			s.leaseExpiryNanos(), workflowID, f.token)
		return err
	}
	held := s.heldTokenLocked(workflowID)
	if held == 0 {
		return nil // this process holds no claim on this workflow → nothing to fence.
	}
	var (
		current FencingToken
		owner   string
	)
	err = tx.QueryRowContext(ctx, `SELECT fencing_token, owner_id FROM leases WHERE workflow_id = ?`, workflowID).Scan(&current, &owner)
	switch {
	case errors.Is(err, sql.ErrNoRows), err == nil && owner == "":
		// We believe we hold a token but the lease is gone or RELEASED (owner_id=''). Treat as
		// fenced — our claim is no longer authoritative.
		return ErrFencedOut
	case err != nil:
		return err
	case held < current:
		return ErrFencedOut // a re-claim superseded us; this write is a zombie write — reject it.
	}
	// Still current: renew the lease expiry under our token (renew-on-checkpoint, DEC-M16-D4).
	// Expiry is read through the injected clock (liveness). A failure here is surfaced; the write
	// txn will roll back.
	if _, err := tx.ExecContext(ctx,
		`UPDATE leases SET expiry = ?, lease_rev = lease_rev + 1 WHERE workflow_id = ? AND fencing_token = ?`,
		s.leaseExpiryNanos(), workflowID, held,
	); err != nil {
		return err
	}
	return nil
}

// defaultLeaseTTL is the lease duration when none is configured. A placeholder for ph74/ph75
// (the store foundation + claim core); ph76 owns the real production TTL/renewal-cadence policy.
// Modest so a stalled worker's lease lapses in bounded time for the liveness heuristic.
const defaultLeaseTTL = 30 * time.Second

// nowNanos reads "now" through the injected clock (LIVENESS only, DEC-M16-D3).
func (s *SQLiteStore) nowNanos() int64 { return s.clock.Now().UnixNano() }

// leaseExpiryNanos is now + the lease TTL, in unix-nanos. The lease deadline (liveness).
func (s *SQLiteStore) leaseExpiryNanos() int64 { return s.nowNanos() + s.leaseTTL.Nanoseconds() }

// Compile-time assertion that *SQLiteStore satisfies the M16 ClaimStore contract (ph74 defined
// the interface; ph75 implements the policy, so the assertion is now real).
var _ ClaimStore = (*SQLiteStore)(nil)

// claimLocked is the INSERT-or-CAS core of a claim: the read-branch-write on the `leases` row that
// decides the fencing token. It runs INSIDE the caller's txn (no BeginTx/Commit of its own) with the
// caller holding s.mu — so both Claim (its own single-workflow txn) and ClaimNext (a scan+claim+flip
// txn, M17 ph80) call it atomically inside ONE BEGIN IMMEDIATE txn. It does NOT set tokenState (the
// caller does that AFTER a successful Commit, so a rolled-back claim never leaves a stale token).
// Returns ErrClaimLost when the workflow is held by a LIVE lease under a DIFFERENT owner.
func (s *SQLiteStore) claimLocked(ctx context.Context, tx *sql.Tx, workflowID, ownerID string) (FencingToken, error) {
	return s.claimLockedFresh(ctx, tx, workflowID, ownerID, false, false)
}

// claimLockedFresh is claimLocked; with fresh, a same-owner refresh of a live lease ALSO issues a new token (M26 R6): a
// queue claim is a new claim incarnation, so it must fence every earlier one — including another handle, or an earlier
// claim, of the same owner — and a token then names exactly one claim.
//
// ready is the authority of a capable queue claim over a managed ready run (M26 R3d-2a): only such a claim may take a
// managed run's lease, and it bumps the lease's ready_rev with every write; any other claim of a managed run is
// refused (and would be by trg_leases_ready_insert/_update).
func (s *SQLiteStore) claimLockedFresh(ctx context.Context, tx *sql.Tx, workflowID, ownerID string, fresh, ready bool) (FencingToken, error) {
	if err := s.liveLocked(ctx, tx, workflowID, false); err != nil {
		return 0, err
	}
	managed, err := isReadyManaged(ctx, tx, workflowID)
	if err != nil {
		return 0, err
	}
	switch {
	case managed && !ready:
		return 0, readyManagedError("claim", workflowID)
	case ready && !managed:
		return 0, fmt.Errorf("%w: a ready claim of %q, which is not a queued ready run", ErrValidation, workflowID)
	}
	readyBump := boolToInt(ready)
	var (
		curOwner  string
		curExpiry int64
		curToken  FencingToken
	)
	scanErr := tx.QueryRowContext(ctx,
		`SELECT owner_id, expiry, fencing_token FROM leases WHERE workflow_id = ?`, workflowID,
	).Scan(&curOwner, &curExpiry, &curToken)

	wall := s.clock.Now()
	now := wall.UnixNano()
	expiry, err := s.checkedExpiry(wall)
	if err != nil {
		return 0, err
	}
	switch {
	case errors.Is(scanErr, sql.ErrNoRows):
		first, e := s.firstToken(ctx, tx)
		if e != nil {
			return 0, e
		}
		token := FencingToken(first)
		if _, err := tx.ExecContext(ctx,
			`INSERT INTO leases(workflow_id, owner_id, expiry, fencing_token, lease_rev, ready_rev) VALUES (?,?,?,?,1,?)`,
			workflowID, ownerID, expiry, int64(token), readyBump); err != nil {
			return 0, classifyTxErr("claim insert", err)
		}
		return token, nil
	case scanErr != nil:
		return 0, fmt.Errorf("%w: claim read: %w", ErrIO, scanErr)
	case s.retention && (curToken <= 0 || (curToken == math.MaxInt64 && (now >= curExpiry || fresh && curOwner == ownerID))):
		return 0, ErrCorruptData
	case now >= curExpiry:
		// Lease LAPSED → re-claim: bump the token (this is what FENCES the old owner) + take it.
		token := curToken + 1
		if _, err := tx.ExecContext(ctx,
			`UPDATE leases SET owner_id=?, expiry=?, fencing_token=?, lease_rev = lease_rev + 1, ready_rev = ready_rev + ? WHERE workflow_id=?`,
			ownerID, expiry, int64(token), readyBump, workflowID); err != nil {
			return 0, fmt.Errorf("%w: claim reclaim: %w", ErrIO, err)
		}
		return token, nil
	case curOwner == ownerID && fresh:
		token := curToken + 1
		if _, err := tx.ExecContext(ctx,
			`UPDATE leases SET expiry=?, fencing_token=?, lease_rev = lease_rev + 1, ready_rev = ready_rev + ? WHERE workflow_id=?`,
			expiry, int64(token), readyBump, workflowID); err != nil {
			return 0, fmt.Errorf("%w: claim refresh: %w", ErrIO, err)
		}
		return token, nil
	case curOwner == ownerID:
		// LIVE lease held by US (re-entrant) → idempotent: keep the token, refresh expiry.
		if _, err := tx.ExecContext(ctx,
			`UPDATE leases SET expiry=?, lease_rev = lease_rev + 1, ready_rev = ready_rev + ? WHERE workflow_id=?`, expiry, readyBump, workflowID); err != nil {
			return 0, fmt.Errorf("%w: claim refresh: %w", ErrIO, err)
		}
		return curToken, nil
	default:
		// LIVE lease held by ANOTHER owner → do NOT steal it.
		return 0, ErrClaimLost
	}
}

// Claim implements ClaimStore: acquire — or re-claim a lapsed — durable lease for workflowID on
// behalf of ownerID, returning a fresh monotonic FencingToken. The whole read-branch-write is ONE
// BEGIN IMMEDIATE txn (mp DSN), so N contenders SERIALIZE on the write lock and exactly one wins
// (the z4 arbiter — the atomic INSERT-or-CAS, not a read-then-write race). Requires mp mode.
func (s *SQLiteStore) Claim(ctx context.Context, workflowID, ownerID string) (FencingToken, error) {
	if err := s.rawEntry(ctx, workflowID); err != nil {
		return 0, err
	}
	if !s.dur.mp {
		return 0, fmt.Errorf("%w: Claim requires a multi-process store (WithMultiProcess)", ErrValidation)
	}
	if err := validateWorkflowID(workflowID); err != nil {
		return 0, err
	}
	if strings.HasPrefix(workflowID, scheduleLeasePrefix) {
		// The prefix is the schedules' lease namespace (M26 review): claiming it would share a schedule's lease.
		return 0, fmt.Errorf("%w: workflow id %q uses the reserved %q prefix", ErrValidation, workflowID, scheduleLeasePrefix)
	}
	// AUD-003 / P-08: reject an empty ownerID. claimLocked treats equal owner
	// strings as a re-entrant (same-process) re-claim, so two INDEPENDENT stores
	// both claiming with ownerID=="" would each be handed the same live lease and
	// token — collapsing distinct processes onto one owner and defeating fencing.
	// The library cannot prove global uniqueness, but it can reject the single most
	// dangerous invalid value. NewPool/NewSchedulePoller already reject it; the
	// direct Claim path (and thus WithMultiProcessLocker's Locker) did not.
	if ownerID == "" {
		return 0, fmt.Errorf("%w: Claim requires a non-empty ownerID — an empty owner collapses distinct "+
			"processes onto a single lease; supply a stable, process-distinct identity", ErrValidation)
	}
	s.mu.Lock()
	defer s.mu.Unlock()

	tx, err := s.db.BeginTx(ctx, nil) // IMMEDIATE (mp DSN) → the write lock is held across this txn; ctx-cancellable (AUD-034)
	if err != nil {
		// Claim is the BUSIEST cross-process contention point (every worker claims; all serialize on
		// the one write lock). A loser that waits out busy_timeout surfaces SQLITE_BUSY here → classify
		// as ErrBusy (transient, retryable) so a host can retry the claim rather than treat it as fatal
		// (review ph77-F1). No token was set → nothing to unwind.
		return 0, classifyTxErr("claim begin", err)
	}
	committed := false
	defer func() {
		if !committed {
			tx.Rollback() //nolint:errcheck,gosec // best-effort; the real error is already returned
		}
	}()

	// R4a has no ledger-capable drive. Refuse before a reentrant locker
	// can refresh and then release an existing owner's token.
	if bound, err := isAttemptBound(ctx, tx, workflowID); err != nil {
		return 0, err
	} else if bound {
		return 0, attemptBoundError("claim", workflowID)
	}
	if s.retention {
		if err := enrollRoot(ctx, tx, workflowID, "raw"); err != nil {
			return 0, err
		}
	}
	token, err := s.claimLocked(ctx, tx, workflowID, ownerID)
	if err != nil {
		return 0, err
	}

	if err := tx.Commit(); err != nil {
		return 0, classifyTxErr("claim commit", err) // SQLITE_BUSY at commit → ErrBusy (transient); else ErrIO.
	}
	committed = true
	if s.tokenState[workflowID] != token {
		delete(s.claimSeqs, workflowID) // a new token ends the handle's queue claim; a same-token refresh keeps it
	}
	s.tokenState[workflowID] = token // in-process token for the checkpoint CAS (mu held)
	return token, nil
}

// Renew implements ClaimStore: bump the lease expiry under the held token. ErrFencedOut if a
// re-claim superseded it (0 rows matched the token). Liveness; expiry read through the clock.
func (s *SQLiteStore) Renew(workflowID string, token FencingToken) error {
	if err := s.liveEntry(context.Background(), workflowID, true); err != nil {
		return err
	}
	if err := refuseDirect(context.Background(), s.db, workflowID); err != nil {
		return err
	}
	if !s.dur.mp {
		return fmt.Errorf("%w: Renew requires a multi-process store", ErrValidation)
	}
	if err := validateWorkflowID(workflowID); err != nil {
		return err
	}
	ctx := context.Background()
	s.mu.Lock()
	defer s.mu.Unlock()
	if err := s.refuseReadyManagedNow("renew", workflowID); err != nil { // M26 R3d-2a: its queue drive renews it
		return err
	}
	res, err := s.db.ExecContext(ctx,
		`UPDATE leases SET expiry=?, lease_rev = lease_rev + 1 WHERE workflow_id=? AND fencing_token=? AND owner_id<>''`, // a RELEASED lease is never revived
		s.leaseExpiryNanos(), workflowID, int64(token))
	if err != nil {
		// This auto-commit UPDATE acquires the write lock itself; a loser past busy_timeout surfaces
		// SQLITE_BUSY → ErrBusy (transient). A host that keys abort on ErrFencedOut must be able to
		// distinguish a merely-contended renew (retry, keep the live lease) from a hard fault (review
		// ph77-F1). ErrBusy stays errors.Is-distinct from ErrFencedOut.
		return classifyTxErr("renew", err)
	}
	n, err := res.RowsAffected()
	if err != nil {
		return fmt.Errorf("%w: renew rows: %w", ErrIO, err)
	}
	if n == 0 {
		return ErrFencedOut // the token was superseded (re-claim bumped it) → drive must abort.
	}
	return nil
}

// Release implements ClaimStore: give up the lease iff the caller still holds token (best-effort
// clean handoff so a successor need not wait for expiry) + clear this process's tokenState. A
// no-op (already superseded) is fine — the successor already owns a higher token.
//
// The row is EXPIRED, never deleted (M26 review: token monotonicity). Deleting it made the next claim
// restart at token 1, so a stale owner still holding an old token 1 passed every `fencing_token <= held`
// guard against the NEW owner. A released lease keeps its token (an empty owner_id and expiry=0 mark it
// released), so the next claim takes the lapsed path and bumps the token past every earlier holder.
func (s *SQLiteStore) Release(workflowID string, token FencingToken) error {
	if err := s.liveEntry(context.Background(), workflowID, true); err != nil {
		return err
	}
	if err := refuseDirect(context.Background(), s.db, workflowID); err != nil {
		return err
	}
	if !s.dur.mp {
		return fmt.Errorf("%w: Release requires a multi-process store", ErrValidation)
	}
	if err := validateWorkflowID(workflowID); err != nil {
		return err
	}
	ctx := context.Background()
	s.mu.Lock()
	defer s.mu.Unlock()
	if err := s.refuseReadyManagedNow("release", workflowID); err != nil { // M26 R3d-2a: its settlement releases it
		return err
	}
	if _, err := s.db.ExecContext(ctx,
		`UPDATE leases SET owner_id='', expiry=0, lease_rev = lease_rev + 1 WHERE workflow_id=? AND fencing_token=?`, workflowID, int64(token)); err != nil {
		return classifyTxErr("release", err) // SQLITE_BUSY → ErrBusy (transient, retryable); else ErrIO.
	}
	// Forget the cached token ONLY if it is the one released: a delayed Release of an older token must not erase
	// this handle's newer claim (M26 review — it made the new owner's MarkDone a silent no-op).
	if s.tokenState[workflowID] == token {
		delete(s.tokenState, workflowID)
		delete(s.claimSeqs, workflowID)
	}
	return nil
}

// verifyOwnership is checked by a drive before it runs or writes anything (M26 R8). It reports ErrFencedOut when
// this handle holds a claim on workflowID that is no longer current (released, or superseded by a reclaim) — the
// read-only half of checkFencingLocked — and also when this handle holds NO claim while another owner holds the
// lease (live or lapsed: a lapse is not proof of death — reclaim it instead), since an unclaimed drive would
// write around that owner. A single-process store is not fenced.
func (s *SQLiteStore) verifyOwnership(workflowID string) error {
	return s.verifyOwnershipBound(workflowID, driveFence{})
}

// verifyOwnershipBound is verifyOwnership for the claim f a drive is bound to (see driveFence).
func (s *SQLiteStore) verifyOwnershipBound(workflowID string, f driveFence) error {
	if err := s.liveEntry(context.Background(), workflowID, true); err != nil {
		return f.latchOnFail(err)
	}
	// M26 R4a: an id bound since this drive started is refused here, after its load and before any effect. M26 R4d-3:
	// a queued durable drive requires its run's queued binding instead (a direct binding is refused).
	if f.queue != nil && f.queue.durable {
		if err := s.requireQueuedBindingNow(workflowID); err != nil {
			return f.latchOnFail(err)
		}
	} else if err := s.refuseAttemptBoundNow("drive", workflowID); err != nil {
		return err
	}
	if f.queue == nil {
		// M26 R3d-2a: a run its queue may have bound since this drive started (while it built, locked or loaded) is
		// refused here, before any effect — on every path without queue authority: unbound, single-process, a store
		// that embeds this one. A bind after this point is caught by the next journal write's own check.
		if err := s.refuseReadyManagedNow("drive", workflowID); err != nil {
			return err
		}
	}
	if !s.dur.mp {
		return nil
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if f.bound {
		if err := s.checkLiveCondsLocked(context.Background(), s.db, f.conds); err != nil {
			return f.latchOnFail(err)
		}
		if f.queue == nil {
			return nil
		}
		// M26 R3d-2a: a queue drive of a ready run may act only while its claim is the run's current OPEN claim — a
		// claim its drive already settled (its receipt closed, its lease perhaps still held) authorizes nothing.
		managed, err := isReadyManaged(context.Background(), s.db, workflowID)
		if err == nil && !managed {
			err = fmt.Errorf("%w: %q is not a queued ready run", ErrValidation, workflowID)
		}
		if err == nil {
			err = checkExactClaimLocked(context.Background(), s.db, workflowID, f.queue.claim)
		}
		return f.latchOnFail(err)
	}
	held := s.heldTokenLocked(workflowID)
	if held == 0 {
		var owner string
		err := s.db.QueryRowContext(context.Background(),
			`SELECT owner_id FROM leases WHERE workflow_id = ?`, workflowID).Scan(&owner)
		switch {
		case errors.Is(err, sql.ErrNoRows):
			return nil
		case err != nil:
			return classifyTxErr("verify ownership", err)
		case owner != "":
			return fmt.Errorf("%w: workflow %q is claimed by %q; this handle holds no claim", ErrFencedOut, workflowID, owner)
		}
		return nil
	}
	var (
		current FencingToken
		owner   string
	)
	err := s.db.QueryRowContext(context.Background(),
		`SELECT fencing_token, owner_id FROM leases WHERE workflow_id = ?`, workflowID).Scan(&current, &owner)
	switch {
	case errors.Is(err, sql.ErrNoRows), err == nil && owner == "":
		return ErrFencedOut
	case err != nil:
		return classifyTxErr("verify ownership", err)
	case held < current:
		return ErrFencedOut
	}
	return nil
}

// checkedExpiry refuses an unrepresentable wall instant or deadline on a guarded store.
func (s *SQLiteStore) checkedExpiry(now time.Time) (int64, error) {
	expiry := now.Add(s.leaseTTL)
	if s.guardEvery > 0 && (!time.Unix(0, now.UnixNano()).Equal(now) || !time.Unix(0, expiry.UnixNano()).Equal(expiry)) {
		return 0, fmt.Errorf("%w: lease expiry outside unix nanoseconds", ErrValidation)
	}
	return expiry.UnixNano(), nil
}
