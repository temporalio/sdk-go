package internal

import (
	"context"
	"errors"
	"sync/atomic"
	"testing"
	"time"

	"github.com/golang/mock/gomock"
	"github.com/google/uuid"
	"github.com/stretchr/testify/require"
	commandpb "go.temporal.io/api/command/v1"
	commonpb "go.temporal.io/api/common/v1"
	enumspb "go.temporal.io/api/enums/v1"
	historypb "go.temporal.io/api/history/v1"
	"go.temporal.io/api/workflowservice/v1"
	"go.temporal.io/api/workflowservicemock/v1"
	"google.golang.org/grpc"
	"google.golang.org/protobuf/types/known/durationpb"
	"google.golang.org/protobuf/types/known/timestamppb"

	"go.temporal.io/sdk/converter"
	"go.temporal.io/sdk/internal/common/metrics"
	"go.temporal.io/sdk/internal/extstore"
)

var errStorageUnavailable = errors.New("storage unavailable")

// unavailableStorageDriver fails every store and retrieve.
type unavailableStorageDriver struct{}

func (unavailableStorageDriver) Name() string { return "d" }
func (unavailableStorageDriver) Type() string { return "test" }

func (unavailableStorageDriver) Store(converter.StorageDriverStoreContext, []*commonpb.Payload) ([]converter.StorageDriverClaim, error) {
	return nil, errStorageUnavailable
}

func (unavailableStorageDriver) Retrieve(converter.StorageDriverRetrieveContext, []converter.StorageDriverClaim) ([]*commonpb.Payload, error) {
	return nil, errStorageUnavailable
}

func unavailableStorageParams(t *testing.T) extstore.StorageParameters {
	t.Helper()
	params, err := extstore.ExternalStorageToParams(converter.ExternalStorage{
		Drivers:              []converter.StorageDriver{unavailableStorageDriver{}},
		PayloadSizeThreshold: 1,
	})
	require.NoError(t, err)
	return params
}

// externalStorageFailure is the error a worker gets when its storage driver fails.
func externalStorageFailure(t *testing.T) error {
	t.Helper()
	_, err := visitPayload(t.Context(), extstore.NewExternalStorageVisitor(unavailableStorageParams(t)),
		&commonpb.Payload{Data: []byte("payload")})
	require.ErrorAs(t, err, new(*extstore.ExternalStorageError))
	return err
}

