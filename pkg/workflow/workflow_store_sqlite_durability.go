package workflow

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"strconv"
	"strings"
	"time"
)

// SQLite durability modes (M15 ph68). WithDurabilityMode / DurabilityOption are FB-typed
// (func(*FlatBuffersStore)) and CANNOT be reused, so SQLiteStore gets its own option type.
// The mapping to SQLite's actual durability model:
//
//   Strict     → PRAGMA synchronous=FULL + fullfsync=1 (darwin: real F_FULLFSYNC drive
//                flush, the honest power-loss-durable cost). Every checkpoint COMMIT is
//                power-loss-durable-per-level. fsync-bound (measured ≈3.97ms/level on darwin
//                @ WAL+fullfsync=1, deep-1000; hardware-dependent) — the per-level fsync
//                dominates and the O(Δ) write win is HIDDEN behind it.
//   Batched(K) → PRAGMA synchronous=NORMAL + WAL (+ fullfsync=1): commits append to the WAL
//                without a per-commit fsync; an every-Kth wal_checkpoint(TRUNCATE) flushes
//                durably (F_FULLFSYNC on darwin). A crash loses only the WAL frames since the
//                last checkpoint — bounded to ≤K levels. Re-run is idempotent (the M9/M12
//                IdempotencyKey no-double-apply contract). This mode AMORTIZES the fsync cost
//                over K (~K× fewer full fsyncs). NOTE: the deep-durable WALL-CLOCK stays
//                O(N²) in BOTH modes — shadowFromData re-encodes all N nodes/level (the
//                delta-free Checkpointer interface); the O(Δ) win is the DB-WRITE layer, NOT
//                the wall-clock shape. See finding F-M15-P68-1. Do NOT label this O(N).
//
// The suspend/completion durability FLOOR (Sync) is durable in BOTH modes: Strict's Sync is a
// cheap no-op (every commit already F_FULLFSYNC'd); Batched's Sync forces a
// wal_checkpoint(TRUNCATE) F_FULLFSYNC so a parked/completed run is power-loss-durable
// regardless of the batch cadence (both modes set fullfsync=1 — ph68-F1).
//
// PLATFORM NUANCE (honest framing — do NOT overstate): synchronous=FULL is the PORTABLE
// power-loss-durability primitive. On LINUX it uses the platform's fdatasync, which IS
// linux's native power-loss floor — a linux Strict number is honest (just a DIFFERENT,
// hardware-dependent number than darwin's). The macOS quirk is the EXCEPTION: Apple's
// fsync deliberately does NOT flush the drive cache, which is WHY darwin additionally
// needs fullfsync=1 (F_FULLFSYNC) to be power-loss-durable. So: Strict per-level durable
// cost is fsync-bound and platform-dependent — darwin needs F_FULLFSYNC (≈3.97ms/level
// measured, WAL+fullfsync=1, deep-1000); linux's synchronous=FULL fdatasync is its native
// primitive, a different hardware-dependent number. The ONLY actual
// lie to avoid is presenting a darwin fullfsync=0 (OS-cache 0.4-0.9ms) figure as durable
// (the ph65 trap). The Strict/Batched crash-CORRECTNESS is platform-portable (CI-gated on
// linux); only the fullfsync TIMING number is darwin-specific + SUMMARY-reported.

