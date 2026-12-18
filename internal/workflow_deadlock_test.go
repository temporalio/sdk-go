package internal

import (
	"context"
	"runtime"
	"sync"
	"testing"
	"testing/synctest"
	"time"

	"github.com/facebookgo/clock"
	"github.com/nexus-rpc/sdk-go/nexus"
	"github.com/stretchr/testify/mock"
	"github.com/stretchr/testify/require"
	commonpb "go.temporal.io/api/common/v1"
	enumspb "go.temporal.io/api/enums/v1"
	historypb "go.temporal.io/api/history/v1"
	taskqueuepb "go.temporal.io/api/taskqueue/v1"
	"go.temporal.io/api/workflowservice/v1"
	"go.temporal.io/sdk/converter"
	"go.temporal.io/sdk/internal/common/metrics"
	ilog "go.temporal.io/sdk/internal/log"
)

const (
	deadlockDetectionTime = 400 * time.Millisecond
	payloadConverterTime  = 600 * time.Millisecond
)

func TestDeadlockDetector(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		const timeout = 500 * time.Millisecond
		d := newDeadlockDetector()
		ticker := d.begin(timeout)
		defer ticker.end()
		d.pause()

		time.Sleep(timeout + 100*time.Millisecond)
		select {
		case <-ticker.reached():
			t.Fatal("unexpectedly reached deadlock while paused")
		default:
		}

		d.resume()
		time.Sleep(timeout)
		synctest.Wait()
		select {
		case <-ticker.reached():
		default:
			t.Fatal("deadlock timeout was not reached after resume")
		}
	})
}

func TestDeadlockDetectorConcurrentLifecycle(t *testing.T) {
	d := newDeadlockDetector()
	var wg sync.WaitGroup
	for range 4 {
		wg.Go(func() {
			for range 1000 {
				ticker := d.begin(time.Hour)
				d.pause()
				d.resume()
				ticker.end()
			}
		})
	}
	wg.Wait()
	require.Empty(t, d.tickers)
	require.False(t, d.paused)
}

func TestWorkflowEnvironmentChildRegistrationAfterDeadlock(t *testing.T) {
	var suite WorkflowTestSuite
	env := suite.NewTestWorkflowEnvironment()
	env.SetWorkerOptions(WorkerOptions{DeadlockDetectionTimeout: 50 * time.Millisecond})
	registered := make(chan error, 1)
	env.ExecuteWorkflow(func(ctx Context) error {
		state := getState(ctx)
		for !state.closed.Load() {
			runtime.Gosched()
		}
		// Exercise just the registration step of an in-flight ExecuteChildWorkflow.
		_, err := env.impl.newTestWorkflowEnvironmentForChild(&ExecuteWorkflowParams{
			WorkflowOptions: WorkflowOptions{TaskQueueName: defaultTestTaskQueue, WorkflowID: "late"},
		}, nil, nil)
		registered <- err
		return nil
	})
	select {
	case err := <-registered:
		require.NoError(t, err)
	case <-time.After(5 * time.Second):
		t.Fatal("child registration did not finish")
	}
	require.ErrorContains(t, env.GetWorkflowError(), "TMPRL1101")
}

