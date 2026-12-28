package test_test

import (
	"context"
	"fmt"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/nexus-rpc/sdk-go/nexus"
	"github.com/stretchr/testify/require"
	commonpb "go.temporal.io/api/common/v1"
	enumspb "go.temporal.io/api/enums/v1"
	historypb "go.temporal.io/api/history/v1"
	"go.temporal.io/sdk/activity"
	"go.temporal.io/sdk/client"
	"go.temporal.io/sdk/converter"
	"go.temporal.io/sdk/temporal"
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

func TestNexusCancelBeforeStartReplaysActivityBeforeVersionMarker(t *testing.T) {
	skipOnCloud(t, cloudRequiresLocalServer, "creates a Nexus endpoint")
	ctx, cancel := context.WithTimeout(context.Background(), defaultNexusTestTimeout)
	defer cancel()
	tc := newTestContext(t, ctx)

	const workflowType = "cancel-nexus-after-activity-and-version"
	wf := func(ctx workflow.Context, activityID string, cancelActivity, markerLast bool) error {
		nc := workflow.NewNexusClient(tc.endpoint, "unused-service")
		scheduleNexus := func() (workflow.NexusOperationFuture, workflow.CancelFunc) {
			nexusCtx, cancel := workflow.WithCancel(ctx)
			op := nc.ExecuteOperation(nexusCtx, "unused-operation", nil, workflow.NexusOperationOptions{
				CancellationType: workflow.NexusOperationCancellationTypeTryCancel,
			})
			return op, cancel
		}
		op, cancelNexus := scheduleNexus()
		activityCtx := workflow.WithActivityOptions(ctx, workflow.ActivityOptions{
			ActivityID: activityID, StartToCloseTimeout: time.Second, WaitForCancellation: true,
		})
		activityCtx, cancel := workflow.WithCancel(activityCtx)
		future := workflow.ExecuteActivity(activityCtx, "control-activity")
		if markerLast {
			// Put the unconsumed logical marker position into the next task's ID range.
			cancelNexus()
			for range 3 {
				_, cancel := scheduleNexus()
				cancel()
			}
		}
		workflow.GetVersion(ctx, "after-activity", workflow.DefaultVersion, 1)
		if cancelActivity {
			cancel()
		}
		cancelNexus()
		_ = op.Get(ctx, nil)
		err := future.Get(ctx, nil)
		if cancelActivity {
			if !temporal.IsCanceledError(err) {
				return fmt.Errorf("expected same-task activity cancellation, got %v", err)
			}
			return nil
		}
		if err == nil && markerLast {
			first := workflow.NewTimer(ctx, time.Millisecond)
			second := workflow.NewTimer(ctx, time.Millisecond)
			if err := first.Get(ctx, nil); err != nil {
				return err
			}
			return second.Get(ctx, nil)
		}
		return err
	}

	w := worker.New(tc.client, tc.taskQueue, worker.Options{})
	w.RegisterWorkflowWithOptions(wf, workflow.RegisterOptions{Name: workflowType})
	w.RegisterActivityWithOptions(func(context.Context) error { return nil }, activity.RegisterOptions{Name: "control-activity"})
	require.NoError(t, w.Start())
	t.Cleanup(w.Stop)

	for _, tt := range []struct {
		name, activityID string
		cancelActivity   bool
		markerLast       bool
	}{
		{name: "explicit", activityID: "control"},
		{name: "generated"},
		{name: "generated with same-task cancellation", cancelActivity: true},
		{name: "version marker at end of task", markerLast: true},
	} {
		t.Run(tt.name, func(t *testing.T) {
			run, err := tc.client.ExecuteWorkflow(ctx, client.StartWorkflowOptions{TaskQueue: tc.taskQueue}, workflowType, tt.activityID, tt.cancelActivity, tt.markerLast)
			require.NoError(t, err)
			require.NoError(t, run.Get(ctx, nil))

			replayer := worker.NewWorkflowReplayer()
			replayer.RegisterWorkflowWithOptions(wf, workflow.RegisterOptions{Name: workflowType})
			require.NoError(t, replayer.ReplayWorkflowExecution(ctx, tc.client.WorkflowService(), nil,
				tc.testConfig.Namespace, workflow.Execution{ID: run.GetID(), RunID: run.GetRunID()},
			))
		})
	}
}

func TestNexusCancelBeforeStartReplaysLocalActivityInSameTask(t *testing.T) {
	skipOnCloud(t, cloudRequiresLocalServer, "creates a Nexus endpoint")
	ctx, cancel := context.WithTimeout(context.Background(), defaultNexusTestTimeout)
	defer cancel()
	tc := newTestContext(t, ctx)

	const workflowType = "cancel-nexus-around-local-activity"
	const activityType = "control-local-activity"
	wf := func(ctx workflow.Context) error {
		nexusCtx, cancelNexus := workflow.WithCancel(ctx)
		op := workflow.NewNexusClient(tc.endpoint, "unused-service").ExecuteOperation(
			nexusCtx, "unused-operation", nil, workflow.NexusOperationOptions{
				CancellationType: workflow.NexusOperationCancellationTypeTryCancel,
			},
		)
		workflow.GetVersion(ctx, "before-local-activity", workflow.DefaultVersion, 1)
		localCtx := workflow.WithLocalActivityOptions(ctx, workflow.LocalActivityOptions{StartToCloseTimeout: time.Second})
		if err := workflow.ExecuteLocalActivity(localCtx, activityType).Get(ctx, nil); err != nil {
			return err
		}
		cancelNexus()
		if err := op.Get(ctx, nil); !temporal.IsCanceledError(err) {
			return fmt.Errorf("expected unsent Nexus cancellation, got %v", err)
		}
		workflow.GetVersion(ctx, "after-local-activity", workflow.DefaultVersion, 1)
		return workflow.NewTimer(ctx, time.Millisecond).Get(ctx, nil)
	}

	w := worker.New(tc.client, tc.taskQueue, worker.Options{})
	w.RegisterWorkflowWithOptions(wf, workflow.RegisterOptions{Name: workflowType})
	w.RegisterActivityWithOptions(func() error { return nil }, activity.RegisterOptions{Name: activityType})
	require.NoError(t, w.Start())
	t.Cleanup(w.Stop)

	run, err := tc.client.ExecuteWorkflow(ctx, client.StartWorkflowOptions{TaskQueue: tc.taskQueue}, workflowType)
	require.NoError(t, err)
	require.NoError(t, run.Get(ctx, nil))

	history := &historypb.History{}
	var markerNames []string
	var completedTaskIDs []int64
	iter := tc.client.GetWorkflowHistory(ctx, run.GetID(), run.GetRunID(), false, enumspb.HISTORY_EVENT_FILTER_TYPE_ALL_EVENT)
	for iter.HasNext() {
		event, err := iter.Next()
		require.NoError(t, err)
		history.Events = append(history.Events, event)
		switch event.GetEventType() {
		case enumspb.EVENT_TYPE_NEXUS_OPERATION_SCHEDULED:
			t.Fatal("Nexus operation was sent before cancellation")
		case enumspb.EVENT_TYPE_MARKER_RECORDED:
			marker := event.GetMarkerRecordedEventAttributes()
			markerNames = append(markerNames, marker.GetMarkerName())
			completedTaskIDs = append(completedTaskIDs, marker.GetWorkflowTaskCompletedEventId())
		case enumspb.EVENT_TYPE_TIMER_STARTED:
			completedTaskIDs = append(completedTaskIDs, event.GetTimerStartedEventAttributes().GetWorkflowTaskCompletedEventId())
		}
	}
	require.Equal(t, []string{"Version", "LocalActivity", "Version"}, markerNames)
	require.Len(t, completedTaskIDs, 4)
	for _, id := range completedTaskIDs {
		require.Equal(t, completedTaskIDs[0], id, "markers and timer must be emitted by the same workflow task")
	}

	replayer := worker.NewWorkflowReplayer()
	replayer.RegisterWorkflowWithOptions(wf, workflow.RegisterOptions{Name: workflowType})
	require.NoError(t, replayer.ReplayWorkflowHistory(nil, history))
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
