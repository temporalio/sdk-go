package internal

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"strconv"
	"sync"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	"github.com/golang/mock/gomock"
	"github.com/google/uuid"
	"github.com/stretchr/testify/require"
	"github.com/stretchr/testify/suite"
	"google.golang.org/protobuf/proto"
	"google.golang.org/protobuf/types/known/durationpb"
	"google.golang.org/protobuf/types/known/timestamppb"

	commandpb "go.temporal.io/api/command/v1"
	commonpb "go.temporal.io/api/common/v1"
	enumspb "go.temporal.io/api/enums/v1"
	historypb "go.temporal.io/api/history/v1"
	protocolpb "go.temporal.io/api/protocol/v1"
	"go.temporal.io/api/proxy"
	querypb "go.temporal.io/api/query/v1"
	"go.temporal.io/api/sdk/v1"
	"go.temporal.io/api/serviceerror"
	taskqueuepb "go.temporal.io/api/taskqueue/v1"
	updatepb "go.temporal.io/api/update/v1"
	"go.temporal.io/api/workflowservice/v1"
	"go.temporal.io/api/workflowservicemock/v1"

	"go.temporal.io/sdk/converter"
	"go.temporal.io/sdk/internal/common/cache"
	"go.temporal.io/sdk/internal/common/metrics"
	"go.temporal.io/sdk/internal/extstore"
	ilog "go.temporal.io/sdk/internal/log"
	"go.temporal.io/sdk/internal/protocol"
	"go.temporal.io/sdk/log"
)

const (
	testNamespace = "test-namespace"
)

type (
	TaskHandlersTestSuite struct {
		suite.Suite
		logger    log.Logger
		client    *WorkflowClient
		registry  *registry
		namespace string
	}
)

func registerWorkflows(r *registry) {
	r.RegisterWorkflowWithOptions(
		helloWorldWorkflowFunc,
		RegisterWorkflowOptions{Name: "HelloWorld_Workflow"},
	)
	r.RegisterWorkflowWithOptions(
		helloWorldWorkflowCancelFunc,
		RegisterWorkflowOptions{Name: "HelloWorld_WorkflowCancel"},
	)
	r.RegisterWorkflowWithOptions(
		returnPanicWorkflowFunc,
		RegisterWorkflowOptions{Name: "ReturnPanicWorkflow"},
	)
	r.RegisterWorkflowWithOptions(
		panicWorkflowFunc,
		RegisterWorkflowOptions{Name: "PanicWorkflow"},
	)
	r.RegisterWorkflowWithOptions(
		getWorkflowInfoWorkflowFunc,
		RegisterWorkflowOptions{Name: "GetWorkflowInfoWorkflow"},
	)
	r.RegisterWorkflowWithOptions(
		querySignalWorkflowFunc,
		RegisterWorkflowOptions{Name: "QuerySignalWorkflow"},
	)
	r.RegisterActivityWithOptions(
		greeterActivityFunc,
		RegisterActivityOptions{Name: "Greeter_Activity"},
	)
	r.RegisterWorkflowWithOptions(
		binaryChecksumWorkflowFunc,
		RegisterWorkflowOptions{Name: "BinaryChecksumWorkflow"},
	)
	r.RegisterWorkflowWithOptions(
		helloUpdateWorkflowFunc,
		RegisterWorkflowOptions{Name: "HelloUpdate_Workflow"},
	)
	r.RegisterWorkflowWithOptions(
		codecEncodeArgWorkflowFunc,
		RegisterWorkflowOptions{Name: "CodecEncodeArg_Workflow"},
	)
	r.RegisterWorkflowWithOptions(
		returnWorkflowTaskFailureMarkerWorkflowFunc,
		RegisterWorkflowOptions{Name: "ReturnWorkflowTaskFailureMarker_Workflow"},
	)
	r.RegisterWorkflowWithOptions(
		codecChildWorkflowArgWorkflowFunc,
		RegisterWorkflowOptions{Name: "CodecChildArg_Workflow"},
	)
	r.RegisterWorkflowWithOptions(
		codecIgnoreChildWorkflowArgWorkflowFunc,
		RegisterWorkflowOptions{Name: "CodecIgnoreChildArg_Workflow"},
	)
	r.RegisterWorkflowWithOptions(
		codecHandleChildWorkflowArgWorkflowFunc,
		RegisterWorkflowOptions{Name: "CodecHandleChildArg_Workflow"},
	)
	r.RegisterWorkflowWithOptions(
		codecSwallowActivityResultWorkflowFunc,
		RegisterWorkflowOptions{Name: "CodecSwallowActivityResult_Workflow"},
	)
	r.RegisterWorkflowWithOptions(
		codecSideEffectSummaryWorkflowFunc,
		RegisterWorkflowOptions{Name: "CodecSideEffectSummary_Workflow"},
	)
	r.RegisterWorkflowWithOptions(
		codecMutableSideEffectSummaryWorkflowFunc,
		RegisterWorkflowOptions{Name: "CodecMutableSideEffectSummary_Workflow"},
	)
}

const (
	sideEffectSummaryMatch        = "side-effect-summary"
	mutableSideEffectSummaryMatch = "mutable-side-effect-summary"
)

func codecSideEffectSummaryWorkflowFunc(ctx Context, _ []byte) error {
	SideEffectWithOptions(ctx, SideEffectOptions{Summary: sideEffectSummaryMatch}, func(Context) interface{} {
		return 1
	})
	return nil
}

func codecMutableSideEffectSummaryWorkflowFunc(ctx Context, _ []byte) error {
	MutableSideEffectWithOptions(ctx, "mse-id", MutableSideEffectOptions{Summary: mutableSideEffectSummaryMatch},
		func(Context) interface{} { return 1 },
		func(a, b interface{}) bool { return a == b },
	)
	return nil
}

func codecEncodeArgWorkflowFunc(ctx Context, _ []byte) error {
	ao := ActivityOptions{
		TaskQueue:              "taskQueue",
		ActivityID:             "0",
		ScheduleToStartTimeout: time.Minute,
		StartToCloseTimeout:    time.Minute,
	}
	ctx = WithActivityOptions(ctx, ao)
	return ExecuteActivity(ctx, "Greeter_Activity", []byte("arg")).Get(ctx, nil)
}

func codecChildWorkflowArgWorkflowFunc(ctx Context, _ []byte) error {
	cwo := ChildWorkflowOptions{
		WorkflowID:               "codec-child-1",
		WorkflowExecutionTimeout: time.Minute,
	}
	ctx = WithChildWorkflowOptions(ctx, cwo)
	return ExecuteChildWorkflow(ctx, "CodecEncodeArg_Workflow", []byte("arg")).Get(ctx, nil)
}

func codecIgnoreChildWorkflowArgWorkflowFunc(ctx Context, _ []byte) error {
	cwo := ChildWorkflowOptions{
		WorkflowID:               "codec-child-1",
		WorkflowExecutionTimeout: time.Minute,
	}
	ctx = WithChildWorkflowOptions(ctx, cwo)
	ExecuteChildWorkflow(ctx, "CodecEncodeArg_Workflow", []byte("arg"))
	return nil
}

func codecHandleChildWorkflowArgWorkflowFunc(ctx Context, _ []byte) error {
	cwo := ChildWorkflowOptions{
		WorkflowID:               "codec-child-1",
		WorkflowExecutionTimeout: time.Minute,
	}
	ctx = WithChildWorkflowOptions(ctx, cwo)
	_ = ExecuteChildWorkflow(ctx, "CodecEncodeArg_Workflow", []byte("arg")).Get(ctx, nil)
	return nil
}

func codecSwallowActivityResultWorkflowFunc(ctx Context, _ []byte) error {
	ao := ActivityOptions{
		TaskQueue:              "taskQueue",
		ActivityID:             "0",
		ScheduleToStartTimeout: time.Minute,
		StartToCloseTimeout:    time.Minute,
	}
	ctx = WithActivityOptions(ctx, ao)
	var result []byte
	_ = ExecuteActivity(ctx, "Greeter_Activity").Get(ctx, &result)
	return nil
}

func returnWorkflowTaskFailureMarkerWorkflowFunc(Context, []byte) error {
	return converter.NewWorkflowTaskFailureError(errors.New("returned directly by workflow code"))
}

func returnPanicWorkflowFunc(Context, []byte) error {
	return newPanicError("panicError", "stackTrace")
}

func panicWorkflowFunc(Context, []byte) error {
	panic("panicError")
}

func getWorkflowInfoWorkflowFunc(ctx Context, expectedLastCompletionResult string) (info *WorkflowInfo, err error) {
	result := GetWorkflowInfo(ctx)
	var lastCompletionResult string
	err = converter.GetDefaultDataConverter().FromPayloads(result.lastCompletionResult, &lastCompletionResult)
	if err != nil {
		return nil, err
	}
	if lastCompletionResult != expectedLastCompletionResult {
		return nil, errors.New("lastCompletionResult is not " + expectedLastCompletionResult)
	}
	return result, nil
}

// Test suite.
func (t *TaskHandlersTestSuite) SetupTest() {
}

func (t *TaskHandlersTestSuite) SetupSuite() {
	t.logger = ilog.NewDefaultLogger()
	registerWorkflows(t.registry)
	t.namespace = "default"
}

func (t *TaskHandlersTestSuite) TearDownTest() {
	PurgeStickyWorkflowCache()
}

func TestTaskHandlersTestSuite(t *testing.T) {
	suite.Run(t, &TaskHandlersTestSuite{
		registry: newRegistry(),
	})
}

func TestActivityCancellationCallbacksCancel(t *testing.T) {
	registry := newActivityCancellationCallbacks()
	taskToken := []byte{1, 2, 3}
	ctx, cancel := context.WithCancelCause(t.Context())

	unregister := registry.register(taskToken, cancel)
	require.True(t, registry.cancel([]byte{1, 2, 3}))
	require.True(t, IsCanceledError(context.Cause(ctx)))

	unregister()
	require.False(t, registry.cancel(taskToken))
}

func createTestEventWorkflowExecutionCompleted(eventID int64, attr *historypb.WorkflowExecutionCompletedEventAttributes) *historypb.HistoryEvent {
	return &historypb.HistoryEvent{
		EventId:    eventID,
		EventType:  enumspb.EVENT_TYPE_WORKFLOW_EXECUTION_COMPLETED,
		Attributes: &historypb.HistoryEvent_WorkflowExecutionCompletedEventAttributes{WorkflowExecutionCompletedEventAttributes: attr},
	}
}

func createTestEventWorkflowExecutionStarted(eventID int64, attr *historypb.WorkflowExecutionStartedEventAttributes) *historypb.HistoryEvent {
	return &historypb.HistoryEvent{
		EventId:    eventID,
		EventType:  enumspb.EVENT_TYPE_WORKFLOW_EXECUTION_STARTED,
		Attributes: &historypb.HistoryEvent_WorkflowExecutionStartedEventAttributes{WorkflowExecutionStartedEventAttributes: attr},
	}
}

func createTestEventMarkerRecorded(eventID int64, attr *historypb.MarkerRecordedEventAttributes) *historypb.HistoryEvent {
	return &historypb.HistoryEvent{
		EventId:    eventID,
		EventType:  enumspb.EVENT_TYPE_MARKER_RECORDED,
		Attributes: &historypb.HistoryEvent_MarkerRecordedEventAttributes{MarkerRecordedEventAttributes: attr},
	}
}

func createTestEventActivityTaskScheduled(eventID int64, attr *historypb.ActivityTaskScheduledEventAttributes) *historypb.HistoryEvent {
	return &historypb.HistoryEvent{
		EventId:    eventID,
		EventType:  enumspb.EVENT_TYPE_ACTIVITY_TASK_SCHEDULED,
		Attributes: &historypb.HistoryEvent_ActivityTaskScheduledEventAttributes{ActivityTaskScheduledEventAttributes: attr},
	}
}

func createTestEventActivityTaskCancelRequested(eventID int64, attr *historypb.ActivityTaskCancelRequestedEventAttributes) *historypb.HistoryEvent {
	return &historypb.HistoryEvent{
		EventId:    eventID,
		EventType:  enumspb.EVENT_TYPE_ACTIVITY_TASK_CANCEL_REQUESTED,
		Attributes: &historypb.HistoryEvent_ActivityTaskCancelRequestedEventAttributes{ActivityTaskCancelRequestedEventAttributes: attr},
	}
}

func createTestEventActivityTaskStarted(eventID int64, attr *historypb.ActivityTaskStartedEventAttributes) *historypb.HistoryEvent {
	return &historypb.HistoryEvent{
		EventId:    eventID,
		EventType:  enumspb.EVENT_TYPE_ACTIVITY_TASK_STARTED,
		Attributes: &historypb.HistoryEvent_ActivityTaskStartedEventAttributes{ActivityTaskStartedEventAttributes: attr},
	}
}

func createTestEventActivityTaskCompleted(eventID int64, attr *historypb.ActivityTaskCompletedEventAttributes) *historypb.HistoryEvent {
	return &historypb.HistoryEvent{
		EventId:    eventID,
		EventType:  enumspb.EVENT_TYPE_ACTIVITY_TASK_COMPLETED,
		Attributes: &historypb.HistoryEvent_ActivityTaskCompletedEventAttributes{ActivityTaskCompletedEventAttributes: attr},
	}
}

func createTestEventActivityTaskTimedOut(eventID int64, attr *historypb.ActivityTaskTimedOutEventAttributes) *historypb.HistoryEvent {
	return &historypb.HistoryEvent{
		EventId:    eventID,
		EventType:  enumspb.EVENT_TYPE_ACTIVITY_TASK_TIMED_OUT,
		Attributes: &historypb.HistoryEvent_ActivityTaskTimedOutEventAttributes{ActivityTaskTimedOutEventAttributes: attr},
	}
}

func createTestEventWorkflowTaskScheduled(eventID int64, attr *historypb.WorkflowTaskScheduledEventAttributes) *historypb.HistoryEvent {
	return &historypb.HistoryEvent{
		EventId:    eventID,
		EventType:  enumspb.EVENT_TYPE_WORKFLOW_TASK_SCHEDULED,
		Attributes: &historypb.HistoryEvent_WorkflowTaskScheduledEventAttributes{WorkflowTaskScheduledEventAttributes: attr},
	}
}

func createTestEventWorkflowTaskStarted(eventID int64) *historypb.HistoryEvent {
	return &historypb.HistoryEvent{
		EventId:   eventID,
		EventType: enumspb.EVENT_TYPE_WORKFLOW_TASK_STARTED,
	}
}

func createTestEventWorkflowExecutionSignaled(eventID int64, signalName string) *historypb.HistoryEvent {
	return createTestEventWorkflowExecutionSignaledWithPayload(eventID, signalName, nil)
}

func createTestEventWorkflowExecutionSignaledWithPayload(eventID int64, signalName string, payloads *commonpb.Payloads) *historypb.HistoryEvent {
	return &historypb.HistoryEvent{
		EventId:   eventID,
		EventType: enumspb.EVENT_TYPE_WORKFLOW_EXECUTION_SIGNALED,
		Attributes: &historypb.HistoryEvent_WorkflowExecutionSignaledEventAttributes{WorkflowExecutionSignaledEventAttributes: &historypb.WorkflowExecutionSignaledEventAttributes{
			SignalName: signalName,
			Input:      payloads,
			Identity:   "test-identity",
		}},
	}
}

func createTestEventWorkflowTaskCompleted(eventID int64, attr *historypb.WorkflowTaskCompletedEventAttributes) *historypb.HistoryEvent {
	return &historypb.HistoryEvent{
		EventId:    eventID,
		EventType:  enumspb.EVENT_TYPE_WORKFLOW_TASK_COMPLETED,
		Attributes: &historypb.HistoryEvent_WorkflowTaskCompletedEventAttributes{WorkflowTaskCompletedEventAttributes: attr},
	}
}

func createTestEventWorkflowTaskFailed(eventID int64, attr *historypb.WorkflowTaskFailedEventAttributes) *historypb.HistoryEvent {
	return &historypb.HistoryEvent{
		EventId:    eventID,
		EventType:  enumspb.EVENT_TYPE_WORKFLOW_TASK_FAILED,
		Attributes: &historypb.HistoryEvent_WorkflowTaskFailedEventAttributes{WorkflowTaskFailedEventAttributes: attr},
	}
}

func createTestEventWorkflowTaskTimedOut(eventID int64, attr *historypb.WorkflowTaskTimedOutEventAttributes) *historypb.HistoryEvent {
	return &historypb.HistoryEvent{
		EventId:    eventID,
		EventType:  enumspb.EVENT_TYPE_WORKFLOW_TASK_TIMED_OUT,
		Attributes: &historypb.HistoryEvent_WorkflowTaskTimedOutEventAttributes{WorkflowTaskTimedOutEventAttributes: attr},
	}
}

func createTestEventSignalExternalWorkflowExecutionFailed(eventID int64, attr *historypb.SignalExternalWorkflowExecutionFailedEventAttributes) *historypb.HistoryEvent {
	return &historypb.HistoryEvent{
		EventId:    eventID,
		EventType:  enumspb.EVENT_TYPE_SIGNAL_EXTERNAL_WORKFLOW_EXECUTION_FAILED,
		Attributes: &historypb.HistoryEvent_SignalExternalWorkflowExecutionFailedEventAttributes{SignalExternalWorkflowExecutionFailedEventAttributes: attr},
	}
}

func createTestEventStartChildWorkflowExecutionInitiated(eventID int64, attr *historypb.StartChildWorkflowExecutionInitiatedEventAttributes) *historypb.HistoryEvent {
	return &historypb.HistoryEvent{
		EventId:    eventID,
		EventType:  enumspb.EVENT_TYPE_START_CHILD_WORKFLOW_EXECUTION_INITIATED,
		Attributes: &historypb.HistoryEvent_StartChildWorkflowExecutionInitiatedEventAttributes{StartChildWorkflowExecutionInitiatedEventAttributes: attr},
	}
}

func createTestEventChildWorkflowExecutionStarted(eventID int64, attr *historypb.ChildWorkflowExecutionStartedEventAttributes) *historypb.HistoryEvent {
	return &historypb.HistoryEvent{
		EventId:    eventID,
		EventType:  enumspb.EVENT_TYPE_CHILD_WORKFLOW_EXECUTION_STARTED,
		Attributes: &historypb.HistoryEvent_ChildWorkflowExecutionStartedEventAttributes{ChildWorkflowExecutionStartedEventAttributes: attr},
	}
}

func createTestEventStartChildWorkflowExecutionFailed(eventID int64, attr *historypb.StartChildWorkflowExecutionFailedEventAttributes) *historypb.HistoryEvent {
	return &historypb.HistoryEvent{
		EventId:    eventID,
		EventType:  enumspb.EVENT_TYPE_START_CHILD_WORKFLOW_EXECUTION_FAILED,
		Attributes: &historypb.HistoryEvent_StartChildWorkflowExecutionFailedEventAttributes{StartChildWorkflowExecutionFailedEventAttributes: attr},
	}
}

func createTestEventRequestCancelExternalWorkflowExecutionInitiated(eventID int64, attr *historypb.RequestCancelExternalWorkflowExecutionInitiatedEventAttributes) *historypb.HistoryEvent {
	return &historypb.HistoryEvent{
		EventId:    eventID,
		EventType:  enumspb.EVENT_TYPE_REQUEST_CANCEL_EXTERNAL_WORKFLOW_EXECUTION_INITIATED,
		Attributes: &historypb.HistoryEvent_RequestCancelExternalWorkflowExecutionInitiatedEventAttributes{RequestCancelExternalWorkflowExecutionInitiatedEventAttributes: attr},
	}
}

func createTestEventWorkflowExecutionCancelRequested(eventID int64, attr *historypb.WorkflowExecutionCancelRequestedEventAttributes) *historypb.HistoryEvent {
	return &historypb.HistoryEvent{
		EventId:    eventID,
		EventType:  enumspb.EVENT_TYPE_WORKFLOW_EXECUTION_CANCEL_REQUESTED,
		Attributes: &historypb.HistoryEvent_WorkflowExecutionCancelRequestedEventAttributes{WorkflowExecutionCancelRequestedEventAttributes: attr},
	}
}

func createTestEventExternalWorkflowExecutionCancelRequested(eventID int64, attr *historypb.ExternalWorkflowExecutionCancelRequestedEventAttributes) *historypb.HistoryEvent {
	return &historypb.HistoryEvent{
		EventId:    eventID,
		EventType:  enumspb.EVENT_TYPE_EXTERNAL_WORKFLOW_EXECUTION_CANCEL_REQUESTED,
		Attributes: &historypb.HistoryEvent_ExternalWorkflowExecutionCancelRequestedEventAttributes{ExternalWorkflowExecutionCancelRequestedEventAttributes: attr},
	}
}

func createTestEventChildWorkflowExecutionCanceled(eventID int64, attr *historypb.ChildWorkflowExecutionCanceledEventAttributes) *historypb.HistoryEvent {
	return &historypb.HistoryEvent{
		EventId:    eventID,
		EventType:  enumspb.EVENT_TYPE_CHILD_WORKFLOW_EXECUTION_CANCELED,
		Attributes: &historypb.HistoryEvent_ChildWorkflowExecutionCanceledEventAttributes{ChildWorkflowExecutionCanceledEventAttributes: attr},
	}
}

func createTestEventWorkflowExecutionUpdateAdmitted(eventID int64, attr *historypb.WorkflowExecutionUpdateAdmittedEventAttributes) *historypb.HistoryEvent {
	return &historypb.HistoryEvent{
		EventId:    eventID,
		EventType:  enumspb.EVENT_TYPE_WORKFLOW_EXECUTION_UPDATE_ADMITTED,
		Attributes: &historypb.HistoryEvent_WorkflowExecutionUpdateAdmittedEventAttributes{WorkflowExecutionUpdateAdmittedEventAttributes: attr},
	}
}

func createTestEventWorkflowExecutionUpdateAccepted(eventID int64, attr *historypb.WorkflowExecutionUpdateAcceptedEventAttributes) *historypb.HistoryEvent {
	return &historypb.HistoryEvent{
		EventId:    eventID,
		EventType:  enumspb.EVENT_TYPE_WORKFLOW_EXECUTION_UPDATE_ACCEPTED,
		Attributes: &historypb.HistoryEvent_WorkflowExecutionUpdateAcceptedEventAttributes{WorkflowExecutionUpdateAcceptedEventAttributes: attr},
	}
}

func createTestEventVersionMarker(eventID int64, workflowTaskCompletedID int64, changeID string, version Version) *historypb.HistoryEvent {
	changeIDPayload, err := converter.GetDefaultDataConverter().ToPayloads(changeID)
	if err != nil {
		panic(err)
	}

	versionPayload, err := converter.GetDefaultDataConverter().ToPayloads(version)
	if err != nil {
		panic(err)
	}

	return &historypb.HistoryEvent{
		EventId:   eventID,
		EventType: enumspb.EVENT_TYPE_MARKER_RECORDED,
		Attributes: &historypb.HistoryEvent_MarkerRecordedEventAttributes{
			MarkerRecordedEventAttributes: &historypb.MarkerRecordedEventAttributes{
				MarkerName: versionMarkerName,
				Details: map[string]*commonpb.Payloads{
					versionMarkerChangeIDName: changeIDPayload,
					versionMarkerDataName:     versionPayload,
				},
				WorkflowTaskCompletedEventId: workflowTaskCompletedID,
			},
		},
	}
}

func createTestEventSideEffectMarker(eventID int64, workflowTaskCompletedID int64, sideEffectID int64, result int) *historypb.HistoryEvent {
	sideEffectIDPayload, err := converter.GetDefaultDataConverter().ToPayloads(sideEffectID)
	if err != nil {
		panic(err)
	}

	resultPayload, err := converter.GetDefaultDataConverter().ToPayloads(result)
	if err != nil {
		panic(err)
	}

	return &historypb.HistoryEvent{
		EventId:   eventID,
		EventType: enumspb.EVENT_TYPE_MARKER_RECORDED,
		Attributes: &historypb.HistoryEvent_MarkerRecordedEventAttributes{
			MarkerRecordedEventAttributes: &historypb.MarkerRecordedEventAttributes{
				MarkerName: sideEffectMarkerName,
				Details: map[string]*commonpb.Payloads{
					sideEffectMarkerIDName:   sideEffectIDPayload,
					sideEffectMarkerDataName: resultPayload,
				},
				WorkflowTaskCompletedEventId: workflowTaskCompletedID,
			},
		},
	}
}

func createTestUpsertWorkflowSearchAttributesForChangeVersion(eventID int64, workflowTaskCompletedID int64, changeID string, version Version) *historypb.HistoryEvent {
	searchAttributes, _ := validateAndSerializeSearchAttributes(createSearchAttributesForChangeVersion(changeID, version, nil))

	return &historypb.HistoryEvent{
		EventId:   eventID,
		EventType: enumspb.EVENT_TYPE_UPSERT_WORKFLOW_SEARCH_ATTRIBUTES,
		Attributes: &historypb.HistoryEvent_UpsertWorkflowSearchAttributesEventAttributes{
			UpsertWorkflowSearchAttributesEventAttributes: &historypb.UpsertWorkflowSearchAttributesEventAttributes{
				SearchAttributes:             searchAttributes,
				WorkflowTaskCompletedEventId: workflowTaskCompletedID,
			},
		},
	}
}

func createTestProtocolMessageUpdateRequest(ID string, eventID int64, request *updatepb.Request) *protocolpb.Message {
	return &protocolpb.Message{
		Id:                 uuid.NewString(),
		ProtocolInstanceId: ID,
		SequencingId:       &protocolpb.Message_EventId{EventId: eventID},
		Body:               protocol.MustMarshalAny(request),
	}
}

func createWorkflowTask(
	events []*historypb.HistoryEvent,
	previousStartEventID int64,
	workflowName string,
) *workflowservice.PollWorkflowTaskQueueResponse {
	return createWorkflowTaskWithQueries(events, previousStartEventID, workflowName, nil, true)
}

func createWorkflowTaskWithQueries(
	events []*historypb.HistoryEvent,
	previousStartEventID int64,
	workflowName string,
	queries map[string]*querypb.WorkflowQuery,
	addEvents bool,
) *workflowservice.PollWorkflowTaskQueueResponse {
	eventsCopy := make([]*historypb.HistoryEvent, len(events))
	copy(eventsCopy, events)
	if addEvents {
		nextEventID := eventsCopy[len(eventsCopy)-1].EventId + 1
		eventsCopy = append(eventsCopy, createTestEventWorkflowTaskScheduled(nextEventID,
			&historypb.WorkflowTaskScheduledEventAttributes{TaskQueue: &taskqueuepb.TaskQueue{Name: "taskQueue"}}))
		eventsCopy = append(eventsCopy, createTestEventWorkflowTaskStarted(nextEventID+1))
	}
	return &workflowservice.PollWorkflowTaskQueueResponse{
		PreviousStartedEventId: previousStartEventID,
		WorkflowType:           &commonpb.WorkflowType{Name: workflowName},
		History:                &historypb.History{Events: eventsCopy},
		WorkflowExecution: &commonpb.WorkflowExecution{
			WorkflowId: "fake-workflow-id",
			RunId:      uuid.NewString(),
		},
		Queries: queries,
	}
}

func createQueryTask(
	events []*historypb.HistoryEvent,
	previousStartEventID int64,
	workflowName string,
	queryType string,
) *workflowservice.PollWorkflowTaskQueueResponse {
	task := createWorkflowTaskWithQueries(events, previousStartEventID, workflowName, nil, false)
	task.Query = &querypb.WorkflowQuery{
		QueryType: queryType,
	}
	return task
}

func createTestEventTimerStarted(eventID int64, id int) *historypb.HistoryEvent {
	timerID := fmt.Sprintf("%v", id)
	attr := &historypb.TimerStartedEventAttributes{
		TimerId:                      timerID,
		StartToFireTimeout:           nil,
		WorkflowTaskCompletedEventId: 0,
	}
	return &historypb.HistoryEvent{
		EventId:    eventID,
		EventType:  enumspb.EVENT_TYPE_TIMER_STARTED,
		Attributes: &historypb.HistoryEvent_TimerStartedEventAttributes{TimerStartedEventAttributes: attr},
	}
}

func createTestEventTimerFired(eventID int64, id int) *historypb.HistoryEvent {
	timerID := fmt.Sprintf("%v", id)
	attr := &historypb.TimerFiredEventAttributes{
		TimerId: timerID,
	}

	return &historypb.HistoryEvent{
		EventId:    eventID,
		EventType:  enumspb.EVENT_TYPE_TIMER_FIRED,
		Attributes: &historypb.HistoryEvent_TimerFiredEventAttributes{TimerFiredEventAttributes: attr},
	}
}

func createTestEventTimerCanceled(eventID int64, id int) *historypb.HistoryEvent {
	timerID := fmt.Sprintf("%v", id)
	attr := &historypb.TimerCanceledEventAttributes{
		TimerId: timerID,
	}

	return &historypb.HistoryEvent{
		EventId:    eventID,
		EventType:  enumspb.EVENT_TYPE_TIMER_CANCELED,
		Attributes: &historypb.HistoryEvent_TimerCanceledEventAttributes{TimerCanceledEventAttributes: attr},
	}
}

var testWorkflowTaskTaskqueue = "tq1"

