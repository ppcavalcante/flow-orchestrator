package workflow

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"sync"
	"syscall"
	"time"

	sqlite3lib "modernc.org/sqlite/lib"
)

func enrollRoot(ctx context.Context, q directSQL, id, kind string) error {
	if err := liveID(ctx, q, id); err != nil {
		return err
	}
	// A root is first seen by the serialized enrollment writer. Unlinked
	// deterministic children can still belong to a pre-cutover parent.
	if _, e := q.ExecContext(ctx, `INSERT INTO retention_families(root,generation)
 SELECT ?1,randomblob(16) FROM retention_policy
 WHERE ?1 NOT GLOB 'sub:*' AND ?1 NOT GLOB 'fan:*'
 AND NOT EXISTS(SELECT 1 FROM retention_legacy WHERE id=?1)
 AND NOT EXISTS(SELECT 1 FROM family_members WHERE id=?1)`, id); e != nil {
		return classifyTxErr("retention root", e)
	}
	_, e := q.ExecContext(ctx, `INSERT INTO family_members(id,root,generation,parent,kind,edge,branch)
 SELECT root,root,generation,root,?2,'',-1 FROM retention_families WHERE root=?1 AND member_count=0`, id, kind)
	if e != nil {
		return classifyTxErr("retention root member", e)
	}
	return nil
}

// Record before even a terminal-fast-path lookup. A manual await can also
// be the consumer of a real queued edge. Check that edge's exact address.
func retainChild(ctx context.Context, store WorkflowStore, parent, child, kind, node string, branch int) error {
	s := backingSQLite(store)
	if s == nil || !s.retention {
		return nil
	}
	return s.directImmediate(ctx, child, nil, func(q directDB) error {
		if err := liveID(ctx, q, parent); err != nil {
			return err
		}

		var exists, match, unknown bool
		if e := q.QueryRowContext(ctx, `SELECT
 EXISTS(SELECT 1 FROM family_members WHERE id=?1),
 EXISTS(SELECT 1 FROM family_members c JOIN family_members p ON p.id=?2 AND p.root=c.root AND p.generation=c.generation
 JOIN family_manifest h ON h.id=c.id AND h.root=c.root AND h.generation=c.generation
 AND h.parent=c.parent AND h.kind=c.kind AND h.edge=c.edge AND h.branch=c.branch
 WHERE c.id=?1 AND c.parent=p.id AND c.branch=?5 AND
 ((c.kind=?3 AND c.edge=?4) OR (?3='manual' AND c.kind='queued' AND c.edge=?6))),
 EXISTS(SELECT 1 FROM retention_legacy WHERE id=?1) OR NOT EXISTS(SELECT 1 FROM family_members WHERE id=?2)`,
			child, parent, kind, node, branch, completionSignalName(node)).Scan(&exists, &match, &unknown); e != nil {
			return classifyTxErr("retention ancestry", e)
		}
		if exists {
			if !match {
				return fmt.Errorf("%w: conflicting child membership", ErrValidation)
			}
			return nil
		}
		if !unknown && kind == "queued" {
			return fmt.Errorf("%w: missing queued membership", ErrCorruptData)
		}
		if unknown {
			if _, e := q.ExecContext(ctx, `INSERT INTO retention_legacy VALUES(?) ON CONFLICT DO NOTHING`, child); e != nil {
				return e
			}
			_, e := q.ExecContext(ctx, `UPDATE retention_families SET blocked=1 WHERE root=(SELECT root FROM family_members WHERE id=?)`, parent)
			return e
		}
		return execOneRow(ctx, q, "enroll retention child", `INSERT INTO family_members(id,root,generation,parent,kind,edge,branch)
 SELECT ?,root,generation,id,?,?,? FROM family_members WHERE id=?`, child, kind, node, branch, parent)
	})
}

