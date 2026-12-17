package internal

import (
	"fmt"
	"testing"

	"github.com/stretchr/testify/require"
	enumspb "go.temporal.io/api/enums/v1"
	historypb "go.temporal.io/api/history/v1"

	commandpb "go.temporal.io/api/command/v1"
	commonpb "go.temporal.io/api/common/v1"

	"go.temporal.io/sdk/converter"
)

func Test_NexusStateMachine_CancelBeforeSentPreservesLegacyCommandIDs(t *testing.T) {
	h := newCommandsHelper()
	h.setCurrentWorkflowTaskStartedEventID(1)
	first := h.scheduleNexusOperation(1, &commandpb.ScheduleNexusOperationCommandAttributes{}, nil, nil)
	require.Equal(t, int64(4), h.getNextID())

	h.requestCancelNexusOperation(1)
	require.Equal(t, commandStateCanceledBeforeSent, first.getState())
	require.NotContains(t, h.commands, first.getID())
	require.Equal(t, int64(5), h.getNextID())

	next := h.scheduleNexusOperation(h.getNextID(), &commandpb.ScheduleNexusOperationCommandAttributes{}, nil, nil)
	commands := h.getCommands(true)
	require.Len(t, commands, 1)
	require.Equal(t, enumspb.COMMAND_TYPE_SCHEDULE_NEXUS_OPERATION, commands[0].GetCommandType())
	h.handleNexusOperationScheduled(&historypb.HistoryEvent{EventId: 3})
	require.Equal(t, next.seq, h.scheduledEventIDToNexusSeq[3])
}

func Test_NexusStateMachine_CancelBeforeSentDoesNotReusePendingSequence(t *testing.T) {
	h := newCommandsHelper()
	h.setCurrentWorkflowTaskStartedEventID(3)
	schedule := func() *nexusOperationStateMachine {
		return h.scheduleNexusOperation(h.getNextID(), &commandpb.ScheduleNexusOperationCommandAttributes{}, nil, nil)
	}

	first := schedule()
	second := schedule()
	h.requestCancelNexusOperation(first.seq)
	var third *nexusOperationStateMachine
	require.NotPanics(t, func() { third = schedule() })

	require.Len(t, h.getCommands(true), 2)
	h.handleNexusOperationScheduled(&historypb.HistoryEvent{EventId: 5})
	h.handleNexusOperationScheduled(&historypb.HistoryEvent{EventId: 6})
	require.Same(t, second, h.handleNexusOperationCompleted(5))
	require.Same(t, third, h.handleNexusOperationCompleted(6))
}

func Test_NexusStateMachine_CancelBeforeSentDoesNotReusePendingTimerID(t *testing.T) {
	h := newCommandsHelper()
	h.setCurrentWorkflowTaskStartedEventID(3)
	nexus := h.scheduleNexusOperation(h.getNextID(), &commandpb.ScheduleNexusOperationCommandAttributes{}, nil, nil)
	startTimer := func() {
		h.startTimer(&commandpb.StartTimerCommandAttributes{TimerId: getStringID(h.getNextID())}, TimerOptions{}, converter.GetDefaultDataConverter(), nil)
	}

	startTimer()
	h.requestCancelNexusOperation(nexus.seq)
	require.NotPanics(t, startTimer)

	commands := h.getCommands(true)
	require.Len(t, commands, 2)
	require.NotEqual(t, commands[0].GetStartTimerCommandAttributes().GetTimerId(), commands[1].GetStartTimerCommandAttributes().GetTimerId())
}

func Test_NexusStateMachine_CancelBeforeSentReindexesLaterActivity(t *testing.T) {
	h := newCommandsHelper()
	h.setCurrentWorkflowTaskStartedEventID(1)
	h.scheduleNexusOperation(1, &commandpb.ScheduleNexusOperationCommandAttributes{}, nil, nil)
	activity := h.scheduleActivityTask(h.getNextID(), &commandpb.ScheduleActivityTaskCommandAttributes{ActivityId: "control"}, nil, nil)
	h.requestCancelActivityTask("control")
	h.requestCancelNexusOperation(1)

	commands := h.getCommands(true)
	require.Equal(t, int64(3), activity.(*activityCommandStateMachine).scheduleID)
	require.Equal(t, "control", h.scheduledEventIDToActivityID[3])
	require.NotContains(t, h.scheduledEventIDToActivityID, int64(4))
	require.Len(t, commands, 2)
	require.Equal(t, int64(3), commands[1].GetRequestCancelActivityTaskCommandAttributes().GetScheduledEventId())
}

func Test_NexusStateMachine_CancelBeforeSentReindexesActivityOnVersionReplay(t *testing.T) {
	h := newCommandsHelper()
	h.setCurrentWorkflowTaskStartedEventID(3)
	// Replay preloads the marker and upsert, which follow the activity's scheduled event at 5.
	h.handleVersionMarker(6, "change", true)
	nexus := h.scheduleNexusOperation(h.getNextID(), &commandpb.ScheduleNexusOperationCommandAttributes{}, nil, nil)
	h.scheduleActivityTask(h.getNextID(), &commandpb.ScheduleActivityTaskCommandAttributes{ActivityId: "control"}, nil, nil)
	h.requestCancelActivityTask("control")
	h.requestCancelNexusOperation(nexus.seq)

	h.finalizeNexusElisions(true, []*historypb.HistoryEvent{{
		EventId: 5,
		Attributes: &historypb.HistoryEvent_ActivityTaskScheduledEventAttributes{
			ActivityTaskScheduledEventAttributes: &historypb.ActivityTaskScheduledEventAttributes{ActivityId: "control"},
		},
	}})
	commands := h.getCommands(true)
	require.Len(t, commands, 2)
	require.Equal(t, int64(5), commands[1].GetRequestCancelActivityTaskCommandAttributes().GetScheduledEventId())
	require.Equal(t, "control", h.scheduledEventIDToActivityID[5])
}

