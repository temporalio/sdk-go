package test_test

import (
	"context"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/nexus-rpc/sdk-go/nexus"
	"github.com/stretchr/testify/require"
	commonpb "go.temporal.io/api/common/v1"
	"go.temporal.io/sdk/activity"
	"go.temporal.io/sdk/client"
	"go.temporal.io/sdk/converter"
	"go.temporal.io/sdk/temporalnexus"
	"go.temporal.io/sdk/worker"
	"go.temporal.io/sdk/workflow"
)

func TestNexusCancelBeforeStartThenActivity(t *testing.T) {
	skipOnCloud(t, cloudRequiresLocalServer, "creates a Nexus endpoint")
	ctx, cancel := context.WithTimeout(context.Background(), defaultNexusTestTimeout)
	defer cancel()
	tc := newTestContext(t, ctx)

	w := worker.New(tc.client, tc.taskQueue, worker.Options{})
	w.RegisterWorkflowWithOptions(func(ctx workflow.Context) error {
		cancelCtx, cancel := workflow.WithCancel(ctx)
		future := workflow.NewNexusClient(tc.endpoint, "unused-service").ExecuteOperation(
			cancelCtx, "unused-operation", "input", workflow.NexusOperationOptions{CancellationType: workflow.NexusOperationCancellationTypeTryCancel})
		cancel()
		_ = future.Get(ctx, nil)

		activityCtx := workflow.WithActivityOptions(ctx, workflow.ActivityOptions{StartToCloseTimeout: time.Second})
		return workflow.ExecuteActivity(activityCtx, "control-activity").Get(ctx, nil)
	}, workflow.RegisterOptions{Name: "cancel-nexus-before-activity"})
	w.RegisterWorkflowWithOptions(func(ctx workflow.Context) error {
		cancelCtx, cancel := workflow.WithCancel(ctx)
		future := workflow.NewNexusClient(tc.endpoint, "unused-service").ExecuteOperation(
			cancelCtx, "unused-operation", "input", workflow.NexusOperationOptions{CancellationType: workflow.NexusOperationCancellationTypeTryCancel})
		activityCtx := workflow.WithActivityOptions(ctx, workflow.ActivityOptions{StartToCloseTimeout: time.Second})
		activityFuture := workflow.ExecuteActivity(activityCtx, "control-activity")
		cancel()
		_ = future.Get(ctx, nil)
		return activityFuture.Get(ctx, nil)
	}, workflow.RegisterOptions{Name: "cancel-nexus-after-activity"})
	w.RegisterActivityWithOptions(func(context.Context) error { return nil }, activity.RegisterOptions{Name: "control-activity"})
	require.NoError(t, w.Start())
	t.Cleanup(w.Stop)

	run, err := tc.client.ExecuteWorkflow(ctx, client.StartWorkflowOptions{TaskQueue: tc.taskQueue}, "cancel-nexus-before-activity")
	require.NoError(t, err)
	require.NoError(t, run.Get(ctx, nil))
	run, err = tc.client.ExecuteWorkflow(ctx, client.StartWorkflowOptions{TaskQueue: tc.taskQueue}, "cancel-nexus-after-activity")
	require.NoError(t, err)
	require.NoError(t, run.Get(ctx, nil))
}

