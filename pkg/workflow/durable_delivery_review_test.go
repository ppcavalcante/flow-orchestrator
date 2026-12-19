package workflow

import (
	"context"
	"testing"

	"github.com/stretchr/testify/require"
)

// Two distinct run IDs can have identical definitions and binding generations.
func TestReviewR4b3e_AuthorityForAnotherID(t *testing.T) {
	s := readySQLite(t)
	a := dvParked(t, s, 2).WithWorkflowID("first-run")
	b := dvParked(t, s, 2)
	_, first, err := a.bindDurable()
	require.NoError(t, err)
	_, second, err := b.bindDurable()
	require.NoError(t, err)
	require.Equal(t, first.generation, second.generation)
	require.Equal(t, first.digest, second.digest)
	require.NotEqual(t, first.id, second.id)
	require.NoError(t, s.DeliverSignal("rw", Signal{ID: "old", Name: "go", Payload: "orig"}))
	for _, sigID := range []string{"old", "new"} {
		err = s.writeSignal("rw", Signal{ID: sigID, Name: "go"}, `"other"`, deliveryGuard{kind: deliverDurable, auth: first})
		require.ErrorIs(t, err, ErrJournalChanged, "signal %s", sigID)
	}
	require.Equal(t, "orig", dvPayload(t, s, "old"))
	require.Equal(t, 1, dvCount(t, s))
}

func TestReviewR4b3e_SignalWait(t *testing.T) {
	s := readySQLite(t)
	b := readyBuilder()
	b.AddWaitForSignal("s", "go")
	b.AddNode("after").DependsOn("s").WithAction(readyNoop()).WithDurableRetry(ddPolicy(2))
	w := readyWF(t, b, s)
	require.ErrorIs(t, w.Execute(context.Background()), ErrSuspended)
	require.NoError(t, w.DeliverAndResume(context.Background(), Signal{ID: "sig", Name: "go", Payload: "p"}))
	require.Zero(t, dvCount(t, s))
	d, err := s.Load("rw")
	require.NoError(t, err)
	out, ok := d.GetOutput("s")
	require.True(t, ok)
	require.Equal(t, "p", out)
	require.Equal(t, Completed, readyStatus(t, s, "after"))
	require.Equal(t, []AttemptKind{AttemptStarted, AttemptSucceeded}, ddEvents(t, s, "after"))
	require.True(t, drRetired(t, s))
}