func TestWorkflowEnvironmentTimeSkippingAfterDeadlock(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		var suite WorkflowTestSuite
		// Logger locks would order the two accesses this test is meant to race.
		suite.SetLogger(ilog.NewNopLogger())
		env := suite.NewTestWorkflowEnvironment()
		env.impl.wallClock = clock.NewMock()

		childRan := make(chan struct{})
		env.RegisterWorkflowWithOptions(func(Context) error {
			close(childRan)
			return nil
		}, RegisterWorkflowOptions{Name: "late-child"})

		resume := make(chan struct{})
		scheduled := make(chan struct{})
		d := createNewDispatcher(func(Context) {
			<-resume
			// Resume an in-flight child start after the dispatcher times out.
			env.impl.ExecuteChildWorkflow(ExecuteWorkflowParams{
				WorkflowType: &WorkflowType{Name: "late-child"},
				WorkflowOptions: WorkflowOptions{
					TaskQueueName:     defaultTestTaskQueue,
					WorkflowID:        "late-child",
					ParentClosePolicy: enumspb.PARENT_CLOSE_POLICY_ABANDON,
				},
			}, func(*commonpb.Payloads, error) {}, func(WorkflowExecution, error) {})
			close(scheduled)
		})
		defer d.Close()
		require.ErrorContains(t, d.ExecuteUntilAllBlocked(time.Second), "TMPRL1101")

		addTimer := func() {
			env.impl.newTimer(time.Hour, TimerOptions{}, func(*commonpb.Payloads, error) {}, false)
		}
		addTimer()
		close(resume)
		// Neither the counter increment nor the timer decision is ordered after the other.
		env.impl.autoFireNextTimer()
		<-scheduled

		addTimer()
		skippedWhileStarting := env.impl.autoFireNextTimer()

		env.impl.isWorkflowCompleted = true
		env.impl.startMainLoop() // Still runs the detached child to completion.
		<-childRan
		require.False(t, skippedWhileStarting, "child startup must prevent a time skip")
		require.True(t, env.impl.autoFireNextTimer(), "time skipping must resume once the child is done")
	})
}

type encodeAfterDeadlock struct {
	converter.DataConverter
	state *coroutineState
}

func (dc encodeAfterDeadlock) ToPayloads(values ...any) (*commonpb.Payloads, error) {
	for !dc.state.closed.Load() {
		runtime.Gosched()
	}
	return dc.DataConverter.ToPayloads(values...)
}

func TestWorkflowEnvironmentActivityRegistrationAfterDeadlock(t *testing.T) {
	var suite WorkflowTestSuite
	env := suite.NewTestWorkflowEnvironment()
	env.SetWorkerOptions(WorkerOptions{DeadlockDetectionTimeout: 50 * time.Millisecond})
	finished := make(chan struct{}, 2)
	activity := func(context.Context, int) error {
		finished <- struct{}{}
		return nil
	}
	env.RegisterActivity(activity)
	env.ExecuteWorkflow(func(ctx Context) error {
		ctx = WithActivityOptions(ctx, ActivityOptions{ScheduleToCloseTimeout: time.Hour})
		ExecuteActivity(ctx, activity, 1)
		// Resume the second schedule after timeout, while the first activity looks up its handle.
		ctx = WithDataConverter(ctx, encodeAfterDeadlock{converter.GetDefaultDataConverter(), getState(ctx)})
		ExecuteActivity(ctx, activity, 2)
		return nil
	})
	require.ErrorContains(t, env.GetWorkflowError(), "TMPRL1101")
	for range 2 {
		select {
		case <-finished:
		case <-time.After(5 * time.Second):
			t.Fatal("activity did not finish")
		}
	}
}

func TestDataConverterWithoutDeadlockDetection(t *testing.T) {
	runWorkflow := func(t *testing.T, conv converter.DataConverter) error {
		var suite WorkflowTestSuite
		activityFn := func(ctx context.Context, arg string) error {
			return nil
		}
		workflowFn := func(ctx Context) error {
			ctx = WithDataConverter(ctx, conv)
			ctx = WithActivityOptions(ctx, ActivityOptions{ScheduleToCloseTimeout: 10 * time.Second})
			return ExecuteActivity(ctx, activityFn, "some arg").Get(ctx, nil)
		}
		env := suite.NewTestWorkflowEnvironment()
		env.SetWorkerOptions(WorkerOptions{DeadlockDetectionTimeout: deadlockDetectionTime})
		env.RegisterWorkflow(workflowFn)
		env.RegisterActivity(activityFn)
		env.ExecuteWorkflow(workflowFn)
		require.True(t, env.IsWorkflowCompleted())
		return env.GetWorkflowError()
	}

	t.Run("detects deadlock", func(t *testing.T) {
		synctest.Test(t, func(t *testing.T) {
			conv := &slowToPayloadsConverter{
				DataConverter: converter.GetDefaultDataConverter(),
			}
			require.ErrorContains(t, runWorkflow(t, conv), "Potential deadlock detected")

			time.Sleep(payloadConverterTime - deadlockDetectionTime)
			synctest.Wait()
		})
	})

	t.Run("disables deadlock detection", func(t *testing.T) {
		synctest.Test(t, func(t *testing.T) {
			conv := converter.DataConverter(&slowToPayloadsConverter{
				DataConverter: converter.GetDefaultDataConverter(),
			})
			conv = DataConverterWithoutDeadlockDetection(conv)
			require.NoError(t, runWorkflow(t, conv))
		})
	})

	t.Run("outside workflow", func(t *testing.T) {
		synctest.Test(t, func(t *testing.T) {
			conv := converter.DataConverter(&slowToPayloadsConverter{
				DataConverter: converter.GetDefaultDataConverter(),
			})
			conv = DataConverterWithoutDeadlockDetection(conv)
			_, err := conv.ToPayload("foo")
			require.NoError(t, err)
			_, err = conv.(ContextAware).WithWorkflowContext(Background()).ToPayload("foo")
			require.NoError(t, err)
		})
	})
}