// sqliteDurability is the resolved durability configuration for a SQLiteStore. It also
// carries the M16 multi-process opt-in flag (mp) — the store's construction config, mutated
// by the SQLiteOption functions. (Kept on this struct rather than a parallel one so the
// existing SQLiteOption signature — func(*sqliteDurability) — is unchanged; mp is additive.)
type sqliteDurability struct {
	strict bool // true = synchronous=FULL + fullfsync=1, commit-per-level power-loss-durable
	batchK uint // Batched cadence: force a durable wal_checkpoint(TRUNCATE) every K checkpoints (Strict ⇒ 1)
	mp     bool // M16: multi-process mode — opens the DSN with _txlock=immediate (C1) + enables
	// the fencing-token CAS on the checkpoint write paths. Default false = the M15
	// single-process store, byte-for-byte unchanged.
	// M16 (ph75) LEASE-liveness config (unused unless mp). clock: the injectable clock the
	// lease methods read "now" through (nil → the store default SystemClock; a test FakeClock
	// makes lease-lapse deterministic). leaseTTL: the lease duration (0 → the store default 30s).
	// These govern LIVENESS only — the fencing token (safety) never reads the clock (DEC-M16-D3).
	clock    Clock
	leaseTTL time.Duration
	// M18 (ph86): the optional dispatch-metrics hook (OBS-MET). nil = zero-cost (no counters, no bridge).
	dispatchMetrics *DispatchMetrics
	// M20 (ph98): the optional concurrency caps (CAP-01..05). nil/zero-value = UNBOUNDED — ClaimNext's cap
	// gate is a no-op → the M17 hot path is byte-behavior-unchanged (CAP-05). Set via WithCaps; resolved
	// into the store's immutable `caps` field at construction (never mutated after → read-only inside the
	// ClaimNext IMMEDIATE txn under the already-held s.mu, no new lock — the fenced-derived-state trap avoided
	// by construction: the arbiter is the row-COUNT in-txn, this is just static config).
	caps Caps
	// driverName overrides the "sqlite" database/sql driver name at open (TEST-ONLY, unexported —
	// default "" → the real modernc "sqlite" driver, production byte-unchanged). A fault-injecting
	// test driver registers itself under a distinct name and sets this via withSQLiteDriverName so
	// the store's error branches (Exec/Query/Commit failures, fsync failure) can be exercised —
	// task #126. Never a production knob: no exported setter reaches it.
	// M26 R5a-1: the lease guard (WithLeaseHeartbeat). guardSet distinguishes an explicit interval (even 0 = TTL/3) from
	// none; resolved and validated at construction (resolveLeaseGuard).
	guardSet   bool
	guardEvery time.Duration
	driverName string
}

// defaultDurability is Strict (the safe default — every checkpoint power-loss-durable),
// matching the ph66/ph67 synchronous=FULL default.
func defaultDurability() sqliteDurability { return sqliteDurability{strict: true, batchK: 1} }

// SQLiteOption configures a SQLiteStore at construction (variadic on NewSQLiteStore).
type SQLiteOption func(*sqliteDurability)

// SQLiteStrict is the default durability mode: synchronous=FULL + fullfsync=1, every
// checkpoint COMMIT power-loss-durable-per-level (darwin: real F_FULLFSYNC). Pass nothing
// for this default, or WithSQLiteDurability(SQLiteStrict()) explicitly.
func SQLiteStrict() SQLiteOption {
	return func(d *sqliteDurability) { d.strict = true; d.batchK = 1 }
}

// SQLiteBatched sets group-commit durability: synchronous=NORMAL + WAL, forcing a durable
// wal_checkpoint(TRUNCATE) every k checkpoints. A power-loss loses ≤k un-checkpointed levels,
// which resume re-runs idempotently (IdempotencyKey). k must be ≥1 (k=1 ≡ Strict-ish, but
// still synchronous=NORMAL). Weakens per-level power-loss durability for ~k× fewer full
// fsyncs on deep durable runs — you must type Batched to opt in.
func SQLiteBatched(k uint) SQLiteOption {
	return func(d *sqliteDurability) {
		if k < 1 {
			k = 1
		}
		d.strict = false
		d.batchK = k
	}
}

// WithSQLiteDurability applies a durability option to NewSQLiteStore. The SQLite analogue
// of the FB WithDurabilityMode (which is FB-typed and cannot be reused).
func WithSQLiteDurability(opt SQLiteOption) SQLiteOption { return opt }