func (t *TaskHandlersTestSuite) getTestWorkerExecutionParams() workerExecutionParameters {
	cache := newTestWorkerCache(t.T())
	return workerExecutionParameters{
		TaskQueue:        testWorkflowTaskTaskqueue,
		Namespace:        testNamespace,
		Identity:         "test-id-1",
		MetricsHandler:   metrics.NopHandler,
		Logger:           t.logger,
		FailureConverter: GetDefaultFailureConverter(),
		cache:            cache,
		capabilities: &workflowservice.GetSystemInfoResponse_Capabilities{
			SignalAndQueryHeader:            true,
			InternalErrorDifferentiation:    true,
			ActivityFailureIncludeHeartbeat: true,
			SupportsSchedules:               true,
			EncodedFailureAttributes:        true,
			UpsertMemo:                      true,
			EagerWorkflowStart:              true,
			SdkMetadata:                     true,
		},
	}
}

func (t *TaskHandlersTestSuite) mustWorkflowContextImpl(
	task *workflowTask,
	cm WorkflowContextManager,
) *workflowExecutionContextImpl {
	wfctx, err := cm.GetOrCreateWorkflowContext(task.task, task.historyIterator)
	t.Require().NoError(err)
	return wfctx
}

func (t *TaskHandlersTestSuite) testWorkflowTaskWorkflowExecutionStartedHelper(params workerExecutionParameters) {
	testEvents := []*historypb.HistoryEvent{
		createTestEventWorkflowExecutionStarted(1, &historypb.WorkflowExecutionStartedEventAttributes{TaskQueue: &taskqueuepb.TaskQueue{Name: testWorkflowTaskTaskqueue}}),
	}
	task := createWorkflowTask(testEvents, 0, "HelloWorld_Workflow")
	taskHandler := newWorkflowTaskHandler(params, nil, t.registry)
	wftask := workflowTask{task: task}
	wfctx := t.mustWorkflowContextImpl(&wftask, taskHandler)
	request, err := taskHandler.ProcessWorkflowTask(&wftask, wfctx, nil)
	wfctx.Unlock(err)
	response := request.rawRequest.(*workflowservice.RespondWorkflowTaskCompletedRequest)
	t.NoError(err)
	t.NotNil(response)
	t.Equal(params.namespaceWorker.controlTaskQueue(), response.WorkerControlTaskQueue)
	t.Equal(1, len(response.Commands))
	t.Equal(enumspb.COMMAND_TYPE_SCHEDULE_ACTIVITY_TASK, response.Commands[0].GetCommandType())
	t.NotNil(response.Commands[0].GetScheduleActivityTaskCommandAttributes())
}

func (t *TaskHandlersTestSuite) TestWorkflowTask_WorkerControlTaskQueue() {
	for _, running := range []bool{false, true} {
		t.Run(fmt.Sprintf("running=%v", running), func() {
			params := t.getTestWorkerExecutionParams()
			params.namespaceWorker = &sharedNamespaceWorker{
				workerControlTaskQueue: "temporal-sys/worker-commands/test-ns/grouping-key",
			}
			params.namespaceWorker.workerCommandsRunning.Store(running)
			t.testWorkflowTaskWorkflowExecutionStartedHelper(params)
		})
	}
}

func (t *TaskHandlersTestSuite) TestWorkflowTask_WorkflowExecutionStarted() {
	params := t.getTestWorkerExecutionParams()
	t.testWorkflowTaskWorkflowExecutionStartedHelper(params)
}

func (t *TaskHandlersTestSuite) TestReplayFlagAfterDeadlock() {
	synctest.Test(t.T(), func(st *testing.T) {
		resume := make(chan struct{})
		done := make(chan struct{})
		registry := newRegistry()
		const name = "ReplayFlagAfterDeadlock"
		registry.RegisterWorkflowWithOptions(func(ctx Context) error {
			defer close(done)
			logger := GetLogger(ctx)
			counter := GetMetricsHandler(ctx).Counter("after_timeout")
			<-resume
			logger.Info("after timeout")
			counter.Inc(1)
			return nil
		}, RegisterWorkflowOptions{Name: name})

		params := t.getTestWorkerExecutionParams()
		params.DeadlockDetectionTimeout = time.Second
		handler := newWorkflowTaskHandler(params, nil, registry)
		task := workflowTask{task: createWorkflowTask([]*historypb.HistoryEvent{
			createTestEventWorkflowExecutionStarted(1, &historypb.WorkflowExecutionStartedEventAttributes{
				TaskQueue: &taskqueuepb.TaskQueue{Name: testWorkflowTaskTaskqueue},
			}),
		}, 0, name)}
		wfctx := t.mustWorkflowContextImpl(&task, handler)
		_, err := handler.ProcessWorkflowTask(&task, wfctx, nil)
		close(resume) // let the timed-out workflow use its handles concurrently with cleanup
		wfctx.Unlock(err)
		require.ErrorContains(st, err, "TMPRL1101")
		<-done
	})
}

// TestFailWorkflowTaskOutput checks that under FailWorkflow, a deadlock timeout sends only the
// workflow failure and fails queries without running their handlers, while an ordinary panic
// still sends queued commands and answers queries.
func (t *TaskHandlersTestSuite) TestFailWorkflowTaskOutput() {
	for _, tc := range []struct {
		name      string
		deadlock  bool
		queryTask bool
	}{{"Deadlock", true, false}, {"DeadlockQueryTask", true, true}, {"OrdinaryPanic", false, false}} {
		t.Run(tc.name, func() {
			// The fake clock only advances when every goroutine is blocked, so the deadlock
			// timeout can't fire before the ordinary panic, however slow the machine is.
			synctest.Test(t.T(), func(st *testing.T) {
				r := require.New(st)
				done := make(chan struct{})
				queryRan := false
				registry := newRegistry()
				registry.RegisterWorkflowWithOptions(func(ctx Context) error {
					defer close(done)
					if err := SetQueryHandler(ctx, "state", func() (int, error) {
						queryRan = true
						return 1, nil
					}); err != nil {
						return err
					}
					NewTimer(ctx, time.Hour)
					if !tc.deadlock {
						panic("[TMPRL1101] user panic, not a detector timeout")
					}
					time.Sleep(2 * time.Second) // outlast the deadlock timeout
					return nil
				}, RegisterWorkflowOptions{Name: tc.name})

				params := t.getTestWorkerExecutionParams()
				params.WorkflowPanicPolicy = FailWorkflow
				params.DeadlockDetectionTimeout = time.Second
				handler := newWorkflowTaskHandler(params, nil, registry)
				events := []*historypb.HistoryEvent{
					createTestEventWorkflowExecutionStarted(1, &historypb.WorkflowExecutionStartedEventAttributes{
						TaskQueue: &taskqueuepb.TaskQueue{Name: testWorkflowTaskTaskqueue},
					}),
				}
				task := workflowTask{task: createWorkflowTaskWithQueries(
					events, 0, tc.name, map[string]*querypb.WorkflowQuery{"q": {QueryType: "state"}}, true)}
				if tc.queryTask {
					events = append(events,
						createTestEventWorkflowTaskScheduled(2, &historypb.WorkflowTaskScheduledEventAttributes{
							TaskQueue: &taskqueuepb.TaskQueue{Name: testWorkflowTaskTaskqueue},
						}),
						createTestEventWorkflowTaskStarted(3),
						createTestEventWorkflowTaskCompleted(4, &historypb.WorkflowTaskCompletedEventAttributes{ScheduledEventId: 2}),
					)
					task = workflowTask{task: createQueryTask(events, 3, tc.name, "state")}
				}
				wfctx := t.mustWorkflowContextImpl(&task, handler)
				completion, err := handler.ProcessWorkflowTask(&task, wfctx, nil)
				<-done
				wfctx.Unlock(err)
				if tc.queryTask {
					r.Nil(completion)
					r.ErrorContains(err, "TMPRL1101")
					r.False(queryRan)
					return
				}
				r.NoError(err)
				resp := completion.rawRequest.(*workflowservice.RespondWorkflowTaskCompletedRequest)
				if tc.deadlock {
					r.Len(resp.Commands, 1)
					r.Nil(resp.MeteringMetadata)
					r.Nil(resp.SdkMetadata)
					r.False(queryRan)
					r.Equal(enumspb.QUERY_RESULT_TYPE_FAILED, resp.QueryResults["q"].GetResultType())
					r.Contains(resp.QueryResults["q"].GetErrorMessage(), "TMPRL1101")
				} else {
					r.Len(resp.Commands, 2)
					r.Equal(enumspb.COMMAND_TYPE_START_TIMER, resp.Commands[0].GetCommandType())
					r.True(queryRan)
					r.Equal(enumspb.QUERY_RESULT_TYPE_ANSWERED, resp.QueryResults["q"].GetResultType())
				}
				last := resp.Commands[len(resp.Commands)-1]
				r.Equal(enumspb.COMMAND_TYPE_FAIL_WORKFLOW_EXECUTION, last.GetCommandType())
				r.Contains(last.GetFailWorkflowExecutionCommandAttributes().GetFailure().GetCause().GetMessage(), "TMPRL1101")
			})
		})
	}
}

func (t *TaskHandlersTestSuite) TestWorkflowTask_ReleasedCacheRunsUncached() {
	testEvents := []*historypb.HistoryEvent{
		createTestEventWorkflowExecutionStarted(1, &historypb.WorkflowExecutionStartedEventAttributes{
			TaskQueue: &taskqueuepb.TaskQueue{Name: testWorkflowTaskTaskqueue},
		}),
	}
	cache, lease := newWorkerCache(&sharedWorkerCache{}, &sync.Mutex{}, 10)
	lease.release()
	params := t.getTestWorkerExecutionParams()
	params.cache = cache
	taskHandler := newWorkflowTaskHandler(params, nil, t.registry)
	wftask := workflowTask{task: createWorkflowTask(testEvents, 0, "HelloWorld_Workflow")}

	wfctx := t.mustWorkflowContextImpl(&wftask, taskHandler)

	t.False(wfctx.cached)
	t.Zero(cache.getWorkflowCache().Size())
	wfctx.Unlock(nil)
	t.True(wfctx.IsDestroyed())
}

func (t *TaskHandlersTestSuite) TestWorkflowTask_WorkflowExecutionStartedWithDataConverter() {
	params := t.getTestWorkerExecutionParams()
	t.testWorkflowTaskWorkflowExecutionStartedHelper(params)
}

func (t *TaskHandlersTestSuite) TestWorkflowTask_BinaryChecksum() {
	taskQueue := "tq1"
	checksum1 := "chck1"
	checksum2 := "chck2"
	testEvents := []*historypb.HistoryEvent{
		createTestEventWorkflowExecutionStarted(1, &historypb.WorkflowExecutionStartedEventAttributes{TaskQueue: &taskqueuepb.TaskQueue{Name: taskQueue}}),
		createTestEventWorkflowTaskScheduled(2, &historypb.WorkflowTaskScheduledEventAttributes{TaskQueue: &taskqueuepb.TaskQueue{Name: taskQueue}}),
		createTestEventWorkflowTaskStarted(3),
		//lint:ignore SA1019 construct legacy history for replay compatibility
		createTestEventWorkflowTaskCompleted(4, &historypb.WorkflowTaskCompletedEventAttributes{ScheduledEventId: 2, BinaryChecksum: checksum1}),
		createTestEventTimerStarted(5, 5),
		createTestEventTimerFired(6, 5),
		createTestEventWorkflowTaskScheduled(7, &historypb.WorkflowTaskScheduledEventAttributes{TaskQueue: &taskqueuepb.TaskQueue{Name: taskQueue}}),
		createTestEventWorkflowTaskStarted(8),
		//lint:ignore SA1019 construct legacy history for replay compatibility
		createTestEventWorkflowTaskCompleted(9, &historypb.WorkflowTaskCompletedEventAttributes{ScheduledEventId: 7, BinaryChecksum: checksum2}),
		createTestEventTimerStarted(10, 10),
		createTestEventTimerFired(11, 10),
		createTestEventWorkflowTaskScheduled(12, &historypb.WorkflowTaskScheduledEventAttributes{TaskQueue: &taskqueuepb.TaskQueue{Name: taskQueue}}),
		createTestEventWorkflowTaskStarted(13),
	}
	task := createWorkflowTask(testEvents, 8, "BinaryChecksumWorkflow")
	params := t.getTestWorkerExecutionParams()
	taskHandler := newWorkflowTaskHandler(params, nil, t.registry)
	wftask := workflowTask{task: task}
	wfctx := t.mustWorkflowContextImpl(&wftask, taskHandler)
	request, err := taskHandler.ProcessWorkflowTask(&wftask, wfctx, nil)
	wfctx.Unlock(err)
	response := request.rawRequest.(*workflowservice.RespondWorkflowTaskCompletedRequest)

	t.NoError(err)
	t.NotNil(response)
	t.Equal(1, len(response.Commands))
	t.Equal(enumspb.COMMAND_TYPE_COMPLETE_WORKFLOW_EXECUTION, response.Commands[0].GetCommandType())
	checksumsPayload := response.Commands[0].GetCompleteWorkflowExecutionCommandAttributes().GetResult()
	var checksums []string
	_ = converter.GetDefaultDataConverter().FromPayloads(checksumsPayload, &checksums)
	t.Equal(3, len(checksums))
	t.Equal("chck1", checksums[0])
	t.Equal("chck2", checksums[1])
	t.Equal(getBinaryChecksum(), checksums[2])
}

func (t *TaskHandlersTestSuite) TestRespondsToWFTWithSdkMetadata() {
	testCases := []struct {
		name            string
		sdkName         string
		sdkVersion      string
		expectedName    string
		expectedVersion string
	}{
		{name: "default", expectedName: SDKName, expectedVersion: SDKVersion},
		{name: "override", sdkName: "temporal-php", sdkVersion: "2.19.0", expectedName: "temporal-php", expectedVersion: "2.19.0"},
	}
	for _, tc := range testCases {
		t.Run(tc.name, func() {
			testEvents := []*historypb.HistoryEvent{
				createTestEventWorkflowExecutionStarted(1, &historypb.WorkflowExecutionStartedEventAttributes{TaskQueue: &taskqueuepb.TaskQueue{Name: testWorkflowTaskTaskqueue}}),
			}
			task := createWorkflowTask(testEvents, 0, "HelloWorld_Workflow")
			params := t.getTestWorkerExecutionParams()
			params.sdkName = tc.sdkName
			params.sdkVersion = tc.sdkVersion
			taskHandler := newWorkflowTaskHandler(params, nil, t.registry)
			wftask := workflowTask{task: task}
			wfctx := t.mustWorkflowContextImpl(&wftask, taskHandler)
			request, err := taskHandler.ProcessWorkflowTask(&wftask, wfctx, nil)
			wfctx.Unlock(err)
			t.NoError(err)
			response := request.rawRequest.(*workflowservice.RespondWorkflowTaskCompletedRequest)
			t.Equal(tc.expectedName, response.GetSdkMetadata().GetSdkName())
			t.Equal(tc.expectedVersion, response.GetSdkMetadata().GetSdkVersion())
		})
	}
}

func (t *TaskHandlersTestSuite) TestRespondsToWFTWithWorkerBinaryID() {
	taskQueue := "tq1"
	workerBuildID := "yaaaay"
	testEvents := []*historypb.HistoryEvent{
		createTestEventWorkflowExecutionStarted(1, &historypb.WorkflowExecutionStartedEventAttributes{TaskQueue: &taskqueuepb.TaskQueue{Name: taskQueue}}),
		createTestEventWorkflowTaskScheduled(2, &historypb.WorkflowTaskScheduledEventAttributes{TaskQueue: &taskqueuepb.TaskQueue{Name: taskQueue}}),
		createTestEventWorkflowTaskStarted(3),
	}
	task := createWorkflowTask(testEvents, 0, "HelloWorld_Workflow")
	params := t.getTestWorkerExecutionParams()
	params.WorkerBuildID = workerBuildID
	taskHandler := newWorkflowTaskHandler(params, nil, t.registry)
	wftask := workflowTask{task: task}
	wfctx := t.mustWorkflowContextImpl(&wftask, taskHandler)
	request, err := taskHandler.ProcessWorkflowTask(&wftask, wfctx, nil)
	wfctx.Unlock(err)
	response := request.rawRequest.(*workflowservice.RespondWorkflowTaskCompletedRequest)
	t.NoError(err)
	t.NotNil(response)
	//lint:ignore SA1019 ignore for SDK test
	t.Equal(workerBuildID, response.GetWorkerVersionStamp().GetBuildId())
	// clean up workflow left in cache
	params.cache.getWorkflowCache().Delete(task.WorkflowExecution.RunId)
}

func (t *TaskHandlersTestSuite) TestStickyLegacyQueryTaskOnEvictedCache() {
	taskQueue := "tq1"
	testEvents := []*historypb.HistoryEvent{
		createTestEventWorkflowExecutionStarted(1, &historypb.WorkflowExecutionStartedEventAttributes{TaskQueue: &taskqueuepb.TaskQueue{Name: taskQueue}}),
		createTestEventWorkflowTaskScheduled(2, &historypb.WorkflowTaskScheduledEventAttributes{TaskQueue: &taskqueuepb.TaskQueue{Name: taskQueue}}),
		createTestEventWorkflowTaskStarted(3),
	}
	task := createWorkflowTask(testEvents, 0, "HelloWorld_Workflow")
	params := t.getTestWorkerExecutionParams()
	taskHandler := newWorkflowTaskHandler(params, nil, t.registry)
	wftask := workflowTask{task: task}
	wfctx := t.mustWorkflowContextImpl(&wftask, taskHandler)
	wfctx.Unlock(nil)
	wfctx.clearState()
	// Now make the task look like a legacy query task on the sticky queue
	task.History = &historypb.History{}
	task.Query = &querypb.WorkflowQuery{}
	wfQueryTask := workflowTask{task: task, historyIterator: &historyIteratorImpl{
		iteratorFunc: func(nextToken []byte) (*historypb.History, []byte, error) {
			return &historypb.History{Events: testEvents}, nil, nil
		},
	}}
	wfctx = t.mustWorkflowContextImpl(&wfQueryTask, taskHandler)
	t.NotNil(wfctx)
	// clean up workflow left in cache
	params.cache.getWorkflowCache().Delete(task.WorkflowExecution.RunId)
}

func (t *TaskHandlersTestSuite) TestQueryTaskReplayWithStaleBoundary() {
	const workflowName = "query-stale-replay-boundary"
	// Adapted from the timer-to-activity reproduction in https://github.com/temporalio/sdk-go/issues/755.
	queryWorkflow := func(ctx Context) error {
		state := "waiting on timer"
		if err := SetQueryHandler(ctx, "state", func() (string, error) {
			return state, nil
		}); err != nil {
			return err
		}
		if err := NewTimer(ctx, 2*time.Minute).Get(ctx, nil); err != nil {
			return err
		}
		state = "waiting on activity"
		ctx = WithActivityOptions(ctx, ActivityOptions{StartToCloseTimeout: 10 * time.Second})
		return ExecuteActivity(ctx, "Greeter_Activity").Get(ctx, nil)
	}
	t.registry.RegisterWorkflowWithOptions(queryWorkflow, RegisterWorkflowOptions{Name: workflowName})

	events := []*historypb.HistoryEvent{
		createTestEventWorkflowExecutionStarted(1, &historypb.WorkflowExecutionStartedEventAttributes{
			TaskQueue: &taskqueuepb.TaskQueue{Name: testWorkflowTaskTaskqueue},
		}),
		createTestEventWorkflowTaskScheduled(2, &historypb.WorkflowTaskScheduledEventAttributes{}),
		createTestEventWorkflowTaskStarted(3),
		createTestEventWorkflowTaskCompleted(4, &historypb.WorkflowTaskCompletedEventAttributes{ScheduledEventId: 2}),
		createTestEventTimerStarted(5, 5),
		createTestEventTimerFired(6, 5),
		createTestEventWorkflowTaskScheduled(7, &historypb.WorkflowTaskScheduledEventAttributes{}),
		createTestEventWorkflowTaskStarted(8),
		createTestEventWorkflowTaskCompleted(9, &historypb.WorkflowTaskCompletedEventAttributes{ScheduledEventId: 7}),
		createTestEventActivityTaskScheduled(10, &historypb.ActivityTaskScheduledEventAttributes{
			ActivityId:   "10",
			ActivityType: &commonpb.ActivityType{Name: "Greeter_Activity"},
			TaskQueue:    &taskqueuepb.TaskQueue{Name: testWorkflowTaskTaskqueue},
		}),
	}
	for _, tc := range []struct {
		name                   string
		sticky                 bool
		paginated              bool
		previousStartedEventID int64
		futureTaskUnknownFlags bool
		failFuturePage         bool
		state                  string
	}{
		{name: "full history/first task", previousStartedEventID: 3, state: "waiting on timer"},
		{name: "full history/second task", previousStartedEventID: 8, state: "waiting on activity"},
		{name: "evicted sticky cache/first task", sticky: true, previousStartedEventID: 3, state: "waiting on timer"},
		{name: "evicted sticky cache/second task", sticky: true, previousStartedEventID: 8, state: "waiting on activity"},
		{name: "paginated cache miss/first task", sticky: true, paginated: true, previousStartedEventID: 3, state: "waiting on timer"},
		{name: "paginated cache miss/second task", sticky: true, paginated: true, previousStartedEventID: 8, state: "waiting on activity"},
		{name: "ignore future completion metadata", previousStartedEventID: 3, futureTaskUnknownFlags: true, state: "waiting on timer"},
		{name: "ignore future history page", sticky: true, previousStartedEventID: 3, failFuturePage: true, state: "waiting on timer"},
	} {
		t.Run(tc.name, func() {
			params := t.getTestWorkerExecutionParams()
			taskHandler := newWorkflowTaskHandler(params, nil, t.registry)
			task := createWorkflowTaskWithQueries(events[:3], 0, workflowName, nil, false)
			task.StartedEventId = 3
			wftask := workflowTask{task: task}
			wfctx := t.mustWorkflowContextImpl(&wftask, taskHandler)
			completion, err := taskHandler.ProcessWorkflowTask(&wftask, wfctx, nil)
			wfctx.Unlock(err)
			t.Require().NoError(err)
			response := completion.rawRequest.(*workflowservice.RespondWorkflowTaskCompletedRequest)
			t.Require().Len(response.Commands, 1)
			t.Equal(enumspb.COMMAND_TYPE_START_TIMER, response.Commands[0].GetCommandType())

			params.cache.getWorkflowCache().Delete(task.WorkflowExecution.RunId)
			// The fetched history must not advance the workflow past the task advertised by the query.
			queryEvents := events
			if tc.futureTaskUnknownFlags {
				queryEvents = append([]*historypb.HistoryEvent(nil), events...)
				queryEvents[8] = createTestEventWorkflowTaskCompleted(9, &historypb.WorkflowTaskCompletedEventAttributes{
					ScheduledEventId: 7,
					SdkMetadata:      &sdk.WorkflowTaskCompletedMetadata{LangUsedFlags: []uint32{^uint32(0)}},
				})
			}
			queryTask := createQueryTask(queryEvents, tc.previousStartedEventID, workflowName, "state")
			queryTask.WorkflowExecution = task.WorkflowExecution
			wftask = workflowTask{task: queryTask}
			pagesLoaded := 0
			if tc.sticky {
				queryTask.History = &historypb.History{}
				wftask.historyIterator = &historyIteratorImpl{
					iteratorFunc: func(token []byte) (*historypb.History, []byte, error) {
						pagesLoaded++
						if tc.failFuturePage {
							if len(token) == 0 {
								return &historypb.History{Events: queryEvents[:8]}, []byte("future-page"), nil
							}
							return nil, nil, errors.New("query replay fetched history past its boundary")
						}
						if tc.paginated {
							if len(token) == 0 {
								return &historypb.History{Events: queryEvents[:5]}, []byte("next-page"), nil
							}
							return &historypb.History{Events: queryEvents[5:]}, nil, nil
						}
						return &historypb.History{Events: queryEvents}, nil, nil
					},
				}
			}
			wfctx = t.mustWorkflowContextImpl(&wftask, taskHandler)
			completion, err = taskHandler.ProcessWorkflowTask(&wftask, wfctx, nil)
			wfctx.Unlock(err)
			t.Require().NoError(err)
			t.verifyQueryResult(completion, tc.state)
			if tc.paginated {
				t.Equal(2, pagesLoaded)
			} else if tc.sticky {
				t.Equal(1, pagesLoaded)
			}
		})
	}
}

func (t *TaskHandlersTestSuite) TestQueryTaskReplayWithInProgressWorkflowTask() {
	const workflowName = "query-in-progress-workflow-task"
	sideEffectCalls := 0
	queryWorkflow := func(ctx Context) error {
		state := "waiting on timer"
		if err := SetQueryHandler(ctx, "state", func() (string, error) {
			return state, nil
		}); err != nil {
			return err
		}
		if err := NewTimer(ctx, 2*time.Minute).Get(ctx, nil); err != nil {
			return err
		}
		var result int
		if err := SideEffect(ctx, func(Context) interface{} {
			sideEffectCalls++
			return 42
		}).Get(&result); err != nil {
			return err
		}
		state = "after side effect"
		return NewTimer(ctx, time.Minute).Get(ctx, nil)
	}
	t.registry.RegisterWorkflowWithOptions(queryWorkflow, RegisterWorkflowOptions{Name: workflowName})
	events := []*historypb.HistoryEvent{
		createTestEventWorkflowExecutionStarted(1, &historypb.WorkflowExecutionStartedEventAttributes{
			TaskQueue: &taskqueuepb.TaskQueue{Name: testWorkflowTaskTaskqueue},
		}),
		createTestEventWorkflowTaskScheduled(2, &historypb.WorkflowTaskScheduledEventAttributes{}),
		createTestEventWorkflowTaskStarted(3),
		createTestEventWorkflowTaskCompleted(4, &historypb.WorkflowTaskCompletedEventAttributes{ScheduledEventId: 2}),
		createTestEventTimerStarted(5, 5),
		createTestEventTimerFired(6, 5),
		createTestEventWorkflowTaskScheduled(7, &historypb.WorkflowTaskScheduledEventAttributes{}),
		createTestEventWorkflowTaskStarted(8),
		createTestEventWorkflowTaskCompleted(9, &historypb.WorkflowTaskCompletedEventAttributes{ScheduledEventId: 7}),
		createTestEventSideEffectMarker(10, 9, 1, 42),
		createTestEventTimerStarted(11, 11),
	}
	for _, tc := range []struct {
		name                   string
		eventEnd               int
		previousStartedEventID int64
		paginated              bool
		state                  string
	}{
		{name: "scheduled", eventEnd: 7, previousStartedEventID: 3, state: "waiting on timer"},
		{name: "started", eventEnd: 8, previousStartedEventID: 3, state: "waiting on timer"},
		{name: "completed after query boundary", eventEnd: 11, previousStartedEventID: 3, state: "waiting on timer"},
		{name: "completed at query boundary", eventEnd: 11, previousStartedEventID: 8, state: "after side effect"},
		{name: "marker on next page", eventEnd: 11, previousStartedEventID: 8, paginated: true, state: "after side effect"},
	} {
		t.Run(tc.name, func() {
			task := createQueryTask(nil, tc.previousStartedEventID, workflowName, "state")
			wftask := workflowTask{
				task: task,
				historyIterator: &historyIteratorImpl{
					iteratorFunc: func(token []byte) (*historypb.History, []byte, error) {
						if tc.paginated {
							if len(token) == 0 {
								return &historypb.History{Events: events[:8]}, []byte("next-page"), nil
							}
							return &historypb.History{Events: events[8:tc.eventEnd]}, nil, nil
						}
						return &historypb.History{Events: events[:tc.eventEnd]}, nil, nil
					},
				},
			}
			taskHandler := newWorkflowTaskHandler(t.getTestWorkerExecutionParams(), nil, t.registry)
			wfctx := t.mustWorkflowContextImpl(&wftask, taskHandler)
			completion, err := taskHandler.ProcessWorkflowTask(&wftask, wfctx, nil)
			wfctx.Unlock(err)
			t.Require().NoError(err)
			t.verifyQueryResult(completion, tc.state)
			t.Zero(sideEffectCalls, "query replay must not execute side effects")
		})
	}
}