type slowToPayloadsConverter struct {
	converter.DataConverter
}

func (s *slowToPayloadsConverter) ToPayloads(value ...any) (*commonpb.Payloads, error) {
	time.Sleep(payloadConverterTime)
	return s.DataConverter.ToPayloads(value...)
}

func TestDataConverterWithoutDeadlockDetectionContext(t *testing.T) {
	contextAwareDataConverter := NewContextAwareDataConverter(converter.GetDefaultDataConverter())
	conv := DataConverterWithoutDeadlockDetection(contextAwareDataConverter)

	t.Parallel()
	t.Run("default", func(t *testing.T) {
		t.Parallel()
		payload, _ := conv.ToPayload("test")
		result := conv.ToString(payload)

		require.Equal(t, `"test"`, result)
	})
	t.Run("implements ContextAware", func(t *testing.T) {
		t.Parallel()
		_, ok := conv.(ContextAware)
		require.True(t, ok)
	})
	t.Run("with activity context", func(t *testing.T) {
		t.Parallel()
		ctx := t.Context()
		ctx = context.WithValue(ctx, ContextAwareDataConverterContextKey, "e")

		dc := WithContext(ctx, conv)

		payload, _ := dc.ToPayload("test")
		result := dc.ToString(payload)

		require.Equal(t, `"t?st"`, result)
	})
	t.Run("with workflow context", func(t *testing.T) {
		t.Parallel()
		ctx := Background()
		ctx = WithValue(ctx, ContextAwareDataConverterContextKey, "e")

		dc := WithWorkflowContext(ctx, conv)

		payload, _ := dc.ToPayload("test")
		result := dc.ToString(payload)

		require.Equal(t, `"t?st"`, result)
	})

}

func runawayActivity(ctx context.Context) error      { return nil }
func runawayLocalActivity(ctx context.Context) error { return nil }
func runawayChildWorkflow(ctx Context) error         { return nil }

func newRunawayNexusService(t *testing.T) *nexus.Service {
	operation := nexus.NewSyncOperation("operation",
		func(ctx context.Context, input string, options nexus.StartOperationOptions) (string, error) {
			return input, nil
		})
	service := nexus.NewService("service")
	require.NoError(t, service.Register(operation))
	return service
}

