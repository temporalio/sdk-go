package internal

import (
	"context"
	"strings"
	"testing"
	"testing/synctest"
	"time"

	"github.com/golang/mock/gomock"
	"github.com/stretchr/testify/require"
	activitypb "go.temporal.io/api/activity/v1"
	commonpb "go.temporal.io/api/common/v1"
	deploymentpb "go.temporal.io/api/deployment/v1"
	namespacepb "go.temporal.io/api/namespace/v1"
	"go.temporal.io/api/serviceerror"
	"go.temporal.io/api/workflowservice/v1"
	"go.temporal.io/api/workflowservicemock/v1"
	"go.temporal.io/sdk/converter"
	"go.temporal.io/sdk/internal/common/metrics"
	"go.temporal.io/sdk/internal/common/retry"
	ilog "go.temporal.io/sdk/internal/log"
	"google.golang.org/grpc"
	"google.golang.org/grpc/metadata"
	"google.golang.org/protobuf/types/known/durationpb"
	"google.golang.org/protobuf/types/known/timestamppb"
)

func (s *TaskHandlersTestSuite) TestActivityHandoffReportingEligibility() {
	for _, workflow := range []bool{false, true} {
		for _, capability := range []string{"unavailable", "disabled", "standalone", "workflow", "both"} {
			for _, options := range []string{"absent", "empty"} {
				name := "standalone/" + capability + "/" + options
				if workflow {
					name = "workflow/" + capability + "/" + options
				}
				s.Run(name, func() {
					t := s.T()
					var capabilities *namespacepb.NamespaceInfo_Capabilities
					if capability != "unavailable" {
						capabilities = &namespacepb.NamespaceInfo_Capabilities{
							StandaloneActivityHandoff: capability == "standalone" || capability == "both",
							WorkflowActivityHandoff:   capability == "workflow" || capability == "both",
						}
					}
					registry := newRegistry()
					registry.RegisterActivityWithOptions(func(context.Context) error {
						return ErrActivityResultPending
					}, RegisterActivityOptions{Name: "handoff"})
					params := s.getTestWorkerExecutionParams()
					params.namespaceCapabilities = capabilities
					handler := newActivityTaskHandler(&WorkflowClient{}, params, registry)
					deployment := &deploymentpb.WorkerDeploymentOptions{DeploymentName: "deployment", BuildId: "build"}
					handler.(*activityTaskHandlerImpl).workerDeploymentOptions = deployment
					task := &workflowservice.PollActivityTaskQueueResponse{
						TaskToken:           []byte("token"),
						ActivityId:          "activity",
						ActivityType:        &commonpb.ActivityType{Name: "handoff"},
						StartToCloseTimeout: durationpb.New(time.Minute),
					}
					if workflow {
						task.WorkflowExecution = &commonpb.WorkflowExecution{WorkflowId: "workflow"}
					}
					if options == "empty" {
						task.HandoffOptions = &activitypb.HandoffOptions{}
						task.StartToCloseTimeout = nil
					}
					result, err := handler.Execute("queue", task)
					require.NoError(t, err)
					enabled := options == "empty" || capability == "both" || (!workflow && capability == "standalone") ||
						(workflow && capability == "workflow")
					if !enabled {
						require.Equal(t, ErrActivityResultPending, result.response)
						return
					}
					require.Equal(t, &workflowservice.RespondActivityTaskHandoffRequest{
						TaskToken:         task.TaskToken,
						Identity:          params.Identity,
						Namespace:         params.Namespace,
						ResourceId:        getActivityResourceId(task.WorkflowExecution.GetWorkflowId(), task.ActivityId),
						DeploymentOptions: deployment,
					}, result.response)
				})
			}
		}
	}
}