func Test_NexusStateMachine_CancelBeforeSentRecordsShiftedVersionMarkerPosition(t *testing.T) {
	h := newCommandsHelper()
	h.setCurrentWorkflowTaskStartedEventID(3)
	dc := converter.GetDefaultDataConverter()
	h.recordVersionMarker("before", 1, dc, false, nil)
	nexus := h.scheduleNexusOperation(h.getNextID(), &commandpb.ScheduleNexusOperationCommandAttributes{}, nil, nil)
	h.recordVersionMarker("after", 1, dc, false, nil)
	h.requestCancelNexusOperation(nexus.seq)

	commands := h.getCommands(true)
	require.Len(t, commands, 2)
	require.NotContains(t, commands[0].GetRecordMarkerCommandAttributes().GetDetails(), versionMarkerLogicalEventIDName)
	payload := commands[1].GetRecordMarkerCommandAttributes().GetDetails()[versionMarkerLogicalEventIDName]
	require.NotNil(t, payload)
	var commandID int64
	require.NoError(t, dc.FromPayloads(payload, &commandID))
	require.Equal(t, int64(7), commandID)
}

func Test_NexusStateMachine_CancelBeforeSentPreservesEarlierActivityCancel(t *testing.T) {
	h := newCommandsHelper()
	h.setCurrentWorkflowTaskStartedEventID(1)
	h.scheduleActivityTask(h.getNextID(), &commandpb.ScheduleActivityTaskCommandAttributes{ActivityId: "control"}, nil, nil)
	h.scheduleNexusOperation(1, &commandpb.ScheduleNexusOperationCommandAttributes{}, nil, nil)
	h.requestCancelActivityTask("control")
	h.requestCancelNexusOperation(1)

	commands := h.getCommands(true)
	require.Len(t, commands, 2)
	require.Equal(t, int64(3), commands[1].GetRequestCancelActivityTaskCommandAttributes().GetScheduledEventId())
}

func Test_TimerStateMachine_CancelBeforeSent(t *testing.T) {
	t.Parallel()
	timerID := "test-timer-1"
	attributes := &commandpb.StartTimerCommandAttributes{
		TimerId: timerID,
	}
	h := newCommandsHelper()
	d := h.startTimer(attributes, TimerOptions{}, converter.GetDefaultDataConverter(), nil)
	require.Equal(t, commandStateCreated, d.getState())
	h.cancelTimer(TimerID{timerID})
	require.Equal(t, commandStateCanceledBeforeSent, d.getState())
	commands := h.getCommands(true)
	require.Equal(t, 2, len(commands))
	require.Equal(t, enumspb.COMMAND_TYPE_START_TIMER, commands[0].GetCommandType())
	require.Equal(t, enumspb.COMMAND_TYPE_CANCEL_TIMER, commands[1].GetCommandType())
}

func Test_TimerStateMachine_CancelAfterInitiated(t *testing.T) {
	t.Parallel()
	timerID := "test-timer-1"
	attributes := &commandpb.StartTimerCommandAttributes{
		TimerId: timerID,
	}
	h := newCommandsHelper()
	d := h.startTimer(attributes, TimerOptions{}, converter.GetDefaultDataConverter(), nil)
	require.Equal(t, commandStateCreated, d.getState())
	commands := h.getCommands(true)
	require.Equal(t, commandStateCommandSent, d.getState())
	require.Equal(t, 1, len(commands))
	require.Equal(t, enumspb.COMMAND_TYPE_START_TIMER, commands[0].GetCommandType())
	require.Equal(t, attributes, commands[0].GetStartTimerCommandAttributes())
	h.handleTimerStarted(timerID)
	require.Equal(t, commandStateInitiated, d.getState())
	h.cancelTimer(TimerID{timerID})
	require.Equal(t, commandStateCanceledAfterInitiated, d.getState())
	commands = h.getCommands(true)
	require.Equal(t, 1, len(commands))
	require.Equal(t, enumspb.COMMAND_TYPE_CANCEL_TIMER, commands[0].GetCommandType())
	require.Equal(t, commandStateCancellationCommandSent, d.getState())
	h.handleTimerCanceled(timerID)
	require.Equal(t, commandStateCompleted, d.getState())
}

func Test_TimerStateMachine_CompletedAfterCancel(t *testing.T) {
	t.Parallel()
	timerID := "test-timer-1"
	attributes := &commandpb.StartTimerCommandAttributes{
		TimerId: timerID,
	}
	h := newCommandsHelper()
	d := h.startTimer(attributes, TimerOptions{}, converter.GetDefaultDataConverter(), nil)
	require.Equal(t, commandStateCreated, d.getState())
	commands := h.getCommands(true)
	require.Equal(t, commandStateCommandSent, d.getState())
	require.Equal(t, 1, len(commands))
	require.Equal(t, enumspb.COMMAND_TYPE_START_TIMER, commands[0].GetCommandType())
	h.cancelTimer(TimerID{timerID})
	require.Equal(t, commandStateCancellationCommandSent, d.getState())
	commands = h.getCommands(true)
	require.Equal(t, 1, len(commands))
	require.Equal(t, enumspb.COMMAND_TYPE_CANCEL_TIMER, commands[0].GetCommandType())
	// The timer ends up being started after we issued a cancel command
	h.handleTimerStarted(timerID)
	require.Equal(t, commandStateCanceledAfterInitiated, d.getState())
	commands = h.getCommands(true)
	require.Equal(t, 0, len(commands))
	// Oops it completed anyway, fine, we're done.
	h.handleTimerClosed(timerID)
	require.Equal(t, commandStateCompletedAfterCancellationCommandSent, d.getState())
}

