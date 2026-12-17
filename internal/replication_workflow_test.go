package internal

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/stretchr/testify/require"
	commandpb "go.temporal.io/api/command/v1"
	commonpb "go.temporal.io/api/common/v1"
	enumspb "go.temporal.io/api/enums/v1"
	failurepb "go.temporal.io/api/failure/v1"
	historypb "go.temporal.io/api/history/v1"
	taskqueuepb "go.temporal.io/api/taskqueue/v1"
	"go.temporal.io/api/workflowservice/v1"

	"go.temporal.io/sdk/converter"
	"go.temporal.io/sdk/internal/common/metrics"
	ilog "go.temporal.io/sdk/internal/log"
)

// ---------------------------------------------------------------- command-level harness

const replTQ = "repl-tq"

func replWorkerParams(t *testing.T) workerExecutionParameters {
	return workerExecutionParameters{
		TaskQueue:        replTQ,
		Namespace:        testNamespace,
		Identity:         "repl-test",
		MetricsHandler:   metrics.NopHandler,
		Logger:           ilog.NewDefaultLogger(),
		FailureConverter: GetDefaultFailureConverter(),
		cache:            NewWorkerCache(),
		capabilities: &workflowservice.GetSystemInfoResponse_Capabilities{
			SignalAndQueryHeader: true, InternalErrorDifferentiation: true, ActivityFailureIncludeHeartbeat: true,
			EncodedFailureAttributes: true, SdkMetadata: true,
		},
	}
}

func replStartedEvents() []*historypb.HistoryEvent {
	return []*historypb.HistoryEvent{
		createTestEventWorkflowExecutionStarted(1, &historypb.WorkflowExecutionStartedEventAttributes{
			TaskQueue: &taskqueuepb.TaskQueue{Name: replTQ},
		}),
		createTestEventWorkflowTaskScheduled(2, &historypb.WorkflowTaskScheduledEventAttributes{TaskQueue: &taskqueuepb.TaskQueue{Name: replTQ}}),
		createTestEventWorkflowTaskStarted(3),
	}
}

// processTask runs one workflow task (history events up to and including the last WorkflowTaskStarted) for wf and
// returns the RespondWorkflowTaskCompleted request, or the task-processing error.
func processTask(t *testing.T, wfName string, wf interface{}, events []*historypb.HistoryEvent, prevStarted int64) (*workflowservice.RespondWorkflowTaskCompletedRequest, error) {
	t.Helper()
	r := newRegistry()
	r.RegisterWorkflowWithOptions(wf, RegisterWorkflowOptions{Name: wfName})
	params := replWorkerParams(t)
	handler := newWorkflowTaskHandler(params, nil, r)
	task := &workflowservice.PollWorkflowTaskQueueResponse{
		PreviousStartedEventId: prevStarted,
		WorkflowType:           &commonpb.WorkflowType{Name: wfName},
		History:                &historypb.History{Events: events},
		WorkflowExecution:      &commonpb.WorkflowExecution{WorkflowId: "wf-" + uuid.NewString(), RunId: uuid.NewString()},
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
		return nil, errors.New("workflow task failed: " + failed.GetFailure().GetMessage())
	}
	return resp, nil
}

func decodeCmdReplication(t *testing.T, h *commonpb.Header) *ReplicationOptions {
	t.Helper()
	o, err := decodeReplicationHeader(h)
	require.NoError(t, err)
	return o
}

func baseActCtx(ctx Context) Context {
	return WithActivityOptions(ctx, ActivityOptions{StartToCloseTimeout: time.Minute})
}

// ---------------------------------------------------------------- activity / child option propagation

