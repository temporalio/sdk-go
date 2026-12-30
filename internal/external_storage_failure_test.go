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

var (
	errStorageUnavailable = errors.New("storage unavailable")
	errCodecUnavailable   = errors.New("codec unavailable")
)

// unavailableCodec fails every encode and decode.
type unavailableCodec struct{}

func (unavailableCodec) Encode([]*commonpb.Payload) ([]*commonpb.Payload, error) {
	return nil, errCodecUnavailable
}

func (unavailableCodec) Decode([]*commonpb.Payload) ([]*commonpb.Payload, error) {
	return nil, errCodecUnavailable
}

func unavailableReferenceCodec(context.Context) extstore.ReferenceCodec { return unavailableCodec{} }

// failingHistory returns an iterator whose first page holds an encoded reference
// that dc decodes and storage retrieves.
func failingHistory(t *testing.T, dc converter.DataConverter) *retrievingHistoryIterator {
	t.Helper()
	page := &historypb.History{Events: []*historypb.HistoryEvent{{
		EventId:   1,
		EventType: enumspb.EVENT_TYPE_WORKFLOW_EXECUTION_STARTED,
		Attributes: &historypb.HistoryEvent_WorkflowExecutionStartedEventAttributes{
			WorkflowExecutionStartedEventAttributes: &historypb.WorkflowExecutionStartedEventAttributes{
				Input: &commonpb.Payloads{Payloads: []*commonpb.Payload{encodedReference(t, passThroughCodec{})}},
			},
		},
	}}}
	return &retrievingHistoryIterator{
		inner: MockHistoryIterator{
			ResetImpl:       func() {},
			GetNextPageImpl: func() (*historypb.History, error) { return page, nil },
		},
		inboundVisitor: newInboundPayloadVisitor(dc, unavailableStorageParams(t)),
		storageParams:  unavailableStorageParams(t),
		dataConverter:  dc,
	}
}