// Single-process handles share this registry. A dead SP incarnation can
// never authorize an MP takeover of a lease. Only a fresh token can.
var familyHandles sync.Map
var errFamilyPinned = fmt.Errorf("%w: retention family member already pinned", ErrClaimLost)
var errFamilyFinish = errors.New("retention pin cleanup unconfirmed")

type familyPinKey struct{}
type familyPin struct {
	s          *SQLiteStore
	id         string
	generation []byte
	epoch      int64
	revision   int64 // last journal this incarnation confirmed
	finishErr  error
	token      int64
	outcome    string
	guard      *leaseGuard
	owner      string
	dag        *DAG
}

// Claiming lockers have already obtained the grant. The trigger on a
// new token invalidates an abandoned epoch in that same transaction.
func (s *SQLiteStore) pinFamily(ctx context.Context, id string, grant FencingToken) (*familyPin, error) {
	if err := validateWorkflowID(id); err != nil {
		return nil, err
	}
	p := &familyPin{s: s, id: id}
	// Serialize the grant and its local registration. Even a custom locker
	// that admits the same ID twice must not take over a live local pin.
	s.mu.Lock()
	defer s.mu.Unlock()
	err := s.directImmediateLocked(ctx, id, nil, func(q directDB) error {
		if err := enrollRoot(ctx, q, id, "raw"); err != nil {
			return err
		}
		var active, queued bool
		var kind, handle string
		var previousOwner string
		err := q.QueryRowContext(ctx, `SELECT m.generation,m.epoch,m.active,m.kind,EXISTS(SELECT 1 FROM work_queue WHERE workflow_id=m.id),
 coalesce(m.pin_handle,''),coalesce(m.pin_owner,''),coalesce(l.fencing_token,0),coalesce(l.owner_id,'')
 FROM family_members m LEFT JOIN leases l ON m.id=l.workflow_id WHERE m.id=?`, id).Scan(&p.generation, &p.epoch, &active, &kind, &queued, &handle, &previousOwner, &p.token, &p.owner)
		if errors.Is(err, sql.ErrNoRows) {
			_, err = q.ExecContext(ctx, "INSERT INTO retention_legacy VALUES(?) ON CONFLICT DO NOTHING", id)
			return err
		}
		if err != nil {
			return classifyTxErr("read retention pin", err)
		}
		if grant == 0 {
			grant = s.heldTokenLocked(id)
		}
		if grant != 0 && (int64(grant) != p.token || p.owner == "") {
			return ErrFencedOut
		}
		if p.owner != "" && grant == 0 {
			return ErrClaimLost
		}
		if queued || kind == "queue" || kind == "queued" {
			// A host can ClaimNext then execute using the same lease. This is
			// queue work and only the queue settlement can publish its proof.
			var ok bool
			if err = q.QueryRowContext(ctx, `SELECT EXISTS(SELECT 1 FROM dispatch_receipts r JOIN work_queue w ON w.workflow_id=r.workflow_id
 WHERE r.workflow_id=? AND w.state='claimed' AND r.disposition=0 AND r.token=? AND r.owner_id=? AND r.owner_id<>'')`, id, p.token, p.owner).Scan(&ok); err != nil {
				return err
			}
			if !ok {
				// Raw execution outside a live dispatch is legal even for
				// pending and settled items. No queue receipt covers this
				// incarnation, so exclude the family before any effect.
				if _, err = q.ExecContext(ctx, "UPDATE retention_families SET blocked=1 WHERE root=(SELECT root FROM family_members WHERE id=?)", id); err != nil {
					return classifyTxErr("exclude unclaimed queue drive", err)
				}
			}
			p.generation = nil
			return nil
		}
		if kind != "raw" && kind != "manual" && kind != "inline" && kind != "fan" {
			return fmt.Errorf("%w: not a direct member", ErrValidation)
		}
		if active {
			if handle == s.familyHandle {
				// No local entry means the grant was never returned or its
				// caller finished. Replace the exact stored epoch below.
				if s.familyPins[id] != nil {
					return errFamilyPinned
				}
			} else if _, live := familyHandles.Load(handle); live || previousOwner != "" || s.dur.mp {
				return errFamilyPinned
			}
		}
		// An inline child may have no lease of its own. Its positive
		// inherited grant fences this pin as well as the child's writes.
		source, authority := id, p.token
		if p.owner == "" && s.dur.mp {
			for _, c := range inheritedConds(ctx, s) {
				if c.unowned {
					continue
				}
				if err = s.checkLiveCondsLocked(ctx, q, []fenceCond{c}); err != nil {
					return err
				}
				source, authority = c.id, int64(c.token)
				if err = q.QueryRowContext(ctx, "SELECT owner_id FROM leases WHERE workflow_id=?", source).Scan(&p.owner); err != nil {
					return err
				}
				break
			}
		}
		p.revision, err = readJournalRev(ctx, q, id)
		if err != nil {
			return err
		}
		p.epoch++
		return execOneRow(ctx, q, "pin retention member", `UPDATE family_members SET epoch=?,active=1,pin_handle=?,pin_owner=?,pin_token=?,pin_source=?,pin_grant=?
 WHERE id=? AND generation=? AND epoch=?`, p.epoch, s.familyHandle, p.owner, p.token, source, authority, id, p.generation, p.epoch-1)
	}, false)
	if err != nil && !errors.Is(err, errFullTxCleanup) {
		return nil, err
	}
	if p.generation == nil {
		return nil, nil //nolint:nilnil // queue authority or ineligible
	}
	if s.familyPins == nil {
		s.familyPins = make(map[string]*familyPin)
	}
	s.familyPins[id] = p
	return p, nil
}

