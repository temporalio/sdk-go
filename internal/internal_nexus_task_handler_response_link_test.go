package internal

import (
	"bytes"
	"context"
	"encoding/json"
	"log/slog"
	"testing"
	"time"

	"github.com/golang/mock/gomock"
	"github.com/nexus-rpc/sdk-go/nexus"
	"github.com/stretchr/testify/require"

	commonpb "go.temporal.io/api/common/v1"
	enumspb "go.temporal.io/api/enums/v1"
	nexuspb "go.temporal.io/api/nexus/v1"
	taskqueuepb "go.temporal.io/api/taskqueue/v1"
	"go.temporal.io/api/workflowservice/v1"
	"go.temporal.io/api/workflowservicemock/v1"
	"google.golang.org/grpc"
	"google.golang.org/protobuf/types/known/timestamppb"

	"go.temporal.io/sdk/converter"
	"go.temporal.io/sdk/internal/common/metrics"
	ilog "go.temporal.io/sdk/internal/log"
	"go.temporal.io/sdk/log"
)

// newResponseLinkTestTaskHandler builds a nexusTaskHandler whose registered operation stashes a
// response link on the operation context (simulating what a real handler does after issuing a
// signal) and then returns either a sync or async result.
func newResponseLinkTestTaskHandler(t *testing.T, async bool) *nexusTaskHandler {
	t.Helper()
	responseLink := workflowEventLink("callee-wf", "callee-run-id", enumspb.EVENT_TYPE_WORKFLOW_EXECUTION_SIGNALED)

	op := nexus.NewSyncOperation("operation", func(ctx context.Context, input string, _ nexus.StartOperationOptions) (string, error) {
		nctx, _ := NexusOperationContextFromGoContext(ctx)
		nctx.AddResponseLink(responseLink)
		return "result", nil
	})

	var nexusOp nexus.RegisterableOperation = op
	if async {
		nexusOp = &responseLinkAsyncOperation{responseLink: responseLink}
	}

	service := nexus.NewService("TestService")
	require.NoError(t, service.Register(nexusOp))

	reg := nexus.NewServiceRegistry()
	require.NoError(t, reg.Register(service))
	reg.Use(nexusMiddleware(nil, nil))
	handler, err := reg.NewHandler()
	require.NoError(t, err)

	return newNexusTaskHandler(
		handler,
		"identity",
		signalLinkTestNamespace,
		"tq",
		nil, // client unused: handler doesn't issue a real RPC
		converter.GetDefaultDataConverter(),
		GetDefaultFailureConverter(),
		ilog.NewDefaultLogger(),
		metrics.NopHandler,
		newRegistry(),
	)
}

// responseLinkAsyncOperation stashes a response link then returns an async result.
type responseLinkAsyncOperation struct {
	nexus.UnimplementedOperation[string, string]
	responseLink *commonpb.Link
}

func (o *responseLinkAsyncOperation) Name() string { return "operation" }

func (o *responseLinkAsyncOperation) Start(ctx context.Context, input string, _ nexus.StartOperationOptions) (nexus.HandlerStartOperationResult[string], error) {
	nctx, _ := NexusOperationContextFromGoContext(ctx)
	nctx.AddResponseLink(o.responseLink)
	return &nexus.HandlerStartOperationResultAsync{OperationToken: "op-token"}, nil
}

func responseLinkTestTask(t *testing.T, payload string) *workflowservice.PollNexusTaskQueueResponse {
	t.Helper()
	p, err := converter.GetDefaultDataConverter().ToPayload(payload)
	require.NoError(t, err)
	return &workflowservice.PollNexusTaskQueueResponse{
		TaskToken: []byte("token"),
		Request: &nexuspb.Request{
			Variant: &nexuspb.Request_StartOperation{
				StartOperation: &nexuspb.StartOperationRequest{
					Service:   "TestService",
					Operation: "operation",
					Payload:   p,
				},
			},
		},
	}
}

// TestAsyncResponseIncludesSignalResponseLinks verifies that signal response links stashed on the
// operation context during a handler invocation are merged into the resulting
// StartOperationResponse.Async. No server required.
func TestAsyncResponseIncludesSignalResponseLinks(t *testing.T) {
	h := newResponseLinkTestTaskHandler(t, true)

	nctx, handlerErr := h.newNexusOperationContext(responseLinkTestTask(t, "op-token"))
	require.Nil(t, handlerErr)
	completed, failed, err := h.ExecuteContext(nctx, responseLinkTestTask(t, "op-token"))
	require.NoError(t, err)
	require.Nil(t, failed)

	async := completed.GetResponse().GetStartOperation().GetAsyncSuccess()
	require.NotNil(t, async)
	require.Equal(t, "op-token", async.GetOperationToken())
	require.Len(t, async.GetLinks(), 1)
	require.Contains(t, async.GetLinks()[0].GetUrl(), "callee-wf")
}

