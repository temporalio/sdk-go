package test_test

import (
	"context"
	"encoding/json"
	"os"
	"strings"
	"time"

	"github.com/google/uuid"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	activitypb "go.temporal.io/api/activity/v1"
	commonpb "go.temporal.io/api/common/v1"
	"go.temporal.io/api/serviceerror"
	taskqueuepb "go.temporal.io/api/taskqueue/v1"
	"go.temporal.io/api/workflowservice/v1"
	"go.temporal.io/sdk/activity"
	"go.temporal.io/sdk/client"
	ilog "go.temporal.io/sdk/internal/log"
	"go.temporal.io/sdk/worker"
	"google.golang.org/protobuf/proto"
	"google.golang.org/protobuf/types/known/durationpb"
	"google.golang.org/protobuf/types/known/fieldmaskpb"
)

func (ts *IntegrationTestSuite) disableActivityHandoffAdmission(ctx context.Context, path string) {
	t := ts.T()
	t.Helper()
	original, err := os.ReadFile(path)
	require.NoError(t, err)
	var config map[string]json.RawMessage
	require.NoError(t, json.Unmarshal(original, &config))
	t.Cleanup(func() {
		require.NoError(t, os.WriteFile(path, original, 0600))
		restoreCtx, cancel := context.WithTimeout(context.Background(), ctxTimeout)
		defer cancel()
		// Suite teardown closes ts.client before test cleanup runs.
		restoreClient, err := ts.newDefaultClientContext(restoreCtx)
		require.NoError(t, err)
		defer restoreClient.Close()
		require.EventuallyWithT(t, func(c *assert.CollectT) {
			ns, err := restoreClient.WorkflowService().DescribeNamespace(restoreCtx, &workflowservice.DescribeNamespaceRequest{
				Namespace: ts.config.Namespace,
			})
			require.NoError(c, err)
			require.True(c, ns.GetNamespaceInfo().GetCapabilities().GetStandaloneActivityHandoff())
		}, ctxTimeout, 100*time.Millisecond)
	})

	var values []json.RawMessage
	if value := config["activity.standaloneAsyncHandoffEnabled"]; value != nil {
		require.NoError(t, json.Unmarshal(value, &values))
	}
	override, err := json.Marshal(map[string]any{
		"value": false, "constraints": map[string]string{"namespace": ts.config.Namespace},
	})
	require.NoError(t, err)
	config["activity.standaloneAsyncHandoffEnabled"], err = json.Marshal(append([]json.RawMessage{override}, values...))
	require.NoError(t, err)
	disabled, err := json.Marshal(config)
	require.NoError(t, err)
	require.NoError(t, os.WriteFile(path, disabled, 0600))
	require.EventuallyWithT(t, func(c *assert.CollectT) {
		ns, err := ts.client.WorkflowService().DescribeNamespace(ctx, &workflowservice.DescribeNamespaceRequest{
			Namespace: ts.config.Namespace,
		})
		require.NoError(c, err)
		require.False(c, ns.GetNamespaceInfo().GetCapabilities().GetStandaloneActivityHandoff())
	}, ctxTimeout, 100*time.Millisecond)
}

