package internal

import (
	"context"
	"strings"
	"testing"
	"testing/synctest"
	"time"

	"github.com/golang/mock/gomock"
	"github.com/stretchr/testify/require"
	commonpb "go.temporal.io/api/common/v1"
	enumspb "go.temporal.io/api/enums/v1"
	historypb "go.temporal.io/api/history/v1"
	taskqueuepb "go.temporal.io/api/taskqueue/v1"
	"go.temporal.io/api/workflowservice/v1"
	"go.temporal.io/api/workflowservicemock/v1"
	"google.golang.org/grpc"
	"google.golang.org/protobuf/types/known/durationpb"

	"go.temporal.io/sdk/converter"
	"go.temporal.io/sdk/internal/common/metrics"
	"go.temporal.io/sdk/internal/extstore"
	ilog "go.temporal.io/sdk/internal/log"
)

// slowStorageDriver calls delay, then retrieves a string payload or fails with retrieveErr.
// It fails every store.
type slowStorageDriver struct {
	unavailableStorageDriver
	delay       func()
	retrieveErr error
}

func (d slowStorageDriver) Retrieve(_ converter.StorageDriverRetrieveContext, claims []converter.StorageDriverClaim) ([]*commonpb.Payload, error) {
	d.delay()
	if d.retrieveErr != nil {
		return nil, d.retrieveErr
	}
	payloads := make([]*commonpb.Payload, len(claims))
	for i := range claims {
		payload, err := converter.GetDefaultDataConverter().ToPayload("value")
		if err != nil {
			return nil, err
		}
		payloads[i] = payload
	}
	return payloads, nil
}

type workflowTaskDurationFixture struct {
	processor     *workflowTaskProcessor
	client        *workflowservicemock.MockWorkflowServiceClient
	metrics       *metrics.CapturingHandler
	logger        *ilog.MemoryLoggerWithoutWith
	storageParams extstore.StorageParameters
}

// newWorkflowTaskDurationFixture must be called in a synctest bubble, so that durations are exact.
func newWorkflowTaskDurationFixture(t *testing.T, driver converter.StorageDriver, workflow any) *workflowTaskDurationFixture {
	t.Helper()
	storageParams, err := extstore.ExternalStorageToParams(converter.ExternalStorage{
		Drivers:              []converter.StorageDriver{driver},
		PayloadSizeThreshold: 1,
	})
	require.NoError(t, err)
	f := &workflowTaskDurationFixture{
		client:        workflowservicemock.NewMockWorkflowServiceClient(gomock.NewController(t)),
		metrics:       metrics.NewCapturingHandler(),
		logger:        ilog.NewMemoryLoggerWithoutWith(),
		storageParams: storageParams,
	}
	stopCh := make(chan struct{})
	t.Cleanup(func() { close(stopCh) })
	params := workerExecutionParameters{
		cache:             newTestWorkerCache(t),
		Namespace:         "test-namespace",
		TaskQueue:         "task-queue",
		Logger:            f.logger,
		MetricsHandler:    f.metrics,
		WorkerStopChannel: stopCh,
		storageParams:     storageParams,
	}
	ensureRequiredParams(&params)
	params.inboundPayloadVisitor = newInboundPayloadVisitor(params.DataConverter, storageParams)

	registry := newRegistry()
	registry.RegisterWorkflowWithOptions(workflow, RegisterWorkflowOptions{Name: "workflow-type"})
	taskHandler := newWorkflowTaskHandler(params, nil, registry)
	laTunnel := newLocalActivityTunnel(stopCh)
	taskHandler.(*workflowTaskHandlerImpl).laTunnel = laTunnel
	laPoller := newLocalActivityPoller(params, laTunnel, nil, nil, stopCh)
	go func() {
		for {
			task, _ := laPoller.PollTask(pollerGroupLease{})
			if task == nil {
				return
			}
			_ = laPoller.ProcessTask(task)
		}
	}()
	f.processor = newWorkflowTaskProcessor(taskHandler, taskHandler, f.client, params, "")
	return f
}

