// Command 13-prepared-drive cancels a parked order and runs its cleanup.
// Run with go run ./examples/13-prepared-drive.
package main

import (
	"context"
	"errors"
	"fmt"
	"log"
	"os"
	"path/filepath"

	"github.com/ppcavalcante/flow-orchestrator/pkg/workflow"
)

const orderID = "wf-drive-order-42"

func cancelOrder(ctx context.Context, s *workflow.SQLiteStore) (workflow.DriveStatus, error) {
	b := workflow.NewWorkflowBuilder().WithStore(s).WithWorkflowID(orderID).
		WithExecutionMode(workflow.DurableReadyNodes)
	b.AddWaitForSignal("wait", "paid")
	w, err := workflow.FromBuilder(b)
	if err != nil {
		return workflow.DriveStatus{}, err
	}
	ref, err := s.PrepareDrive(ctx, orderID)
	if err != nil {
		return workflow.DriveStatus{}, err
	}
	if _, err = w.ExecuteDrive(ctx, ref); err == nil {
		return workflow.DriveStatus{}, errors.New("expected order to park")
	} else if !errors.Is(err, workflow.ErrSuspended) {
		return workflow.DriveStatus{}, err
	}

	// An operator can record intent even when no driver is running.
	if _, err = s.RequestCancel(ctx, ref, 42); err != nil {
		return workflow.DriveStatus{}, err
	}
	// The host must drive the parked order again to acknowledge drain.
	st, err := w.ExecuteDrive(ctx, ref)
	// Host interruption can also match context.Canceled. Only the stored
	// terminal outcome confirms that the operator cancellation won.
	switch {
	case st.Terminal && st.Outcome == workflow.DriveCancelled:
		if !st.Drained {
			return st, errors.New("order cancelled without confirmed drain")
		}
		return st, nil
	case errors.Is(err, workflow.ErrInterrupted):
		return st, fmt.Errorf("host interrupted, resume the same order: %w", err)
	case err != nil:
		return st, err
	default:
		return st, errors.New("expected a cancelled order")
	}
}

func run() error {
	dir, err := os.MkdirTemp("", "prepared-order-*")
	if err != nil {
		return err
	}
	defer os.RemoveAll(dir) //nolint:errcheck // temporary example database
	store, err := workflow.NewSQLiteStore(filepath.Join(dir, "orders.db"))
	if err != nil {
		return err
	}
	st, err := cancelOrder(context.Background(), store)
	if err = errors.Join(err, store.Close()); err != nil {
		return err
	}
	fmt.Printf("Order cancelled with reason %d and drained in epoch %d\n", st.Reason, st.DrainedEpoch)
	return nil
}

func main() {
	if err := run(); err != nil {
		log.Fatal(err)
	}
}