func (t *TaskHandlersTestSuite) TestQueryTaskReplayRequiresAdvertisedTask() {
	const workflowName = "query-replay-requires-advertised-task"
	workflowCalls, queryCalls := 0, 0
	queryWorkflow := func(ctx Context) error {
		workflowCalls++
		if err := SetQueryHandler(ctx, "state", func() (string, error) {
			queryCalls++
			return "waiting", nil
		}); err != nil {
			return err
		}
		return Await(ctx, func() bool { return false })
	}
	t.registry.RegisterWorkflowWithOptions(queryWorkflow, RegisterWorkflowOptions{Name: workflowName})
	for _, tc := range []struct {
		name                   string
		previousStartedEventID int64
		taskEnd                *historypb.HistoryEvent
		paginated              bool
		workflowCalls          int
		err                    string
	}{
		{name: "no completed task", err: "history did not reach workflow task started at event 0"},
		{
			name:                   "advertised task missing",
			previousStartedEventID: 8,
			taskEnd:                createTestEventWorkflowTaskCompleted(4, &historypb.WorkflowTaskCompletedEventAttributes{ScheduledEventId: 2}),
			workflowCalls:          1,
			err:                    "history did not reach workflow task started at event 8",
		},
		{
			name:                   "advertised task missing from paginated cache miss",
			previousStartedEventID: 8,
			taskEnd:                createTestEventWorkflowTaskCompleted(4, &historypb.WorkflowTaskCompletedEventAttributes{ScheduledEventId: 2}),
			paginated:              true,
			workflowCalls:          1,
			err:                    "history did not reach workflow task started at event 8",
		},
		{name: "advertised task not completed", previousStartedEventID: 3, err: "workflow task started at event 3 has not completed"},
		{
			name:                   "advertised task failed",
			previousStartedEventID: 3,
			taskEnd:                createTestEventWorkflowTaskFailed(4, &historypb.WorkflowTaskFailedEventAttributes{}),
			err:                    "workflow task started at event 3 has not completed",
		},
	} {
		t.Run(tc.name, func() {
			workflowCalls, queryCalls = 0, 0
			events := []*historypb.HistoryEvent{
				createTestEventWorkflowExecutionStarted(1, &historypb.WorkflowExecutionStartedEventAttributes{
					TaskQueue: &taskqueuepb.TaskQueue{Name: testWorkflowTaskTaskqueue},
				}),
				createTestEventWorkflowTaskScheduled(2, &historypb.WorkflowTaskScheduledEventAttributes{}),
				createTestEventWorkflowTaskStarted(3),
			}
			if tc.taskEnd != nil {
				events = append(events, tc.taskEnd)
			}
			wftask := workflowTask{task: createQueryTask(events, tc.previousStartedEventID, workflowName, "state")}
			if tc.paginated {
				wftask.task.History = &historypb.History{}
				wftask.historyIterator = &historyIteratorImpl{
					iteratorFunc: func(token []byte) (*historypb.History, []byte, error) {
						if len(token) == 0 {
							return &historypb.History{Events: events[:3]}, []byte("completion"), nil
						}
						return &historypb.History{Events: events[3:]}, nil, nil
					},
				}
			}
			taskHandler := newWorkflowTaskHandler(t.getTestWorkerExecutionParams(), nil, t.registry)
			wfctx := t.mustWorkflowContextImpl(&wftask, taskHandler)
			completion, err := taskHandler.ProcessWorkflowTask(&wftask, wfctx, nil)
			wfctx.Unlock(err)
			t.Require().ErrorContains(err, tc.err)
			t.Nil(completion)
			t.Equal(tc.workflowCalls, workflowCalls)
			t.Zero(queryCalls)
		})
	}
}

func (t *TaskHandlersTestSuite) TestQueryTaskReplayDoesNotProcessPendingSignal() {
	const workflowName = "query-replay-pending-signal"
	queryWorkflow := func(ctx Context) error {
		state := "waiting"
		if err := SetQueryHandler(ctx, "state", func() (string, error) {
			return state, nil
		}); err != nil {
			return err
		}
		GetSignalChannel(ctx, "signal").Receive(ctx, nil)
		state = "received"
		return Await(ctx, func() bool { return false })
	}
	t.registry.RegisterWorkflowWithOptions(queryWorkflow, RegisterWorkflowOptions{Name: workflowName})

	for _, closeEvent := range []struct {
		name  string
		event *historypb.HistoryEvent
	}{
		{name: "pending"},
		{
			name: "terminated",
			event: &historypb.HistoryEvent{
				EventId:   7,
				EventType: enumspb.EVENT_TYPE_WORKFLOW_EXECUTION_TERMINATED,
				Attributes: &historypb.HistoryEvent_WorkflowExecutionTerminatedEventAttributes{
					WorkflowExecutionTerminatedEventAttributes: &historypb.WorkflowExecutionTerminatedEventAttributes{},
				},
			},
		},
		{
			name: "timed out",
			event: &historypb.HistoryEvent{
				EventId:   7,
				EventType: enumspb.EVENT_TYPE_WORKFLOW_EXECUTION_TIMED_OUT,
				Attributes: &historypb.HistoryEvent_WorkflowExecutionTimedOutEventAttributes{
					WorkflowExecutionTimedOutEventAttributes: &historypb.WorkflowExecutionTimedOutEventAttributes{},
				},
			},
		},
	} {
		for _, historyMode := range []string{"full history", "cache miss", "paginated cache miss"} {
			t.Run(closeEvent.name+"/"+historyMode, func() {
				events := []*historypb.HistoryEvent{
					createTestEventWorkflowExecutionStarted(1, &historypb.WorkflowExecutionStartedEventAttributes{
						TaskQueue: &taskqueuepb.TaskQueue{Name: testWorkflowTaskTaskqueue},
					}),
					createTestEventWorkflowTaskScheduled(2, &historypb.WorkflowTaskScheduledEventAttributes{}),
					createTestEventWorkflowTaskStarted(3),
					createTestEventWorkflowTaskCompleted(4, &historypb.WorkflowTaskCompletedEventAttributes{ScheduledEventId: 2}),
					createTestEventWorkflowExecutionSignaled(5, "signal"),
					createTestEventWorkflowTaskScheduled(6, &historypb.WorkflowTaskScheduledEventAttributes{}),
				}
				if closeEvent.event != nil {
					events = append(events, closeEvent.event)
				}
				task := createQueryTask(events, 3, workflowName, "state")
				wftask := workflowTask{task: task}
				if historyMode != "full history" {
					task.History = &historypb.History{}
					wftask.historyIterator = &historyIteratorImpl{
						iteratorFunc: func(token []byte) (*historypb.History, []byte, error) {
							if historyMode == "paginated cache miss" {
								if len(token) == 0 {
									return &historypb.History{Events: events[:5]}, []byte("next-page"), nil
								}
								return &historypb.History{Events: events[5:]}, nil, nil
							}
							return &historypb.History{Events: events}, nil, nil
						},
					}
				}
				params := t.getTestWorkerExecutionParams()
				taskHandler := newWorkflowTaskHandler(params, nil, t.registry)
				wfctx := t.mustWorkflowContextImpl(&wftask, taskHandler)
				completion, err := taskHandler.ProcessWorkflowTask(&wftask, wfctx, nil)
				replaying := wfctx.getEventHandler().IsReplaying()
				wfctx.Unlock(err)
				t.Require().NoError(err)
				t.verifyQueryResult(completion, "waiting")
				t.True(replaying, "query reconstruction must remain replay")
				t.Nil(params.cache.getWorkflowContext(task.WorkflowExecution.RunId))
				t.True(wfctx.IsDestroyed())
			})
		}
	}
}

func (t *TaskHandlersTestSuite) TestWorkflowTask_ActivityTaskScheduled() {
	// Schedule an activity and see if we complete workflow.
	taskQueue := "tq1"
	testEvents := []*historypb.HistoryEvent{
		createTestEventWorkflowExecutionStarted(1, &historypb.WorkflowExecutionStartedEventAttributes{TaskQueue: &taskqueuepb.TaskQueue{Name: taskQueue}}),
		createTestEventWorkflowTaskScheduled(2, &historypb.WorkflowTaskScheduledEventAttributes{TaskQueue: &taskqueuepb.TaskQueue{Name: taskQueue}}),
		createTestEventWorkflowTaskStarted(3),
		createTestEventWorkflowTaskCompleted(4, &historypb.WorkflowTaskCompletedEventAttributes{ScheduledEventId: 2}),
		createTestEventActivityTaskScheduled(5, &historypb.ActivityTaskScheduledEventAttributes{
			ActivityId:   "0",
			ActivityType: &commonpb.ActivityType{Name: "Greeter_Activity"},
			TaskQueue:    &taskqueuepb.TaskQueue{Name: taskQueue},
		}),
		createTestEventActivityTaskStarted(6, &historypb.ActivityTaskStartedEventAttributes{}),
		createTestEventActivityTaskCompleted(7, &historypb.ActivityTaskCompletedEventAttributes{ScheduledEventId: 5}),
		createTestEventWorkflowTaskStarted(8),
	}
	task := createWorkflowTask(testEvents[0:3], 0, "HelloWorld_Workflow")
	params := t.getTestWorkerExecutionParams()
	taskHandler := newWorkflowTaskHandler(params, nil, t.registry)
	wftask := workflowTask{task: task}
	wfctx := t.mustWorkflowContextImpl(&wftask, taskHandler)
	request, err := taskHandler.ProcessWorkflowTask(&wftask, wfctx, nil)
	wfctx.Unlock(err)
	response := request.rawRequest.(*workflowservice.RespondWorkflowTaskCompletedRequest)

	t.NoError(err)
	t.NotNil(response)
	t.Equal(1, len(response.Commands))
	t.Equal(enumspb.COMMAND_TYPE_SCHEDULE_ACTIVITY_TASK, response.Commands[0].GetCommandType())
	t.NotNil(response.Commands[0].GetScheduleActivityTaskCommandAttributes())

	// Schedule an activity and see if we complete workflow, Having only one last command.
	task = createWorkflowTask(testEvents, 3, "HelloWorld_Workflow")
	wftask = workflowTask{task: task}
	wfctx = t.mustWorkflowContextImpl(&wftask, taskHandler)
	request, err = taskHandler.ProcessWorkflowTask(&wftask, wfctx, nil)
	wfctx.Unlock(err)
	response = request.rawRequest.(*workflowservice.RespondWorkflowTaskCompletedRequest)
	t.NoError(err)
	t.NotNil(response)
	t.Equal(1, len(response.Commands))
	t.Equal(enumspb.COMMAND_TYPE_COMPLETE_WORKFLOW_EXECUTION, response.Commands[0].GetCommandType())
	t.NotNil(response.Commands[0].GetCompleteWorkflowExecutionCommandAttributes())
}

func (t *TaskHandlersTestSuite) TestWorkflowTask_ValidateActivityTypeOnSchedule() {
	for _, tc := range []struct {
		name         string
		recordedType string
		wantMismatch bool
	}{
		{"same type", "Greeter_Activity", false},
		{"changed prefix", "old.package.Greeter_Activity", false},
		{"different type", "Other_Activity", true},
	} {
		t.Run(tc.name, func() {
			taskQueue := &taskqueuepb.TaskQueue{Name: "tq1"}
			events := []*historypb.HistoryEvent{
				createTestEventWorkflowExecutionStarted(1, &historypb.WorkflowExecutionStartedEventAttributes{TaskQueue: taskQueue}),
				createTestEventWorkflowTaskScheduled(2, &historypb.WorkflowTaskScheduledEventAttributes{TaskQueue: taskQueue}),
				createTestEventWorkflowTaskStarted(3),
				createTestEventWorkflowTaskCompleted(4, &historypb.WorkflowTaskCompletedEventAttributes{ScheduledEventId: 2, StartedEventId: 3}),
				createTestEventActivityTaskScheduled(5, &historypb.ActivityTaskScheduledEventAttributes{
					ActivityId: "0", ActivityType: &commonpb.ActivityType{Name: tc.recordedType}, TaskQueue: taskQueue,
				}),
				createTestEventActivityTaskStarted(6, &historypb.ActivityTaskStartedEventAttributes{ScheduledEventId: 5}),
				createTestEventActivityTaskCompleted(7, &historypb.ActivityTaskCompletedEventAttributes{ScheduledEventId: 5}),
			}
			wftask := workflowTask{task: createWorkflowTask(events, 3, "HelloWorld_Workflow")}
			handler := newWorkflowTaskHandler(t.getTestWorkerExecutionParams(), nil, t.registry)
			wfctx := t.mustWorkflowContextImpl(&wftask, handler)
			completion, err := handler.ProcessWorkflowTask(&wftask, wfctx, nil)
			wfctx.Unlock(err)
			if tc.wantMismatch {
				t.Require().ErrorContains(err, `[TMPRL1100] activity type mismatch at scheduled event 5 (activity ID "0"): history recorded "Other_Activity", workflow scheduled "Greeter_Activity"`)
				t.Equal(enumspb.WORKFLOW_TASK_FAILED_CAUSE_NON_DETERMINISTIC_ERROR, workflowTaskFailureCause(err))
				t.Nil(completion)
				return
			}
			t.Require().NoError(err)
			response := completion.rawRequest.(*workflowservice.RespondWorkflowTaskCompletedRequest)
			t.Require().Len(response.Commands, 1)
			t.Equal(enumspb.COMMAND_TYPE_COMPLETE_WORKFLOW_EXECUTION, response.Commands[0].GetCommandType())
		})
	}
}

func (t *TaskHandlersTestSuite) TestWorkflowTask_ReorderedActivitiesWithExplicitIDs() {
	const workflowName = "reorderedActivitiesWithExplicitIDs"
	registry := newRegistry()
	registry.RegisterWorkflowWithOptions(func(ctx Context) (string, error) {
		// History scheduled A then B in the same task; replay schedules B then A.
		futureB := ExecuteActivity(WithActivityOptions(ctx, ActivityOptions{ActivityID: "id-b", StartToCloseTimeout: time.Minute}), "ActivityB")
		futureA := ExecuteActivity(WithActivityOptions(ctx, ActivityOptions{ActivityID: "id-a", StartToCloseTimeout: time.Minute}), "ActivityA")
		var a, b string
		if err := futureB.Get(ctx, &b); err != nil {
			return "", err
		}
		if err := futureA.Get(ctx, &a); err != nil {
			return "", err
		}
		return a + b, nil
	}, RegisterWorkflowOptions{Name: workflowName})
	dc := converter.GetDefaultDataConverter()
	resultA, err := dc.ToPayloads("A")
	t.Require().NoError(err)
	resultB, err := dc.ToPayloads("B")
	t.Require().NoError(err)
	taskQueue := &taskqueuepb.TaskQueue{Name: "tq1"}
	events := []*historypb.HistoryEvent{
		createTestEventWorkflowExecutionStarted(1, &historypb.WorkflowExecutionStartedEventAttributes{TaskQueue: taskQueue}),
		createTestEventWorkflowTaskScheduled(2, &historypb.WorkflowTaskScheduledEventAttributes{TaskQueue: taskQueue}),
		createTestEventWorkflowTaskStarted(3),
		createTestEventWorkflowTaskCompleted(4, &historypb.WorkflowTaskCompletedEventAttributes{ScheduledEventId: 2, StartedEventId: 3}),
		createTestEventActivityTaskScheduled(5, &historypb.ActivityTaskScheduledEventAttributes{
			ActivityId: "id-a", ActivityType: &commonpb.ActivityType{Name: "ActivityA"}, TaskQueue: taskQueue,
		}),
		createTestEventActivityTaskScheduled(6, &historypb.ActivityTaskScheduledEventAttributes{
			ActivityId: "id-b", ActivityType: &commonpb.ActivityType{Name: "ActivityB"}, TaskQueue: taskQueue,
		}),
		createTestEventActivityTaskStarted(7, &historypb.ActivityTaskStartedEventAttributes{ScheduledEventId: 5}),
		createTestEventActivityTaskCompleted(8, &historypb.ActivityTaskCompletedEventAttributes{ScheduledEventId: 5, StartedEventId: 7, Result: resultA}),
		createTestEventActivityTaskStarted(9, &historypb.ActivityTaskStartedEventAttributes{ScheduledEventId: 6}),
		createTestEventActivityTaskCompleted(10, &historypb.ActivityTaskCompletedEventAttributes{ScheduledEventId: 6, StartedEventId: 9, Result: resultB}),
	}
	wftask := workflowTask{task: createWorkflowTask(events, 3, workflowName)}
	handler := newWorkflowTaskHandler(t.getTestWorkerExecutionParams(), nil, registry)
	wfctx := t.mustWorkflowContextImpl(&wftask, handler)
	completion, err := handler.ProcessWorkflowTask(&wftask, wfctx, nil)
	wfctx.Unlock(err)
	t.Require().ErrorContains(err, `[TMPRL1100] activity ID mismatch at scheduled event 5: history recorded "id-a", workflow scheduled "id-b"`)
	t.Equal(enumspb.WORKFLOW_TASK_FAILED_CAUSE_NON_DETERMINISTIC_ERROR, workflowTaskFailureCause(err))
	t.Nil(completion)
}

func (t *TaskHandlersTestSuite) TestWorkflowTask_QueryWorkflow_Sticky() {
	// Schedule an activity and see if we complete workflow.
	taskQueue := "sticky-tq"
	execution := &commonpb.WorkflowExecution{
		WorkflowId: "fake-workflow-id",
		RunId:      uuid.NewString(),
	}
	testEvents := []*historypb.HistoryEvent{
		createTestEventWorkflowExecutionStarted(1, &historypb.WorkflowExecutionStartedEventAttributes{TaskQueue: &taskqueuepb.TaskQueue{Name: taskQueue}}),
		createTestEventWorkflowTaskScheduled(2, &historypb.WorkflowTaskScheduledEventAttributes{TaskQueue: &taskqueuepb.TaskQueue{Name: taskQueue}}),
		createTestEventWorkflowTaskStarted(3),
		createTestEventWorkflowTaskCompleted(4, &historypb.WorkflowTaskCompletedEventAttributes{ScheduledEventId: 2}),
		createTestEventActivityTaskScheduled(5, &historypb.ActivityTaskScheduledEventAttributes{
			ActivityId:   "0",
			ActivityType: &commonpb.ActivityType{Name: "Greeter_Activity"},
			TaskQueue:    &taskqueuepb.TaskQueue{Name: taskQueue},
		}),
		createTestEventActivityTaskStarted(6, &historypb.ActivityTaskStartedEventAttributes{}),
		createTestEventActivityTaskCompleted(7, &historypb.ActivityTaskCompletedEventAttributes{ScheduledEventId: 5}),
	}
	params := t.getTestWorkerExecutionParams()
	taskHandler := newWorkflowTaskHandler(params, nil, t.registry)

	// first make progress on the workflow
	task := createWorkflowTask(testEvents[0:1], 0, "HelloWorld_Workflow")
	task.StartedEventId = 1
	task.WorkflowExecution = execution
	wftask := workflowTask{task: task}
	wfctx := t.mustWorkflowContextImpl(&wftask, taskHandler)
	request, err := taskHandler.ProcessWorkflowTask(&wftask, wfctx, nil)
	wfctx.Unlock(err)
	response := request.rawRequest.(*workflowservice.RespondWorkflowTaskCompletedRequest)
	t.NoError(err)
	t.NotNil(response)
	t.Equal(1, len(response.Commands))
	t.Equal(enumspb.COMMAND_TYPE_SCHEDULE_ACTIVITY_TASK, response.Commands[0].GetCommandType())
	t.NotNil(response.Commands[0].GetScheduleActivityTaskCommandAttributes())

	// then check the current state using query task
	task = createQueryTask([]*historypb.HistoryEvent{}, 6, "HelloWorld_Workflow", queryType)
	task.WorkflowExecution = execution
	wftask = workflowTask{task: task}
	wfctx = t.mustWorkflowContextImpl(&wftask, taskHandler)
	queryResp, err := taskHandler.ProcessWorkflowTask(&wftask, wfctx, nil)
	wfctx.Unlock(err)
	t.NoError(err)
	t.verifyQueryResult(queryResp, "waiting-activity-result")
}

func (t *TaskHandlersTestSuite) TestWorkflowTask_QueryWorkflow_NonSticky() {
	// Schedule an activity and see if we complete workflow.
	taskQueue := "tq1"
	testEvents := []*historypb.HistoryEvent{
		createTestEventWorkflowExecutionStarted(1, &historypb.WorkflowExecutionStartedEventAttributes{TaskQueue: &taskqueuepb.TaskQueue{Name: taskQueue}}),
		createTestEventWorkflowTaskScheduled(2, &historypb.WorkflowTaskScheduledEventAttributes{TaskQueue: &taskqueuepb.TaskQueue{Name: taskQueue}}),
		createTestEventWorkflowTaskStarted(3),
		createTestEventWorkflowTaskCompleted(4, &historypb.WorkflowTaskCompletedEventAttributes{ScheduledEventId: 2}),
		createTestEventActivityTaskScheduled(5, &historypb.ActivityTaskScheduledEventAttributes{
			ActivityId:   "0",
			ActivityType: &commonpb.ActivityType{Name: "Greeter_Activity"},
			TaskQueue:    &taskqueuepb.TaskQueue{Name: taskQueue},
		}),
		createTestEventActivityTaskStarted(6, &historypb.ActivityTaskStartedEventAttributes{}),
		createTestEventActivityTaskCompleted(7, &historypb.ActivityTaskCompletedEventAttributes{ScheduledEventId: 5}),
		createTestEventWorkflowTaskStarted(8),
		createTestEventWorkflowTaskCompleted(9, &historypb.WorkflowTaskCompletedEventAttributes{}),
		createTestEventWorkflowExecutionSignaled(10, "test-signal"),
	}
	params := t.getTestWorkerExecutionParams()

	// Query boundaries refer to the last completed workflow task's started event.
	task := createQueryTask(testEvents[0:5], 3, "HelloWorld_Workflow", queryType)
	taskHandler := newWorkflowTaskHandler(params, nil, t.registry)
	wftask := workflowTask{task: task}
	wfctx := t.mustWorkflowContextImpl(&wftask, taskHandler)
	response, err := taskHandler.ProcessWorkflowTask(&wftask, wfctx, nil)
	wfctx.Unlock(err)
	t.verifyQueryResult(response, "waiting-activity-result")

	// query after activity task complete but before second workflow task started
	task = createQueryTask(testEvents[0:7], 3, "HelloWorld_Workflow", queryType)
	taskHandler = newWorkflowTaskHandler(params, nil, t.registry)
	wftask = workflowTask{task: task}
	wfctx = t.mustWorkflowContextImpl(&wftask, taskHandler)
	response, _ = taskHandler.ProcessWorkflowTask(&wftask, wfctx, nil)
	wfctx.Unlock(err)
	t.verifyQueryResult(response, "waiting-activity-result")

	// query after second workflow task
	task = createQueryTask(testEvents[0:9], 8, "HelloWorld_Workflow", queryType)
	taskHandler = newWorkflowTaskHandler(params, nil, t.registry)
	wftask = workflowTask{task: task}
	wfctx = t.mustWorkflowContextImpl(&wftask, taskHandler)
	response, _ = taskHandler.ProcessWorkflowTask(&wftask, wfctx, nil)
	wfctx.Unlock(err)
	t.verifyQueryResult(response, "done")

	// query after second workflow task with extra events
	task = createQueryTask(testEvents, 8, "HelloWorld_Workflow", queryType)
	taskHandler = newWorkflowTaskHandler(params, nil, t.registry)
	wftask = workflowTask{task: task}
	wfctx = t.mustWorkflowContextImpl(&wftask, taskHandler)
	response, _ = taskHandler.ProcessWorkflowTask(&wftask, wfctx, nil)
	wfctx.Unlock(err)
	t.verifyQueryResult(response, "done")

	task = createQueryTask(testEvents, 8, "HelloWorld_Workflow", "invalid-query-type")
	taskHandler = newWorkflowTaskHandler(params, nil, t.registry)
	wftask = workflowTask{task: task}
	wfctx = t.mustWorkflowContextImpl(&wftask, taskHandler)
	response, _ = taskHandler.ProcessWorkflowTask(&wftask, wfctx, nil)
	wfctx.Unlock(err)
	t.NotNil(response)
	queryResp, ok := response.rawRequest.(*workflowservice.RespondQueryTaskCompletedRequest)
	t.True(ok)
	t.NotNil(queryResp.ErrorMessage)
	t.Contains(queryResp.ErrorMessage, "unknown queryType")
}

func (t *TaskHandlersTestSuite) TestWorkflowTask_QueryResponseForwardsPollerGroupID() {
	testEvents := []*historypb.HistoryEvent{
		createTestEventWorkflowExecutionStarted(1, &historypb.WorkflowExecutionStartedEventAttributes{
			TaskQueue: &taskqueuepb.TaskQueue{Name: testWorkflowTaskTaskqueue},
		}),
		createTestEventWorkflowTaskScheduled(2, &historypb.WorkflowTaskScheduledEventAttributes{
			TaskQueue: &taskqueuepb.TaskQueue{Name: testWorkflowTaskTaskqueue},
		}),
		createTestEventWorkflowTaskStarted(3),
		createTestEventWorkflowTaskCompleted(4, &historypb.WorkflowTaskCompletedEventAttributes{ScheduledEventId: 2}),
	}
	task := createQueryTask(testEvents, 3, "HelloWorld_Workflow", queryType)
	task.PollerGroupId = "test-poller-group-42"

	taskHandler := newWorkflowTaskHandler(t.getTestWorkerExecutionParams(), nil, t.registry)
	wftask := workflowTask{task: task}
	wfctx := t.mustWorkflowContextImpl(&wftask, taskHandler)
	response, err := taskHandler.ProcessWorkflowTask(&wftask, wfctx, nil)
	wfctx.Unlock(err)
	t.NoError(err)
	t.verifyQueryResult(response, "waiting-activity-result")

	queryResp, ok := response.rawRequest.(*workflowservice.RespondQueryTaskCompletedRequest)
	t.True(ok)
	t.Equal("test-poller-group-42", queryResp.PollerGroupId)
}

func (t *TaskHandlersTestSuite) verifyQueryResult(response *workflowTaskCompletion, expectedResult string) {
	t.NotNil(response)
	queryResp, ok := response.rawRequest.(*workflowservice.RespondQueryTaskCompletedRequest)
	t.True(ok)
	t.Empty(queryResp.ErrorMessage)
	t.NotNil(queryResp.QueryResult)
	encodedValue := newEncodedValue(queryResp.QueryResult, nil)
	var queryResult string
	err := encodedValue.Get(&queryResult)
	t.NoError(err)
	t.Equal(expectedResult, queryResult)
}

func (t *TaskHandlersTestSuite) TestCacheEvictionWhenErrorOccurs() {
	testEvents := []*historypb.HistoryEvent{
		createTestEventWorkflowExecutionStarted(1, &historypb.WorkflowExecutionStartedEventAttributes{TaskQueue: &taskqueuepb.TaskQueue{Name: testWorkflowTaskTaskqueue}}),
		createTestEventWorkflowTaskScheduled(2, &historypb.WorkflowTaskScheduledEventAttributes{TaskQueue: &taskqueuepb.TaskQueue{Name: testWorkflowTaskTaskqueue}}),
		createTestEventWorkflowTaskStarted(3),
		createTestEventWorkflowTaskCompleted(4, &historypb.WorkflowTaskCompletedEventAttributes{ScheduledEventId: 2}),
		createTestEventActivityTaskScheduled(5, &historypb.ActivityTaskScheduledEventAttributes{
			ActivityId:   "0",
			ActivityType: &commonpb.ActivityType{Name: "pkg.Greeter_Activity"},
			TaskQueue:    &taskqueuepb.TaskQueue{Name: testWorkflowTaskTaskqueue},
		}),
	}
	params := t.getTestWorkerExecutionParams()
	params.WorkflowPanicPolicy = BlockWorkflow

	taskHandler := newWorkflowTaskHandler(params, nil, t.registry)
	// now change the history event so it does not match to command produced via replay
	testEvents[4].GetActivityTaskScheduledEventAttributes().ActivityType.Name = "some-other-activity"
	task := createWorkflowTask(testEvents, 3, "HelloWorld_Workflow")
	// newWorkflowTaskWorkerInternal will set the laTunnel in taskHandler, without it, ProcessWorkflowTask()
	// will fail as it can't find laTunnel in newWorkerCache().
	newWorkflowTaskWorkerInternal(taskHandler, taskHandler, t.client, params, make(chan struct{}), nil)
	wftask := workflowTask{task: task}
	wfctx := t.mustWorkflowContextImpl(&wftask, taskHandler)
	request, err := taskHandler.ProcessWorkflowTask(&wftask, wfctx, nil)
	wfctx.Unlock(err)

	t.Error(err)
	t.Nil(request)
	t.Equal(enumspb.WORKFLOW_TASK_FAILED_CAUSE_NON_DETERMINISTIC_ERROR, workflowTaskFailureCause(err))

	// There should be nothing in the cache.
	t.EqualValues(params.cache.getWorkflowCache().Size(), 0)
}

func (t *TaskHandlersTestSuite) TestWithMissingHistoryEvents() {
	testEvents := []*historypb.HistoryEvent{
		createTestEventWorkflowExecutionStarted(1, &historypb.WorkflowExecutionStartedEventAttributes{TaskQueue: &taskqueuepb.TaskQueue{Name: testWorkflowTaskTaskqueue}}),
		createTestEventWorkflowTaskScheduled(2, &historypb.WorkflowTaskScheduledEventAttributes{TaskQueue: &taskqueuepb.TaskQueue{Name: testWorkflowTaskTaskqueue}}),
		createTestEventWorkflowTaskStarted(3),
		createTestEventWorkflowTaskCompleted(4, &historypb.WorkflowTaskCompletedEventAttributes{ScheduledEventId: 2}),
		createTestEventWorkflowTaskScheduled(6, &historypb.WorkflowTaskScheduledEventAttributes{TaskQueue: &taskqueuepb.TaskQueue{Name: testWorkflowTaskTaskqueue}}),
		createTestEventWorkflowTaskStarted(7),
	}
	params := t.getTestWorkerExecutionParams()
	params.WorkflowPanicPolicy = BlockWorkflow
	t.Require().Equal(0, params.cache.getWorkflowCache().Size(),
		"Suite teardown should have reset cache state")

	for _, startEventID := range []int64{0, 3} {
		t.Run(fmt.Sprintf("startEventID=%v", startEventID), func() {
			taskHandler := newWorkflowTaskHandler(params, nil, t.registry)
			task := createWorkflowTask(testEvents, startEventID, "HelloWorld_Workflow")
			// newWorkflowTaskWorkerInternal will set the laTunnel in taskHandler, without it, ProcessWorkflowTask()
			// will fail as it can't find laTunnel in newWorkerCache().
			newWorkflowTaskWorkerInternal(taskHandler, taskHandler, t.client, params, make(chan struct{}), nil)
			wftask := workflowTask{task: task}
			wfctx := t.mustWorkflowContextImpl(&wftask, taskHandler)
			request, err := taskHandler.ProcessWorkflowTask(&wftask, wfctx, nil)
			wfctx.Unlock(err)

			t.Error(err)
			t.Nil(request)
			t.Contains(err.Error(), "missing history events")

			t.Equal(0, params.cache.getWorkflowCache().Size(), "cache should be empty")
		})
	}
}

