package internal

// Workflow-side command surface for sync replication (surface-wf): local activities, continue-as-new and the
// type-level default. Each option only adds a header to a command the workflow already issues, so the replay tests
// below replay histories recorded WITHOUT replication using code WITH replication (and vice versa) and require no
// non-determinism error.

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
	commonpb "go.temporal.io/api/common/v1"
	enumspb "go.temporal.io/api/enums/v1"
	historypb "go.temporal.io/api/history/v1"
	"go.temporal.io/api/serviceerror"
	taskqueuepb "go.temporal.io/api/taskqueue/v1"
	"go.temporal.io/api/workflowservice/v1"

	"go.temporal.io/sdk/converter"
)

func processTaskWithOptions(t *testing.T, wfName string, wf interface{}, opts RegisterWorkflowOptions, events []*historypb.HistoryEvent, prevStarted int64) (*workflowservice.RespondWorkflowTaskCompletedRequest, error) {
	t.Helper()
	return processTaskWithRegistry(t, wfName, wf, opts, events, prevStarted, nil)
}

func processTaskWithRegistry(t *testing.T, wfName string, wf interface{}, opts RegisterWorkflowOptions, events []*historypb.HistoryEvent, prevStarted int64, setup func(*registry)) (*workflowservice.RespondWorkflowTaskCompletedRequest, error) {
	t.Helper()
	r := newRegistry()
	opts.Name = wfName
	r.RegisterWorkflowWithOptions(wf, opts)
	if setup != nil {
		setup(r)
	}
	params := replWorkerParams(t)
	handler := newWorkflowTaskHandler(params, nil, r)
	task := &workflowservice.PollWorkflowTaskQueueResponse{
		PreviousStartedEventId: prevStarted,
		WorkflowType:           &commonpb.WorkflowType{Name: wfName},
		History:                &historypb.History{Events: events},
		WorkflowExecution:      &commonpb.WorkflowExecution{WorkflowId: "wf-surface", RunId: "run-surface"},
	}
	wft := workflowTask{task: task}
	wfctx, err := handler.GetOrCreateWorkflowContext(task, nil)
	require.NoError(t, err)
	req, err := handler.ProcessWorkflowTask(&wft, wfctx, nil)
	wfctx.Unlock(err)
	params.cache.getWorkflowCache().Delete(task.WorkflowExecution.RunId)
	if err != nil {
		return nil, err
	}
	resp, ok := req.rawRequest.(*workflowservice.RespondWorkflowTaskCompletedRequest)
	if !ok {
		failed, _ := req.rawRequest.(*workflowservice.RespondWorkflowTaskFailedRequest)
		require.FailNow(t, "workflow task failed: "+failed.GetFailure().GetMessage())
	}
	return resp, nil
}

// ---------------------------------------------------------------- local activity

func TestReplication_LocalActivityMarkerCommandCarriesHeader(t *testing.T) {
	h := newCommandsHelper()
	h.setCurrentWorkflowTaskStartedEventID(3)
	hdr, err := withReplicationHeader(nil, &ReplicationOptions{OnUnavailable: ReplicationAsync, Timeout: time.Second, FailDispatchAfter: time.Minute})
	require.NoError(t, err)
	m := h.recordLocalActivityMarker("1", map[string]*commonpb.Payloads{}, nil, nil, hdr)
	attr := m.getCommand().GetRecordMarkerCommandAttributes()
	require.Equal(t, localActivityMarkerName, attr.MarkerName)
	require.JSONEq(t, `{"mode":"sync","onUnavailable":"async","timeoutMs":1000}`, string(attr.Header.Fields[ReplicationHeaderKey].Data),
		"start-style encoding: FailDispatchAfter is ignored for local activities")

	h2 := newCommandsHelper()
	h2.setCurrentWorkflowTaskStartedEventID(3)
	plain := h2.recordLocalActivityMarker("1", map[string]*commonpb.Payloads{}, nil, nil, nil)
	require.Nil(t, plain.getCommand().GetRecordMarkerCommandAttributes().Header, "no replication: no header (byte-identical command)")
}

func laMarkerHistory(t *testing.T, header *commonpb.Header) []*historypb.HistoryEvent {
	return laMarkerHistoryOf(t, header, "LAct")
}