func (ts *IntegrationTestSuite) TestActivityHandoffDynamicConfigRollback() {
	// Opt in only for an isolated server reading this JSON-formatted dynamic config file.
	path := os.Getenv("TEMPORAL_TEST_HANDOFF_DC_FILE")
	if path == "" {
		ts.T().Skip("requires TEMPORAL_TEST_HANDOFF_DC_FILE for an isolated handoff server")
	}
	ts.startClient()
	ts.requireActivityHandoff()
	t := ts.T()
	ctx, cancel := context.WithTimeout(t.Context(), time.Minute)
	defer cancel()
	queue := "handoff-rollback-" + uuid.NewString()
	cases := []struct {
		name    string
		options *activitypb.HandoffOptions
		request *workflowservice.StartActivityExecutionRequest
		handle  client.ActivityHandle
	}{
		{name: "empty options", options: &activitypb.HandoffOptions{}},
		{name: "populated options", options: &activitypb.HandoffOptions{
			StartToHandoffTimeout: durationpb.New(time.Minute),
			HandoffToCloseTimeout: durationpb.New(time.Minute),
		}},
		{name: "legacy async completion"},
	}
	for i := range cases {
		tc := &cases[i]
		tc.request = &workflowservice.StartActivityExecutionRequest{
			Namespace: ts.config.Namespace, ActivityId: uuid.NewString(), RequestId: uuid.NewString(),
			ActivityType:        &commonpb.ActivityType{Name: "handoff"},
			TaskQueue:           &taskqueuepb.TaskQueue{Name: queue},
			StartToCloseTimeout: durationpb.New(time.Minute),
			HandoffOptions:      tc.options,
		}
		resp, err := ts.client.WorkflowService().StartActivityExecution(ctx, tc.request)
		require.NoError(t, err)
		tc.handle = ts.client.GetActivityHandle(client.GetActivityHandleOptions{
			ActivityID: tc.request.ActivityId, RunID: resp.GetRunId(),
		})
	}

	ts.disableActivityHandoffAdmission(ctx, path)
	for _, tc := range cases {
		if tc.options == nil {
			continue
		}
		newStart := proto.Clone(tc.request).(*workflowservice.StartActivityExecutionRequest)
		newStart.ActivityId = uuid.NewString()
		newStart.RequestId = uuid.NewString()
		_, err := ts.client.WorkflowService().StartActivityExecution(ctx, newStart)
		var invalid *serviceerror.InvalidArgument
		require.ErrorAs(t, err, &invalid, "disabled admission must reject new opt-ins: %s", tc.name)
	}

	// A fresh client ensures the worker loads the disabled namespace capability.
	logger := ilog.NewMemoryLogger()
	c, err := ts.newDefaultClient(func(options *client.Options) {
		options.Logger = logger
		options.WorkerHeartbeatInterval = -1
	})
	require.NoError(t, err)
	defer c.Close()
	w := worker.New(c, queue, worker.Options{})
	started := make(chan activity.Info, len(cases))
	w.RegisterActivityWithOptions(func(ctx context.Context) error {
		started <- activity.GetInfo(ctx)
		return activity.ErrResultPending
	}, activity.RegisterOptions{Name: "handoff"})
	require.NoError(t, w.Start())
	defer w.Stop()
	tokens := make(map[string][]byte, len(cases))
	for range cases {
		select {
		case info := <-started:
			tokens[info.ActivityID] = info.TaskToken
		case <-ctx.Done():
			t.Fatal("worker did not receive previously scheduled activities:", ctx.Err())
		}
	}
	for _, tc := range cases {
		ts.Run(tc.name, func() {
			t := ts.T()
			if tc.options != nil {
				require.EventuallyWithT(t, func(c *assert.CollectT) {
					desc, err := tc.handle.Describe(ctx, client.DescribeActivityOptions{})
					require.NoError(c, err)
					require.True(c, desc.RawResponse.GetInfo().GetHandedOff())
				}, ctxTimeout, 100*time.Millisecond)
			}
			require.NoError(t, ts.client.CompleteActivity(ctx, tokens[tc.request.ActivityId], "drained", nil))
			var result string
			require.NoError(t, tc.handle.Get(ctx, &result))
			require.Equal(t, "drained", result)
		})
	}
	require.NotContains(t, strings.Join(logger.Lines(), ""), "ERROR")
}