func Test_TimerStateMachine_CompleteWithoutCancel(t *testing.T) {
	t.Parallel()
	timerID := "test-timer-1"
	attributes := &commandpb.StartTimerCommandAttributes{
		TimerId: timerID,
	}
	h := newCommandsHelper()
	d := h.startTimer(attributes, TimerOptions{}, converter.GetDefaultDataConverter(), nil)
	require.Equal(t, commandStateCreated, d.getState())
	commands := h.getCommands(true)
	require.Equal(t, commandStateCommandSent, d.getState())
	require.Equal(t, 1, len(commands))
	require.Equal(t, enumspb.COMMAND_TYPE_START_TIMER, commands[0].GetCommandType())
	h.handleTimerStarted(timerID)
	require.Equal(t, commandStateInitiated, d.getState())
	require.Equal(t, 0, len(h.getCommands(false)))
	h.handleTimerClosed(timerID)
	require.Equal(t, commandStateCompleted, d.getState())
}

func Test_TimerCancelEventOrdering(t *testing.T) {
	t.Parallel()
	timerID := "test-timer-1"
	localActivityID := "test-activity-1"
	attributes := &commandpb.StartTimerCommandAttributes{
		TimerId: timerID,
	}
	h := newCommandsHelper()
	d := h.startTimer(attributes, TimerOptions{}, converter.GetDefaultDataConverter(), nil)
	require.Equal(t, commandStateCreated, d.getState())
	commands := h.getCommands(true)
	require.Equal(t, commandStateCommandSent, d.getState())
	require.Equal(t, 1, len(commands))
	require.Equal(t, enumspb.COMMAND_TYPE_START_TIMER, commands[0].GetCommandType())
	require.Equal(t, attributes, commands[0].GetStartTimerCommandAttributes())
	h.handleTimerStarted(timerID)
	require.Equal(t, commandStateInitiated, d.getState())
	m := h.recordLocalActivityMarker(localActivityID, map[string]*commonpb.Payloads{}, nil, nil, nil)
	require.Equal(t, commandStateCreated, m.getState())
	h.cancelTimer(TimerID{timerID})
	require.Equal(t, commandStateCanceledAfterInitiated, d.getState())
	commands = h.getCommands(true)
	require.Equal(t, 2, len(commands))
	require.Equal(t, enumspb.COMMAND_TYPE_RECORD_MARKER, commands[0].GetCommandType())
	require.Equal(t, enumspb.COMMAND_TYPE_CANCEL_TIMER, commands[1].GetCommandType())
}

func Test_ActivityStateMachine_CompleteWithoutCancel(t *testing.T) {
	t.Parallel()
	activityID := "test-activity-1"
	attributes := &commandpb.ScheduleActivityTaskCommandAttributes{
		ActivityId: activityID,
	}
	h := newCommandsHelper()
	h.setCurrentWorkflowTaskStartedEventID(3)

	// schedule activity
	scheduleID := h.getNextID()
	d := h.scheduleActivityTask(scheduleID, attributes, nil, nil)
	require.Equal(t, commandStateCreated, d.getState())
	commands := h.getCommands(true)
	require.Equal(t, commandStateCommandSent, d.getState())
	require.Equal(t, 1, len(commands))
	require.Equal(t, enumspb.COMMAND_TYPE_SCHEDULE_ACTIVITY_TASK, commands[0].GetCommandType())

	// activity scheduled
	h.handleActivityTaskScheduled(activityID, scheduleID, attributes.GetActivityType().GetName())
	require.Equal(t, commandStateInitiated, d.getState())

	// activity completed
	h.handleActivityTaskClosed(activityID, scheduleID)
	require.Equal(t, commandStateCompleted, d.getState())
}

func Test_ActivityStateMachine_CancelBeforeSent(t *testing.T) {
	t.Parallel()
	activityID := "test-activity-1"
	attributes := &commandpb.ScheduleActivityTaskCommandAttributes{
		ActivityId: activityID,
	}
	h := newCommandsHelper()
	h.setCurrentWorkflowTaskStartedEventID(3)

	// schedule activity
	scheduleID := h.getNextID()
	d := h.scheduleActivityTask(scheduleID, attributes, nil, nil)
	require.Equal(t, commandStateCreated, d.getState())

	// Cancel before command sent. We will send the command and the cancellation.
	h.requestCancelActivityTask(activityID)
	require.Equal(t, commandStateCanceledBeforeSent, d.getState())
	commands := h.getCommands(true)
	require.Equal(t, 2, len(commands))
	require.Equal(t, enumspb.COMMAND_TYPE_SCHEDULE_ACTIVITY_TASK, commands[0].GetCommandType())
	require.Equal(t, enumspb.COMMAND_TYPE_REQUEST_CANCEL_ACTIVITY_TASK, commands[1].GetCommandType())
}