func plainReference(t *testing.T) *commonpb.Payload {
	t.Helper()
	reference := encodedReference(t, passThroughCodec{})
	delete(reference.Metadata, "__temporal_external_storage_reference")
	return reference
}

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
		// codecFailure is set when the codec fails on a reference, which fails the
		// task like a codec failing on any other payload.
		codecFailure bool
		run          func(t *testing.T, poller *workflowTaskProcessor, task *workflowservice.PollWorkflowTaskQueueResponse)
	}{
		{
			name: "task retrieve",
			run: func(t *testing.T, poller *workflowTaskProcessor, task *workflowservice.PollWorkflowTaskQueueResponse) {
				poller.handleInboundVisitorError(&workflowTask{task: task, startTime: time.Now(), downloadMetrics: &workflowTaskStorageMetrics{}}, externalStorageFailure(t))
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
				history := failingHistory(t, converter.GetDefaultDataConverter())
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
				require.ErrorAs(t, err, new(*reportedWorkflowTaskFailure))
			},
		},
		{
			name:         "completion reference encode",
			codecFailure: true,
			run: func(t *testing.T, poller *workflowTaskProcessor, task *workflowservice.PollWorkflowTaskQueueResponse) {
				poller.outboundPayloadVisitor = extstore.NewReferenceEncodingVisitor(unavailableReferenceCodec)
				completion := &workflowTaskCompletion{rawRequest: &workflowservice.RespondWorkflowTaskCompletedRequest{
					TaskToken: task.TaskToken,
					Commands: []*commandpb.Command{{
						CommandType: enumspb.COMMAND_TYPE_COMPLETE_WORKFLOW_EXECUTION,
						Attributes: &commandpb.Command_CompleteWorkflowExecutionCommandAttributes{
							CompleteWorkflowExecutionCommandAttributes: &commandpb.CompleteWorkflowExecutionCommandAttributes{
								Result: &commonpb.Payloads{Payloads: []*commonpb.Payload{plainReference(t)}},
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
				require.ErrorAs(t, err, new(*reportedWorkflowTaskFailure))
			},
		},
		{
			name:         "sticky cache miss history reference decode",
			codecFailure: true,
			run: func(t *testing.T, poller *workflowTaskProcessor, task *workflowservice.PollWorkflowTaskQueueResponse) {
				task.History = &historypb.History{Events: []*historypb.HistoryEvent{
					{EventId: 5, EventType: enumspb.EVENT_TYPE_WORKFLOW_TASK_STARTED},
				}}
				history := failingHistory(t, converter.NewCodecDataConverter(converter.GetDefaultDataConverter(), unavailableCodec{}))
				require.NoError(t, poller.processWorkflowTask(&workflowTask{task: task, historyIterator: history}))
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

			wantCause := enumspb.WORKFLOW_TASK_FAILED_CAUSE_EXTERNAL_STORAGE_FAILURE
			wantReason := metrics.FailureReasonExternalStorageError
			wantErr := errStorageUnavailable
			if tc.codecFailure {
				wantCause = enumspb.WORKFLOW_TASK_FAILED_CAUSE_WORKFLOW_WORKER_UNHANDLED_FAILURE
				wantReason = metrics.FailureReasonWorkflowError
				wantErr = errCodecUnavailable
			}
			require.NotNil(t, sent)
			require.Equal(t, wantCause, sent.Cause)
			require.Equal(t, !tc.codecFailure, sent.Failure.GetApplicationFailureInfo().GetType() == "ExternalStorageError")
			require.Contains(t, sent.Failure.GetMessage(), wantErr.Error())
			var failures int64
			for _, counter := range metricsHandler.Counters() {
				if counter.Name == metrics.WorkflowTaskExecutionFailureCounter {
					require.Equal(t, wantReason, counter.Tags[metrics.FailureReasonTagName])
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
		name         string
		codecFailure bool
		configure    func(*workerExecutionParameters)
		input        *commonpb.Payloads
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
		{
			name:         "input reference decode",
			codecFailure: true,
			configure: func(wep *workerExecutionParameters) {
				wep.DataConverter = converter.NewCodecDataConverter(converter.GetDefaultDataConverter(), unavailableCodec{})
				wep.storageParams = unavailableStorageParams(t.T())
			},
			input: &commonpb.Payloads{Payloads: []*commonpb.Payload{encodedReference(t.T(), passThroughCodec{})}},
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
			failed, ok := res.response.(*workflowservice.RespondActivityTaskFailedRequest)
			t.Require().True(ok, "got %T", res.response)
			if tc.codecFailure {
				t.ErrorIs(res.failureErr, errCodecUnavailable)
				t.False(errors.As(res.failureErr, new(*extstore.ExternalStorageError)))
				t.Equal(enumspb.ACTIVITY_TASK_FAILED_CAUSE_UNSPECIFIED, failed.Cause)
				t.NotEqual("ExternalStorageError", failed.Failure.GetApplicationFailureInfo().GetType())
				return
			}
			t.ErrorAs(res.failureErr, new(*extstore.ExternalStorageError))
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
	invoker := newServiceInvoker([]byte("token"), "identity", client, client, metrics.NopHandler, metricsHandler,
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

// contextCheckingStoreDriver fails a store only when its context is done.
type contextCheckingStoreDriver struct {
	unavailableStorageDriver
	cancelledStores atomic.Int32
}

func (d *contextCheckingStoreDriver) Store(ctx converter.StorageDriverStoreContext, payloads []*commonpb.Payload) ([]converter.StorageDriverClaim, error) {
	if err := ctx.Context.Err(); err != nil {
		d.cancelledStores.Add(1)
		return nil, err
	}
	return make([]converter.StorageDriverClaim, len(payloads)), nil
}

func (t *TaskHandlersTestSuite) TestHeartbeatStoreAfterActivityContextIsDoneKeepsActivityOutcome() {
	for _, tc := range []struct {
		name           string
		serverCancels  bool
		expectedResult any
	}{
		{"activity cancelled", true, &workflowservice.RespondActivityTaskCanceledRequest{}},
		{"worker shutdown", false, &workflowservice.RespondActivityTaskCompletedRequest{}},
	} {
		t.Run(tc.name, func() {
			backgroundCtx, shutdown := context.WithCancelCause(context.Background())
			defer shutdown(nil)
			driver := &contextCheckingStoreDriver{}
			params, err := extstore.ExternalStorageToParams(converter.ExternalStorage{
				Drivers:              []converter.StorageDriver{driver},
				PayloadSizeThreshold: 1,
			})
			t.Require().NoError(err)
			metricsHandler := metrics.NewCapturingHandler()
			// The mock rejects any RespondActivityTaskFailed call.
			service := workflowservicemock.NewMockWorkflowServiceClient(gomock.NewController(t.T()))
			service.EXPECT().RecordActivityTaskHeartbeat(gomock.Any(), gomock.Any(), gomock.Any()).
				Return(&workflowservice.RecordActivityTaskHeartbeatResponse{CancelRequested: tc.serverCancels}, nil)

			wep := t.getTestWorkerExecutionParams()
			wep.workflowService = service
			wep.MetricsHandler = metricsHandler
			wep.BackgroundContext = backgroundCtx
			wep.BackgroundContextCancel = shutdown
			wep.outboundPayloadVisitor = extstore.NewExternalStorageVisitor(params)

			activityName := "heartbeatAfterContextDone"
			// Not the suite's registry, where this closure's short name can shadow another test's.
			activities := newRegistry()
			activities.RegisterActivityWithOptions(func(ctx context.Context) error {
				RecordActivityHeartbeat(ctx, "sent")
				if !tc.serverCancels {
					shutdown(ErrWorkerShutdown)
				}
				<-ctx.Done()
				RecordActivityHeartbeat(ctx, "buffered")
				// Skips the heartbeat batching, so the details are stored with a done context.
				_ = getActivityEnv(ctx).serviceInvoker.Heartbeat(ctx, &commonpb.Payloads{
					Payloads: []*commonpb.Payload{{Data: []byte("immediate")}},
				}, true)
				if tc.serverCancels {
					return ctx.Err()
				}
				return nil
			}, RegisterActivityOptions{Name: activityName})

			now := time.Now()
			client := WorkflowClient{workflowService: service}
			res, err := newActivityTaskHandler(&client, wep, activities).Execute(taskqueue, &workflowservice.PollActivityTaskQueueResponse{
				Attempt:                1,
				TaskToken:              []byte("token"),
				WorkflowExecution:      &commonpb.WorkflowExecution{WorkflowId: "wID", RunId: "rID"},
				ActivityType:           &commonpb.ActivityType{Name: activityName},
				ActivityId:             uuid.NewString(),
				ScheduledTime:          timestamppb.New(now),
				ScheduleToCloseTimeout: durationpb.New(time.Minute),
				StartedTime:            timestamppb.New(now),
				StartToCloseTimeout:    durationpb.New(time.Minute),
				HeartbeatTimeout:       durationpb.New(time.Minute),
				WorkflowType:           &commonpb.WorkflowType{Name: "wType"},
				WorkflowNamespace:      "namespace",
			})

			t.NoError(err)
			t.IsType(tc.expectedResult, res.response)
			t.Positive(driver.cancelledStores.Load())
			for _, counter := range metricsHandler.Counters() {
				t.NotEqual(metrics.ActivityExecutionFailedCounter, counter.Name)
			}
		})
	}
}

func TestHeartbeatStoreFailureWithDoneCallerContextDoesNotCancelActivity(t *testing.T) {
	client := workflowservicemock.NewMockWorkflowServiceClient(gomock.NewController(t))
	invoker := newServiceInvoker([]byte("token"), "identity", client, client, metrics.NopHandler, metrics.NopHandler,
		func(err error) { t.Errorf("activity cancelled: %v", err) }, time.Second, make(chan struct{}), "test-namespace", &atomic.Bool{},
		extstore.NewExternalStorageVisitor(unavailableStorageParams(t)), nil, GetDefaultFailureConverter(), 0)
	defer invoker.Close(t.Context(), false)
	activityCtx, _ := newActivityContext(t.Context(), nil, &activityEnvironment{serviceInvoker: invoker, logger: getLogger()})
	heartbeatCtx, cancel := context.WithCancel(activityCtx)
	cancel()

	err := invoker.Heartbeat(heartbeatCtx, &commonpb.Payloads{Payloads: []*commonpb.Payload{{Data: []byte("details")}}}, false)

	require.Equal(t, context.Canceled, err)
}

// Later pages and stale cached contexts fail the task through the task's
// completion, which names the failure after the error it reports.
func (t *TaskHandlersTestSuite) TestHistoryPayloadErrorsAreUnwrappedInsideTheTask() {
	dc := converter.NewCodecDataConverter(converter.GetDefaultDataConverter(), unavailableCodec{})

	t.Run("later page", func() {
		eh := &history{workflowTask: &workflowTask{historyIterator: failingHistory(t.T(), dc)}}
		_, err := eh.getMoreEvents()
		t.Require().Error(err)
		t.ErrorIs(err, errCodecUnavailable)
		t.False(errors.As(err, new(*historyPayloadError)))
	})

	t.Run("stale cached context", func() {
		wth := newWorkflowTaskHandler(t.getTestWorkerExecutionParams(), nil, t.registry).(*workflowTaskHandlerImpl)
		w := &workflowExecutionContextImpl{
			wth:                    wth,
			workflowInfo:           &WorkflowInfo{WorkflowType: WorkflowType{Name: "workflow-type"}},
			previousStartedEventID: 3,
		}
		task := &workflowservice.PollWorkflowTaskQueueResponse{History: &historypb.History{Events: []*historypb.HistoryEvent{
			{EventId: 9, EventType: enumspb.EVENT_TYPE_WORKFLOW_TASK_STARTED},
		}}}
		err := w.ResetIfStale(task, failingHistory(t.T(), dc))
		t.Require().Error(err)
		t.ErrorIs(err, errCodecUnavailable)
		t.False(errors.As(err, new(*historyPayloadError)))
	})
}