func (t *TaskHandlersTestSuite) TestWithTruncatedHistory() {
	testEvents := []*historypb.HistoryEvent{
		createTestEventWorkflowExecutionStarted(1, &historypb.WorkflowExecutionStartedEventAttributes{TaskQueue: &taskqueuepb.TaskQueue{Name: testWorkflowTaskTaskqueue}}),
		createTestEventWorkflowTaskScheduled(2, &historypb.WorkflowTaskScheduledEventAttributes{TaskQueue: &taskqueuepb.TaskQueue{Name: testWorkflowTaskTaskqueue}}),
		createTestEventWorkflowTaskStarted(3),
		createTestEventWorkflowTaskFailed(4, &historypb.WorkflowTaskFailedEventAttributes{ScheduledEventId: 2}),
		createTestEventWorkflowTaskScheduled(5, &historypb.WorkflowTaskScheduledEventAttributes{TaskQueue: &taskqueuepb.TaskQueue{Name: testWorkflowTaskTaskqueue}}),
		createTestEventWorkflowTaskStarted(6),
		createTestEventWorkflowTaskCompleted(7, &historypb.WorkflowTaskCompletedEventAttributes{ScheduledEventId: 5}),
		createTestEventActivityTaskScheduled(8, &historypb.ActivityTaskScheduledEventAttributes{
			ActivityId:   "0",
			ActivityType: &commonpb.ActivityType{Name: "pkg.Greeter_Activity"},
			TaskQueue:    &taskqueuepb.TaskQueue{Name: testWorkflowTaskTaskqueue},
		}),
		createTestEventWorkflowTaskScheduled(9, &historypb.WorkflowTaskScheduledEventAttributes{TaskQueue: &taskqueuepb.TaskQueue{Name: testWorkflowTaskTaskqueue}}),
		createTestEventWorkflowTaskStarted(10),
	}
	params := t.getTestWorkerExecutionParams()
	params.WorkflowPanicPolicy = BlockWorkflow

	testCases := []struct {
		startedEventID         int64
		previousStartedEventID int64
		isResultErr            bool
	}{
		{10, 6, false},
		{15, 10, true},
	}

	for i, tc := range testCases {
		cacheSize := params.cache.getWorkflowCache().Size()

		taskHandler := newWorkflowTaskHandler(params, nil, t.registry)
		task := createWorkflowTask(testEvents, tc.previousStartedEventID, "HelloWorld_Workflow")
		// Cut the workflow task scheduled ans started events
		task.History.Events = task.History.Events[:len(task.History.Events)-2]
		task.StartedEventId = tc.startedEventID
		// newWorkflowTaskWorkerInternal will set the laTunnel in taskHandler, without it, ProcessWorkflowTask()
		// will fail as it can't find laTunnel in newWorkerCache().
		newWorkflowTaskWorkerInternal(taskHandler, taskHandler, t.client, params, make(chan struct{}), nil)
		wftask := workflowTask{task: task}
		wfctx := t.mustWorkflowContextImpl(&wftask, taskHandler)
		request, err := taskHandler.ProcessWorkflowTask(&wftask, wfctx, nil)
		wfctx.Unlock(err)

		if tc.isResultErr {
			t.Error(err, "testcase %v failed", i)
			t.Nil(request)
			t.Contains(err.Error(), "premature end of stream")
			t.EqualValues(params.cache.getWorkflowCache().Size(), cacheSize)
			continue
		}

		t.NoError(err, "testcase %v failed", i)
		t.EqualValues(params.cache.getWorkflowCache().Size(), cacheSize+1)
	}
}

func (t *TaskHandlersTestSuite) TestSideEffectDefer() {
	t.testSideEffectDeferHelper(1)
}

func (t *TaskHandlersTestSuite) TestSideEffectDefer_NoCache() {
	t.testSideEffectDeferHelper(0)
}

func (t *TaskHandlersTestSuite) testSideEffectDeferHelper(cacheSize int) {
	value := "should not be modified"
	expectedValue := value
	doneCh := make(chan struct{})
	myWorkerCachePtr := &sharedWorkerCache{}
	var myWorkerCacheLock sync.Mutex

	workflowFunc := func(ctx Context) error {
		defer func() {
			if !IsReplaying(ctx) {
				// This is an side effect op
				value = ""
			}
			close(doneCh)
		}()
		_ = Sleep(ctx, 1*time.Second)
		return nil
	}
	workflowName := fmt.Sprintf("SideEffectDeferWorkflow-CacheSize=%d", cacheSize)
	t.registry.RegisterWorkflowWithOptions(
		workflowFunc,
		RegisterWorkflowOptions{Name: workflowName},
	)

	taskQueue := "taskQueue"
	testEvents := []*historypb.HistoryEvent{
		createTestEventWorkflowExecutionStarted(1, &historypb.WorkflowExecutionStartedEventAttributes{TaskQueue: &taskqueuepb.TaskQueue{Name: taskQueue}}),
		createTestEventWorkflowTaskScheduled(2, &historypb.WorkflowTaskScheduledEventAttributes{TaskQueue: &taskqueuepb.TaskQueue{Name: taskQueue}}),
		createTestEventWorkflowTaskStarted(3),
	}

	params := t.getTestWorkerExecutionParams()
	var cacheLease *workerCacheLease
	params.cache, cacheLease = newWorkerCache(myWorkerCachePtr, &myWorkerCacheLock, cacheSize)
	defer cacheLease.release()

	taskHandler := newWorkflowTaskHandler(params, nil, t.registry)
	task := createWorkflowTask(testEvents, 0, workflowName)
	wftask := workflowTask{task: task}
	wfctx := t.mustWorkflowContextImpl(&wftask, taskHandler)
	t.False(wfctx.cached)
	_, err := taskHandler.ProcessWorkflowTask(&wftask, wfctx, nil)
	wfctx.Unlock(err)
	t.Nil(err)

	// Make sure the workflow coroutine has exited.
	<-doneCh
	// The side effect op should not be executed.
	t.Equal(expectedValue, value)

	// There should be nothing in the cache.
	t.EqualValues(0, params.cache.getWorkflowCache().Size())
}

func (t *TaskHandlersTestSuite) TestWorkflowTask_NondeterministicDetection() {
	taskQueue := "taskQueue"
	testEvents := []*historypb.HistoryEvent{
		createTestEventWorkflowExecutionStarted(1, &historypb.WorkflowExecutionStartedEventAttributes{TaskQueue: &taskqueuepb.TaskQueue{Name: taskQueue}}),
		createTestEventWorkflowTaskScheduled(2, &historypb.WorkflowTaskScheduledEventAttributes{TaskQueue: &taskqueuepb.TaskQueue{Name: taskQueue}}),
		createTestEventWorkflowTaskStarted(3),
		createTestEventWorkflowTaskCompleted(4, &historypb.WorkflowTaskCompletedEventAttributes{ScheduledEventId: 2}),
		createTestEventActivityTaskScheduled(5, &historypb.ActivityTaskScheduledEventAttributes{
			ActivityId:   "0",
			ActivityType: &commonpb.ActivityType{Name: "pkg.Greeter_Activity"},
			TaskQueue:    &taskqueuepb.TaskQueue{Name: taskQueue},
		}),
	}
	task := createWorkflowTask(testEvents, 3, "HelloWorld_Workflow")
	stopC := make(chan struct{})
	params := t.getTestWorkerExecutionParams()
	params.WorkflowPanicPolicy = BlockWorkflow
	params.WorkerStopChannel = stopC

	taskHandler := newWorkflowTaskHandler(params, nil, t.registry)
	wftask := workflowTask{task: task}
	wfctx := t.mustWorkflowContextImpl(&wftask, taskHandler)
	request, err := taskHandler.ProcessWorkflowTask(&wftask, wfctx, nil)
	wfctx.Unlock(err)
	response := request.rawRequest.(*workflowservice.RespondWorkflowTaskCompletedRequest)
	// there should be no error as the history events matched the commands.
	t.NoError(err)
	t.NotNil(response)

	// now change the history event so it does not match to command produced via replay
	testEvents[4].GetActivityTaskScheduledEventAttributes().ActivityType.Name = "some-other-activity"
	task = createWorkflowTask(testEvents, 3, "HelloWorld_Workflow")
	// newWorkflowTaskWorkerInternal will set the laTunnel in taskHandler, without it, ProcessWorkflowTask()
	// will fail as it can't find laTunnel in newWorkerCache().
	newWorkflowTaskWorkerInternal(taskHandler, taskHandler, t.client, params, stopC, nil)
	wftask = workflowTask{task: task}
	wfctx = t.mustWorkflowContextImpl(&wftask, taskHandler)
	request, err = taskHandler.ProcessWorkflowTask(&wftask, wfctx, nil)
	wfctx.Unlock(err)
	t.Error(err)
	t.Nil(request)
	t.Equal(enumspb.WORKFLOW_TASK_FAILED_CAUSE_NON_DETERMINISTIC_ERROR, workflowTaskFailureCause(err))

	// now, create a new task handler with fail nondeterministic workflow policy
	// and verify that it handles the mismatching history correctly.
	params.WorkflowPanicPolicy = FailWorkflow
	failOnNondeterminismTaskHandler := newWorkflowTaskHandler(params, nil, t.registry)
	task = createWorkflowTask(testEvents, 3, "HelloWorld_Workflow")
	wftask = workflowTask{task: task}
	wfctx = t.mustWorkflowContextImpl(&wftask, failOnNondeterminismTaskHandler)
	request, err = failOnNondeterminismTaskHandler.ProcessWorkflowTask(&wftask, wfctx, nil)
	wfctx.Unlock(err)
	// When FailWorkflow policy is set, task handler does not return an error,
	// because it will indicate non determinism in the request.
	t.NoError(err)
	// Verify that request is a RespondWorkflowTaskCompleteRequest
	response, ok := request.rawRequest.(*workflowservice.RespondWorkflowTaskCompletedRequest)
	t.True(ok)
	// Verify there's at least 1 command
	// and the last last command is to fail workflow
	// and contains proper justification.(i.e. nondeterminism).
	t.True(len(response.Commands) > 0)
	closeCommand := response.Commands[len(response.Commands)-1]
	t.Equal(closeCommand.CommandType, enumspb.COMMAND_TYPE_FAIL_WORKFLOW_EXECUTION)
	t.Contains(closeCommand.GetFailWorkflowExecutionCommandAttributes().GetFailure().GetMessage(), "FailWorkflow")

	// now with different package name to activity type
	testEvents[4].GetActivityTaskScheduledEventAttributes().ActivityType.Name = "new-package.Greeter_Activity"
	task = createWorkflowTask(testEvents, 3, "HelloWorld_Workflow")
	wftask = workflowTask{task: task}
	wfctx = t.mustWorkflowContextImpl(&wftask, taskHandler)
	request, err = taskHandler.ProcessWorkflowTask(&wftask, wfctx, nil)
	wfctx.Unlock(err)
	t.NoError(err)
	t.NotNil(request)
}

func (t *TaskHandlersTestSuite) TestWorkflowTask_WorkflowReturnsPanicError() {
	taskQueue := "taskQueue"
	testEvents := []*historypb.HistoryEvent{
		createTestEventWorkflowExecutionStarted(1, &historypb.WorkflowExecutionStartedEventAttributes{TaskQueue: &taskqueuepb.TaskQueue{Name: taskQueue}}),
		createTestEventWorkflowTaskScheduled(2, &historypb.WorkflowTaskScheduledEventAttributes{TaskQueue: &taskqueuepb.TaskQueue{Name: taskQueue}}),
		createTestEventWorkflowTaskStarted(3),
	}
	task := createWorkflowTask(testEvents, 3, "ReturnPanicWorkflow")
	params := t.getTestWorkerExecutionParams()
	params.WorkflowPanicPolicy = BlockWorkflow

	taskHandler := newWorkflowTaskHandler(params, nil, t.registry)
	wftask := workflowTask{task: task}
	wfctx := t.mustWorkflowContextImpl(&wftask, taskHandler)
	request, err := taskHandler.ProcessWorkflowTask(&wftask, wfctx, nil)
	wfctx.Unlock(err)
	t.NoError(err)
	t.NotNil(request)
	r, ok := request.rawRequest.(*workflowservice.RespondWorkflowTaskCompletedRequest)
	t.True(ok)
	t.EqualValues(enumspb.COMMAND_TYPE_FAIL_WORKFLOW_EXECUTION, r.Commands[0].GetCommandType())
	attr := r.Commands[0].GetFailWorkflowExecutionCommandAttributes()
	t.EqualValues("panicError", attr.GetFailure().GetMessage())
	t.NotNil(attr.GetFailure().GetApplicationFailureInfo())
	t.EqualValues("PanicError", attr.GetFailure().GetApplicationFailureInfo().GetType())
}

func (t *TaskHandlersTestSuite) TestWorkflowTask_WorkflowPanics() {
	taskQueue := "taskQueue"
	testEvents := []*historypb.HistoryEvent{
		createTestEventWorkflowExecutionStarted(1, &historypb.WorkflowExecutionStartedEventAttributes{TaskQueue: &taskqueuepb.TaskQueue{Name: taskQueue}}),
	}
	task := createWorkflowTask(testEvents, 3, "PanicWorkflow")
	params := t.getTestWorkerExecutionParams()
	params.WorkflowPanicPolicy = BlockWorkflow

	taskHandler := newWorkflowTaskHandler(params, nil, t.registry)
	wftask := workflowTask{task: task}
	wfctx := t.mustWorkflowContextImpl(&wftask, taskHandler)
	_, err := taskHandler.ProcessWorkflowTask(&wftask, wfctx, nil)
	wfctx.Unlock(err)
	t.Error(err)
	_, ok := err.(*workflowPanicError)
	t.True(ok)
}

// wftFailureCodec returns encodeErr and decodeErr from every call.
type wftFailureCodec struct {
	encodeErr error
	decodeErr error
}

func (c *wftFailureCodec) Encode(payloads []*commonpb.Payload) ([]*commonpb.Payload, error) {
	return payloads, c.encodeErr
}

func (c *wftFailureCodec) Decode(payloads []*commonpb.Payload) ([]*commonpb.Payload, error) {
	return payloads, c.decodeErr
}

// matchEncodeFailCodec fails Encode only for payloads containing match.
type matchEncodeFailCodec struct {
	match     string
	encodeErr error
}

func (c *matchEncodeFailCodec) Encode(payloads []*commonpb.Payload) ([]*commonpb.Payload, error) {
	for _, p := range payloads {
		if bytes.Contains(p.GetData(), []byte(c.match)) {
			return payloads, c.encodeErr
		}
	}
	return payloads, nil
}

func (c *matchEncodeFailCodec) Decode(payloads []*commonpb.Payload) ([]*commonpb.Payload, error) {
	return payloads, nil
}

func (t *TaskHandlersTestSuite) processMatchEncodeFailure(workflowName, match string, policy WorkflowPanicPolicy, cause error) (*workflowTaskCompletion, error) {
	return t.processMatchEncodeFailureWithHistory(workflowName, match, policy, cause, []*historypb.HistoryEvent{
		createTestEventWorkflowExecutionStarted(1, &historypb.WorkflowExecutionStartedEventAttributes{TaskQueue: &taskqueuepb.TaskQueue{Name: testWorkflowTaskTaskqueue}}),
		createTestEventWorkflowTaskScheduled(2, &historypb.WorkflowTaskScheduledEventAttributes{TaskQueue: &taskqueuepb.TaskQueue{Name: testWorkflowTaskTaskqueue}}),
		createTestEventWorkflowTaskStarted(3),
	})
}

func (t *TaskHandlersTestSuite) processMatchEncodeFailureWithHistory(workflowName, match string, policy WorkflowPanicPolicy, cause error, testEvents []*historypb.HistoryEvent) (*workflowTaskCompletion, error) {
	return t.processMatchEncodeError(workflowName, match, policy, converter.NewWorkflowTaskFailureError(cause), testEvents)
}

func (t *TaskHandlersTestSuite) processMatchEncodeError(workflowName, match string, policy WorkflowPanicPolicy, encodeErr error, testEvents []*historypb.HistoryEvent) (*workflowTaskCompletion, error) {
	task := createWorkflowTask(testEvents, 0, workflowName)
	params := t.getTestWorkerExecutionParams()
	params.WorkflowPanicPolicy = policy
	params.DataConverter = converter.NewCodecDataConverter(
		converter.GetDefaultDataConverter(),
		&matchEncodeFailCodec{match: match, encodeErr: encodeErr},
	)
	params.FailureConverter = NewDefaultFailureConverter(DefaultFailureConverterOptions{
		DataConverter: params.DataConverter,
	})
	taskHandler := newWorkflowTaskHandler(params, nil, t.registry)
	wftask := workflowTask{task: task}
	wfctx := t.mustWorkflowContextImpl(&wftask, taskHandler)
	request, err := taskHandler.ProcessWorkflowTask(&wftask, wfctx, nil)
	wfctx.Unlock(err)
	return request, err
}

func (t *TaskHandlersTestSuite) processInputDecodeFailure(policy WorkflowPanicPolicy, decodeErr error) (*workflowTaskCompletion, error) {
	input, err := converter.GetDefaultDataConverter().ToPayloads([]byte("test-input"))
	t.NoError(err)
	testEvents := []*historypb.HistoryEvent{
		createTestEventWorkflowExecutionStarted(1, &historypb.WorkflowExecutionStartedEventAttributes{
			TaskQueue: &taskqueuepb.TaskQueue{Name: testWorkflowTaskTaskqueue},
			Input:     input,
		}),
		createTestEventWorkflowTaskScheduled(2, &historypb.WorkflowTaskScheduledEventAttributes{TaskQueue: &taskqueuepb.TaskQueue{Name: testWorkflowTaskTaskqueue}}),
		createTestEventWorkflowTaskStarted(3),
	}
	task := createWorkflowTask(testEvents, 0, "HelloWorld_Workflow")
	params := t.getTestWorkerExecutionParams()
	params.WorkflowPanicPolicy = policy
	params.DataConverter = converter.NewCodecDataConverter(
		converter.GetDefaultDataConverter(),
		&wftFailureCodec{decodeErr: decodeErr},
	)

	taskHandler := newWorkflowTaskHandler(params, nil, t.registry)
	wftask := workflowTask{task: task}
	wfctx := t.mustWorkflowContextImpl(&wftask, taskHandler)
	request, err := taskHandler.ProcessWorkflowTask(&wftask, wfctx, nil)
	wfctx.Unlock(err)
	return request, err
}

func (t *TaskHandlersTestSuite) TestWorkflowTask_CodecWorkflowTaskFailureError_InputDecode() {
	for _, policy := range []WorkflowPanicPolicy{BlockWorkflow, FailWorkflow} {
		cause := errors.New("transient codec failure: 503")
		request, err := t.processInputDecodeFailure(policy, converter.NewWorkflowTaskFailureError(cause))

		t.assertCodecWorkflowTaskFailure(request, err, cause, "policy %v", policy)
		// The SDK's decode context must survive.
		t.ErrorContains(err, "unable to decode the workflow function input payload", "policy %v", policy)
		t.ErrorContains(err, "HelloWorld_Workflow", "policy %v", policy)
	}
}

func (t *TaskHandlersTestSuite) processActivityResultDecodeFailure(workflowName string, policy WorkflowPanicPolicy, cause error) (*workflowTaskCompletion, error) {
	// The codec is skipped for nil payloads, so the result must be non-nil.
	activityResult, err := converter.GetDefaultDataConverter().ToPayloads([]byte("activity-result"))
	t.NoError(err)
	return t.processResultDecodeFailure(workflowName, policy, cause,
		createTestEventActivityTaskScheduled(5, &historypb.ActivityTaskScheduledEventAttributes{
			ActivityId:   "0",
			ActivityType: &commonpb.ActivityType{Name: "Greeter_Activity"},
			TaskQueue:    &taskqueuepb.TaskQueue{Name: "tq1"},
		}),
		createTestEventActivityTaskStarted(6, &historypb.ActivityTaskStartedEventAttributes{}),
		createTestEventActivityTaskCompleted(7, &historypb.ActivityTaskCompletedEventAttributes{ScheduledEventId: 5, Result: activityResult}),
	)
}

// processResultDecodeFailure runs a first task that schedules the operation,
// then a second task that delivers resultEvents (starting at event ID 5).
func (t *TaskHandlersTestSuite) processResultDecodeFailure(workflowName string, policy WorkflowPanicPolicy, cause error, resultEvents ...*historypb.HistoryEvent) (*workflowTaskCompletion, error) {
	taskQueue := "tq1"
	testEvents := []*historypb.HistoryEvent{
		createTestEventWorkflowExecutionStarted(1, &historypb.WorkflowExecutionStartedEventAttributes{TaskQueue: &taskqueuepb.TaskQueue{Name: taskQueue}}),
		createTestEventWorkflowTaskScheduled(2, &historypb.WorkflowTaskScheduledEventAttributes{TaskQueue: &taskqueuepb.TaskQueue{Name: taskQueue}}),
		createTestEventWorkflowTaskStarted(3),
		createTestEventWorkflowTaskCompleted(4, &historypb.WorkflowTaskCompletedEventAttributes{ScheduledEventId: 2}),
	}
	testEvents = append(testEvents, resultEvents...)
	testEvents = append(testEvents, createTestEventWorkflowTaskStarted(int64(len(testEvents)+1)))
	params := t.getTestWorkerExecutionParams()
	params.WorkflowPanicPolicy = policy
	params.DataConverter = converter.NewCodecDataConverter(
		converter.GetDefaultDataConverter(),
		&wftFailureCodec{decodeErr: converter.NewWorkflowTaskFailureError(cause)},
	)
	taskHandler := newWorkflowTaskHandler(params, nil, t.registry)

	task := createWorkflowTask(testEvents[0:3], 0, workflowName)
	wftask := workflowTask{task: task}
	wfctx := t.mustWorkflowContextImpl(&wftask, taskHandler)
	request, err := taskHandler.ProcessWorkflowTask(&wftask, wfctx, nil)
	wfctx.Unlock(err)
	t.NoError(err)
	response := request.rawRequest.(*workflowservice.RespondWorkflowTaskCompletedRequest)
	t.Len(response.Commands, 1)

	task = createWorkflowTask(testEvents, 3, workflowName)
	wftask = workflowTask{task: task}
	wfctx = t.mustWorkflowContextImpl(&wftask, taskHandler)
	request, err = taskHandler.ProcessWorkflowTask(&wftask, wfctx, nil)
	wfctx.Unlock(err)
	return request, err
}

func (t *TaskHandlersTestSuite) TestWorkflowTask_CodecWorkflowTaskFailureError_ActivityResultDecode() {
	for _, policy := range []WorkflowPanicPolicy{BlockWorkflow, FailWorkflow} {
		cause := errors.New("transient codec failure on activity result: 503")
		request, err := t.processActivityResultDecodeFailure("HelloWorld_Workflow", policy, cause)

		t.assertCodecWorkflowTaskFailure(request, err, cause, "policy %v", policy)
	}
}

func (t *TaskHandlersTestSuite) TestWorkflowTask_CodecWorkflowTaskFailureError_ActivityResultDecodeHandled() {
	for _, policy := range []WorkflowPanicPolicy{BlockWorkflow, FailWorkflow} {
		cause := errors.New("transient codec failure on activity result: 503")
		request, err := t.processActivityResultDecodeFailure("CodecSwallowActivityResult_Workflow", policy, cause)

		t.assertCodecWorkflowTaskFailure(request, err, cause, "policy %v", policy)
	}
}

func (t *TaskHandlersTestSuite) TestWorkflowTask_CodecWorkflowTaskFailureError_ChildAndNexusResultDecodeHandled() {
	result, err := converter.GetDefaultDataConverter().ToPayloads("result")
	t.NoError(err)
	child := &commonpb.WorkflowExecution{WorkflowId: "codec-child-1", RunId: "child-run"}
	childType := &commonpb.WorkflowType{Name: "HelloWorld_Workflow"}
	cases := map[string]struct {
		start  func(ctx Context) Future
		events []*historypb.HistoryEvent
	}{
		"Child": {
			start: func(ctx Context) Future {
				ctx = WithChildWorkflowOptions(ctx, ChildWorkflowOptions{WorkflowID: child.WorkflowId, WorkflowExecutionTimeout: time.Minute})
				return ExecuteChildWorkflow(ctx, childType.Name)
			},
			events: []*historypb.HistoryEvent{
				createTestEventStartChildWorkflowExecutionInitiated(5, &historypb.StartChildWorkflowExecutionInitiatedEventAttributes{
					WorkflowId: child.WorkflowId, WorkflowType: childType, TaskQueue: &taskqueuepb.TaskQueue{Name: "tq1"},
				}),
				createTestEventChildWorkflowExecutionStarted(6, &historypb.ChildWorkflowExecutionStartedEventAttributes{
					InitiatedEventId: 5, WorkflowExecution: child, WorkflowType: childType,
				}),
				{
					EventId:   7,
					EventType: enumspb.EVENT_TYPE_CHILD_WORKFLOW_EXECUTION_COMPLETED,
					Attributes: &historypb.HistoryEvent_ChildWorkflowExecutionCompletedEventAttributes{ChildWorkflowExecutionCompletedEventAttributes: &historypb.ChildWorkflowExecutionCompletedEventAttributes{
						InitiatedEventId: 5, StartedEventId: 6, WorkflowExecution: child, WorkflowType: childType, Result: result,
					}},
				},
			},
		},
		"Nexus": {
			start: func(ctx Context) Future {
				return NewNexusClient("endpoint", "service").ExecuteOperation(ctx, "op", "input", NexusOperationOptions{})
			},
			events: []*historypb.HistoryEvent{
				{
					EventId:   5,
					EventType: enumspb.EVENT_TYPE_NEXUS_OPERATION_SCHEDULED,
					Attributes: &historypb.HistoryEvent_NexusOperationScheduledEventAttributes{NexusOperationScheduledEventAttributes: &historypb.NexusOperationScheduledEventAttributes{
						Endpoint: "endpoint", Service: "service", Operation: "op",
					}},
				},
				{
					EventId:   6,
					EventType: enumspb.EVENT_TYPE_NEXUS_OPERATION_COMPLETED,
					Attributes: &historypb.HistoryEvent_NexusOperationCompletedEventAttributes{NexusOperationCompletedEventAttributes: &historypb.NexusOperationCompletedEventAttributes{
						ScheduledEventId: 5, Result: result.Payloads[0],
					}},
				},
			},
		},
	}
	for name, c := range cases {
		workflowName := "CodecHandleResultDecode_" + name
		start := c.start
		t.registry.RegisterWorkflowWithOptions(func(ctx Context, _ []byte) error {
			var out string
			_ = start(ctx).Get(ctx, &out)
			return nil
		}, RegisterWorkflowOptions{Name: workflowName})
		for _, policy := range []WorkflowPanicPolicy{BlockWorkflow, FailWorkflow} {
			cause := errors.New("transient codec failure: 503")
			request, err := t.processResultDecodeFailure(workflowName, policy, cause, c.events...)
			t.assertCodecWorkflowTaskFailure(request, err, cause, "%s policy %v", workflowName, policy)
		}
	}
}

func (t *TaskHandlersTestSuite) TestWorkflowTask_CodecWorkflowTaskFailureError_ActivityArgEncode() {
	for _, policy := range []WorkflowPanicPolicy{BlockWorkflow, FailWorkflow} {
		testEvents := []*historypb.HistoryEvent{
			createTestEventWorkflowExecutionStarted(1, &historypb.WorkflowExecutionStartedEventAttributes{TaskQueue: &taskqueuepb.TaskQueue{Name: testWorkflowTaskTaskqueue}}),
			createTestEventWorkflowTaskScheduled(2, &historypb.WorkflowTaskScheduledEventAttributes{TaskQueue: &taskqueuepb.TaskQueue{Name: testWorkflowTaskTaskqueue}}),
			createTestEventWorkflowTaskStarted(3),
		}
		task := createWorkflowTask(testEvents, 0, "CodecEncodeArg_Workflow")
		params := t.getTestWorkerExecutionParams()
		params.WorkflowPanicPolicy = policy
		cause := errors.New("transient codec failure on activity args: 503")
		params.DataConverter = converter.NewCodecDataConverter(
			converter.GetDefaultDataConverter(),
			&wftFailureCodec{encodeErr: converter.NewWorkflowTaskFailureError(cause)},
		)
		taskHandler := newWorkflowTaskHandler(params, nil, t.registry)
		wftask := workflowTask{task: task}
		wfctx := t.mustWorkflowContextImpl(&wftask, taskHandler)
		request, err := taskHandler.ProcessWorkflowTask(&wftask, wfctx, nil)
		wfctx.Unlock(err)

		t.assertCodecWorkflowTaskFailure(request, err, cause, "policy %v", policy)
	}
}