func (ts *IntegrationTestSuite) TestActivityHandoffDynamicConfigUpdateAdmission() {
	path := os.Getenv("TEMPORAL_TEST_HANDOFF_DC_FILE")
	if path == "" {
		ts.T().Skip("requires TEMPORAL_TEST_HANDOFF_DC_FILE for an isolated handoff server")
	}
	ts.startClient()
	ts.requireActivityHandoff()
	for _, tc := range []struct {
		name           string
		initialOptions *activitypb.HandoffOptions
		updatedOptions *activitypb.HandoffOptions
		updatePath     string
	}{
		{name: "remove existing options", initialOptions: &activitypb.HandoffOptions{}, updatePath: "handoff_options"},
		{name: "edit existing options", initialOptions: &activitypb.HandoffOptions{
			StartToHandoffTimeout: durationpb.New(time.Minute),
			HandoffToCloseTimeout: durationpb.New(time.Minute),
		}, updatedOptions: &activitypb.HandoffOptions{HeartbeatTimeout: durationpb.New(10 * time.Second)},
			updatePath: "handoff_options.heartbeat_timeout"},
		{name: "reject new opt in", updatedOptions: &activitypb.HandoffOptions{}, updatePath: "handoff_options"},
	} {
		ts.Run(tc.name, func() {
			t := ts.T()
			ctx, cancel := context.WithTimeout(t.Context(), time.Minute)
			defer cancel()
			service := ts.client.WorkflowService()
			queue := "handoff-update-" + uuid.NewString()
			req := &workflowservice.StartActivityExecutionRequest{
				Namespace: ts.config.Namespace, ActivityId: uuid.NewString(), RequestId: uuid.NewString(),
				ActivityType:        &commonpb.ActivityType{Name: "handoff"},
				TaskQueue:           &taskqueuepb.TaskQueue{Name: queue},
				StartToCloseTimeout: durationpb.New(time.Minute),
				HandoffOptions:      tc.initialOptions,
			}
			resp, err := service.StartActivityExecution(ctx, req)
			require.NoError(t, err)
			handle := ts.client.GetActivityHandle(client.GetActivityHandleOptions{
				ActivityID: req.ActivityId, RunID: resp.GetRunId(),
			})
			task, err := service.PollActivityTaskQueue(ctx, &workflowservice.PollActivityTaskQueueRequest{
				Namespace: req.Namespace, TaskQueue: req.TaskQueue,
			})
			require.NoError(t, err)
			require.NotEmpty(t, task.GetTaskToken())
			report := &workflowservice.RespondActivityTaskHandoffRequest{
				Namespace: req.Namespace, TaskToken: task.TaskToken,
			}
			if tc.initialOptions != nil {
				_, err = service.RespondActivityTaskHandoff(ctx, report)
				require.NoError(t, err)
			}
			desc, err := handle.Describe(ctx, client.DescribeActivityOptions{})
			require.NoError(t, err)
			handoffTime := desc.RawResponse.GetInfo().GetHandoffTime()

			ts.disableActivityHandoffAdmission(ctx, path)
			updated, err := service.UpdateActivityExecutionOptions(ctx, &workflowservice.UpdateActivityExecutionOptionsRequest{
				Namespace: req.Namespace, ActivityId: req.ActivityId,
				RunId: handle.GetRunID(), RequestId: uuid.NewString(),
				ActivityOptions: &activitypb.ActivityOptions{HandoffOptions: tc.updatedOptions},
				UpdateMask:      &fieldmaskpb.FieldMask{Paths: []string{tc.updatePath}},
			})
			if tc.initialOptions == nil {
				var invalid *serviceerror.InvalidArgument
				require.ErrorAs(t, err, &invalid, "disabled admission must reject adding handoff options")
				_, err = service.RespondActivityTaskHandoff(ctx, report)
				var unsupported *serviceerror.Unimplemented
				require.ErrorAs(t, err, &unsupported, "a first report without options remains disabled")
			} else {
				require.NoError(t, err, "existing options may be edited or removed after admission is disabled")
				if tc.updatedOptions == nil {
					require.Nil(t, updated.GetActivityOptions().GetHandoffOptions())
				} else {
					require.Equal(t, 10*time.Second, updated.GetActivityOptions().GetHandoffOptions().GetHeartbeatTimeout().AsDuration())
				}
				_, err = service.RespondActivityTaskHandoff(ctx, report)
				require.NoError(t, err, "duplicate reports remain accepted, including after options removal")
				desc, err = handle.Describe(ctx, client.DescribeActivityOptions{})
				require.NoError(t, err)
				require.True(t, proto.Equal(handoffTime, desc.RawResponse.GetInfo().GetHandoffTime()))
			}
			require.NoError(t, ts.client.CompleteActivity(ctx, task.TaskToken, nil, nil))
		})
	}
}