func laMarkerHistoryOf(t *testing.T, header *commonpb.Header, activityType string) []*historypb.HistoryEvent {
	dc := converter.GetDefaultDataConverter()
	md, err := dc.ToPayloads(localActivityMarkerData{ActivityID: "1", ActivityType: activityType, ReplayTime: time.Now()})
	require.NoError(t, err)
	res, err := dc.ToPayloads("la-result")
	require.NoError(t, err)
	ev := replStartedEvents()
	return append(ev,
		createTestEventWorkflowTaskCompleted(4, &historypb.WorkflowTaskCompletedEventAttributes{ScheduledEventId: 2}),
		createTestEventMarkerRecorded(5, &historypb.MarkerRecordedEventAttributes{
			MarkerName: localActivityMarkerName, WorkflowTaskCompletedEventId: 4, Header: header,
			Details: map[string]*commonpb.Payloads{localActivityMarkerDataName: md, localActivityResultName: res},
		}),
		createTestEventWorkflowTaskScheduled(6, &historypb.WorkflowTaskScheduledEventAttributes{TaskQueue: &taskqueuepb.TaskQueue{Name: replTQ}}),
		createTestEventWorkflowTaskStarted(7),
	)
}

func laWf(repl *ReplicationOptions) func(ctx Context) (string, error) {
	return func(ctx Context) (string, error) {
		if repl != nil {
			ctx = WithReplication(ctx, *repl)
		}
		lctx := WithLocalActivityOptions(ctx, LocalActivityOptions{StartToCloseTimeout: time.Second})
		var out string
		err := ExecuteLocalActivity(lctx, "LAct").Get(ctx, &out)
		return out, err
	}
}

// Replay a local activity marker recorded WITHOUT replication using code that now asks for replication (explicit or
// context default), and the reverse: no non-determinism, same completion.
func TestReplication_LocalActivityReplayToggleIsDeterministic(t *testing.T) {
	recordedHdr, err := withReplicationHeader(nil, &ReplicationOptions{})
	require.NoError(t, err)
	cases := []struct {
		name     string
		recorded *commonpb.Header
		repl     *ReplicationOptions
	}{
		{"recorded-plain/code-ctx-default", nil, &ReplicationOptions{OnUnavailable: ReplicationAsync}},
		{"recorded-replicated/code-plain", recordedHdr, nil},
		{"recorded-replicated/code-replicated", recordedHdr, &ReplicationOptions{}},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			resp, err := processTaskWithRegistry(t, "LAWf", laWf(c.repl), RegisterWorkflowOptions{}, laMarkerHistory(t, c.recorded), 3,
				func(r *registry) {
					r.RegisterActivityWithOptions(func(context.Context) (string, error) { return "unused", nil }, RegisterActivityOptions{Name: "LAct"})
				})
			require.NoError(t, err)
			// No non-determinism: the workflow completes with the recorded result (the replayed marker command may be
			// echoed by this single-task harness; it is matched by marker name only, never by header).
			last := resp.Commands[len(resp.Commands)-1]
			for _, c := range resp.Commands[:len(resp.Commands)-1] {
				require.Equal(t, enumspb.COMMAND_TYPE_RECORD_MARKER, c.GetCommandType())
			}
			done := last.GetCompleteWorkflowExecutionCommandAttributes()
			require.NotNil(t, done, "%v", resp.Commands)
			var out string
			require.NoError(t, converter.GetDefaultDataConverter().FromPayloads(done.Result, &out))
			require.Equal(t, "la-result", out)
		})
	}
}

// Negative control: the harness detects a real non-determinism (a different local activity type in the marker).
func TestReplication_LocalActivityReplayMismatchIsDetected(t *testing.T) {
	_, err := processTaskWithRegistry(t, "LAWf", laWf(&ReplicationOptions{}), RegisterWorkflowOptions{}, laMarkerHistoryOf(t, nil, "OtherAct"), 3,
		func(r *registry) {
			r.RegisterActivityWithOptions(func(context.Context) (string, error) { return "unused", nil }, RegisterActivityOptions{Name: "LAct"})
		})
	require.Error(t, err)
}

