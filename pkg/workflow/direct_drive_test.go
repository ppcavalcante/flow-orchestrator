package workflow

import (
	"context"
	"errors"
	"fmt"
	"path/filepath"
	"sync/atomic"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
)

const preparedID = "wf-drive-invoice"

func directTestStore(t *testing.T, path string, opts ...SQLiteOption) *SQLiteStore {
	t.Helper()
	s, err := NewSQLiteStore(path, opts...)
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, s.Close()) })
	return s
}

func TestDirectStorage_Replay(t *testing.T) {
	ctx := context.Background()
	path := filepath.Join(t.TempDir(), "sp.db")
	a := directTestStore(t, path, WithSQLiteDurability(SQLiteBatched(3)))
	b := directTestStore(t, path)
	sig := Signal{ID: "first", Name: "go", Payload: "early"}
	require.NoError(t, a.DeliverSignal(preparedID, sig))
	ref, err := a.prepareDirectDrive(ctx, preparedID)
	require.NoError(t, err)
	require.Positive(t, ref.Generation)
	require.NotZero(t, ref.StoreID)
	again, err := b.prepareDirectDrive(ctx, preparedID)
	require.NoError(t, err)
	require.Equal(t, ref, again)
	st, err := a.driveStatus(ctx, ref)
	require.NoError(t, err)
	require.Equal(t, directPrepared, st.State)
	require.False(t, st.CancelRequested)
	require.NoError(t, b.DeliverSignal(preparedID, sig))
	st, err = b.requestCancel(ctx, ref, 0)
	require.NoError(t, err)
	require.True(t, st.CancelRequested)
	require.Zero(t, st.Reason)
	require.Equal(t, directCancelling, st.State)
	require.EqualValues(t, 3, st.StopTrigger)
	require.False(t, st.Drained)
	dup, err := a.requestCancel(ctx, ref, 321)
	require.NoError(t, err)
	require.Equal(t, st, dup)
	sig.Payload = "replacement"
	require.ErrorIs(t, a.DeliverSignal(preparedID, sig), errDirectDriveBound)
	sig.ID = "new"
	require.ErrorIs(t, a.DeliverSignal(preparedID, sig), errDirectDriveBound)
	mail, err := b.TakeSignals(preparedID)
	require.NoError(t, err)
	require.Len(t, mail, 1)
	require.Equal(t, "early", mail[0].Payload)
	require.ErrorIs(t, b.AckSignals(preparedID, []string{"first"}), errDirectDriveBound)
	require.ErrorIs(t, b.Delete(preparedID), errDirectDriveBound)
	w := &Workflow{WorkflowID: preparedID, Store: b, dag: newDAGForTest("raw")}
	require.ErrorIs(t, w.Execute(ctx), errDirectDriveBound)
	_, err = w.Tick(ctx, time.Now())
	require.ErrorIs(t, err, errDirectDriveBound)
}