// runawaySDKCalls lists non-blocking SDK calls for a workflow goroutine to keep making after the
// deadlock detector has given up on it.
var runawaySDKCalls = []struct {
	name string
	call func(ctx Context)
}{
	{name: "Go", call: func(ctx Context) { Go(ctx, func(ctx Context) {}) }},
	{name: "NewChannel", call: func(ctx Context) { NewChannel(ctx) }},
	{name: "NewSelector", call: func(ctx Context) { NewSelector(ctx) }},
	{name: "SendAsync", call: func(ctx Context) { NewBufferedChannel(ctx, 1).SendAsync(1) }},
	{name: "NewTimer", call: func(ctx Context) { NewTimer(ctx, time.Hour) }},
	{name: "ExecuteActivity", call: func(ctx Context) {
		ctx = WithActivityOptions(ctx, ActivityOptions{StartToCloseTimeout: time.Minute})
		ExecuteActivity(ctx, runawayActivity)
	}},
	{name: "CancelActivity", call: func(ctx Context) {
		ctx = WithActivityOptions(ctx, ActivityOptions{StartToCloseTimeout: time.Minute})
		ctx, cancel := WithCancel(ctx)
		ExecuteActivity(ctx, runawayActivity)
		cancel()
	}},
	{name: "ExecuteLocalActivity", call: func(ctx Context) {
		ctx = WithLocalActivityOptions(ctx, LocalActivityOptions{StartToCloseTimeout: time.Minute})
		ExecuteLocalActivity(ctx, runawayLocalActivity)
	}},
	{name: "ExecuteChildWorkflow", call: func(ctx Context) { ExecuteChildWorkflow(ctx, runawayChildWorkflow) }},
	{name: "SignalExternalWorkflow", call: func(ctx Context) { SignalExternalWorkflow(ctx, "other-workflow", "", "signal", nil) }},
	{name: "RequestCancelExternalWorkflow", call: func(ctx Context) { RequestCancelExternalWorkflow(ctx, "other-workflow", "") }},
	{name: "ExecuteNexusOperation", call: func(ctx Context) {
		NewNexusClient("endpoint", "service").ExecuteOperation(ctx, "operation", "input", NexusOperationOptions{})
	}},
	{name: "SideEffect", call: func(ctx Context) { SideEffect(ctx, func(ctx Context) any { return 1 }) }},
	{name: "MutableSideEffect", call: func(ctx Context) {
		MutableSideEffect(ctx, "id", func(ctx Context) any { return 1 }, func(a, b any) bool { return a == b })
	}},
	{name: "GetVersion", call: func(ctx Context) { GetVersion(ctx, "change", DefaultVersion, 1) }},
	{name: "UpsertMemo", call: func(ctx Context) { _ = UpsertMemo(ctx, map[string]any{"k": "v"}) }},
	{name: "UpsertTypedSearchAttributes", call: func(ctx Context) {
		_ = UpsertTypedSearchAttributes(ctx, NewSearchAttributeKeyKeyword("key").ValueSet("value"))
	}},
	{name: "NewContinueAsNewError", call: func(ctx Context) { _ = NewContinueAsNewError(ctx, "RunawayWorkflow") }},
	{name: "Logger", call: func(ctx Context) { GetLogger(ctx).Info("runaway") }},
	{name: "MetricsHandler", call: func(ctx Context) { GetMetricsHandler(ctx).Counter("runaway").Inc(1) }},
}

// runawayWorkflow never yields: it makes call until stop is closed, or stops early if a call
// panics. done is closed when it finishes.
func runawayWorkflow(call func(ctx Context), stop <-chan struct{}, done chan<- struct{}) func(ctx Context) error {
	return func(ctx Context) error {
		defer close(done)
		for {
			select {
			case <-stop:
				return nil
			default:
			}
			for start := time.Now(); time.Since(start) < 10*time.Microsecond; {
			}
			call(ctx)
		}
	}
}

func waitForRunaway(t *testing.T, done <-chan struct{}) {
	t.Helper()
	select {
	case <-done:
	case <-time.After(10 * time.Second):
		buf := make([]byte, 1<<20)
		t.Fatalf("runaway workflow goroutine didn't finish\n%s", buf[:runtime.Stack(buf, true)])
	}
}