func TestReplication_ActivityCommandCarriesHeaderAndDisablesEager(t *testing.T) {
	wf := func(ctx Context) error {
		plain := baseActCtx(ctx)
		repl := WithActivityOptions(ctx, ActivityOptions{
			StartToCloseTimeout: time.Minute,
			Replication:         &ReplicationOptions{OnUnavailable: ReplicationFail, Timeout: 3 * time.Second},
		})
		ExecuteActivity(plain, "Plain")
		ExecuteActivity(repl, "Charge")
		return nil
	}
	resp, err := processTask(t, "ActWf", wf, replStartedEvents(), 0)
	require.NoError(t, err)
	require.Len(t, resp.Commands, 3) // 2 activities + workflow completion (wf does not wait)

	plain := resp.Commands[0].GetScheduleActivityTaskCommandAttributes()
	require.Equal(t, "Plain", plain.ActivityType.Name)
	require.Nil(t, decodeCmdReplication(t, plain.Header))
	require.True(t, plain.RequestEagerExecution, "control: unreplicated activity still requests eager")

	charge := resp.Commands[1].GetScheduleActivityTaskCommandAttributes()
	require.Equal(t, "Charge", charge.ActivityType.Name)
	require.Equal(t, &ReplicationOptions{OnUnavailable: ReplicationFail, Timeout: 3 * time.Second}, decodeCmdReplication(t, charge.Header))
	require.False(t, charge.RequestEagerExecution, "eager dispatch would bypass the server-side hold")
}

func TestReplication_ContextDefaultAndExplicitOverride(t *testing.T) {
	wf := func(ctx Context) error {
		ctx = WithReplication(baseActCtx(ctx), ReplicationOptions{OnUnavailable: ReplicationAsync, Timeout: time.Second})
		ExecuteActivity(ctx, "UsesDefault")
		explicit := WithActivityOptions(ctx, ActivityOptions{
			StartToCloseTimeout: time.Minute,
			Replication:         &ReplicationOptions{OnUnavailable: ReplicationFail},
		})
		ExecuteActivity(explicit, "Explicit")
		child := WithChildWorkflowOptions(ctx, ChildWorkflowOptions{WorkflowID: "child-1"})
		ExecuteChildWorkflow(child, "ChildWf")
		childExplicit := WithChildWorkflowOptions(ctx, ChildWorkflowOptions{
			WorkflowID: "child-2", Replication: &ReplicationOptions{OnUnavailable: ReplicationFail, Timeout: 5 * time.Second},
		})
		ExecuteChildWorkflow(childExplicit, "ChildWf")
		return nil
	}
	resp, err := processTask(t, "DefaultsWf", wf, replStartedEvents(), 0)
	require.NoError(t, err)
	require.Len(t, resp.Commands, 5) // 2 activities + 2 children + workflow completion

	require.Equal(t, &ReplicationOptions{OnUnavailable: ReplicationAsync, Timeout: time.Second},
		decodeCmdReplication(t, resp.Commands[0].GetScheduleActivityTaskCommandAttributes().Header))
	require.Equal(t, &ReplicationOptions{OnUnavailable: ReplicationFail},
		decodeCmdReplication(t, resp.Commands[1].GetScheduleActivityTaskCommandAttributes().Header))

	require.Equal(t, enumspb.COMMAND_TYPE_START_CHILD_WORKFLOW_EXECUTION, resp.Commands[2].GetCommandType())
	require.Equal(t, &ReplicationOptions{OnUnavailable: ReplicationAsync, Timeout: time.Second},
		decodeCmdReplication(t, resp.Commands[2].GetStartChildWorkflowExecutionCommandAttributes().Header))
	require.Equal(t, &ReplicationOptions{OnUnavailable: ReplicationFail, Timeout: 5 * time.Second},
		decodeCmdReplication(t, resp.Commands[3].GetStartChildWorkflowExecutionCommandAttributes().Header))
}

func TestReplication_NoOptionsNoHeader(t *testing.T) {
	wf := func(ctx Context) error {
		ExecuteActivity(baseActCtx(ctx), "Plain")
		ExecuteChildWorkflow(WithChildWorkflowOptions(ctx, ChildWorkflowOptions{WorkflowID: "c"}), "ChildWf")
		return nil
	}
	resp, err := processTask(t, "NoReplWf", wf, replStartedEvents(), 0)
	require.NoError(t, err)
	require.Len(t, resp.Commands, 3)
	require.NotContains(t, resp.Commands[0].GetScheduleActivityTaskCommandAttributes().Header.GetFields(), ReplicationHeaderKey)
	require.NotContains(t, resp.Commands[1].GetStartChildWorkflowExecutionCommandAttributes().Header.GetFields(), ReplicationHeaderKey)
}