func TestWorkflowTaskStorageFailuresAreReportedAndCounted(t *testing.T) {
	tests := []struct {
		name string
		run  func(t *testing.T, poller *workflowTaskProcessor, task *workflowservice.PollWorkflowTaskQueueResponse)
	}{
		{
			name: "task retrieve",
			run: func(t *testing.T, poller *workflowTaskProcessor, task *workflowservice.PollWorkflowTaskQueueResponse) {
				poller.handleInboundVisitorError(task, externalStorageFailure(t))
			},
		},
		{
			name: "history page retrieve",
			run: func(t *testing.T, poller *workflowTaskProcessor, task *workflowservice.PollWorkflowTaskQueueResponse) {
				_, err := poller.RespondTaskCompletedWithMetrics(nil, externalStorageFailure(t), task, time.Now(),
					&workflowTaskStorageMetrics{}, nil)
				require.NoError(t, err)
			},
		},
		{
			name: "sticky cache miss history retrieve",
			run: func(t *testing.T, poller *workflowTaskProcessor, task *workflowservice.PollWorkflowTaskQueueResponse) {
				// A partial history with no cached run makes the worker refetch the first page.
				task.History = &historypb.History{Events: []*historypb.HistoryEvent{
					{EventId: 5, EventType: enumspb.EVENT_TYPE_WORKFLOW_TASK_STARTED},
				}}
				storageErr := externalStorageFailure(t)
				history := MockHistoryIterator{
					ResetImpl:       func() {},
					GetNextPageImpl: func() (*historypb.History, error) { return nil, storageErr },
				}
				require.NoError(t, poller.processWorkflowTask(&workflowTask{task: task, historyIterator: history}))
			},
		},
		{
			name: "completion store",
			run: func(t *testing.T, poller *workflowTaskProcessor, task *workflowservice.PollWorkflowTaskQueueResponse) {
				poller.outboundPayloadVisitor = extstore.NewExternalStorageVisitor(unavailableStorageParams(t))
				completion := &workflowTaskCompletion{rawRequest: &workflowservice.RespondWorkflowTaskCompletedRequest{
					TaskToken: task.TaskToken,
					Commands: []*commandpb.Command{{
						CommandType: enumspb.COMMAND_TYPE_COMPLETE_WORKFLOW_EXECUTION,
						Attributes: &commandpb.Command_CompleteWorkflowExecutionCommandAttributes{
							CompleteWorkflowExecutionCommandAttributes: &commandpb.CompleteWorkflowExecutionCommandAttributes{
								Result: &commonpb.Payloads{Payloads: []*commonpb.Payload{{Data: []byte("result")}}},
							},
						},
					}},
				}}
				_, err := poller.RespondTaskCompletedWithMetrics(completion, nil, task, time.Now(),
					&workflowTaskStorageMetrics{}, &WorkflowInfo{
						Namespace:         "test-namespace",
						WorkflowExecution: WorkflowExecution{ID: "workflow-id", RunID: "run-id"},
						WorkflowType:      WorkflowType{Name: "workflow-type"},
					})
				require.NoError(t, err)
			},
		},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			metricsHandler := metrics.NewCapturingHandler()
			params := workerExecutionParameters{
				cache:          newTestWorkerCache(t),
				Namespace:      "test-namespace",
				MetricsHandler: metricsHandler,
			}
			ensureRequiredParams(&params)
			client := workflowservicemock.NewMockWorkflowServiceClient(gomock.NewController(t))
			taskHandler := newWorkflowTaskHandler(params, nil, newRegistry())
			poller := newWorkflowTaskProcessor(taskHandler, taskHandler, client, params, "")
			task := &workflowservice.PollWorkflowTaskQueueResponse{
				TaskToken:         []byte("token"),
				Attempt:           1,
				WorkflowExecution: &commonpb.WorkflowExecution{WorkflowId: "workflow-id", RunId: "run-id"},
				WorkflowType:      &commonpb.WorkflowType{Name: "workflow-type"},
			}

			var sent *workflowservice.RespondWorkflowTaskFailedRequest
			client.EXPECT().RespondWorkflowTaskFailed(gomock.Any(), gomock.Any()).DoAndReturn(
				func(_ context.Context, req *workflowservice.RespondWorkflowTaskFailedRequest, _ ...grpc.CallOption) (*workflowservice.RespondWorkflowTaskFailedResponse, error) {
					sent = req
					return &workflowservice.RespondWorkflowTaskFailedResponse{}, nil
				})

			tc.run(t, poller, task)

			require.NotNil(t, sent)
			require.Equal(t, enumspb.WORKFLOW_TASK_FAILED_CAUSE_EXTERNAL_STORAGE_FAILURE, sent.Cause)
			require.Equal(t, "ExternalStorageError", sent.Failure.GetApplicationFailureInfo().GetType())
			require.Contains(t, sent.Failure.GetMessage(), errStorageUnavailable.Error())
			var failures int64
			for _, counter := range metricsHandler.Counters() {
				if counter.Name == metrics.WorkflowTaskExecutionFailureCounter {
					require.Equal(t, metrics.FailureReasonExternalStorageError, counter.Tags[metrics.FailureReasonTagName])
					failures += counter.Value()
				}
			}
			require.Equal(t, int64(1), failures)
		})
	}
}