// runRunawayWorkflowTask runs the first workflow task of a runaway workflow through the workflow
// task handler a real worker uses.
func runRunawayWorkflowTask(t *testing.T, call func(ctx Context), policy WorkflowPanicPolicy) (*workflowTaskCompletion, error) {
	stop, done := make(chan struct{}), make(chan struct{})
	registry := newRegistry()
	registry.RegisterWorkflowWithOptions(runawayWorkflow(call, stop, done), RegisterWorkflowOptions{Name: "RunawayWorkflow"})
	registry.RegisterWorkflow(runawayChildWorkflow)
	registry.RegisterActivity(runawayActivity)
	registry.RegisterActivity(runawayLocalActivity)
	params := workerExecutionParameters{
		TaskQueue:                testWorkflowTaskTaskqueue,
		Namespace:                testNamespace,
		Identity:                 "test-id-1",
		MetricsHandler:           metrics.NopHandler,
		Logger:                   ilog.NewNopLogger(),
		FailureConverter:         GetDefaultFailureConverter(),
		cache:                    newTestWorkerCache(t),
		capabilities:             &workflowservice.GetSystemInfoResponse_Capabilities{SdkMetadata: true, UpsertMemo: true},
		DeadlockDetectionTimeout: time.Millisecond,
		WorkflowPanicPolicy:      policy,
	}
	taskHandler := newWorkflowTaskHandler(params, nil, registry)
	task := workflowTask{task: createWorkflowTask([]*historypb.HistoryEvent{
		createTestEventWorkflowExecutionStarted(1, &historypb.WorkflowExecutionStartedEventAttributes{
			TaskQueue: &taskqueuepb.TaskQueue{Name: testWorkflowTaskTaskqueue},
		}),
	}, 0, "RunawayWorkflow")}
	wfctx, err := taskHandler.GetOrCreateWorkflowContext(task.task, task.historyIterator)
	require.NoError(t, err)
	completion, err := taskHandler.ProcessWorkflowTask(&task, wfctx, nil)
	wfctx.Unlock(err)
	close(stop)
	waitForRunaway(t, done)
	return completion, err
}

// A workflow goroutine that the deadlock detector gives up on keeps running, and may keep calling
// the SDK while the rest of the SDK finishes the workflow task. Run with -race to detect
// unsynchronized access. Each case runs through the test workflow environment and through the
// workflow task handler a real worker uses, with each workflow panic policy.
func TestSDKCallsAfterDeadlockDetected(t *testing.T) {
	for _, tc := range runawaySDKCalls {
		t.Run(tc.name, func(t *testing.T) {
			t.Run("TestWorkflowEnvironment", func(t *testing.T) {
				stop, done := make(chan struct{}), make(chan struct{})
				workflowFn := runawayWorkflow(tc.call, stop, done)
				var suite WorkflowTestSuite
				env := suite.NewTestWorkflowEnvironment()
				env.SetWorkerOptions(WorkerOptions{DeadlockDetectionTimeout: time.Millisecond})
				env.RegisterWorkflowWithOptions(workflowFn, RegisterWorkflowOptions{Name: "RunawayWorkflow"})
				env.RegisterWorkflow(runawayChildWorkflow)
				env.RegisterActivity(runawayActivity)
				env.RegisterActivity(runawayLocalActivity)
				env.RegisterNexusService(newRunawayNexusService(t))
				env.OnSignalExternalWorkflow(mock.Anything, mock.Anything, mock.Anything, mock.Anything, mock.Anything).Return(nil).Maybe()
				env.OnRequestCancelExternalWorkflow(mock.Anything, mock.Anything, mock.Anything).Return(nil).Maybe()
				env.ExecuteWorkflow(workflowFn)
				close(stop)
				require.ErrorContains(t, env.GetWorkflowError(), "TMPRL1101")
				waitForRunaway(t, done)
			})

			t.Run("BlockWorkflow", func(t *testing.T) {
				_, err := runRunawayWorkflowTask(t, tc.call, BlockWorkflow)
				require.ErrorContains(t, err, "TMPRL1101")
			})

			t.Run("FailWorkflow", func(t *testing.T) {
				completion, err := runRunawayWorkflowTask(t, tc.call, FailWorkflow)
				require.NoError(t, err)
				// Commands from the deadlocked task are dropped, as the runaway goroutine may still be
				// changing them.
				commands := completion.rawRequest.(*workflowservice.RespondWorkflowTaskCompletedRequest).GetCommands()
				require.Len(t, commands, 1)
				failCommand := commands[0]
				require.Equal(t, enumspb.COMMAND_TYPE_FAIL_WORKFLOW_EXECUTION, failCommand.GetCommandType())
				require.Contains(t, failCommand.GetFailWorkflowExecutionCommandAttributes().GetFailure().GetCause().GetMessage(), "TMPRL1101")
			})
		})
	}
}