func TestReplication_InvalidOptionsFailTheFuture(t *testing.T) {
	var gotErr error
	wf := func(ctx Context) error {
		c := WithActivityOptions(ctx, ActivityOptions{StartToCloseTimeout: time.Minute, Replication: &ReplicationOptions{Timeout: -1}})
		gotErr = ExecuteActivity(c, "Bad").Get(ctx, nil)
		return nil
	}
	resp, err := processTask(t, "BadOptsWf", wf, replStartedEvents(), 0)
	require.NoError(t, err)
	require.Error(t, gotErr)
	for _, c := range resp.Commands {
		require.NotEqual(t, enumspb.COMMAND_TYPE_SCHEDULE_ACTIVITY_TASK, c.GetCommandType(), "invalid options must not schedule")
	}
}

// ---------------------------------------------------------------- AwaitReplicated command sequence + replay

func awaitThenShipWf(ctx Context) (string, error) {
	if err := AwaitReplicated(ctx, ReplicationOptions{OnUnavailable: ReplicationFail, Timeout: 2 * time.Second}); err != nil {
		var ue *ReplicationUnavailableError
		if errors.As(err, &ue) {
			return "unavailable", nil
		}
		return "", err
	}
	ship := WithActivityOptions(ctx, ActivityOptions{StartToCloseTimeout: time.Minute, Replication: &ReplicationOptions{}})
	ExecuteActivity(ship, "Ship")
	return "", nil
}

func TestAwaitReplicated_FirstTaskSchedulesBarrierActivity(t *testing.T) {
	resp, err := processTask(t, "AwaitWf", awaitThenShipWf, replStartedEvents(), 0)
	require.NoError(t, err)
	require.Len(t, resp.Commands, 1, "nothing after the barrier may be issued before it resolves")
	a := resp.Commands[0].GetScheduleActivityTaskCommandAttributes()
	require.NotNil(t, a)
	require.Equal(t, ReplicationBarrierActivityName, a.ActivityType.Name)
	require.Equal(t, replTQ, a.TaskQueue.GetName(), "barrier runs on the workflow's own task queue")
	require.Equal(t, &ReplicationOptions{OnUnavailable: ReplicationFail, Timeout: 2 * time.Second}, decodeCmdReplication(t, a.Header))
	require.False(t, a.RequestEagerExecution)
	require.NotNil(t, a.StartToCloseTimeout)
	require.Zero(t, a.ScheduleToStartTimeout.AsDuration(),
		"default HOLD: the barrier waits for confirmation as long as it takes (held time counts toward schedule-to-start)")
}

// Opt-in fail-fast barrier: failDispatchAfterMs on the wire, and the no-poller guard sits a minute after it.
func TestAwaitReplicated_FailDispatchAfterOptIn(t *testing.T) {
	wf := func(ctx Context) error {
		return AwaitReplicated(ctx, ReplicationOptions{OnUnavailable: ReplicationFail, Timeout: 2 * time.Second, FailDispatchAfter: 30 * time.Second})
	}
	resp, err := processTask(t, "AwaitFFWf", wf, replStartedEvents(), 0)
	require.NoError(t, err)
	require.Len(t, resp.Commands, 1)
	a := resp.Commands[0].GetScheduleActivityTaskCommandAttributes()
	require.Equal(t, ReplicationBarrierActivityName, a.ActivityType.Name)
	require.JSONEq(t, `{"mode":"sync","onUnavailable":"fail","timeoutMs":2000,"failDispatchAfterMs":30000}`,
		string(a.Header.Fields[ReplicationHeaderKey].Data))
	require.Equal(t, 30*time.Second+time.Minute, a.ScheduleToStartTimeout.AsDuration(),
		"no-poller guard fires only after the server's fail-fast deadline")
}