func Test_ActivityStateMachine_CancelAfterSent(t *testing.T) {
	t.Parallel()
	activityID := "test-activity-1"
	attributes := &commandpb.ScheduleActivityTaskCommandAttributes{
		ActivityId: activityID,
	}
	h := newCommandsHelper()
	h.setCurrentWorkflowTaskStartedEventID(3)

	// schedule activity
	scheduleID := h.getNextID()
	d := h.scheduleActivityTask(scheduleID, attributes, nil, nil)
	require.Equal(t, commandStateCreated, d.getState())
	commands := h.getCommands(true)
	require.Equal(t, 1, len(commands))
	require.Equal(t, enumspb.COMMAND_TYPE_SCHEDULE_ACTIVITY_TASK, commands[0].GetCommandType())

	// cancel activity
	h.requestCancelActivityTask(activityID)
	require.Equal(t, commandStateCancellationCommandSent, d.getState())
	commands = h.getCommands(true)
	require.Equal(t, 1, len(commands))
	require.Equal(t, enumspb.COMMAND_TYPE_REQUEST_CANCEL_ACTIVITY_TASK, commands[0].GetCommandType())

	// activity scheduled
	h.handleActivityTaskScheduled(activityID, scheduleID, attributes.GetActivityType().GetName())
	require.Equal(t, commandStateCanceledAfterInitiated, d.getState())
	commands = h.getCommands(true)
	require.Equal(t, 0, len(commands))

	// activity canceled
	h.handleActivityTaskCanceled(activityID, scheduleID)
	require.Equal(t, commandStateCompleted, d.getState())
	require.Equal(t, 0, len(h.getCommands(false)))

	// An activity can reuse the ID after the previous one closes.
	nextScheduleID := h.getNextID()
	h.scheduleActivityTask(nextScheduleID, attributes, nil, nil)
	h.requestCancelActivityTask(activityID)
	commands = h.getCommands(true)
	require.Len(t, commands, 2)
	require.Equal(t, nextScheduleID, commands[1].GetRequestCancelActivityTaskCommandAttributes().GetScheduledEventId())
}

func Test_ActivityStateMachine_CompletedAfterCancel(t *testing.T) {
	t.Parallel()
	activityID := "test-activity-1"
	attributes := &commandpb.ScheduleActivityTaskCommandAttributes{
		ActivityId: activityID,
	}
	h := newCommandsHelper()
	h.setCurrentWorkflowTaskStartedEventID(3)

	// schedule activity
	scheduleID := h.getNextID()
	d := h.scheduleActivityTask(scheduleID, attributes, nil, nil)
	require.Equal(t, commandStateCreated, d.getState())
	commands := h.getCommands(true)
	require.Equal(t, 1, len(commands))
	require.Equal(t, enumspb.COMMAND_TYPE_SCHEDULE_ACTIVITY_TASK, commands[0].GetCommandType())

	// cancel activity
	h.requestCancelActivityTask(activityID)
	require.Equal(t, commandStateCancellationCommandSent, d.getState())
	commands = h.getCommands(true)
	require.Equal(t, 1, len(commands))
	require.Equal(t, enumspb.COMMAND_TYPE_REQUEST_CANCEL_ACTIVITY_TASK, commands[0].GetCommandType())

	// activity scheduled
	h.handleActivityTaskScheduled(activityID, scheduleID, attributes.GetActivityType().GetName())
	require.Equal(t, commandStateCanceledAfterInitiated, d.getState())
	commands = h.getCommands(true)
	require.Equal(t, 0, len(commands))

	// activity completed after cancel
	h.handleActivityTaskClosed(activityID, scheduleID)
	require.Equal(t, commandStateCompletedAfterCancellationCommandSent, d.getState())
	require.Equal(t, 0, len(h.getCommands(false)))
}

func Test_ActivityStateMachine_CompletionRemovesPendingCancelWithCustomActivityID(t *testing.T) {
	t.Parallel()
	activityID := "custom-activity-id"
	attributes := &commandpb.ScheduleActivityTaskCommandAttributes{
		ActivityId: activityID,
	}
	h := newCommandsHelper()
	h.setCurrentWorkflowTaskStartedEventID(3)

	// Schedule the activity in one workflow task.
	scheduleID := h.getNextID()
	d := h.scheduleActivityTask(scheduleID, attributes, nil, nil)
	require.Len(t, h.getCommands(true), 1)
	h.handleActivityTaskScheduled(activityID, scheduleID, attributes.GetActivityType().GetName())
	require.Equal(t, commandStateInitiated, d.getState())

	// Queue cancellation, then resolve the activity before the next workflow task starts.
	h.requestCancelActivityTask(activityID)
	h.handleActivityTaskClosed(activityID, scheduleID)

	require.Empty(t, h.getCommands(false))
}

func Test_ActivityStateMachine_CancelInitiated_After_CanceledBeforeSent(t *testing.T) {
	t.Parallel()
	activityID := "test-activity-1"
	attributes := &commandpb.ScheduleActivityTaskCommandAttributes{
		ActivityId: activityID,
	}
	h := newCommandsHelper()
	h.setCurrentWorkflowTaskStartedEventID(3)

	// schedule activity
	scheduleID := h.getNextID()
	d := h.scheduleActivityTask(scheduleID, attributes, nil, nil)
	require.Equal(t, commandStateCreated, d.getState())

	// cancel activity before sent
	h.requestCancelActivityTask(activityID)
	require.Equal(t, commandStateCanceledBeforeSent, d.getState())
	commands := h.getCommands(true)
	require.Equal(t, 2, len(commands))
	require.Equal(t, enumspb.COMMAND_TYPE_SCHEDULE_ACTIVITY_TASK, commands[0].GetCommandType())
	require.Equal(t, enumspb.COMMAND_TYPE_REQUEST_CANCEL_ACTIVITY_TASK, commands[1].GetCommandType())

	// Activity initiated
	h.handleActivityTaskScheduled(activityID, scheduleID, attributes.GetActivityType().GetName())
	require.Equal(t, commandStateCanceledAfterInitiated, d.getState())
	// no commands fetched though!

	// Cancel requested event comes in
	h.handleActivityTaskCancelRequested(scheduleID)
	require.Equal(t, commandStateCanceledAfterInitiated, d.getState())

	// activity completed after cancel
	h.handleActivityTaskClosed(activityID, scheduleID)
	require.Equal(t, commandStateCompleted, d.getState())
	require.Equal(t, 0, len(h.getCommands(false)))
}

