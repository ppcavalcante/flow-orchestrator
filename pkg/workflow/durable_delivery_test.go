package workflow

import (
	"context"
	"errors"
	"sync/atomic"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// M26 R4b-3e: combined delivery to a durable run, and the retired-id guard on standalone delivery.

// dvPayload reads the buffered payload of sig in "rw" ("" when absent).
func dvPayload(t *testing.T, s *SQLiteStore, sig string) string {
	t.Helper()
	sigs, err := s.TakeSignals("rw")
	require.NoError(t, err)
	for _, x := range sigs {
		if x.ID == sig {
			p, ok := x.Payload.(string)
			require.True(t, ok, "a string payload")
			return p
		}
	}
	return ""
}

func dvCount(t *testing.T, s *SQLiteStore) int {
	t.Helper()
	var n int
	require.NoError(t, s.db.QueryRow(`SELECT COUNT(*) FROM signals WHERE workflow_id = 'rw'`).Scan(&n))
	return n
}

// dvParked is a durable run parked on an hour-long retry: bound, active, not retiring.
func dvParked(t *testing.T, s *SQLiteStore, max uint32) *Workflow {
	t.Helper()
	p := ddPolicy(max)
	p.InitialDelay, p.MaxDelay = time.Hour, time.Hour
	return ddWorkflow(t, s, p, func(context.Context, *WorkflowData) error { return errors.New("again") }, nil)
}

func TestDurableDelivery_DeliversThenDrives(t *testing.T) {
	s := readySQLite(t)
	var calls atomic.Int32
	w := ddWorkflow(t, s, ddPolicy(2), func(context.Context, *WorkflowData) error { calls.Add(1); return nil }, nil)
	require.NoError(t, w.DeliverAndResume(context.Background(), Signal{ID: "s1", Name: "go", Payload: "p"}))
	assert.EqualValues(t, 1, calls.Load(), "the drive ran")
	assert.Equal(t, "p", dvPayload(t, s, "s1"), "the signal was delivered")
	assert.True(t, drRetired(t, s))
	require.ErrorIs(t, w.DeliverAndResume(context.Background(), Signal{ID: "s2", Name: "go"}), ErrAttemptRunBound)
	assert.Empty(t, dvPayload(t, s, "s2"), "a retired run receives nothing")
}

// A caller with another definition neither adds nor replaces a signal of a bound run.
func TestDurableDelivery_WrongDefinitionReplacesNothing(t *testing.T) {
	s := readySQLite(t)
	w := dvParked(t, s, 2)
	require.ErrorIs(t, w.DeliverAndResume(context.Background(), Signal{ID: "s1", Name: "go", Payload: "orig"}), ErrSuspended)
	other := dvParked(t, s, 3) // another policy: another definition digest
	err := other.DeliverAndResume(context.Background(), Signal{ID: "s1", Name: "go", Payload: "new"})
	require.Error(t, err)
	err = other.DeliverAndResume(context.Background(), Signal{ID: "s9", Name: "go", Payload: "new"})
	require.Error(t, err)
	assert.Equal(t, "orig", dvPayload(t, s, "s1"))
	assert.Equal(t, 1, dvCount(t, s))

	// The mailbox write's own predicate: a stale digest is refused even past the binding check.
	_, auth, err := w.bindDurable()
	require.NoError(t, err)
	stale := *auth
	stale.digest = "another"
	err = s.writeSignal("rw", Signal{ID: "s1", Name: "go"}, `"new"`, deliveryGuard{kind: deliverDurable, auth: &stale})
	require.ErrorIs(t, err, ErrJournalChanged)
	stale = *auth
	stale.generation++
	err = s.writeSignal("rw", Signal{ID: "s1", Name: "go"}, `"new"`, deliveryGuard{kind: deliverDurable, auth: &stale})
	require.ErrorIs(t, err, ErrJournalChanged)
	assert.Equal(t, "orig", dvPayload(t, s, "s1"))
	require.NoError(t, s.writeSignal("rw", Signal{ID: "s1", Name: "go"}, `"new"`, deliveryGuard{kind: deliverDurable, auth: auth}),
		"the exact binding may replace")
	assert.Equal(t, "new", dvPayload(t, s, "s1"))
}

// A work_queue row, marked or not, means a queue drive owns the run's signals.
func TestDurableDelivery_QueuedIDRefused(t *testing.T) {
	s := readySQLite(t)
	w := dvParked(t, s, 2)
	require.ErrorIs(t, w.DeliverAndResume(context.Background(), Signal{ID: "s1", Name: "go", Payload: "orig"}), ErrSuspended)
	_, auth, err := w.bindDurable()
	require.NoError(t, err)
	// An older writer, which does not know the ledger triggers, enqueued the id anyway.
	_, err = s.db.Exec(`DROP TRIGGER trg_attempt_wq_insert_v1`)
	require.NoError(t, err)
	_, err = s.db.Exec(`INSERT INTO work_queue (workflow_id, type, enqueued_at, state, updated_at)
		VALUES ('rw', 't', 1, 'pending', 1)`)
	require.NoError(t, err)
	err = s.writeSignal("rw", Signal{ID: "s1", Name: "go"}, `"new"`, deliveryGuard{kind: deliverDurable, auth: auth})
	require.ErrorIs(t, err, ErrValidation)
	// The public entry binds first (the binding is valid) and still refuses at the mailbox write.
	err = w.DeliverAndResume(context.Background(), Signal{ID: "s1", Name: "go", Payload: "newer"})
	require.ErrorIs(t, err, ErrValidation)
	assert.Equal(t, "orig", dvPayload(t, s, "s1"))
}

func TestDurableDelivery_FullMailbox(t *testing.T) {
	s := readySQLite(t)
	orig := signalMailboxCap
	signalMailboxCap = 2
	t.Cleanup(func() { signalMailboxCap = orig })
	w := dvParked(t, s, 2)
	require.NoError(t, s.DeliverSignal("rw", Signal{ID: "s1", Name: "go", Payload: "one"}))
	require.NoError(t, s.DeliverSignal("rw", Signal{ID: "s2", Name: "go", Payload: "two"}))
	err := w.DeliverAndResume(context.Background(), Signal{ID: "s3", Name: "go", Payload: "three"})
	require.ErrorIs(t, err, ErrValidation)
	assert.Equal(t, 2, dvCount(t, s))
	assert.Equal(t, "one", dvPayload(t, s, "s1"))
	require.ErrorIs(t, w.DeliverAndResume(context.Background(), Signal{ID: "s1", Name: "go", Payload: "uno"}), ErrSuspended,
		"a replacement still fits at the cap")
	assert.Equal(t, "uno", dvPayload(t, s, "s1"))
}

// The run retires between the binding check and the mailbox write: the write itself refuses, for a replacement too.
func TestDurableDelivery_RetiredBetweenCheckAndWrite(t *testing.T) {
	s := readySQLite(t)
	w := ddWorkflow(t, s, ddPolicy(1), func(context.Context, *WorkflowData) error { return nil }, nil)
	require.NoError(t, s.DeliverSignal("rw", Signal{ID: "s1", Name: "go", Payload: "orig"}))
	_, auth, err := w.bindDurable()
	require.NoError(t, err)
	require.NoError(t, w.Execute(context.Background()))
	require.True(t, drRetired(t, s))
	err = s.writeSignal("rw", Signal{ID: "s1", Name: "go"}, `"new"`, deliveryGuard{kind: deliverDurable, auth: auth})
	require.ErrorIs(t, err, ErrAttemptRunBound)
	assert.Equal(t, "orig", dvPayload(t, s, "s1"))
}

// Standalone delivery buffers for an unbound or active run, and refuses a retired one for insert and replacement.
func TestDurableDelivery_StandaloneRetiredRefused(t *testing.T) {
	s := readySQLite(t)
	w := ddWorkflow(t, s, ddPolicy(1), func(context.Context, *WorkflowData) error { return nil }, nil)
	require.NoError(t, s.DeliverSignal("rw", Signal{ID: "s1", Name: "go", Payload: "orig"}), "buffered before any drive")
	require.NoError(t, w.Execute(context.Background()))
	require.True(t, drRetired(t, s))
	require.ErrorIs(t, s.DeliverSignal("rw", Signal{ID: "s1", Name: "go", Payload: "new"}), ErrAttemptRunBound)
	require.ErrorIs(t, w.DeliverSignal(Signal{ID: "s2", Name: "go"}), ErrAttemptRunBound)
	assert.Equal(t, "orig", dvPayload(t, s, "s1"))
	assert.Equal(t, 1, dvCount(t, s))
}

// Unsupported stores are refused before anything is written; queue drives of a durable graph stay refused.
func TestDurableDelivery_UnsupportedStoresRefused(t *testing.T) {
	mp, _ := ledgerStore(t, WithMultiProcess())
	b := readyBuilder()
	b.AddNode("a").WithAction(readyNoop()).WithDurableRetry(ddPolicy(2))
	w := readyWF(t, b, mp)
	require.ErrorIs(t, w.Execute(context.Background()), ErrValidation)
	require.ErrorIs(t, w.DeliverAndResume(context.Background(), Signal{ID: "s1", Name: "go"}), ErrValidation)
	_, err := mp.Load("rw")
	require.ErrorIs(t, err, ErrNotFound)
	assert.Equal(t, 0, dvCount(t, mp))
}