// FailDispatchAfter applies to activities only: ctx default vs explicit, and never on (child) starts.
func TestReplication_FailDispatchAfterPropagation(t *testing.T) {
	wf := func(ctx Context) error {
		ctx = WithReplication(baseActCtx(ctx), ReplicationOptions{OnUnavailable: ReplicationFail, FailDispatchAfter: 10 * time.Second})
		ExecuteActivity(ctx, "UsesDefault") // inherits fail-fast from ctx default
		hold := WithActivityOptions(ctx, ActivityOptions{
			StartToCloseTimeout: time.Minute,
			Replication:         &ReplicationOptions{OnUnavailable: ReplicationFail}, // explicit wins -> hold
		})
		ExecuteActivity(hold, "ExplicitHold")
		explicitFF := WithActivityOptions(ctx, ActivityOptions{
			StartToCloseTimeout: time.Minute,
			Replication:         &ReplicationOptions{FailDispatchAfter: 1500 * time.Millisecond},
		})
		ExecuteActivity(explicitFF, "ExplicitFailFast")
		ExecuteChildWorkflow(WithChildWorkflowOptions(ctx, ChildWorkflowOptions{WorkflowID: "c"}), "ChildWf")
		return nil
	}
	resp, err := processTask(t, "FDAWf", wf, replStartedEvents(), 0)
	require.NoError(t, err)
	require.Len(t, resp.Commands, 5)
	hdr := func(i int) string {
		c := resp.Commands[i]
		if a := c.GetScheduleActivityTaskCommandAttributes(); a != nil {
			return string(a.Header.Fields[ReplicationHeaderKey].Data)
		}
		return string(c.GetStartChildWorkflowExecutionCommandAttributes().Header.Fields[ReplicationHeaderKey].Data)
	}
	require.JSONEq(t, `{"mode":"sync","onUnavailable":"fail","timeoutMs":0,"failDispatchAfterMs":10000}`, hdr(0))
	require.JSONEq(t, `{"mode":"sync","onUnavailable":"fail","timeoutMs":0}`, hdr(1), "zero = hold = field omitted")
	require.JSONEq(t, `{"mode":"sync","onUnavailable":"fail","timeoutMs":0,"failDispatchAfterMs":1500}`, hdr(2))
	require.JSONEq(t, `{"mode":"sync","onUnavailable":"fail","timeoutMs":0}`, hdr(3), "never encoded for child starts")
	require.Equal(t, 10*time.Second, decodeCmdReplication(t, resp.Commands[0].GetScheduleActivityTaskCommandAttributes().Header).FailDispatchAfter)
}

func barrierHistory(result *historypb.HistoryEvent) []*historypb.HistoryEvent {
	ev := replStartedEvents()
	ev = append(ev,
		createTestEventWorkflowTaskCompleted(4, &historypb.WorkflowTaskCompletedEventAttributes{ScheduledEventId: 2}),
		createTestEventActivityTaskScheduled(5, &historypb.ActivityTaskScheduledEventAttributes{
			ActivityId:   "5", // the SDK derives activity IDs from the event sequence
			ActivityType: &commonpb.ActivityType{Name: ReplicationBarrierActivityName},
			TaskQueue:    &taskqueuepb.TaskQueue{Name: replTQ},
		}),
		createTestEventActivityTaskStarted(6, &historypb.ActivityTaskStartedEventAttributes{ScheduledEventId: 5}),
		result,
		createTestEventWorkflowTaskScheduled(8, &historypb.WorkflowTaskScheduledEventAttributes{TaskQueue: &taskqueuepb.TaskQueue{Name: replTQ}}),
		createTestEventWorkflowTaskStarted(9),
	)
	return ev
}

func TestAwaitReplicated_ReplayConfirmedThenSchedulesReplicatedShip(t *testing.T) {
	ev := barrierHistory(createTestEventActivityTaskCompleted(7, &historypb.ActivityTaskCompletedEventAttributes{ScheduledEventId: 5, StartedEventId: 6}))
	resp, err := processTask(t, "AwaitWf", awaitThenShipWf, ev, 3)
	require.NoError(t, err, "replaying the barrier must be deterministic")
	require.Len(t, resp.Commands, 2) // Ship + completion (wf does not wait for Ship)
	a := resp.Commands[0].GetScheduleActivityTaskCommandAttributes()
	require.Equal(t, "Ship", a.ActivityType.Name)
	require.Equal(t, &ReplicationOptions{OnUnavailable: ReplicationFail}, decodeCmdReplication(t, a.Header))
}

