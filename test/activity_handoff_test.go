package test_test

import (
	"context"
	"time"

	"github.com/google/uuid"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	activitypb "go.temporal.io/api/activity/v1"
	commonpb "go.temporal.io/api/common/v1"
	enumspb "go.temporal.io/api/enums/v1"
	"go.temporal.io/api/serviceerror"
	taskqueuepb "go.temporal.io/api/taskqueue/v1"
	"go.temporal.io/api/workflowservice/v1"
	"go.temporal.io/sdk/activity"
	"go.temporal.io/sdk/client"
	"go.temporal.io/sdk/temporal"
	"google.golang.org/protobuf/proto"
	"google.golang.org/protobuf/types/known/durationpb"
)

func (ts *IntegrationTestSuite) requireActivityHandoff() {
	ts.T().Helper()
	ctx, cancel := context.WithTimeout(ts.T().Context(), ctxTimeout)
	defer cancel()
	ns, err := ts.client.WorkflowService().DescribeNamespace(ctx, &workflowservice.DescribeNamespaceRequest{
		Namespace: ts.config.Namespace,
	})
	ts.NoError(err)
	if !ns.GetNamespaceInfo().GetCapabilities().GetStandaloneActivityHandoff() {
		ts.T().Skip("server does not support standalone_activity_handoff namespace capability")
	}
}