func Test_ActivityStateMachine_PanicInvalidStateTransition(t *testing.T) {
	t.Parallel()
	activityID := "test-activity-1"
	attributes := &commandpb.ScheduleActivityTaskCommandAttributes{
		ActivityId: activityID,
	}
	h := newCommandsHelper()
	h.setCurrentWorkflowTaskStartedEventID(3)

	// schedule activity
	scheduleID := h.getNextID()
	h.scheduleActivityTask(scheduleID, attributes, nil, nil)

	// verify that using invalid activity id will panic
	err := runAndCatchPanic(func() {
		h.handleActivityTaskClosed("invalid-activity-id", scheduleID)
	})
	require.NotNil(t, err)

	// send schedule command
	h.getCommands(true)
	// activity scheduled
	h.handleActivityTaskScheduled(activityID, scheduleID, attributes.GetActivityType().GetName())

	// now simulate activity canceled, which is invalid transition
	err = runAndCatchPanic(func() {
		h.handleActivityTaskCanceled(activityID, scheduleID)
	})
	require.NotNil(t, err)
}

func Test_ChildWorkflowStateMachine_Basic(t *testing.T) {
	t.Parallel()
	workflowID := "test-child-workflow-1"
	attributes := &commandpb.StartChildWorkflowExecutionCommandAttributes{
		WorkflowId: workflowID,
	}
	h := newCommandsHelper()

	// start child workflow
	d, err := h.startChildWorkflowExecution(attributes, nil, nil)
	require.NoError(t, err)
	require.Equal(t, commandStateCreated, d.getState())

	// send command
	commands := h.getCommands(true)
	require.Equal(t, commandStateCommandSent, d.getState())
	require.Equal(t, 1, len(commands))
	require.Equal(t, enumspb.COMMAND_TYPE_START_CHILD_WORKFLOW_EXECUTION, commands[0].GetCommandType())

	// child workflow initiated
	h.handleStartChildWorkflowExecutionInitiated(workflowID)
	require.Equal(t, commandStateInitiated, d.getState())
	require.Equal(t, 0, len(h.getCommands(true)))

	// child workflow started
	h.handleChildWorkflowExecutionStarted(workflowID)
	require.Equal(t, commandStateStarted, d.getState())
	require.Equal(t, 0, len(h.getCommands(true)))

	// child workflow completed
	h.handleChildWorkflowExecutionClosed(workflowID)
	require.Equal(t, commandStateCompleted, d.getState())
	require.Equal(t, 0, len(h.getCommands(true)))
}

func Test_ChildWorkflowStateMachine_CancelSucceed(t *testing.T) {
	t.Parallel()
	namespace := "test-namespace"
	workflowID := "test-child-workflow"
	runID := ""
	cancellationID := ""
	initiatedEventID := int64(28)
	attributes := &commandpb.StartChildWorkflowExecutionCommandAttributes{
		WorkflowId: workflowID,
	}
	h := newCommandsHelper()

	// start child workflow
	d, err := h.startChildWorkflowExecution(attributes, nil, nil)
	require.NoError(t, err)
	// send command
	_ = h.getCommands(true)
	// child workflow initiated
	h.handleStartChildWorkflowExecutionInitiated(workflowID)
	// child workflow started
	h.handleChildWorkflowExecutionStarted(workflowID)

	// cancel child workflow
	h.requestCancelExternalWorkflowExecution(namespace, workflowID, runID, cancellationID, true, "", nil)
	require.Equal(t, commandStateCanceledAfterStarted, d.getState())

	// send cancel request
	commands := h.getCommands(true)
	require.Equal(t, commandStateCancellationCommandSent, d.getState())
	require.Equal(t, 1, len(commands))
	require.Equal(t, enumspb.COMMAND_TYPE_REQUEST_CANCEL_EXTERNAL_WORKFLOW_EXECUTION, commands[0].GetCommandType())

	// cancel request initiated
	h.handleRequestCancelExternalWorkflowExecutionInitiated(initiatedEventID, workflowID, cancellationID)
	require.Equal(t, commandStateCancellationCommandSent, d.getState())

	// cancel request accepted
	h.handleExternalWorkflowExecutionCancelRequested(initiatedEventID, workflowID)
	require.Equal(t, commandStateCancellationCommandAccepted, d.getState())

	// child workflow canceled
	h.handleChildWorkflowExecutionCanceled(workflowID)
	require.Equal(t, commandStateCompleted, d.getState())
}