func TestReplication_TestWorkflowEnvironmentLocalActivityReplicated(t *testing.T) {
	var s WorkflowTestSuite
	env := s.NewTestWorkflowEnvironment()
	wf := func(ctx Context) (string, error) {
		lctx := WithLocalActivityOptions(WithReplication(ctx, ReplicationOptions{}), LocalActivityOptions{StartToCloseTimeout: time.Second})
		var out string
		err := ExecuteLocalActivity(lctx, func(context.Context) (string, error) { return "ran", nil }).Get(ctx, &out)
		return out, err
	}
	env.RegisterWorkflowWithOptions(wf, RegisterWorkflowOptions{Name: "LAReplWf"})
	env.ExecuteWorkflow("LAReplWf")
	require.True(t, env.IsWorkflowCompleted())
	require.NoError(t, env.GetWorkflowError())
	var out string
	require.NoError(t, env.GetWorkflowResult(&out))
	require.Equal(t, "ran", out)
}

func TestReplication_LocalActivityInvalidOptionsFailTheFuture(t *testing.T) {
	var s WorkflowTestSuite
	env := s.NewTestWorkflowEnvironment()
	wf := func(ctx Context) error {
		lctx := WithLocalActivityOptions(WithReplication(ctx, ReplicationOptions{Timeout: -1}), LocalActivityOptions{StartToCloseTimeout: time.Second})
		return ExecuteLocalActivity(lctx, func(context.Context) error { return nil }).Get(ctx, nil)
	}
	env.RegisterWorkflowWithOptions(wf, RegisterWorkflowOptions{Name: "LABadWf"})
	env.ExecuteWorkflow("LABadWf")
	require.ErrorContains(t, env.GetWorkflowError(), "Timeout must not be negative")
}

// ---------------------------------------------------------------- continue-as-new

func canWf(opts *ContinueAsNewErrorOptions, ctxDefault *ReplicationOptions) func(ctx Context) error {
	return func(ctx Context) error {
		if ctxDefault != nil {
			ctx = WithReplication(ctx, *ctxDefault)
		}
		if opts != nil {
			return NewContinueAsNewErrorWithOptions(ctx, *opts, "CANWf")
		}
		return NewContinueAsNewError(ctx, "CANWf")
	}
}

func TestReplication_ContinueAsNewHeader(t *testing.T) {
	async := &ReplicationOptions{OnUnavailable: ReplicationAsync, Timeout: 4 * time.Second, FailDispatchAfter: time.Second}
	cases := []struct {
		name       string
		opts       *ContinueAsNewErrorOptions
		ctxDefault *ReplicationOptions
		want       *ReplicationOptions
	}{
		{"none", nil, nil, nil},
		{"options-without-replication", &ContinueAsNewErrorOptions{}, nil, nil},
		{"explicit", &ContinueAsNewErrorOptions{Replication: async}, nil, &ReplicationOptions{OnUnavailable: ReplicationAsync, Timeout: 4 * time.Second}},
		{"ctx-default", nil, &ReplicationOptions{}, &ReplicationOptions{}},
		{"explicit-wins", &ContinueAsNewErrorOptions{Replication: async}, &ReplicationOptions{}, &ReplicationOptions{OnUnavailable: ReplicationAsync, Timeout: 4 * time.Second}},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			resp, err := processTask(t, "CANWf", canWf(c.opts, c.ctxDefault), replStartedEvents(), 0)
			require.NoError(t, err)
			require.Len(t, resp.Commands, 1)
			attr := resp.Commands[0].GetContinueAsNewWorkflowExecutionCommandAttributes()
			require.NotNil(t, attr)
			require.Equal(t, c.want, decodeCmdReplication(t, attr.Header))
		})
	}
}

func TestReplication_ContinueAsNewInvalidOptions(t *testing.T) {
	wf := func(ctx Context) error {
		err := NewContinueAsNewErrorWithOptions(ctx, ContinueAsNewErrorOptions{Replication: &ReplicationOptions{OnUnavailable: 7}}, "CANBadWf")
		if _, ok := err.(*ContinueAsNewError); ok {
			return errors.New("expected a validation error")
		}
		return err
	}
	resp, err := processTask(t, "CANBadWf", wf, replStartedEvents(), 0)
	require.NoError(t, err)
	require.Equal(t, enumspb.COMMAND_TYPE_FAIL_WORKFLOW_EXECUTION, resp.Commands[0].GetCommandType())
	require.Contains(t, resp.Commands[0].GetFailWorkflowExecutionCommandAttributes().Failure.Message, "invalid ReplicationOptions.OnUnavailable")
}

// ---------------------------------------------------------------- type-level default