func (p *familyPin) check(ctx context.Context, q rowQuerier, id string) error {
	var ok bool
	if err := q.QueryRowContext(ctx, `SELECT EXISTS(SELECT 1 FROM family_members m LEFT JOIN leases l ON l.workflow_id=m.id LEFT JOIN leases g ON g.workflow_id=m.pin_source
 WHERE m.id=? AND generation=? AND active=1 AND epoch=? AND pin_handle=? AND pin_token=? AND pin_owner=?
 AND coalesce(l.fencing_token,0)=pin_token AND coalesce(g.owner_id,'')=pin_owner AND coalesce(g.fencing_token,0)=pin_grant)`, id, p.generation, p.epoch, p.s.familyHandle, p.token, p.owner).Scan(&ok); err != nil {
		return classifyTxErr("verify retention epoch", err)
	}
	if !ok || id != p.id {
		return ErrFencedOut
	}
	return nil
}

// Operator-only recovery after externally draining the observed owner.
// Never infer quiescence from a timestamp. Clearing cannot publish proof.
func (s *SQLiteStore) unpinFamily(ctx context.Context, id string, generation []byte, epoch int64) error {
	return s.directImmediate(ctx, id, nil, func(q directDB) error {
		return clearFamilyPin(ctx, q, id, generation, epoch)
	})
}

func clearFamilyPin(ctx context.Context, q directSQL, id string, generation []byte, epoch int64) error {
	res, err := q.ExecContext(ctx, `UPDATE family_members SET active=0,pin_handle=NULL,pin_owner=NULL,pin_token=NULL,pin_source=NULL,pin_grant=NULL
 WHERE id=? AND generation=? AND epoch=? AND active=1`, id, generation, epoch)
	if err != nil {
		return classifyTxErr("release retention pin", err)
	}
	n, err := res.RowsAffected()
	if err != nil {
		return err
	}
	if n != 1 {
		return ErrFencedOut
	}
	return nil
}