func (f *workflowTaskDurationFixture) latency(t *testing.T) *metrics.CapturedTimer {
	t.Helper()
	for _, timer := range f.metrics.Timers() {
		if timer.Name == metrics.WorkflowTaskExecutionLatency {
			return timer
		}
	}
	require.Fail(t, "workflow task execution latency was not recorded")
	return nil
}

func (f *workflowTaskDurationFixture) slowTaskWarnings() []string {
	var warnings []string
	for _, line := range f.logger.Lines() {
		if strings.Contains(line, "[TMPRL1104]") {
			warnings = append(warnings, line)
		}
	}
	return warnings
}

func durationTestTask(token string, startedEventID, previousStartedEventID int64, events ...*historypb.HistoryEvent) *workflowservice.PollWorkflowTaskQueueResponse {
	return &workflowservice.PollWorkflowTaskQueueResponse{
		TaskToken:              []byte(token),
		Attempt:                1,
		StartedEventId:         startedEventID,
		PreviousStartedEventId: previousStartedEventID,
		WorkflowExecution:      &commonpb.WorkflowExecution{WorkflowId: "workflow-id", RunId: "run-id"},
		WorkflowType:           &commonpb.WorkflowType{Name: "workflow-type"},
		History:                &historypb.History{Events: events},
	}
}

func durationTestStartedEvent(input *commonpb.Payload) *historypb.HistoryEvent {
	return createTestEventWorkflowExecutionStarted(1, &historypb.WorkflowExecutionStartedEventAttributes{
		WorkflowType:        &commonpb.WorkflowType{Name: "workflow-type"},
		WorkflowTaskTimeout: durationpb.New(10 * time.Second),
		TaskQueue:           &taskqueuepb.TaskQueue{Name: "task-queue"},
		Input:               &commonpb.Payloads{Payloads: []*commonpb.Payload{input}},
	})
}

func TestWorkflowTaskDurationIncludesDownloads(t *testing.T) {
	const delay = 6 * time.Second

	for _, tc := range []struct {
		name        string
		retrieveErr error
		// stickyMiss sends a partial history, so the worker downloads the first page itself.
		stickyMiss bool
		// laterPage puts the reference in the second page of history.
		laterPage bool
	}{
		{name: "task history"},
		{name: "sticky cache miss", stickyMiss: true},
		{name: "later history page", laterPage: true},
		{name: "failed task history", retrieveErr: errStorageUnavailable},
		{name: "failed sticky cache miss", stickyMiss: true, retrieveErr: errStorageUnavailable},
		{name: "failed later history page", laterPage: true, retrieveErr: errStorageUnavailable},
	} {
		t.Run(tc.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				f := newWorkflowTaskDurationFixture(t,
					slowStorageDriver{delay: func() { time.Sleep(delay) }, retrieveErr: tc.retrieveErr},
					func(Context, string) error { return nil })

				input := encodedReference(t, passThroughCodec{})
				startedEventID := int64(3)
				events := []*historypb.HistoryEvent{
					durationTestStartedEvent(input),
					createTestEventWorkflowTaskScheduled(2, &historypb.WorkflowTaskScheduledEventAttributes{}),
					createTestEventWorkflowTaskStarted(3),
				}
				page := &historypb.History{Events: events}
				if tc.laterPage {
					plain, err := converter.GetDefaultDataConverter().ToPayload("value")
					require.NoError(t, err)
					startedEventID = 7
					events = []*historypb.HistoryEvent{
						durationTestStartedEvent(plain),
						createTestEventWorkflowTaskScheduled(2, &historypb.WorkflowTaskScheduledEventAttributes{}),
						createTestEventWorkflowTaskStarted(3),
					}
					page = &historypb.History{Events: []*historypb.HistoryEvent{
						createTestEventWorkflowTaskFailed(4, &historypb.WorkflowTaskFailedEventAttributes{ScheduledEventId: 2}),
						createTestEventWorkflowExecutionSignaledWithPayload(5, "signal",
							&commonpb.Payloads{Payloads: []*commonpb.Payload{input}}),
						createTestEventWorkflowTaskScheduled(6, &historypb.WorkflowTaskScheduledEventAttributes{}),
						createTestEventWorkflowTaskStarted(7),
					}}
				}
				if tc.stickyMiss {
					events = events[2:]
				}
				task := durationTestTask("token", startedEventID, 0, events...)
				workflowTask := f.processor.toWorkflowTask(task)
				hasNextPage := tc.laterPage
				workflowTask.historyIterator.(*retrievingHistoryIterator).inner = MockHistoryIterator{
					ResetImpl:       func() {},
					HasNextPageImpl: func() bool { return hasNextPage },
					GetNextPageImpl: func() (*historypb.History, error) {
						hasNextPage = false
						return page, nil
					},
				}

				if tc.retrieveErr != nil {
					f.client.EXPECT().RespondWorkflowTaskFailed(gomock.Any(), gomock.Any()).
						Return(&workflowservice.RespondWorkflowTaskFailedResponse{}, nil)
				} else {
					f.client.EXPECT().RespondWorkflowTaskCompleted(gomock.Any(), gomock.Any()).
						Return(&workflowservice.RespondWorkflowTaskCompletedResponse{}, nil)
				}

				require.NoError(t, f.processor.processWorkflowTask(workflowTask))

				require.Equal(t, int64(1), f.latency(t).Count())
				require.Equal(t, delay, f.latency(t).Value())
				warnings := f.slowTaskWarnings()
				require.Len(t, warnings, 1)
				require.Contains(t, warnings[0], "WorkflowTaskDuration 6s")
				if tc.retrieveErr == nil {
					require.Contains(t, warnings[0], "PayloadDownloadCount 1 ")
					require.Contains(t, warnings[0], "PayloadDownloadDuration 6s")
				}
			})
		})
	}
}