func TestDirectStorage_IdentityAndPaging(t *testing.T) {
	ctx := context.Background()
	path := filepath.Join(t.TempDir(), "shared.db")
	a := directTestStore(t, path, WithMultiProcess())
	b := directTestStore(t, path, WithMultiProcess())
	for _, id := range []string{"", "x", "WF-drive-x", directPrefix, directPrefix + "bad\x00", directPrefix + "\xff", "wf-drive-x/y"} {
		_, err := a.prepareDirectDrive(ctx, id)
		require.ErrorIs(t, err, ErrValidation)
	}
	type result struct {
		ref driveRef
		err error
	}
	start := make(chan struct{})
	ch := make(chan result, 2)
	for suffix, s := range map[string]*SQLiteStore{"a": a, "b": b} {
		go func() { <-start; r, e := s.prepareDirectDrive(ctx, preparedID+suffix); ch <- result{r, e} }()
	}
	close(start)
	x, y := <-ch, <-ch
	require.NoError(t, x.err)
	require.NoError(t, y.err)
	require.Equal(t, x.ref.StoreID, y.ref.StoreID)
	require.NotEqual(t, x.ref.Generation, y.ref.Generation)
	page, err := b.listDrives(ctx, "", 1)
	require.NoError(t, err)
	require.Len(t, page, 1)
	require.Equal(t, preparedID+"a", page[0].Ref.WorkflowID)
	page, err = b.listDrives(ctx, page[0].Ref.WorkflowID, 1)
	require.NoError(t, err)
	require.Len(t, page, 1)
	require.Equal(t, preparedID+"b", page[0].Ref.WorkflowID)
	_, err = b.listDrives(ctx, "", 0)
	require.ErrorIs(t, err, ErrValidation)
	other := directTestStore(t, filepath.Join(t.TempDir(), "other.db"))
	r, err := other.prepareDirectDrive(ctx, x.ref.WorkflowID)
	require.NoError(t, err)
	require.NotEqual(t, r.StoreID, x.ref.StoreID)
	stale := x.ref
	stale.StoreID = r.StoreID
	_, err = b.requestCancel(ctx, stale, 7)
	require.ErrorIs(t, err, ErrDriveStoreMismatch)
	stale = x.ref
	stale.WorkflowID = preparedID + "missing"
	_, err = b.driveStatus(ctx, stale)
	require.ErrorIs(t, err, ErrDriveRefStale)
	stale = x.ref
	stale.Generation = y.ref.Generation
	_, err = b.driveStatus(ctx, stale)
	require.ErrorIs(t, err, errDriveRefStale)
	stale.Generation = 1 << 63
	_, err = b.requestCancel(ctx, stale, 8)
	require.ErrorIs(t, err, errDriveRefStale)
	st, err := a.driveStatus(ctx, x.ref)
	require.NoError(t, err)
	require.False(t, st.CancelRequested)
	again, err := directTestStore(t, path, WithMultiProcess()).prepareDirectDrive(ctx, x.ref.WorkflowID)
	require.NoError(t, err)
	require.Equal(t, x.ref, again)
}

func TestDirectStorage_RawWinsBeforeAction(t *testing.T) {
	ctx := context.Background()
	for _, mp := range []bool{false, true} {
		var opts []SQLiteOption
		if mp {
			opts = append(opts, WithMultiProcess())
		}
		path := filepath.Join(t.TempDir(), "raw.db")
		a, b := directTestStore(t, path, opts...), directTestStore(t, path, opts...)
		var attempts atomic.Int32
		build := NewWorkflowBuilder().WithStore(a).WithWorkflowID(preparedID)
		build.AddNode("a").WithAction(ActionFunc(func(context.Context, *WorkflowData) error {
			attempts.Add(1)
			_, err := b.prepareDirectDrive(ctx, preparedID)
			if !errors.Is(err, ErrValidation) {
				return fmt.Errorf("Prepare overtook raw start: %v", err)
			}
			return nil
		}))
		w, err := FromBuilder(build)
		require.NoError(t, err)
		require.NoError(t, w.Execute(ctx))
		require.EqualValues(t, 1, attempts.Load())
		require.NoError(t, a.Delete(preparedID))
		_, err = b.prepareDirectDrive(ctx, preparedID)
		require.ErrorIs(t, err, ErrValidation)
		kind, err := directKind(ctx, b.db, preparedID)
		require.NoError(t, err)
		require.Equal(t, 1, kind)
	}
}

// No DB or locker is available. The branch for an ordinary ID must not
// even try to consult storage. The existing det-tax tests cover whole drives.
func TestDirectStorage_OrdinaryCost(t *testing.T) {
	if raceEnabled {
		t.Skip("allocation check requires an uninstrumented build")
	}
	ctx := context.Background()
	s := &SQLiteStore{}
	w := &Workflow{WorkflowID: "ordinary", Store: s}
	require.Zero(t, testing.AllocsPerRun(100, func() {
		if w.reserveRawStart(ctx) != nil || refuseDirect(ctx, s.db, w.WorkflowID) != nil {
			panic("ordinary id rejected")
		}
	}))
}

