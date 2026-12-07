package internal

import (
	"context"
	"sync"
	"testing"
	"testing/synctest"
	"time"

	"github.com/stretchr/testify/require"
	commonpb "go.temporal.io/api/common/v1"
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

// Races that a runaway workflow goroutine still causes. Cases that hit them are skipped until
// the SDK stops abandoned goroutines from reaching shared state.
const (
	// The workflow task handler's clearState sets eventHandler.isReplay while the runaway reads it,
	// e.g. through the replay-aware logger or TryUse.
	knownRaceIsReplay = "known race: clearState writes isReplay while the runaway goroutine reads it"
	// The test workflow environment's activities map is written by the runaway goroutine and read
	// by the activity goroutine without synchronization.
	knownRaceTestEnvActivities = "known race: test environment activities map is not synchronized"
)

// runawaySDKCalls lists non-blocking SDK calls for a workflow goroutine to keep making after the
// deadlock detector has given up on it. envRace and handlerRace name a known race for the
// TestWorkflowEnvironment and WorkflowTaskHandler variants.
var runawaySDKCalls = []struct {
	name        string
	call        func(ctx Context)
	envRace     string
	handlerRace string
}{
	{name: "Go", call: func(ctx Context) { Go(ctx, func(ctx Context) {}) }},
	{name: "NewChannel", call: func(ctx Context) { NewChannel(ctx) }},
	{name: "NewSelector", call: func(ctx Context) { NewSelector(ctx) }},
	{name: "SendAsync", call: func(ctx Context) { NewBufferedChannel(ctx, 1).SendAsync(1) }},
	{name: "NewTimer", call: func(ctx Context) { NewTimer(ctx, time.Hour) }, handlerRace: knownRaceIsReplay},
	{name: "ExecuteActivity", call: func(ctx Context) {
		ctx = WithActivityOptions(ctx, ActivityOptions{StartToCloseTimeout: time.Minute})
		ExecuteActivity(ctx, runawayActivity)
	}, envRace: knownRaceTestEnvActivities, handlerRace: knownRaceIsReplay},
	{name: "ExecuteLocalActivity", call: func(ctx Context) {
		ctx = WithLocalActivityOptions(ctx, LocalActivityOptions{StartToCloseTimeout: time.Minute})
		ExecuteLocalActivity(ctx, runawayLocalActivity)
	}},
	{name: "SideEffect", call: func(ctx Context) { SideEffect(ctx, func(ctx Context) any { return 1 }) }, handlerRace: knownRaceIsReplay},
	{name: "MutableSideEffect", call: func(ctx Context) {
		MutableSideEffect(ctx, "id", func(ctx Context) any { return 1 }, func(a, b any) bool { return a == b })
	}, handlerRace: knownRaceIsReplay},
	{name: "GetVersion", call: func(ctx Context) { GetVersion(ctx, "change", DefaultVersion, 1) }, handlerRace: knownRaceIsReplay},
	{name: "UpsertMemo", call: func(ctx Context) { _ = UpsertMemo(ctx, map[string]any{"k": "v"}) }, handlerRace: knownRaceIsReplay},
}

// runawayWorkflow never yields: it makes call in a loop until the call panics because the
// dispatcher has stopped executing. done is closed when it finishes.
func runawayWorkflow(call func(ctx Context), done chan<- struct{}) func(ctx Context) error {
	return func(ctx Context) error {
		defer close(done)
		for range 2000 {
			for start := time.Now(); time.Since(start) < 10*time.Microsecond; {
			}
			call(ctx)
		}
		return nil
	}
}

func waitForRunaway(t *testing.T, done <-chan struct{}) {
	t.Helper()
	select {
	case <-done:
	case <-time.After(10 * time.Second):
		t.Fatal("runaway workflow goroutine didn't finish")
	}
}

// A workflow goroutine that the deadlock detector gives up on keeps running, and may keep calling
// the SDK while the rest of the SDK finishes the workflow task. Run with -race to detect
// unsynchronized access. Each case runs through the test workflow environment and through the
// workflow task handler a real worker uses.
func TestSDKCallsAfterDeadlockDetected(t *testing.T) {
	for _, tc := range runawaySDKCalls {
		t.Run(tc.name, func(t *testing.T) {
			t.Run("TestWorkflowEnvironment", func(t *testing.T) {
				if tc.envRace != "" {
					t.Skip(tc.envRace)
				}
				done := make(chan struct{})
				workflowFn := runawayWorkflow(tc.call, done)
				var suite WorkflowTestSuite
				env := suite.NewTestWorkflowEnvironment()
				env.SetWorkerOptions(WorkerOptions{DeadlockDetectionTimeout: time.Millisecond})
				env.RegisterWorkflow(workflowFn)
				env.RegisterActivity(runawayActivity)
				env.RegisterActivity(runawayLocalActivity)
				env.ExecuteWorkflow(workflowFn)
				require.ErrorContains(t, env.GetWorkflowError(), "TMPRL1101")
				waitForRunaway(t, done)
			})

			t.Run("WorkflowTaskHandler", func(t *testing.T) {
				if tc.handlerRace != "" {
					t.Skip(tc.handlerRace)
				}
				done := make(chan struct{})
				registry := newRegistry()
				registry.RegisterWorkflowWithOptions(runawayWorkflow(tc.call, done), RegisterWorkflowOptions{Name: "RunawayWorkflow"})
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
					capabilities:             &workflowservice.GetSystemInfoResponse_Capabilities{SdkMetadata: true},
					DeadlockDetectionTimeout: time.Millisecond,
					WorkflowPanicPolicy:      BlockWorkflow,
				}
				taskHandler := newWorkflowTaskHandler(params, nil, registry)
				task := workflowTask{task: createWorkflowTask([]*historypb.HistoryEvent{
					createTestEventWorkflowExecutionStarted(1, &historypb.WorkflowExecutionStartedEventAttributes{
						TaskQueue: &taskqueuepb.TaskQueue{Name: testWorkflowTaskTaskqueue},
					}),
				}, 0, "RunawayWorkflow")}
				wfctx, err := taskHandler.GetOrCreateWorkflowContext(task.task, task.historyIterator)
				require.NoError(t, err)
				_, err = taskHandler.ProcessWorkflowTask(&task, wfctx, nil)
				wfctx.Unlock(err)
				require.ErrorContains(t, err, "TMPRL1101")
				waitForRunaway(t, done)
			})
		})
	}
}