func (ts *IntegrationTestSuite) TestActivityHandoffTimeouts() {
	ts.startWorker()
	ts.requireActivityHandoff()
	for _, tc := range []struct {
		name      string
		handOff   bool
		queued    bool
		timeout   enumspb.TimeoutType
		configure func(*workflowservice.StartActivityExecutionRequest)
	}{
		{
			name: "schedule to start", queued: true, timeout: enumspb.TIMEOUT_TYPE_SCHEDULE_TO_START,
			configure: func(req *workflowservice.StartActivityExecutionRequest) {
				req.TaskQueue.Name += "-no-worker"
				req.ScheduleToStartTimeout = durationpb.New(2 * time.Second)
			},
		},
		{
			name: "start to handoff", timeout: enumspb.TIMEOUT_TYPE_START_TO_HANDOFF,
			configure: func(req *workflowservice.StartActivityExecutionRequest) {
				req.HandoffOptions.StartToHandoffTimeout = durationpb.New(2 * time.Second)
			},
		},
		{
			name: "pre handoff heartbeat", timeout: enumspb.TIMEOUT_TYPE_HEARTBEAT,
			configure: func(req *workflowservice.StartActivityExecutionRequest) {
				req.HandoffOptions.HeartbeatTimeout = durationpb.New(2 * time.Second)
			},
		},
		{
			name: "start to close before handoff", timeout: enumspb.TIMEOUT_TYPE_START_TO_CLOSE,
			configure: func(req *workflowservice.StartActivityExecutionRequest) {
				req.StartToCloseTimeout = durationpb.New(2 * time.Second)
			},
		},
		{
			name: "schedule to close before handoff", timeout: enumspb.TIMEOUT_TYPE_SCHEDULE_TO_CLOSE,
			configure: func(req *workflowservice.StartActivityExecutionRequest) {
				req.ScheduleToCloseTimeout = durationpb.New(2 * time.Second)
			},
		},
		{
			name: "handoff to close", handOff: true, timeout: enumspb.TIMEOUT_TYPE_HANDOFF_TO_CLOSE,
			configure: func(req *workflowservice.StartActivityExecutionRequest) {
				req.HandoffOptions.HandoffToCloseTimeout = durationpb.New(2 * time.Second)
			},
		},
		{
			name: "post handoff heartbeat", handOff: true, timeout: enumspb.TIMEOUT_TYPE_HEARTBEAT,
			configure: func(req *workflowservice.StartActivityExecutionRequest) {
				req.HeartbeatTimeout = durationpb.New(2 * time.Second)
			},
		},
		{
			name: "start to close after handoff", handOff: true, timeout: enumspb.TIMEOUT_TYPE_START_TO_CLOSE,
			configure: func(req *workflowservice.StartActivityExecutionRequest) {
				req.StartToCloseTimeout = durationpb.New(2 * time.Second)
			},
		},
		{
			name: "schedule to close after handoff", handOff: true, timeout: enumspb.TIMEOUT_TYPE_SCHEDULE_TO_CLOSE,
			configure: func(req *workflowservice.StartActivityExecutionRequest) {
				req.ScheduleToCloseTimeout = durationpb.New(2 * time.Second)
			},
		},
	} {
		ts.Run(tc.name, func() {
			t := ts.T()
			ctx, cancel := context.WithTimeout(t.Context(), ctxTimeout)
			defer cancel()
			started := make(chan activity.Info, 1)
			release := make(chan struct{})
			defer close(release)
			name := "handoff-" + uuid.NewString()
			ts.worker.RegisterActivityWithOptions(func(ctx context.Context) error {
				started <- activity.GetInfo(ctx)
				if !tc.handOff {
					select {
					case <-release:
					case <-ctx.Done():
					}
				}
				return activity.ErrResultPending
			}, activity.RegisterOptions{Name: name})
			req := &workflowservice.StartActivityExecutionRequest{
				Namespace:              ts.config.Namespace,
				ActivityId:             uuid.NewString(),
				ActivityType:           &commonpb.ActivityType{Name: name},
				TaskQueue:              &taskqueuepb.TaskQueue{Name: ts.taskQueueName},
				RequestId:              uuid.NewString(),
				ScheduleToCloseTimeout: durationpb.New(time.Minute),
				StartToCloseTimeout:    durationpb.New(time.Minute),
				RetryPolicy:            &commonpb.RetryPolicy{MaximumAttempts: 1},
				HandoffOptions: &activitypb.HandoffOptions{
					StartToHandoffTimeout: durationpb.New(time.Minute),
					HandoffToCloseTimeout: durationpb.New(time.Minute),
					RetryPolicy:           &commonpb.RetryPolicy{MaximumAttempts: 1},
				},
			}
			tc.configure(req)
			resp, err := ts.client.WorkflowService().StartActivityExecution(ctx, req)
			require.NoError(t, err)
			handle := ts.client.GetActivityHandle(client.GetActivityHandleOptions{
				ActivityID: req.ActivityId, RunID: resp.GetRunId(),
			})
			var info activity.Info
			if !tc.queued {
				select {
				case info = <-started:
				case <-ctx.Done():
					t.Fatal("activity was not picked up:", ctx.Err())
				}
			}
			if tc.handOff {
				require.EventuallyWithT(t, func(c *assert.CollectT) {
					desc, err := handle.Describe(ctx, client.DescribeActivityOptions{})
					require.NoError(c, err)
					require.True(c, desc.RawResponse.GetInfo().GetHandedOff())
				}, 5*time.Second, 10*time.Millisecond)
			}
			err = handle.Get(ctx, nil)
			var timeout *temporal.TimeoutError
			require.ErrorAs(t, err, &timeout)
			require.Equal(t, tc.timeout, timeout.TimeoutType())
			if !tc.queued {
				err = ts.client.CompleteActivity(ctx, info.TaskToken, nil, nil)
				var notFound *serviceerror.NotFound
				require.ErrorAs(t, err, &notFound)
			}
		})
	}
}