// dsnParams are the DSN parameters of the connection-local settings (see openSQLiteDB), in a fixed order.
func (d sqliteDurability) dsnParams() string {
	sync := "NORMAL"
	if d.strict {
		sync = "FULL"
	}
	p := "_pragma=busy_timeout(5000)&_pragma=synchronous(" + sync + ")&_pragma=fullfsync(1)"
	if d.mp {
		p += "&_txlock=immediate"
	}
	return p
}

// pragmas returns the PRAGMAs that realize the mode. WAL is used in BOTH modes (ph66/ph67
// already use WAL); the mode differs in `synchronous`. fullfsync=1 in BOTH modes: it makes
// EVERY fsync on the connection a real F_FULLFSYNC drive flush on darwin, so both Strict's
// per-commit fsync AND Batched's every-Kth wal_checkpoint(TRUNCATE) boundary are actually
// power-loss-durable (ph68-F1: fullfsync=0 in Batched left the checkpoint boundary + the
// Sync floor OS-cache-only on darwin — the ph65 trap re-walked). synchronous alone gives
// Batched its amortization (skip the per-commit fsync); fullfsync governs WHETHER the fsyncs
// that DO happen flush the drive.
func (d sqliteDurability) pragmas() []string {
	sync := "PRAGMA synchronous=NORMAL" // Batched: fsync amortized to the checkpoint boundary
	if d.strict {
		sync = "PRAGMA synchronous=FULL" // Strict: fsync every commit
	}
	return []string{
		"PRAGMA journal_mode=WAL",
		sync,
		"PRAGMA fullfsync=1", // darwin: real F_FULLFSYNC on every fsync; linux: no-op (see header)
	}
}

// walCheckpointFullLocked is the Batched(K) boundary and the Sync() floor. It runs wal_checkpoint(TRUNCATE) (copies
// every frame into the main database, fsyncs it and truncates the WAL) and reads the result row. A reader that pins
// part of the WAL makes the checkpoint incomplete (busy=1 after busy_timeout), and an incomplete checkpoint does not
// sync the frames it could not copy. Strict commits were each synced already (synchronous=FULL), so only truncation is
// delayed; under Batched the frames are then made durable by fullSyncBarrierLocked. A reader can delay the WAL's
// truncation, never the durability of a commit. Caller holds s.mu.
func (s *SQLiteStore) walCheckpointFullLocked(ctx context.Context) error {
	var busy, frames, done int
	if err := s.db.QueryRowContext(ctx, "PRAGMA wal_checkpoint(TRUNCATE)").Scan(&busy, &frames, &done); err != nil {
		return fmt.Errorf("%w: wal_checkpoint: %w", ErrIO, err)
	}
	if s.dur.strict || (busy == 0 && (frames < 0 || done >= frames)) {
		return nil
	}
	return s.fullSyncBarrierLocked(ctx)
}

// durabilityBarrierHook, when set by a test, runs in every fullSyncBarrierLocked on its connection, after it was set
// to synchronous=FULL and before the write (to count, fail or inspect it).
var durabilityBarrierHook func(conn *sql.Conn) error