func (t *TaskHandlersTestSuite) TestWorkflowTask_CodecWorkflowTaskFailureError_ChildWorkflowArgEncode() {
	for _, policy := range []WorkflowPanicPolicy{BlockWorkflow, FailWorkflow} {
		testEvents := []*historypb.HistoryEvent{
			createTestEventWorkflowExecutionStarted(1, &historypb.WorkflowExecutionStartedEventAttributes{TaskQueue: &taskqueuepb.TaskQueue{Name: testWorkflowTaskTaskqueue}}),
			createTestEventWorkflowTaskScheduled(2, &historypb.WorkflowTaskScheduledEventAttributes{TaskQueue: &taskqueuepb.TaskQueue{Name: testWorkflowTaskTaskqueue}}),
			createTestEventWorkflowTaskStarted(3),
		}
		task := createWorkflowTask(testEvents, 0, "CodecChildArg_Workflow")
		params := t.getTestWorkerExecutionParams()
		params.WorkflowPanicPolicy = policy
		cause := errors.New("transient codec failure on child workflow args: 503")
		params.DataConverter = converter.NewCodecDataConverter(
			converter.GetDefaultDataConverter(),
			&wftFailureCodec{encodeErr: converter.NewWorkflowTaskFailureError(cause)},
		)
		taskHandler := newWorkflowTaskHandler(params, nil, t.registry)
		wftask := workflowTask{task: task}
		wfctx := t.mustWorkflowContextImpl(&wftask, taskHandler)
		request, err := taskHandler.ProcessWorkflowTask(&wftask, wfctx, nil)
		wfctx.Unlock(err)

		t.assertCodecWorkflowTaskFailure(request, err, cause, "policy %v", policy)
	}
}

func (t *TaskHandlersTestSuite) TestWorkflowTask_CodecWorkflowTaskFailureError_ChildWorkflowArgEncodeUnpropagated() {
	for _, workflowName := range []string{"CodecIgnoreChildArg_Workflow", "CodecHandleChildArg_Workflow"} {
		for _, policy := range []WorkflowPanicPolicy{BlockWorkflow, FailWorkflow} {
			testEvents := []*historypb.HistoryEvent{
				createTestEventWorkflowExecutionStarted(1, &historypb.WorkflowExecutionStartedEventAttributes{TaskQueue: &taskqueuepb.TaskQueue{Name: testWorkflowTaskTaskqueue}}),
				createTestEventWorkflowTaskScheduled(2, &historypb.WorkflowTaskScheduledEventAttributes{TaskQueue: &taskqueuepb.TaskQueue{Name: testWorkflowTaskTaskqueue}}),
				createTestEventWorkflowTaskStarted(3),
			}
			task := createWorkflowTask(testEvents, 0, workflowName)
			params := t.getTestWorkerExecutionParams()
			params.WorkflowPanicPolicy = policy
			cause := errors.New("transient codec failure on unpropagated child workflow args: 503")
			params.DataConverter = converter.NewCodecDataConverter(
				converter.GetDefaultDataConverter(),
				&wftFailureCodec{encodeErr: converter.NewWorkflowTaskFailureError(cause)},
			)
			taskHandler := newWorkflowTaskHandler(params, nil, t.registry)
			wftask := workflowTask{task: task}
			wfctx := t.mustWorkflowContextImpl(&wftask, taskHandler)
			request, err := taskHandler.ProcessWorkflowTask(&wftask, wfctx, nil)
			wfctx.Unlock(err)

			t.assertCodecWorkflowTaskFailure(request, err, cause, "%s policy %v", workflowName, policy)
		}
	}
}

// Summary encoding otherwise panics with a formatted string, dropping the marker.
func (t *TaskHandlersTestSuite) TestWorkflowTask_CodecWorkflowTaskFailureError_SideEffectSummaryEncode() {
	for _, policy := range []WorkflowPanicPolicy{BlockWorkflow, FailWorkflow} {
		cause := errors.New("transient codec failure on side effect summary: 503")
		request, err := t.processMatchEncodeFailure("CodecSideEffectSummary_Workflow", sideEffectSummaryMatch, policy, cause)

		t.assertCodecWorkflowTaskFailure(request, err, cause, "policy %v", policy)
	}
}

func (t *TaskHandlersTestSuite) TestWorkflowTask_CodecWorkflowTaskFailureError_MutableSideEffectSummaryEncode() {
	for _, policy := range []WorkflowPanicPolicy{BlockWorkflow, FailWorkflow} {
		cause := errors.New("transient codec failure on mutable side effect summary: 503")
		request, err := t.processMatchEncodeFailure("CodecMutableSideEffectSummary_Workflow", mutableSideEffectSummaryMatch, policy, cause)

		t.assertCodecWorkflowTaskFailure(request, err, cause, "policy %v", policy)
	}
}

func (t *TaskHandlersTestSuite) TestWorkflowTask_CodecUnmarkedDecodeError_FailsWorkflow() {
	request, err := t.processInputDecodeFailure(BlockWorkflow, errors.New("plain unmarked codec failure"))

	t.NoError(err)
	t.NotNil(request)
	r, ok := request.rawRequest.(*workflowservice.RespondWorkflowTaskCompletedRequest)
	t.True(ok)
	t.Equal(1, len(r.Commands))
	t.Equal(enumspb.COMMAND_TYPE_FAIL_WORKFLOW_EXECUTION, r.Commands[0].GetCommandType())
}

// Only markers returned by a PayloadCodec are honored.
func (t *TaskHandlersTestSuite) TestWorkflowTask_WorkflowTaskFailureErrorReturnedDirectly_FailsWorkflow() {
	testEvents := []*historypb.HistoryEvent{
		createTestEventWorkflowExecutionStarted(1, &historypb.WorkflowExecutionStartedEventAttributes{TaskQueue: &taskqueuepb.TaskQueue{Name: testWorkflowTaskTaskqueue}}),
		createTestEventWorkflowTaskScheduled(2, &historypb.WorkflowTaskScheduledEventAttributes{TaskQueue: &taskqueuepb.TaskQueue{Name: testWorkflowTaskTaskqueue}}),
		createTestEventWorkflowTaskStarted(3),
	}
	task := createWorkflowTask(testEvents, 0, "ReturnWorkflowTaskFailureMarker_Workflow")
	params := t.getTestWorkerExecutionParams()
	params.WorkflowPanicPolicy = BlockWorkflow
	taskHandler := newWorkflowTaskHandler(params, nil, t.registry)
	wftask := workflowTask{task: task}
	wfctx := t.mustWorkflowContextImpl(&wftask, taskHandler)
	request, err := taskHandler.ProcessWorkflowTask(&wftask, wfctx, nil)
	wfctx.Unlock(err)

	t.NoError(err)
	t.NotNil(request)
	r, ok := request.rawRequest.(*workflowservice.RespondWorkflowTaskCompletedRequest)
	t.True(ok)
	t.Equal(1, len(r.Commands))
	t.Equal(enumspb.COMMAND_TYPE_FAIL_WORKFLOW_EXECUTION, r.Commands[0].GetCommandType())
}

const encodeFailMatch = "codec-encode-fail"

func (t *TaskHandlersTestSuite) assertCodecWorkflowTaskFailure(request *workflowTaskCompletion, err, cause error, msgAndArgs ...any) {
	t.Error(err, msgAndArgs...)
	t.Nil(request, msgAndArgs...)
	var marker *converter.WorkflowTaskFailureError
	t.True(errors.As(err, &marker), msgAndArgs...)
	t.True(errors.Is(err, cause), msgAndArgs...)
	var panicErr *PanicError
	t.False(errors.As(err, &panicErr), msgAndArgs...)
	var workflowPanicErr *workflowPanicError
	t.False(errors.As(err, &workflowPanicErr), msgAndArgs...)
}

func (t *TaskHandlersTestSuite) TestWorkflowTask_CodecWorkflowTaskFailureError_FutureEncodeSites() {
	activityCtx := func(ctx Context, summary string) Context {
		return WithActivityOptions(ctx, ActivityOptions{
			TaskQueue:              "taskQueue",
			ScheduleToStartTimeout: time.Minute,
			StartToCloseTimeout:    time.Minute,
			Summary:                summary,
		})
	}
	childCtx := func(ctx Context, opts ChildWorkflowOptions) Context {
		opts.WorkflowID = "codec-child-1"
		opts.WorkflowExecutionTimeout = time.Minute
		return WithChildWorkflowOptions(ctx, opts)
	}
	sites := map[string]func(ctx Context) Future{
		"SignalExternalInput": func(ctx Context) Future {
			return SignalExternalWorkflow(ctx, "target-wf", "", "signal", encodeFailMatch)
		},
		"NexusInput": func(ctx Context) Future {
			return NewNexusClient("endpoint", "service").ExecuteOperation(ctx, "op", encodeFailMatch, NexusOperationOptions{})
		},
		"NexusSummary": func(ctx Context) Future {
			return NewNexusClient("endpoint", "service").ExecuteOperation(ctx, "op", "input", NexusOperationOptions{Summary: encodeFailMatch})
		},
		"ActivitySummary": func(ctx Context) Future {
			return ExecuteActivity(activityCtx(ctx, encodeFailMatch), "Greeter_Activity")
		},
		"ChildSummary": func(ctx Context) Future {
			return ExecuteChildWorkflow(childCtx(ctx, ChildWorkflowOptions{StaticSummary: encodeFailMatch}), "HelloWorld_Workflow")
		},
	}
	for site, start := range sites {
		ignoreName := "CodecIgnoreFuture_" + site
		handleName := "CodecHandleFuture_" + site
		t.registry.RegisterWorkflowWithOptions(func(ctx Context, _ []byte) error {
			start(ctx)
			return nil
		}, RegisterWorkflowOptions{Name: ignoreName})
		t.registry.RegisterWorkflowWithOptions(func(ctx Context, _ []byte) error {
			_ = start(ctx).Get(ctx, nil)
			return nil
		}, RegisterWorkflowOptions{Name: handleName})
		for _, workflowName := range []string{ignoreName, handleName} {
			for _, policy := range []WorkflowPanicPolicy{BlockWorkflow, FailWorkflow} {
				cause := errors.New("transient codec failure: 503")
				request, err := t.processMatchEncodeFailure(workflowName, encodeFailMatch, policy, cause)
				t.assertCodecWorkflowTaskFailure(request, err, cause, "%s policy %v", workflowName, policy)
			}
		}
	}
}

// Unmarked errors at these sites are still returned from Get.
func (t *TaskHandlersTestSuite) TestWorkflowTask_CodecUnmarkedEncodeError_ReturnedFromFuture() {
	t.registry.RegisterWorkflowWithOptions(func(ctx Context, _ []byte) error {
		return SignalExternalWorkflow(ctx, "target-wf", "", "signal", encodeFailMatch).Get(ctx, nil)
	}, RegisterWorkflowOptions{Name: "CodecUnmarkedSignalExternalInput_Workflow"})
	request, err := t.processMatchEncodeError("CodecUnmarkedSignalExternalInput_Workflow", encodeFailMatch, BlockWorkflow,
		errors.New("plain unmarked codec failure"), []*historypb.HistoryEvent{
			createTestEventWorkflowExecutionStarted(1, &historypb.WorkflowExecutionStartedEventAttributes{TaskQueue: &taskqueuepb.TaskQueue{Name: testWorkflowTaskTaskqueue}}),
			createTestEventWorkflowTaskScheduled(2, &historypb.WorkflowTaskScheduledEventAttributes{TaskQueue: &taskqueuepb.TaskQueue{Name: testWorkflowTaskTaskqueue}}),
			createTestEventWorkflowTaskStarted(3),
		})

	t.NoError(err)
	r := request.rawRequest.(*workflowservice.RespondWorkflowTaskCompletedRequest)
	t.Len(r.Commands, 1)
	t.Equal(enumspb.COMMAND_TYPE_FAIL_WORKFLOW_EXECUTION, r.Commands[0].GetCommandType())
}

func (t *TaskHandlersTestSuite) TestWorkflowTask_CodecWorkflowTaskFailureError_CompletionEncodeSites() {
	sites := map[string]func(ctx Context) (string, error){
		"WorkflowResult": func(Context) (string, error) {
			return encodeFailMatch, nil
		},
		"ContinueAsNewInput": func(ctx Context) (string, error) {
			return "", NewContinueAsNewError(ctx, "HelloWorld_Workflow", encodeFailMatch)
		},
		"FailureDetails": func(Context) (string, error) {
			return "", NewApplicationError("failed", "type", false, nil, encodeFailMatch)
		},
		"TimerSummary": func(ctx Context) (string, error) {
			return "", NewTimerWithOptions(ctx, time.Minute, TimerOptions{Summary: encodeFailMatch}).Get(ctx, nil)
		},
		"SideEffectValue": func(ctx Context) (string, error) {
			SideEffect(ctx, func(Context) any { return encodeFailMatch })
			return "", nil
		},
		"MutableSideEffectValue": func(ctx Context) (string, error) {
			MutableSideEffect(ctx, "mse-id", func(Context) any { return encodeFailMatch }, func(a, b any) bool { return a == b })
			return "", nil
		},
		"VersionMarker": func(ctx Context) (string, error) {
			GetVersion(ctx, encodeFailMatch, DefaultVersion, 1)
			return "", nil
		},
	}
	for site, fn := range sites {
		workflowName := "CodecCompletionEncode_" + site
		t.registry.RegisterWorkflowWithOptions(fn, RegisterWorkflowOptions{Name: workflowName})
		for _, policy := range []WorkflowPanicPolicy{BlockWorkflow, FailWorkflow} {
			cause := errors.New("transient codec failure: 503")
			request, err := t.processMatchEncodeFailure(workflowName, encodeFailMatch, policy, cause)
			t.assertCodecWorkflowTaskFailure(request, err, cause, "%s policy %v", workflowName, policy)
		}
	}
}

func (t *TaskHandlersTestSuite) TestWorkflowTask_CodecWorkflowTaskFailureError_UpdateResultEncode() {
	t.registry.RegisterWorkflowWithOptions(func(ctx Context) error {
		if err := SetUpdateHandler(ctx, "update", func(Context) (string, error) {
			return encodeFailMatch, nil
		}, UpdateHandlerOptions{}); err != nil {
			return err
		}
		return Await(ctx, func() bool { return false })
	}, RegisterWorkflowOptions{Name: "CodecUpdateResultEncode_Workflow"})
	for _, policy := range []WorkflowPanicPolicy{BlockWorkflow, FailWorkflow} {
		cause := errors.New("transient codec failure: 503")
		request, err := t.processMatchEncodeFailureWithHistory("CodecUpdateResultEncode_Workflow", encodeFailMatch, policy, cause, []*historypb.HistoryEvent{
			createTestEventWorkflowExecutionStarted(1, &historypb.WorkflowExecutionStartedEventAttributes{TaskQueue: &taskqueuepb.TaskQueue{Name: testWorkflowTaskTaskqueue}}),
			createTestEventWorkflowExecutionUpdateAdmitted(2, &historypb.WorkflowExecutionUpdateAdmittedEventAttributes{
				Request: &updatepb.Request{
					Meta:  &updatepb.Meta{UpdateId: "update-1"},
					Input: &updatepb.Input{Name: "update"},
				},
			}),
			createTestEventWorkflowTaskScheduled(3, &historypb.WorkflowTaskScheduledEventAttributes{TaskQueue: &taskqueuepb.TaskQueue{Name: testWorkflowTaskTaskqueue}}),
			createTestEventWorkflowTaskStarted(4),
		})
		t.assertCodecWorkflowTaskFailure(request, err, cause, "policy %v", policy)
	}
}

// Getters other than Future.Get return the marker to the workflow.
func (t *TaskHandlersTestSuite) TestWorkflowTask_CodecWorkflowTaskFailureError_LastCompletionResultReturnedToWorkflow() {
	t.registry.RegisterWorkflowWithOptions(func(ctx Context) (bool, error) {
		var last string
		err := GetLastCompletionResult(ctx, &last)
		var marker *converter.WorkflowTaskFailureError
		return errors.As(err, &marker), nil
	}, RegisterWorkflowOptions{Name: "CodecLastCompletionResult_Workflow"})
	lastResult, err := converter.GetDefaultDataConverter().ToPayloads("last")
	t.NoError(err)
	testEvents := []*historypb.HistoryEvent{
		createTestEventWorkflowExecutionStarted(1, &historypb.WorkflowExecutionStartedEventAttributes{
			TaskQueue:            &taskqueuepb.TaskQueue{Name: testWorkflowTaskTaskqueue},
			LastCompletionResult: lastResult,
		}),
		createTestEventWorkflowTaskScheduled(2, &historypb.WorkflowTaskScheduledEventAttributes{TaskQueue: &taskqueuepb.TaskQueue{Name: testWorkflowTaskTaskqueue}}),
		createTestEventWorkflowTaskStarted(3),
	}
	for _, policy := range []WorkflowPanicPolicy{BlockWorkflow, FailWorkflow} {
		task := createWorkflowTask(testEvents, 0, "CodecLastCompletionResult_Workflow")
		params := t.getTestWorkerExecutionParams()
		params.WorkflowPanicPolicy = policy
		params.DataConverter = converter.NewCodecDataConverter(
			converter.GetDefaultDataConverter(),
			&matchDecodeFailCodec{match: "last", decodeErr: converter.NewWorkflowTaskFailureError(errors.New("transient codec failure: 503"))},
		)
		taskHandler := newWorkflowTaskHandler(params, nil, t.registry)
		wftask := workflowTask{task: task}
		wfctx := t.mustWorkflowContextImpl(&wftask, taskHandler)
		request, err := taskHandler.ProcessWorkflowTask(&wftask, wfctx, nil)
		wfctx.Unlock(err)

		t.NoError(err, "policy %v", policy)
		response := request.rawRequest.(*workflowservice.RespondWorkflowTaskCompletedRequest)
		t.Len(response.Commands, 1, "policy %v", policy)
		attrs := response.Commands[0].GetCompleteWorkflowExecutionCommandAttributes()
		t.NotNil(attrs, "policy %v", policy)
		var sawMarker bool
		t.NoError(converter.GetDefaultDataConverter().FromPayloads(attrs.GetResult(), &sawMarker))
		t.True(sawMarker, "policy %v", policy)
	}
}

// matchDecodeFailCodec fails Decode only for payloads containing match.
type matchDecodeFailCodec struct {
	match     string
	decodeErr error
}

func (c *matchDecodeFailCodec) Encode(payloads []*commonpb.Payload) ([]*commonpb.Payload, error) {
	return payloads, nil
}

func (c *matchDecodeFailCodec) Decode(payloads []*commonpb.Payload) ([]*commonpb.Payload, error) {
	for _, p := range payloads {
		if bytes.Contains(p.GetData(), []byte(c.match)) {
			return payloads, c.decodeErr
		}
	}
	return payloads, nil
}

func (t *TaskHandlersTestSuite) processLocalActivityMarkerEncodeFailure(policy WorkflowPanicPolicy, cause error) (*workflowTaskCompletion, error) {
	return t.processLocalActivityEncodeFailure("LocalActivityMarkerEncodeFail_Workflow", policy,
		&wftFailureCodec{encodeErr: converter.NewWorkflowTaskFailureError(cause)})
}

func (t *TaskHandlersTestSuite) processLocalActivityEncodeFailure(workflowName string, policy WorkflowPanicPolicy, codec converter.PayloadCodec) (*workflowTaskCompletion, error) {
	testEvents := []*historypb.HistoryEvent{
		createTestEventWorkflowExecutionStarted(1, &historypb.WorkflowExecutionStartedEventAttributes{
			WorkflowTaskTimeout: durationpb.New(time.Minute),
			TaskQueue:           &taskqueuepb.TaskQueue{Name: testWorkflowTaskTaskqueue},
		}),
		createTestEventWorkflowTaskScheduled(2, &historypb.WorkflowTaskScheduledEventAttributes{}),
		createTestEventWorkflowTaskStarted(3),
	}

	task := createWorkflowTask(testEvents, 0, workflowName)
	stopCh := make(chan struct{})
	defer close(stopCh)
	params := t.getTestWorkerExecutionParams()
	params.WorkflowPanicPolicy = policy
	params.WorkerStopChannel = stopCh
	params.DataConverter = converter.NewCodecDataConverter(converter.GetDefaultDataConverter(), codec)
	params.FailureConverter = NewDefaultFailureConverter(DefaultFailureConverterOptions{
		DataConverter: params.DataConverter,
	})

	taskHandler := newWorkflowTaskHandler(params, nil, t.registry)
	laTunnel := newLocalActivityTunnel(params.WorkerStopChannel)
	taskHandlerImpl, ok := taskHandler.(*workflowTaskHandlerImpl)
	t.True(ok)
	taskHandlerImpl.laTunnel = laTunnel

	laTaskPoller := newLocalActivityPoller(params, laTunnel, nil, nil, stopCh)
	go func() {
		task, err := laTaskPoller.PollTask(pollerGroupLease{})
		if err != nil {
			return
		}
		_ = laTaskPoller.ProcessTask(task)
	}()

	laResultCh := make(chan *localActivityResult)
	laRetryCh := make(chan *localActivityTask)
	wftask := workflowTask{task: task, laResultCh: laResultCh, laRetryCh: laRetryCh}
	wfctx := t.mustWorkflowContextImpl(&wftask, taskHandler)
	request, err := taskHandler.ProcessWorkflowTask(&wftask, wfctx, nil)
	wfctx.Unlock(err)
	return request, err
}

func (t *TaskHandlersTestSuite) TestWorkflowTask_CodecWorkflowTaskFailureError_LocalActivityMarkerEncode() {
	t.registry.RegisterWorkflowWithOptions(
		func(ctx Context, input []byte) error {
			ctx = WithLocalActivityOptions(ctx, LocalActivityOptions{ScheduleToCloseTimeout: time.Minute})
			return ExecuteLocalActivity(ctx, func() error { return nil }).Get(ctx, nil)
		},
		RegisterWorkflowOptions{Name: "LocalActivityMarkerEncodeFail_Workflow"},
	)
	for _, policy := range []WorkflowPanicPolicy{BlockWorkflow, FailWorkflow} {
		cause := errors.New("transient codec failure on local activity marker: 503")
		request, err := t.processLocalActivityMarkerEncodeFailure(policy, cause)

		t.assertCodecWorkflowTaskFailure(request, err, cause, "policy %v", policy)
	}
}

func (t *TaskHandlersTestSuite) TestGetWorkflowInfo() {
	parentID := "parentID"
	parentRunID := "parentRun"
	cronSchedule := "5 4 * * *"
	continuedRunID := uuid.NewString()
	parentExecution := &commonpb.WorkflowExecution{
		WorkflowId: parentID,
		RunId:      parentRunID,
	}
	parentNamespace := "parentNamespace"
	var attempt int32 = 123
	executionTimeout := 213456 * time.Second
	runTimeout := 21098 * time.Second
	taskTimeout := 21 * time.Second
	workflowType := "GetWorkflowInfoWorkflow"
	lastCompletionResult, err := converter.GetDefaultDataConverter().ToPayloads("lastCompletionData")
	t.NoError(err)
	startedEventAttributes := &historypb.WorkflowExecutionStartedEventAttributes{
		Input:                    lastCompletionResult,
		TaskQueue:                &taskqueuepb.TaskQueue{Name: testWorkflowTaskTaskqueue},
		ParentWorkflowExecution:  parentExecution,
		RootWorkflowExecution:    parentExecution,
		CronSchedule:             cronSchedule,
		ContinuedExecutionRunId:  continuedRunID,
		ParentWorkflowNamespace:  parentNamespace,
		Attempt:                  attempt,
		WorkflowExecutionTimeout: durationpb.New(executionTimeout),
		WorkflowRunTimeout:       durationpb.New(runTimeout),
		WorkflowTaskTimeout:      durationpb.New(taskTimeout),
		LastCompletionResult:     lastCompletionResult,
	}
	testEvents := []*historypb.HistoryEvent{
		createTestEventWorkflowExecutionStarted(1, startedEventAttributes),
	}
	task := createWorkflowTask(testEvents, 3, workflowType)
	params := t.getTestWorkerExecutionParams()
	params.WorkflowPanicPolicy = BlockWorkflow

	taskHandler := newWorkflowTaskHandler(params, nil, t.registry)
	wftask := workflowTask{task: task}
	wfctx := t.mustWorkflowContextImpl(&wftask, taskHandler)
	request, err := taskHandler.ProcessWorkflowTask(&wftask, wfctx, nil)
	wfctx.Unlock(err)
	t.NoError(err)
	t.NotNil(request)
	r, ok := request.rawRequest.(*workflowservice.RespondWorkflowTaskCompletedRequest)
	t.True(ok)
	t.EqualValues(enumspb.COMMAND_TYPE_COMPLETE_WORKFLOW_EXECUTION, r.Commands[0].GetCommandType())
	attr := r.Commands[0].GetCompleteWorkflowExecutionCommandAttributes()
	var result WorkflowInfo
	t.NoError(converter.GetDefaultDataConverter().FromPayloads(attr.Result, &result))
	t.EqualValues(testWorkflowTaskTaskqueue, result.TaskQueueName)
	t.EqualValues(parentID, result.ParentWorkflowExecution.ID)
	t.EqualValues(parentRunID, result.ParentWorkflowExecution.RunID)
	t.EqualValues(parentID, result.RootWorkflowExecution.ID)
	t.EqualValues(parentRunID, result.RootWorkflowExecution.RunID)
	t.EqualValues(cronSchedule, result.CronSchedule)
	t.EqualValues(continuedRunID, result.ContinuedExecutionRunID)
	t.EqualValues(parentNamespace, result.ParentWorkflowNamespace)
	t.EqualValues(attempt, result.Attempt)
	t.EqualValues(executionTimeout, result.WorkflowExecutionTimeout)
	t.EqualValues(runTimeout, result.WorkflowRunTimeout)
	t.EqualValues(taskTimeout, result.WorkflowTaskTimeout)
	t.EqualValues(workflowType, result.WorkflowType.Name)
	t.EqualValues(testNamespace, result.Namespace)
}

func (t *TaskHandlersTestSuite) TestConsistentQuery_InvalidQueryTask() {
	params := t.getTestWorkerExecutionParams()
	params.WorkflowPanicPolicy = BlockWorkflow

	taskHandler := newWorkflowTaskHandler(params, nil, t.registry)
	testEvents := []*historypb.HistoryEvent{
		createTestEventWorkflowExecutionStarted(1, &historypb.WorkflowExecutionStartedEventAttributes{TaskQueue: &taskqueuepb.TaskQueue{Name: testWorkflowTaskTaskqueue}}),
	}
	task := createWorkflowTask(testEvents, 3, "HelloWorld_Workflow")
	task.Query = &querypb.WorkflowQuery{}
	task.Queries = map[string]*querypb.WorkflowQuery{"query_id": {}}
	newWorkflowTaskWorkerInternal(taskHandler, taskHandler, t.client, params, make(chan struct{}), nil)
	// query and queries are both specified so this is an invalid task
	wftask := workflowTask{task: task}
	wfctx := t.mustWorkflowContextImpl(&wftask, taskHandler)
	request, err := taskHandler.ProcessWorkflowTask(&wftask, wfctx, nil)
	wfctx.Unlock(err)

	t.Error(err)
	t.Nil(request)
	t.Contains(err.Error(), "invalid query workflow task")

	// There should be nothing in the cache.
	t.EqualValues(params.cache.getWorkflowCache().Size(), 0)
}

func (t *TaskHandlersTestSuite) TestConsistentQuery_Success() {
	numberOfSignalsToComplete, err := converter.GetDefaultDataConverter().ToPayloads(2)
	t.NoError(err)
	signal, err := converter.GetDefaultDataConverter().ToPayloads("signal data")
	t.NoError(err)
	testEvents := []*historypb.HistoryEvent{
		createTestEventWorkflowExecutionStarted(1, &historypb.WorkflowExecutionStartedEventAttributes{
			TaskQueue: &taskqueuepb.TaskQueue{Name: testWorkflowTaskTaskqueue},
			Input:     numberOfSignalsToComplete,
		}),
		createTestEventWorkflowTaskScheduled(2, &historypb.WorkflowTaskScheduledEventAttributes{}),
		createTestEventWorkflowTaskStarted(3),
		createTestEventWorkflowTaskCompleted(4, &historypb.WorkflowTaskCompletedEventAttributes{
			ScheduledEventId: 2,
		}),
		createTestEventWorkflowExecutionSignaledWithPayload(5, signalCh, signal),
		createTestEventWorkflowTaskScheduled(6, &historypb.WorkflowTaskScheduledEventAttributes{}),
		createTestEventWorkflowTaskStarted(7),
	}

	queries := map[string]*querypb.WorkflowQuery{
		"id1": {QueryType: queryType},
		"id2": {QueryType: errQueryType},
	}
	task := createWorkflowTaskWithQueries(testEvents[0:3], 0, "QuerySignalWorkflow", queries, false)

	params := t.getTestWorkerExecutionParams()

	taskHandler := newWorkflowTaskHandler(params, nil, t.registry)
	wftask := workflowTask{task: task}
	wfctx := t.mustWorkflowContextImpl(&wftask, taskHandler)
	request, err := taskHandler.ProcessWorkflowTask(&wftask, wfctx, nil)
	wfctx.Unlock(err)
	response := request.rawRequest.(*workflowservice.RespondWorkflowTaskCompletedRequest)
	t.NoError(err)
	t.NotNil(response)
	t.Len(response.Commands, 0)
	answer, _ := converter.GetDefaultDataConverter().ToPayloads(startingQueryValue)
	expectedQueryResults := map[string]*querypb.WorkflowQueryResult{
		"id1": {
			ResultType: enumspb.QUERY_RESULT_TYPE_ANSWERED,
			Answer:     answer,
		},
		"id2": {
			ResultType:   enumspb.QUERY_RESULT_TYPE_FAILED,
			ErrorMessage: queryErr,
		},
	}
	t.assertQueryResultsEqual(expectedQueryResults, response.QueryResults)

	secondTask := createWorkflowTaskWithQueries(testEvents, 3, "QuerySignalWorkflow", queries, false)
	secondTask.WorkflowExecution.RunId = task.WorkflowExecution.RunId
	wftask = workflowTask{task: secondTask}
	wfctx = t.mustWorkflowContextImpl(&wftask, taskHandler)
	request, err = taskHandler.ProcessWorkflowTask(&wftask, wfctx, nil)
	wfctx.Unlock(err)
	response = request.rawRequest.(*workflowservice.RespondWorkflowTaskCompletedRequest)
	t.NoError(err)
	t.NotNil(response)
	t.Len(response.Commands, 1)
	answer, _ = converter.GetDefaultDataConverter().ToPayloads("signal data")
	expectedQueryResults = map[string]*querypb.WorkflowQueryResult{
		"id1": {
			ResultType: enumspb.QUERY_RESULT_TYPE_ANSWERED,
			Answer:     answer,
		},
		"id2": {
			ResultType:   enumspb.QUERY_RESULT_TYPE_FAILED,
			ErrorMessage: queryErr,
		},
	}
	t.assertQueryResultsEqual(expectedQueryResults, response.QueryResults)

	// clean up workflow left in cache
	params.cache.getWorkflowCache().Delete(task.WorkflowExecution.RunId)
}