func TestAwaitReplicated_ReplayUnavailableIsTypedAndDeterministic(t *testing.T) {
	failure := GetDefaultFailureConverter().ErrorToFailure(
		NewApplicationError("passive could not confirm", ReplicationUnavailableFailureType, true, nil))
	ev := barrierHistory(&historypb.HistoryEvent{
		EventId:   7,
		EventType: enumspb.EVENT_TYPE_ACTIVITY_TASK_FAILED,
		Attributes: &historypb.HistoryEvent_ActivityTaskFailedEventAttributes{ActivityTaskFailedEventAttributes: &historypb.ActivityTaskFailedEventAttributes{
			ScheduledEventId: 5, StartedEventId: 6, Failure: failure, RetryState: enumspb.RETRY_STATE_NON_RETRYABLE_FAILURE,
		}},
	})
	resp, err := processTask(t, "AwaitWf", awaitThenShipWf, ev, 3)
	require.NoError(t, err)
	require.Len(t, resp.Commands, 1)
	require.Equal(t, enumspb.COMMAND_TYPE_COMPLETE_WORKFLOW_EXECUTION, resp.Commands[0].GetCommandType())
	var out string
	require.NoError(t, converter.GetDefaultDataConverter().FromPayloads(resp.Commands[0].GetCompleteWorkflowExecutionCommandAttributes().Result, &out))
	require.Equal(t, "unavailable", out, "server failure type maps to *ReplicationUnavailableError")
}

// Negative control: the harness above really detects non-determinism (a different activity type in history).
func TestAwaitReplicated_ReplayMismatchIsDetected(t *testing.T) {
	// History claims a TIMER at position 5 where the code issues the barrier ACTIVITY.
	ev := barrierHistory(createTestEventActivityTaskCompleted(7, &historypb.ActivityTaskCompletedEventAttributes{ScheduledEventId: 5, StartedEventId: 6}))
	ev[4] = createTestEventTimerStarted(5, 5)
	_, err := processTask(t, "AwaitWf", awaitThenShipWf, ev, 3)
	require.Error(t, err)
}

// ---------------------------------------------------------------- AwaitReplicated error mapping (non-typed passthrough)

func TestAwaitReplicated_OtherFailuresPassThrough(t *testing.T) {
	failure := GetDefaultFailureConverter().ErrorToFailure(NewApplicationError("boom", "SomethingElse", true, nil))
	ev := barrierHistory(&historypb.HistoryEvent{
		EventId:   7,
		EventType: enumspb.EVENT_TYPE_ACTIVITY_TASK_FAILED,
		Attributes: &historypb.HistoryEvent_ActivityTaskFailedEventAttributes{ActivityTaskFailedEventAttributes: &historypb.ActivityTaskFailedEventAttributes{
			ScheduledEventId: 5, StartedEventId: 6, Failure: failure,
		}},
	})
	resp, err := processTask(t, "AwaitWf", awaitThenShipWf, ev, 3)
	require.NoError(t, err)
	require.Len(t, resp.Commands, 1)
	require.Equal(t, enumspb.COMMAND_TYPE_FAIL_WORKFLOW_EXECUTION, resp.Commands[0].GetCommandType())
	var f *failurepb.Failure = resp.Commands[0].GetFailWorkflowExecutionCommandAttributes().Failure
	require.Contains(t, f.GetMessage()+f.GetCause().GetMessage(), "boom")
}