func Test_ChildWorkflowStateMachine_CancelReason(t *testing.T) {
	t.Parallel()
	for _, state := range []commandState{
		commandStateCreated, commandStateInitiated, commandStateStarted,
	} {
		for _, reason := range []string{"", "child no longer needed"} {
			t.Run(fmt.Sprintf("%s/reason=%q", state, reason), func(t *testing.T) {
				h := newCommandsHelper()
				const namespace, workflowID = "test-namespace", "test-child-workflow"
				d, err := h.startChildWorkflowExecution(&commandpb.StartChildWorkflowExecutionCommandAttributes{
					Namespace:  namespace, //lint:ignore SA1019 deprecated namespace field
					WorkflowId: workflowID,
				}, nil, nil)
				require.NoError(t, err)
				if state != commandStateCreated {
					h.getCommands(true)
				}
				if state == commandStateInitiated || state == commandStateStarted {
					h.handleStartChildWorkflowExecutionInitiated(workflowID)
				}
				if state == commandStateStarted {
					h.handleChildWorkflowExecutionStarted(workflowID)
				}

				h.requestCancelExternalWorkflowExecution(namespace, workflowID, "", "", true, reason, nil)
				if state == commandStateCreated {
					require.Equal(t, commandStateCanceledBeforeSent, d.getState())
					require.Empty(t, h.getCommands(true))
					return
				}
				if state != commandStateStarted {
					require.Empty(t, h.getCommands(false))
					h.handleChildWorkflowExecutionStarted(workflowID)
				}
				commands := h.getCommands(true)
				require.Len(t, commands, 1)
				require.Equal(t, enumspb.COMMAND_TYPE_REQUEST_CANCEL_EXTERNAL_WORKFLOW_EXECUTION, commands[0].GetCommandType())
				require.Equal(t, &commandpb.RequestCancelExternalWorkflowExecutionCommandAttributes{
					Namespace:         namespace, //lint:ignore SA1019 deprecated namespace field
					WorkflowId:        workflowID,
					ChildWorkflowOnly: true,
					Reason:            reason,
				}, commands[0].GetRequestCancelExternalWorkflowExecutionCommandAttributes())
				h.requestCancelExternalWorkflowExecution(namespace, workflowID, "", "", true, "after command sent", nil)
				require.Empty(t, h.getCommands(true))
				h.handleRequestCancelExternalWorkflowExecutionInitiated(28, workflowID, "")
				h.handleExternalWorkflowExecutionCancelRequested(28, workflowID)
				require.Empty(t, h.getCommands(true))
			})
		}
	}
}

func Test_ChildWorkflowStateMachine_CancelReasonAfterFailure(t *testing.T) {
	t.Parallel()
	h := newCommandsHelper()
	const workflowID = "test-child-workflow"
	_, err := h.startChildWorkflowExecution(&commandpb.StartChildWorkflowExecutionCommandAttributes{
		WorkflowId: workflowID,
	}, nil, nil)
	require.NoError(t, err)
	h.getCommands(true)
	h.handleStartChildWorkflowExecutionInitiated(workflowID)
	h.handleChildWorkflowExecutionStarted(workflowID)
	h.requestCancelExternalWorkflowExecution("", workflowID, "", "", true, "original reason", nil)
	h.getCommands(true)
	h.handleRequestCancelExternalWorkflowExecutionInitiated(28, workflowID, "")
	h.handleRequestCancelExternalWorkflowExecutionFailed(28, workflowID)

	h.requestCancelExternalWorkflowExecution("", workflowID, "", "", true, "replacement reason", nil)
	commands := h.getCommands(true)
	require.Len(t, commands, 1)
	require.Equal(t, "original reason", commands[0].GetRequestCancelExternalWorkflowExecutionCommandAttributes().GetReason())
}

func Test_ChildWorkflowStateMachine_InvalidStates(t *testing.T) {
	t.Parallel()
	namespace := "test-namespace"
	workflowID := "test-workflow-id"
	runID := ""
	attributes := &commandpb.StartChildWorkflowExecutionCommandAttributes{
		WorkflowId: workflowID,
	}
	cancellationID := ""
	initiatedEventID := int64(28)
	h := newCommandsHelper()

	// start child workflow
	d, err := h.startChildWorkflowExecution(attributes, nil, nil)
	require.NoError(t, err)
	require.Equal(t, commandStateCreated, d.getState())

	// invalid: start child workflow failed before command was sent
	err = runAndCatchPanic(func() {
		h.handleStartChildWorkflowExecutionFailed(workflowID)
	})
	require.NotNil(t, err)

	// send command
	commands := h.getCommands(true)
	require.Equal(t, commandStateCommandSent, d.getState())
	require.Equal(t, 1, len(commands))

	// invalid: child workflow completed before it was initiated
	err = runAndCatchPanic(func() {
		h.handleChildWorkflowExecutionClosed(workflowID)
	})
	require.NotNil(t, err)

	// child workflow initiated
	h.handleStartChildWorkflowExecutionInitiated(workflowID)
	require.Equal(t, commandStateInitiated, d.getState())

	h.handleChildWorkflowExecutionStarted(workflowID)
	require.Equal(t, commandStateStarted, d.getState())
	// invalid: cancel child workflow failed before cancel request
	err = runAndCatchPanic(func() {
		h.handleRequestCancelExternalWorkflowExecutionFailed(initiatedEventID, workflowID)
	})
	require.NotNil(t, err)

	// cancel child workflow after child workflow is started
	h.requestCancelExternalWorkflowExecution(namespace, workflowID, runID, cancellationID, true, "", nil)
	require.Equal(t, commandStateCanceledAfterStarted, d.getState())

	// send cancel request
	commands = h.getCommands(true)
	require.Equal(t, commandStateCancellationCommandSent, d.getState())
	require.Equal(t, 1, len(commands))
	require.Equal(t, enumspb.COMMAND_TYPE_REQUEST_CANCEL_EXTERNAL_WORKFLOW_EXECUTION, commands[0].GetCommandType())

	// cancel request initiated
	h.handleRequestCancelExternalWorkflowExecutionInitiated(initiatedEventID, workflowID, cancellationID)
	require.Equal(t, commandStateCancellationCommandSent, d.getState())

	// invalid: child workflow initiated again
	err = runAndCatchPanic(func() {
		h.handleStartChildWorkflowExecutionInitiated(workflowID)
	})
	require.NotNil(t, err)

	// child workflow completed
	h.handleChildWorkflowExecutionClosed(workflowID)
	require.Equal(t, commandStateCompletedAfterCancellationCommandSent, d.getState())

	// invalid: child workflow canceled after it was completed
	err = runAndCatchPanic(func() {
		h.handleChildWorkflowExecutionCanceled(workflowID)
	})
	require.NotNil(t, err)
}