func (t *TaskHandlersTestSuite) TestActivityStorageFailuresAreReportedAsStorageFailures() {
	activityName := "activityStorageFailure"
	t.registry.RegisterActivityWithOptions(
		func(context.Context) (string, error) { return "result", nil },
		RegisterActivityOptions{Name: activityName, DisableAlreadyRegisteredCheck: true},
	)

	tests := []struct {
		name      string
		configure func(*workerExecutionParameters)
		input     *commonpb.Payloads
	}{
		{
			name:      "input retrieve",
			configure: func(wep *workerExecutionParameters) { wep.storageParams = unavailableStorageParams(t.T()) },
			input:     &commonpb.Payloads{Payloads: []*commonpb.Payload{encodedReference(t.T(), passThroughCodec{})}},
		},
		{
			name: "result store",
			configure: func(wep *workerExecutionParameters) {
				wep.outboundPayloadVisitor = extstore.NewExternalStorageVisitor(unavailableStorageParams(t.T()))
			},
		},
	}
	for _, tc := range tests {
		t.Run(tc.name, func() {
			wep := t.getTestWorkerExecutionParams()
			tc.configure(&wep)
			client := WorkflowClient{workflowService: workflowservicemock.NewMockWorkflowServiceClient(gomock.NewController(t.T()))}
			activityHandler := newActivityTaskHandler(&client, wep, t.registry)
			now := time.Now()

			res, err := activityHandler.Execute(taskqueue, &workflowservice.PollActivityTaskQueueResponse{
				Attempt:                1,
				TaskToken:              []byte("token"),
				WorkflowExecution:      &commonpb.WorkflowExecution{WorkflowId: "wID", RunId: "rID"},
				ActivityType:           &commonpb.ActivityType{Name: activityName},
				ActivityId:             uuid.NewString(),
				Input:                  tc.input,
				ScheduledTime:          timestamppb.New(now),
				ScheduleToCloseTimeout: durationpb.New(time.Minute),
				StartedTime:            timestamppb.New(now),
				StartToCloseTimeout:    durationpb.New(time.Minute),
				WorkflowType:           &commonpb.WorkflowType{Name: "wType"},
				WorkflowNamespace:      "namespace",
			})

			t.NoError(err)
			t.ErrorAs(res.failureErr, new(*extstore.ExternalStorageError))
			failed, ok := res.response.(*workflowservice.RespondActivityTaskFailedRequest)
			t.Require().True(ok, "got %T", res.response)
			t.Equal(enumspb.ACTIVITY_TASK_FAILED_CAUSE_EXTERNAL_STORAGE_FAILURE, failed.Cause)
			t.Equal("ExternalStorageError", failed.Failure.GetApplicationFailureInfo().GetType())
		})
	}
}

func TestHeartbeatStorageFailureIsReportedAndCounted(t *testing.T) {
	metricsHandler := metrics.NewCapturingHandler()
	client := workflowservicemock.NewMockWorkflowServiceClient(gomock.NewController(t))
	var sent *workflowservice.RespondActivityTaskFailedRequest
	client.EXPECT().RespondActivityTaskFailed(gomock.Any(), gomock.Any()).DoAndReturn(
		func(_ context.Context, req *workflowservice.RespondActivityTaskFailedRequest, _ ...grpc.CallOption) (*workflowservice.RespondActivityTaskFailedResponse, error) {
			sent = req
			return &workflowservice.RespondActivityTaskFailedResponse{}, nil
		})
	invoker := newServiceInvoker([]byte("token"), "identity", client, metrics.NopHandler, metricsHandler,
		func(error) {}, time.Second, make(chan struct{}), "test-namespace", &atomic.Bool{},
		extstore.NewExternalStorageVisitor(unavailableStorageParams(t)), nil, GetDefaultFailureConverter(), 0)
	defer invoker.Close(t.Context(), false)

	ctx, _ := newActivityContext(t.Context(), nil, &activityEnvironment{serviceInvoker: invoker, logger: getLogger()})

	err := invoker.Heartbeat(ctx, &commonpb.Payloads{Payloads: []*commonpb.Payload{{Data: []byte("details")}}}, false)

	require.ErrorAs(t, err, new(*extstore.ExternalStorageError))
	require.NotNil(t, sent)
	require.Equal(t, enumspb.ACTIVITY_TASK_FAILED_CAUSE_EXTERNAL_STORAGE_FAILURE, sent.Cause)
	var failures int64
	for _, counter := range metricsHandler.Counters() {
		if counter.Name == metrics.ActivityExecutionFailedCounter {
			require.Equal(t, metrics.FailureReasonExternalStorageError, counter.Tags[metrics.FailureReasonTagName])
			failures += counter.Value()
		}
	}
	require.Equal(t, int64(1), failures)
}