func TestNexusCancelBeforeStartDoesNotMisrouteResults(t *testing.T) {
	skipOnCloud(t, cloudRequiresLocalServer, "creates a Nexus endpoint")
	ctx, cancel := context.WithTimeout(context.Background(), defaultNexusTestTimeout)
	defer cancel()
	tc := newTestContext(t, ctx)
	nullStarted := make(chan struct{}, 1)

	service := nexus.NewService("cancel-result-control")
	updateOp := temporalnexus.MustNewTemporalOperation(temporalnexus.TemporalOperationOptions[string, converter.RawValue]{
		Name: "update",
		Start: func(ctx context.Context, nc temporalnexus.NexusClient, workflowID string, _ temporalnexus.StartTemporalOperationOptions) (temporalnexus.TemporalOperationResult[converter.RawValue], error) {
			return temporalnexus.StartUpdateWorkflow[converter.RawValue](ctx, nc, client.UpdateWorkflowOptions{
				WorkflowID: workflowID, UpdateName: "control-update", WaitForStage: client.WorkflowUpdateStageAccepted,
			})
		},
	})
	nullOp := temporalnexus.MustNewTemporalOperation(temporalnexus.TemporalOperationOptions[string, converter.RawValue]{
		Name: "null",
		Start: func(context.Context, temporalnexus.NexusClient, string, temporalnexus.StartTemporalOperationOptions) (temporalnexus.TemporalOperationResult[converter.RawValue], error) {
			select {
			case nullStarted <- struct{}{}:
			default:
			}
			payload, err := converter.GetDefaultDataConverter().ToPayload(nil)
			if err != nil {
				return temporalnexus.TemporalOperationResult[converter.RawValue]{}, err
			}
			return temporalnexus.NewSyncResult(converter.NewRawValue(payload)), nil
		},
	})
	require.NoError(t, service.Register(updateOp))
	require.NoError(t, service.Register(nullOp))

	w := worker.New(tc.client, tc.taskQueue, worker.Options{})
	w.RegisterNexusService(service)
	w.RegisterWorkflowWithOptions(func(ctx workflow.Context) error {
		unblock := workflow.GetSignalChannel(ctx, "unblock-update")
		if err := workflow.SetUpdateHandler(ctx, "control-update", func(ctx workflow.Context) (*commonpb.WorkflowExecution, error) {
			var ignored any
			unblock.Receive(ctx, &ignored)
			return &commonpb.WorkflowExecution{WorkflowId: "expected-id"}, nil
		}); err != nil {
			return err
		}
		return workflow.Await(ctx, func() bool { return false })
	}, workflow.RegisterOptions{Name: "cancel-result-target"})
	w.RegisterWorkflowWithOptions(func(ctx workflow.Context, targetID string) (converter.RawValue, error) {
		cancelCtx, cancel := workflow.WithCancel(ctx)
		canceled := workflow.NewNexusClient(tc.endpoint, service.Name).ExecuteOperation(
			cancelCtx, "null", "", workflow.NexusOperationOptions{CancellationType: workflow.NexusOperationCancellationTypeTryCancel})
		cancel()
		_ = canceled.Get(ctx, nil)

		nc := workflow.NewNexusClient(tc.endpoint, service.Name)
		update := nc.ExecuteOperation(ctx, "update", targetID, workflow.NexusOperationOptions{})
		_ = nc.ExecuteOperation(ctx, "null", "", workflow.NexusOperationOptions{})
		var result converter.RawValue
		err := update.Get(ctx, &result)
		return result, err
	}, workflow.RegisterOptions{Name: "cancel-result-caller"})
	require.NoError(t, w.Start())
	t.Cleanup(w.Stop)

	targetID := "cancel-result-target-" + uuid.NewString()
	_, err := tc.client.ExecuteWorkflow(ctx, client.StartWorkflowOptions{ID: targetID, TaskQueue: tc.taskQueue}, "cancel-result-target")
	require.NoError(t, err)
	t.Cleanup(func() { _ = tc.client.TerminateWorkflow(context.Background(), targetID, "", "test cleanup") })
	caller, err := tc.client.ExecuteWorkflow(ctx, client.StartWorkflowOptions{TaskQueue: tc.taskQueue}, "cancel-result-caller", targetID)
	require.NoError(t, err)
	select {
	case <-nullStarted:
	case <-ctx.Done():
		t.Fatal(ctx.Err())
	}
	require.NoError(t, tc.client.SignalWorkflow(ctx, targetID, "", "unblock-update", nil))
	var result converter.RawValue
	require.NoError(t, caller.Get(ctx, &result))
	var execution commonpb.WorkflowExecution
	require.NoError(t, converter.GetDefaultDataConverter().FromPayload(result.Payload(), &execution))
	require.Equal(t, "expected-id", execution.WorkflowId)
}