// TestSyncResponseIncludesSignalResponseLinks is the sync mirror, guarding against the sync and async
// builders drifting (both must append the response links).
func TestSyncResponseIncludesSignalResponseLinks(t *testing.T) {
	h := newResponseLinkTestTaskHandler(t, false)

	nctx, handlerErr := h.newNexusOperationContext(responseLinkTestTask(t, "input"))
	require.Nil(t, handlerErr)
	completed, failed, err := h.ExecuteContext(nctx, responseLinkTestTask(t, "input"))
	require.NoError(t, err)
	require.Nil(t, failed)

	sync := completed.GetResponse().GetStartOperation().GetSyncSuccess()
	require.NotNil(t, sync)
	require.Len(t, sync.GetLinks(), 1)
	require.Contains(t, sync.GetLinks()[0].GetUrl(), "callee-wf")
}

// TestResponseOmitsResponseLinksWhenNoneStashed verifies the response carries no links when the
// handler issued no link-returning RPCs.
func TestResponseOmitsResponseLinksWhenNoneStashed(t *testing.T) {
	op := nexus.NewSyncOperation("operation", func(ctx context.Context, input string, _ nexus.StartOperationOptions) (string, error) {
		return "result", nil
	})
	service := nexus.NewService("TestService")
	require.NoError(t, service.Register(op))
	reg := nexus.NewServiceRegistry()
	require.NoError(t, reg.Register(service))
	reg.Use(nexusMiddleware(nil, nil))
	handler, err := reg.NewHandler()
	require.NoError(t, err)

	h := newNexusTaskHandler(handler, "identity", signalLinkTestNamespace, "tq", nil,
		converter.GetDefaultDataConverter(), GetDefaultFailureConverter(), ilog.NewDefaultLogger(),
		metrics.NopHandler, newRegistry())

	nctx, handlerErr := h.newNexusOperationContext(responseLinkTestTask(t, "input"))
	require.Nil(t, handlerErr)
	completed, _, err := h.ExecuteContext(nctx, responseLinkTestTask(t, "input"))
	require.NoError(t, err)
	require.Empty(t, completed.GetResponse().GetStartOperation().GetSyncSuccess().GetLinks())
}

func TestNexusStartRequestIDPropagatesToActivityStart(t *testing.T) {
	for _, tc := range []struct {
		name      string
		requestID string
	}{
		{name: "provided", requestID: "nexus-request-id"},
		{name: "generated when omitted"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			workflowService := workflowservicemock.NewMockWorkflowServiceClient(gomock.NewController(t))
			client := NewServiceClient(workflowService, nil, ClientOptions{})
			client.capabilities = &workflowservice.GetSystemInfoResponse_Capabilities{}

			var activityRequest *workflowservice.StartActivityExecutionRequest
			workflowService.EXPECT().
				StartActivityExecution(gomock.Any(), gomock.Any()).
				DoAndReturn(func(_ context.Context, request *workflowservice.StartActivityExecutionRequest, _ ...any) (*workflowservice.StartActivityExecutionResponse, error) {
					activityRequest = request
					return &workflowservice.StartActivityExecutionResponse{RunId: "activity-run-id"}, nil
				})

			var handlerRequestID string
			op := nexus.NewSyncOperation("operation", func(ctx context.Context, input string, opts nexus.StartOperationOptions) (string, error) {
				handlerRequestID = opts.RequestID
				handle, err := GetNexusOperationClient(ctx).ExecuteActivity(ctx, ClientStartActivityOptions{
					ID:                  "activity-id",
					TaskQueue:           "tq",
					StartToCloseTimeout: time.Minute,
				}, "activity")
				if err != nil {
					return "", err
				}
				return handle.GetRunID(), nil
			})
			service := nexus.NewService("TestService")
			require.NoError(t, service.Register(op))
			registry := nexus.NewServiceRegistry()
			require.NoError(t, registry.Register(service))
			registry.Use(nexusMiddleware(nil, nil))
			handler, err := registry.NewHandler()
			require.NoError(t, err)

			task := responseLinkTestTask(t, "input")
			task.GetRequest().GetStartOperation().RequestId = tc.requestID
			taskHandler := newNexusTaskHandler(
				handler,
				"identity",
				signalLinkTestNamespace,
				"tq",
				client,
				converter.GetDefaultDataConverter(),
				GetDefaultFailureConverter(),
				ilog.NewDefaultLogger(),
				metrics.NopHandler,
				newRegistry(),
			)
			nctx, handlerErr := taskHandler.newNexusOperationContext(task)
			require.Nil(t, handlerErr)
			completed, failed, err := taskHandler.ExecuteContext(nctx, task)
			require.NoError(t, err)
			require.Nil(t, failed)
			require.NotNil(t, completed)
			if tc.requestID == "" {
				require.NotEmpty(t, handlerRequestID)
			} else {
				require.Equal(t, tc.requestID, handlerRequestID)
			}
			require.Equal(t, handlerRequestID, activityRequest.GetRequestId())
		})
	}
}