func (t *TaskHandlersTestSuite) assertQueryResultsEqual(expected map[string]*querypb.WorkflowQueryResult, actual map[string]*querypb.WorkflowQueryResult) {
	t.T().Helper()
	t.Equal(len(expected), len(actual))
	for expectedID, expectedResult := range expected {
		t.Contains(actual, expectedID)
		t.True(proto.Equal(expectedResult, actual[expectedID]),
			"expected %v = %v", expectedResult, actual[expectedID])
	}
}

func (t *TaskHandlersTestSuite) TestWorkflowTask_CancelActivityBeforeSent() {
	// Schedule an activity and see if we complete workflow.
	testEvents := []*historypb.HistoryEvent{
		createTestEventWorkflowExecutionStarted(1, &historypb.WorkflowExecutionStartedEventAttributes{TaskQueue: &taskqueuepb.TaskQueue{Name: testWorkflowTaskTaskqueue}}),
		createTestEventWorkflowTaskScheduled(2, &historypb.WorkflowTaskScheduledEventAttributes{}),
		createTestEventWorkflowTaskStarted(3),
	}
	task := createWorkflowTask(testEvents, 0, "HelloWorld_WorkflowCancel")

	params := t.getTestWorkerExecutionParams()
	taskHandler := newWorkflowTaskHandler(params, nil, t.registry)
	wftask := workflowTask{task: task}
	wfctx := t.mustWorkflowContextImpl(&wftask, taskHandler)
	request, err := taskHandler.ProcessWorkflowTask(&wftask, wfctx, nil)
	wfctx.Unlock(err)
	response := request.rawRequest.(*workflowservice.RespondWorkflowTaskCompletedRequest)
	t.NoError(err)
	t.NotNil(response)
	t.Equal(3, len(response.Commands))
	t.Equal(enumspb.COMMAND_TYPE_SCHEDULE_ACTIVITY_TASK, response.Commands[0].GetCommandType())
	t.Equal(enumspb.COMMAND_TYPE_REQUEST_CANCEL_ACTIVITY_TASK, response.Commands[1].GetCommandType())
	t.Equal(enumspb.COMMAND_TYPE_COMPLETE_WORKFLOW_EXECUTION, response.Commands[2].GetCommandType())
	t.NotNil(response.Commands[2].GetCompleteWorkflowExecutionCommandAttributes())
}

func (t *TaskHandlersTestSuite) TestWorkflowTask_PageToken() {
	// Schedule a command activity and see if we complete workflow.
	testEvents := []*historypb.HistoryEvent{
		createTestEventWorkflowExecutionStarted(1, &historypb.WorkflowExecutionStartedEventAttributes{TaskQueue: &taskqueuepb.TaskQueue{Name: testWorkflowTaskTaskqueue}}),
		createTestEventWorkflowTaskScheduled(2, &historypb.WorkflowTaskScheduledEventAttributes{}),
	}
	task := createWorkflowTask(testEvents, 0, "HelloWorld_Workflow")
	task.NextPageToken = []byte("token")

	params := t.getTestWorkerExecutionParams()

	nextEvents := []*historypb.HistoryEvent{
		createTestEventWorkflowTaskStarted(3),
	}

	historyIterator := &historyIteratorImpl{
		iteratorFunc: func(nextToken []byte) (*historypb.History, []byte, error) {
			return &historypb.History{Events: nextEvents}, nil, nil
		},
	}
	taskHandler := newWorkflowTaskHandler(params, nil, t.registry)
	wftask := workflowTask{task: task, historyIterator: historyIterator}
	wfctx := t.mustWorkflowContextImpl(&wftask, taskHandler)
	request, err := taskHandler.ProcessWorkflowTask(&wftask, wfctx, nil)
	wfctx.Unlock(err)
	response := request.rawRequest.(*workflowservice.RespondWorkflowTaskCompletedRequest)
	t.NoError(err)
	t.NotNil(response)
}

func (t *TaskHandlersTestSuite) TestWorkflowTask_DuplicateMessagesPanic() {
	//taskQueue := "taskQueue"
	testEvents := []*historypb.HistoryEvent{
		createTestEventWorkflowExecutionStarted(1, &historypb.WorkflowExecutionStartedEventAttributes{TaskQueue: &taskqueuepb.TaskQueue{Name: testWorkflowTaskTaskqueue}}),
		createTestEventWorkflowTaskScheduled(2, &historypb.WorkflowTaskScheduledEventAttributes{}),
		createTestEventWorkflowTaskStarted(3),
		createTestEventWorkflowTaskCompleted(4, &historypb.WorkflowTaskCompletedEventAttributes{
			ScheduledEventId: 2,
			StartedEventId:   3,
			SdkMetadata: &sdk.WorkflowTaskCompletedMetadata{
				LangUsedFlags: []uint32{
					3,
				},
			},
		}),
		createTestEventWorkflowExecutionUpdateAccepted(5, &historypb.WorkflowExecutionUpdateAcceptedEventAttributes{
			AcceptedRequestSequencingEventId: 2,
			ProtocolInstanceId:               "test",
			AcceptedRequest: &updatepb.Request{
				Meta: &updatepb.Meta{
					UpdateId: "test",
				},
				Input: &updatepb.Input{
					Name: updateType,
				},
			},
		}),
		createTestEventWorkflowExecutionUpdateAccepted(6, &historypb.WorkflowExecutionUpdateAcceptedEventAttributes{
			AcceptedRequestSequencingEventId: 2,
			ProtocolInstanceId:               "test",
			AcceptedRequest: &updatepb.Request{
				Meta: &updatepb.Meta{
					UpdateId: "test",
				},
				Input: &updatepb.Input{
					Name: updateType,
				},
			},
		}),
	}
	// createWorkflowTask add a schedule and start event
	task := createWorkflowTask(testEvents, 0, "HelloUpdate_Workflow")
	task.NextPageToken = []byte("token")
	task.PreviousStartedEventId = 14

	params := t.getTestWorkerExecutionParams()

	historyIterator := &historyIteratorImpl{
		nextPageToken: []byte("token"),
		iteratorFunc: func(nextToken []byte) (*historypb.History, []byte, error) {
			return &historypb.History{Events: nil}, nil, nil
		},
	}
	taskHandler := newWorkflowTaskHandler(params, nil, t.registry)
	wftask := workflowTask{task: task, historyIterator: historyIterator}
	wfctx := t.mustWorkflowContextImpl(&wftask, taskHandler)
	request, err := taskHandler.ProcessWorkflowTask(&wftask, wfctx, nil)
	wfctx.Unlock(err)
	t.Error(err)
	t.Nil(request)
	_, ok := err.(*workflowPanicError)
	t.True(ok)
}

func (t *TaskHandlersTestSuite) TestWorkflowTask_Messages() {
	taskQueue := "taskQueue"
	testEvents := []*historypb.HistoryEvent{
		createTestEventWorkflowExecutionStarted(1, &historypb.WorkflowExecutionStartedEventAttributes{TaskQueue: &taskqueuepb.TaskQueue{Name: testWorkflowTaskTaskqueue}}),
		createTestEventWorkflowTaskScheduled(2, &historypb.WorkflowTaskScheduledEventAttributes{}),
		createTestEventWorkflowTaskStarted(3),
		createTestEventWorkflowTaskCompleted(4, &historypb.WorkflowTaskCompletedEventAttributes{
			ScheduledEventId: 2,
			StartedEventId:   3,
			SdkMetadata: &sdk.WorkflowTaskCompletedMetadata{
				LangUsedFlags: []uint32{
					3,
				},
			},
		}),
		createTestEventWorkflowExecutionUpdateAccepted(5, &historypb.WorkflowExecutionUpdateAcceptedEventAttributes{
			AcceptedRequestSequencingEventId: 2,
			ProtocolInstanceId:               "test",
			AcceptedRequest: &updatepb.Request{
				Meta: &updatepb.Meta{
					UpdateId: "test",
				},
				Input: &updatepb.Input{
					Name: updateType,
				},
			},
		}),
		createTestEventActivityTaskScheduled(6, &historypb.ActivityTaskScheduledEventAttributes{
			ActivityId:   "6",
			ActivityType: &commonpb.ActivityType{Name: "Greeter_Activity"},
			TaskQueue:    &taskqueuepb.TaskQueue{Name: taskQueue},
		}),
	}
	// createWorkflowTask add a schedule and start event
	task := createWorkflowTask(testEvents, 0, "HelloUpdate_Workflow")
	task.NextPageToken = []byte("token")
	task.PreviousStartedEventId = 15

	params := t.getTestWorkerExecutionParams()

	nextEvents := []*historypb.HistoryEvent{
		createTestEventWorkflowTaskCompleted(9, &historypb.WorkflowTaskCompletedEventAttributes{
			ScheduledEventId: 7,
			StartedEventId:   8,
		}),
		createTestEventWorkflowExecutionUpdateAccepted(10, &historypb.WorkflowExecutionUpdateAcceptedEventAttributes{
			AcceptedRequestSequencingEventId: 5,
			ProtocolInstanceId:               "test_2",
			AcceptedRequest: &updatepb.Request{
				Meta: &updatepb.Meta{
					UpdateId: "test_2",
				},
				Input: &updatepb.Input{
					Name: updateType,
				},
			},
		}),
		createTestEventActivityTaskScheduled(11, &historypb.ActivityTaskScheduledEventAttributes{
			ActivityId:   "11",
			ActivityType: &commonpb.ActivityType{Name: "Greeter_Activity"},
			TaskQueue:    &taskqueuepb.TaskQueue{Name: taskQueue},
		}),
		createTestEventWorkflowExecutionUpdateAccepted(12, &historypb.WorkflowExecutionUpdateAcceptedEventAttributes{
			AcceptedRequestSequencingEventId: 5,
			ProtocolInstanceId:               "test_3",
			AcceptedRequest: &updatepb.Request{
				Meta: &updatepb.Meta{
					UpdateId: "test_3",
				},
				Input: &updatepb.Input{
					Name: updateType,
				},
			},
		}),
		createTestEventActivityTaskScheduled(13, &historypb.ActivityTaskScheduledEventAttributes{
			ActivityId:   "13",
			ActivityType: &commonpb.ActivityType{Name: "Greeter_Activity"},
			TaskQueue:    &taskqueuepb.TaskQueue{Name: taskQueue},
		}),
		createTestEventWorkflowTaskScheduled(14, &historypb.WorkflowTaskScheduledEventAttributes{}),
		createTestEventWorkflowTaskStarted(15),
	}

	historyIterator := &historyIteratorImpl{
		nextPageToken: []byte("token"),
		iteratorFunc: func(nextToken []byte) (*historypb.History, []byte, error) {
			return &historypb.History{Events: nextEvents}, nil, nil
		},
	}
	taskHandler := newWorkflowTaskHandler(params, nil, t.registry)
	wftask := workflowTask{task: task, historyIterator: historyIterator}
	wfctx := t.mustWorkflowContextImpl(&wftask, taskHandler)
	request, err := taskHandler.ProcessWorkflowTask(&wftask, wfctx, nil)
	wfctx.Unlock(err)
	response := request.rawRequest.(*workflowservice.RespondWorkflowTaskCompletedRequest)
	t.NoError(err)
	t.NotNil(response)
}

func (t *TaskHandlersTestSuite) TestWorkflowTask_Message_Mixed_Types() {
	// Test a workflow history with a mix of different sources of updates messages.
	taskQueue := "taskQueue"
	testEvents := []*historypb.HistoryEvent{
		createTestEventWorkflowExecutionStarted(1, &historypb.WorkflowExecutionStartedEventAttributes{TaskQueue: &taskqueuepb.TaskQueue{Name: testWorkflowTaskTaskqueue}}),
		createTestEventWorkflowExecutionUpdateAdmitted(2, &historypb.WorkflowExecutionUpdateAdmittedEventAttributes{
			Request: &updatepb.Request{
				Meta: &updatepb.Meta{
					UpdateId: "admittedUpdate1",
				},
				Input: &updatepb.Input{
					Name: updateType,
				},
			},
		}),
		createTestEventWorkflowExecutionUpdateAdmitted(3, &historypb.WorkflowExecutionUpdateAdmittedEventAttributes{
			Request: &updatepb.Request{
				Meta: &updatepb.Meta{
					UpdateId: "admittedUpdate2",
				},
				Input: &updatepb.Input{
					Name: updateType,
				},
			},
		}),
		createTestEventWorkflowTaskScheduled(4, &historypb.WorkflowTaskScheduledEventAttributes{}),
		createTestEventWorkflowTaskStarted(5),
		createTestEventWorkflowTaskCompleted(6, &historypb.WorkflowTaskCompletedEventAttributes{
			ScheduledEventId: 4,
			StartedEventId:   5,
			SdkMetadata: &sdk.WorkflowTaskCompletedMetadata{
				LangUsedFlags: []uint32{
					3,
				},
			},
		}),
		createTestEventWorkflowExecutionUpdateAccepted(7, &historypb.WorkflowExecutionUpdateAcceptedEventAttributes{
			AcceptedRequestSequencingEventId: 2,
			AcceptedRequestMessageId:         "admittedUpdate1/request",
			ProtocolInstanceId:               "admittedUpdate1",
		}),
		createTestEventActivityTaskScheduled(8, &historypb.ActivityTaskScheduledEventAttributes{
			ActivityId:   "8",
			ActivityType: &commonpb.ActivityType{Name: "Greeter_Activity"},
			TaskQueue:    &taskqueuepb.TaskQueue{Name: taskQueue},
		}),
		createTestEventWorkflowExecutionUpdateAccepted(9, &historypb.WorkflowExecutionUpdateAcceptedEventAttributes{
			AcceptedRequestSequencingEventId: 4,
			ProtocolInstanceId:               "protocolUpdate1",
			AcceptedRequestMessageId:         "protocolUpdate1/request",
			AcceptedRequest: &updatepb.Request{
				Meta: &updatepb.Meta{
					UpdateId: "protocolUpdate1",
				},
				Input: &updatepb.Input{
					Name: updateType,
				},
			},
		}),
		createTestEventActivityTaskScheduled(10, &historypb.ActivityTaskScheduledEventAttributes{
			ActivityId:   "10",
			ActivityType: &commonpb.ActivityType{Name: "Greeter_Activity"},
			TaskQueue:    &taskqueuepb.TaskQueue{Name: taskQueue},
		}),
		createTestEventActivityTaskStarted(11, &historypb.ActivityTaskStartedEventAttributes{}),
		createTestEventActivityTaskCompleted(12, &historypb.ActivityTaskCompletedEventAttributes{ScheduledEventId: 8}),
		createTestEventActivityTaskStarted(13, &historypb.ActivityTaskStartedEventAttributes{}),
		createTestEventActivityTaskCompleted(14, &historypb.ActivityTaskCompletedEventAttributes{ScheduledEventId: 10}),
		createTestEventWorkflowExecutionUpdateAdmitted(15, &historypb.WorkflowExecutionUpdateAdmittedEventAttributes{
			Request: &updatepb.Request{
				Meta: &updatepb.Meta{
					UpdateId: "admittedUpdate3",
				},
				Input: &updatepb.Input{
					Name: updateType,
				},
			},
		}),
	}

	task := createWorkflowTask(testEvents, 5, "HelloUpdate_Workflow")
	task.Messages = []*protocolpb.Message{
		{
			Id:                 "protocolUpdate2/request",
			ProtocolInstanceId: "protocolUpdate2",
			SequencingId: &protocolpb.Message_EventId{
				EventId: 16,
			},
			Body: protocol.MustMarshalAny(&updatepb.Request{
				Meta: &updatepb.Meta{
					UpdateId: "protocolUpdate2",
				},
				Input: &updatepb.Input{
					Name: updateType,
				},
			}),
		},
	}

	params := t.getTestWorkerExecutionParams()
	taskHandler := newWorkflowTaskHandler(params, nil, t.registry)
	wftask := workflowTask{task: task}
	wfctx := t.mustWorkflowContextImpl(&wftask, taskHandler)
	request, err := taskHandler.ProcessWorkflowTask(&wftask, wfctx, nil)
	wfctx.Unlock(err)
	response := request.rawRequest.(*workflowservice.RespondWorkflowTaskCompletedRequest)
	t.NoError(err)
	t.NotNil(response)
	t.Len(response.Commands, 6)
	t.Equal("admittedUpdate3/accept", response.Commands[0].GetProtocolMessageCommandAttributes().GetMessageId())
	t.NotNil(response.Commands[1].GetScheduleActivityTaskCommandAttributes())
	t.Equal("protocolUpdate2/accept", response.Commands[2].GetProtocolMessageCommandAttributes().GetMessageId())
	t.NotNil(response.Commands[3].GetScheduleActivityTaskCommandAttributes())
	t.Equal("admittedUpdate1/complete", response.Commands[4].GetProtocolMessageCommandAttributes().GetMessageId())
	t.Equal("protocolUpdate1/complete", response.Commands[5].GetProtocolMessageCommandAttributes().GetMessageId())

	t.Len(response.Messages, 4)
	t.Equal("admittedUpdate3", response.Messages[0].ProtocolInstanceId)
	t.Equal("protocolUpdate2", response.Messages[1].ProtocolInstanceId)
	t.Equal("admittedUpdate1", response.Messages[2].ProtocolInstanceId)
	t.Equal("protocolUpdate1", response.Messages[3].ProtocolInstanceId)
}

func (t *TaskHandlersTestSuite) TestWorkflowTask_Message_Admitted_Paged() {
	taskQueue := "taskQueue"
	testEvents := []*historypb.HistoryEvent{
		createTestEventWorkflowExecutionStarted(1, &historypb.WorkflowExecutionStartedEventAttributes{TaskQueue: &taskqueuepb.TaskQueue{Name: testWorkflowTaskTaskqueue}}),
		createTestEventWorkflowExecutionUpdateAdmitted(2, &historypb.WorkflowExecutionUpdateAdmittedEventAttributes{
			Request: &updatepb.Request{
				Meta: &updatepb.Meta{
					UpdateId: "test",
				},
				Input: &updatepb.Input{
					Name: updateType,
				},
			},
		}),
		createTestEventWorkflowTaskScheduled(3, &historypb.WorkflowTaskScheduledEventAttributes{}),
		createTestEventWorkflowTaskStarted(4),
		createTestEventWorkflowTaskCompleted(5, &historypb.WorkflowTaskCompletedEventAttributes{
			ScheduledEventId: 3,
			StartedEventId:   4,
			SdkMetadata: &sdk.WorkflowTaskCompletedMetadata{
				LangUsedFlags: []uint32{
					3,
				},
			},
		}),
		createTestEventWorkflowExecutionUpdateAccepted(6, &historypb.WorkflowExecutionUpdateAcceptedEventAttributes{
			AcceptedRequestSequencingEventId: 2,
			ProtocolInstanceId:               "test",
			AcceptedRequestMessageId:         "test/request",
		}),
		createTestEventActivityTaskScheduled(7, &historypb.ActivityTaskScheduledEventAttributes{
			ActivityId:   "7",
			ActivityType: &commonpb.ActivityType{Name: "Greeter_Activity"},
			TaskQueue:    &taskqueuepb.TaskQueue{Name: taskQueue},
		}),
	}
	// createWorkflowTask add a schedule and start event
	task := createWorkflowTask(testEvents, 0, "HelloUpdate_Workflow")
	task.NextPageToken = []byte("token")
	task.PreviousStartedEventId = 15

	params := t.getTestWorkerExecutionParams()

	nextEvents := []*historypb.HistoryEvent{
		createTestEventWorkflowTaskCompleted(10, &historypb.WorkflowTaskCompletedEventAttributes{
			ScheduledEventId: 8,
			StartedEventId:   9,
		}),
		createTestEventWorkflowExecutionUpdateAccepted(11, &historypb.WorkflowExecutionUpdateAcceptedEventAttributes{
			AcceptedRequestSequencingEventId: 8,
			ProtocolInstanceId:               "test_2",
			AcceptedRequest: &updatepb.Request{
				Meta: &updatepb.Meta{
					UpdateId: "test_2",
				},
				Input: &updatepb.Input{
					Name: updateType,
				},
			},
		}),
		createTestEventActivityTaskScheduled(12, &historypb.ActivityTaskScheduledEventAttributes{
			ActivityId:   "12",
			ActivityType: &commonpb.ActivityType{Name: "Greeter_Activity"},
			TaskQueue:    &taskqueuepb.TaskQueue{Name: taskQueue},
		}),
		createTestEventWorkflowExecutionUpdateAccepted(13, &historypb.WorkflowExecutionUpdateAcceptedEventAttributes{
			AcceptedRequestSequencingEventId: 8,
			ProtocolInstanceId:               "test_3",
			AcceptedRequest: &updatepb.Request{
				Meta: &updatepb.Meta{
					UpdateId: "test_3",
				},
				Input: &updatepb.Input{
					Name: updateType,
				},
			},
		}),
		createTestEventActivityTaskScheduled(14, &historypb.ActivityTaskScheduledEventAttributes{
			ActivityId:   "14",
			ActivityType: &commonpb.ActivityType{Name: "Greeter_Activity"},
			TaskQueue:    &taskqueuepb.TaskQueue{Name: taskQueue},
		}),
		createTestEventWorkflowTaskScheduled(15, &historypb.WorkflowTaskScheduledEventAttributes{}),
		createTestEventWorkflowTaskStarted(16),
	}

	historyIterator := &historyIteratorImpl{
		nextPageToken: []byte("token"),
		iteratorFunc: func(nextToken []byte) (*historypb.History, []byte, error) {
			return &historypb.History{Events: nextEvents}, nil, nil
		},
	}
	taskHandler := newWorkflowTaskHandler(params, nil, t.registry)
	wftask := workflowTask{task: task, historyIterator: historyIterator}
	wfctx := t.mustWorkflowContextImpl(&wftask, taskHandler)
	request, err := taskHandler.ProcessWorkflowTask(&wftask, wfctx, nil)
	wfctx.Unlock(err)
	response := request.rawRequest.(*workflowservice.RespondWorkflowTaskCompletedRequest)
	t.NoError(err)
	t.NotNil(response)
}

func (t *TaskHandlersTestSuite) TestLocalActivityRetry_Workflow() {
	synctest.Test(t.T(), func(_ *testing.T) {
		backoffInterval := 10 * time.Millisecond
		workflowComplete := false
		var laFailures atomic.Uint64

		retryLocalActivityWorkflowFunc := func(ctx Context, input []byte) error {
			ao := LocalActivityOptions{
				ScheduleToCloseTimeout: time.Minute,
				RetryPolicy: &RetryPolicy{
					InitialInterval:    backoffInterval,
					BackoffCoefficient: 1.1,
					MaximumInterval:    time.Minute,
					MaximumAttempts:    5,
				},
			}
			ctx = WithLocalActivityOptions(ctx, ao)

			err := ExecuteLocalActivity(ctx, func() error {
				if laFailures.Load() > 2 {
					return nil
				}
				laFailures.Add(1)
				return errors.New("fail number " + strconv.Itoa(int(laFailures.Load())))
			}).Get(ctx, nil)
			workflowComplete = true
			return err
		}
		t.registry.RegisterWorkflowWithOptions(
			retryLocalActivityWorkflowFunc,
			RegisterWorkflowOptions{Name: "RetryLocalActivityWorkflow"},
		)

		workflowTaskStartedEvent := createTestEventWorkflowTaskStarted(3)
		now := time.Now()
		onesec := 5 * time.Second
		workflowTaskStartedEvent.EventTime = timestamppb.New(now)
		testEvents := []*historypb.HistoryEvent{
			createTestEventWorkflowExecutionStarted(1, &historypb.WorkflowExecutionStartedEventAttributes{
				WorkflowTaskTimeout: durationpb.New(onesec),
				TaskQueue:           &taskqueuepb.TaskQueue{Name: testWorkflowTaskTaskqueue},
			},
			),
			createTestEventWorkflowTaskScheduled(2, &historypb.WorkflowTaskScheduledEventAttributes{}),
			workflowTaskStartedEvent,
		}

		task := createWorkflowTask(testEvents, 0, "RetryLocalActivityWorkflow")
		stopCh := make(chan struct{})
		params := t.getTestWorkerExecutionParams()
		params.WorkerStopChannel = stopCh
		defer close(stopCh)

		taskHandler := newWorkflowTaskHandler(params, nil, t.registry)
		laStopCh := make(chan struct{})
		defer close(laStopCh)
		laTunnel := newLocalActivityTunnel(laStopCh)
		taskHandlerImpl, ok := taskHandler.(*workflowTaskHandlerImpl)
		t.True(ok)
		taskHandlerImpl.laTunnel = laTunnel

		laTaskPoller := newLocalActivityPoller(params, laTunnel, nil, nil, stopCh)
		go func() {
			for {
				task, _ := laTaskPoller.PollTask(pollerGroupLease{})
				if task == nil {
					return
				}
				_ = laTaskPoller.ProcessTask(task)
			}
		}()

		laResultCh := make(chan *localActivityResult)
		laRetryCh := make(chan *localActivityTask)
		wftask := workflowTask{task: task, laResultCh: laResultCh, laRetryCh: laRetryCh}
		wfctx := t.mustWorkflowContextImpl(&wftask, taskHandler)
		response, err := taskHandler.ProcessWorkflowTask(&wftask, wfctx, nil)
		t.NotNil(response)
		t.NoError(err)
		asWFTComplete := response.rawRequest.(*workflowservice.RespondWorkflowTaskCompletedRequest)
		// There should be no non-first LA attempts since all the retries happen in one WFT
		t.Equal(uint32(0), asWFTComplete.MeteringMetadata.NonfirstLocalActivityExecutionAttempts)
		synctest.Wait()
		t.True(workflowComplete)
	})
}

func (t *TaskHandlersTestSuite) TestLocalActivityRetry_WorkflowTaskHeartbeatFail() {
	backoffInterval := 50 * time.Millisecond
	workflowComplete := false

	retryLocalActivityWorkflowFunc := func(ctx Context, input []byte) error {
		ao := LocalActivityOptions{
			ScheduleToCloseTimeout: time.Minute,
			RetryPolicy: &RetryPolicy{
				InitialInterval:    backoffInterval,
				BackoffCoefficient: 1.1,
				MaximumInterval:    time.Minute,
				MaximumAttempts:    0,
			},
		}
		ctx = WithLocalActivityOptions(ctx, ao)

		err := ExecuteLocalActivity(ctx, func() error {
			return errors.New("some random error")
		}).Get(ctx, nil)
		workflowComplete = true
		return err
	}
	t.registry.RegisterWorkflowWithOptions(
		retryLocalActivityWorkflowFunc,
		RegisterWorkflowOptions{Name: "RetryLocalActivityWorkflowHBFail"},
	)

	workflowTaskStartedEvent := createTestEventWorkflowTaskStarted(3)
	now := time.Now()
	workflowTaskStartedEvent.EventTime = timestamppb.New(now)
	// WFT timeout must be larger than the local activity backoff or the local activity is not retried
	wftTimeout := 500 * time.Millisecond
	testEvents := []*historypb.HistoryEvent{
		createTestEventWorkflowExecutionStarted(1, &historypb.WorkflowExecutionStartedEventAttributes{
			// make sure the timeout is same as the backoff interval
			WorkflowTaskTimeout: durationpb.New(wftTimeout),
			TaskQueue:           &taskqueuepb.TaskQueue{Name: testWorkflowTaskTaskqueue},
		},
		),
		createTestEventWorkflowTaskScheduled(2, &historypb.WorkflowTaskScheduledEventAttributes{}),
		workflowTaskStartedEvent,
	}

	task := createWorkflowTask(testEvents, 0, "RetryLocalActivityWorkflowHBFail")
	stopCh := make(chan struct{})
	params := t.getTestWorkerExecutionParams()
	params.WorkerStopChannel = stopCh
	defer close(stopCh)

	taskHandler := newWorkflowTaskHandler(params, nil, t.registry)
	laTunnel := newLocalActivityTunnel(params.WorkerStopChannel)
	taskHandlerImpl, ok := taskHandler.(*workflowTaskHandlerImpl)
	t.True(ok)
	taskHandlerImpl.laTunnel = laTunnel

	laTaskPoller := newLocalActivityPoller(params, laTunnel, nil, nil, stopCh)
	doneCh := make(chan struct{})
	go func() {
		// laTaskPoller needs to poll the local activity and process it
		task, err := laTaskPoller.PollTask(pollerGroupLease{})
		t.NoError(err)
		err = laTaskPoller.ProcessTask(task)
		t.NoError(err)

		close(doneCh)
	}()

	laResultCh := make(chan *localActivityResult)
	wftask := workflowTask{task: task, laResultCh: laResultCh}
	wfctx := t.mustWorkflowContextImpl(&wftask, taskHandler)
	response, err := taskHandler.ProcessWorkflowTask(
		&wftask,
		wfctx,
		func(response *workflowTaskCompletion, startTime time.Time) (*workflowTask, error) {
			return nil, serviceerror.NewNotFound("Intentional wft heartbeat error")
		})
	wfctx.Unlock(err)
	t.Nil(response)
	t.Error(err)

	// wait for the retry timer to fire
	time.Sleep(backoffInterval)
	t.False(workflowComplete)
	<-doneCh
}

