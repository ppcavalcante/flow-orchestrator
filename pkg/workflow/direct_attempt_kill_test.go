//go:build unix

package workflow

import (
	"context"
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
)

// Kill this process only in the re-executed child. Do not let a delayed
// SIGKILL cross the boundary under test.
func killPreparedChild() {
	if os.Getenv("PREPARED_KILL_DB") == "" {
		panic("not a prepared child")
	}
	if err := syscall.Kill(os.Getpid(), syscall.SIGKILL); err != nil {
		panic(err)
	}
	time.Sleep(time.Hour)
}

func killPreparedWorkflow(t *testing.T, s *SQLiteStore, edge string, child bool) *Workflow {
	b := readyBuilder().WithWorkflowID(preparedID)
	p := ddPolicy(1)
	if edge == "defer" {
		p = ddPolicy(2)
		p.InitialDelay, p.MaxDelay = time.Hour, time.Hour
	}
	record := func(name string, d *WorkflowData) error {
		f, err := os.OpenFile(s.path+name, os.O_CREATE|os.O_APPEND|os.O_WRONLY, 0600)
		if err != nil {
			return err
		}
		_, err = f.WriteString(IdempotencyKey(d, "a") + "\n")
		return errors.Join(err, f.Close())
	}
	n := b.AddNode("a").WithActionFunc(func(_ context.Context, d *WorkflowData) error {
		if err := record(".effect", d); err != nil {
			return err
		}
		if child {
			switch edge {
			case "effect":
				killPreparedChild()
			case "exhaust", "defer":
				return errors.New("stop")
			}
		}
		return nil
	}).WithDurableRetry(p)
	switch edge {
	case "ack":
		b.AddWaitForSignal("wait", "go").DependsOn("a")
	case "marker", "undo":
		n.WithCompensationFunc(func(_ context.Context, d *WorkflowData) error { return record(".undo", d) })
		b.AddNode("b").WithActionFunc(func(context.Context, *WorkflowData) error { return errors.New("rollback") }).DependsOn("a")
	}
	w := readyWF(t, b, s)
	w.Clock = NewFakeClock(dtEpoch)
	if !child {
		w.Clock = NewFakeClock(dtEpoch.Add(365 * 24 * time.Hour))
	}
	return w
}

func preparedChild(t *testing.T, path, edge, dur string) {
	s := directTestStore(t, path, dkStoreOpts(dkCfg{Dur: dur})...)
	ctx := t.Context()
	ref, err := s.prepareDirectDrive(ctx, preparedID)
	require.NoError(t, err)
	w := killPreparedWorkflow(t, s, edge, true)
	r := directPass(t, w, ref)
	switch edge {
	case "bind":
	case "reserve", "intent":
		_, err = retryReserve(r)
		require.NoError(t, err)
		if edge == "intent" {
			_, err = s.requestCancel(ctx, ref, 1)
			require.NoError(t, err)
		}
	case "ack":
		require.NoError(t, s.DeliverSignal(preparedID, Signal{ID: "first", Name: "go", Payload: "x"}))
		r.data.beginDeltaCapture()
		err = w.executeReady(r.ctx, r.data, func() error { return r.ledger.commit(r.data) }, func(ids []string) error {
			if len(ids) == 1 && ids[0] == "first" {
				killPreparedChild()
			}
			return ErrValidation
		}, r.save, s, &resumableInvocation{w: w}, nil, r.ledger, r)
		t.Fatalf("missed consuming checkpoint %v", err)
	case "marker":
		require.Error(t, r.runForward())
	case "committed":
		_, err = r.finishPass(r.runPass())
		require.NoError(t, err)
	default:
		diag := r.runPass()
		if r.result == 0 {
			t.Fatalf("no exit proof at %s: %v", edge, diag)
		}
	}
	killPreparedChild()
}