func TestMalformedRequestLinkLogsStructuredFields(t *testing.T) {
	var output bytes.Buffer
	logger := log.NewStructuredLogger(slog.New(slog.NewJSONHandler(&output, nil)))
	handler := newResponseLinkTestTaskHandler(t, false)
	handler.logger = logger

	const malformedURL = "https://example.com/%zz"
	task := responseLinkTestTask(t, "input")
	task.GetRequest().GetStartOperation().Links = []*nexuspb.Link{{Url: malformedURL}}

	completed, failed, err := handler.Execute(task)
	require.NoError(t, err)
	require.Nil(t, completed)
	require.NotNil(t, failed)

	var entry map[string]any
	require.NoError(t, json.Unmarshal(bytes.TrimSpace(output.Bytes()), &entry))
	require.Equal(t, "Failed to parse link url", entry["msg"])
	require.Equal(t, malformedURL, entry[tagLinkURL])
	require.Equal(t, `parse "https://example.com/%zz": invalid URL escape "%zz"`, entry[tagError])
	require.NotContains(t, entry, "!BADKEY")
	require.NotContains(t, entry, malformedURL)
}

func TestNexusPollerCompletionUsesResponsePollerGroupID(t *testing.T) {
	t.Parallel()

	ctrl := gomock.NewController(t)
	service := workflowservicemock.NewMockWorkflowServiceClient(ctrl)
	const (
		requestGroupID  = "request-poller-group"
		responseGroupID = "response-poller-group"
		namespace       = "test-ns"
		taskQueue       = "test-task-queue"
		identity        = "test-worker"
	)

	task := responseLinkTestTask(t, "input")
	task.PollerGroupId = responseGroupID
	task.Request.ScheduledTime = timestamppb.Now()

	service.EXPECT().PollNexusTaskQueue(gomock.Any(), gomock.Any(), gomock.Any()).
		DoAndReturn(func(_ context.Context, req *workflowservice.PollNexusTaskQueueRequest, _ ...grpc.CallOption) (*workflowservice.PollNexusTaskQueueResponse, error) {
			require.Equal(t, requestGroupID, req.GetPollerGroupId())
			return task, nil
		})
	service.EXPECT().RespondNexusTaskCompleted(gomock.Any(), gomock.Any(), gomock.Any()).
		DoAndReturn(func(_ context.Context, req *workflowservice.RespondNexusTaskCompletedRequest, _ ...grpc.CallOption) (*workflowservice.RespondNexusTaskCompletedResponse, error) {
			require.Equal(t, responseGroupID, req.GetPollerGroupId())
			return &workflowservice.RespondNexusTaskCompletedResponse{}, nil
		})

	pollerGroups := newTestPollerGroupManager()
	pollerGroups.updateGroups(testPollerGroupsInfo(1, []*taskqueuepb.PollerGroupInfo{
		{Id: requestGroupID, Weight: 1},
	}))
	lease := pollerGroups.reserve()
	defer lease.release()
	handler := newResponseLinkTestTaskHandler(t, false)
	handler.client = &WorkflowClient{
		workflowService: service,
		identity:        identity,
	}
	poller := &nexusTaskPoller{
		basePoller: basePoller{
			metricsHandler:  metrics.NopHandler,
			pollTimeTracker: &pollTimeTracker{},
		},
		namespace:           namespace,
		taskQueueName:       taskQueue,
		identity:            identity,
		service:             service,
		taskHandler:         handler,
		logger:              ilog.NewDefaultLogger(),
		numPollerMetric:     newNumPollerMetric(metrics.NopHandler, metrics.PollerTypeNexusTask),
		pollerGroups:        pollerGroups,
		taskResponseContext: t.Context(),
	}

	polledTask, err := poller.PollTask(lease)
	require.NoError(t, err)
	require.NotNil(t, polledTask)
	require.NoError(t, poller.ProcessTask(polledTask))
}

func TestNexusFailureForwardsPollerGroupID(t *testing.T) {
	h := newNexusTaskHandler(
		nil,
		"identity",
		signalLinkTestNamespace,
		"tq",
		nil,
		converter.GetDefaultDataConverter(),
		GetDefaultFailureConverter(),
		ilog.NewDefaultLogger(),
		metrics.NopHandler,
		newRegistry(),
	)
	task := &workflowservice.PollNexusTaskQueueResponse{
		TaskToken:     []byte("token"),
		PollerGroupId: "nexus-pg-fail",
		Request:       &nexuspb.Request{},
	}

	completed, failed, err := h.Execute(task)
	require.NoError(t, err)
	require.Nil(t, completed)
	require.NotNil(t, failed)
	require.Equal(t, "nexus-pg-fail", failed.PollerGroupId)
}