func (s *TaskHandlersTestSuite) TestActivityHandoffPhaseOptions() {
	for _, tc := range []struct {
		name             string
		options          *activitypb.HandoffOptions
		heartbeatTimeout time.Duration
		retryPolicy      *RetryPolicy
		throttleInterval time.Duration
		hasDeadline      bool
	}{
		{name: "absent", heartbeatTimeout: time.Second, retryPolicy: &RetryPolicy{MaximumAttempts: 19},
			throttleInterval: 800 * time.Millisecond, hasDeadline: true},
		{name: "empty", options: &activitypb.HandoffOptions{}, throttleInterval: 13 * time.Second},
		{name: "populated", options: &activitypb.HandoffOptions{
			StartToHandoffTimeout: durationpb.New(time.Minute),
			HeartbeatTimeout:      durationpb.New(5 * time.Second),
			RetryPolicy:           &commonpb.RetryPolicy{MaximumAttempts: 7},
		}, heartbeatTimeout: 5 * time.Second, retryPolicy: &RetryPolicy{MaximumAttempts: 7},
			throttleInterval: 4 * time.Second, hasDeadline: true},
	} {
		s.Run(tc.name, func() {
			t := s.T()
			var info ActivityInfo
			var throttleInterval time.Duration
			var hasDeadline bool
			registry := newRegistry()
			registry.RegisterActivityWithOptions(func(ctx context.Context) error {
				info = GetActivityInfo(ctx)
				throttleInterval = getActivityEnv(ctx).serviceInvoker.(*temporalInvoker).heartbeatThrottleInterval
				_, hasDeadline = ctx.Deadline()
				return ErrActivityResultPending
			}, RegisterActivityOptions{Name: "handoff"})
			params := s.getTestWorkerExecutionParams()
			params.DefaultHeartbeatThrottleInterval = 13 * time.Second
			handler := newActivityTaskHandler(&WorkflowClient{}, params, registry)
			task := &workflowservice.PollActivityTaskQueueResponse{
				ActivityType:     &commonpb.ActivityType{Name: "handoff"},
				HeartbeatTimeout: durationpb.New(time.Second),
				RetryPolicy:      &commonpb.RetryPolicy{MaximumAttempts: 19},
				Attempt:          2,
				HandoffAttempt:   3,
				HandoffOptions:   tc.options,
			}
			if tc.options == nil {
				task.StartToCloseTimeout = durationpb.New(time.Minute)
			}
			_, err := handler.Execute("queue", task)
			require.NoError(t, err)
			require.Equal(t, tc.heartbeatTimeout, info.HeartbeatTimeout)
			require.Equal(t, tc.retryPolicy, info.RetryPolicy)
			require.Equal(t, tc.throttleInterval, throttleInterval)
			require.Equal(t, tc.hasDeadline, hasDeadline)
			require.EqualValues(t, 2, info.Attempt)
		})
	}
}

func (s *TaskHandlersTestSuite) TestActivityHandoffDispatch() {
	for _, tc := range []struct {
		name       string
		capability bool
	}{
		{name: "legacy async completion"},
		{name: "report handoff", capability: true},
	} {
		s.Run(tc.name, func() {
			t := s.T()
			service := workflowservicemock.NewMockWorkflowServiceClient(gomock.NewController(t))
			registry := newRegistry()
			registry.RegisterActivityWithOptions(func(context.Context) error {
				return ErrActivityResultPending
			}, RegisterActivityOptions{Name: "handoff"})
			params := s.getTestWorkerExecutionParams()
			params.namespaceCapabilities = &namespacepb.NamespaceInfo_Capabilities{StandaloneActivityHandoff: tc.capability}
			logger := ilog.NewMemoryLogger()
			params.Logger = logger
			handler := newActivityTaskHandler(&WorkflowClient{workflowService: service}, params, registry)
			task := &workflowservice.PollActivityTaskQueueResponse{
				TaskToken: []byte("token"), ActivityId: "activity",
				ActivityType:        &commonpb.ActivityType{Name: "handoff"},
				StartToCloseTimeout: durationpb.New(time.Minute),
			}
			if tc.capability {
				service.EXPECT().RespondActivityTaskHandoff(gomock.Any(), &workflowservice.RespondActivityTaskHandoffRequest{
					TaskToken: task.TaskToken, Identity: params.Identity, Namespace: params.Namespace,
					ResourceId: "activity:activity",
				}).Return(&workflowservice.RespondActivityTaskHandoffResponse{}, nil)
			}
			poller := newActivityTaskPoller(handler, service, params, nil)
			require.NoError(t, poller.ProcessTask(&activityTask{task: task}))
			require.Empty(t, logger.Lines())
		})
	}
}