func (ts *IntegrationTestSuite) TestActivityHandoffCompletion() {
	ts.startWorker()
	ts.requireActivityHandoff()
	for _, options := range []string{"absent", "empty", "phase only"} {
		ts.Run(options, func() {
			t := ts.T()
			ctx, cancel := context.WithTimeout(t.Context(), ctxTimeout)
			defer cancel()
			started := make(chan activity.Info, 1)
			name := "handoff-" + uuid.NewString()
			ts.worker.RegisterActivityWithOptions(func(ctx context.Context) error {
				started <- activity.GetInfo(ctx)
				return activity.ErrResultPending
			}, activity.RegisterOptions{Name: name})
			req := &workflowservice.StartActivityExecutionRequest{
				Namespace: ts.config.Namespace, ActivityId: uuid.NewString(), RequestId: uuid.NewString(),
				ActivityType:        &commonpb.ActivityType{Name: name},
				TaskQueue:           &taskqueuepb.TaskQueue{Name: ts.taskQueueName},
				StartToCloseTimeout: durationpb.New(time.Minute),
			}
			if options != "absent" {
				req.HandoffOptions = &activitypb.HandoffOptions{}
			}
			if options == "phase only" {
				req.StartToCloseTimeout = nil
				req.HandoffOptions.StartToHandoffTimeout = durationpb.New(time.Minute)
				req.HandoffOptions.HandoffToCloseTimeout = durationpb.New(time.Minute)
			}
			resp, err := ts.client.WorkflowService().StartActivityExecution(ctx, req)
			require.NoError(t, err)
			handle := ts.client.GetActivityHandle(client.GetActivityHandleOptions{
				ActivityID: req.ActivityId, RunID: resp.GetRunId(),
			})
			var info activity.Info
			select {
			case info = <-started:
			case <-ctx.Done():
				t.Fatal("activity was not picked up:", ctx.Err())
			}
			var handedOff *activitypb.ActivityExecutionInfo
			require.EventuallyWithT(t, func(c *assert.CollectT) {
				desc, err := handle.Describe(ctx, client.DescribeActivityOptions{})
				require.NoError(c, err)
				handedOff = desc.RawResponse.GetInfo()
				require.True(c, handedOff.GetHandedOff())
			}, 5*time.Second, 10*time.Millisecond)
			require.NotNil(t, handedOff.GetHandoffTime())
			require.Equal(t, options == "absent", handedOff.GetHandoffOptions() == nil)
			if options == "phase only" {
				require.Zero(t, handedOff.GetStartToCloseTimeout().AsDuration())
			}
			// An idempotent report must not move the handoff time or its deadlines.
			_, err = ts.client.WorkflowService().RespondActivityTaskHandoff(ctx, &workflowservice.RespondActivityTaskHandoffRequest{
				Namespace: ts.config.Namespace, TaskToken: info.TaskToken,
				ResourceId: "activity:" + req.ActivityId,
			})
			require.NoError(t, err)
			desc, err := handle.Describe(ctx, client.DescribeActivityOptions{})
			require.NoError(t, err)
			require.True(t, proto.Equal(handedOff.GetHandoffTime(), desc.RawResponse.GetInfo().GetHandoffTime()))
			require.NoError(t, ts.client.CompleteActivity(ctx, info.TaskToken, "completed externally", nil))
			var result string
			require.NoError(t, handle.Get(ctx, &result))
			require.Equal(t, "completed externally", result)
			desc, err = handle.Describe(ctx, client.DescribeActivityOptions{})
			require.NoError(t, err)
			require.False(t, desc.RawResponse.GetInfo().GetHandedOff())
			require.NotNil(t, desc.RawResponse.GetInfo().GetHandoffTime(), "historical time must not imply handed off")
		})
	}
}

func (ts *IntegrationTestSuite) TestActivityHandoffRetry() {
	ts.startWorker()
	ts.requireActivityHandoff()
	ctx, cancel := context.WithTimeout(ts.T().Context(), ctxTimeout)
	defer cancel()
	deliveries := make(chan activity.Info, 2)
	name := "handoff-" + uuid.NewString()
	ts.worker.RegisterActivityWithOptions(func(ctx context.Context) error {
		info := activity.GetInfo(ctx)
		deliveries <- info
		if !activity.HasHeartbeatDetails(ctx) {
			activity.RecordHeartbeat(ctx, "worker checkpoint")
			return temporal.NewApplicationError("retry handoff", "handoff-failure")
		}
		return activity.ErrResultPending
	}, activity.RegisterOptions{Name: name})
	req := &workflowservice.StartActivityExecutionRequest{
		Namespace: ts.config.Namespace, ActivityId: uuid.NewString(), RequestId: uuid.NewString(),
		ActivityType:        &commonpb.ActivityType{Name: name},
		TaskQueue:           &taskqueuepb.TaskQueue{Name: ts.taskQueueName},
		StartToCloseTimeout: durationpb.New(time.Minute),
		RetryPolicy:         &commonpb.RetryPolicy{MaximumAttempts: 1},
		HandoffOptions: &activitypb.HandoffOptions{
			RetryPolicy: &commonpb.RetryPolicy{MaximumAttempts: 2, InitialInterval: durationpb.New(time.Millisecond)},
		},
	}
	resp, err := ts.client.WorkflowService().StartActivityExecution(ctx, req)
	ts.NoError(err)
	handle := ts.client.GetActivityHandle(client.GetActivityHandleOptions{
		ActivityID: req.ActivityId, RunID: resp.GetRunId(),
	})
	infos := make([]activity.Info, 2)
	for i := range infos {
		select {
		case infos[i] = <-deliveries:
		case <-ctx.Done():
			ts.T().Fatal("handoff retry did not arrive:", ctx.Err())
		}
	}
	ts.EqualValues(1, infos[0].Attempt)
	ts.EqualValues(1, infos[1].Attempt)
	ts.EqualValues(2, infos[1].RetryPolicy.MaximumAttempts)
	ts.Equal(infos[0].StartedTime, infos[1].StartedTime)
	ts.EventuallyWithT(func(c *assert.CollectT) {
		desc, err := handle.Describe(ctx, client.DescribeActivityOptions{})
		require.NoError(c, err)
		require.True(c, desc.RawResponse.GetInfo().GetHandedOff())
		require.EqualValues(c, 2, desc.RawResponse.GetInfo().GetHandoffAttempt())
		require.EqualValues(c, 1, desc.Attempt)
	}, 5*time.Second, 10*time.Millisecond)
	err = ts.client.CompleteActivity(ctx, infos[0].TaskToken, nil, nil)
	var notFound *serviceerror.NotFound
	ts.ErrorAs(err, &notFound)
	ts.NoError(ts.client.CompleteActivity(ctx, infos[1].TaskToken, "retried", nil))
	var result string
	ts.NoError(handle.Get(ctx, &result))
	ts.Equal("retried", result)
}