// fullSyncBarrierLocked makes every committed WAL frame durable without a checkpoint: it commits one row write on the
// writer connection with synchronous=FULL, so SQLite itself syncs its WAL file at that commit (a whole-file sync, so
// every earlier frame with it), then restores synchronous=NORMAL. Readers cannot block it. Batched only; caller
// holds s.mu with no transaction open.
func (s *SQLiteStore) fullSyncBarrierLocked(ctx context.Context) error {
	conn, err := s.db.Conn(ctx)
	if err != nil {
		return classifyTxErr("durability barrier", err)
	}
	defer conn.Close() //nolint:errcheck // returns the single connection to the pool
	if _, err := conn.ExecContext(ctx, "PRAGMA synchronous=FULL"); err != nil {
		return fmt.Errorf("%w: durability barrier: %w", ErrIO, err)
	}
	// A failed restore leaves the connection at FULL: every later commit is synced, the safe direction.
	defer conn.ExecContext(ctx, "PRAGMA synchronous=NORMAL") //nolint:errcheck // see above
	if h := durabilityBarrierHook; h != nil {
		if err := h(conn); err != nil {
			return fmt.Errorf("%w: durability barrier: %w", ErrIO, err)
		}
	}
	res, err := conn.ExecContext(ctx,
		`INSERT INTO durability_barrier(id, n) VALUES (1, 1) ON CONFLICT(id) DO UPDATE SET n = n + 1`)
	if err != nil {
		return classifyTxErr("durability barrier", err)
	}
	// A transaction that changes nothing commits without writing (or syncing) the WAL: the barrier must change its row.
	if n, _ := res.RowsAffected(); n != 1 { //nolint:errcheck // modernc always returns it
		return fmt.Errorf("%w: the durability barrier write changed %d rows, want 1", ErrCorruptData, n)
	}
	return nil
}

// commitGenLocked identifies the claim generation a commit of id under f is made under: for a bound drive, every lease
// condition it runs under (its own claim or unowned generation, and its in-process ancestors' claims, so a takeover of
// a parent is a new generation for its children too); unbound, the claim this handle holds.
func (s *SQLiteStore) commitGenLocked(id string, f driveFence) string {
	if !f.bound {
		return "h" + strconv.FormatInt(int64(s.heldTokenLocked(id)), 10)
	}
	var b strings.Builder
	for _, c := range f.conds {
		fmt.Fprintf(&b, "%d:%s=%d/%t;", len(c.id), c.id, c.token, c.unowned)
	}
	return b.String()
}

// errCommittedNotDurable marks a full Save that committed but whose durability barrier failed: the state is in the
// journal (a later reader sees it), only its durability is unconfirmed, and the barrier is owed.
var errCommittedNotDurable = errors.New("the save committed but its durability is not confirmed")