func TestReportActivityHandoff(t *testing.T) {
	for _, rpcErr := range []error{nil, serviceerror.NewUnimplemented("old frontend"),
		serviceerror.NewNotFound("closed delivery"), serviceerror.NewUnavailable("retry exhausted")} {
		name := "success"
		if rpcErr != nil {
			name = rpcErr.Error()
		}
		t.Run(name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				service := workflowservicemock.NewMockWorkflowServiceClient(gomock.NewController(t))
				request := &workflowservice.RespondActivityTaskHandoffRequest{TaskToken: []byte("token")}
				parent := metadata.NewOutgoingContext(t.Context(), metadata.Pairs("custom-header", "value"))
				handler := metrics.NopHandler
				service.EXPECT().RespondActivityTaskHandoff(gomock.Any(), request).
					DoAndReturn(func(ctx context.Context, _ *workflowservice.RespondActivityTaskHandoffRequest,
						_ ...grpc.CallOption,
					) (*workflowservice.RespondActivityTaskHandoffResponse, error) {
						deadline, ok := ctx.Deadline()
						require.True(t, ok)
						require.Equal(t, time.Now().Add(17*time.Second), deadline)
						require.NotNil(t, ctx.Value(retry.ConfigKey))
						require.Equal(t, handler, ctx.Value(metrics.HandlerContextKey{}))
						md, ok := metadata.FromOutgoingContext(ctx)
						require.True(t, ok)
						require.Equal(t, []string{"value"}, md.Get("custom-header"))
						require.Equal(t, []string{clientNameHeaderValue}, md.Get(clientNameHeaderName))
						require.Equal(t, []string{SDKVersion}, md.Get(clientVersionHeaderName))
						return nil, rpcErr
					})
				err := reportActivityComplete(parent, service, request, handler, 17*time.Second)
				require.ErrorIs(t, err, rpcErr)
			})
		})
	}
}

func (s *TaskHandlersTestSuite) TestActivityHandoffUnimplemented() {
	server, err := startTestGRPCServer()
	s.Require().NoError(err)
	defer server.Stop()
	c, err := DialClient(s.T().Context(), ClientOptions{HostPort: server.addr, WorkerHeartbeatInterval: -1})
	s.Require().NoError(err)
	defer c.Close()
	client := c.(*WorkflowClient)
	service := client.workflowService
	// The controlled server leaves RespondActivityTaskHandoff unimplemented.
	err = reportActivityComplete(s.T().Context(), service,
		&workflowservice.RespondActivityTaskHandoffRequest{TaskToken: []byte("token")}, metrics.NopHandler, time.Second)
	var unimplemented *serviceerror.Unimplemented
	s.Require().ErrorAs(err, &unimplemented)

	for _, tc := range []struct {
		name           string
		handoffOptions bool
		capability     bool
	}{
		{name: "legacy options", capability: true},
		{name: "handoff options with capability", handoffOptions: true, capability: true},
		{name: "handoff options without capability", handoffOptions: true},
	} {
		s.Run(tc.name, func() {
			registry := newRegistry()
			registry.RegisterActivityWithOptions(func(context.Context) error {
				return ErrActivityResultPending
			}, RegisterActivityOptions{Name: "handoff"})
			params := s.getTestWorkerExecutionParams()
			params.namespaceCapabilities = &namespacepb.NamespaceInfo_Capabilities{StandaloneActivityHandoff: tc.capability}
			logger := ilog.NewMemoryLogger()
			params.Logger = logger
			handler := newActivityTaskHandler(client, params, registry)
			task := &workflowservice.PollActivityTaskQueueResponse{
				TaskToken:           []byte("token"),
				ActivityId:          "activity",
				ActivityType:        &commonpb.ActivityType{Name: "handoff"},
				ScheduledTime:       timestamppb.Now(),
				StartedTime:         timestamppb.Now(),
				StartToCloseTimeout: durationpb.New(time.Minute),
			}
			if tc.handoffOptions {
				task.HandoffOptions = &activitypb.HandoffOptions{}
			}
			poller := newActivityTaskPoller(handler, service, params, nil)
			s.NoError(poller.ProcessTask(&activityTask{task: task}), "preserve legacy async completion fallback")
			lines := logger.Lines()
			s.Require().Len(lines, 1)
			level := "WARN"
			if tc.handoffOptions {
				level = "ERROR"
			}
			s.True(strings.HasPrefix(lines[0], level))
			s.Contains(lines[0], "RespondActivityTaskHandoff is unimplemented")
			s.Contains(lines[0], "upgrade the server")
			s.Contains(lines[0], testNamespace)
			s.Contains(lines[0], "activity")
		})
	}
}

