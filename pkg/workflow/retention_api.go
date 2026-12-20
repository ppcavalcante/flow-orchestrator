package workflow

import (
	"context"
	"fmt"
	"time"
)

var (
	// ErrRetiredID means this ID was permanently retired. Use a fresh ID for
	// new work. It matches ErrValidation. A fenced owner may see ErrFencedOut.
	ErrRetiredID = errRetiredID
	// ErrRetentionClock means elapsed time cannot be verified. Obtain an
	// independent UTC reading and call ConfirmClock before restarting.
	ErrRetentionClock = errRetentionClock
	// ErrRetentionDisabled means this store has not opted into retention.
	// It matches ErrValidation.
	ErrRetentionDisabled = fmt.Errorf("%w: retention is not enabled", ErrValidation)
	// ErrPruneCursor means the continuation is invalid or stale. It matches
	// ErrValidation. Restart the sweep with an empty cursor.
	ErrPruneCursor = fmt.Errorf("%w: invalid retention cursor, restart the sweep", ErrValidation)
)

// RetentionPolicy sets the durable minimums for one database. Zero values
// select a 24-hour minimum, matching receipt retention and one hour of skew.
type RetentionPolicy struct {
	// MinRetention cannot be less than 24 hours.
	MinRetention time.Duration
	// ReceiptRetention must cover MinRetention. The longer window protects
	// both the family and its receipts.
	ReceiptRetention time.Duration
	// MaxClockStep bounds cumulative wall-clock skew against the attested
	// monotonic anchor and the difference between ConfirmClock and the
	// store clock. Set 1s through 24h at activation. Zero selects 1h.
	MaxClockStep time.Duration
}

// EnableRetention permanently opts a file-backed SQLite database into
// retention tracking. Stop all workers, drain actions, close every handle in
// its dedicated directory and upgrade all writers first. This operation
// requires Unix directory locking. Reopen and call ConfirmClock afterwards.
// Pre-existing IDs remain ineligible. Repeating the operation can increase
// minimums. Nothing runs automatically. See docs/guides/retention.md.
func EnableRetention(ctx context.Context, path string, policy RetentionPolicy) error {
	_, err := enableRetention(ctx, path, policy)
	return err
}

// ConfirmClock attests an independent UTC instant for this process. It
// invalidates pending sweeps. Verified terminal dates keep their original
// windows. An undated publication waits a full window from the first
// trusted PruneTerminal observation outside a dry run. A reading more
// than MaxClockStep from the wall clock returns ErrValidation and leaves
// the previous trust state unchanged.
// Call it after activation, a maintenance process restart or loss of trust.
// Never automatically confirm a suspect reading from the local clock.
func (s *SQLiteStore) ConfirmClock(ctx context.Context, at time.Time) error {
	if !s.retention {
		return ErrRetentionDisabled
	}
	return s.confirmClock(ctx, at)
}

// PruneOptions describes one bounded page. Keep all options except Cursor
// unchanged until the sweep ends.
type PruneOptions struct {
	// FinishedBefore is exclusive, clamped to trusted now on the first page.
	// It must be a positive, representable Unix nanosecond instant.
	FinishedBefore time.Time
	// ReplayWindow extends the protection of each processed candidate.
	// Zero uses the existing promise. Negative durations are invalid.
	ReplayWindow time.Duration
	// MaxFamilies limits candidates to 1..1000. MaxRows limits SQLite row
	// changes to 6..100000 including metadata, triggers and barriers.
	MaxFamilies, MaxRows int
	// Cursor is empty for a new sweep. Treat continuations as opaque.
	Cursor string
	// DryRun uses a read-only snapshot per candidate and returns estimates.
	DryRun bool
}

// PruneResult reports one page. Examined counts candidates including
// ineligible roots. Families counts retired families. Rows includes
// maintenance. Skipped counts oversized families and corrupt candidates.
// A live obligation or an unelapsed window adds only to Examined. A
// family deferred for page space stays pending.
type PruneResult struct {
	Examined, Families, Rows, Skipped int
	NextCursor                        string
	More                              bool
}

// ReceiptExpiryResult counts candidate winners, individually expired
// receipts and all affected rows. Skipped counts winners that failed
// validation. A large winner can span several pages.
type ReceiptExpiryResult struct {
	Examined, Receipts, Rows, Skipped int
	NextCursor                        string
	More                              bool
}

// PruneTerminal retires proven terminal families, one transaction per
// family. Only explicit calls remove data. Detail and receipts are protected
// through the longest applicable window. Receipts remain until ExpireReceipts.
// When More is true pass NextCursor to the next call. On error the result
// counts confirmed progress only. An earlier cursor can be retried safely
// within its process and clock epoch. A dry-run cursor cannot authorize writes.
func (s *SQLiteStore) PruneTerminal(ctx context.Context, o PruneOptions) (PruneResult, error) {
	p, next, err := s.retentionPage(ctx, o, false)
	return PruneResult{Examined: p.Examined, Families: p.Retired, Rows: p.Rows, Skipped: len(p.Oversized) + len(p.Corrupt), NextCursor: next, More: next != ""}, err
}

// ExpireReceipts removes eligible admission and dispatch receipts after
// family retirement. It has its own cursor and page budgets. Once the replay
// horizon passes, callers must not depend on request deduplication. Retired
// IDs remain unavailable. DryRun and continuation rules match PruneTerminal.
func (s *SQLiteStore) ExpireReceipts(ctx context.Context, o PruneOptions) (ReceiptExpiryResult, error) {
	p, next, err := s.retentionPage(ctx, o, true)
	return ReceiptExpiryResult{Examined: p.Examined, Receipts: p.Expired, Rows: p.Rows, Skipped: len(p.Corrupt), NextCursor: next, More: next != ""}, err
}