func TestWorkflowTaskDurationAfterLocalActivityHeartbeat(t *testing.T) {
	for _, tc := range []struct {
		name string
		// storeFails makes the completion after the heartbeat fail to store the workflow's result.
		storeFails bool
	}{
		{name: "completed"},
		{name: "failed", storeFails: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				// The download ends at 4s, the heartbeat is due at 80% of the 10s task timeout, and
				// the local activity ends at 14s.
				f := newWorkflowTaskDurationFixture(t,
					slowStorageDriver{delay: func() { time.Sleep(4 * time.Second) }},
					func(ctx Context, input string) (string, error) {
						ctx = WithLocalActivityOptions(ctx, LocalActivityOptions{StartToCloseTimeout: time.Minute})
						err := ExecuteLocalActivity(ctx, func(context.Context) error {
							time.Sleep(10 * time.Second)
							return nil
						}).Get(ctx, nil)
						return input, err
					})
				start := time.Now()

				heartbeat := f.client.EXPECT().RespondWorkflowTaskCompleted(gomock.Any(), gomock.Any()).DoAndReturn(
					func(_ context.Context, req *workflowservice.RespondWorkflowTaskCompletedRequest, _ ...grpc.CallOption) (*workflowservice.RespondWorkflowTaskCompletedResponse, error) {
						require.Equal(t, "token-1", string(req.TaskToken))
						require.Equal(t, 8*time.Second, time.Since(start))
						if tc.storeFails {
							f.processor.outboundPayloadVisitor = extstore.NewExternalStorageVisitor(f.storageParams)
						}
						return &workflowservice.RespondWorkflowTaskCompletedResponse{
							WorkflowTask: durationTestTask("token-2", 6, 3,
								createTestEventWorkflowTaskCompleted(4, &historypb.WorkflowTaskCompletedEventAttributes{ScheduledEventId: 2, StartedEventId: 3}),
								createTestEventWorkflowTaskScheduled(5, &historypb.WorkflowTaskScheduledEventAttributes{}),
								createTestEventWorkflowTaskStarted(6)),
						}, nil
					})
				if tc.storeFails {
					f.client.EXPECT().RespondWorkflowTaskFailed(gomock.Any(), gomock.Any()).DoAndReturn(
						func(_ context.Context, req *workflowservice.RespondWorkflowTaskFailedRequest, _ ...grpc.CallOption) (*workflowservice.RespondWorkflowTaskFailedResponse, error) {
							require.Equal(t, "token-2", string(req.TaskToken))
							require.Equal(t, enumspb.WORKFLOW_TASK_FAILED_CAUSE_EXTERNAL_STORAGE_FAILURE, req.Cause)
							return &workflowservice.RespondWorkflowTaskFailedResponse{}, nil
						}).After(heartbeat)
				} else {
					f.client.EXPECT().RespondWorkflowTaskCompleted(gomock.Any(), gomock.Any()).DoAndReturn(
						func(_ context.Context, req *workflowservice.RespondWorkflowTaskCompletedRequest, _ ...grpc.CallOption) (*workflowservice.RespondWorkflowTaskCompletedResponse, error) {
							require.Equal(t, "token-2", string(req.TaskToken))
							return &workflowservice.RespondWorkflowTaskCompletedResponse{}, nil
						}).After(heartbeat)
				}

				task := durationTestTask("token-1", 3, 0,
					durationTestStartedEvent(encodedReference(t, passThroughCodec{})),
					createTestEventWorkflowTaskScheduled(2, &historypb.WorkflowTaskScheduledEventAttributes{}),
					createTestEventWorkflowTaskStarted(3))
				require.NoError(t, f.processor.processWorkflowTask(f.processor.toWorkflowTask(task)))

				require.Equal(t, int64(2), f.latency(t).Count())
				require.Equal(t, 6*time.Second, f.latency(t).Value())
				warnings := f.slowTaskWarnings()
				require.Len(t, warnings, 2)
				require.Contains(t, warnings[0], "[TMPRL1104] run-id:4:1 ")
				require.Contains(t, warnings[0], "WorkflowTaskDuration 8s")
				require.Contains(t, warnings[0], "PayloadDownloadDuration 4s")
				require.Contains(t, warnings[1], "[TMPRL1104] run-id:7:1 ")
				require.Contains(t, warnings[1], "WorkflowTaskDuration 6s")
				require.NotContains(t, warnings[1], "PayloadDownload")
			})
		})
	}
}