func Test_ChildWorkflow_UnusualCancelationOrdering(t *testing.T) {
	t.Parallel()
	namespace := "test-namespace"
	workflowID := "test-workflow-id"
	runID := ""
	attributes := &commandpb.StartChildWorkflowExecutionCommandAttributes{
		WorkflowId: workflowID,
	}
	cancellationID := ""
	initiatedEventID := int64(28)
	h := newCommandsHelper()

	// start child workflow
	_, err := h.startChildWorkflowExecution(attributes, nil, nil)
	require.NoError(t, err)
	// send command
	h.getCommands(true)
	// child workflow initiated
	h.handleStartChildWorkflowExecutionInitiated(workflowID)
	h.handleChildWorkflowExecutionStarted(workflowID)
	// cancel child workflow after child workflow is started
	h.requestCancelExternalWorkflowExecution(namespace, workflowID, runID, cancellationID, true, "", nil)
	// send cancel request
	h.getCommands(true)
	h.handleRequestCancelExternalWorkflowExecutionInitiated(initiatedEventID, workflowID, cancellationID)
	// Now, the unusual part. The cancellation happens before we get the external cancel request
	h.handleChildWorkflowExecutionCanceled(workflowID)
	// Oh no, server took a bit.
	err = runAndCatchPanic(func() {
		h.handleExternalWorkflowExecutionCancelRequested(initiatedEventID, workflowID)
	})
	require.Nil(t, err)
}

func Test_ChildWorkflowStateMachine_CancelFailed(t *testing.T) {
	t.Parallel()
	namespace := "test-namespace"
	workflowID := "test-workflow-id"
	runID := ""
	attributes := &commandpb.StartChildWorkflowExecutionCommandAttributes{
		WorkflowId: workflowID,
	}
	cancellationID := ""
	initiatedEventID := int64(28)
	h := newCommandsHelper()

	// start child workflow
	d, err := h.startChildWorkflowExecution(attributes, nil, nil)
	require.NoError(t, err)
	// send command
	h.getCommands(true)
	// child workflow initiated
	h.handleStartChildWorkflowExecutionInitiated(workflowID)
	// child workflow started
	h.handleChildWorkflowExecutionStarted(workflowID)
	// cancel child workflow
	h.requestCancelExternalWorkflowExecution(namespace, workflowID, runID, cancellationID, true, "", nil)
	// send cancel request
	h.getCommands(true)
	// cancel request initiated
	h.handleRequestCancelExternalWorkflowExecutionInitiated(initiatedEventID, workflowID, cancellationID)

	// cancel request failed
	h.handleRequestCancelExternalWorkflowExecutionFailed(initiatedEventID, workflowID)
	require.Equal(t, commandStateStarted, d.getState())

	// child workflow completed
	h.handleChildWorkflowExecutionClosed(workflowID)
	require.Equal(t, commandStateCompleted, d.getState())
}

func Test_MarkerStateMachine(t *testing.T) {
	t.Parallel()
	h := newCommandsHelper()

	// record marker for side effect
	d := h.recordSideEffectMarker(1, nil, converter.GetDefaultDataConverter(), nil, nil)
	require.Equal(t, commandStateCreated, d.getState())

	// send commands
	commands := h.getCommands(true)
	require.Equal(t, commandStateCompleted, d.getState())
	require.Equal(t, 1, len(commands))
	require.Equal(t, enumspb.COMMAND_TYPE_RECORD_MARKER, commands[0].GetCommandType())
}

func Test_UpsertSearchAttributesCommandStateMachine(t *testing.T) {
	t.Parallel()
	h := newCommandsHelper()

	attr := &commonpb.SearchAttributes{}
	d := h.upsertSearchAttributes("1", attr, nil)
	require.Equal(t, commandStateCreated, d.getState())

	commands := h.getCommands(true)
	require.Equal(t, commandStateCompleted, d.getState())
	require.Equal(t, 1, len(commands))
	require.Equal(t, enumspb.COMMAND_TYPE_UPSERT_WORKFLOW_SEARCH_ATTRIBUTES, commands[0].GetCommandType())
}

func Test_ModifyPropertiesCommandStateMachine(t *testing.T) {
	t.Parallel()
	h := newCommandsHelper()

	memo := &commonpb.Memo{}
	d := h.modifyProperties("1", memo, nil)
	require.Equal(t, commandStateCreated, d.getState())

	commands := h.getCommands(true)
	require.Equal(t, commandStateCompleted, d.getState())
	require.Equal(t, 1, len(commands))
	require.Equal(t, enumspb.COMMAND_TYPE_MODIFY_WORKFLOW_PROPERTIES, commands[0].GetCommandType())
}