func TestHeartBeat_NoError(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		const heartbeatThrottleInterval = time.Second

		mockCtrl := gomock.NewController(t)
		mockService := workflowservicemock.NewMockWorkflowServiceClient(mockCtrl)
		invocationChannel := make(chan int, 2)
		heartbeatResponse := workflowservice.RecordActivityTaskHeartbeatResponse{CancelRequested: false}
		mockService.EXPECT().
			RecordActivityTaskHeartbeat(gomock.Any(), gomock.Any(), gomock.Any()).
			Do(func(_ any, _ any, _ ...any) { invocationChannel <- 1 }).
			Return(&heartbeatResponse, nil).
			Times(2)

		temporalInvoker := newServiceInvoker(
			nil, "Test_Temporal_Invoker", mockService, mockService, metrics.NopHandler, metrics.NopHandler, func(error) {}, heartbeatThrottleInterval,
			make(chan struct{}), testNamespace, &atomic.Bool{}, nil, nil, nil, 0,
		)
		defer temporalInvoker.Close(t.Context(), false)

		firstHeartbeatTime := time.Now()
		heartbeatErr := temporalInvoker.Heartbeat(t.Context(), nil, false)
		require.NoError(t, heartbeatErr)
		<-invocationChannel
		require.Zero(t, time.Since(firstHeartbeatTime))

		secondHeartbeatTime := time.Now()
		heartbeatErr = temporalInvoker.Heartbeat(t.Context(), nil, false)
		require.NoError(t, heartbeatErr)
		synctest.Wait()

		select {
		case <-invocationChannel:
			t.Fatal("second heartbeat was not batched")
		default:
		}

		<-invocationChannel
		require.Equal(t, heartbeatThrottleInterval, time.Since(secondHeartbeatTime))
		synctest.Wait()
	})
}

func (t *TaskHandlersTestSuite) TestHeartBeat_NilResponseWithError() {
	mockCtrl := gomock.NewController(t.T())
	mockService := workflowservicemock.NewMockWorkflowServiceClient(mockCtrl)

	mockService.EXPECT().RecordActivityTaskHeartbeat(gomock.Any(), gomock.Any(), gomock.Any()).Return(nil, serviceerror.NewNotFound(""))

	temporalInvoker := newServiceInvoker(
		nil, "Test_Temporal_Invoker", mockService, mockService, metrics.NopHandler, metrics.NopHandler, func(err error) {}, 0,
		make(chan struct{}), t.namespace, &atomic.Bool{}, nil, nil, nil, 0)

	ctx, err := newActivityContext(context.Background(), nil, &activityEnvironment{serviceInvoker: temporalInvoker, logger: t.logger})
	t.NoError(err)

	heartbeatErr := temporalInvoker.Heartbeat(ctx, nil, false)
	t.NotNil(heartbeatErr)
	t.IsType(&serviceerror.NotFound{}, heartbeatErr, "heartbeatErr must be of type NotFound.")
}

func (t *TaskHandlersTestSuite) TestHeartBeat_DeadlineDoesNotCancelActivity() {
	mockCtrl := gomock.NewController(t.T())
	mockService := workflowservicemock.NewMockWorkflowServiceClient(mockCtrl)
	deadline := serviceerror.NewDeadlineExceeded("persistence timeout")
	gomock.InOrder(
		mockService.EXPECT().RecordActivityTaskHeartbeat(gomock.Any(), gomock.Any(), gomock.Any()).Return(nil, deadline),
		mockService.EXPECT().RecordActivityTaskHeartbeat(gomock.Any(), gomock.Any(), gomock.Any()).Return(&workflowservice.RecordActivityTaskHeartbeatResponse{}, nil),
	)

	ctx, cancel := context.WithCancelCause(t.T().Context())
	defer cancel(nil)
	invoker := newServiceInvoker(
		nil, "Test_Temporal_Invoker", mockService, mockService, metrics.NopHandler, metrics.NopHandler, cancel,
		8*time.Second, make(chan struct{}), t.namespace, &atomic.Bool{}, nil, nil, nil, 0)
	defer invoker.Close(t.T().Context(), false)
	ctx, err := newActivityContext(ctx, nil, &activityEnvironment{serviceInvoker: invoker, logger: t.logger})
	t.Require().NoError(err)

	t.ErrorIs(invoker.Heartbeat(ctx, nil, false), deadline)
	t.Require().NoError(ctx.Err())
	t.NoError(invoker.Heartbeat(ctx, nil, false))
	t.NoError(ctx.Err())
}

func (t *TaskHandlersTestSuite) TestHeartBeat_NilResponseWithNamespaceNotActiveError() {
	mockCtrl := gomock.NewController(t.T())
	mockService := workflowservicemock.NewMockWorkflowServiceClient(mockCtrl)

	mockService.EXPECT().RecordActivityTaskHeartbeat(gomock.Any(), gomock.Any(), gomock.Any()).Return(nil, serviceerror.NewNamespaceNotActive("fake_namespace", "current_cluster", "active_cluster"))

	called := false
	cancelHandler := func(err error) { called = true }

	temporalInvoker := newServiceInvoker(
		nil, "Test_Temporal_Invoker", mockService, mockService, metrics.NopHandler, metrics.NopHandler, cancelHandler,
		0, make(chan struct{}), t.namespace, &atomic.Bool{}, nil, nil, nil, 0)

	ctx, err := newActivityContext(context.Background(), nil, &activityEnvironment{serviceInvoker: temporalInvoker, logger: t.logger})
	t.NoError(err)

	heartbeatErr := temporalInvoker.Heartbeat(ctx, nil, false)
	t.NotNil(heartbeatErr)
	t.IsType(&serviceerror.NamespaceNotActive{}, heartbeatErr, "heartbeatErr must be of type NamespaceNotActive.")
	t.True(called)
}

type testActivityDeadline struct {
	logger log.Logger
	d      time.Duration
}

func (t *testActivityDeadline) Execute(ctx context.Context, _ *commonpb.Payloads) (*commonpb.Payloads, error) {
	if d, _ := ctx.Deadline(); d.IsZero() {
		panic("invalid deadline provided")
	}
	if t.d != 0 {
		// Wait till deadline expires.
		<-ctx.Done()
		return nil, ctx.Err()
	}
	return nil, nil
}

func (t *testActivityDeadline) ActivityType() ActivityType {
	return ActivityType{Name: "test"}
}

func (t *testActivityDeadline) GetFunction() any {
	return t.Execute
}

type deadlineTest struct {
	actWaitDuration  time.Duration
	ScheduleTS       time.Time
	ScheduleDuration time.Duration
	StartTS          time.Time
	StartDuration    time.Duration
	ActivityType     string
	err              error
}

func (t *TaskHandlersTestSuite) TestActivityExecutionDeadline() {
	deadlineTests := []deadlineTest{
		{0, time.Now(), 3 * time.Second, time.Now(), 3 * time.Second, "test", nil},
		{0, time.Now(), 4 * time.Second, time.Now(), 3 * time.Second, "test", nil},
		{0, time.Now(), 3 * time.Second, time.Now(), 4 * time.Second, "test", nil},
		{0, time.Now(), 3 * time.Second, time.Now(), 4 * time.Second, "unknown", nil},
		{0, time.Now().Add(-1 * time.Second), 1 * time.Second, time.Now(), 1 * time.Second, "test", context.DeadlineExceeded},
		{1 * time.Second, time.Now(), 1 * time.Second, time.Now(), 1 * time.Second, "test", context.DeadlineExceeded},
		{1 * time.Second, time.Now(), 2 * time.Second, time.Now(), 1 * time.Second, "test", context.DeadlineExceeded},
		{1 * time.Second, time.Now(), 1 * time.Second, time.Now(), 2 * time.Second, "test", context.DeadlineExceeded},
	}
	a := &testActivityDeadline{logger: t.logger}
	registry := t.registry
	registry.addActivityWithLock(a.ActivityType().Name, a)

	mockCtrl := gomock.NewController(t.T())
	mockService := workflowservicemock.NewMockWorkflowServiceClient(mockCtrl)
	client := WorkflowClient{workflowService: mockService}

	for i, d := range deadlineTests {
		a.d = d.actWaitDuration
		wep := t.getTestWorkerExecutionParams()
		activityHandler := newActivityTaskHandler(&client, wep, registry)
		pats := &workflowservice.PollActivityTaskQueueResponse{
			Attempt:   1,
			TaskToken: []byte("token"),
			WorkflowExecution: &commonpb.WorkflowExecution{
				WorkflowId: "wID",
				RunId:      "rID",
			},
			ActivityType:           &commonpb.ActivityType{Name: d.ActivityType},
			ActivityId:             uuid.NewString(),
			ScheduledTime:          timestamppb.New(d.ScheduleTS),
			ScheduleToCloseTimeout: durationpb.New(d.ScheduleDuration),
			StartedTime:            timestamppb.New(d.StartTS),
			StartToCloseTimeout:    durationpb.New(d.StartDuration),
			WorkflowType: &commonpb.WorkflowType{
				Name: "wType",
			},
			WorkflowNamespace: "namespace",
		}
		td := fmt.Sprintf("testIndex: %v, testDetails: %v", i, d)
		res, err := activityHandler.Execute(taskqueue, pats)
		r := res.response
		t.logger.Info(fmt.Sprintf("test: %v, result: %v err: %v", td, r, err))
		t.Equal(d.err, err, td)
		if err != nil {
			t.Nil(r, td)
		}
	}
}

func activityWithWorkerStop(ctx context.Context) error {
	fmt.Println("Executing Activity with worker stop")
	workerStopCh := GetWorkerStopChannel(ctx)

	select {
	case <-workerStopCh:
		return nil
	case <-time.NewTimer(time.Second * 5).C:
		return fmt.Errorf("activity failed to handle worker stop event")
	}
}

func (t *TaskHandlersTestSuite) TestActivityExecutionWorkerStop() {
	a := &testActivityDeadline{logger: t.logger}
	registry := t.registry
	registry.RegisterActivityWithOptions(
		activityWithWorkerStop,
		RegisterActivityOptions{Name: a.ActivityType().Name, DisableAlreadyRegisteredCheck: true},
	)

	mockCtrl := gomock.NewController(t.T())
	mockService := workflowservicemock.NewMockWorkflowServiceClient(mockCtrl)
	workerStopCh := make(chan struct{}, 1)
	ctx, cancel := context.WithCancelCause(context.Background())
	wep := t.getTestWorkerExecutionParams()
	wep.BackgroundContext = ctx
	wep.BackgroundContextCancel = cancel
	wep.WorkerStopChannel = workerStopCh
	client := WorkflowClient{workflowService: mockService}
	activityHandler := newActivityTaskHandler(&client, wep, registry)
	now := time.Now()
	pats := &workflowservice.PollActivityTaskQueueResponse{
		Attempt:   1,
		TaskToken: []byte("token"),
		WorkflowExecution: &commonpb.WorkflowExecution{
			WorkflowId: "wID",
			RunId:      "rID",
		},
		ActivityType:           &commonpb.ActivityType{Name: "test"},
		ActivityId:             uuid.NewString(),
		ScheduledTime:          timestamppb.New(now),
		ScheduleToCloseTimeout: durationpb.New(1 * time.Second),
		StartedTime:            timestamppb.New(now),
		StartToCloseTimeout:    durationpb.New(1 * time.Second),
		WorkflowType: &commonpb.WorkflowType{
			Name: "wType",
		},
		WorkflowNamespace: "namespace",
	}
	close(workerStopCh)
	res, err := activityHandler.Execute(taskqueue, pats)
	r := res.response
	t.NoError(err)
	t.NotNil(r)
}

// The worker's own service enforces the namespace's payload error limits; a client the activity gets
// from its invoker must send through the client's service instead, which only warns.
func (t *TaskHandlersTestSuite) TestActivityInvokerClientUsesClientService() {
	activityName := "activityInvokerClientUsesClientService"
	t.registry.RegisterActivityWithOptions(
		func(ctx context.Context) error {
			env := getActivityEnv(ctx)
			return env.serviceInvoker.GetClient(ClientOptions{Namespace: env.namespace}).
				SignalWorkflow(ctx, "wID", "rID", "signal", nil)
		},
		RegisterActivityOptions{Name: activityName, DisableAlreadyRegisteredCheck: true},
	)

	mockCtrl := gomock.NewController(t.T())
	clientService := workflowservicemock.NewMockWorkflowServiceClient(mockCtrl)
	clientService.EXPECT().GetSystemInfo(gomock.Any(), gomock.Any(), gomock.Any()).
		Return(&workflowservice.GetSystemInfoResponse{}, nil).AnyTimes()
	clientService.EXPECT().SignalWorkflowExecution(gomock.Any(), gomock.Any(), gomock.Any()).
		Return(&workflowservice.SignalWorkflowExecutionResponse{}, nil)
	client := WorkflowClient{workflowService: clientService}
	wep := t.getTestWorkerExecutionParams()
	wep.workflowService = workflowservicemock.NewMockWorkflowServiceClient(mockCtrl)
	activityHandler := newActivityTaskHandler(&client, wep, t.registry)
	now := time.Now()
	pats := &workflowservice.PollActivityTaskQueueResponse{
		Attempt:                1,
		TaskToken:              []byte("token"),
		WorkflowExecution:      &commonpb.WorkflowExecution{WorkflowId: "wID", RunId: "rID"},
		ActivityType:           &commonpb.ActivityType{Name: activityName},
		ActivityId:             uuid.NewString(),
		ScheduledTime:          timestamppb.New(now),
		ScheduleToCloseTimeout: durationpb.New(time.Second),
		StartedTime:            timestamppb.New(now),
		StartToCloseTimeout:    durationpb.New(time.Second),
		WorkflowType:           &commonpb.WorkflowType{Name: "wType"},
		WorkflowNamespace:      wep.Namespace,
	}

	res, err := activityHandler.Execute(taskqueue, pats)

	t.NoError(err)
	t.IsType(&workflowservice.RespondActivityTaskCompletedRequest{}, res.response)
}

func (t *TaskHandlersTestSuite) TestActivityInputRetrievedAfterWorkerShutdown() {
	activityName := "activityInputRetrievedAfterWorkerShutdown"
	t.registry.RegisterActivityWithOptions(
		func(context.Context) (string, error) { return "done", nil },
		RegisterActivityOptions{Name: activityName, DisableAlreadyRegisteredCheck: true},
	)

	ctx, cancel := context.WithCancelCause(context.Background())
	cancel(ErrWorkerShutdown)
	wep := t.getTestWorkerExecutionParams()
	wep.BackgroundContext = ctx
	wep.BackgroundContextCancel = cancel
	driver := &contextCheckingRetrieveDriver{}
	storageParams, err := extstore.ExternalStorageToParams(converter.ExternalStorage{
		Drivers: []converter.StorageDriver{driver},
	})
	t.NoError(err)
	wep.storageParams = storageParams

	mockCtrl := gomock.NewController(t.T())
	client := WorkflowClient{workflowService: workflowservicemock.NewMockWorkflowServiceClient(mockCtrl)}
	activityHandler := newActivityTaskHandler(&client, wep, t.registry)
	now := time.Now()
	input := &commonpb.Payloads{Payloads: []*commonpb.Payload{encodedReference(t.T(), passThroughCodec{})}}
	res, err := activityHandler.Execute(taskqueue, &workflowservice.PollActivityTaskQueueResponse{
		Attempt:   1,
		TaskToken: []byte("token"),
		WorkflowExecution: &commonpb.WorkflowExecution{
			WorkflowId: "wID",
			RunId:      "rID",
		},
		ActivityType:           &commonpb.ActivityType{Name: activityName},
		ActivityId:             uuid.NewString(),
		Input:                  input,
		ScheduledTime:          timestamppb.New(now),
		ScheduleToCloseTimeout: durationpb.New(time.Minute),
		StartedTime:            timestamppb.New(now),
		StartToCloseTimeout:    durationpb.New(time.Minute),
		WorkflowType:           &commonpb.WorkflowType{Name: "wType"},
		WorkflowNamespace:      "namespace",
	})
	t.NoError(err)
	t.True(driver.retrieved)
	t.NoError(res.failureErr)
	t.IsType(&workflowservice.RespondActivityTaskCompletedRequest{}, res.response)
}

func (t *TaskHandlersTestSuite) TestActivityFailurePreservedWhenWorkerShutsDownBeforePostprocess() {
	t.Run("worker shutdown", func() { t.testActivityPostprocessContext(false) })
	t.Run("caller cancellation", func() { t.testActivityPostprocessContext(true) })
}

func (t *TaskHandlersTestSuite) testActivityPostprocessContext(cancelCallerDuringVisit bool) {
	activityName := "activityFailureDuringWorkerShutdown"
	tt := t.T()
	type contextKey struct{}
	deadline := time.Now().Add(time.Hour)
	deadlineCtx, stopDeadline := context.WithDeadline(context.WithValue(tt.Context(), contextKey{}, "caller"), deadline)
	defer stopDeadline()
	callerCtx, cancelCaller := context.WithCancelCause(deadlineCtx)
	defer cancelCaller(nil)
	callerCause := errors.New("caller canceled")
	ctx, cancelWorker := context.WithCancelCause(callerCtx)
	defer cancelWorker(nil)
	shutdownActivity := func(context.Context) error {
		cancelWorker(ErrWorkerShutdown)
		return NewApplicationErrorWithOptions(
			"session failed due to worker shutdown",
			"SessionWorkerShutdown",
			ApplicationErrorOptions{NonRetryable: true, Details: []any{"detail"}},
		)
	}
	t.registry.RegisterActivityWithOptions(
		shutdownActivity,
		RegisterActivityOptions{Name: activityName, DisableAlreadyRegisteredCheck: true},
	)

	wep := t.getTestWorkerExecutionParams()
	wep.BackgroundContext = ctx
	wep.BackgroundContextCancel = cancelWorker
	wep.activityResponseContext = callerCtx
	var visited atomic.Bool
	// Behaves like a visitor doing I/O: it fails if its context is already canceled.
	wep.outboundPayloadVisitor = visitorFunc(
		func(vpc *proxy.VisitPayloadsContext, payloads []*commonpb.Payload) ([]*commonpb.Payload, error) {
			visited.Store(true)
			if err := vpc.Context.Err(); err != nil {
				return nil, err
			}
			if got, ok := vpc.Context.Deadline(); !ok || !got.Equal(deadline) {
				tt.Errorf("outbound deadline = %v, %t, want %v, true", got, ok, deadline)
			}
			if got := vpc.Context.Value(contextKey{}); got != "caller" {
				tt.Errorf("outbound context value = %v, want caller", got)
			}
			target := converter.StorageDriverWorkflowInfo{
				Namespace: wep.Namespace, WorkflowID: "wID", RunID: "rID", WorkflowType: "wType",
			}
			if got := extstore.StorageTargetFromContext(vpc.Context); got != target {
				tt.Errorf("outbound storage target = %#v, want %#v", got, target)
			}
			if cancelCallerDuringVisit {
				cancelCaller(callerCause)
				if got := context.Cause(vpc.Context); got != callerCause {
					tt.Errorf("outbound context cause = %v, want %v", got, callerCause)
				}
				return nil, vpc.Context.Err()
			}
			return payloads, nil
		},
	)

	mockCtrl := gomock.NewController(t.T())
	client := WorkflowClient{workflowService: workflowservicemock.NewMockWorkflowServiceClient(mockCtrl)}
	activityHandler := newActivityTaskHandler(&client, wep, t.registry)
	now := time.Now()
	pats := &workflowservice.PollActivityTaskQueueResponse{
		Attempt:   1,
		TaskToken: []byte("token"),
		WorkflowExecution: &commonpb.WorkflowExecution{
			WorkflowId: "wID",
			RunId:      "rID",
		},
		ActivityType:           &commonpb.ActivityType{Name: activityName},
		ActivityId:             uuid.NewString(),
		ScheduledTime:          timestamppb.New(now),
		ScheduleToCloseTimeout: durationpb.New(time.Minute),
		StartedTime:            timestamppb.New(now),
		StartToCloseTimeout:    durationpb.New(time.Minute),
		WorkflowType:           &commonpb.WorkflowType{Name: "wType"},
		WorkflowNamespace:      "namespace",
	}

	res, err := activityHandler.Execute(taskqueue, pats)
	if err != nil {
		tt.Fatalf("Execute() error = %v", err)
	}
	if !visited.Load() {
		tt.Fatal("outbound payload visitor was not called")
	}
	if cancelCallerDuringVisit {
		if !errors.Is(res.failureErr, context.Canceled) {
			tt.Errorf("Execute() failureErr = %v, want context.Canceled", res.failureErr)
		}
		return
	}
	if res.failureErr != nil {
		tt.Fatalf("Execute() failureErr = %v, want nil", res.failureErr)
	}
	failed, ok := res.response.(*workflowservice.RespondActivityTaskFailedRequest)
	if !ok {
		tt.Fatalf("Execute() response type = %T, want *RespondActivityTaskFailedRequest", res.response)
	}
	appInfo := failed.Failure.GetApplicationFailureInfo()
	if got, want := appInfo.GetType(), "SessionWorkerShutdown"; got != want {
		tt.Errorf("failure type = %q, want %q", got, want)
	}
	if !appInfo.GetNonRetryable() {
		tt.Error("failure is retryable, want non-retryable")
	}
}

// contextCheckingRetrieveDriver behaves like a driver doing I/O: it fails if its
// context is already canceled.
type contextCheckingRetrieveDriver struct {
	retrieved bool
}

func (*contextCheckingRetrieveDriver) Name() string { return "d" }
func (*contextCheckingRetrieveDriver) Type() string { return "test" }

func (*contextCheckingRetrieveDriver) Store(converter.StorageDriverStoreContext, []*commonpb.Payload) ([]converter.StorageDriverClaim, error) {
	return nil, errors.New("not implemented")
}

func (d *contextCheckingRetrieveDriver) Retrieve(ctx converter.StorageDriverRetrieveContext, claims []converter.StorageDriverClaim) ([]*commonpb.Payload, error) {
	d.retrieved = true
	if err := ctx.Context.Err(); err != nil {
		return nil, err
	}
	payloads, err := converter.GetDefaultDataConverter().ToPayloads(make([]any, len(claims))...)
	if err != nil {
		return nil, err
	}
	return payloads.Payloads, nil
}

type passThroughCodec struct{}

func (passThroughCodec) Encode(payloads []*commonpb.Payload) ([]*commonpb.Payload, error) {
	return payloads, nil
}
func (passThroughCodec) Decode(payloads []*commonpb.Payload) ([]*commonpb.Payload, error) {
	return payloads, nil
}

func (t *TaskHandlersTestSuite) TestActivityCancellationUsesIsCanceledError() {
	activityName := "activityCancellationIsCanceledError"
	cancelContextActivity := func(ctx context.Context) error {
		env := getActivityEnv(ctx)
		invoker, ok := env.serviceInvoker.(*temporalInvoker)
		t.Require().True(ok, "expected temporalInvoker")
		invoker.cancelHandler(NewCanceledError())
		<-ctx.Done()
		return ctx.Err()
	}

	t.registry.RegisterActivityWithOptions(
		cancelContextActivity,
		RegisterActivityOptions{Name: activityName, DisableAlreadyRegisteredCheck: true},
	)

	mockCtrl := gomock.NewController(t.T())
	mockService := workflowservicemock.NewMockWorkflowServiceClient(mockCtrl)
	client := WorkflowClient{workflowService: mockService}
	wep := t.getTestWorkerExecutionParams()
	activityHandler := newActivityTaskHandler(&client, wep, t.registry)
	now := time.Now()
	pats := &workflowservice.PollActivityTaskQueueResponse{
		Attempt:   1,
		TaskToken: []byte("token"),
		WorkflowExecution: &commonpb.WorkflowExecution{
			WorkflowId: "wID",
			RunId:      "rID",
		},
		ActivityType:           &commonpb.ActivityType{Name: activityName},
		ActivityId:             uuid.NewString(),
		ScheduledTime:          timestamppb.New(now),
		ScheduleToCloseTimeout: durationpb.New(time.Second),
		StartedTime:            timestamppb.New(now),
		StartToCloseTimeout:    durationpb.New(time.Second),
		HeartbeatTimeout:       durationpb.New(time.Second),
		WorkflowType: &commonpb.WorkflowType{
			Name: "wType",
		},
		WorkflowNamespace: wep.Namespace,
	}

	res, err := activityHandler.Execute(taskqueue, pats)
	result := res.response
	t.Require().NoError(err)

	canceledReq, ok := result.(*workflowservice.RespondActivityTaskCanceledRequest)
	t.Require().True(ok, "expected cancel response")
	t.Equal(pats.TaskToken, canceledReq.TaskToken)
	t.Equal(wep.Identity, canceledReq.Identity)
	t.Equal(wep.Namespace, canceledReq.Namespace)
}

func Test_NonDeterministicCheck(t *testing.T) {
	unimplementedCommands := []int32{
		int32(enumspb.COMMAND_TYPE_UNSPECIFIED),
	}
	commandTypes := enumspb.CommandType_name
	for _, cmd := range unimplementedCommands {
		delete(commandTypes, cmd)
	}

	require.Equal(t, 17, len(commandTypes), "If you see this error, you are adding new command type. "+
		"Before updating the number to make this test pass, please make sure you update isCommandMatchEvent() method "+
		"to check the new command type. Otherwise the replay will fail on the new command event.")

	eventTypes := enumspb.EventType_value
	commandEventTypeCount := 0
	for _, et := range eventTypes {
		if isCommandEvent(enumspb.EventType(et)) {
			commandEventTypeCount++
		}
	}
	// why doesn't the commandEventTypeCount equal the len(commandTypes)? There
	// was a time when every event type was created by exactly one command type
	// however that is no longer the case as ProtocolMessageCommands can create
	// multiple different event types. Currently this value is two greater than
	// the command type count because the 1 ProtocolMessageCommand type can
	// result in 3 different event types being created. As more protocols are
	// added, this number will increase.
	require.Equal(t, 19, commandEventTypeCount, "Every command type must have at least one matching event type. "+
		"If you add new command type, you need to update isCommandEvent() method to include that new event type as well.")
}

func Test_IsCommandMatchEvent_UpsertWorkflowSearchAttributes(t *testing.T) {
	diType := enumspb.COMMAND_TYPE_UPSERT_WORKFLOW_SEARCH_ATTRIBUTES
	eType := enumspb.EVENT_TYPE_UPSERT_WORKFLOW_SEARCH_ATTRIBUTES

	testCases := []struct {
		name     string
		command  *commandpb.Command
		event    *historypb.HistoryEvent
		msgs     []outboxEntry
		expected bool
	}{
		{
			name: "event type not match",
			command: &commandpb.Command{
				CommandType: diType,
				Attributes: &commandpb.Command_UpsertWorkflowSearchAttributesCommandAttributes{UpsertWorkflowSearchAttributesCommandAttributes: &commandpb.UpsertWorkflowSearchAttributesCommandAttributes{
					SearchAttributes: &commonpb.SearchAttributes{},
				}},
			},
			event:    &historypb.HistoryEvent{},
			expected: false,
		},
		{
			name: "attributes not match",
			command: &commandpb.Command{
				CommandType: diType,
				Attributes: &commandpb.Command_UpsertWorkflowSearchAttributesCommandAttributes{UpsertWorkflowSearchAttributesCommandAttributes: &commandpb.UpsertWorkflowSearchAttributesCommandAttributes{
					SearchAttributes: &commonpb.SearchAttributes{},
				}},
			},
			event: &historypb.HistoryEvent{
				EventType:  eType,
				Attributes: &historypb.HistoryEvent_UpsertWorkflowSearchAttributesEventAttributes{UpsertWorkflowSearchAttributesEventAttributes: &historypb.UpsertWorkflowSearchAttributesEventAttributes{}},
			},
			expected: true,
		},
		{
			name: "attributes match",
			command: &commandpb.Command{
				CommandType: diType,
				Attributes: &commandpb.Command_UpsertWorkflowSearchAttributesCommandAttributes{UpsertWorkflowSearchAttributesCommandAttributes: &commandpb.UpsertWorkflowSearchAttributesCommandAttributes{
					SearchAttributes: &commonpb.SearchAttributes{},
				}},
			},
			event: &historypb.HistoryEvent{
				EventType: eType,
				Attributes: &historypb.HistoryEvent_UpsertWorkflowSearchAttributesEventAttributes{UpsertWorkflowSearchAttributesEventAttributes: &historypb.UpsertWorkflowSearchAttributesEventAttributes{
					SearchAttributes: &commonpb.SearchAttributes{},
				}},
			},
			expected: true,
		},
	}

	for _, testCase := range testCases {
		t.Run(testCase.name, func(t *testing.T) {
			require.Equal(t, testCase.expected, isCommandMatchEvent(testCase.command, testCase.event, testCase.msgs))
		})
	}
}