// prepareDrive runs before a drive of id executes anything: it pays an owed barrier and passes the drive's baseline
// (see barrierBeforeCommitLocked), so the journal the drive resumes is durable first. A bound drive's conditions are
// checked first, so a drive about to be refused records no baseline.
func (s *SQLiteStore) prepareDrive(id string, f driveFence) error {
	if err := validateWorkflowID(id); err != nil {
		return err
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	ctx := context.Background()
	if err := s.liveLocked(ctx, s.db, id, true); err != nil {
		return err
	}
	if s.dur.strict {
		return nil
	}
	if f.bound {
		if err := s.checkLiveCondsLocked(ctx, s.db, f.conds); err != nil {
			return f.latchOnFail(err)
		}
	}
	// Every drive start passes a barrier: whether another handle wrote the journal since this handle's last baseline
	// cannot be told from a claim generation alone (unclaimed drives share generation 0, and same-owner handles in one
	// process share a live token), so a drive never trusts a cached baseline at its start.
	delete(s.barrierGen, id)
	return s.barrierBeforeCommitLocked(ctx, id, f, true)
}

// barrierBeforeCommitLocked runs before a Batched commit of workflow id under fence f. A barrier that failed is still
// owed: it is paid before any further progress, and a commit that cannot pay it fails without writing. A checkpoint
// (baseline) also passes one when this handle has not yet done so under the commit's claim generation, so every
// ownership transition — a takeover from another handle, or a handle returning after one — confirms the commits it
// inherits instead of adding its own K on top of them. Caller holds mu.
func (s *SQLiteStore) barrierBeforeCommitLocked(ctx context.Context, id string, f driveFence, baseline bool) error {
	if s.dur.strict {
		return nil
	}
	gen := s.commitGenLocked(id, f)
	var rev int64
	newGen := false
	if baseline {
		r, err := readJournalRev(ctx, s.db, id)
		if err != nil {
			return err
		}
		rev = r
		last, seen := s.barrierGen[id]
		own, known := s.ownRev[id]
		newGen = !seen || last != gen || !known || own != rev
	}
	if !s.barrierOwed && !newGen {
		return nil
	}
	if f.bound {
		// A superseded drive learns it here, not after paying a barrier that may fail and hide the takeover (a
		// rollback would then compensate one more level for a workflow it no longer owns).
		if err := s.checkLiveCondsLocked(ctx, s.db, f.conds); err != nil {
			return f.latchOnFail(err)
		}
	}
	s.barrierOwed = true
	if err := s.fullSyncBarrierLocked(ctx); err != nil {
		return err
	}
	s.barrierOwed = false
	if newGen {
		s.barrierGen[id] = gen
		s.ckptCount[id] = 0
		s.ownRev[id] = rev
	}
	return nil
}

// foreignWriteInTxLocked checks, inside a write's transaction and before it writes, that no other handle wrote id
// since this write's baseline: under Batched, that the journal is still at the revision barrierBeforeCommitLocked read
// (ownRev) — else this commit would add to that handle's unconfirmed commits, up to K of them with their barrier not
// yet run; and for a checkpoint (shadow), in every mode, that it is still at baseRev, the revision the shadow it diffs
// against reflects. On a mismatch the shadow is dropped and it returns errForeignWrite: the transaction rolls back
// unwritten and retryForeignWrite starts the write over (a new baseline first, the shadow rebuilt from the rows).
// Caller holds mu.
func (s *SQLiteStore) foreignWriteInTxLocked(ctx context.Context, tx *sql.Tx, id string, baseRev int64, shadow bool) error {
	if s.dur.strict && !shadow {
		return nil
	}
	pre, err := readJournalRev(ctx, tx, id)
	if err != nil {
		return err
	}
	foreign := shadow && pre != baseRev
	if !s.dur.strict {
		if own, known := s.ownRev[id]; !known || pre != own {
			foreign = true
		}
	}
	if foreign {
		delete(s.shadow, id)
		delete(s.shadowRev, id)
		return errForeignWrite
	}
	return nil
}

// cachedShadowLocked returns id's shadow and the revision it reflects, if both are cached. Caller holds mu.
func (s *SQLiteStore) cachedShadowLocked(id string) (*shadowState, int64, bool) {
	sh, ok := s.shadow[id]
	rev, rok := s.shadowRev[id]
	if !ok || sh == nil || !rok {
		return nil, 0, false
	}
	return sh, rev, true
}

// setShadowLocked caches sh as id's shadow at journal revision rev. Caller holds mu.
func (s *SQLiteStore) setShadowLocked(id string, sh *shadowState, rev int64) {
	s.shadow[id] = sh
	s.shadowRev[id] = rev
}

// fullSaveBaselineLocked is a full Save's counterpart of a checkpoint's baseline (Batched): a Save writing over a
// journal another handle wrote since this handle's last baseline (or over an existing journal this handle never wrote)
// confirms those commits first, so it does not land on top of them. A journal still at revision 0 needs none; the
// transaction checks the revision again under its write lock. Caller holds mu.
func (s *SQLiteStore) fullSaveBaselineLocked(ctx context.Context, id string, f driveFence) error {
	if s.dur.strict {
		return nil
	}
	rev, err := readJournalRev(ctx, s.db, id)
	if err != nil {
		return err
	}
	own, known := s.ownRev[id]
	if (known && own != rev) || (!known && rev != 0) {
		delete(s.barrierGen, id) // forces the baseline, which records ownRev
		return s.barrierBeforeCommitLocked(ctx, id, f, true)
	}
	s.ownRev[id] = rev
	return nil
}

var errForeignWrite = errors.New("another handle wrote the workflow during this write")

// foreignWriteAttempts bounds retryForeignWrite: a workflow another handle keeps writing returns ErrJournalChanged
// (an ErrBusy) rather than spin.
const foreignWriteAttempts = 3

// retryForeignWrite runs a Batched checkpoint, starting it over while another handle's write lands between its
// baseline and its transaction (see foreignWriteInTxLocked).
func retryForeignWrite(checkpoint func() error) error {
	for range foreignWriteAttempts {
		if err := checkpoint(); !errors.Is(err, errForeignWrite) {
			return err
		}
	}
	return fmt.Errorf("%w: another handle kept writing it during the checkpoint", ErrJournalChanged)
}

// noteOwnRevLocked records the revision a committed write of this handle left. Caller holds mu.
func (s *SQLiteStore) noteOwnRevLocked(id string, rev int64) {
	if !s.dur.strict {
		s.ownRev[id] = rev
	}
}

// batchBoundaryLocked runs the Batched(K) cadence after a committed checkpoint of workflow id: every Kth commit
// passes the durability barrier. With barrierBeforeCommitLocked, at most K commits are ever unconfirmed. The commit
// already landed: a barrier failure (ErrIO/ErrBusy) stops the drive and stays owed. Strict stores are durable per
// commit. Caller holds mu.
func (s *SQLiteStore) batchBoundaryLocked(ctx context.Context, id string) error {
	if s.dur.strict {
		return nil
	}
	s.ckptCount[id]++
	if s.dur.batchK > 1 && s.ckptCount[id]%s.dur.batchK != 0 {
		return nil
	}
	s.barrierOwed = true
	if err := s.walCheckpointFullLocked(ctx); err != nil {
		return err
	}
	s.barrierOwed = false
	return nil
}

// Sync implements Syncer — the suspend/completion durability FLOOR. It forces the
// workflow's committed-but-un-checkpointed WAL frames durable via wal_checkpoint(TRUNCATE),
// so a parked/completed run is power-loss-durable regardless of the Batched(K) cadence. In
// Strict every commit is already fullfsync-durable, so this is a cheap (idempotent) no-op
// on an empty WAL. workflowID is validated for API symmetry; the checkpoint is DB-wide
// (SQLite's WAL is per-DB, not per-workflow) — flushing it makes THIS workflow durable too.
func (s *SQLiteStore) Sync(workflowID string) error {
	if err := validateWorkflowID(workflowID); err != nil {
		return err
	}
	ctx := context.Background()
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.dur.strict {
		return s.walCheckpointFullLocked(ctx)
	}
	s.barrierOwed = true
	if err := s.walCheckpointFullLocked(ctx); err != nil {
		return err
	}
	s.barrierOwed = false
	return nil
}

// journalWrite executes one journal row write (an INSERT or UPSERT into workflows, nodes, data_kv or waits) inside a
// checkpoint transaction and requires that it changed exactly one row. An upsert changes one row whether it inserts
// or updates, so zero means the write did not happen (a trigger's RAISE(IGNORE), a tampered schema): the checkpoint
// must fail and roll back rather than commit a node's status without its data. The error is classified here (a SQL
// failure is ErrIO, a skipped write ErrCorruptData, which is not retryable); the caller adds only the operation.
func journalWrite(ctx context.Context, tx sqlExecer, query string, args ...any) error {
	res, err := tx.ExecContext(ctx, query, args...)
	if err != nil {
		if strings.Contains(err.Error(), sqlDirectBound) || strings.Contains(err.Error(), sqlReadyMarkerMsg) || strings.Contains(err.Error(), sqlReadyRunManagedMsg) ||
			isAttemptBoundErr(err) {
			return classifyTxErr("journal write", err) // a ready-run guard refused it (M26 R3d-2a): a caller error, not IO
		}
		return fmt.Errorf("%w: %w", ErrIO, err)
	}
	if n, _ := res.RowsAffected(); n != 1 { //nolint:errcheck // modernc always returns it
		return fmt.Errorf("%w: a journal write changed %d rows, want 1", ErrCorruptData, n)
	}
	return nil
}
