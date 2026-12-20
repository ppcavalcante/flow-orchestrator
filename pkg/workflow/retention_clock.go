package workflow

import (
	"bytes"
	"context"
	"crypto/rand"
	"errors"
	"math"
	"sync"
	"time"
)

var errRetentionClock = errors.New("retention requires a trusted clock attestation")

// Go monotonic readings are comparable across handles in one process.
// Never compare one process's elapsed time with another process's origin.
type retentionOrigin struct {
	id    [16]byte
	start time.Time
}

var processClock = sync.OnceValue(func() retentionOrigin {
	o := retentionOrigin{start: SystemClock().Now()}
	rand.Read(o.id[:])
	return o
})

type retentionTime struct {
	instance                                            string
	epoch, policy, confirmed, minimum, now, upper, wall int64
	foreign                                             bool
}

func retentionUnix(t time.Time) (int64, bool) {
	n := t.UnixNano()
	return n, n > 0 && time.Unix(0, n).Equal(t)
}

// confirmClock is a trusted external attestation, never called by a poll.
// Invalidate old scans, keeping verified terminal dates across epochs.
// The caller supplies independent UTC, not the suspect clock sample.
func (s *SQLiteStore) confirmClock(ctx context.Context, at time.Time) error {
	n, ok := retentionUnix(at)
	if !s.retention || !ok {
		return ErrValidation
	}
	return s.directImmediate(ctx, "", nil, func(q directDB) error {
		var step int64
		if err := q.QueryRowContext(ctx, "SELECT step_ns FROM retention_policy WHERE singleton=1").Scan(&step); err != nil {
			return err
		}
		wall, valid := retentionUnix(s.clock.Now())
		// Both readings are positive, so their difference is representable.
		// Refusing an unusable attestation preserves the previous trust state.
		if !valid || n-wall > step || wall-n > step {
			return ErrValidation
		}
		o := processClock()
		base := s.monoNow().Sub(o.start)
		if base == time.Duration(math.MaxInt64) || base == time.Duration(math.MinInt64) {
			return ErrValidation
		}
		return execOneRow(ctx, q, "attest retention clock", `UPDATE retention_clock SET epoch=epoch+1,confirmed=?1,high=?5,
 process=?2,base=?3,suspended=0 WHERE singleton=1 AND epoch<?4`, n, o.id[:], base, int64(math.MaxInt64), wall)
	})
}

// Compare against a fixed baseline, not just against the preceding
// observation. Use the lower estimate for N and the upper one for T.
func (s *SQLiteStore) retentionTime(ctx context.Context, q rowQuerier) (retentionTime, error) {
	var c retentionTime
	var high, base, step int64
	var proc []byte
	var suspended bool
	if err := q.QueryRowContext(ctx, `SELECT hex(instance),epoch,confirmed,high,process,base,suspended,rev,max(min_ns,receipt_ns),step_ns
 FROM retention_clock CROSS JOIN retention_policy`).Scan(&c.instance, &c.epoch, &c.confirmed, &high, &proc, &base, &suspended, &c.policy, &c.minimum, &step); err != nil {
		return c, err
	}
	o := processClock()
	c.foreign = !bytes.Equal(proc, o.id[:])
	n, ok := retentionUnix(s.clock.Now())
	elapsed := int64(s.monoNow().Sub(o.start))
	if !ok || suspended || c.foreign || c.epoch <= 0 || c.confirmed <= 0 || n < high || high <= 0 || c.confirmed-high > step || elapsed < base || elapsed == math.MaxInt64 {
		return c, errRetentionClock
	}
	d := elapsed - base
	if d < 0 || c.confirmed > math.MaxInt64-d {
		return c, errRetentionClock
	}
	projected := c.confirmed + d
	c.wall = n
	c.upper = max(n, projected)
	c.now = n
	if projected < n {
		c.now = projected
	}
	if c.upper-c.now > step {
		return c, errRetentionClock
	}
	return c, nil
}

func (c retentionTime) persist(ctx context.Context, q directSQL, bad bool) error {
	return execOneRow(ctx, q, "retention clock observation", `UPDATE retention_clock SET suspended=?1,
 high=CASE WHEN ?1 THEN high ELSE ?2 END WHERE singleton=1 AND epoch=?3`, bad, c.wall, c.epoch)
}

// A foreign publishing process can contribute a proof but cannot date
// it for pruning until the next attestation. A local anomaly suspends all
// writers. Publication is already isolated inside a savepoint.
func (s *SQLiteStore) dateProof(ctx context.Context, q directSQL, at int64) (int64, int64, error) {
	if s == nil {
		return at, 0, nil
	}
	c, err := s.retentionTime(ctx, q)
	if errors.Is(err, errRetentionClock) {
		if !c.foreign {
			err = c.persist(ctx, q, true)
		} else {
			err = nil
		}
		// Never bind a promise to an untrusted wall sample. This positive
		// placeholder sorts before any usable later attestation. The stamp
		// keeps the proof undated until a trusted writer observes the family.
		return 1, -c.epoch, err
	}
	if err != nil {
		return 0, 0, err
	}
	return max(at, c.upper), c.epoch, c.persist(ctx, q, false)
}