func Test_ProtocolCommandEventMatching(t *testing.T) {
	msgID := t.Name() + "-msg-id"
	cmd := &commandpb.Command{
		CommandType: enumspb.COMMAND_TYPE_PROTOCOL_MESSAGE,
		Attributes: &commandpb.Command_ProtocolMessageCommandAttributes{
			ProtocolMessageCommandAttributes: &commandpb.ProtocolMessageCommandAttributes{
				MessageId: msgID,
			},
		},
	}
	for _, tc := range [...]struct {
		name  string
		event *historypb.HistoryEvent
		msgs  []outboxEntry
		want  bool
	}{
		{
			name:  "no matching message ID",
			event: nil,
			msgs: []outboxEntry{
				{msg: &protocolpb.Message{Id: "not the same msg ID"}},
				{msg: &protocolpb.Message{Id: "also not the same msg ID"}},
			},
			want: false,
		},
		{
			name:  "predicate rejects event",
			event: &historypb.HistoryEvent{},
			msgs: []outboxEntry{
				{
					msg:            &protocolpb.Message{Id: msgID},
					eventPredicate: func(*historypb.HistoryEvent) bool { return false },
				},
			},
			want: false,
		},
		{
			name:  "predicate accepts event",
			event: &historypb.HistoryEvent{},
			msgs: []outboxEntry{
				{
					msg:            &protocolpb.Message{Id: msgID},
					eventPredicate: func(*historypb.HistoryEvent) bool { return true },
				},
			},
			want: true,
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			require.Equal(t, tc.want, isCommandMatchEvent(cmd, tc.event, tc.msgs))
		})
	}
}

func Test_IsSearchAttributesMatched(t *testing.T) {
	encodeString := func(str string) *commonpb.Payload {
		payload, _ := converter.GetDefaultDataConverter().ToPayload(str)
		return payload
	}

	testCases := []struct {
		name     string
		lhs      *commonpb.SearchAttributes
		rhs      *commonpb.SearchAttributes
		expected bool
	}{
		{
			name:     "both nil",
			lhs:      nil,
			rhs:      nil,
			expected: true,
		},
		{
			name:     "left nil",
			lhs:      nil,
			rhs:      &commonpb.SearchAttributes{},
			expected: false,
		},
		{
			name:     "right nil",
			lhs:      &commonpb.SearchAttributes{},
			rhs:      nil,
			expected: false,
		},
		{
			name: "not match",
			lhs: &commonpb.SearchAttributes{
				IndexedFields: map[string]*commonpb.Payload{
					"key1": encodeString("1"),
					"key2": encodeString("abc"),
				},
			},
			rhs:      &commonpb.SearchAttributes{},
			expected: false,
		},
		{
			name: "match",
			lhs: &commonpb.SearchAttributes{
				IndexedFields: map[string]*commonpb.Payload{
					"key1": encodeString("1"),
					"key2": encodeString("abc"),
				},
			},
			rhs: &commonpb.SearchAttributes{
				IndexedFields: map[string]*commonpb.Payload{
					"key2": encodeString("abc"),
					"key1": encodeString("1"),
				},
			},
			expected: true,
		},
	}

	for _, testCase := range testCases {
		t.Run(testCase.name, func(t *testing.T) {
			require.Equal(t, testCase.expected, isSearchAttributesMatched(testCase.lhs, testCase.rhs))
		})
	}
}

func Test_IsCommandMatchEvent_ModifyWorkflowProperties(t *testing.T) {
	diType := enumspb.COMMAND_TYPE_MODIFY_WORKFLOW_PROPERTIES
	eType := enumspb.EVENT_TYPE_WORKFLOW_PROPERTIES_MODIFIED

	testCases := []struct {
		name     string
		command  *commandpb.Command
		event    *historypb.HistoryEvent
		msgs     []outboxEntry
		expected bool
	}{
		{
			name: "event type not match",
			command: &commandpb.Command{
				CommandType: diType,
				Attributes: &commandpb.Command_ModifyWorkflowPropertiesCommandAttributes{
					ModifyWorkflowPropertiesCommandAttributes: &commandpb.ModifyWorkflowPropertiesCommandAttributes{
						UpsertedMemo: &commonpb.Memo{},
					},
				},
			},
			event:    &historypb.HistoryEvent{},
			expected: false,
		},
		{
			name: "attributes not match",
			command: &commandpb.Command{
				CommandType: diType,
				Attributes: &commandpb.Command_ModifyWorkflowPropertiesCommandAttributes{
					ModifyWorkflowPropertiesCommandAttributes: &commandpb.ModifyWorkflowPropertiesCommandAttributes{
						UpsertedMemo: &commonpb.Memo{},
					},
				},
			},
			event: &historypb.HistoryEvent{
				EventType: eType,
				Attributes: &historypb.HistoryEvent_WorkflowPropertiesModifiedEventAttributes{
					WorkflowPropertiesModifiedEventAttributes: &historypb.WorkflowPropertiesModifiedEventAttributes{},
				},
			},
			expected: true,
		},
		{
			name: "attributes match",
			command: &commandpb.Command{
				CommandType: diType,
				Attributes: &commandpb.Command_ModifyWorkflowPropertiesCommandAttributes{
					ModifyWorkflowPropertiesCommandAttributes: &commandpb.ModifyWorkflowPropertiesCommandAttributes{
						UpsertedMemo: &commonpb.Memo{},
					},
				},
			},
			event: &historypb.HistoryEvent{
				EventType: eType,
				Attributes: &historypb.HistoryEvent_WorkflowPropertiesModifiedEventAttributes{
					WorkflowPropertiesModifiedEventAttributes: &historypb.WorkflowPropertiesModifiedEventAttributes{
						UpsertedMemo: &commonpb.Memo{},
					},
				},
			},
			expected: true,
		},
	}

	for _, testCase := range testCases {
		t.Run(
			testCase.name,
			func(t *testing.T) {
				require.Equal(
					t,
					testCase.expected,
					isCommandMatchEvent(testCase.command, testCase.event, testCase.msgs),
				)
			},
		)
	}
}

func Test_IsMemoMatched(t *testing.T) {
	encodeString := func(str string) *commonpb.Payload {
		payload, _ := converter.GetDefaultDataConverter().ToPayload(str)
		return payload
	}

	testCases := []struct {
		name     string
		lhs      *commonpb.Memo
		rhs      *commonpb.Memo
		expected bool
	}{
		{
			name:     "both nil",
			lhs:      nil,
			rhs:      nil,
			expected: true,
		},
		{
			name:     "left nil",
			lhs:      nil,
			rhs:      &commonpb.Memo{},
			expected: false,
		},
		{
			name:     "right nil",
			lhs:      &commonpb.Memo{},
			rhs:      nil,
			expected: false,
		},
		{
			name: "not match",
			lhs: &commonpb.Memo{
				Fields: map[string]*commonpb.Payload{
					"key1": encodeString("1"),
					"key2": encodeString("abc"),
				},
			},
			rhs:      &commonpb.Memo{},
			expected: false,
		},
		{
			name: "match",
			lhs: &commonpb.Memo{
				Fields: map[string]*commonpb.Payload{
					"key1": encodeString("1"),
					"key2": encodeString("abc"),
				},
			},
			rhs: &commonpb.Memo{
				Fields: map[string]*commonpb.Payload{
					"key2": encodeString("abc"),
					"key1": encodeString("1"),
				},
			},
			expected: true,
		},
	}

	for _, testCase := range testCases {
		t.Run(
			testCase.name,
			func(t *testing.T) {
				require.Equal(t, testCase.expected, isMemoMatched(testCase.lhs, testCase.rhs))
			},
		)
	}
}

func TestHeartbeatThrottleInterval(t *testing.T) {
	assertInterval := func(timeoutSec, defaultIntervalSec, maxIntervalSec, expectedSec int) {
		a := &activityTaskHandlerImpl{
			defaultHeartbeatThrottleInterval: time.Duration(defaultIntervalSec) * time.Second,
			maxHeartbeatThrottleInterval:     time.Duration(maxIntervalSec) * time.Second,
		}
		require.Equal(t, time.Duration(expectedSec)*time.Second,
			a.getHeartbeatThrottleInterval(time.Duration(timeoutSec)*time.Second))
	}

	// Use 80% of timeout
	assertInterval(5, 2, 10, 4)
	// Use default if no timeout
	assertInterval(0, 2, 10, 2)
	// Use default of 30s if no timeout or default
	assertInterval(0, 0, 50, 30)
	// Use max if 80% of timeout is too large
	assertInterval(14, 2, 10, 10)
	// Default max to 60 if not set
	assertInterval(5000, 2, 0, 60)
}

type MockHistoryIterator struct {
	HistoryIterator
	GetNextPageImpl func() (*historypb.History, error)
	ResetImpl       func()
	HasNextPageImpl func() bool
}

func (mhi MockHistoryIterator) GetNextPage() (*historypb.History, error) {
	return mhi.GetNextPageImpl()
}

func (mhi MockHistoryIterator) Reset() {
	mhi.ResetImpl()
}

func (mhi MockHistoryIterator) HasNextPage() bool {
	return mhi.HasNextPageImpl()
}

func TestResetIfDestroyedTaskPrep(t *testing.T) {
	historyAcceptedMsgID := t.Name() + "-historyAcceptedMsgID"
	// a plausible full history that includes an update accepted event to also
	// test for lookahead event inference
	fullHist := &historypb.History{
		Events: []*historypb.HistoryEvent{
			createTestEventWorkflowExecutionStarted(1,
				&historypb.WorkflowExecutionStartedEventAttributes{
					TaskQueue: &taskqueuepb.TaskQueue{Name: t.Name() + "-queue"},
				}),
			createTestEventWorkflowTaskScheduled(2, nil),
			createTestEventWorkflowTaskStarted(3),
			createTestEventWorkflowTaskCompleted(4, nil),
			createTestEventWorkflowExecutionUpdateAccepted(5, &historypb.WorkflowExecutionUpdateAcceptedEventAttributes{
				ProtocolInstanceId:       "123",
				AcceptedRequestMessageId: historyAcceptedMsgID,
				AcceptedRequest:          &updatepb.Request{},
			}),
		},
	}

	// start the task out with a partial history to verify that we reset the
	// history iterator back to the start
	taskHist := &historypb.History{
		Events: []*historypb.HistoryEvent{
			createTestEventWorkflowTaskScheduled(6, nil),
			createTestEventWorkflowTaskStarted(7),
		},
	}

	// iterator implementation uses partial history until HistoryIterator.Reset
	// is called
	iterHist := taskHist

	histIter := MockHistoryIterator{
		ResetImpl: func() {
			// if impl calls reset, switch to full history
			iterHist = fullHist
		},

		GetNextPageImpl: func() (*historypb.History, error) {
			return iterHist, nil
		},
	}
	cache := cache.NewLRU(1)
	// values of these fields are not important to the test but some of these
	// pointers are dereferenced as part of constructing a new event handler so
	// they need to be non-nil
	weci := &workflowExecutionContextImpl{
		workflowInfo: &WorkflowInfo{
			WorkflowExecution: WorkflowExecution{},
			WorkflowType:      WorkflowType{Name: t.Name()},
		},
		wth: &workflowTaskHandlerImpl{
			metricsHandler: metrics.NopHandler,
			logger:         ilog.NewNopLogger(),
			cache: &WorkerCache{
				workflowCache:        cache,
				maxWorkflowCacheSize: 1,
			},
		},
	}

	// assertion helper for use below
	requireContainsMsgWithID := func(t *testing.T, msgs []*protocolpb.Message, id string) {
		t.Helper()
		for _, msg := range msgs {
			if msg.GetId() == id {
				return
			}
		}
		require.FailNow(t, "expected message not found",
			"message with id %q not found in %v", id, msgs)
	}

	wftNewMsgID := t.Name() + "-wftNewMsgID"
	t.Run("cache miss", func(t *testing.T) {
		task := &workflowservice.PollWorkflowTaskQueueResponse{
			History:  taskHist,
			Messages: []*protocolpb.Message{{Id: wftNewMsgID}},
		}

		require.EqualValues(t, 0, cache.Size())
		// cache is empty so this should miss and build a new context with a
		// full history
		_, err := weci.wth.GetOrCreateWorkflowContext(task, histIter)

		require.NoError(t, err)
		require.Len(t, task.History.Events, len(fullHist.Events),
			"expected task to be mutated to carry full WF history (all events)")
		requireContainsMsgWithID(t, task.Messages, wftNewMsgID)
	})
	t.Run("cache hit but destroyed", func(t *testing.T) {
		task := &workflowservice.PollWorkflowTaskQueueResponse{
			History:  taskHist,
			Messages: []*protocolpb.Message{{Id: wftNewMsgID}},
		}

		// trick the execution context into thinking it has been destroyed
		weci.eventHandler = nil
		err := weci.resetStateIfDestroyed(task, histIter)

		require.NoError(t, err)
		require.Len(t, task.History.Events, len(fullHist.Events),
			"expected task to be mutated to carry full WF history (all events)")
		requireContainsMsgWithID(t, task.Messages, wftNewMsgID)
	})
}

func TestHistoryIteratorMaxEventID(t *testing.T) {
	testEvents := []*historypb.HistoryEvent{
		createTestEventWorkflowExecutionStarted(1, &historypb.WorkflowExecutionStartedEventAttributes{TaskQueue: &taskqueuepb.TaskQueue{Name: testWorkflowTaskTaskqueue}}),
		createTestEventWorkflowTaskScheduled(2, &historypb.WorkflowTaskScheduledEventAttributes{}),
		createTestEventWorkflowTaskStarted(3),
	}

	nextEvents := []*historypb.HistoryEvent{
		createTestEventWorkflowTaskCompleted(4, &historypb.WorkflowTaskCompletedEventAttributes{}),
	}

	ctx := t.Context()
	mockCtrl := gomock.NewController(t)
	mockService := workflowservicemock.NewMockWorkflowServiceClient(mockCtrl)
	mockService.EXPECT().GetWorkflowExecutionHistory(gomock.Any(), gomock.Any(), gomock.Any()).Return(&workflowservice.GetWorkflowExecutionHistoryResponse{
		History: &historypb.History{
			Events: testEvents,
		},
		NextPageToken: []byte("token"),
	}, nil)

	mockService.EXPECT().GetWorkflowExecutionHistory(gomock.Any(), gomock.Any(), gomock.Any()).Return(&workflowservice.GetWorkflowExecutionHistoryResponse{
		History: &historypb.History{
			Events: nextEvents,
		},
	}, nil)

	historyIterator := &historyIteratorImpl{
		iteratorFunc: newGetHistoryPageFunc(
			ctx,
			mockService,
			"test-namespace",
			&commonpb.WorkflowExecution{
				WorkflowId: "test-workflow-id",
				RunId:      "test-run-id",
			},
			3,
			metrics.NopHandler,
			"test-task-queue",
			0,
		),
	}

	_, err := historyIterator.GetNextPage()
	require.NoError(t, err)
	_, err = historyIterator.GetNextPage()
	require.Error(t, err)

}

func (t *TaskHandlersTestSuite) TestWorkflowTask_CodecWorkflowTaskFailureError_LocalActivityEncodeSites() {
	sites := map[string]func(ctx Context) error{
		"Summary": func(ctx Context) error {
			ctx = WithLocalActivityOptions(ctx, LocalActivityOptions{ScheduleToCloseTimeout: time.Minute, Summary: encodeFailMatch})
			return ExecuteLocalActivity(ctx, func() error { return nil }).Get(ctx, nil)
		},
		"FailureDetails": func(ctx Context) error {
			ctx = WithLocalActivityOptions(ctx, LocalActivityOptions{
				ScheduleToCloseTimeout: time.Minute,
				RetryPolicy:            &RetryPolicy{MaximumAttempts: 1},
			})
			return ExecuteLocalActivity(ctx, func() error {
				return NewApplicationError("failed", "type", true, nil, encodeFailMatch)
			}).Get(ctx, nil)
		},
	}
	for site, fn := range sites {
		workflowName := "CodecLocalActivityEncode_" + site
		t.registry.RegisterWorkflowWithOptions(fn, RegisterWorkflowOptions{Name: workflowName})
		for _, policy := range []WorkflowPanicPolicy{BlockWorkflow, FailWorkflow} {
			cause := errors.New("transient codec failure: 503")
			request, err := t.processLocalActivityEncodeFailure(workflowName, policy,
				&matchEncodeFailCodec{match: encodeFailMatch, encodeErr: converter.NewWorkflowTaskFailureError(cause)})
			t.assertCodecWorkflowTaskFailure(request, err, cause, "%s policy %v", workflowName, policy)
		}
	}
}

func (t *TaskHandlersTestSuite) TestWorkflowTask_CodecWorkflowTaskFailureError_LocalActivityResultDecodeHandled() {
	t.registry.RegisterWorkflowWithOptions(func(ctx Context) error {
		ctx = WithLocalActivityOptions(ctx, LocalActivityOptions{ScheduleToCloseTimeout: time.Minute})
		var out string
		_ = ExecuteLocalActivity(ctx, func() (string, error) { return "local-activity-result", nil }).Get(ctx, &out)
		return nil
	}, RegisterWorkflowOptions{Name: "CodecHandleLocalActivityResult_Workflow"})
	for _, policy := range []WorkflowPanicPolicy{BlockWorkflow, FailWorkflow} {
		cause := errors.New("transient codec failure: 503")
		request, err := t.processLocalActivityEncodeFailure("CodecHandleLocalActivityResult_Workflow", policy,
			&matchDecodeFailCodec{match: "local-activity-result", decodeErr: converter.NewWorkflowTaskFailureError(cause)})
		t.assertCodecWorkflowTaskFailure(request, err, cause, "policy %v", policy)
	}
}

func (t *TaskHandlersTestSuite) TestReplayGetVersionUpdatesChangeVersionSearchAttribute() {
	changeKey := NewSearchAttributeKeyKeywordList(TemporalChangeVersion)
	customKey := NewSearchAttributeKeyKeyword("CustomKeywordField")
	readChangeVersions := func(ctx Context) ([]string, bool, []string, bool) {
		var untyped []string
		untypedOK := false
		if p := GetWorkflowInfo(ctx).SearchAttributes.GetIndexedFields()[TemporalChangeVersion]; p != nil {
			t.Require().NoError(converter.GetDefaultDataConverter().FromPayload(p, &untyped))
			untypedOK = true
		}
		typed, typedOK := GetTypedSearchAttributes(ctx).GetKeywordList(changeKey)
		return untyped, untypedOK, typed, typedOK
	}
	assertChangeVersions := func(ctx Context, want ...string) {
		untyped, untypedOK, typed, typedOK := readChangeVersions(ctx)
		if len(want) == 0 {
			t.False(untypedOK, "expected untyped %s to be absent", TemporalChangeVersion)
			t.False(typedOK, "expected typed %s to be absent", TemporalChangeVersion)
			return
		}
		t.True(untypedOK, "expected untyped %s to be present", TemporalChangeVersion)
		t.Equal(want, untyped)
		t.True(typedOK, "expected typed %s to be present", TemporalChangeVersion)
		t.Equal(want, typed)
	}
	createSkippedVersionMarker := func(eventID, completedID int64, changeID string, version Version) *historypb.HistoryEvent {
		ev := createTestEventVersionMarker(eventID, completedID, changeID, version)
		p, err := converter.GetDefaultDataConverter().ToPayloads(false)
		t.Require().NoError(err)
		ev.GetMarkerRecordedEventAttributes().Details[versionSearchAttributeUpdatedName] = p
		return ev
	}
	startTask := func(wfType string) []*historypb.HistoryEvent {
		return []*historypb.HistoryEvent{
			createTestEventWorkflowExecutionStarted(1, &historypb.WorkflowExecutionStartedEventAttributes{
				WorkflowType: &commonpb.WorkflowType{Name: wfType},
				TaskQueue:    &taskqueuepb.TaskQueue{Name: testWorkflowTaskTaskqueue},
			}),
			createTestEventWorkflowTaskScheduled(2, &historypb.WorkflowTaskScheduledEventAttributes{
				TaskQueue: &taskqueuepb.TaskQueue{Name: testWorkflowTaskTaskqueue},
			}),
			createTestEventWorkflowTaskStarted(3),
			createTestEventWorkflowTaskCompleted(4, &historypb.WorkflowTaskCompletedEventAttributes{
				ScheduledEventId: 2,
				StartedEventId:   3,
			}),
		}
	}

	t.Run("single_task_immediate_read_and_custom_upsert", func() {
		const wfName = "ReplayGetVersionImmediateRead"
		replayer, err := NewWorkflowReplayer(WorkflowReplayerOptions{DisableDeadlockDetection: true})
		t.Require().NoError(err)
		replayer.RegisterWorkflowWithOptions(func(ctx Context) error {
			assertChangeVersions(ctx)
			v := GetVersion(ctx, "some-id-1", DefaultVersion, 0)
			if v != 0 {
				return fmt.Errorf("unexpected version %d", v)
			}
			// Must be visible immediately without yielding.
			assertChangeVersions(ctx, "some-id-1-0")
			if err := UpsertTypedSearchAttributes(ctx, customKey.ValueSet("v")); err != nil {
				return err
			}
			return UpsertTypedSearchAttributes(ctx, customKey.ValueUnset())
		}, RegisterWorkflowOptions{Name: wfName})

		setSA, err := serializeTypedSearchAttributes(NewSearchAttributes(customKey.ValueSet("v")).untypedValue)
		t.Require().NoError(err)
		unsetSA, err := serializeTypedSearchAttributes(NewSearchAttributes(customKey.ValueUnset()).untypedValue)
		t.Require().NoError(err)
		events := append(startTask(wfName),
			createTestEventVersionMarker(5, 4, "some-id-1", 0),
			createTestUpsertWorkflowSearchAttributesForChangeVersion(6, 4, "some-id-1", 0),
			&historypb.HistoryEvent{
				EventId:   7,
				EventType: enumspb.EVENT_TYPE_UPSERT_WORKFLOW_SEARCH_ATTRIBUTES,
				Attributes: &historypb.HistoryEvent_UpsertWorkflowSearchAttributesEventAttributes{
					UpsertWorkflowSearchAttributesEventAttributes: &historypb.UpsertWorkflowSearchAttributesEventAttributes{
						SearchAttributes:             setSA,
						WorkflowTaskCompletedEventId: 4,
					},
				},
			},
			&historypb.HistoryEvent{
				EventId:   8,
				EventType: enumspb.EVENT_TYPE_UPSERT_WORKFLOW_SEARCH_ATTRIBUTES,
				Attributes: &historypb.HistoryEvent_UpsertWorkflowSearchAttributesEventAttributes{
					UpsertWorkflowSearchAttributesEventAttributes: &historypb.UpsertWorkflowSearchAttributesEventAttributes{
						SearchAttributes:             unsetSA,
						WorkflowTaskCompletedEventId: 4,
					},
				},
			},
			createTestEventWorkflowExecutionCompleted(9, &historypb.WorkflowExecutionCompletedEventAttributes{
				WorkflowTaskCompletedEventId: 4,
			}),
		)
		t.NoError(replayer.ReplayWorkflowHistory(nil, &historypb.History{Events: events}))
	})

	t.Run("multiple_calls_same_task_do_not_leak_future_marker", func() {
		const wfName = "ReplayGetVersionMultipleSameTask"
		replayer, err := NewWorkflowReplayer(WorkflowReplayerOptions{DisableDeadlockDetection: true})
		t.Require().NoError(err)
		replayer.RegisterWorkflowWithOptions(func(ctx Context) error {
			assertChangeVersions(ctx)
			t.Equal(Version(1), GetVersion(ctx, "first", DefaultVersion, 1))
			assertChangeVersions(ctx, "first-1")
			t.Equal(Version(2), GetVersion(ctx, "second", DefaultVersion, 2))
			assertChangeVersions(ctx, "second-2", "first-1")
			return nil
		}, RegisterWorkflowOptions{Name: wfName})

		bothSA, err := validateAndSerializeSearchAttributes(map[string]any{
			TemporalChangeVersion: []string{"second-2", "first-1"},
		})
		t.Require().NoError(err)
		events := append(startTask(wfName),
			createTestEventVersionMarker(5, 4, "first", 1),
			createTestUpsertWorkflowSearchAttributesForChangeVersion(6, 4, "first", 1),
			createTestEventVersionMarker(7, 4, "second", 2),
			&historypb.HistoryEvent{
				EventId:   8,
				EventType: enumspb.EVENT_TYPE_UPSERT_WORKFLOW_SEARCH_ATTRIBUTES,
				Attributes: &historypb.HistoryEvent_UpsertWorkflowSearchAttributesEventAttributes{
					UpsertWorkflowSearchAttributesEventAttributes: &historypb.UpsertWorkflowSearchAttributesEventAttributes{
						SearchAttributes:             bothSA,
						WorkflowTaskCompletedEventId: 4,
					},
				},
			},
			createTestEventWorkflowExecutionCompleted(9, &historypb.WorkflowExecutionCompletedEventAttributes{
				WorkflowTaskCompletedEventId: 4,
			}),
		)
		t.NoError(replayer.ReplayWorkflowHistory(nil, &historypb.History{Events: events}))
	})

	t.Run("skipped_search_attribute_marker_stays_absent", func() {
		const wfName = "ReplayGetVersionSkippedSA"
		replayer, err := NewWorkflowReplayer(WorkflowReplayerOptions{DisableDeadlockDetection: true})
		t.Require().NoError(err)
		replayer.RegisterWorkflowWithOptions(func(ctx Context) error {
			assertChangeVersions(ctx)
			t.Equal(Version(0), GetVersion(ctx, "skipped", DefaultVersion, 0))
			assertChangeVersions(ctx)
			return nil
		}, RegisterWorkflowOptions{Name: wfName})

		events := append(startTask(wfName),
			createSkippedVersionMarker(5, 4, "skipped", 0),
			createTestEventWorkflowExecutionCompleted(6, &historypb.WorkflowExecutionCompletedEventAttributes{
				WorkflowTaskCompletedEventId: 4,
			}),
		)
		t.NoError(replayer.ReplayWorkflowHistory(nil, &historypb.History{Events: events}))
	})

	t.Run("multi_task_does_not_duplicate_and_prepends_new_version", func() {
		const wfName = "ReplayGetVersionMultiTask"
		replayer, err := NewWorkflowReplayer(WorkflowReplayerOptions{DisableDeadlockDetection: true})
		t.Require().NoError(err)
		replayer.RegisterWorkflowWithOptions(func(ctx Context) error {
			assertChangeVersions(ctx)
			t.Equal(Version(1), GetVersion(ctx, "first", DefaultVersion, 1))
			assertChangeVersions(ctx, "first-1")
			t.NoError(NewTimer(ctx, time.Minute).Get(ctx, nil))
			t.Equal(Version(1), GetVersion(ctx, "first", DefaultVersion, 1))
			assertChangeVersions(ctx, "first-1")
			t.Equal(Version(2), GetVersion(ctx, "second", DefaultVersion, 2))
			assertChangeVersions(ctx, "second-2", "first-1")
			return nil
		}, RegisterWorkflowOptions{Name: wfName})

		bothSA, err := validateAndSerializeSearchAttributes(map[string]any{
			TemporalChangeVersion: []string{"second-2", "first-1"},
		})
		t.Require().NoError(err)
		events := append(startTask(wfName),
			createTestEventVersionMarker(5, 4, "first", 1),
			createTestUpsertWorkflowSearchAttributesForChangeVersion(6, 4, "first", 1),
			createTestEventTimerStarted(7, 7),
			createTestEventTimerFired(8, 7),
			createTestEventWorkflowTaskScheduled(9, &historypb.WorkflowTaskScheduledEventAttributes{
				TaskQueue: &taskqueuepb.TaskQueue{Name: testWorkflowTaskTaskqueue},
			}),
			createTestEventWorkflowTaskStarted(10),
			createTestEventWorkflowTaskCompleted(11, &historypb.WorkflowTaskCompletedEventAttributes{
				ScheduledEventId: 9,
				StartedEventId:   10,
			}),
			createTestEventVersionMarker(12, 11, "second", 2),
			&historypb.HistoryEvent{
				EventId:   13,
				EventType: enumspb.EVENT_TYPE_UPSERT_WORKFLOW_SEARCH_ATTRIBUTES,
				Attributes: &historypb.HistoryEvent_UpsertWorkflowSearchAttributesEventAttributes{
					UpsertWorkflowSearchAttributesEventAttributes: &historypb.UpsertWorkflowSearchAttributesEventAttributes{
						SearchAttributes:             bothSA,
						WorkflowTaskCompletedEventId: 11,
					},
				},
			},
			createTestEventWorkflowExecutionCompleted(14, &historypb.WorkflowExecutionCompletedEventAttributes{
				WorkflowTaskCompletedEventId: 11,
			}),
		)
		t.NoError(replayer.ReplayWorkflowHistory(nil, &historypb.History{Events: events}))
	})
}