func typeDefaultWf(ctx Context) error {
	act := WithActivityOptions(ctx, ActivityOptions{StartToCloseTimeout: time.Minute})
	ExecuteActivity(act, "Charge")
	explicit := WithActivityOptions(ctx, ActivityOptions{StartToCloseTimeout: time.Minute, Replication: &ReplicationOptions{OnUnavailable: ReplicationAsync}})
	ExecuteActivity(explicit, "Explicit")
	ExecuteChildWorkflow(WithChildWorkflowOptions(ctx, ChildWorkflowOptions{WorkflowID: "c"}), "ChildWf")
	SignalExternalWorkflow(ctx, "other", "", "sig", nil)
	return nil
}

func TestReplication_TypeLevelDefault(t *testing.T) {
	def := &ReplicationOptions{OnUnavailable: ReplicationFail, Timeout: 3 * time.Second}
	resp, err := processTaskWithOptions(t, "TypeWf", typeDefaultWf, RegisterWorkflowOptions{Replication: def}, replStartedEvents(), 0)
	require.NoError(t, err)
	require.Len(t, resp.Commands, 5) // 2 activities, child, signal external, completion
	require.Equal(t, def, decodeCmdReplication(t, resp.Commands[0].GetScheduleActivityTaskCommandAttributes().Header))
	require.Equal(t, &ReplicationOptions{OnUnavailable: ReplicationAsync}, decodeCmdReplication(t, resp.Commands[1].GetScheduleActivityTaskCommandAttributes().Header), "explicit wins")
	require.Equal(t, def, decodeCmdReplication(t, resp.Commands[2].GetStartChildWorkflowExecutionCommandAttributes().Header))
	require.Equal(t, def, decodeCmdReplication(t, resp.Commands[3].GetSignalExternalWorkflowExecutionCommandAttributes().Header))

	// Control: the same workflow registered without the default issues the same commands without headers.
	plain, err := processTaskWithOptions(t, "TypeWf", typeDefaultWf, RegisterWorkflowOptions{}, replStartedEvents(), 0)
	require.NoError(t, err)
	require.Len(t, plain.Commands, 5)
	for i, c := range plain.Commands {
		require.Equal(t, resp.Commands[i].GetCommandType(), c.GetCommandType(), "same command sequence")
	}
	require.Nil(t, decodeCmdReplication(t, plain.Commands[0].GetScheduleActivityTaskCommandAttributes().Header))
}

// The type-level default reaches signal handlers (they run on the root context).
func TestReplication_TypeLevelDefaultReachesSignalHandler(t *testing.T) {
	wf := func(ctx Context) error {
		ch := GetSignalChannel(ctx, "go")
		ch.Receive(ctx, nil)
		ExecuteActivity(WithActivityOptions(ctx, ActivityOptions{StartToCloseTimeout: time.Minute}), "AfterSignal")
		return nil
	}
	ev := replStartedEvents()
	ev = append(ev[:2], createTestEventWorkflowExecutionSignaled(3, "go"),
		createTestEventWorkflowTaskStarted(4))
	resp, err := processTaskWithOptions(t, "SigWf", wf, RegisterWorkflowOptions{Replication: &ReplicationOptions{}}, ev, 0)
	require.NoError(t, err)
	require.Equal(t, &ReplicationOptions{}, decodeCmdReplication(t, resp.Commands[0].GetScheduleActivityTaskCommandAttributes().Header))
}

func TestReplication_TypeLevelDefaultInvalidPanicsAtRegistration(t *testing.T) {
	r := newRegistry()
	require.PanicsWithValue(t, `workflow "BadWf": RegisterWorkflowOptions.Replication: ReplicationOptions.Timeout must not be negative`, func() {
		r.RegisterWorkflowWithOptions(typeDefaultWf, RegisterWorkflowOptions{Name: "BadWf", Replication: &ReplicationOptions{Timeout: -1}})
	})
}