func TestPreparedRetry_Kill2Proc(t *testing.T) {
	if testing.Short() {
		t.Skip("real process deaths")
	}
	if path := os.Getenv("PREPARED_KILL_DB"); path != "" {
		preparedChild(t, path, os.Getenv("PR_EDGE"), os.Getenv("PR_DUR"))
		return
	}
	ctx := t.Context()
	for _, dur := range []string{"strict", "batched3"} {
		for _, edge := range []string{"bind", "reserve", "effect", "defer", "intent", "exhaust", "ack", "marker", "undo", "before", "committed"} {
			t.Run(dur+"/"+edge, func(t *testing.T) {
				path := filepath.Join(t.TempDir(), "child.db")
				child, cancel := context.WithTimeout(ctx, 20*time.Second)
				defer cancel()
				cmd := exec.CommandContext(child, os.Args[0], "-test.run=^TestPreparedRetry_Kill2Proc$")
				cmd.Env = append(os.Environ(), "PREPARED_KILL_DB="+path, "PR_EDGE="+edge, "PR_DUR="+dur)
				out, err := cmd.CombinedOutput()
				var exit *exec.ExitError
				require.ErrorAs(t, err, &exit, string(out))
				require.NoError(t, child.Err())
				ws, ok := exit.Sys().(syscall.WaitStatus)
				require.True(t, ok)
				require.Equal(t, syscall.SIGKILL, ws.Signal(), string(out))
				s := directTestStore(t, path, dkStoreOpts(dkCfg{Dur: dur})...)
				ref, err := s.PrepareDrive(ctx, preparedID)
				require.NoError(t, err)
				before, err := s.DriveStatus(ctx, ref)
				require.NoError(t, err)
				require.Equal(t, edge == "committed", before.Terminal)
				require.EqualValues(t, boolToInt(!before.Terminal), pruneCount(t, s, "SELECT active FROM attempt_runs"))
				switch edge {
				case "bind":
					retryEvents(t, s)
				case "reserve", "effect", "intent":
					retryEvents(t, s, AttemptStarted)
				case "defer":
					retryEvents(t, s, AttemptStarted, AttemptRetrying)
				case "exhaust":
					retryEvents(t, s, AttemptStarted, AttemptExhausted)
				case "marker", "undo":
					require.EqualValues(t, 1, pruneCount(t, s, "SELECT rolling_back FROM workflows"))
					require.EqualValues(t, boolToInt(edge == "undo"), pruneCount(t, s, "SELECT count(*) FROM nodes WHERE status='compensated'"))
				case "ack":
					require.EqualValues(t, 1, pruneCount(t, s, "SELECT count(*) FROM signals"))
					require.EqualValues(t, 1, pruneCount(t, s, "SELECT count(*) FROM nodes WHERE node_name='wait' AND status='completed'"))
				default:
					retryEvents(t, s, AttemptStarted, AttemptSucceeded)
				}
				w := killPreparedWorkflow(t, s, edge, false)
				st, e := w.ExecuteDrive(ctx, ref)
				require.Equal(t, !before.Terminal, st.PredecessorUnknown, "%v", e)
				calls := 1
				switch edge {
				case "reserve", "effect":
					require.ErrorIs(t, e, ErrAttemptIndeterminate)
					require.False(t, st.Terminal)
					_, e = s.RequestDriveAttemptResolution(ctx, ref, "a", 1, ResolveFailed, "key")
					require.NoError(t, e)
					st, e = w.ExecuteDrive(ctx, ref)
					require.Error(t, e)
					require.Equal(t, DriveFailed, st.Outcome)
					retryEvents(t, s, AttemptStarted, AttemptInterrupted, AttemptResolved)
					calls = int(boolToInt(edge == "effect"))
				case "intent":
					require.ErrorIs(t, e, context.Canceled)
					require.True(t, st.Drained && st.Indeterminate)
					retryEvents(t, s, AttemptStarted, AttemptInterrupted)
					calls = 0
				case "exhaust", "marker", "undo":
					require.Error(t, e)
					require.Equal(t, DriveFailed, st.Outcome)
					if edge != "exhaust" {
						raw, err := os.ReadFile(path + ".undo")
						require.NoError(t, err)
						require.Equal(t, IdempotencyKey(NewWorkflowData(preparedID), "a")+"\n", string(raw))
					}
				default:
					require.NoError(t, e)
					require.Equal(t, DriveSucceeded, st.Outcome)
					if edge == "defer" {
						calls = 2
						retryEvents(t, s, AttemptStarted, AttemptRetrying, AttemptStarted, AttemptSucceeded)
					}
				}
				require.True(t, st.Terminal)
				require.EqualValues(t, 0, pruneCount(t, s, "SELECT active FROM attempt_runs"))
				effects, e := os.ReadFile(path + ".effect")
				if calls == 0 {
					require.ErrorIs(t, e, os.ErrNotExist)
				} else {
					require.NoError(t, e)
					require.Equal(t, strings.Repeat(IdempotencyKey(NewWorkflowData(preparedID), "a")+"\n", calls), string(effects))
				}
			})
		}
	}
}