// A failed commit may already have cleared this epoch. Never replay it
// as an ordinary busy error or retry an arbitrary ErrIO (e.g. READONLY).
func retryFamilyFinish(err error) bool {
	if errors.Is(err, errDirectCommit) || errors.Is(err, errFullTxCleanup) {
		return false
	}
	var code interface{ Code() int }
	if errors.As(err, &code) {
		n := code.Code()
		return n&255 == sqlite3lib.SQLITE_BUSY || n == sqlite3lib.SQLITE_FULL || n == sqlite3lib.SQLITE_IOERR_BLOCKED
	}
	return errors.Is(err, ErrBusy) || errors.Is(err, syscall.EINTR) ||
		errors.Is(err, syscall.EAGAIN) || errors.Is(err, syscall.ENOSPC)
}

func (p *familyPin) writer(ctx context.Context, fn func(directDB) error) error {
	// Waiting behind another drive on this handle is normal serialization.
	// Only a failed database operation spends a retry.
	p.s.mu.Lock()
	defer p.s.mu.Unlock()
	return p.s.directImmediateLocked(ctx, p.id, nil, fn, true)
}

const familyFinishAttempts = 5

func (p *familyPin) clear(ctx context.Context) error {
	// An interrupted drive gets one ordinary cleanup attempt. Do not
	// back off or retry beyond the original context.
	first := ctx
	if ctx.Err() != nil {
		first = context.WithoutCancel(ctx)
	}
	for i := 0; ; i++ {
		err := p.writer(first, func(q directDB) error {
			return clearFamilyPin(first, q, p.id, p.generation, p.epoch)
		})
		if err == nil || errors.Is(err, errFullTxCleanup) || errors.Is(err, ErrFencedOut) {
			return err
		}
		if first.Err() != nil {
			return fmt.Errorf("%w: %w", errFamilyFinish, first.Err())
		}
		if i+1 == familyFinishAttempts || !retryFamilyFinish(err) {
			return fmt.Errorf("%w: %w", errFamilyFinish, err)
		}
		select {
		case <-ctx.Done():
			return fmt.Errorf("%w: %w", errFamilyFinish, ctx.Err())
		case <-time.After((10 * time.Millisecond) << i):
		}
		first = ctx
	}
}

// Clear before unlocking, even on a nonterminal exit. Only then can a
// released lease be evidence. A successor in the meantime owns its epoch
// and cannot change the prior execution's result.
func (p *familyPin) finish(ctx context.Context, release func()) error {
	err := func() error {
		defer release()
		e := p.clear(ctx)
		// All calls have drained. A failed clear leaves the durable pin
		// protective against other handles, but this handle can recover.
		// A stale finisher must not unregister a successor.
		p.s.mu.Lock()
		if p.s.familyPins[p.id] == p {
			delete(p.s.familyPins, p.id)
		}
		p.s.mu.Unlock()
		return e
	}()
	if err != nil || p.outcome == "" || ctx.Err() != nil || (p.guard != nil && p.guard.st.Load().phase == guardLost) {
		return err
	}
	// Publication is optional and has a separate transaction. Failure
	// leaves no candidate and never undoes or retries the engine exit.
	_ = p.writer(ctx, func(q directDB) error { //nolint:errcheck // optional publication only
		rev, err := readJournalRev(ctx, q, p.id)
		if err != nil || rev == 0 || rev != p.revision {
			return err
		}
		return publishMember(ctx, q, p.id, terminalProof{store: p.s, authority: "raw", outcome: p.outcome, epoch: p.epoch, token: p.token, rollback: p.outcome == "rollback", dag: p.dag}, p.s.clock.Now())
	})
	return nil
}

func activeFamily(ctx context.Context, w *Workflow) *familyPin {
	s, ok := w.Store.(*SQLiteStore)
	if !ok || s == nil || !s.retention {
		return nil
	}
	p, ok := ctx.Value(familyPinKey{}).(*familyPin)
	if !ok || p == nil || p.s != s || p.id != w.WorkflowID {
		return nil
	}
	return p
}