type directWrapped struct{ *SQLiteStore }
type directMarshalTrap struct{}

func (directMarshalTrap) MarshalJSON() ([]byte, error) { panic("raw payload marshaled") }

func TestDirectStorage_PrepareWins(t *testing.T) {
	ctx := context.Background()
	s := directTestStore(t, filepath.Join(t.TempDir(), "queue.db"), WithMultiProcess())
	id := preparedID
	_, err := s.prepareDirectDrive(ctx, id)
	require.NoError(t, err)
	w := &Workflow{WorkflowID: id, Store: directWrapped{s}, dag: newDAGForTest("raw")}
	denied := func(err error) { t.Helper(); require.ErrorIs(t, err, errDirectDriveBound) }
	denied(w.Execute(ctx))
	ready := readyBuilder().WithWorkflowID(id)
	ready.AddNode("a").WithAction(readyNoop())
	denied(readyWF(t, ready, s).ExecuteResumable(ctx))
	denied(w.DeliverAndResume(ctx, Signal{Name: "in", ID: "one", Payload: directMarshalTrap{}}))
	sp := directTestStore(t, filepath.Join(t.TempDir(), "sp.db"))
	_, err = sp.prepareDirectDrive(ctx, id)
	require.NoError(t, err)
	b := readyBuilder().WithWorkflowID(id)
	b.AddNode("a").WithAction(readyNoop()).WithDurableRetry(ddPolicy(2))
	_, err = readyWF(t, b, sp).RepairDeferred(ctx)
	denied(err)
	d := NewWorkflowData(id)
	denied(s.Save(d))
	denied(s.saveIfIdentity(d, 0))
	denied(s.SaveCheckpoint(d))
	denied(s.SaveDeltaCheckpoint(ChangeSet{}, d))
	denied(s.Delete(id))
	denied(s.AckSignals(id, nil))
	_, err = s.Claim(ctx, id, "owner")
	denied(err)
	denied(s.Renew(id, 1))
	denied(s.Release(id, 1))
	_, err = s.Enqueue(id, "job", nil)
	denied(err)
	_, err = s.EnqueueForHost(id, "job", nil, "h")
	denied(err)
	_, err = s.EnqueueSubWorkflow(id, "job", nil, "p", "sig", 1)
	denied(err)
	_, err = s.EnqueueSubWorkflow("child", "job", nil, id, "sig", 1)
	denied(err)
	_, err = s.ClaimSpecific("a", id)
	denied(err)
	_, err = s.ClaimSpecificForHost("a", "h", id)
	denied(err)
	_, err = RunSpecific(ctx, s, NewRegistry(), "a", id)
	denied(err)
	_, err = RunSpecificForHost(ctx, s, NewRegistry(), "a", "h", id)
	denied(err)
	_, err = s.MarkDone(id)
	denied(err)
	_, err = s.MarkFailed(id)
	denied(err)
	_, err = s.MarkForRetry(id, 3)
	denied(err)
	_, err = s.CancelPending(id)
	denied(err)
	_, err = s.CancelRunning(id)
	denied(err)
	_, err = s.RequestAttemptResolution(ctx, id, "n", 1, ResolveFailed, "k")
	denied(err)
	a := Admission{RequestID: "r", WorkflowID: "other", Type: "job", BusinessKey: "key"}
	_, err = s.EnqueueOrJoin(ctx, a)
	require.NoError(t, err)
	a.WorkflowID = id
	_, err = s.EnqueueOrJoin(ctx, a)
	require.ErrorIs(t, err, ErrAdmissionRequestConflict)
	a.RequestID = "join"
	_, err = s.EnqueueOrJoin(ctx, a)
	denied(err)
	sched, err := NewOneshotSchedule(id, "job", time.Now().Add(time.Hour))
	require.NoError(t, err)
	created, err := s.CreateSchedule(sched)
	require.NoError(t, err)
	require.True(t, created)
	var n int
	require.NoError(t, s.db.QueryRow(`SELECT (SELECT COUNT(*) FROM leases WHERE workflow_id=?1)+
 (SELECT COUNT(*) FROM work_queue WHERE workflow_id=?1 OR parent_id=?1)+
 (SELECT COUNT(*) FROM workflows WHERE id=?1)+(SELECT COUNT(*) FROM signals WHERE workflow_id=?1)`, id).Scan(&n))
	require.Zero(t, n)
}