func (ts *IntegrationTestSuite) TestActivityHandoffInvalidOptions() {
	ts.startClient()
	ts.requireActivityHandoff()
	for _, tc := range []struct {
		name      string
		configure func(*workflowservice.StartActivityExecutionRequest)
	}{
		{"no covering timeout", func(req *workflowservice.StartActivityExecutionRequest) {}},
		{"heartbeat only", func(req *workflowservice.StartActivityExecutionRequest) {
			req.HeartbeatTimeout = durationpb.New(time.Minute)
			req.HandoffOptions.HeartbeatTimeout = durationpb.New(time.Minute)
		}},
		{"schedule to start only", func(req *workflowservice.StartActivityExecutionRequest) {
			req.ScheduleToStartTimeout = durationpb.New(time.Minute)
		}},
		{"start to handoff only", func(req *workflowservice.StartActivityExecutionRequest) {
			req.HandoffOptions.StartToHandoffTimeout = durationpb.New(time.Minute)
		}},
		{"handoff to close only", func(req *workflowservice.StartActivityExecutionRequest) {
			req.HandoffOptions.HandoffToCloseTimeout = durationpb.New(time.Minute)
		}},
		{"negative start to handoff", func(req *workflowservice.StartActivityExecutionRequest) {
			req.StartToCloseTimeout = durationpb.New(time.Minute)
			req.HandoffOptions.StartToHandoffTimeout = durationpb.New(-time.Second)
		}},
		{"negative handoff to close", func(req *workflowservice.StartActivityExecutionRequest) {
			req.StartToCloseTimeout = durationpb.New(time.Minute)
			req.HandoffOptions.HandoffToCloseTimeout = durationpb.New(-time.Second)
		}},
		{"negative handoff heartbeat", func(req *workflowservice.StartActivityExecutionRequest) {
			req.StartToCloseTimeout = durationpb.New(time.Minute)
			req.HandoffOptions.HeartbeatTimeout = durationpb.New(-time.Second)
		}},
	} {
		ts.Run(tc.name, func() {
			t := ts.T()
			ctx, cancel := context.WithTimeout(t.Context(), ctxTimeout)
			defer cancel()
			req := &workflowservice.StartActivityExecutionRequest{
				Namespace: ts.config.Namespace, ActivityId: uuid.NewString(), RequestId: uuid.NewString(),
				ActivityType:   &commonpb.ActivityType{Name: "unused"},
				TaskQueue:      &taskqueuepb.TaskQueue{Name: ts.taskQueueName},
				HandoffOptions: &activitypb.HandoffOptions{},
			}
			tc.configure(req)
			_, err := ts.client.WorkflowService().StartActivityExecution(ctx, req)
			var invalid *serviceerror.InvalidArgument
			require.ErrorAs(t, err, &invalid)
		})
	}
}