func Test_CancelExternalWorkflowStateMachine_Succeed(t *testing.T) {
	t.Parallel()
	namespace := "test-namespace"
	workflowID := "test-workflow-id"
	runID := "test-run-id"
	cancellationID := "1"
	initiatedEventID := int64(28)
	h := newCommandsHelper()

	// request cancel external workflow
	command := h.requestCancelExternalWorkflowExecution(namespace, workflowID, runID, cancellationID, false, "", nil)
	require.False(t, command.isDone())
	d := h.getCommand(makeCommandID(commandTypeCancellation, cancellationID))
	require.Equal(t, commandStateCreated, d.getState())

	// send commands
	commands := h.getCommands(true)
	require.Equal(t, 1, len(commands))
	require.Equal(t, enumspb.COMMAND_TYPE_REQUEST_CANCEL_EXTERNAL_WORKFLOW_EXECUTION, commands[0].GetCommandType())
	require.Equal(
		t,
		&commandpb.RequestCancelExternalWorkflowExecutionCommandAttributes{
			//lint:ignore SA1019 verify legacy command compatibility fields
			Namespace:  namespace,
			WorkflowId: workflowID,
			RunId:      runID,
			//lint:ignore SA1019 verify legacy command compatibility fields
			Control:           cancellationID,
			ChildWorkflowOnly: false,
		},
		commands[0].GetRequestCancelExternalWorkflowExecutionCommandAttributes(),
	)

	// cancel request initiated
	h.handleRequestCancelExternalWorkflowExecutionInitiated(initiatedEventID, workflowID, cancellationID)
	require.Equal(t, commandStateInitiated, d.getState())

	// cancel requested
	h.handleExternalWorkflowExecutionCancelRequested(initiatedEventID, workflowID)
	require.Equal(t, commandStateCompleted, d.getState())

	// mark the cancel request failed now will make it invalid state transition
	err := runAndCatchPanic(func() {
		h.handleRequestCancelExternalWorkflowExecutionFailed(initiatedEventID, workflowID)
	})
	require.NotNil(t, err)
}

func Test_CancelExternalWorkflowStateMachine_Failed(t *testing.T) {
	t.Parallel()
	namespace := "test-namespace"
	workflowID := "test-workflow-id"
	runID := "test-run-id"
	cancellationID := "2"
	initiatedEventID := int64(28)
	h := newCommandsHelper()

	// request cancel external workflow
	command := h.requestCancelExternalWorkflowExecution(namespace, workflowID, runID, cancellationID, false, "", nil)
	require.False(t, command.isDone())
	d := h.getCommand(makeCommandID(commandTypeCancellation, cancellationID))
	require.Equal(t, commandStateCreated, d.getState())

	// send commands
	commands := h.getCommands(true)
	require.Equal(t, 1, len(commands))
	require.Equal(t, enumspb.COMMAND_TYPE_REQUEST_CANCEL_EXTERNAL_WORKFLOW_EXECUTION, commands[0].GetCommandType())
	require.Equal(
		t,
		&commandpb.RequestCancelExternalWorkflowExecutionCommandAttributes{
			//lint:ignore SA1019 verify legacy command compatibility fields
			Namespace:  namespace,
			WorkflowId: workflowID,
			RunId:      runID,
			//lint:ignore SA1019 verify legacy command compatibility fields
			Control:           cancellationID,
			ChildWorkflowOnly: false,
		},
		commands[0].GetRequestCancelExternalWorkflowExecutionCommandAttributes(),
	)

	// cancel request initiated
	h.handleRequestCancelExternalWorkflowExecutionInitiated(initiatedEventID, workflowID, cancellationID)
	require.Equal(t, commandStateInitiated, d.getState())

	// cancel request failed
	h.handleRequestCancelExternalWorkflowExecutionFailed(initiatedEventID, workflowID)
	require.Equal(t, commandStateCompleted, d.getState())

	// mark the cancel request succeed now will make it invalid state transition
	err := runAndCatchPanic(func() {
		h.handleExternalWorkflowExecutionCancelRequested(initiatedEventID, workflowID)
	})
	require.NotNil(t, err)
}

// Test_ActivityStateMachine_CancelInitiated_WhileInInitiatedState is a regression test for
// https://github.com/temporalio/sdk-go/issues/2206
//
// When a session workflow's creation activity receives an ActivityTaskCancelRequested event
// during replay while its state machine is still in "Initiated" state (before the workflow
// code has re-executed CompleteSession to transition to CancellationCommandSent), the
// handleCancelInitiatedEvent call causes an NDE.
func Test_ActivityStateMachine_CancelInitiated_WhileInInitiatedState(t *testing.T) {
	t.Parallel()
	activityID := "test-activity-1"
	attributes := &commandpb.ScheduleActivityTaskCommandAttributes{
		ActivityId: activityID,
	}
	h := newCommandsHelper()
	h.setCurrentWorkflowTaskStartedEventID(3)

	// schedule activity
	scheduleID := h.getNextID()
	d := h.scheduleActivityTask(scheduleID, attributes, nil, nil)
	require.Equal(t, commandStateCreated, d.getState())

	// send schedule command
	commands := h.getCommands(true)
	require.Equal(t, commandStateCommandSent, d.getState())
	require.Equal(t, 1, len(commands))

	// activity scheduled (server confirms)
	h.handleActivityTaskScheduled(activityID, scheduleID, attributes.GetActivityType().GetName())
	require.Equal(t, commandStateInitiated, d.getState())

	// During replay, an ActivityTaskCancelRequested event can arrive while the
	// state machine is still in Initiated state. This happens when the cancel
	// command was sent in a previous workflow task but during replay the workflow
	// code hasn't re-executed the cancel yet.
	err := runAndCatchPanic(func() {
		h.handleActivityTaskCancelRequested(scheduleID)
	})
	require.NoError(t, err)
	require.Equal(t, commandStateCanceledAfterInitiated, d.getState())
}

func runAndCatchPanic(f func()) (err error) {
	// panic handler
	defer func() {
		if p := recover(); p != nil {
			topLine := "runAndCatchPanic [panic]:"
			st := getStackTraceRaw(topLine, 7, 0)
			err = newPanicError(p, st) // Fail command on panic
		}
	}()

	f()
	return nil
}