// Found by the e2e suite against real clusters: with only LocalActivityWorkerOnly workers on the task queue the barrier
// was never dispatched and the workflow hung silently. A schedule-to-start timeout now surfaces as an explained error.
func TestAwaitReplicated_ScheduleToStartTimeoutIsExplained(t *testing.T) {
	failure := GetDefaultFailureConverter().ErrorToFailure(NewTimeoutError("activity schedule-to-start timeout",
		enumspb.TIMEOUT_TYPE_SCHEDULE_TO_START, nil))
	ev := barrierHistory(&historypb.HistoryEvent{
		EventId:   7,
		EventType: enumspb.EVENT_TYPE_ACTIVITY_TASK_TIMED_OUT,
		Attributes: &historypb.HistoryEvent_ActivityTaskTimedOutEventAttributes{ActivityTaskTimedOutEventAttributes: &historypb.ActivityTaskTimedOutEventAttributes{
			ScheduledEventId: 5, StartedEventId: 6, Failure: failure, RetryState: enumspb.RETRY_STATE_TIMEOUT,
		}},
	})
	resp, err := processTask(t, "AwaitWf", awaitThenShipWf, ev, 3)
	require.NoError(t, err, "deterministic replay")
	require.Len(t, resp.Commands, 1)
	require.Equal(t, enumspb.COMMAND_TYPE_FAIL_WORKFLOW_EXECUTION, resp.Commands[0].GetCommandType())
	f := resp.Commands[0].GetFailWorkflowExecutionCommandAttributes().Failure
	require.Contains(t, f.GetMessage(), "was never picked up")
	require.Contains(t, f.GetMessage(), "LocalActivityWorkerOnly")
}

// ---------------------------------------------------------------- local activities

func TestReplication_LocalActivityRejected(t *testing.T) {
	var gotErr error
	wf := func(ctx Context) error {
		lctx := WithLocalActivityOptions(ctx, LocalActivityOptions{
			StartToCloseTimeout: time.Second, Replication: &ReplicationOptions{},
		})
		gotErr = ExecuteLocalActivity(lctx, func(context.Context) error { return nil }).Get(ctx, nil)
		return nil
	}
	_, err := processTask(t, "LAWf", wf, replStartedEvents(), 0)
	require.NoError(t, err)
	require.ErrorIs(t, gotErr, errReplicationOnLocalActivity)
}

// ---------------------------------------------------------------- option getters round-trip

func TestReplication_OptionGettersRoundTrip(t *testing.T) {
	ro := &ReplicationOptions{OnUnavailable: ReplicationAsync, Timeout: 7 * time.Second}
	var ao ActivityOptions
	var lo LocalActivityOptions
	var co ChildWorkflowOptions
	var def *ReplicationOptions
	wf := func(ctx Context) error {
		ao = GetActivityOptions(WithActivityOptions(ctx, ActivityOptions{StartToCloseTimeout: time.Minute, Replication: ro}))
		lo = GetLocalActivityOptions(WithLocalActivityOptions(ctx, LocalActivityOptions{StartToCloseTimeout: time.Second, Replication: ro}))
		co = GetChildWorkflowOptions(WithChildWorkflowOptions(ctx, ChildWorkflowOptions{Replication: ro}))
		require.Nil(t, GetReplication(ctx))
		def = GetReplication(WithReplication(ctx, *ro))
		return nil
	}
	_, err := processTask(t, "GettersWf", wf, replStartedEvents(), 0)
	require.NoError(t, err)
	require.Equal(t, ro, ao.Replication)
	require.NotSame(t, ro, ao.Replication, "options are copied, not aliased")
	require.Equal(t, ro, lo.Replication)
	require.Equal(t, ro, co.Replication)
	require.Equal(t, ro, def)
}

// ---------------------------------------------------------------- worker auto-registration

func TestReplication_WorkerAutoRegistersBarrier(t *testing.T) {
	w := NewAggregatedWorker(&WorkflowClient{}, "repl-reg-tq", WorkerOptions{})
	_, ok := w.registry.GetActivity(ReplicationBarrierActivityName)
	require.True(t, ok)
	// Idempotent (e.g. shared registries).
	registerReplicationBarrierActivity(w.registry)

	laOnly := NewAggregatedWorker(&WorkflowClient{}, "repl-reg-tq2", WorkerOptions{LocalActivityWorkerOnly: true})
	_, ok = laOnly.registry.GetActivity(ReplicationBarrierActivityName)
	require.False(t, ok, "no activity poller -> barrier cannot run here; not registered")
}