func TestWorkflowTaskDurationOfTaskReturnedByCompletion(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		f := newWorkflowTaskDurationFixture(t,
			slowStorageDriver{delay: func() { time.Sleep(6 * time.Second) }},
			func(ctx Context, _ string) error {
				GetSignalChannel(ctx, "signal").Receive(ctx, nil)
				return nil
			})

		// Each task downloads one payload.
		first := f.client.EXPECT().RespondWorkflowTaskCompleted(gomock.Any(), gomock.Any()).
			Return(&workflowservice.RespondWorkflowTaskCompletedResponse{
				WorkflowTask: durationTestTask("token-2", 7, 3,
					createTestEventWorkflowTaskCompleted(4, &historypb.WorkflowTaskCompletedEventAttributes{ScheduledEventId: 2, StartedEventId: 3}),
					createTestEventWorkflowExecutionSignaledWithPayload(5, "signal",
						&commonpb.Payloads{Payloads: []*commonpb.Payload{encodedReference(t, passThroughCodec{})}}),
					createTestEventWorkflowTaskScheduled(6, &historypb.WorkflowTaskScheduledEventAttributes{}),
					createTestEventWorkflowTaskStarted(7)),
			}, nil)
		f.client.EXPECT().RespondWorkflowTaskCompleted(gomock.Any(), gomock.Any()).
			Return(&workflowservice.RespondWorkflowTaskCompletedResponse{}, nil).After(first)

		task := durationTestTask("token-1", 3, 0,
			durationTestStartedEvent(encodedReference(t, passThroughCodec{})),
			createTestEventWorkflowTaskScheduled(2, &historypb.WorkflowTaskScheduledEventAttributes{}),
			createTestEventWorkflowTaskStarted(3))
		require.NoError(t, f.processor.processWorkflowTask(f.processor.toWorkflowTask(task)))

		require.Equal(t, int64(2), f.latency(t).Count())
		warnings := f.slowTaskWarnings()
		require.Len(t, warnings, 2)
		for i, id := range []string{"run-id:4:1", "run-id:8:1"} {
			require.Contains(t, warnings[i], "[TMPRL1104] "+id+" ")
			require.Contains(t, warnings[i], "WorkflowTaskDuration 6s")
			require.Contains(t, warnings[i], "PayloadDownloadCount 1 ")
			require.Contains(t, warnings[i], "PayloadDownloadDuration 6s")
		}
	})
}