// Replay: activity history recorded without replication, replayed with the type-level default on: deterministic.
func TestReplication_TypeLevelDefaultReplayIsDeterministic(t *testing.T) {
	wf := func(ctx Context) error {
		return ExecuteActivity(WithActivityOptions(ctx, ActivityOptions{StartToCloseTimeout: time.Minute}), "Charge").Get(ctx, nil)
	}
	ev := replStartedEvents()
	ev = append(ev,
		createTestEventWorkflowTaskCompleted(4, &historypb.WorkflowTaskCompletedEventAttributes{ScheduledEventId: 2}),
		createTestEventActivityTaskScheduled(5, &historypb.ActivityTaskScheduledEventAttributes{
			ActivityId: "5", ActivityType: &commonpb.ActivityType{Name: "Charge"}, TaskQueue: &taskqueuepb.TaskQueue{Name: replTQ},
		}),
		createTestEventActivityTaskStarted(6, &historypb.ActivityTaskStartedEventAttributes{ScheduledEventId: 5}),
		createTestEventActivityTaskCompleted(7, &historypb.ActivityTaskCompletedEventAttributes{ScheduledEventId: 5, StartedEventId: 6}),
		createTestEventWorkflowTaskScheduled(8, &historypb.WorkflowTaskScheduledEventAttributes{TaskQueue: &taskqueuepb.TaskQueue{Name: replTQ}}),
		createTestEventWorkflowTaskStarted(9),
	)
	resp, err := processTaskWithOptions(t, "ReplayTypeWf", wf, RegisterWorkflowOptions{Replication: &ReplicationOptions{}}, ev, 3)
	require.NoError(t, err)
	require.Len(t, resp.Commands, 1)
	require.Equal(t, enumspb.COMMAND_TYPE_COMPLETE_WORKFLOW_EXECUTION, resp.Commands[0].GetCommandType())
}

// ---------------------------------------------------------------- SURF-W-AWAIT

func awaitAsyncWf(ctx Context) (string, error) {
	err := AwaitReplicated(ctx, ReplicationOptions{OnUnavailable: ReplicationAsync})
	if errors.Is(err, ErrAwaitReplicatedAsync) {
		return "rejected", nil
	}
	return "barrier", err
}

func TestAwaitReplicated_AsyncRejectedOnNewRuns(t *testing.T) {
	resp, err := processTask(t, "AwaitAsyncWf", awaitAsyncWf, replStartedEvents(), 0)
	require.NoError(t, err)
	require.Len(t, resp.Commands, 1)
	done := resp.Commands[0].GetCompleteWorkflowExecutionCommandAttributes()
	require.NotNil(t, done, "no barrier activity scheduled")
	var out string
	require.NoError(t, converter.GetDefaultDataConverter().FromPayloads(done.Result, &out))
	require.Equal(t, "rejected", out)
	require.Contains(t, resp.GetSdkMetadata().GetLangUsedFlags(), uint32(SDKFlagAwaitReplicatedRejectAsync), "flag recorded")
}

// A history recorded before the change (async barrier scheduled, no flag) still replays: the barrier is matched.
func TestAwaitReplicated_AsyncOldHistoryStillReplays(t *testing.T) {
	ev := barrierHistory(createTestEventActivityTaskCompleted(7, &historypb.ActivityTaskCompletedEventAttributes{ScheduledEventId: 5, StartedEventId: 6}))
	resp, err := processTask(t, "AwaitAsyncWf", awaitAsyncWf, ev, 3)
	require.NoError(t, err, "old async barrier history must replay")
	require.Len(t, resp.Commands, 1)
	var out string
	require.NoError(t, converter.GetDefaultDataConverter().FromPayloads(resp.Commands[0].GetCompleteWorkflowExecutionCommandAttributes().Result, &out))
	require.Equal(t, "barrier", out)
}

// SURF-W-PAUSEADMIT: a ReplicationBusy pre-commit rejection maps to ReplicationUnavailableError (not written); an
// unrelated ResourceExhausted is untouched.
func TestReplication_BusyMapsToUnavailable(t *testing.T) {
	busy := serviceerror.NewResourceExhausted(enumspb.RESOURCE_EXHAUSTED_CAUSE_BUSY_WORKFLOW, "ReplicationBusy: not admitted within its timeout")
	var ue *ReplicationUnavailableError
	require.ErrorAs(t, mapReplicationError(busy, "r"), &ue)
	var re *serviceerror.ResourceExhausted
	require.ErrorAs(t, ue, &re, "unwraps to the service error")
	other := serviceerror.NewResourceExhausted(enumspb.RESOURCE_EXHAUSTED_CAUSE_RPS_LIMIT, "rps")
	require.Same(t, other, mapReplicationError(other, "r"))
}