func TestReplication_BarrierActivityIsNoop(t *testing.T) {
	require.NoError(t, replicationBarrierActivity(context.Background()))
}

// ---------------------------------------------------------------- testsuite: options accepted and ignored

func TestReplication_TestWorkflowEnvironmentAcceptsOptions(t *testing.T) {
	var s WorkflowTestSuite
	env := s.NewTestWorkflowEnvironment()

	// Headers are only visible to interceptors (the SDK strips them before user activity code), so observe the
	// replication header the way a real consumer would: from an activity inbound interceptor.
	var activitySawHeader bool
	env.SetWorkerOptions(WorkerOptions{Interceptors: []WorkerInterceptor{&replHeaderCapture{saw: &activitySawHeader}}})
	charge := func(ctx context.Context) (string, error) { return "charged", nil }
	childWf := func(ctx Context) (string, error) { return "child-done", nil }
	env.RegisterActivityWithOptions(charge, RegisterActivityOptions{Name: "Charge"})
	env.RegisterWorkflowWithOptions(childWf, RegisterWorkflowOptions{Name: "ChildWf"})

	wf := func(ctx Context) (string, error) {
		ctx = WithReplication(WithActivityOptions(ctx, ActivityOptions{StartToCloseTimeout: time.Minute}),
			ReplicationOptions{OnUnavailable: ReplicationFail})
		var a, c string
		if err := ExecuteActivity(ctx, "Charge").Get(ctx, &a); err != nil {
			return "", err
		}
		if err := AwaitReplicated(ctx, ReplicationOptions{}); err != nil {
			return "", err
		}
		cctx := WithChildWorkflowOptions(ctx, ChildWorkflowOptions{WorkflowID: "child"})
		if err := ExecuteChildWorkflow(cctx, "ChildWf").Get(ctx, &c); err != nil {
			return "", err
		}
		return a + "+" + c, nil
	}
	env.RegisterWorkflowWithOptions(wf, RegisterWorkflowOptions{Name: "ReplWf"})
	env.ExecuteWorkflow("ReplWf")
	require.True(t, env.IsWorkflowCompleted())
	require.NoError(t, env.GetWorkflowError())
	var out string
	require.NoError(t, env.GetWorkflowResult(&out))
	require.Equal(t, "charged+child-done", out)
	require.True(t, activitySawHeader, "header reaches the activity like any other header")
}

func TestReplication_TestWorkflowEnvironmentLocalActivityRejected(t *testing.T) {
	var s WorkflowTestSuite
	env := s.NewTestWorkflowEnvironment()
	wf := func(ctx Context) error {
		lctx := WithLocalActivityOptions(ctx, LocalActivityOptions{StartToCloseTimeout: time.Second, Replication: &ReplicationOptions{}})
		return ExecuteLocalActivity(lctx, func(context.Context) error { return nil }).Get(ctx, nil)
	}
	env.RegisterWorkflowWithOptions(wf, RegisterWorkflowOptions{Name: "LAReplWf"})
	env.ExecuteWorkflow("LAReplWf")
	require.True(t, env.IsWorkflowCompleted())
	require.ErrorContains(t, env.GetWorkflowError(), "not supported for local activities")
}

var _ = commandpb.Command{}

type replHeaderCapture struct {
	WorkerInterceptorBase
	saw *bool
}

func (h *replHeaderCapture) InterceptActivity(ctx context.Context, next ActivityInboundInterceptor) ActivityInboundInterceptor {
	return &replHeaderCaptureAct{ActivityInboundInterceptorBase: ActivityInboundInterceptorBase{Next: next}, saw: h.saw}
}

type replHeaderCaptureAct struct {
	ActivityInboundInterceptorBase
	saw *bool
}

func (a *replHeaderCaptureAct) ExecuteActivity(ctx context.Context, in *ExecuteActivityInput) (interface{}, error) {
	if GetActivityInfo(ctx).ActivityType.Name == "Charge" {
		_, *a.saw = Header(ctx)[ReplicationHeaderKey]
	}
	return a.Next.ExecuteActivity(ctx, in)
}
