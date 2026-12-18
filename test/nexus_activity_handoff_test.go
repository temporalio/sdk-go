package test_test

import (
	"context"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/nexus-rpc/sdk-go/nexus"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.temporal.io/api/workflowservice/v1"
	"go.temporal.io/sdk/activity"
	"go.temporal.io/sdk/client"
	"go.temporal.io/sdk/temporal"
	"go.temporal.io/sdk/temporalnexus"
	"go.temporal.io/sdk/worker"
	"go.temporal.io/sdk/workflow"
)

func TestNexusActivityHandoffPhaseOnly(t *testing.T) {
	skipOnCloud(t, cloudRequiresLocalServer, "creates Nexus endpoints")
	ctx, cancel := context.WithTimeout(t.Context(), 30*time.Second)
	defer cancel()
	tc := newTestContext(t, ctx)
	defer tc.client.Close()
	ns, err := tc.client.WorkflowService().DescribeNamespace(ctx, &workflowservice.DescribeNamespaceRequest{
		Namespace: tc.testConfig.Namespace,
	})
	require.NoError(t, err)
	if !ns.GetNamespaceInfo().GetCapabilities().GetStandaloneActivityHandoff() {
		t.Skip("server does not support standalone_activity_handoff")
	}
	started := make(chan activity.Info, 1)
	backingActivity := func(ctx context.Context, _ string) (string, error) {
		started <- activity.GetInfo(ctx)
		return "", activity.ErrResultPending
	}
	id := uuid.NewString()
	op := temporalnexus.MustNewTemporalOperation(temporalnexus.TemporalOperationOptions[string, string]{
		Name: "handoff",
		Start: func(ctx context.Context, nc temporalnexus.NexusClient, input string, _ temporalnexus.StartTemporalOperationOptions) (temporalnexus.TemporalOperationResult[string], error) {
			options := client.StartActivityOptions{
				ID: input,
				HandoffOptions: &temporal.HandoffOptions{
					StartToHandoffTimeout: time.Minute,
					HandoffToCloseTimeout: time.Minute,
				},
			}
			return temporalnexus.StartActivity(ctx, nc, options, backingActivity, input)
		},
	})
	caller := func(ctx workflow.Context, id string) (string, error) {
		var result string
		err := workflow.NewNexusClient(tc.endpoint, "test").
			ExecuteOperation(ctx, op, id, workflow.NexusOperationOptions{ScheduleToCloseTimeout: time.Minute}).
			Get(ctx, &result)
		return result, err
	}
	service := nexus.NewService("test")
	require.NoError(t, service.Register(op))
	w := worker.New(tc.client, tc.taskQueue, worker.Options{})
	w.RegisterNexusService(service)
	w.RegisterActivity(backingActivity)
	w.RegisterWorkflow(caller)
	require.NoError(t, w.Start())
	defer w.Stop()
	run, err := tc.client.ExecuteWorkflow(ctx, client.StartWorkflowOptions{TaskQueue: tc.taskQueue}, caller, id)
	require.NoError(t, err)
	var info activity.Info
	select {
	case info = <-started:
	case <-ctx.Done():
		t.Fatal("Nexus did not start the activity:", ctx.Err())
	}
	handle := tc.client.GetActivityHandle(client.GetActivityHandleOptions{ActivityID: id})
	require.EventuallyWithT(t, func(c *assert.CollectT) {
		description, err := handle.Describe(ctx, client.DescribeActivityOptions{})
		require.NoError(c, err)
		require.True(c, description.HandedOff)
		require.Zero(c, description.StartToCloseTimeout)
		require.Zero(c, description.ScheduleToCloseTimeout)
	}, 10*time.Second, 20*time.Millisecond)
	require.NoError(t, tc.client.CompleteActivity(ctx, info.TaskToken, "complete", nil))
	var result string
	require.NoError(t, run.Get(ctx, &result), "activity completion must resolve the Nexus operation callback")
	require.Equal(t, "complete", result)
}