func (s *internalWorkerTestSuite) TestActivityHandoffCapabilitiesResolvedBeforeStart() {
	capabilities := &namespacepb.NamespaceInfo_Capabilities{
		StandaloneActivityHandoff: true,
		WorkflowActivityHandoff:   true,
	}
	worker := s.newWorkerWithNamespaceCapabilities(capabilities, WorkerOptions{EnableSessionWorker: true})
	handlers := []*activityTaskHandlerImpl{
		worker.activityWorker.poller.(*activityTaskPoller).taskHandler.(*activityTaskHandlerImpl),
		worker.sessionWorker.activityWorker.poller.(*activityTaskPoller).taskHandler.(*activityTaskHandlerImpl),
		worker.sessionWorker.creationWorker.poller.(*activityTaskPoller).taskHandler.(*activityTaskHandlerImpl),
	}
	for _, handler := range handlers {
		s.Same(worker.executionParams.namespaceCapabilities, handler.namespaceCapabilities)
		s.False(handler.namespaceCapabilities.GetStandaloneActivityHandoff())
		s.False(handler.namespaceCapabilities.GetWorkflowActivityHandoff())
	}
	s.Require().NoError(worker.Start())
	defer worker.Stop()
	s.NotSame(capabilities, worker.executionParams.namespaceCapabilities)
	for _, handler := range handlers {
		s.True(handler.namespaceCapabilities.GetStandaloneActivityHandoff())
		s.True(handler.namespaceCapabilities.GetWorkflowActivityHandoff())
	}
}

func TestCalculateActivityDeadlinePreservesLegacyStart(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		now := time.Now()
		scheduled := now.Add(-30 * time.Second)
		started := now.Add(-20 * time.Second)
		legacy := calculateActivityDeadline(scheduled, started, 0, time.Minute, nil)
		require.True(t, now.Add(time.Minute).Equal(legacy))
		legacy = calculateActivityDeadline(scheduled, started, time.Minute, 2*time.Minute, nil)
		require.True(t, scheduled.Add(time.Minute).Equal(legacy))
		handoff := calculateActivityDeadline(scheduled, started, 0, time.Minute, &activitypb.HandoffOptions{})
		require.True(t, started.Add(time.Minute).Equal(handoff))
	})
}

func TestActivityHandoffDeadlines(t *testing.T) {
	for _, tc := range []struct {
		name              string
		startToClose      time.Duration
		scheduleToClose   time.Duration
		startToHandoff    time.Duration
		expectedRemaining time.Duration
	}{
		{name: "all disabled"},
		{name: "start to close preserves first pickup", startToClose: time.Minute, expectedRemaining: 40 * time.Second},
		{name: "schedule to close", scheduleToClose: time.Minute, expectedRemaining: 30 * time.Second},
		{name: "start to handoff uses current delivery", startToHandoff: 15 * time.Second, expectedRemaining: 15 * time.Second},
		{name: "start to close precedes handoff bound", startToClose: time.Minute, startToHandoff: time.Minute,
			expectedRemaining: 40 * time.Second},
		{name: "handoff bound precedes overall bounds", startToClose: time.Minute, scheduleToClose: time.Minute,
			startToHandoff: 15 * time.Second, expectedRemaining: 15 * time.Second},
		{name: "start to close already expired", startToClose: 10 * time.Second, startToHandoff: time.Minute,
			expectedRemaining: -10 * time.Second},
		{name: "earliest bound", startToClose: time.Minute, scheduleToClose: time.Minute,
			startToHandoff: time.Minute, expectedRemaining: 30 * time.Second},
	} {
		t.Run(tc.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				now := time.Now()
				task := &workflowservice.PollActivityTaskQueueResponse{
					ScheduledTime:          timestamppb.New(now.Add(-30 * time.Second)),
					StartedTime:            timestamppb.New(now.Add(-20 * time.Second)),
					ScheduleToCloseTimeout: durationpb.New(tc.scheduleToClose),
					StartToCloseTimeout:    durationpb.New(tc.startToClose),
					HandoffOptions: &activitypb.HandoffOptions{
						StartToHandoffTimeout: durationpb.New(tc.startToHandoff),
					},
				}
				ctx, err := WithActivityTask(t.Context(), task, "queue", nil, getLogger(), metrics.NopHandler,
					converter.GetDefaultDataConverter(), nil, nil, nil, nil)
				require.NoError(t, err)
				deadline := GetActivityInfo(ctx).Deadline
				if tc.expectedRemaining == 0 {
					require.True(t, deadline.IsZero())
				} else {
					require.WithinDuration(t, now.Add(tc.expectedRemaining), deadline, 0)
				}
			})
		})
	}
}