func TestDirectStorage_FreshOnly(t *testing.T) {
	ctx := context.Background()
	s := directTestStore(t, filepath.Join(t.TempDir(), "prior.db"), WithMultiProcess())
	// Isolate each table, including otherwise unreachable orphan history.
	for _, name := range []string{"trg_ready_runs_insert", "trg_node_attempts_insert_v1", "trg_attempt_events_insert_v1", "trg_attempt_resolutions_insert_v1", "trg_workflows_rev_insert"} {
		_, err := s.db.Exec("DROP TRIGGER " + name) //nolint:gosec // test constants
		require.NoError(t, err)
	}
	for name, query := range map[string]string{
		"pin":       `INSERT INTO direct_pin_receipts VALUES (?,1,randomblob(16))`,
		"journal":   `INSERT INTO workflows(id) VALUES (?)`,
		"revision":  `INSERT INTO journal_revs VALUES (?,3)`,
		"node":      `INSERT INTO nodes(workflow_id,node_name,status) VALUES (?,'n','pending')`,
		"data":      `INSERT INTO data_kv(workflow_id,key,kind) VALUES (?,'k',1)`,
		"wait":      `INSERT INTO waits VALUES (?,'n',1)`,
		"lease":     `INSERT INTO leases(workflow_id,owner_id,expiry,fencing_token,lease_rev) VALUES (?,'',0,1,1)`,
		"ready":     `INSERT INTO ready_runs(workflow_id,capability,bound_at) VALUES (?,1,1)`,
		"queue":     `INSERT INTO work_queue(workflow_id,type,enqueued_at,state,updated_at) VALUES (?,'job',1,'pending',1)`,
		"parent":    `INSERT INTO work_queue(workflow_id,type,enqueued_at,state,updated_at,parent_id) VALUES ('child','job',1,'pending',1,?)`,
		"attempt":   `INSERT INTO attempt_runs(workflow_id,generation,queued,digest,active,committed_rev,bound_at) VALUES (?,1,0,'d',1,0,1)`,
		"summary":   `INSERT INTO node_attempts(workflow_id,node_name,policy_version,max_attempts,state) VALUES (?,'n','v',2,1)`,
		"event":     `INSERT INTO attempt_events(workflow_id,node_name,attempt,remaining,kind,at) VALUES (?,'n',1,0,1,1)`,
		"request":   `INSERT INTO attempt_resolutions(workflow_id,node_name,attempt,generation,decision,key,requested_at,state) VALUES (?,'n',1,1,1,X'61',1,1)`,
		"receipt":   `INSERT INTO dispatch_receipts(workflow_id,type,owner_id,token,claimed_at) VALUES (?,'job','a',1,1)`,
		"admission": `INSERT INTO admission_receipts VALUES ('r',X'00',?,1,1)`,
		"slot":      `INSERT INTO schedule_decisions VALUES ('s',1,1,1,1,1,?,1,NULL)`,
	} {
		id := directPrefix + name
		_, err := s.db.Exec(query, id)
		require.NoError(t, err, name)
		_, err = s.prepareDirectDrive(ctx, id)
		require.ErrorIs(t, err, ErrValidation, name)
	}
}
