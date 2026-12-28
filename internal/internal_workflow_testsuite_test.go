package internal

import (
	"context"
	"errors"
	"fmt"
	"runtime"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/stretchr/testify/mock"
	"github.com/stretchr/testify/suite"
	commonpb "go.temporal.io/api/common/v1"
	enumspb "go.temporal.io/api/enums/v1"
	failurepb "go.temporal.io/api/failure/v1"
	"go.temporal.io/api/serviceerror"
	"go.temporal.io/api/workflowservice/v1"
	"google.golang.org/protobuf/proto"

	"go.temporal.io/sdk/converter"
	iconverter "go.temporal.io/sdk/internal/converter"
	ilog "go.temporal.io/sdk/internal/log"
)

type WorkflowTestSuiteUnitTest struct {
	suite.Suite
	WorkflowTestSuite
	activityOptions      ActivityOptions
	localActivityOptions LocalActivityOptions
}

type testContextKey string

func (s *WorkflowTestSuiteUnitTest) SetupSuite() {
	s.activityOptions = ActivityOptions{
		ScheduleToStartTimeout: time.Minute,
		StartToCloseTimeout:    time.Minute,
		HeartbeatTimeout:       20 * time.Second,
	}
	s.localActivityOptions = LocalActivityOptions{
		ScheduleToCloseTimeout: 3 * time.Second,
	}
	s.header = &commonpb.Header{
		Fields: map[string]*commonpb.Payload{"test": encodeString(s.T(), "test-data")},
	}
	s.contextPropagators = []ContextPropagator{NewKeysPropagator([]string{"test"})}
}

func TestUnitTestSuite(t *testing.T) {
	suite.Run(t, new(WorkflowTestSuiteUnitTest))
}

func (s *WorkflowTestSuiteUnitTest) Test_ActivityMockFunction() {
	mockActivity := func(ctx context.Context, msg string) (string, error) {
		return "mock_" + msg, nil
	}

	env := s.NewTestWorkflowEnvironment()
	env.OnActivity(testActivityHello, mock.Anything, "world").Return(mockActivity).Once()
	env.RegisterWorkflow(testWorkflowHello)
	env.ExecuteWorkflow(testWorkflowHello)

	s.True(env.IsWorkflowCompleted())
	s.NoError(env.GetWorkflowError())
	var result string
	_ = env.GetWorkflowResult(&result)
	s.Equal("mock_world", result)
	env.AssertExpectations(s.T())
}

func (s *WorkflowTestSuiteUnitTest) Test_ActivityMockFunctionZero() {
	env := s.NewTestWorkflowEnvironment()
	env.OnActivity(testActivityHello, mock.Anything, "world").Never()
	env.RegisterWorkflow(testWorkflowHello)
	env.ExecuteWorkflow(testWorkflowHello)

	s.True(env.IsWorkflowCompleted())
	s.NotNil(env.GetWorkflowError())
	s.Contains(env.GetWorkflowError().Error(), "unexpected call: testActivityHello(string,string)")
	env.AssertExpectations(s.T())
}

func (s *WorkflowTestSuiteUnitTest) Test_WorkflowReturnedCancel() {
	env := s.NewTestWorkflowEnvironment()
	env.RegisterWorkflow(testWorkflowCancelled)
	env.ExecuteWorkflow(testWorkflowCancelled)

	s.True(env.IsWorkflowCompleted())
	s.Error(env.GetWorkflowError())
}

func (s *WorkflowTestSuiteUnitTest) Test_ActivityByNameMockFunction() {
	mockActivity := func(ctx context.Context, msg string) (string, error) {
		return "mock_" + msg, nil
	}

	env := s.NewTestWorkflowEnvironment()
	env.RegisterActivity(testActivityHello)
	env.OnActivity("testActivityHello", mock.Anything, "world").Return(mockActivity).Once()
	env.RegisterWorkflow(testWorkflowHello)
	env.ExecuteWorkflow(testWorkflowHello)

	s.True(env.IsWorkflowCompleted())
	s.NoError(env.GetWorkflowError())
	var result string
	_ = env.GetWorkflowResult(&result)
	s.Equal("mock_world", result)
	env.AssertExpectations(s.T())
}

func (s *WorkflowTestSuiteUnitTest) Test_ActivityMockFunctionWithDataConverter() {
	mockActivity := func(ctx context.Context, msg string) (string, error) {
		return "mock_" + msg, nil
	}

	workflowFn := func(ctx Context) (string, error) {
		ao := ActivityOptions{
			ScheduleToStartTimeout: time.Minute,
			StartToCloseTimeout:    time.Minute,
			HeartbeatTimeout:       20 * time.Second,
		}
		ctx = WithActivityOptions(ctx, ao)

		var result string
		ctx = WithDataConverter(ctx, iconverter.NewTestDataConverter())
		err := ExecuteActivity(ctx, testActivityHello, "world").Get(ctx, &result)
		if err != nil {
			return "", err
		}

		var result1 string
		ctx1 := WithDataConverter(ctx, converter.GetDefaultDataConverter()) // use another converter to run activity
		err1 := ExecuteActivity(ctx1, testActivityHello, "world1").Get(ctx1, &result1)
		if err1 != nil {
			return "", err1
		}
		return result + "," + result1, nil
	}

	env := s.NewTestWorkflowEnvironment()
	env.RegisterActivity(testActivityHello)

	env.SetDataConverter(iconverter.NewTestDataConverter())
	env.OnActivity(testActivityHello, mock.Anything, mock.Anything).Return(mockActivity).Twice()

	env.ExecuteWorkflow(workflowFn)

	s.True(env.IsWorkflowCompleted())
	s.NoError(env.GetWorkflowError())
	var result string
	_ = env.GetWorkflowResult(&result)
	s.Equal("mock_world,mock_world1", result)
	env.AssertExpectations(s.T())
}

func (s *WorkflowTestSuiteUnitTest) Test_ActivityMockValues() {
	env := s.NewTestWorkflowEnvironment()
	env.RegisterWorkflow(testWorkflowHello)
	env.RegisterActivity(testActivityHello)

	env.OnActivity(testActivityHello, mock.Anything, mock.Anything).Return("mock_value", nil).Once()
	env.ExecuteWorkflow(testWorkflowHello)

	s.True(env.IsWorkflowCompleted())
	s.NoError(env.GetWorkflowError())
	var result string
	_ = env.GetWorkflowResult(&result)
	s.Equal("mock_value", result)
	env.AssertExpectations(s.T())
}

func (s *WorkflowTestSuiteUnitTest) Test_OnActivityStartedListener() {
	runCount := 100
	workflowFn := func(ctx Context) error {
		ctx = WithActivityOptions(ctx, s.activityOptions)

		for i := 1; i <= runCount; i++ {
			err := ExecuteActivity(ctx, testActivityHello, fmt.Sprintf("msg%d", i)).Get(ctx, nil)
			if err != nil {
				return err
			}
		}
		return nil
	} // END of workflow code

	env := s.NewTestWorkflowEnvironment()
	env.RegisterActivity(testActivityHello)

	var activityCalls []string
	env.SetOnActivityStartedListener(func(activityInfo *ActivityInfo, ctx context.Context, args converter.EncodedValues) {
		var input string
		s.NoError(args.Get(&input))
		activityCalls = append(activityCalls, fmt.Sprintf("%s:%s", activityInfo.ActivityType.Name, input))
	})
	var expectedCalls []string
	for i := 1; i <= runCount; i++ {
		expectedCalls = append(expectedCalls, fmt.Sprintf("testActivityHello:msg%v", i))
	}

	env.ExecuteWorkflow(workflowFn)
	s.True(env.IsWorkflowCompleted())
	s.NoError(env.GetWorkflowError())
	s.Equal(expectedCalls, activityCalls)
}

func (s *WorkflowTestSuiteUnitTest) Test_TimerWorkflow_ClockAutoFastForward() {
	var firedTimerRecord []string
	workflowFn := func(ctx Context) error {
		t1 := NewTimer(ctx, time.Second*5)
		t2 := NewTimer(ctx, time.Second*1)
		t3 := NewTimer(ctx, time.Second*2)
		t4 := NewTimer(ctx, time.Second*5)

		selector := NewSelector(ctx)
		selector.AddFuture(t1, func(f Future) {
			firedTimerRecord = append(firedTimerRecord, "t1")
		}).AddFuture(t2, func(f Future) {
			firedTimerRecord = append(firedTimerRecord, "t2")
		}).AddFuture(t3, func(f Future) {
			firedTimerRecord = append(firedTimerRecord, "t3")
		}).AddFuture(t4, func(f Future) {
			firedTimerRecord = append(firedTimerRecord, "t4")
		})

		selector.Select(ctx)
		selector.Select(ctx)
		selector.Select(ctx)
		selector.Select(ctx)

		return nil
	}

	env := s.NewTestWorkflowEnvironment()
	env.ExecuteWorkflow(workflowFn)

	s.True(env.IsWorkflowCompleted())
	s.NoError(env.GetWorkflowError())
	s.Equal([]string{"t2", "t3", "t1", "t4"}, firedTimerRecord)
}

func (s *WorkflowTestSuiteUnitTest) Test_WorkflowAutoForwardClock() {
	workflowFn := func(ctx Context) (string, error) {
		// Schedule a timer with long duration. In this test, we won't actually wait for that long, because the test suite
		// will auto forward clock when workflow is blocked and there is no running activity.
		f1 := NewTimer(ctx, time.Minute)

		ctx = WithActivityOptions(ctx, s.activityOptions)
		// Execute activity that returns immediately, once the activity returns, the workflow will be blocked on timer
		// and the test suite will auto forward clock to fire the timer.
		f2 := ExecuteActivity(ctx, testActivityHello, "controlled_execution")

		timerErr := f1.Get(ctx, nil) // wait until timer fires
		if timerErr != nil {
			return "", timerErr
		}

		if !f2.IsReady() {
			return "", errors.New("activity is not completed when timer fired")
		}

		var activityResult string
		activityErr := f2.Get(ctx, &activityResult)
		if activityErr != nil {
			return "", activityErr
		}

		return activityResult, nil
	} // END of workflow code

	env := s.NewTestWorkflowEnvironment()
	env.RegisterActivity(testActivityHello)
	env.ExecuteWorkflow(workflowFn)

	s.True(env.IsWorkflowCompleted())
	s.NoError(env.GetWorkflowError())
	var result string
	_ = env.GetWorkflowResult(&result)
	s.Equal("hello_controlled_execution", result)
}

func (s *WorkflowTestSuiteUnitTest) Test_WorkflowMixedClock() {
	workflowFn := func(ctx Context) (string, error) {
		// Schedule a long timer.
		t1 := NewTimer(ctx, time.Minute)

		ctx = WithActivityOptions(ctx, s.activityOptions)
		// Schedule 2 activities, one returns immediately, the other will take 10s to run.
		f1 := ExecuteActivity(ctx, testActivityHello, "controlled_execution")
		f2Ctx, f2Cancel := WithCancel(ctx)
		f2 := ExecuteActivity(f2Ctx, testActivityHeartbeat, time.Second*10)

		err := f1.Get(ctx, nil)
		if err != nil {
			return "", err
		}

		// Schedule a short timer after f1 completed.
		t2 := NewTimer(ctx, time.Millisecond)
		NewSelector(ctx).AddFuture(t2, func(f Future) {
			// when t2 fires, we would cancel f2
			if !f2.IsReady() {
				f2Cancel()
			}
		}).Select(ctx) // wait until t2 fires

		_ = t1.Get(ctx, nil) // wait for the long timer to fire.

		return "expected", nil
	} // END of workflow code

	env := s.NewTestWorkflowEnvironment()
	env.RegisterActivity(testActivityHeartbeat)
	env.RegisterActivity(testActivityHello)

	env.ExecuteWorkflow(workflowFn)

	s.True(env.IsWorkflowCompleted())
	s.NoError(env.GetWorkflowError())
	var result string
	_ = env.GetWorkflowResult(&result)
	s.Equal("expected", result)
}

func (s *WorkflowTestSuiteUnitTest) Test_WorkflowActivityCancellation() {
	stop := make(chan struct{})
	defer close(stop)

	slowStarted := make(chan struct{})
	activityFn := func(ctx context.Context, msg string) (string, error) {
		if msg == "slow" {
			close(slowStarted)

			select {
			case <-ctx.Done():
				return "", ctx.Err()
			case <-stop:
				return "", nil
			}
		}

		<-slowStarted
		return msg, nil
	}

	workflowFn := func(ctx Context) error {
		ctx = WithActivityOptions(ctx, s.activityOptions)

		ctx, cancelHandler := WithCancel(ctx)
		f1 := ExecuteActivity(ctx, activityFn, "fast")
		f2 := ExecuteActivity(ctx, activityFn, "slow")

		NewSelector(ctx).AddFuture(f1, func(f Future) {
			cancelHandler()
		}).AddFuture(f2, func(f Future) {
			cancelHandler()
		}).Select(ctx)

		err := f2.Get(ctx, nil) // verify slow activity is canceled
		if _, ok := err.(*CanceledError); !ok {
			return err
		}
		return nil
	}

	env := s.NewTestWorkflowEnvironment()
	env.RegisterActivity(activityFn)
	activityMap := make(map[string]string) // msg -> activityID
	var completedActivityID, canceledActivityID string
	env.SetOnActivityStartedListener(func(activityInfo *ActivityInfo, ctx context.Context, args converter.EncodedValues) {
		var msg string
		s.NoError(args.Get(&msg))
		activityMap[msg] = activityInfo.ActivityID
	})
	env.SetOnActivityCompletedListener(func(activityInfo *ActivityInfo, result converter.EncodedValue, err error) {
		completedActivityID = activityInfo.ActivityID
	})
	env.SetOnActivityCanceledListener(func(activityInfo *ActivityInfo) {
		canceledActivityID = activityInfo.ActivityID
	})
	env.ExecuteWorkflow(workflowFn)

	s.True(env.IsWorkflowCompleted())
	s.NoError(env.GetWorkflowError())
	s.Equal(activityMap["fast"], completedActivityID)
	s.Equal(activityMap["slow"], canceledActivityID)
}

func (s *WorkflowTestSuiteUnitTest) Test_ActivityWithUserContext() {
	testKey, testValue := testContextKey("test_key"), "test_value"
	userCtx := context.WithValue(context.Background(), testKey, testValue)
	workerOptions := WorkerOptions{}
	workerOptions.BackgroundActivityContext = userCtx

	// inline activity using value passing through user context.
	activityWithUserContext := func(ctx context.Context, keyName testContextKey) (string, error) {
		value := ctx.Value(keyName)
		if value != nil {
			return value.(string), nil
		}
		return "", errors.New("value not found from ctx")
	}

	env := s.NewTestActivityEnvironment()
	env.RegisterActivity(activityWithUserContext)
	env.SetWorkerOptions(workerOptions)
	blob, err := env.ExecuteActivity(activityWithUserContext, testKey)
	s.NoError(err)
	var value string
	_ = blob.Get(&value)
	s.Equal(testValue, value)
}

func (s *WorkflowTestSuiteUnitTest) Test_ActivityWithHeaderContext() {
	// inline activity using value passing through user context.
	activityWithUserContext := func(ctx context.Context) (string, error) {
		value := ctx.Value(contextKey(testHeader))
		if val, ok := value.(string); ok {
			return val, nil
		}
		return "", errors.New("value not found from ctx")
	}

	env := s.NewTestActivityEnvironment()
	env.SetHeader(&commonpb.Header{
		Fields: map[string]*commonpb.Payload{
			testHeader: encodeString(s.T(), "test-data"),
		},
	})
	env.SetContextPropagators([]ContextPropagator{NewKeysPropagator([]string{testHeader})})

	env.RegisterActivity(activityWithUserContext)
	blob, err := env.ExecuteActivity(activityWithUserContext)
	s.NoError(err)
	var value string
	_ = blob.Get(&value)
	s.Equal("test-data", value)
}

func (s *WorkflowTestSuiteUnitTest) Test_CompleteActivity() {
	env := s.NewTestWorkflowEnvironment()
	var activityInfo ActivityInfo
	mockActivity := func(ctx context.Context, msg string) (string, error) {
		activityInfo = GetActivityInfo(ctx)
		env.RegisterDelayedCallback(func() {
			err := env.CompleteActivity(activityInfo.TaskToken, "async_complete", nil)
			s.NoError(err)
		}, time.Minute)
		return "", ErrActivityResultPending
	}

	env.RegisterWorkflow(testWorkflowHello)
	env.RegisterActivity(testActivityHello)
	env.OnActivity(testActivityHello, mock.Anything, mock.Anything).Return(mockActivity).Once()

	env.ExecuteWorkflow(testWorkflowHello)

	s.True(env.IsWorkflowCompleted())
	s.NoError(env.GetWorkflowError())
	env.AssertExpectations(s.T())

	var result string
	_ = env.GetWorkflowResult(&result)
	s.Equal("async_complete", result)
}

func (s *WorkflowTestSuiteUnitTest) Test_ActivityReturnsErrActivityResultPending() {
	env := s.NewTestActivityEnvironment()
	activityFn := func(ctx context.Context) (string, error) {
		return "", ErrActivityResultPending
	}
	env.RegisterActivity(activityFn)
	_, err := env.ExecuteActivity(activityFn)
	s.Equal(ErrActivityResultPending, err)
}

func (s *WorkflowTestSuiteUnitTest) Test_ActivityHeartbeatMock() {
	shouldErrorActivity := false
	activityFn := func(ctx context.Context) error {
		RecordActivityHeartbeat(ctx, "some detail1")
		RecordActivityHeartbeat(ctx, "some detail2")
		RecordActivityHeartbeat(ctx, "some detail3")
		if shouldErrorActivity {
			return fmt.Errorf("error!")
		}
		return nil
	}
	var calls []string
	heartbeatFn := func(info *ActivityInfo, details converter.EncodedValues) {
		var detail string
		if err := details.Get(&detail); err != nil {
			panic(err)
		}
		calls = append(calls, detail)
	}
	// Test that without activity erroring, only the first heartbeat recorded
	env := s.NewTestActivityEnvironment()
	env.RegisterActivity(activityFn)
	env.SetOnActivityHeartbeatListener(heartbeatFn)
	_, err := env.ExecuteActivity(activityFn)
	s.NoError(err)
	s.Equal(calls, []string{"some detail1"})
	// Test that with activity erroring, first and last heartbeat recorded
	calls, shouldErrorActivity = nil, true
	env = s.NewTestActivityEnvironment()
	env.RegisterActivity(activityFn)
	env.SetOnActivityHeartbeatListener(heartbeatFn)
	_, err = env.ExecuteActivity(activityFn)
	s.Error(err)
	s.Equal(calls, []string{"some detail1", "some detail3"})
}

func (s *WorkflowTestSuiteUnitTest) Test_WorkflowHeartbeatMock() {
	shouldErrorActivity := false
	activityFn := func(ctx context.Context) error {
		RecordActivityHeartbeat(ctx, "some detail1")
		RecordActivityHeartbeat(ctx, "some detail2")
		RecordActivityHeartbeat(ctx, "some detail3")
		if shouldErrorActivity {
			return fmt.Errorf("error!")
		}
		return nil
	}
	var calls []string
	heartbeatFn := func(info *ActivityInfo, details converter.EncodedValues) {
		var detail string
		if err := details.Get(&detail); err != nil {
			panic(err)
		}
		calls = append(calls, detail)
	}
	workflowFn := func(ctx Context) error {
		ctx = WithActivityOptions(ctx, ActivityOptions{
			ScheduleToCloseTimeout: 10 * time.Second,
			RetryPolicy:            &RetryPolicy{MaximumAttempts: 1},
		})
		f := ExecuteActivity(ctx, activityFn)
		return f.Get(ctx, nil)
	}
	// Test that without activity erroring, only the first heartbeat recorded
	env := s.NewTestWorkflowEnvironment()
	env.RegisterActivity(activityFn)
	env.SetOnActivityHeartbeatListener(heartbeatFn)
	env.ExecuteWorkflow(workflowFn)
	s.True(env.IsWorkflowCompleted())
	s.NoError(env.GetWorkflowError())
	s.Equal(calls, []string{"some detail1"})
	// Test that with activity erroring, first and last heartbeat recorded
	calls, shouldErrorActivity = nil, true
	env = s.NewTestWorkflowEnvironment()
	env.RegisterActivity(activityFn)
	env.SetOnActivityHeartbeatListener(heartbeatFn)
	env.ExecuteWorkflow(workflowFn)
	s.True(env.IsWorkflowCompleted())
	s.Error(env.GetWorkflowError())
	s.Equal(calls, []string{"some detail1", "some detail3"})
}

func (s *WorkflowTestSuiteUnitTest) Test_WorkflowCancellation() {
	workflowFn := func(ctx Context) error {
		ctx = WithActivityOptions(ctx, s.activityOptions)
		f := ExecuteActivity(ctx, testActivityHeartbeat, "msg1", time.Second*10)
		err := f.Get(ctx, nil) // wait for result
		return err
	}

	env := s.NewTestWorkflowEnvironment()
	// Register a delayed callback using workflow timer internally. The callback will be called when workflow clock passed
	// by the specified delay duration. The test suite enables the auto clock forwarding when workflow is blocked and no
	// activities are running. However, if there are running activities, test suite's workflow clock will move forward at
	// the real wall clock pace. In this test case, the activity is configured to run for 10s, so the workflow will be
	// blocked. But after 1ms, the registered callback will be invoked, which will request to cancel the workflow.
	env.RegisterDelayedCallback(func() {
		env.CancelWorkflow()
	}, time.Millisecond)

	env.RegisterActivity(testActivityHeartbeat)

	env.ExecuteWorkflow(workflowFn)

	s.True(env.IsWorkflowCompleted())
	err := env.GetWorkflowError()
	s.Error(err)

	var workflowErr *WorkflowExecutionError
	s.True(errors.As(err, &workflowErr))

	err = errors.Unwrap(workflowErr)
	var err1 *CanceledError
	s.True(errors.As(err, &err1))
}

func (s *WorkflowTestSuiteUnitTest) Test_ChildWorkflowCancellation() {
	childWorkflowFn := func(ctx Context) error {
		ctx = WithActivityOptions(ctx, s.activityOptions)
		f := ExecuteActivity(ctx, testActivityHeartbeat, "msg1", time.Second*10)
		err := f.Get(ctx, nil) // wait for result
		return err
	}

	childID := "child_workflow_id"
	workflowFn := func(ctx Context) (string, error) {
		ctx = WithChildWorkflowOptions(ctx, ChildWorkflowOptions{
			WorkflowID: childID,
		})
		err := ExecuteChildWorkflow(ctx, childWorkflowFn).Get(ctx, nil)
		if err != nil {
			return err.Error(), nil
		}
		return "", nil
	}

	env := s.NewTestWorkflowEnvironment()
	env.RegisterDelayedCallback(func() {
		env.CancelWorkflowByID(childID, "")
	}, time.Second)

	env.RegisterWorkflow(childWorkflowFn)
	env.RegisterActivity(testActivityHeartbeat)

	env.ExecuteWorkflow(workflowFn)

	s.True(env.IsWorkflowCompleted())
	err := env.GetWorkflowError()
	s.NoError(err)

	var res string
	s.NoError(env.GetWorkflowResult(&res))
	s.Contains(res, "canceled")
}

func testWorkflowHello(ctx Context) (string, error) {
	ao := ActivityOptions{
		ScheduleToStartTimeout: time.Minute,
		StartToCloseTimeout:    time.Minute,
		HeartbeatTimeout:       20 * time.Second,
	}
	ctx = WithActivityOptions(ctx, ao)

	var result string
	err := ExecuteActivity(ctx, testActivityHello, "world").Get(ctx, &result)
	if err != nil {
		return "", err
	}
	return result, nil
}

func testWorkflowHelloContinueAsNew(ctx Context, count int) (string, error) {
	ao := ActivityOptions{
		ScheduleToStartTimeout: time.Minute,
		StartToCloseTimeout:    time.Minute,
		HeartbeatTimeout:       20 * time.Second,
	}
	ctx = WithActivityOptions(ctx, ao)

	var result string
	err := ExecuteActivity(ctx, testActivityHello, "world").Get(ctx, &result)
	if err != nil {
		return "", err
	}
	if count > 0 {
		return "", NewContinueAsNewError(ctx, testWorkflowHelloContinueAsNew, count-1)
	}
	return result, nil
}

func testWorkflowCancelled(ctx Context) error {
	_ = NewTimer(ctx, 20*time.Minute)
	return NewCanceledError()
}

func testWorkflowContext(ctx Context) (string, error) {
	value := ctx.Value(contextKey(testHeader))
	if val, ok := value.(string); ok {
		return val, nil
	}
	return "", fmt.Errorf("context did not propagate to workflow")
}

func testActivityHello(_ context.Context, msg string) (string, error) {
	return "hello" + "_" + msg, nil
}

func testActivityContext(ctx context.Context) (string, error) {
	value := ctx.Value(contextKey(testHeader))
	if val, ok := value.(string); ok {
		return val, nil
	}
	return "", fmt.Errorf("context did not propagate to workflow")
}

func testActivityCanceled(ctx context.Context) (int32, error) {
	info := GetActivityInfo(ctx)
	if info.Attempt < 3 {
		return int32(-1), NewCanceledError("details")
	}
	return info.Attempt, nil
}

func testWorkflowHeartbeat(ctx Context, msg string, waitTime time.Duration) (string, error) {
	ao := ActivityOptions{
		ScheduleToStartTimeout: time.Minute,
		StartToCloseTimeout:    time.Minute,
		HeartbeatTimeout:       20 * time.Second,
	}
	ctx = WithActivityOptions(ctx, ao)

	var result string
	err := ExecuteActivity(ctx, testActivityHeartbeat, msg, waitTime).Get(ctx, &result)
	if err != nil {
		return "", err
	}
	return result, nil
}

func testActivityHeartbeat(ctx context.Context, msg string, waitTime time.Duration) (string, error) {
	GetActivityLogger(ctx).Info("testActivityHeartbeat start", "msg", msg, "waitTime", waitTime)

	currWaitTime := time.Duration(0)
	for currWaitTime < waitTime {
		RecordActivityHeartbeat(ctx)
		select {
		case <-ctx.Done():
			// We have been canceled.
			return "", ctx.Err()
		default:
			// We are not canceled yet.
		}

		sleepDuration := time.Second
		if currWaitTime+sleepDuration > waitTime {
			sleepDuration = waitTime - currWaitTime
		}
		time.Sleep(sleepDuration)
		currWaitTime += sleepDuration
	}

	return "heartbeat_" + msg, nil
}

func (s *WorkflowTestSuiteUnitTest) Test_SideEffect() {
	value := 12345
	workflowFn := func(ctx Context) error {
		ctx = WithActivityOptions(ctx, s.activityOptions)
		se := SideEffect(ctx, func(ctx Context) any {
			return value
		})
		var v int
		if err := se.Get(&v); err != nil {
			return err
		}
		if v != value {
			return errors.New("unexpected")
		}
		f := ExecuteActivity(ctx, testActivityHello, "msg1")
		err := f.Get(ctx, nil) // wait for result
		return err
	}

	env := s.NewTestWorkflowEnvironment()
	env.RegisterActivity(testActivityHello)

	env.ExecuteWorkflow(workflowFn)

	s.True(env.IsWorkflowCompleted())
	s.Nil(env.GetWorkflowError())
}

func (s *WorkflowTestSuiteUnitTest) Test_OnSideEffectAndActivityMock() {
	workflowFn := func(ctx Context) (string, error) {
		ctx = WithActivityOptions(ctx, s.activityOptions)
		se := SideEffectWithOptions(ctx, SideEffectOptions{Summary: "side-effect"}, func(ctx Context) any {
			return "real-side-effect"
		})
		var seVal string
		if err := se.Get(&seVal); err != nil {
			return "", err
		}
		var actVal string
		if err := ExecuteActivity(ctx, testActivityHello, "msg1").Get(ctx, &actVal); err != nil {
			return "", err
		}
		return seVal + ":" + actVal, nil
	}

	env := s.NewTestWorkflowEnvironment()
	env.RegisterActivity(testActivityHello)

	env.OnSideEffect().Return("mock-side-effect").Once()
	env.OnActivity(testActivityHello, mock.Anything, "msg1").Return("mock-activity", nil).Once()

	env.ExecuteWorkflow(workflowFn)

	var result string
	s.NoError(env.GetWorkflowResult(&result))
	s.Equal("mock-side-effect:mock-activity", result)
	env.AssertExpectations(s.T())
}

func (s *WorkflowTestSuiteUnitTest) Test_OnMutableSideEffect() {
	workflowFn := func(ctx Context) (string, error) {
		equals := func(a, b any) bool { return a == b }
		me := MutableSideEffect(ctx, "config-id", func(ctx Context) any {
			return "real-config"
		}, equals)
		var val string
		if err := me.Get(&val); err != nil {
			return "", err
		}
		return val, nil
	}

	env := s.NewTestWorkflowEnvironment()
	env.OnMutableSideEffect("config-id").Return("mock-config").Once()

	env.ExecuteWorkflow(workflowFn)

	var result string
	s.NoError(env.GetWorkflowResult(&result))
	s.Equal("mock-config", result)
	env.AssertExpectations(s.T())
}

func (s *WorkflowTestSuiteUnitTest) Test_MutableSideEffect_HonorsEqualsFunc() {
	// The test environment must honor the user-supplied equals function the same
	// way the real worker does: a new value is only recorded when equals reports
	// a change. See https://github.com/temporalio/sdk-go/issues/2109.
	workflowFn := func(ctx Context) ([]int, error) {
		var alwaysEqual = func(a, b any) bool { return true }
		var neverEqual = func(a, b any) bool { return false }

		get := func(v converter.EncodedValue) int {
			var out int
			s.NoError(v.Get(&out))
			return out
		}

		// equals always true: value stays pinned to the first (1), not 2.
		pinnedFirst := get(MutableSideEffect(ctx, "pinned",
			func(ctx Context) any { return 1 }, alwaysEqual))
		pinnedSecond := get(MutableSideEffect(ctx, "pinned",
			func(ctx Context) any { return 2 }, alwaysEqual))

		// equals always false: value updates on every call.
		changedFirst := get(MutableSideEffect(ctx, "changed",
			func(ctx Context) any { return 10 }, neverEqual))
		changedSecond := get(MutableSideEffect(ctx, "changed",
			func(ctx Context) any { return 20 }, neverEqual))
		// The previous call must have stored 20 as the new baseline. With equals
		// true, this returns that stored baseline (20), not the newly computed 30.
		// An implementation that returns the changed value but forgets to store it
		// would keep a stale baseline (10) and return 10 here.
		changedThird := get(MutableSideEffect(ctx, "changed",
			func(ctx Context) any { return 30 }, alwaysEqual))

		return []int{pinnedFirst, pinnedSecond, changedFirst, changedSecond, changedThird}, nil
	}

	env := s.NewTestWorkflowEnvironment()
	env.ExecuteWorkflow(workflowFn)

	s.True(env.IsWorkflowCompleted())
	s.NoError(env.GetWorkflowError())
	var result []int
	s.NoError(env.GetWorkflowResult(&result))
	s.Equal([]int{1, 1, 10, 20, 20}, result)
}

func (s *WorkflowTestSuiteUnitTest) Test_LongRunningSideEffect() {
	workflowFn := func(ctx Context) error {
		// Sleep for 2 seconds would trigger deadlock detection timeout if we wouldn't override it below.
		time.Sleep(2 * time.Second)
		return nil
	}
	env := s.NewTestWorkflowEnvironment()
	// Override deadlock detection timeout to allow 2 second sleep.
	env.SetWorkerOptions(WorkerOptions{DeadlockDetectionTimeout: 3 * time.Second})
	env.ExecuteWorkflow(workflowFn)
	s.True(env.IsWorkflowCompleted())
	s.Nil(env.GetWorkflowError())
}

func (s *WorkflowTestSuiteUnitTest) Test_SideEffect_WithVersion() {
	workflowFn := func(ctx Context) error {
		ctx = WithActivityOptions(ctx, s.activityOptions)

		qerr := SetQueryHandler(ctx, "test-query", func() (string, error) {
			return "queryresult", nil
		})

		if qerr != nil {
			return qerr
		}
		var uniqueID *string

		v := GetVersion(ctx, "UniqueID", DefaultVersion, 1)
		if v == 1 {
			encodedUID := SideEffect(ctx, func(ctx Context) any {
				return "TEST-UNIQUE-ID"
			})
			err := encodedUID.Get(&uniqueID)
			if err != nil {
				return err
			}
		}

		f := ExecuteActivity(ctx, testActivityHello, "msg1")
		err := f.Get(ctx, nil) // wait for result
		return err
	}

	env := s.NewTestWorkflowEnvironment()
	env.RegisterActivity(testActivityHello)

	env.ExecuteWorkflow(workflowFn)
	_, err := env.QueryWorkflow("test-query")
	s.NoError(err)

	s.True(env.IsWorkflowCompleted())
	s.Nil(env.GetWorkflowError())
}

func (s *WorkflowTestSuiteUnitTest) Test_ChildWorkflow_Basic() {
	workflowFn := func(ctx Context) (string, error) {
		ctx = WithActivityOptions(ctx, s.activityOptions)
		var helloActivityResult string
		err := ExecuteActivity(ctx, testActivityHello, "activity").Get(ctx, &helloActivityResult)
		if err != nil {
			return "", err
		}

		cwo := ChildWorkflowOptions{WorkflowRunTimeout: time.Minute}
		ctx = WithChildWorkflowOptions(ctx, cwo)
		var helloWorkflowResult string
		err = ExecuteChildWorkflow(ctx, testWorkflowHello).Get(ctx, &helloWorkflowResult)
		if err != nil {
			return "", err
		}

		return helloActivityResult + " " + helloWorkflowResult, nil
	}

	env := s.NewTestWorkflowEnvironment()
	env.RegisterWorkflow(testWorkflowHello)
	env.RegisterActivity(testActivityHello)
	env.ExecuteWorkflow(workflowFn)

	s.True(env.IsWorkflowCompleted())
	s.NoError(env.GetWorkflowError())
	var actualResult string
	s.NoError(env.GetWorkflowResult(&actualResult))
	s.Equal("hello_activity hello_world", actualResult)
}

func (s *WorkflowTestSuiteUnitTest) Test_ChildWorkflow_ContinueAsNew() {
	workflowFn := func(ctx Context) (string, error) {
		ctx = WithActivityOptions(ctx, s.activityOptions)
		var helloActivityResult string
		err := ExecuteActivity(ctx, testActivityHello, "activity").Get(ctx, &helloActivityResult)
		if err != nil {
			return "", err
		}

		cwo := ChildWorkflowOptions{WorkflowRunTimeout: time.Minute}
		ctx = WithChildWorkflowOptions(ctx, cwo)
		var helloWorkflowResult string
		err = ExecuteChildWorkflow(ctx, testWorkflowHelloContinueAsNew, 1).Get(ctx, &helloWorkflowResult)
		if err != nil {
			return "", err
		}

		return helloActivityResult + " " + helloWorkflowResult, nil
	}

	env := s.NewTestWorkflowEnvironment()
	env.RegisterWorkflow(testWorkflowHelloContinueAsNew)
	env.RegisterActivity(testActivityHello)
	env.ExecuteWorkflow(workflowFn)

	s.True(env.IsWorkflowCompleted())
	s.NoError(env.GetWorkflowError())
	var actualResult string
	s.NoError(env.GetWorkflowResult(&actualResult))
	s.Equal("hello_activity hello_world", actualResult)
}

func (s *WorkflowTestSuiteUnitTest) Test_ChildWorkflow_BasicWithDataConverter() {
	workflowFn := func(ctx Context) (string, error) {
		ctx = WithActivityOptions(ctx, s.activityOptions)
		var helloActivityResult string
		err := ExecuteActivity(ctx, testActivityHello, "activity").Get(ctx, &helloActivityResult)
		if err != nil {
			return "", err
		}

		cwo := ChildWorkflowOptions{WorkflowRunTimeout: time.Minute}
		ctx = WithChildWorkflowOptions(ctx, cwo)
		var helloWorkflowResult string
		ctx = WithDataConverter(ctx, iconverter.NewTestDataConverter())
		err = ExecuteChildWorkflow(ctx, testWorkflowHello).Get(ctx, &helloWorkflowResult)
		if err != nil {
			return "", err
		}

		return helloActivityResult + " " + helloWorkflowResult, nil
	}

	env := s.NewTestWorkflowEnvironment()
	env.RegisterWorkflow(testWorkflowHello)
	env.RegisterActivity(testActivityHello)

	env.ExecuteWorkflow(workflowFn)

	s.True(env.IsWorkflowCompleted())
	s.NoError(env.GetWorkflowError())
	var actualResult string
	s.NoError(env.GetWorkflowResult(&actualResult))
	s.Equal("hello_activity hello_world", actualResult)
}

func (s *WorkflowTestSuiteUnitTest) Test_ChildWorkflowCancel() {
	workflowFn := func(ctx Context) error {
		cwo := ChildWorkflowOptions{
			WorkflowRunTimeout:  time.Minute,
			WaitForCancellation: true,
		}
		ctx = WithChildWorkflowOptions(ctx, cwo)
		ctx1, cancel1 := WithCancel(ctx)
		ctx2, cancel2 := WithCancel(ctx)
		f1 := ExecuteChildWorkflow(ctx1, testWorkflowHeartbeat, "fast", time.Millisecond)
		f2 := ExecuteChildWorkflow(ctx2, testWorkflowHeartbeat, "slow", time.Hour)

		NewSelector(ctx).AddFuture(f1, func(f Future) {
			cancel2()
		}).AddFuture(f2, func(f Future) {
			cancel1()
		}).Select(ctx)

		return nil
	}

	env := s.NewTestWorkflowEnvironment()
	env.RegisterWorkflow(testWorkflowHeartbeat)
	env.RegisterActivity(testActivityHeartbeat)

	env.ExecuteWorkflow(workflowFn)

	s.True(env.IsWorkflowCompleted())
	s.Nil(env.GetWorkflowError())
}

func (s *WorkflowTestSuiteUnitTest) Test_ChildWorkflow_Mock() {
	workflowFn := func(ctx Context) (string, error) {
		ctx = WithActivityOptions(ctx, s.activityOptions)
		var helloActivityResult string
		err := ExecuteActivity(ctx, testActivityHello, "activity").Get(ctx, &helloActivityResult)
		if err != nil {
			return "", err
		}

		cwo := ChildWorkflowOptions{WorkflowRunTimeout: time.Minute}
		ctx = WithChildWorkflowOptions(ctx, cwo)
		var helloWorkflowResult string
		err = ExecuteChildWorkflow(ctx, testWorkflowHello).Get(ctx, &helloWorkflowResult)
		if err != nil {
			return "", err
		}
		var heartbeatWorkflowResult string
		err = ExecuteChildWorkflow(ctx, testWorkflowHeartbeat, "slow", time.Hour).Get(ctx, &heartbeatWorkflowResult)
		if err != nil {
			return "", err
		}

		return helloActivityResult + " " + helloWorkflowResult + " " + heartbeatWorkflowResult, nil
	}

	env := s.NewTestWorkflowEnvironment()
	env.RegisterWorkflow(testWorkflowHello)
	env.RegisterWorkflow(testWorkflowHeartbeat)
	env.RegisterActivity(testActivityHeartbeat)
	env.RegisterActivity(testActivityHello)

	env.OnActivity(testActivityHello, mock.Anything, mock.Anything).Return("mock_msg", nil)
	env.OnWorkflow(testWorkflowHeartbeat, mock.Anything, mock.Anything, mock.Anything).
		Return("mock_heartbeat", nil)
	env.ExecuteWorkflow(workflowFn)

	s.True(env.IsWorkflowCompleted())
	s.NoError(env.GetWorkflowError())
	var actualResult string
	s.NoError(env.GetWorkflowResult(&actualResult))
	s.Equal("mock_msg mock_msg mock_heartbeat", actualResult)
}

// Test_ChildWorkflow_Mock_Panic_GetChildWorkflowExecution verifies that
// ExecuteChildWorkflow(...).GetChildWorkflowExecution().Get() doesn't block forever when mock panics
func (s *WorkflowTestSuiteUnitTest) Test_ChildWorkflow_Mock_Panic_GetChildWorkflowExecution() {
	workflowFn := func(ctx Context) (string, error) {
		cwo := ChildWorkflowOptions{WorkflowRunTimeout: time.Minute}
		ctx = WithChildWorkflowOptions(ctx, cwo)
		var helloWorkflowResult string
		childWorkflow := ExecuteChildWorkflow(ctx, testWorkflowHello)
		_ = childWorkflow.GetChildWorkflowExecution().Get(ctx, nil)
		err := childWorkflow.Get(ctx, &helloWorkflowResult)
		if err != nil {
			return "", err
		}
		return helloWorkflowResult, nil
	}

	env := s.NewTestWorkflowEnvironment()
	env.RegisterWorkflow(testWorkflowHello)
	env.OnWorkflow(testWorkflowHello, mock.Anything, mock.Anything, mock.Anything).
		Return("mock_result", nil, "extra_argument") // extra arg causes panic
	env.ExecuteWorkflow(workflowFn)

	s.True(env.IsWorkflowCompleted())
	err := env.GetWorkflowError()
	s.Error(err)
	var workflowErr *WorkflowExecutionError
	s.True(errors.As(err, &workflowErr))

	err = errors.Unwrap(workflowErr)
	var childWorkflowErr *ChildWorkflowExecutionError
	s.True(errors.As(err, &childWorkflowErr))

	err = errors.Unwrap(childWorkflowErr)
	var err1 *PanicError
	s.True(errors.As(err, &err1))
	s.Equal("mock of testWorkflowHello has incorrect number of returns, expected 2, but actual is 3", err1.Error())
}

// Test_NestedChildWorkflow_RootWorkflowExecution verifies RootWorkflowExecution
// is correctly propagated through nested child workflows.
func (s *WorkflowTestSuiteUnitTest) Test_NestedChildWorkflow_RootWorkflowExecution() {
	// Capture workflow execution info
	captureInfo := func(ctx Context) WorkflowExecution {
		info := GetWorkflowInfo(ctx)
		if info.RootWorkflowExecution != nil {
			return *info.RootWorkflowExecution
		}
		return WorkflowExecution{}
	}

	// Grandchild workflow
	grandchildWF := func(ctx Context) (WorkflowExecution, error) {
		return captureInfo(ctx), nil
	}

	// Child workflow that spawns grandchild
	childWF := func(ctx Context) ([]WorkflowExecution, error) {
		childRoot := captureInfo(ctx)
		ctx = WithChildWorkflowOptions(ctx, ChildWorkflowOptions{WorkflowRunTimeout: time.Minute})
		var grandchildRoot WorkflowExecution
		err := ExecuteChildWorkflow(ctx, grandchildWF).Get(ctx, &grandchildRoot)
		return []WorkflowExecution{childRoot, grandchildRoot}, err
	}

	// Parent workflow that spawns child
	parentWF := func(ctx Context) ([]WorkflowExecution, error) {
		info := GetWorkflowInfo(ctx)
		ctx = WithChildWorkflowOptions(ctx, ChildWorkflowOptions{WorkflowRunTimeout: time.Minute})
		var results []WorkflowExecution
		err := ExecuteChildWorkflow(ctx, childWF).Get(ctx, &results)
		// Prepend parent's execution for verification
		return append([]WorkflowExecution{info.WorkflowExecution}, results...), err
	}

	env := s.NewTestWorkflowEnvironment()
	env.RegisterWorkflow(grandchildWF)
	env.RegisterWorkflow(childWF)
	env.RegisterWorkflow(parentWF)
	env.ExecuteWorkflow(parentWF)

	s.True(env.IsWorkflowCompleted())
	s.NoError(env.GetWorkflowError())

	var results []WorkflowExecution
	s.NoError(env.GetWorkflowResult(&results))
	s.Len(results, 3)

	parentExec := results[0]
	childRoot := results[1]
	grandchildRoot := results[2]

	// Child and grandchild should both point to parent as root
	s.Equal(parentExec.ID, childRoot.ID, "Child's RootWorkflowExecution should point to parent")
	s.Equal(parentExec.ID, grandchildRoot.ID, "Grandchild's RootWorkflowExecution should point to root (parent), not child")
}

func (s *WorkflowTestSuiteUnitTest) Test_ChildWorkflow_StartFailed() {
	workflowFn := func(ctx Context) (string, error) {
		cwo := ChildWorkflowOptions{WorkflowRunTimeout: time.Minute}
		ctx = WithChildWorkflowOptions(ctx, cwo)
		err := ExecuteChildWorkflow(ctx, testWorkflowHello).GetChildWorkflowExecution().Get(ctx, nil)
		if err != nil {
			return "", errors.New("fail to start child")
		}

		return "should-not-go-here", nil
	}

	env := s.NewTestWorkflowEnvironment()
	env.RegisterWorkflow(testWorkflowHello)
	env.OnWorkflow(testWorkflowHello, mock.Anything).Return("", ErrMockStartChildWorkflowFailed)
	env.ExecuteWorkflow(workflowFn)

	s.True(env.IsWorkflowCompleted())
	err := env.GetWorkflowError()
	s.Error(err)
	var workflowErr *WorkflowExecutionError
	s.True(errors.As(err, &workflowErr))

	err = errors.Unwrap(workflowErr)
	var err1 *ApplicationError
	s.True(errors.As(err, &err1))
	s.Equal("fail to start child", err1.Error())
}

func (s *WorkflowTestSuiteUnitTest) Test_ChildWorkflow_Listener() {
	workflowFn := func(ctx Context) (string, error) {
		ctx = WithActivityOptions(ctx, s.activityOptions)
		var helloActivityResult string
		err := ExecuteActivity(ctx, testActivityHello, "activity").Get(ctx, &helloActivityResult)
		if err != nil {
			return "", err
		}

		cwo := ChildWorkflowOptions{WorkflowRunTimeout: time.Minute}
		ctx = WithChildWorkflowOptions(ctx, cwo)
		var helloWorkflowResult string
		err = ExecuteChildWorkflow(ctx, testWorkflowHello).Get(ctx, &helloWorkflowResult)
		if err != nil {
			return "", err
		}

		return helloActivityResult + " " + helloWorkflowResult, nil
	}

	env := s.NewTestWorkflowEnvironment()
	env.RegisterWorkflow(testWorkflowHello)
	env.RegisterActivity(testActivityHello)

	var childWorkflowName, childWorkflowResult string
	env.SetOnChildWorkflowStartedListener(func(workflowInfo *WorkflowInfo, ctx Context, args converter.EncodedValues) {
		childWorkflowName = workflowInfo.WorkflowType.Name
	})
	env.SetOnChildWorkflowCompletedListener(func(workflowInfo *WorkflowInfo, result converter.EncodedValue, err error) {
		s.NoError(err)
		s.NoError(result.Get(&childWorkflowResult))
	})
	env.ExecuteWorkflow(workflowFn)

	s.True(env.IsWorkflowCompleted())
	s.NoError(env.GetWorkflowError())
	var actualResult string
	s.NoError(env.GetWorkflowResult(&actualResult))
	s.Equal("hello_activity hello_world", actualResult)
	s.Equal("hello_world", childWorkflowResult)
	s.Equal("testWorkflowHello", childWorkflowName)
}

func (s *WorkflowTestSuiteUnitTest) Test_ChildWorkflow_Clock() {
	expected := []string{
		"child: activity completed",
		"parent: 1m timer fired",
		"parent: 10m timer fired",
		"child: 1h timer fired",
		"parent: child completed",
	}

	var history []string
	mutex := sync.Mutex{}
	addHistory := func(event string) {
		mutex.Lock()
		history = append(history, event)
		mutex.Unlock()
	}
	childWorkflowFn := func(ctx Context) error {
		t1 := NewTimer(ctx, time.Hour)
		ctx = WithActivityOptions(ctx, s.activityOptions)
		f1 := ExecuteActivity(ctx, testActivityHello, "from child workflow")

		selector := NewSelector(ctx)
		selector.AddFuture(t1, func(f Future) {
			addHistory("child: 1h timer fired")
		}).AddFuture(f1, func(f Future) {
			addHistory("child: activity completed")
		})

		selector.Select(ctx)
		selector.Select(ctx)

		_ = t1.Get(ctx, nil)
		_ = f1.Get(ctx, nil)

		return nil
	}

	workflowFn := func(ctx Context) error {
		t1 := NewTimer(ctx, time.Minute)
		t2 := NewTimer(ctx, time.Minute*10)

		cwo := ChildWorkflowOptions{WorkflowRunTimeout: time.Hour * 2}
		ctx = WithChildWorkflowOptions(ctx, cwo)
		f1 := ExecuteChildWorkflow(ctx, childWorkflowFn)

		selector := NewSelector(ctx)
		selector.AddFuture(f1, func(f Future) {
			addHistory("parent: child completed")
		}).AddFuture(t1, func(f Future) {
			addHistory("parent: 1m timer fired")
		}).AddFuture(t2, func(f Future) {
			addHistory("parent: 10m timer fired")
		})

		selector.Select(ctx)
		selector.Select(ctx)
		selector.Select(ctx)

		return nil
	}

	env := s.NewTestWorkflowEnvironment()
	env.RegisterWorkflow(childWorkflowFn)
	env.RegisterActivity(testActivityHello)

	env.ExecuteWorkflow(workflowFn)

	s.True(env.IsWorkflowCompleted())
	s.NoError(env.GetWorkflowError())
	s.Equal(expected, history)
}

func (s *WorkflowTestSuiteUnitTest) Test_ChildWorkflow_Abandon() {
	helloActivityFn := func(ctx context.Context, name string) (string, error) {
		return "Hello " + name + " from activity!", nil
	}

	childWorkflowFn := func(ctx Context, name string) (string, error) {
		ao := ActivityOptions{StartToCloseTimeout: time.Minute}
		ctx = WithActivityOptions(ctx, ao)
		var activityResult string
		if err := ExecuteActivity(ctx, helloActivityFn, name).Get(ctx, &activityResult); err != nil {
			return "", err
		}
		return "Child workflow: " + activityResult, nil
	}

	parentWorkflowFn := func(ctx Context) error {
		logger := GetLogger(ctx)

		cwo := ChildWorkflowOptions{
			ParentClosePolicy: enumspb.PARENT_CLOSE_POLICY_ABANDON,
		}
		ctx = WithChildWorkflowOptions(ctx, cwo)

		childFuture := ExecuteChildWorkflow(ctx, childWorkflowFn, "World")
		var childWE WorkflowExecution
		err := childFuture.GetChildWorkflowExecution().Get(ctx, &childWE)
		if err != nil {
			logger.Error("Parent execution received child start failure.", "Error", err)
			return err
		}

		logger.Info("Parent execution completed.", "Result", childWE)
		// return before child workflow complete
		return nil
	}

	env := s.NewTestWorkflowEnvironment()
	env.RegisterActivity(helloActivityFn)
	env.RegisterWorkflow(childWorkflowFn)
	env.RegisterWorkflow(parentWorkflowFn)

	env.OnActivity(helloActivityFn, mock.Anything, mock.Anything).Return("hello mock", nil)
	env.ExecuteWorkflow(parentWorkflowFn)

	s.True(env.IsWorkflowCompleted())
	s.NoError(env.GetWorkflowError())

	// verify that the mock is called once
	env.AssertExpectations(s.T())
}

func (s *WorkflowTestSuiteUnitTest) Test_ChildWorkflow_RequestCancel() {
	var childResult error
	childWorkflowFn := func(ctx Context) error {
		// this would return cancelError if workflow is requested to cancel.
		childResult = Sleep(ctx, time.Second)
		return childResult
	}

	parentWorkflowFn := func(ctx Context) error {
		cwo := ChildWorkflowOptions{
			ParentClosePolicy: enumspb.PARENT_CLOSE_POLICY_REQUEST_CANCEL,
		}
		ctx = WithChildWorkflowOptions(ctx, cwo)
		err := ExecuteChildWorkflow(ctx, childWorkflowFn).GetChildWorkflowExecution().Get(ctx, nil)
		if err != nil {
			return err
		}
		// return before child workflow complete
		return nil
	}

	env := s.NewTestWorkflowEnvironment()
	env.RegisterWorkflow(childWorkflowFn)
	env.RegisterWorkflow(parentWorkflowFn)

	env.ExecuteWorkflow(parentWorkflowFn)

	s.True(env.IsWorkflowCompleted())
	s.NoError(env.GetWorkflowError())

	// verify child workflow is cancelled
	s.True(IsCanceledError(childResult))

	env.AssertExpectations(s.T())
}

func (s *WorkflowTestSuiteUnitTest) Test_ChildWorkflow_Terminated() {
	var checkedError error
	childOfChildWorkflowFn := func(ctx Context) error {
		// this will not return as we expect this workflow to be terminated, checkedError would be nil
		checkedError = Sleep(ctx, time.Second)
		return checkedError
	}

	childOfChildWorkflowID := "CHILD-OF-CHILD-ID"
	childWorkflowFn := func(ctx Context) error {
		cwo := ChildWorkflowOptions{
			WorkflowID:        childOfChildWorkflowID,
			ParentClosePolicy: enumspb.PARENT_CLOSE_POLICY_TERMINATE,
		}
		ctx = WithChildWorkflowOptions(ctx, cwo)
		err := ExecuteChildWorkflow(ctx, childOfChildWorkflowFn).GetChildWorkflowExecution().Get(ctx, nil)
		if err != nil {
			return err
		}
		// return before child workflow complete
		return nil
	}

	childWorkflowID := "CHILD-WORKFLOW-ID"
	rootWorkflowFn := func(ctx Context) error {
		cwo := ChildWorkflowOptions{
			WorkflowID: childWorkflowID,
		}
		ctx = WithChildWorkflowOptions(ctx, cwo)
		childFuture := ExecuteChildWorkflow(ctx, childWorkflowFn)
		err := childFuture.GetChildWorkflowExecution().Get(ctx, nil)
		if err != nil {
			return err
		}
		err = childFuture.Get(ctx, nil) // wait until child workflow completed
		if err != nil {
			return err
		}

		err = Sleep(ctx, time.Minute) // sleep longer than childOfChildWorkflowFn
		return err                    // would expect this to be nil
	}

	env := s.NewTestWorkflowEnvironment()
	env.RegisterWorkflow(childOfChildWorkflowFn)
	env.RegisterWorkflow(childWorkflowFn)
	env.RegisterWorkflow(rootWorkflowFn)

	env.ExecuteWorkflow(rootWorkflowFn)

	s.True(env.IsWorkflowCompleted())
	// root workflow no error
	s.NoError(env.GetWorkflowError())
	// child workflow no error
	s.NoError(env.GetWorkflowErrorByID(childWorkflowID))
	// verify childOfChild workflow is terminated
	s.IsType(&TerminatedError{}, env.GetWorkflowErrorByID(childOfChildWorkflowID))
	// verify checkedError is nil, because workflow is terminated so worker won't see the last workflow task.
	s.Nil(checkedError)
}

func (s *WorkflowTestSuiteUnitTest) Test_MockActivityWait() {
	workflowFn := func(ctx Context) error {
		t1 := NewTimer(ctx, time.Hour)
		ctx = WithActivityOptions(ctx, s.activityOptions)
		f1 := ExecuteActivity(ctx, testActivityHello, "mock_delay")

		NewSelector(ctx).AddFuture(t1, func(f Future) {
			// timer fired
		}).AddFuture(f1, func(f Future) {
			// activity completed
		}).Select(ctx)

		// either t1 or f1 is ready.
		if f1.IsReady() {
			return nil
		}

		// activity takes too long
		return errors.New("activity takes too long")
	}

	// no delay to the mock call, workflow should return no error
	env := s.NewTestWorkflowEnvironment()
	env.RegisterActivity(testActivityHello)
	env.OnActivity(testActivityHello, mock.Anything, mock.Anything).Return("hello_mock_delayed", nil).Once()

	env.ExecuteWorkflow(workflowFn)
	s.True(env.IsWorkflowCompleted())
	s.NoError(env.GetWorkflowError())
	env.AssertExpectations(s.T())

	// delay 10 minutes, which is shorter than the 1 hour timer, so workflow should return no error.
	env = s.NewTestWorkflowEnvironment()
	env.RegisterActivity(testActivityHello)
	env.OnActivity(testActivityHello, mock.Anything, mock.Anything).After(time.Minute*10).Return("hello_mock_delayed", nil).Once()
	env.ExecuteWorkflow(workflowFn)
	s.True(env.IsWorkflowCompleted())
	s.NoError(env.GetWorkflowError())
	env.AssertExpectations(s.T())

	// delay 2 hours, which is longer than the 1 hour timer, and workflow should return error.
	env = s.NewTestWorkflowEnvironment()
	env.RegisterActivity(testActivityHello)
	env.OnActivity(testActivityHello, mock.Anything, mock.Anything).After(time.Hour*2).Return("hello_mock_delayed", nil).Once()
	env.ExecuteWorkflow(workflowFn)
	s.True(env.IsWorkflowCompleted())
	s.Error(env.GetWorkflowError())
	env.AssertExpectations(s.T())

	// no mock
	env = s.NewTestWorkflowEnvironment()
	env.RegisterActivity(testActivityHello)
	env.ExecuteWorkflow(workflowFn)
	s.True(env.IsWorkflowCompleted())
	s.NoError(env.GetWorkflowError())
}

func (s *WorkflowTestSuiteUnitTest) Test_MockActivityWaitFn() {
	workflowFn := func(ctx Context) ([]string, error) {
		ctx = WithActivityOptions(ctx, s.activityOptions)
		var first, second string
		_ = ExecuteActivity(ctx, testActivityHello, "mock_delay_1").Get(ctx, &first)
		_ = ExecuteActivity(ctx, testActivityHello, "mock_delay_2").Get(ctx, &second)
		return []string{first, second}, nil
	}

	// extract results from the env and compare to expected values
	expectResult := func(env *TestWorkflowEnvironment, expected []string) {
		var result []string
		err := env.GetWorkflowResult(&result)
		s.NoError(err)
		s.Equal(expected, result)
	}

	// wrap around ExecuteWorkflow call to track env execution time
	expectDuration := func(env *TestWorkflowEnvironment, seconds int, fn func()) {
		before := env.Now()

		fn()

		after := env.Now()
		expected := time.Second * time.Duration(seconds)
		s.Truef(after.Sub(before).Round(time.Second) == expected,
			"Expected %v to be %v after %v, real diff: %v", after, expected, before, after.Sub(before))
	}

	// multiple different mocked delays and values should work
	env := s.NewTestWorkflowEnvironment()
	env.RegisterActivity(testActivityHello)
	env.OnActivity(testActivityHello, mock.Anything, "mock_delay_1").After(time.Second).Return("one", nil).Once()
	env.OnActivity(testActivityHello, mock.Anything, "mock_delay_2").After(time.Minute).Return("two", nil).Once()
	expectDuration(env, 61, func() {
		env.ExecuteWorkflow(workflowFn)
	})
	s.True(env.IsWorkflowCompleted())
	s.NoError(env.GetWorkflowError())
	env.AssertExpectations(s.T())
	expectResult(env, []string{"one", "two"})

	// multiple different dynamically mocked delays and values should work
	env = s.NewTestWorkflowEnvironment()
	env.RegisterActivity(testActivityHello)

	afterCount, returnCount := 0, 0
	afters := []time.Duration{time.Second, time.Minute}
	returns := []string{"first", "second"}
	env.OnActivity(testActivityHello, mock.Anything, mock.Anything).
		AfterFn(func() time.Duration {
			defer func() { afterCount++ }()
			return afters[afterCount]
		}).
		Return(func(ctx context.Context, msg string) (string, error) {
			defer func() { returnCount++ }()
			return returns[returnCount], nil
		}).Twice()
	expectDuration(env, 61, func() {
		env.ExecuteWorkflow(workflowFn)
	})
	s.True(env.IsWorkflowCompleted())
	s.NoError(env.GetWorkflowError())
	env.AssertExpectations(s.T())
	expectResult(env, returns)
}

func (s *WorkflowTestSuiteUnitTest) Test_MockWorkflowWait() {
	workflowFn := func(ctx Context) error {
		t1 := NewTimer(ctx, time.Hour)
		cwo := ChildWorkflowOptions{WorkflowRunTimeout: time.Hour /* this is currently ignored by test suite */}
		ctx = WithChildWorkflowOptions(ctx, cwo)
		f1 := ExecuteChildWorkflow(ctx, testWorkflowHello)

		NewSelector(ctx).AddFuture(t1, func(f Future) {
			// timer fired
		}).AddFuture(f1, func(f Future) {
			// child workflow completed
		}).Select(ctx)

		// either t1 or f1 is ready.
		if f1.IsReady() {
			return nil
		}

		// child workflow takes too long
		return errors.New("child workflow takes too long")
	}

	// no delay to the mock call, workflow should return no error
	env := s.NewTestWorkflowEnvironment()
	env.RegisterWorkflow(testWorkflowHello)
	env.OnWorkflow(testWorkflowHello, mock.Anything).Return("hello_mock_delayed", nil).Once()
	env.RegisterActivity(testActivityHello)
	env.ExecuteWorkflow(workflowFn)
	s.True(env.IsWorkflowCompleted())
	s.NoError(env.GetWorkflowError())
	env.AssertExpectations(s.T())

	// delay 10 minutes, which is shorter than the 1 hour timer, so workflow should return no error.
	env = s.NewTestWorkflowEnvironment()
	env.RegisterWorkflow(testWorkflowHello)
	env.OnWorkflow(testWorkflowHello, mock.Anything).After(time.Minute*10).Return("hello_mock_delayed", nil).Once()
	env.RegisterActivity(testActivityHello)
	env.ExecuteWorkflow(workflowFn)
	s.True(env.IsWorkflowCompleted())
	s.NoError(env.GetWorkflowError())
	env.AssertExpectations(s.T())

	// delay 2 hours, which is longer than the 1 hour timer, and workflow should return error.
	env = s.NewTestWorkflowEnvironment()
	env.RegisterWorkflow(testWorkflowHello)
	env.OnWorkflow(testWorkflowHello, mock.Anything).After(time.Hour*2).Return("hello_mock_delayed", nil).Once()
	env.RegisterActivity(testActivityHello)
	env.ExecuteWorkflow(workflowFn)
	s.True(env.IsWorkflowCompleted())
	s.Error(env.GetWorkflowError())
	env.AssertExpectations(s.T())

	// no mock
	env = s.NewTestWorkflowEnvironment()
	env.RegisterWorkflow(testWorkflowHello)
	env.RegisterActivity(testActivityHello)
	env.ExecuteWorkflow(workflowFn)
	s.True(env.IsWorkflowCompleted())
	s.NoError(env.GetWorkflowError())
}

func (s *WorkflowTestSuiteUnitTest) Test_MockPanic() {
	// mock panic, verify that the panic won't be swallowed by our panic handler to detect unexpected mock call.
	oldLogger := s.GetLogger()
	s.SetLogger(ilog.NewNopLogger()) // use no-op logger to avoid noisy logging by panic
	env := s.NewTestWorkflowEnvironment()
	env.OnActivity(testActivityHello, mock.Anything, mock.Anything).Panic("mock-panic")
	env.RegisterWorkflow(testWorkflowHello)
	env.RegisterActivity(testActivityHello)
	env.ExecuteWorkflow(testWorkflowHello)
	s.True(env.IsWorkflowCompleted())
	err := env.GetWorkflowError()
	s.Error(err)
	var panicErr *PanicError
	s.True(errors.As(err, &panicErr))
	s.Equal(panicErr.Error(), "mock-panic")
	env.AssertExpectations(s.T())
	s.SetLogger(oldLogger) // restore original logger
}

func (s *WorkflowTestSuiteUnitTest) Test_MockPanicThoughRun() {
	// mock panic, verify that the panic won't be swallowed by our panic handler to detect unexpected mock call.
	oldLogger := s.GetLogger()
	s.SetLogger(ilog.NewNopLogger()) // use no-op logger to avoid noisy logging by panic
	env := s.NewTestWorkflowEnvironment()
	env.OnActivity(testActivityHello, mock.Anything, mock.Anything).
		Return("hello_mock_panic", nil).
		Run(func(args mock.Arguments) {
			panic("mock-panic")
		})
	env.RegisterWorkflow(testWorkflowHello)
	env.RegisterActivity(testActivityHello)
	env.ExecuteWorkflow(testWorkflowHello)
	s.True(env.IsWorkflowCompleted())
	err := env.GetWorkflowError()
	s.Error(err)
	var panicErr *PanicError
	s.True(errors.As(err, &panicErr))
	s.Equal(panicErr.Error(), "mock-panic")
	env.AssertExpectations(s.T())
	s.SetLogger(oldLogger) // restore original logger
}

func (s *WorkflowTestSuiteUnitTest) Test_ChildWithChild() {
	env := s.NewTestWorkflowEnvironment()
	childWorkflowFn := func(ctx Context) error {
		t1 := NewTimer(ctx, time.Hour)
		cwo := ChildWorkflowOptions{WorkflowRunTimeout: time.Hour /* this is currently ignored by test suite */}
		ctx = WithChildWorkflowOptions(ctx, cwo)
		f1 := ExecuteChildWorkflow(ctx, testWorkflowHello)

		NewSelector(ctx).AddFuture(t1, func(f Future) {
			// timer fired
		}).AddFuture(f1, func(f Future) {
			// child workflow completed
		}).Select(ctx)

		// either t1 or f1 is ready.
		if f1.IsReady() {
			return nil
		}

		// child workflow takes too long
		return errors.New("child workflow takes too long")
	}

	workflowFn := func(ctx Context) error {
		t1 := NewTimer(ctx, time.Hour)
		cwo := ChildWorkflowOptions{WorkflowRunTimeout: time.Hour /* this is currently ignored by test suite */}
		ctx = WithChildWorkflowOptions(ctx, cwo)
		f1 := ExecuteChildWorkflow(ctx, childWorkflowFn) // execute child workflow which in turn execute another child workflow

		NewSelector(ctx).AddFuture(t1, func(f Future) {
			// timer fired
		}).AddFuture(f1, func(f Future) {
			// child workflow completed
		}).Select(ctx)

		// either t1 or f1 is ready.
		if f1.IsReady() {
			return f1.Get(ctx, nil)
		}

		// child workflow takes too long
		return errors.New("child workflow takes too long")
	}

	env.RegisterWorkflow(childWorkflowFn)
	// no delay to the mock call, workflow should return no error
	env.RegisterWorkflow(testWorkflowHello)
	env.RegisterActivity(testActivityHello)
	env.OnWorkflow(testWorkflowHello, mock.Anything).Return("hello_mock_delayed", nil).Once()
	env.ExecuteWorkflow(workflowFn)
	s.True(env.IsWorkflowCompleted())
	s.NoError(env.GetWorkflowError())
	env.AssertExpectations(s.T())

	// delay 10 minutes, which is shorter than the 1 hour timer, so workflow should return no error.
	env = s.NewTestWorkflowEnvironment()
	env.RegisterWorkflow(childWorkflowFn)

	// no delay to the mock call, workflow should return no error
	env.RegisterWorkflow(testWorkflowHello)
	env.RegisterActivity(testActivityHello)

	env.OnWorkflow(testWorkflowHello, mock.Anything).After(time.Minute*10).Return("hello_mock_delayed", nil).Once()
	env.ExecuteWorkflow(workflowFn)
	s.True(env.IsWorkflowCompleted())
	s.NoError(env.GetWorkflowError())
	env.AssertExpectations(s.T())

	// delay 2 hours, which is longer than the 1 hour timer, and workflow should return error.
	env = s.NewTestWorkflowEnvironment()
	env.RegisterWorkflow(childWorkflowFn)
	// no delay to the mock call, workflow should return no error
	env.RegisterWorkflow(testWorkflowHello)
	env.RegisterActivity(testActivityHello)

	env.OnWorkflow(testWorkflowHello, mock.Anything).After(time.Hour*2).Return("hello_mock_delayed", nil).Once()
	env.ExecuteWorkflow(workflowFn)
	s.True(env.IsWorkflowCompleted())
	s.Error(env.GetWorkflowError())
	env.AssertExpectations(s.T())

	// no mock
	env = s.NewTestWorkflowEnvironment()
	env.RegisterWorkflow(childWorkflowFn)
	// no delay to the mock call, workflow should return no error
	env.RegisterWorkflow(testWorkflowHello)
	env.RegisterActivity(testActivityHello)

	env.ExecuteWorkflow(workflowFn)
	s.True(env.IsWorkflowCompleted())
	s.NoError(env.GetWorkflowError())
}

func (s *WorkflowTestSuiteUnitTest) Test_GetVersion() {
	oldActivity := func(ctx context.Context, msg string) (string, error) {
		return "hello" + "_" + msg, nil
	}
	newActivity := func(ctx context.Context, msg string) (string, error) {
		return "hello" + "_" + msg, nil
	}
	workflowFn := func(ctx Context) error {
		ctx = WithActivityOptions(ctx, s.activityOptions)
		var f Future
		v := GetVersion(ctx, "test_change_id", DefaultVersion, 2)
		if v == DefaultVersion {
			f = ExecuteActivity(ctx, oldActivity, "ols_msg")
		} else {
			f = ExecuteActivity(ctx, newActivity, "new_msg")
		}
		err := f.Get(ctx, nil) // wait for result
		if err != nil {
			return err
		}

		// test searchable change version
		wfInfo := GetWorkflowInfo(ctx)
		s.NotNil(wfInfo.SearchAttributes)
		changeVersionsBytes, ok := wfInfo.SearchAttributes.IndexedFields[TemporalChangeVersion]
		s.True(ok)
		var changeVersions []string
		err = converter.GetDefaultDataConverter().FromPayload(changeVersionsBytes, &changeVersions)
		s.NoError(err)
		s.Equal(1, len(changeVersions))
		s.Equal("test_change_id-2", changeVersions[0])

		return err
	}

	env := s.NewTestWorkflowEnvironment()
	env.RegisterActivity(oldActivity)
	env.RegisterActivity(newActivity)
	env.OnActivity(newActivity, mock.Anything, "new_msg").Return("hello new_mock_msg", nil).Once()
	env.ExecuteWorkflow(workflowFn)

	s.True(env.IsWorkflowCompleted())
	s.Nil(env.GetWorkflowError())
	env.AssertExpectations(s.T())
}

func (s *WorkflowTestSuiteUnitTest) Test_PreferredVersionProvider() {
	providerCalls := 0
	var providerInput PreferredVersionProviderInput
	env := s.NewTestWorkflowEnvironment()
	env.SetWorkerOptions(WorkerOptions{
		PreferredVersionProvider: func(input PreferredVersionProviderInput) *VersionPreference {
			providerCalls++
			providerInput = input
			return &VersionPreference{Version: DefaultVersion}
		},
	})
	env.ExecuteWorkflow(func(ctx Context) (Version, error) {
		version := GetVersion(ctx, "preferred-version", DefaultVersion, 1)
		s.Equal(version, GetVersion(ctx, "preferred-version", DefaultVersion, 1))
		return version, nil
	})

	s.True(env.IsWorkflowCompleted())
	s.NoError(env.GetWorkflowError())
	var result Version
	s.NoError(env.GetWorkflowResult(&result))
	s.Equal(DefaultVersion, result)
	s.Equal(1, providerCalls)
	s.Equal("preferred-version", providerInput.ChangeID)
	s.Equal(DefaultVersion, providerInput.MinSupported)
	s.Equal(Version(1), providerInput.MaxSupported)
}

func (s *WorkflowTestSuiteUnitTest) Test_MockGetVersion() {
	oldActivity := func(ctx context.Context, msg string) (string, error) {
		return "hello" + "_" + msg, nil
	}
	newActivity := func(ctx context.Context, msg string) (string, error) {
		return "hello" + "_" + msg, nil
	}
	workflowFn := func(ctx Context) (string, error) {
		ctx = WithActivityOptions(ctx, s.activityOptions)
		var f Future
		v1 := GetVersion(ctx, "change_1", DefaultVersion, 2)
		if v1 == DefaultVersion {
			f = ExecuteActivity(ctx, oldActivity, "old1")
		} else {
			f = ExecuteActivity(ctx, newActivity, "new1")
		}
		var ret1 string
		err := f.Get(ctx, &ret1) // wait for result
		if err != nil {
			return "", err
		}

		v2 := GetVersion(ctx, "change_2", DefaultVersion, 2)
		if v2 == DefaultVersion {
			f = ExecuteActivity(ctx, oldActivity, "old2")
		} else {
			f = ExecuteActivity(ctx, newActivity, "new2")
		}
		var ret2 string
		err = f.Get(ctx, &ret2) // wait for result
		if err != nil {
			return "", err
		}

		// test searchable change version
		wfInfo := GetWorkflowInfo(ctx)
		s.NotNil(wfInfo.SearchAttributes)
		changeVersionsBytes, ok := wfInfo.SearchAttributes.IndexedFields[TemporalChangeVersion]
		s.True(ok)
		var changeVersions []string
		err = converter.GetDefaultDataConverter().FromPayload(changeVersionsBytes, &changeVersions)
		s.NoError(err)
		s.Equal(2, len(changeVersions))
		s.Equal("change_2-2", changeVersions[0])
		s.Equal("change_1--1", changeVersions[1])

		return ret1 + ret2, err
	}

	env := s.NewTestWorkflowEnvironment()
	env.RegisterActivity(oldActivity)
	env.RegisterActivity(newActivity)

	env.OnGetVersion("change_1", DefaultVersion, 2).Return(func(string, Version, Version) Version {
		return DefaultVersion
	})
	env.OnGetVersion(mock.Anything, DefaultVersion, 2).Return(Version(2))
	env.ExecuteWorkflow(workflowFn)

	s.True(env.IsWorkflowCompleted())
	s.Nil(env.GetWorkflowError())
	var ret string
	s.NoError(env.GetWorkflowResult(&ret))
	s.Equal("hello_old1hello_new2", ret)
	env.AssertExpectations(s.T())
}

func (s *WorkflowTestSuiteUnitTest) Test_UpsertSearchAttributes_ReservedKey() {
	workflowFn := func(ctx Context) error {
		attr := map[string]any{
			TemporalChangeVersion: "some change version",
		}
		err := UpsertSearchAttributes(ctx, attr)
		s.Error(err)

		wfInfo := GetWorkflowInfo(ctx)
		s.Nil(wfInfo.SearchAttributes)
		return nil
	}
	env := s.NewTestWorkflowEnvironment()

	env.ExecuteWorkflow(workflowFn)
	s.True(env.IsWorkflowCompleted())
	s.Nil(env.GetWorkflowError())
	env.AssertExpectations(s.T())
}

func (s *WorkflowTestSuiteUnitTest) Test_MockUpsertSearchAttributes() {
	workflowFn := func(ctx Context) error {
		attr := map[string]any{}
		err := UpsertSearchAttributes(ctx, attr)
		s.Error(err)

		wfInfo := GetWorkflowInfo(ctx)
		s.Nil(wfInfo.SearchAttributes)

		attr["CustomIntField"] = 1
		err = UpsertSearchAttributes(ctx, attr)
		s.NoError(err)

		// Falls back to the mock.Anything mock
		attr["CustomIntField2"] = 2
		err = UpsertSearchAttributes(ctx, attr)
		s.NoError(err)

		wfInfo = GetWorkflowInfo(ctx)
		s.NotNil(wfInfo.SearchAttributes)
		valBytes := wfInfo.SearchAttributes.IndexedFields["CustomIntField"]
		var result int
		_ = converter.GetDefaultDataConverter().FromPayload(valBytes, &result)
		s.Equal(1, result)

		return nil
	}

	// no mock
	env := s.NewTestWorkflowEnvironment()

	env.ExecuteWorkflow(workflowFn)
	s.True(env.IsWorkflowCompleted())
	s.Nil(env.GetWorkflowError())
	env.AssertExpectations(s.T())

	// has mock
	env = s.NewTestWorkflowEnvironment()
	env.OnUpsertSearchAttributes(map[string]any{}).Return(errors.New("empty")).Once()
	env.OnUpsertSearchAttributes(map[string]any{"CustomIntField": 1}).Return(nil).Once()
	env.OnUpsertSearchAttributes(mock.Anything).Return(nil).Once()

	env.ExecuteWorkflow(workflowFn)
	s.True(env.IsWorkflowCompleted())
	s.Nil(env.GetWorkflowError())
	env.AssertExpectations(s.T())

	// mix no-mock and mock is not support
}

func (s *WorkflowTestSuiteUnitTest) Test_MockUpsertTypedSearchAttributes() {
	CustomIntKey := NewSearchAttributeKeyInt64("CustomIntField")
	workflowFn := func(ctx Context) error {
		err := UpsertTypedSearchAttributes(ctx)
		s.Error(err)

		err = UpsertTypedSearchAttributes(ctx, CustomIntKey.ValueSet(1))
		s.NoError(err)

		err = UpsertTypedSearchAttributes(ctx, CustomIntKey.ValueUnset())
		s.NoError(err)

		// Falls back to the mock.Anything mock
		CustomIntKey2 := NewSearchAttributeKeyInt64("CustomIntField2")
		err = UpsertTypedSearchAttributes(ctx, CustomIntKey2.ValueSet(2))
		s.NoError(err)

		sa := GetTypedSearchAttributes(ctx)
		s.NotNil(sa)
		_, ok := sa.GetInt64(CustomIntKey)
		s.False(ok)
		val, ok := sa.GetInt64(CustomIntKey2)
		s.True(ok)
		s.Equal(int64(2), val)

		return nil
	}

	// no mock
	env := s.NewTestWorkflowEnvironment()

	env.ExecuteWorkflow(workflowFn)
	s.True(env.IsWorkflowCompleted())
	s.Nil(env.GetWorkflowError())
	env.AssertExpectations(s.T())

	// has mock
	env = s.NewTestWorkflowEnvironment()
	env.OnUpsertTypedSearchAttributes(NewSearchAttributes()).Return(errors.New("empty")).Once()
	env.OnUpsertTypedSearchAttributes(NewSearchAttributes(CustomIntKey.ValueSet(1))).Return(nil).Once()
	env.OnUpsertTypedSearchAttributes(NewSearchAttributes(CustomIntKey.ValueUnset())).Return(nil).Once()
	env.OnUpsertTypedSearchAttributes(mock.Anything).Return(nil).Once()

	env.ExecuteWorkflow(workflowFn)
	s.True(env.IsWorkflowCompleted())
	s.Nil(env.GetWorkflowError())
	env.AssertExpectations(s.T())

	// mix no-mock and mock is not support
}

func (s *WorkflowTestSuiteUnitTest) Test_MockUpsertMemo() {
	workflowFn := func(ctx Context) error {
		memo := map[string]any{}
		err := UpsertMemo(ctx, memo)
		s.Error(err)

		wfInfo := GetWorkflowInfo(ctx)
		s.Nil(wfInfo.Memo)

		memo["CustomIntField"] = 1
		err = UpsertMemo(ctx, memo)
		s.NoError(err)

		// Falls back to the mock.Anything mock
		memo["CustomIntField2"] = 2
		err = UpsertMemo(ctx, memo)
		s.NoError(err)

		wfInfo = GetWorkflowInfo(ctx)
		s.NotNil(wfInfo.Memo)
		valBytes := wfInfo.Memo.Fields["CustomIntField"]
		var result int
		err = converter.GetDefaultDataConverter().FromPayload(valBytes, &result)
		s.NoError(err)
		s.Equal(1, result)

		return nil
	}

	// no mock
	env := s.NewTestWorkflowEnvironment()

	env.ExecuteWorkflow(workflowFn)
	s.True(env.IsWorkflowCompleted())
	s.Nil(env.GetWorkflowError())
	env.AssertExpectations(s.T())

	// has mock
	env = s.NewTestWorkflowEnvironment()
	env.OnUpsertMemo(map[string]any{}).Return(errors.New("empty")).Once()
	env.OnUpsertMemo(map[string]any{"CustomIntField": 1}).Return(nil).Once()
	env.OnUpsertMemo(mock.Anything).Return(nil).Once()

	env.ExecuteWorkflow(workflowFn)
	s.True(env.IsWorkflowCompleted())
	s.Nil(env.GetWorkflowError())
	env.AssertExpectations(s.T())

	// mix no-mock and mock is not support
}

func (s *WorkflowTestSuiteUnitTest) Test_ActivityWithPointerTypes() {
	var actualValues []string
	retVal := "retVal"

	activitySingleFn := func(ctx context.Context, s1 string, s2 *string, s3 **string) (*string, error) {
		actualValues = append(actualValues, s1)
		actualValues = append(actualValues, *s2)
		actualValues = append(actualValues, **s3)
		return &retVal, nil
	}

	s1 := "s1"
	s2 := "s2"
	s3 := "s3"
	s3Ptr := &s3
	env := s.NewTestActivityEnvironment()
	env.RegisterActivity(activitySingleFn)
	payload, err := env.ExecuteActivity(activitySingleFn, s1, &s2, &s3Ptr)
	s.NoError(err)
	var ret *string
	_ = payload.Get(&ret)
	s.Equal(retVal, *ret)

	expectedValues := []string{
		"s1",
		"s2",
		"s3",
	}
	s.EqualValues(expectedValues, actualValues)
}

func (s *WorkflowTestSuiteUnitTest) Test_ActivityWithProtoPayload() {
	var actualValues []string

	activitySingleFn := func(ctx context.Context, wf1 *commonpb.Payloads, wf2 *commonpb.Payloads) (commonpb.Payloads, error) {
		actualValues = append(actualValues, string(wf1.GetPayloads()[0].GetData()))
		actualValues = append(actualValues, string(wf1.GetPayloads()[0].GetMetadata()["encoding"]))
		actualValues = append(actualValues, string(wf2.GetPayloads()[0].GetData()))

		// If return type is *commonpb.Payloads it will be automatically unwrapped (this is side effect of internal impementation).
		// commonpb.Payloads type is returned as is.
		return commonpb.Payloads{Payloads: []*commonpb.Payload{{Data: []byte("result")}}}, nil
	}

	input1 := &commonpb.Payloads{Payloads: []*commonpb.Payload{{ // This will be JSON
		Metadata: map[string][]byte{
			"encoding": []byte("someencoding"),
		},
		Data: []byte("input1")}}}
	input2 := &commonpb.Payloads{Payloads: []*commonpb.Payload{{Data: []byte("input2")}}}
	env := s.NewTestActivityEnvironment()
	env.RegisterActivity(activitySingleFn)
	payload, err := env.ExecuteActivity(activitySingleFn, input1, input2)
	s.NoError(err)
	s.EqualValues([]string{"input1", "someencoding", "input2"}, actualValues)

	var ret commonpb.Payloads
	_ = payload.Get(&ret)
	s.True(proto.Equal(&commonpb.Payloads{Payloads: []*commonpb.Payload{{Data: []byte("result")}}}, &ret))
}

func (s *WorkflowTestSuiteUnitTest) Test_ActivityWithRandomProto() {
	var actualValues []string

	activitySingleFn := func(ctx context.Context, wf1 *commonpb.WorkflowType, wf2 *commonpb.DataBlob) (*commonpb.WorkflowType, error) {
		actualValues = append(actualValues, wf1.Name)
		actualValues = append(actualValues, wf2.EncodingType.String())
		return &commonpb.WorkflowType{Name: "result"}, nil
	}

	input1 := commonpb.WorkflowType{Name: "input1"}
	input2 := &commonpb.DataBlob{EncodingType: enumspb.ENCODING_TYPE_PROTO3}
	env := s.NewTestActivityEnvironment()
	env.RegisterActivity(activitySingleFn)
	payload, err := env.ExecuteActivity(activitySingleFn, &input1, input2)

	s.NoError(err)
	s.EqualValues([]string{"input1", "Proto3"}, actualValues)

	var ret *commonpb.WorkflowType
	_ = payload.Get(&ret)
	s.True(proto.Equal(&commonpb.WorkflowType{Name: "result"}, ret))
}

func (s *WorkflowTestSuiteUnitTest) Test_ActivityRegistration() {
	activityFn := func(msg string) (string, error) {
		return msg, nil
	}
	activityAlias := "some-random-activity-alias"

	env := s.NewTestActivityEnvironment()
	env.RegisterActivityWithOptions(activityFn, RegisterActivityOptions{Name: activityAlias})
	input := "some random input"

	encodedValue, err := env.ExecuteActivity(activityFn, input)
	s.NoError(err)
	output := ""
	_ = encodedValue.Get(&output)
	s.Equal(input, output)

	encodedValue, err = env.ExecuteActivity(activityAlias, input)
	s.NoError(err)
	output = ""
	_ = encodedValue.Get(&output)
	s.Equal(input, output)
}

func (s *WorkflowTestSuiteUnitTest) Test_WorkflowRegistration() {
	workflowFn := func(ctx Context) error {
		return nil
	}
	workflowAlias := "some-random-workflow-alias"

	env := s.NewTestWorkflowEnvironment()

	env.ExecuteWorkflow(workflowFn)

	env = s.NewTestWorkflowEnvironment()
	env.RegisterWorkflowWithOptions(workflowFn, RegisterWorkflowOptions{Name: workflowAlias})

	env.ExecuteWorkflow(workflowAlias)
}

func (s *WorkflowTestSuiteUnitTest) Test_ActivityFriendlyName() {
	activityFn := func(msg string) (string, error) {
		return "hello_" + msg, nil
	}

	workflowFn := func(ctx Context) error {
		ctx = WithActivityOptions(ctx, s.activityOptions)
		var result string
		err := ExecuteActivity(ctx, activityFn, "friendly_name").Get(ctx, &result)
		if err != nil {
			return err
		}
		err = ExecuteActivity(ctx, "foo", "friendly_name").Get(ctx, &result)
		return err
	}

	env := s.NewTestWorkflowEnvironment()
	env.RegisterActivityWithOptions(activityFn, RegisterActivityOptions{Name: "foo"})
	var called []string
	env.SetOnActivityStartedListener(func(activityInfo *ActivityInfo, ctx context.Context, args converter.EncodedValues) {
		called = append(called, activityInfo.ActivityType.Name)
	})

	env.ExecuteWorkflow(workflowFn)

	s.True(env.IsWorkflowCompleted())
	s.NoError(env.GetWorkflowError())
	s.Equal(2, len(called))
	s.Equal("foo", called[0])
	s.Equal("foo", called[1])
}

func (s *WorkflowTestSuiteUnitTest) Test_WorkflowFriendlyName() {

	workflowFn := func(ctx Context) error {
		cwo := ChildWorkflowOptions{WorkflowRunTimeout: time.Hour /* this is currently ignored by test suite */}
		ctx = WithChildWorkflowOptions(ctx, cwo)
		var result string
		err := ExecuteChildWorkflow(ctx, testWorkflowHello).Get(ctx, &result)
		if err != nil {
			return err
		}
		err = ExecuteChildWorkflow(ctx, "testWorkflowHello").Get(ctx, &result)
		return err
	}

	env := s.NewTestWorkflowEnvironment()
	env.RegisterWorkflow(testWorkflowHello)
	env.RegisterActivity(testActivityHello)
	var called []string
	env.SetOnChildWorkflowStartedListener(func(workflowInfo *WorkflowInfo, ctx Context, args converter.EncodedValues) {
		called = append(called, workflowInfo.WorkflowType.Name)
	})

	env.ExecuteWorkflow(workflowFn)

	s.True(env.IsWorkflowCompleted())
	s.NoError(env.GetWorkflowError())
	s.Equal(2, len(called))
	s.Equal("testWorkflowHello", called[0])
	s.Equal("testWorkflowHello", called[1])
}

func (s *WorkflowTestSuiteUnitTest) Test_WorkflowHeaderContext() {

	workflowFn := func(ctx Context) error {
		value := ctx.Value(contextKey(testHeader))
		if val, ok := value.(string); ok {
			s.Equal("test-data", val)
		} else {
			return fmt.Errorf("context did not propagate to workflow")
		}

		cwo := ChildWorkflowOptions{WorkflowRunTimeout: time.Hour /* this is currently ignored by test suite */}
		ctx = WithChildWorkflowOptions(ctx, cwo)
		var result string
		if err := ExecuteChildWorkflow(ctx, testWorkflowContext).Get(ctx, &result); err != nil {
			return err
		}
		s.Equal("test-data", result)

		ao := ActivityOptions{
			ScheduleToStartTimeout: time.Minute,
			StartToCloseTimeout:    time.Minute,
			HeartbeatTimeout:       20 * time.Second,
		}
		ctx = WithActivityOptions(ctx, ao)
		if err := ExecuteActivity(ctx, testActivityContext).Get(ctx, &result); err != nil {
			return err
		}
		s.Equal("test-data", result)
		return nil
	}

	env := s.NewTestWorkflowEnvironment()
	env.SetHeader(&commonpb.Header{
		Fields: map[string]*commonpb.Payload{
			testHeader: encodeString(s.T(), "test-data"),
		},
	})
	env.SetContextPropagators([]ContextPropagator{NewKeysPropagator([]string{testHeader})})
	env.RegisterActivity(testActivityContext)
	env.RegisterWorkflow(testWorkflowContext)
	env.ExecuteWorkflow(workflowFn)

	s.True(env.IsWorkflowCompleted())
	s.NoError(env.GetWorkflowError())
}

func (s *WorkflowTestSuiteUnitTest) Test_ChildWorkflowContextPropagation() {

	childWorkflowFn := func(ctx Context) error {
		value := ctx.Value(contextKey(testHeader))
		if val, ok := value.(string); ok {
			s.Equal("test-data-for-child", val)
		} else {
			return fmt.Errorf("context did not propagate to child workflow")
		}
		return nil
	}

	workflowFn := func(ctx Context) error {
		value := ctx.Value(contextKey(testHeader))
		if val, ok := value.(string); ok {
			s.Equal("test-data", val)
		} else {
			return fmt.Errorf("context did not propagate to workflow")
		}

		cwo := ChildWorkflowOptions{WorkflowExecutionTimeout: time.Hour /* this is currently ignored by test suite */}
		ctx = WithChildWorkflowOptions(ctx, cwo)
		childCtx := WithValue(ctx, contextKey(testHeader), "test-data-for-child")
		if err := ExecuteChildWorkflow(childCtx, childWorkflowFn).Get(childCtx, nil); err != nil {
			return err
		}
		return nil
	}

	env := s.NewTestWorkflowEnvironment()
	env.SetHeader(&commonpb.Header{
		Fields: map[string]*commonpb.Payload{
			testHeader: encodeString(s.T(), "test-data")},
	})
	env.SetContextPropagators([]ContextPropagator{NewKeysPropagator([]string{testHeader})})

	env.RegisterWorkflow(childWorkflowFn)
	env.ExecuteWorkflow(workflowFn)

	s.True(env.IsWorkflowCompleted())
	s.NoError(env.GetWorkflowError())
}

func (s *WorkflowTestSuiteUnitTest) Test_ActivityFullyQualifiedName() {
	// TODO (madhu): Add this back once test workflow environment is able to handle panics gracefully
	// Right now, the panic happens in a different goroutine and there is no way to catch it
	s.T().Skip()
	workflowFn := func(ctx Context) error {
		ctx = WithActivityOptions(ctx, s.activityOptions)
		var result string
		name, _ := getFunctionName(testActivityHello)
		fut := ExecuteActivity(ctx, name, "friendly_name")
		err := fut.Get(ctx, &result)
		return err
	}

	env := s.NewTestWorkflowEnvironment()
	env.ExecuteWorkflow(workflowFn)
	s.False(env.IsWorkflowCompleted())
	s.Contains(env.GetWorkflowError().Error(), "Unable to find activityType")
}

func (s *WorkflowTestSuiteUnitTest) Test_WorkflowUnknownName() {
	defer func() {
		if r := recover(); r != nil {
			s.Contains(r.(error).Error(), "unable to find workflow type")
		}
	}()
	env := s.NewTestWorkflowEnvironment()
	name, _ := getFunctionName(testWorkflowHello)
	env.ExecuteWorkflow(name)
	s.Fail("Should have panic'ed at ExecuteWorkflow")
}

func (s *WorkflowTestSuiteUnitTest) Test_QueryWorkflow() {
	queryType := "state"
	stateWaitSignal, stateWaitActivity, stateDone := "wait for signal", "wait for activity", "done"
	workflowFn := func(ctx Context) error {
		var state string
		err := SetQueryHandler(ctx, queryType, func(queryInput string) (string, error) {
			return queryInput + state, nil
		})
		if err != nil {
			return err
		}

		state = stateWaitSignal
		var signalData string
		GetSignalChannel(ctx, "query-signal").Receive(ctx, &signalData)

		state = stateWaitActivity
		ctx = WithActivityOptions(ctx, s.activityOptions)
		err = ExecuteActivity(ctx, testActivityHello, "mock_delay").Get(ctx, nil)
		if err != nil {
			return err
		}
		state = stateDone
		return err
	}

	env := s.NewTestWorkflowEnvironment()
	env.RegisterActivity(testActivityHello)

	verifyStateWithQuery := func(expected string) {
		encodedValue, err := env.QueryWorkflow(queryType, "input")
		s.NoError(err)
		s.NotNil(encodedValue)
		var state string
		err = encodedValue.Get(&state)
		s.NoError(err)
		s.Equal("input"+expected, state)
	}
	env.RegisterDelayedCallback(func() {
		verifyStateWithQuery(stateWaitSignal)
		env.SignalWorkflow("query-signal", "hello-query")
	}, time.Hour)
	env.OnActivity(testActivityHello, mock.Anything, mock.Anything).After(time.Hour).Return("hello_mock", nil)
	env.SetOnActivityStartedListener(func(activityInfo *ActivityInfo, ctx context.Context, args converter.EncodedValues) {
		verifyStateWithQuery(stateWaitActivity)
	})
	env.ExecuteWorkflow(workflowFn)

	s.True(env.IsWorkflowCompleted())
	s.NoError(env.GetWorkflowError())
	env.AssertExpectations(s.T())
	verifyStateWithQuery(stateDone)
}

func (s *WorkflowTestSuiteUnitTest) Test_QueryWorkflow_NilArgsAndResult() {
	workflowFn := func(ctx Context) error {
		err := SetQueryHandler(ctx, "nil_response", func(queryInput *string) (*string, error) {
			s.Nil(queryInput)
			return nil, nil
		})
		if err != nil {
			return err
		}
		return nil
	}

	env := s.NewTestWorkflowEnvironment()
	env.ExecuteWorkflow(workflowFn)

	s.True(env.IsWorkflowCompleted())
	s.NoError(env.GetWorkflowError())
	env.AssertExpectations(s.T())

	encodedResp, err := env.QueryWorkflow("nil_response", nil)
	s.NoError(err)
	s.NotNil(encodedResp)
	var resp *string
	err = encodedResp.Get(&resp)
	s.NoError(err)
	s.Nil(resp)
}

func (s *WorkflowTestSuiteUnitTest) Test_QueryChildWorkflow() {
	queryType := "state"
	childWorkflowID := "test-query-child-workflow"
	stateWaitSignal, stateWaitActivity, stateDone := "wait for signal", "wait for activity", "done"
	childWorkflowFn := func(ctx Context) error {
		var state string
		err := SetQueryHandler(ctx, queryType, func(queryInput string) (string, error) {
			return queryInput + state, nil
		})
		if err != nil {
			return err
		}
		state = stateWaitSignal
		var signalData string
		GetSignalChannel(ctx, "query-signal").Receive(ctx, &signalData)

		state = stateWaitActivity
		ctx = WithActivityOptions(ctx, s.activityOptions)
		err = ExecuteActivity(ctx, testActivityHello, signalData).Get(ctx, nil)
		if err != nil {
			return err
		}
		state = stateDone
		return err
	}
	workflowFn := func(ctx Context) error {
		cwo := ChildWorkflowOptions{
			WorkflowID:         childWorkflowID,
			WorkflowRunTimeout: time.Hour * 3,
			RetryPolicy: &RetryPolicy{
				InitialInterval:    time.Second * 3,
				MaximumInterval:    time.Second * 3,
				BackoffCoefficient: 1,
			},
		}
		ctx = WithChildWorkflowOptions(ctx, cwo)
		err := ExecuteChildWorkflow(ctx, childWorkflowFn).Get(ctx, nil)
		if err != nil {
			return err
		}
		return err
	}

	env := s.NewTestWorkflowEnvironment()
	env.RegisterWorkflow(childWorkflowFn)
	env.RegisterActivity(testActivityHello)
	verifyStateWithQuery := func(expected string) {
		encodedValue, err := env.QueryWorkflowByID(childWorkflowID, queryType, "input")
		s.NoError(err)
		s.NotNil(encodedValue)
		var state string
		err = encodedValue.Get(&state)
		s.NoError(err)
		s.Equal("input"+expected, state)
	}

	env.RegisterDelayedCallback(func() {
		verifyStateWithQuery(stateWaitSignal)
		_ = env.SignalWorkflowByID(childWorkflowID, "query-signal", "hello-query")
	}, time.Hour)
	env.OnActivity(testActivityHello, mock.Anything, mock.Anything).After(time.Hour).Return("hello_mock", nil)
	env.SetOnActivityStartedListener(func(activityInfo *ActivityInfo, ctx context.Context, args converter.EncodedValues) {
		verifyStateWithQuery(stateWaitActivity)
	})
	env.ExecuteWorkflow(workflowFn)

	s.True(env.IsWorkflowCompleted())
	s.NoError(env.GetWorkflowError())
	env.AssertExpectations(s.T())
	verifyStateWithQuery(stateDone)
}

func (s *WorkflowTestSuiteUnitTest) Test_WorkflowWithLocalActivity() {
	localActivityFn := func(ctx context.Context, name string) (string, error) {
		return "hello " + name, nil
	}

	workflowFn := func(ctx Context) (string, error) {
		ctx = WithLocalActivityOptions(ctx, s.localActivityOptions)
		var result string
		f := ExecuteLocalActivity(ctx, localActivityFn, "local_activity")
		err := f.Get(ctx, &result)
		return result, err
	}

	env := s.NewTestWorkflowEnvironment()
	env.ExecuteWorkflow(workflowFn)
	s.True(env.IsWorkflowCompleted())
	s.NoError(env.GetWorkflowError())
	var result string
	err := env.GetWorkflowResult(&result)
	s.NoError(err)
	s.Equal("hello local_activity", result)
}

func (s *WorkflowTestSuiteUnitTest) Test_WorkflowWithLocalActivityNextDelay() {
	localActivityFn := func(ctx context.Context, delay time.Duration) error {
		return NewApplicationErrorWithOptions("test delay", "DelayError", ApplicationErrorOptions{
			NextRetryDelay: delay,
		})
	}

	workflowFn := func(ctx Context) (time.Duration, error) {
		lao := LocalActivityOptions{
			ScheduleToCloseTimeout: time.Minute,
			RetryPolicy: &RetryPolicy{
				MaximumAttempts: 5,
			},
		}
		ctx = WithLocalActivityOptions(ctx, lao)
		var result string
		t1 := Now(ctx)
		f := ExecuteLocalActivity(ctx, localActivityFn, time.Second)
		_ = f.Get(ctx, &result)
		t2 := Now(ctx)
		return t2.Sub(t1), nil
	}

	env := s.NewTestWorkflowEnvironment()
	env.ExecuteWorkflow(workflowFn)
	s.True(env.IsWorkflowCompleted())
	s.NoError(env.GetWorkflowError())
	var result time.Duration
	err := env.GetWorkflowResult(&result)
	s.NoError(err)
	s.Equal(4*time.Second, result)
}

func (s *WorkflowTestSuiteUnitTest) Test_LocalActivity() {
	localActivityFn := func(ctx context.Context, name string) (string, error) {
		return "hello " + name, nil
	}

	env := s.NewTestActivityEnvironment()
	result, err := env.ExecuteLocalActivity(localActivityFn, "local_activity")
	s.NoError(err)
	var laResult string
	err = result.Get(&laResult)
	s.NoError(err)
	s.Equal("hello local_activity", laResult)
}

func (s *WorkflowTestSuiteUnitTest) Test_WorkflowLocalActivityWithMockAndListeners() {
	var localActivityFnCanceled atomic.Bool
	var startedCount, completedCount, canceledCount atomic.Int32
	env := s.NewTestWorkflowEnvironment()

	localActivityFn := func(_ context.Context, _ string) (string, error) {
		panic("this won't be called because it is mocked")
	}

	canceledLocalActivityFn := func(ctx context.Context) error {
		env.SignalWorkflow("la-started", nil)
		<-ctx.Done()
		localActivityFnCanceled.Store(true)
		return nil
	}

	workflowFn := func(ctx Context) (string, error) {
		ctx = WithLocalActivityOptions(ctx, s.localActivityOptions)
		var result string
		f := ExecuteLocalActivity(ctx, localActivityFn, "local_activity")

		ctx2, cancel := WithCancel(ctx)
		f2 := ExecuteLocalActivity(ctx2, canceledLocalActivityFn)

		err := f.Get(ctx, nil)
		if err != nil {
			return "", err
		}
		// We must ensure the LA we are about to cancel actually got a chance to start, or we could race and finish the
		// whole workflow before it even begins.
		GetSignalChannel(ctx, "la-started").Receive(ctx, nil)
		cancel()

		err2 := f2.Get(ctx, nil)
		var canceledErr *CanceledError
		if !errors.As(err2, &canceledErr) {
			return "", err2
		}

		err3 := f.Get(ctx, &result)
		return result, err3
	}

	env.OnActivity(localActivityFn, mock.Anything, "local_activity").Return("hello mock", nil).Once()
	env.SetOnLocalActivityStartedListener(func(activityInfo *ActivityInfo, ctx context.Context, args []any) {
		startedCount.Add(1)
	})

	env.SetOnLocalActivityCompletedListener(func(activityInfo *ActivityInfo, result converter.EncodedValue, err error) {
		s.NoError(err)
		var resultValue string
		err = result.Get(&resultValue)
		s.NoError(err)
		s.Equal("hello mock", resultValue)
		completedCount.Add(1)
	})

	env.SetOnLocalActivityCanceledListener(func(activityInfo *ActivityInfo) {
		canceledCount.Add(1)
	})

	env.ExecuteWorkflow(workflowFn)
	s.True(env.IsWorkflowCompleted())
	s.NoError(env.GetWorkflowError())
	var result string
	err := env.GetWorkflowResult(&result)
	s.NoError(err)
	env.AssertExpectations(s.T())
	s.Equal(int32(2), startedCount.Load())
	s.Equal(int32(1), completedCount.Load())
	s.Equal(int32(1), canceledCount.Load())
	s.Equal("hello mock", result)
	// The cancellation future can resolve before the activity goroutine observes ctx.Done.
	s.Eventually(localActivityFnCanceled.Load, time.Second, time.Millisecond)
}

func (s *WorkflowTestSuiteUnitTest) Test_LocalActivityWithHeaderContext() {
	// inline activity using value passing through user context.
	activityWithUserContext := func(ctx context.Context) (string, error) {
		value := ctx.Value(contextKey(testHeader))
		if val, ok := value.(string); ok {
			return val, nil
		}
		return "", errors.New("value not found from ctx")
	}

	env := s.NewTestActivityEnvironment()
	env.SetHeader(&commonpb.Header{
		Fields: map[string]*commonpb.Payload{
			testHeader: encodeString(s.T(), "test-data"),
		},
	})
	env.SetContextPropagators([]ContextPropagator{NewKeysPropagator([]string{testHeader})})

	env.RegisterActivity(activityWithUserContext)
	blob, err := env.ExecuteLocalActivity(activityWithUserContext)
	s.NoError(err)
	var value string
	_ = blob.Get(&value)
	s.Equal("test-data", value)
}

func (s *WorkflowTestSuiteUnitTest) Test_SignalChildWorkflow() {
	// This test will send signal from parent to child, and then child will send back signal to ack. No mock is needed.
	signalName := "test-signal-name"
	signalData := "test-signal-data"
	childWorkflowFn := func(ctx Context, parentExec WorkflowExecution) (string, error) {
		var data string
		GetSignalChannel(ctx, signalName).Receive(ctx, &data)

		err := SignalExternalWorkflow(ctx, parentExec.ID, parentExec.RunID, signalName, data+"-received").Get(ctx, nil)
		if err != nil {
			return "", err
		}

		return data + "-processed", nil
	}

	workflowFn := func(ctx Context) error {
		cwo := ChildWorkflowOptions{
			WorkflowRunTimeout: time.Minute,
			Namespace:          "test-namespace",
		}
		ctx = WithChildWorkflowOptions(ctx, cwo)
		childFuture := ExecuteChildWorkflow(ctx, childWorkflowFn, GetWorkflowInfo(ctx).WorkflowExecution)

		// send signal to child workflow
		signalFuture := childFuture.SignalChildWorkflow(ctx, signalName, signalData)
		if err := signalFuture.Get(ctx, nil); err != nil {
			return err
		}

		// receiving ack signal from child
		c := GetSignalChannel(ctx, signalName)
		var ackMsg string
		c.Receive(ctx, &ackMsg)
		s.Equal(signalData+"-received", ackMsg)

		var childResult string
		if err := childFuture.Get(ctx, &childResult); err != nil {
			return err
		}

		s.Equal(signalData+"-processed", childResult)
		return nil
	}

	env := s.NewTestWorkflowEnvironment()
	env.RegisterWorkflow(childWorkflowFn)
	env.ExecuteWorkflow(workflowFn)
	s.True(env.IsWorkflowCompleted())
	s.NoError(env.GetWorkflowError())
}

func (s *WorkflowTestSuiteUnitTest) Test_SignalExternalWorkflow() {
	signalName := "test-signal-name"
	signalData := "test-signal-data"
	workflowFn := func(ctx Context) error {
		// set namespace to be more specific
		ctx = WithWorkflowNamespace(ctx, "test-namespace")
		f1 := SignalExternalWorkflow(ctx, "test-workflow-id1", "test-runid1", signalName, signalData)
		f2 := SignalExternalWorkflow(ctx, "test-workflow-id2", "test-runid2", signalName, signalData)
		f3 := SignalExternalWorkflow(ctx, "test-workflow-id3", "test-runid3", signalName, signalData)

		// signal1 succeed
		err1 := f1.Get(ctx, nil)
		if err1 != nil {
			return err1
		}

		// signal2 failed
		err2 := f2.Get(ctx, nil)
		if err2 == nil {
			return errors.New("signal2 should fail")
		}

		// signal3 succeed with delay
		t := NewTimer(ctx, time.Second*30)
		timerFired, signalSend := false, false

		NewSelector(ctx).AddFuture(t, func(f Future) {
			timerFired = true
		}).AddFuture(f3, func(f Future) {
			signalSend = true
		}).Select(ctx)

		// verify that timer fired first because the signal will delay 1 minute
		s.True(timerFired)
		s.False(signalSend)

		err3 := f3.Get(ctx, nil)
		if err3 != nil {
			return err3
		}

		return nil
	}

	env := s.NewTestWorkflowEnvironment()

	// signal1 should succeed
	env.OnSignalExternalWorkflow("test-namespace", "test-workflow-id1", "test-runid1", signalName, signalData).Return(nil).Once()

	// signal2 should fail
	env.OnSignalExternalWorkflow("test-namespace", "test-workflow-id2", "test-runid2", signalName, signalData).Return(
		func(namespace, workflowID, runID, signalName string, arg any) error {
			return errors.New("unknown external workflow")
		}).Once()

	// signal3 should succeed with delay, mock match exactly the parameters
	env.OnSignalExternalWorkflow("test-namespace", "test-workflow-id3", "test-runid3", signalName, signalData).After(time.Minute).Return(nil).Once()

	env.ExecuteWorkflow(workflowFn)
	env.AssertExpectations(s.T())
	s.True(env.IsWorkflowCompleted())
	s.NoError(env.GetWorkflowError())
}

type signalExternalArg struct{ N int }

type signalExternalUndecodableArg struct{ N int }

func (*signalExternalUndecodableArg) UnmarshalJSON([]byte) error {
	return errors.New("cannot decode")
}

// signalArgDecodeRecorder records, for each decode of a *signalExternalArg,
// whether the converter was bound to a workflow context.
type signalArgDecodeRecorder struct {
	converter.DataConverter
	bound   bool
	decodes *[]bool
}

func (r *signalArgDecodeRecorder) WithWorkflowContext(Context) converter.DataConverter {
	return &signalArgDecodeRecorder{DataConverter: r.DataConverter, bound: true, decodes: r.decodes}
}

func (r *signalArgDecodeRecorder) WithContext(context.Context) converter.DataConverter {
	return r
}

func (r *signalArgDecodeRecorder) FromPayloads(payloads *commonpb.Payloads, valuePtrs ...any) error {
	for _, v := range valuePtrs {
		if _, ok := v.(**signalExternalArg); ok {
			*r.decodes = append(*r.decodes, r.bound)
		}
	}
	return r.DataConverter.FromPayloads(payloads, valuePtrs...)
}

func (s *WorkflowTestSuiteUnitTest) Test_SignalExternalWorkflow_MockGetsArgAsSent() {
	sendAndCapture := func(dc converter.DataConverter, arg any, afterSend func()) any {
		var seen any
		env := s.NewTestWorkflowEnvironment()
		if dc != nil {
			env.SetDataConverter(dc)
		}
		env.OnSignalExternalWorkflow(mock.Anything, "target", "", "sig", mock.Anything).Return(
			func(namespace, workflowID, runID, signalName string, arg any) error {
				seen = arg
				return nil
			}).Once()
		env.ExecuteWorkflow(func(ctx Context) error {
			f := SignalExternalWorkflow(ctx, "target", "", "sig", arg)
			afterSend()
			return f.Get(ctx, nil)
		})
		s.True(env.IsWorkflowCompleted())
		s.NoError(env.GetWorkflowError())
		return seen
	}

	s.Run("data changed after send", func() {
		sent := &signalExternalArg{N: 1}
		seen := sendAndCapture(nil, sent, func() { sent.N = 2 })
		got, ok := seen.(*signalExternalArg)
		s.Require().True(ok, "the mock got %T, not the type the workflow sent", seen)
		s.Equal(1, got.N, "the mock saw a value the workflow never sent")
		s.NotSame(sent, got, "the mock shares memory with the workflow, which races with the workflow")
	})

	s.Run("data changed after send, codec that needs the target context", func() {
		dc := converter.NewCodecDataConverter(converter.GetDefaultDataConverter(), &serCtxSigningCodec{})
		sent := &signalExternalArg{N: 1}
		seen := sendAndCapture(dc, sent, func() { sent.N = 2 })
		got, ok := seen.(*signalExternalArg)
		s.Require().True(ok, "the mock got %T, not the type the workflow sent", seen)
		s.NotSame(sent, got, "the payload did not decode with the context it was encoded with, so the mock shares memory with the workflow")
		s.Equal(1, got.N, "the mock saw a value the workflow never sent")
	})

	s.Run("decode bound to the workflow context", func() {
		var decodes []bool
		dc := &signalArgDecodeRecorder{DataConverter: converter.GetDefaultDataConverter(), decodes: &decodes}
		sendAndCapture(dc, &signalExternalArg{N: 1}, func() {})
		s.Equal([]bool{true}, decodes, "the signal arg was not decoded once with a converter bound to the workflow context, so DataConverterWithoutDeadlockDetection cannot pause the deadlock detector")
	})

	s.Run("byte slice changed after send", func() {
		sent := []byte("x")
		seen := sendAndCapture(nil, sent, func() { sent[0] = 'y' })
		got, ok := seen.([]byte)
		s.Require().True(ok, "the mock got %T, not the type the workflow sent", seen)
		s.Equal("x", string(got), "the mock saw bytes the workflow never sent")
	})

	s.Run("nil arg", func() {
		seen := sendAndCapture(nil, nil, func() {})
		s.Nil(seen, "a nil signal arg must reach the mock as nil")
	})

	s.Run("payload that does not decode", func() {
		oldLogger := s.GetLogger()
		s.SetLogger(ilog.NewNopLogger()) // the workflow panic logs a stack trace
		defer s.SetLogger(oldLogger)
		var called atomic.Bool
		env := s.NewTestWorkflowEnvironment()
		env.OnSignalExternalWorkflow(mock.Anything, "target", "", "sig", mock.Anything).Return(
			func(namespace, workflowID, runID, signalName string, arg any) error {
				called.Store(true)
				return nil
			}).Maybe()
		env.ExecuteWorkflow(func(ctx Context) error {
			return SignalExternalWorkflow(ctx, "target", "", "sig", &signalExternalUndecodableArg{N: 1}).Get(ctx, nil)
		})
		s.True(env.IsWorkflowCompleted())
		var panicErr *PanicError
		s.Require().True(errors.As(env.GetWorkflowError(), &panicErr),
			"a signal arg that does not decode must fail the workflow, got %v", env.GetWorkflowError())
		s.Contains(panicErr.Error(), `signal "sig"`, "the failure does not name the signal")
		s.False(called.Load(), "the mock got a signal arg that did not decode")
	})
}

func (s *WorkflowTestSuiteUnitTest) Test_CancelChildWorkflow() {
	childWorkflowFn := func(ctx Context) error {
		var err error
		selector := NewSelector(ctx)
		timer := NewTimer(ctx, 10*time.Second)
		selector.AddFuture(timer, func(f Future) {
			err = f.Get(ctx, nil)
		}).Select(ctx)

		fmt.Println("####")
		fmt.Println(err)
		fmt.Println("####")
		return err
	}

	workflowFn := func(ctx Context) error {

		cwo := ChildWorkflowOptions{
			Namespace:          "test-namespace",
			WorkflowRunTimeout: time.Minute,
		}

		childCtx := WithChildWorkflowOptions(ctx, cwo)
		childCtx, cancel := WithCancel(childCtx)
		childFuture := ExecuteChildWorkflow(childCtx, childWorkflowFn)
		_ = Sleep(ctx, 2*time.Second)
		cancel()

		err := childFuture.Get(childCtx, nil)
		var childWorkflowErr *ChildWorkflowExecutionError
		if !errors.As(err, &childWorkflowErr) {
			return fmt.Errorf("cancel child workflow should receive ChildWorkflowExecutionError, instead got: %v", err)
		}

		err = errors.Unwrap(childWorkflowErr)
		var err1 *CanceledError
		if !errors.As(err, &err1) {
			return fmt.Errorf("cancel child workflow cause should be CanceledError, instead got: %v", err)
		}
		return nil
	}

	env := s.NewTestWorkflowEnvironment()
	env.RegisterWorkflow(childWorkflowFn)
	env.ExecuteWorkflow(workflowFn)
	s.True(env.IsWorkflowCompleted())
	s.NoError(env.GetWorkflowError())
}

func (s *WorkflowTestSuiteUnitTest) Test_CancelExternalWorkflow() {
	workflowFn := func(ctx Context) error {
		// set namespace to be more specific
		ctx = WithWorkflowNamespace(ctx, "test-namespace")
		f1 := RequestCancelExternalWorkflow(ctx, "test-workflow-id1", "test-runid1")
		f2 := RequestCancelExternalWorkflow(ctx, "test-workflow-id2", "test-runid2")

		// cancellation 1 succeed
		err1 := f1.Get(ctx, nil)
		if err1 != nil {
			return err1
		}

		// cancellation 2 failed
		err2 := f2.Get(ctx, nil)
		if err2 == nil {
			return errors.New("cancellation 2 should fail")
		}

		return nil
	}

	env := s.NewTestWorkflowEnvironment()

	// cancellation 1 should succeed
	env.OnRequestCancelExternalWorkflow("test-namespace", "test-workflow-id1", "test-runid1").Return(nil).Once()

	// cancellation 2 should fail
	env.OnRequestCancelExternalWorkflow("test-namespace", "test-workflow-id2", "test-runid2").Return(
		func(namespace, workflowID, runID string) error {
			return errors.New("unknown external workflow")
		}).Once()

	env.ExecuteWorkflow(workflowFn)
	env.AssertExpectations(s.T())
	s.True(env.IsWorkflowCompleted())
	s.NoError(env.GetWorkflowError())
}

func (s *WorkflowTestSuiteUnitTest) Test_DisconnectedContext() {
	childWorkflowFn := func(ctx Context) (string, error) {
		err := NewTimer(ctx, time.Minute*10).Get(ctx, nil)
		if _, ok := err.(*CanceledError); ok {
			dCtx, _ := NewDisconnectedContext(ctx)
			dCtx = WithActivityOptions(dCtx, s.activityOptions)
			var cleanupResult string
			err := ExecuteActivity(dCtx, testActivityHello, "cleanup").Get(dCtx, &cleanupResult)
			return cleanupResult, err
		}

		// unexpected
		return "", errors.New("should not reach here")
	}

	workflowFn := func(ctx Context) (string, error) {
		cwo := ChildWorkflowOptions{
			WorkflowRunTimeout:  time.Hour,
			WaitForCancellation: true,
		}
		ctx = WithChildWorkflowOptions(ctx, cwo)
		childCtx, cancelChild := WithCancel(ctx)
		childFuture := ExecuteChildWorkflow(childCtx, childWorkflowFn) // execute child workflow which in turn execute another child
		NewSelector(ctx).AddFuture(childFuture, func(f Future) {
			s.Fail("f1 should not complete before t1")
		}).AddFuture(NewTimer(ctx, time.Minute), func(f Future) {
			cancelChild() // child workflow takes too long, cancel child workflow
		}).Select(ctx)

		var result string
		err := childFuture.Get(childCtx, &result)
		return result, err
	}

	env := s.NewTestWorkflowEnvironment()
	env.RegisterWorkflow(childWorkflowFn)
	env.RegisterActivity(testActivityHello)

	env.ExecuteWorkflow(workflowFn)

	s.True(env.IsWorkflowCompleted())
	s.NoError(env.GetWorkflowError())
	var workflowResult string
	err := env.GetWorkflowResult(&workflowResult)
	s.NoError(err)
	s.Equal("hello_cleanup", workflowResult)
}

func (s *WorkflowTestSuiteUnitTest) Test_WorkflowIDReusePolicy() {
	workflowFn := func(ctx Context) (string, error) {
		cwo := ChildWorkflowOptions{
			WorkflowRunTimeout:    time.Minute,
			WorkflowID:            "test-child-workflow-id",
			WorkflowIDReusePolicy: enumspb.WORKFLOW_ID_REUSE_POLICY_REJECT_DUPLICATE,
		}
		ctx = WithChildWorkflowOptions(ctx, cwo)
		var helloWorkflowResult string
		f := ExecuteChildWorkflow(ctx, testWorkflowHello)
		err := f.GetChildWorkflowExecution().Get(ctx, nil)
		s.NoError(err)
		err = f.Get(ctx, &helloWorkflowResult)
		s.NoError(err)

		// start child with duplicate workflow id, but with policy that won't allow duplicate
		f = ExecuteChildWorkflow(ctx, testWorkflowHello)
		err = f.GetChildWorkflowExecution().Get(ctx, nil)
		s.Error(err)
		err = f.Get(ctx, &helloWorkflowResult)
		s.Error(err)

		// now with policy allow duplicate
		cwo.WorkflowIDReusePolicy = enumspb.WORKFLOW_ID_REUSE_POLICY_ALLOW_DUPLICATE
		ctx = WithChildWorkflowOptions(ctx, cwo)
		f = ExecuteChildWorkflow(ctx, testWorkflowHello)
		err = f.GetChildWorkflowExecution().Get(ctx, nil)
		s.NoError(err)
		err = f.Get(ctx, &helloWorkflowResult)
		s.NoError(err)

		return helloWorkflowResult, nil
	}

	env := s.NewTestWorkflowEnvironment()
	env.RegisterWorkflow(testWorkflowHello)
	env.RegisterActivity(testActivityHello)
	env.ExecuteWorkflow(workflowFn)
	var actualResult string
	s.NoError(env.GetWorkflowResult(&actualResult))
	s.Equal("hello_world", actualResult)
}

//lint:ignore SA1019 child workflows have no conflict policy, so this is their only way to replace a running workflow
const terminateIfRunning = enumspb.WORKFLOW_ID_REUSE_POLICY_TERMINATE_IF_RUNNING

func (s *WorkflowTestSuiteUnitTest) Test_WorkflowIDReusePolicy_RunningChildOfAnotherParent() {
	const sharedChildID = "shared-child-id"
	for _, tc := range []struct {
		name          string
		policy        enumspb.WorkflowIdReusePolicy
		cron          string
		wantReplaced  bool
		wantCompleted []string
	}{
		{
			name:          "AllowDuplicate",
			policy:        enumspb.WORKFLOW_ID_REUSE_POLICY_ALLOW_DUPLICATE,
			wantCompleted: []string{"first"},
		},
		{
			name:          "TerminateIfRunning",
			policy:        terminateIfRunning,
			wantReplaced:  true,
			wantCompleted: []string{"second"},
		},
		{
			name:          "TerminateIfRunning stops cron",
			policy:        terminateIfRunning,
			cron:          "0 * * * *",
			wantReplaced:  true,
			wantCompleted: []string{"second"},
		},
	} {
		s.Run(tc.name, func() {
			var completed []string
			childFn := func(ctx Context, name string) error {
				if err := Sleep(ctx, time.Minute); err != nil {
					return err
				}
				completed = append(completed, name)
				return nil
			}
			parentFn := func(ctx Context, name, cron string) error {
				ctx = WithChildWorkflowOptions(ctx, ChildWorkflowOptions{
					WorkflowID:            sharedChildID,
					ParentClosePolicy:     enumspb.PARENT_CLOSE_POLICY_ABANDON,
					WorkflowIDReusePolicy: tc.policy,
					CronSchedule:          cron,
				})
				return ExecuteChildWorkflow(ctx, childFn, name).GetChildWorkflowExecution().Get(ctx, nil)
			}
			var firstErr, secondErr error
			rootFn := func(ctx Context) error {
				firstErr = ExecuteChildWorkflow(ctx, parentFn, "first", tc.cron).Get(ctx, nil)
				secondErr = ExecuteChildWorkflow(ctx, parentFn, "second", "").Get(ctx, nil)
				return nil
			}

			env := s.NewTestWorkflowEnvironment()
			env.RegisterWorkflow(childFn)
			env.RegisterWorkflow(parentFn)
			env.RegisterWorkflow(rootFn)
			var childErrs []error
			env.SetOnChildWorkflowCompletedListener(func(info *WorkflowInfo, _ converter.EncodedValue, err error) {
				if info.WorkflowExecution.ID == sharedChildID {
					childErrs = append(childErrs, err)
				}
			})
			env.ExecuteWorkflow(rootFn)

			s.True(env.IsWorkflowCompleted())
			s.NoError(env.GetWorkflowError())
			s.NoError(firstErr)
			s.Equal(tc.wantCompleted, completed)
			if !tc.wantReplaced {
				s.ErrorContains(secondErr, "already started")
				return
			}
			s.NoError(secondErr)
			// The run loop may stop before reporting the completion of the last detached child.
			s.NotEmpty(childErrs)
			var terminatedErr *TerminatedError
			s.ErrorAs(childErrs[0], &terminatedErr)
			s.NoError(env.GetWorkflowErrorByID(sharedChildID))
		})
	}
}

// The SDK rejects a duplicate child of the same parent before the server can apply the reuse policy, see
// https://github.com/temporalio/sdk-go/issues/1536. The test environment must not be more permissive.
func (s *WorkflowTestSuiteUnitTest) Test_WorkflowIDReusePolicy_TerminateIfRunning_SameParent() {
	childFn := func(ctx Context) error { return Sleep(ctx, time.Minute) }
	workflowFn := func(ctx Context) error {
		ctx = WithChildWorkflowOptions(ctx, ChildWorkflowOptions{
			WorkflowID:            "shared-child-id",
			WorkflowIDReusePolicy: terminateIfRunning,
		})
		first := ExecuteChildWorkflow(ctx, childFn)
		s.NoError(first.GetChildWorkflowExecution().Get(ctx, nil))
		s.ErrorContains(ExecuteChildWorkflow(ctx, childFn).Get(ctx, nil), "already started")
		return first.Get(ctx, nil)
	}

	env := s.NewTestWorkflowEnvironment()
	env.RegisterWorkflow(childFn)
	env.ExecuteWorkflow(workflowFn)
	s.True(env.IsWorkflowCompleted())
	s.NoError(env.GetWorkflowError())
}

// A child cannot take over the workflow ID of its own running ancestor.
func (s *WorkflowTestSuiteUnitTest) Test_WorkflowIDReusePolicy_TerminateIfRunning_Ancestor() {
	const middleID = "middle-id"
	options := ChildWorkflowOptions{
		WorkflowID:            middleID,
		WorkflowIDReusePolicy: terminateIfRunning,
	}
	noopFn := func(ctx Context) error { return nil }
	leafFn := func(ctx Context) error {
		return ExecuteChildWorkflow(WithChildWorkflowOptions(ctx, options), noopFn).Get(ctx, nil)
	}
	middleFn := func(ctx Context) error {
		return ExecuteChildWorkflow(WithChildWorkflowOptions(ctx, ChildWorkflowOptions{WorkflowID: "leaf-id"}), leafFn).Get(ctx, nil)
	}
	rootFn := func(ctx Context) error {
		return ExecuteChildWorkflow(WithChildWorkflowOptions(ctx, options), middleFn).Get(ctx, nil)
	}

	env := s.NewTestWorkflowEnvironment()
	env.RegisterWorkflowWithOptions(noopFn, RegisterWorkflowOptions{Name: "noop"})
	env.RegisterWorkflowWithOptions(leafFn, RegisterWorkflowOptions{Name: "leaf"})
	env.RegisterWorkflowWithOptions(middleFn, RegisterWorkflowOptions{Name: "middle"})
	env.ExecuteWorkflow(rootFn)
	s.True(env.IsWorkflowCompleted())
	s.ErrorContains(env.GetWorkflowError(), "already started")
}

// A workflow ID stays taken while its workflow waits to start, retry, or run again on its cron schedule.
func (s *WorkflowTestSuiteUnitTest) Test_WorkflowIDReusePolicy_TerminateIfRunning_NotExecuting() {
	const sharedChildID = "shared-child-id"
	for _, tc := range []struct {
		name          string
		cron          string
		mockDelay     time.Duration
		concurrent    bool
		wantCompleted []string
	}{
		{name: "between cron runs", cron: "0 * * * *", wantCompleted: []string{"first", "second"}},
		{name: "delayed mock", mockDelay: time.Hour, wantCompleted: []string{"second"}},
		{name: "concurrent start", concurrent: true},
	} {
		s.Run(tc.name, func() {
			var completed []string
			childFn := func(ctx Context, name string) error {
				if err := Sleep(ctx, time.Minute); err != nil {
					return err
				}
				completed = append(completed, name)
				return nil
			}
			parentFn := func(ctx Context, name, cron string) error {
				return ExecuteChildWorkflow(WithChildWorkflowOptions(ctx, ChildWorkflowOptions{
					WorkflowID:            sharedChildID,
					ParentClosePolicy:     enumspb.PARENT_CLOSE_POLICY_ABANDON,
					WorkflowIDReusePolicy: terminateIfRunning,
					CronSchedule:          cron,
				}), childFn, name).GetChildWorkflowExecution().Get(ctx, nil)
			}
			var firstErr, secondErr error
			rootFn := func(ctx Context) error {
				first := ExecuteChildWorkflow(ctx, parentFn, "first", tc.cron)
				if !tc.concurrent {
					if err := Sleep(ctx, 10*time.Minute); err != nil {
						return err
					}
				}
				secondErr = ExecuteChildWorkflow(ctx, parentFn, "second", "").Get(ctx, nil)
				firstErr = first.Get(ctx, nil)
				return nil
			}

			env := s.NewTestWorkflowEnvironment()
			env.SetStartTime(time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC))
			env.RegisterWorkflowWithOptions(childFn, RegisterWorkflowOptions{Name: "child"})
			env.RegisterWorkflowWithOptions(parentFn, RegisterWorkflowOptions{Name: "parent"})
			if tc.mockDelay > 0 {
				env.OnWorkflow("child", mock.Anything, "first").After(tc.mockDelay).Return(childFn)
				env.OnWorkflow("child", mock.Anything, "second").Return(childFn)
			}
			env.ExecuteWorkflow(rootFn)

			s.True(env.IsWorkflowCompleted())
			s.NoError(env.GetWorkflowError())
			s.NoError(firstErr)
			s.NoError(secondErr)
			if tc.concurrent {
				// Either parent may start its child first, but only the later child survives.
				s.Len(completed, 1)
				return
			}
			s.Equal(tc.wantCompleted, completed)
		})
	}
}

func (s *WorkflowTestSuiteUnitTest) Test_WorkflowIDReusePolicy_TerminateIfRunning_FirstParentWaiting() {
	childFn := func(ctx Context, d time.Duration) error { return Sleep(ctx, d) }
	parentFn := func(ctx Context, d time.Duration) error {
		return ExecuteChildWorkflow(WithChildWorkflowOptions(ctx, ChildWorkflowOptions{
			WorkflowID:            "shared-child-id",
			WorkflowIDReusePolicy: terminateIfRunning,
		}), childFn, d).Get(ctx, nil)
	}
	var firstErr, secondErr error
	rootFn := func(ctx Context) error {
		first := ExecuteChildWorkflow(ctx, parentFn, time.Hour)
		if err := Sleep(ctx, time.Minute); err != nil {
			return err
		}
		secondErr = ExecuteChildWorkflow(ctx, parentFn, time.Minute).Get(ctx, nil)
		firstErr = first.Get(ctx, nil)
		return nil
	}

	env := s.NewTestWorkflowEnvironment()
	env.RegisterWorkflowWithOptions(childFn, RegisterWorkflowOptions{Name: "child"})
	env.RegisterWorkflowWithOptions(parentFn, RegisterWorkflowOptions{Name: "parent"})
	env.ExecuteWorkflow(rootFn)
	s.True(env.IsWorkflowCompleted())
	s.NoError(env.GetWorkflowError())
	var terminatedErr *TerminatedError
	s.ErrorAs(firstErr, &terminatedErr)
	s.NoError(secondErr)
}

// opaqueFailureConverter loses the type of every error, as a custom failure converter may do.
type opaqueFailureConverter struct{ converter.FailureConverter }

func (c opaqueFailureConverter) FailureToError(failure *failurepb.Failure) error {
	return errors.New(failure.GetMessage())
}

func (s *WorkflowTestSuiteUnitTest) Test_WorkflowIDReusePolicy_TerminateIfRunning_CustomFailureConverter() {
	var completed []string
	childFn := func(ctx Context, name string, d time.Duration) error {
		if err := Sleep(ctx, d); err != nil {
			return err
		}
		completed = append(completed, name)
		return nil
	}
	parentFn := func(ctx Context, name, cron string, d time.Duration) error {
		child := ExecuteChildWorkflow(WithChildWorkflowOptions(ctx, ChildWorkflowOptions{
			WorkflowID:            "shared-child-id",
			ParentClosePolicy:     enumspb.PARENT_CLOSE_POLICY_ABANDON,
			WorkflowIDReusePolicy: terminateIfRunning,
			CronSchedule:          cron,
		}), childFn, name, d)
		if cron != "" {
			return child.GetChildWorkflowExecution().Get(ctx, nil)
		}
		return child.Get(ctx, nil)
	}
	rootFn := func(ctx Context) error {
		if err := ExecuteChildWorkflow(ctx, parentFn, "first", "0 * * * *", time.Minute).Get(ctx, nil); err != nil {
			return err
		}
		// The second child outlasts the first child's next cron run, which must not happen.
		return ExecuteChildWorkflow(ctx, parentFn, "second", "", 3*time.Hour).Get(ctx, nil)
	}

	env := s.NewTestWorkflowEnvironment()
	env.SetStartTime(time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC))
	env.SetFailureConverter(opaqueFailureConverter{GetDefaultFailureConverter()})
	env.RegisterWorkflowWithOptions(childFn, RegisterWorkflowOptions{Name: "child"})
	env.RegisterWorkflowWithOptions(parentFn, RegisterWorkflowOptions{Name: "parent"})
	env.ExecuteWorkflow(rootFn)
	s.True(env.IsWorkflowCompleted())
	s.NoError(env.GetWorkflowError())
	s.Equal([]string{"second"}, completed)
}

// Terminating a workflow that waits for its next run must not stop the mock clock from skipping time.
func (s *WorkflowTestSuiteUnitTest) Test_ParentClosePolicyTerminate_ChildBetweenCronRuns() {
	runs := 0
	cronFn := func(ctx Context) error { runs++; return nil }
	parentFn := func(ctx Context) error {
		child := ExecuteChildWorkflow(WithChildWorkflowOptions(ctx, ChildWorkflowOptions{
			ParentClosePolicy: enumspb.PARENT_CLOSE_POLICY_TERMINATE,
			CronSchedule:      "0 * * * *",
		}), cronFn)
		if err := child.GetChildWorkflowExecution().Get(ctx, nil); err != nil {
			return err
		}
		return Sleep(ctx, 10*time.Minute)
	}
	rootFn := func(ctx Context) error {
		if err := ExecuteChildWorkflow(ctx, parentFn).Get(ctx, nil); err != nil {
			return err
		}
		return Sleep(ctx, 24*time.Hour)
	}

	env := s.NewTestWorkflowEnvironment()
	env.SetStartTime(time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC))
	env.RegisterWorkflowWithOptions(cronFn, RegisterWorkflowOptions{Name: "cron"})
	env.RegisterWorkflowWithOptions(parentFn, RegisterWorkflowOptions{Name: "parent"})
	env.ExecuteWorkflow(rootFn)
	s.True(env.IsWorkflowCompleted())
	s.NoError(env.GetWorkflowError())
	s.Equal(1, runs)
}

func (s *WorkflowTestSuiteUnitTest) Test_WorkflowIDReusePolicy_TerminateIfRunning_ContinuedAsNewAncestor() {
	options := ChildWorkflowOptions{WorkflowID: "middle-id", WorkflowIDReusePolicy: terminateIfRunning}
	var leafErr error
	leafFn := func(ctx Context) error {
		if err := Sleep(ctx, time.Minute); err != nil {
			return err
		}
		leafErr = ExecuteChildWorkflow(WithChildWorkflowOptions(ctx, options), "middle", false).Get(ctx, nil)
		return nil
	}
	middleFn := func(ctx Context, first bool) error {
		if !first {
			return Sleep(ctx, time.Hour)
		}
		leaf := ExecuteChildWorkflow(WithChildWorkflowOptions(ctx, ChildWorkflowOptions{
			WorkflowID:        "leaf-id",
			ParentClosePolicy: enumspb.PARENT_CLOSE_POLICY_TERMINATE,
		}), leafFn)
		if err := leaf.GetChildWorkflowExecution().Get(ctx, nil); err != nil {
			return err
		}
		return NewContinueAsNewError(ctx, "middle", false)
	}
	rootFn := func(ctx Context) error {
		return ExecuteChildWorkflow(WithChildWorkflowOptions(ctx, options), "middle", true).Get(ctx, nil)
	}

	env := s.NewTestWorkflowEnvironment()
	env.RegisterWorkflowWithOptions(leafFn, RegisterWorkflowOptions{Name: "leaf"})
	env.RegisterWorkflowWithOptions(middleFn, RegisterWorkflowOptions{Name: "middle"})
	env.ExecuteWorkflow(rootFn)
	s.True(env.IsWorkflowCompleted())
	s.NoError(env.GetWorkflowError())
	s.ErrorContains(leafErr, "already started")
}

func (s *WorkflowTestSuiteUnitTest) Test_Channel() {
	workflowFn := func(ctx Context) error {

		signalCh := GetSignalChannel(ctx, "test-signal")
		doneCh := NewBufferedChannel(ctx, 100)
		selector := NewSelector(ctx)

		selector.AddReceive(signalCh, func(c ReceiveChannel, more bool) {
		}).AddReceive(doneCh, func(c ReceiveChannel, more bool) {
			var doneSignal string
			c.Receive(ctx, &doneSignal)
		})

		fanoutChs := []Channel{NewBufferedChannel(ctx, 100), NewBufferedChannel(ctx, 100)}

		processedCount := 0
		runningCount := 0

	mainLoop:
		for {
			selector.Select(ctx)
			var signal string
			if !signalCh.ReceiveAsync(&signal) {
				if runningCount > 0 {
					continue mainLoop
				}

				if processedCount < 4 {
					continue mainLoop
				}

				// continue as new
				return NewContinueAsNewError(ctx, "this-workflow")
			}

			for i := range fanoutChs {
				ch := fanoutChs[i]
				ch.SendAsync(signal)
				processedCount++
				runningCount++
				Go(ctx, func(ctx Context) {
					doneCh.SendAsync("done")
					runningCount--
				})
			}
		}
	}

	env := s.NewTestWorkflowEnvironment()

	env.RegisterDelayedCallback(func() {
		env.SignalWorkflow("test-signal", "s1")
		env.SignalWorkflow("test-signal", "s2")
	}, time.Minute)

	env.ExecuteWorkflow(workflowFn)

	s.True(env.IsWorkflowCompleted())
	err := env.GetWorkflowError()
	s.Error(err)
	var workflowErr *WorkflowExecutionError
	s.True(errors.As(err, &workflowErr))

	err = errors.Unwrap(workflowErr)
	var err1 *ContinueAsNewError
	s.True(errors.As(err, &err1))
}

func (s *WorkflowTestSuiteUnitTest) Test_ContextMisuse() {
	workflowFn := func(ctx Context) error {
		ch := NewChannel(ctx)

		Go(ctx, func(shouldUseThisCtx Context) {
			_ = Sleep(ctx, time.Hour)
			ch.Send(ctx, "done")
		})

		var done string
		ch.Receive(ctx, &done)

		return nil
	}

	env := s.NewTestWorkflowEnvironment()
	env.ExecuteWorkflow(workflowFn)

	s.True(env.IsWorkflowCompleted())
	s.Error(env.GetWorkflowError())
	s.Contains(env.GetWorkflowError().Error(), "block on coroutine which is already blocked")
}

func (s *WorkflowTestSuiteUnitTest) Test_DrainSignalChannel() {
	workflowFn := func(ctx Context) (string, error) {

		signalCh := GetSignalChannel(ctx, "test-signal")
		var s1, s2, s3 string
		signalCh.Receive(ctx, &s1)
		if !signalCh.ReceiveAsync(&s2) {
			return "", errors.New("expected signal")
		}
		if signalCh.ReceiveAsync(&s3) {
			return "", errors.New("unexpected signal")
		}
		return s1 + s2, nil
	}

	env := s.NewTestWorkflowEnvironment()

	env.RegisterDelayedCallback(func() {
		env.SignalWorkflowSkippingWorkflowTask("test-signal", "s1")
		env.SignalWorkflow("test-signal", "s2")
	}, time.Minute)

	env.ExecuteWorkflow(workflowFn)

	s.True(env.IsWorkflowCompleted())
	s.NoError(env.GetWorkflowError())
	var result string
	_ = env.GetWorkflowResult(&result)
	s.Equal("s1s2", result)
}

func (s *WorkflowTestSuiteUnitTest) Test_ActivityRetry() {
	attempt1Count := 1
	activityFailedFn := func(ctx context.Context) (string, error) {
		attempt1Count++
		return "", NewApplicationError("bad-bug", "", true, nil)
	}

	attempt2Count := 1
	activityFn := func(ctx context.Context) (string, error) {
		attempt2Count++
		info := GetActivityInfo(ctx)
		if info.Attempt < 3 {
			return "", NewApplicationError("bad-luck", "", false, nil)
		}
		return "retry-done", nil
	}

	workflowFn := func(ctx Context) (string, error) {
		ao := ActivityOptions{
			ScheduleToStartTimeout: time.Minute,
			StartToCloseTimeout:    time.Minute,
			RetryPolicy: &RetryPolicy{
				MaximumAttempts:    5,
				InitialInterval:    time.Second,
				MaximumInterval:    time.Second * 10,
				BackoffCoefficient: 2,
			},
		}
		ctx = WithActivityOptions(ctx, ao)

		err := ExecuteActivity(ctx, activityFailedFn).Get(ctx, nil)

		s.Error(err)
		var activityErr *ActivityError
		s.True(errors.As(err, &activityErr))

		err = errors.Unwrap(activityErr)
		var badBug *ApplicationError
		s.True(errors.As(err, &badBug))
		s.Equal("bad-bug", badBug.Error())

		var result string
		err = ExecuteActivity(ctx, activityFn).Get(ctx, &result)
		if err != nil {
			return "", err
		}
		return result, nil
	}

	env := s.NewTestWorkflowEnvironment()
	env.RegisterActivity(activityFailedFn)
	env.RegisterActivity(activityFn)

	// set a workflow timeout timer to test
	// if the timer will fire during activity retry
	env.SetWorkflowRunTimeout(10 * time.Second)
	env.ExecuteWorkflow(workflowFn)

	s.True(env.IsWorkflowCompleted())
	s.NoError(env.GetWorkflowError())
	var result string
	s.NoError(env.GetWorkflowResult(&result))
	s.Equal("retry-done", result)
	s.Equal(2, attempt1Count)
	s.Equal(4, attempt2Count)
}

func (s *WorkflowTestSuiteUnitTest) Test_ActivityRetry_DefaultRetry() {
	attemptCount1 := 0
	activityFn := func(ctx context.Context) (string, error) {
		attemptCount1++
		info := GetActivityInfo(ctx)
		fmt.Printf("attempt %d\n", info.Attempt)
		if info.Attempt <= 2 {
			return "", NewApplicationError("bad-luck", "", false, nil)
		}
		return "done1", nil
	}
	attemptCount2 := 0
	activityFn2 := func(ctx context.Context) (string, error) {
		attemptCount2++
		info := GetActivityInfo(ctx)
		fmt.Printf("attempt %d\n", info.Attempt)
		if info.Attempt <= 2 {
			return "", errors.New("some error")
		}
		return "done2", nil
	}

	workflowFn := func(ctx Context) (string, error) {
		ao := ActivityOptions{
			ScheduleToStartTimeout: time.Minute,
			StartToCloseTimeout:    time.Minute,
			// no retry policy, will use default one.
		}
		ctx = WithActivityOptions(ctx, ao)

		var result string
		err := ExecuteActivity(ctx, activityFn).Get(ctx, &result)
		if err != nil {
			return "", err
		}

		var result2 string
		ao2 := ActivityOptions{
			ScheduleToStartTimeout: time.Minute,
			StartToCloseTimeout:    time.Minute,
			RetryPolicy:            &RetryPolicy{}, // empty retry policy, will use default values
		}
		ctx = WithActivityOptions(ctx, ao2)
		err = ExecuteActivity(ctx, activityFn2).Get(ctx, &result2)
		if err != nil {
			return "", err
		}

		return result + result2, nil
	}

	env := s.NewTestWorkflowEnvironment()
	env.RegisterActivity(activityFn)
	env.RegisterActivity(activityFn2)

	env.SetWorkflowRunTimeout(10 * time.Minute)
	env.ExecuteWorkflow(workflowFn)

	s.True(env.IsWorkflowCompleted())
	s.NoError(env.GetWorkflowError())
	var result string
	s.NoError(env.GetWorkflowResult(&result))
	s.Equal("done1done2", result)
	s.Equal(3, attemptCount1)
	s.Equal(3, attemptCount2)
}

func (s *WorkflowTestSuiteUnitTest) Test_ActivityRetry_NoInitialInterval() {
	var attempts = 0

	activityFn := func(ctx context.Context) (bool, error) {
		info := GetActivityInfo(ctx)
		if info.Attempt < 2 {
			attempts++
			return false, errors.New("first attempt fails")
		}
		attempts++
		return true, nil
	}

	workflowFn := func(ctx Context) (bool, error) {
		ctx = WithActivityOptions(
			ctx,
			ActivityOptions{
				StartToCloseTimeout:    10 * time.Second,
				ScheduleToCloseTimeout: 10 * time.Second,
				RetryPolicy: &RetryPolicy{
					BackoffCoefficient: 2,
					MaximumAttempts:    3,
				},
			})
		activityExecution := ExecuteActivity(ctx, activityFn)
		var result bool
		err := activityExecution.Get(ctx, &result)
		println(result)
		return result, err
	}

	env := s.NewTestWorkflowEnvironment()
	env.RegisterActivity(activityFn)
	env.ExecuteWorkflow(workflowFn)
	s.NoError(env.GetWorkflowError())
	s.True(env.IsWorkflowCompleted())
	s.Equal(2, attempts)

}

func (s *WorkflowTestSuiteUnitTest) Test_ActivityRetry_NoRetries() {
	maxRetryAttempts := int32(1)
	fakeError := fmt.Errorf("fake network error")
	activityFailedFn := func(ctx context.Context) (string, error) {
		info := GetActivityInfo(ctx)
		if info.Attempt <= maxRetryAttempts {
			return "", fakeError
		}
		return "", nil
	}

	workflowFn := func(ctx Context) (string, error) {
		ao := ActivityOptions{
			ScheduleToStartTimeout: time.Minute,
			StartToCloseTimeout:    time.Minute,
			RetryPolicy: &RetryPolicy{
				InitialInterval:    time.Second,
				MaximumAttempts:    maxRetryAttempts,
				BackoffCoefficient: 0,
			},
		}
		ctx = WithActivityOptions(ctx, ao)
		err := ExecuteActivity(ctx, activityFailedFn).Get(ctx, nil)
		s.Error(err)
		return "", err
	}

	env := s.NewTestWorkflowEnvironment()
	env.SetTestTimeout(time.Hour)
	env.RegisterActivity(activityFailedFn)
	env.ExecuteWorkflow(workflowFn)

	s.True(env.IsWorkflowCompleted())
	err := env.GetWorkflowError()
	s.Error(err)

	var workflowErr *WorkflowExecutionError
	s.ErrorAs(err, &workflowErr)

	var appErr *ApplicationError
	s.ErrorAs(err, &appErr)

	s.ErrorContains(err, fakeError.Error())
}

func (s *WorkflowTestSuiteUnitTest) Test_ActivityHeartbeatRetry() {
	var startedFrom []int
	activityHeartBeatFn := func(ctx context.Context, firstTaskID, taskCount int) error {
		i := firstTaskID
		if HasHeartbeatDetails(ctx) {
			var lastProcessed int
			if err := GetHeartbeatDetails(ctx, &lastProcessed); err == nil {
				i = lastProcessed + 1
			}
		}

		startedFrom = append(startedFrom, i)

		for j := 0; i < firstTaskID+taskCount; i, j = i+1, j+1 {
			// process task i
			RecordActivityHeartbeat(ctx, i)
			if j == 2 && i < firstTaskID+taskCount-1 { // simulate failure after processing 3 tasks
				return NewApplicationError("bad-luck", "", false, nil)
			}
		}

		return nil
	}

	workflowFn := func(ctx Context) error {
		ao := ActivityOptions{
			ScheduleToStartTimeout: time.Minute,
			StartToCloseTimeout:    time.Minute,
			RetryPolicy: &RetryPolicy{
				MaximumAttempts:        3,
				InitialInterval:        time.Second,
				MaximumInterval:        time.Second * 10,
				BackoffCoefficient:     2,
				NonRetryableErrorTypes: []string{"bad-bug"},
			},
		}
		ctx = WithActivityOptions(ctx, ao)

		err := ExecuteActivity(ctx, activityHeartBeatFn, 0, 9).Get(ctx, nil)
		if err != nil {
			return err
		}
		return nil
	}

	env := s.NewTestWorkflowEnvironment()
	env.SetTestTimeout(time.Hour)
	env.RegisterActivity(activityHeartBeatFn)
	env.ExecuteWorkflow(workflowFn)

	s.True(env.IsWorkflowCompleted())
	s.NoError(env.GetWorkflowError())
	s.Equal(3, len(startedFrom))
	s.Equal([]int{0, 3, 6}, startedFrom)
}

func (s *WorkflowTestSuiteUnitTest) Test_LocalActivityRetry() {

	localActivityFn := func(ctx context.Context) (int32, error) {
		info := GetActivityInfo(ctx)
		if info.Attempt < 3 {
			return int32(-1), NewApplicationError("bad-luck", "", false, nil)
		}
		return info.Attempt, nil
	}

	var localActivityDuration time.Duration
	workflowFn := func(ctx Context) (int32, error) {
		lao := LocalActivityOptions{
			ScheduleToCloseTimeout: time.Minute,
			RetryPolicy: &RetryPolicy{
				MaximumAttempts:        3,
				InitialInterval:        time.Second,
				MaximumInterval:        time.Second * 10,
				BackoffCoefficient:     2,
				NonRetryableErrorTypes: []string{"bad-bug"},
			},
		}
		ctx = WithLocalActivityOptions(ctx, lao)

		var result int32
		startTime := Now(ctx)
		err := ExecuteLocalActivity(ctx, localActivityFn).Get(ctx, &result)
		// local activity completes in 3 attempts
		// 1st attempt executes immediately
		// 2nd attempt backoff by 1s (InitialInterval)
		// 3rd attempt backoff by 2s (BackoffCoefficient: 2)
		localActivityDuration = Now(ctx).Sub(startTime)
		if err != nil {
			return int32(-1), err
		}
		return result, nil
	}

	env := s.NewTestWorkflowEnvironment()
	env.ExecuteWorkflow(workflowFn)

	s.True(env.IsWorkflowCompleted())
	s.NoError(env.GetWorkflowError())
	var result int32
	s.NoError(env.GetWorkflowResult(&result))
	s.Equal(int32(3), result)
	s.Equal(3*time.Second, localActivityDuration)
}

func (s *WorkflowTestSuiteUnitTest) Test_LocalActivityRetry_MaxAttempts_Respected() {
	const maxAttempts = 5

	timesRan := 0
	localActivityFn := func(ctx context.Context) (int32, error) {
		timesRan++
		return int32(-1), NewApplicationError("i always fail", "", false, nil)
	}

	workflowFn := func(ctx Context) (int32, error) {
		lao := LocalActivityOptions{
			ScheduleToCloseTimeout: time.Minute,
			RetryPolicy: &RetryPolicy{
				MaximumAttempts:    maxAttempts,
				InitialInterval:    time.Second,
				MaximumInterval:    time.Second * 10,
				BackoffCoefficient: 2,
			},
		}
		ctx = WithLocalActivityOptions(ctx, lao)

		var result int32
		err := ExecuteLocalActivity(ctx, localActivityFn).Get(ctx, &result)
		if err != nil {
			return int32(-1), err
		}
		return result, nil
	}

	env := s.NewTestWorkflowEnvironment()
	env.ExecuteWorkflow(workflowFn)

	s.True(env.IsWorkflowCompleted())
	s.Error(env.GetWorkflowError())
	var result int32
	s.Error(env.GetWorkflowResult(&result))
	s.Equal(maxAttempts, timesRan)
}

func (s *WorkflowTestSuiteUnitTest) Test_LocalActivityRetryOnCancel() {
	attempts := 1
	localActivityFn := func(ctx context.Context) (int32, error) {
		attempts++
		info := GetActivityInfo(ctx)
		if info.Attempt < 3 {
			return int32(-1), NewCanceledError("details")
		}
		return info.Attempt, nil
	}

	workflowFn := func(ctx Context) (int32, error) {
		lao := LocalActivityOptions{
			ScheduleToCloseTimeout: time.Minute,
			RetryPolicy: &RetryPolicy{
				MaximumAttempts:        3,
				InitialInterval:        time.Second,
				MaximumInterval:        time.Second * 10,
				BackoffCoefficient:     2,
				NonRetryableErrorTypes: []string{"bad-bug"},
			},
		}
		ctx = WithLocalActivityOptions(ctx, lao)

		var result int32
		err := ExecuteLocalActivity(ctx, localActivityFn).Get(ctx, &result)
		if err != nil {
			return int32(-1), err
		}
		return result, nil
	}

	env := s.NewTestWorkflowEnvironment()
	env.ExecuteWorkflow(workflowFn)

	s.True(env.IsWorkflowCompleted())
	s.Error(env.GetWorkflowError())
	s.True(IsCanceledError(env.GetWorkflowError()))
	s.Equal(2, attempts)
}

func (s *WorkflowTestSuiteUnitTest) Test_ActivityRetryOnCancel() {
	workflowFn := func(ctx Context) (int32, error) {
		ao := ActivityOptions{
			ScheduleToStartTimeout: time.Minute,
			StartToCloseTimeout:    time.Minute,
			RetryPolicy: &RetryPolicy{
				MaximumAttempts:        3,
				InitialInterval:        time.Second,
				MaximumInterval:        time.Second * 10,
				BackoffCoefficient:     2,
				NonRetryableErrorTypes: []string{"bad-bug"},
			},
		}
		ctx = WithActivityOptions(ctx, ao)

		var result int32
		err := ExecuteActivity(ctx, testActivityCanceled).Get(ctx, &result)
		if err != nil {
			return int32(-1), err
		}
		return result, nil
	}

	env := s.NewTestWorkflowEnvironment()
	env.RegisterActivity(testActivityCanceled)

	env.ExecuteWorkflow(workflowFn)

	s.True(env.IsWorkflowCompleted())
	s.Error(env.GetWorkflowError())
	s.True(IsCanceledError(env.GetWorkflowError()))
}

func (s *WorkflowTestSuiteUnitTest) Test_ChildWorkflowRetry() {

	childWorkflowFn := func(ctx Context) (string, error) {
		info := GetWorkflowInfo(ctx)
		if info.Attempt < 3 {
			return "", NewApplicationError("bad-luck", "", false, nil)
		}
		return "retry-done", nil
	}

	workflowFn := func(ctx Context) (string, error) {
		cwo := ChildWorkflowOptions{
			WorkflowRunTimeout: time.Minute,
			RetryPolicy: &RetryPolicy{
				MaximumAttempts:        3,
				InitialInterval:        time.Second,
				MaximumInterval:        time.Second * 10,
				BackoffCoefficient:     2,
				NonRetryableErrorTypes: []string{"bad-bug"},
			},
		}
		ctx = WithChildWorkflowOptions(ctx, cwo)
		var childResult string
		err := ExecuteChildWorkflow(ctx, childWorkflowFn).Get(ctx, &childResult)
		if err != nil {
			return "", err
		}

		return childResult, nil
	}

	env := s.NewTestWorkflowEnvironment()
	env.RegisterWorkflow(childWorkflowFn)
	env.ExecuteWorkflow(workflowFn)

	s.True(env.IsWorkflowCompleted())
	s.NoError(env.GetWorkflowError())
	var result string
	s.NoError(env.GetWorkflowResult(&result))
	s.Equal("retry-done", result)
}

func (s *WorkflowTestSuiteUnitTest) Test_ChildWorkflowTypedSearchAttributes() {

	childWorkflowFn := func(ctx Context) error {
		sa := GetTypedSearchAttributes(ctx)
		foo, ok := sa.GetString(NewSearchAttributeKeyString("foo"))
		if !s.True(ok) || !s.Equal("bar", foo) {
			return NewApplicationErrorWithOptions("invalid foo search attribute", "Internal", ApplicationErrorOptions{
				Cause:        fmt.Errorf("expected foo search attribute to equal 'bar', got: %v", sa.untypedValue),
				NonRetryable: true,
			})
		}
		return nil
	}

	workflowFn := func(ctx Context) error {
		cwo := ChildWorkflowOptions{
			WorkflowRunTimeout: time.Minute,
			TypedSearchAttributes: NewSearchAttributes(
				NewSearchAttributeKeyString("foo").ValueSet("bar"),
			),
		}
		ctx = WithChildWorkflowOptions(ctx, cwo)
		return ExecuteChildWorkflow(ctx, childWorkflowFn).Get(ctx, nil)
	}

	env := s.NewTestWorkflowEnvironment()
	env.RegisterWorkflow(childWorkflowFn)
	env.ExecuteWorkflow(workflowFn)

	s.True(env.IsWorkflowCompleted())
	s.NoError(env.GetWorkflowError())
}

func (s *WorkflowTestSuiteUnitTest) Test_SignalChildWorkflowRetry() {
	childWorkflowFn := func(ctx Context) (string, error) {
		info := GetWorkflowInfo(ctx)
		if info.Attempt < 3 {
			return "", NewApplicationError("bad-luck", "", false, nil)
		}

		ch := GetSignalChannel(ctx, "test-signal-name")
		timeout := NewTimer(ctx, time.Second*3)
		s := NewSelector(ctx)
		var signal string
		s.AddFuture(timeout, func(f Future) {
			signal = "timeout"
		}).AddReceive(ch, func(c ReceiveChannel, more bool) {
			c.Receive(ctx, &signal)
		}).Select(ctx)

		return signal, nil
	}

	workflowFn := func(ctx Context) (string, error) {
		cwo := ChildWorkflowOptions{
			WorkflowID:         "test-retry-signal-child-workflow",
			WorkflowRunTimeout: time.Minute,
			RetryPolicy: &RetryPolicy{
				MaximumAttempts:        3,
				InitialInterval:        time.Second * 3,
				MaximumInterval:        time.Second * 3,
				BackoffCoefficient:     1,
				NonRetryableErrorTypes: []string{"bad-bug"},
			},
		}
		ctx = WithChildWorkflowOptions(ctx, cwo)
		var childResult string
		err := ExecuteChildWorkflow(ctx, childWorkflowFn).Get(ctx, &childResult)
		if err != nil {
			return "", err
		}

		return childResult, nil
	}

	env := s.NewTestWorkflowEnvironment()
	env.RegisterWorkflow(childWorkflowFn)

	env.RegisterDelayedCallback(func() {
		_ = env.SignalWorkflowByID("test-retry-signal-child-workflow", "test-signal-name", "test-signal-data")
	}, time.Second*7 /* after 2nd attempt failed, but before 3rd attempt starts */)

	env.ExecuteWorkflow(workflowFn)

	s.True(env.IsWorkflowCompleted())
	s.NoError(env.GetWorkflowError())
	var result string
	s.NoError(env.GetWorkflowResult(&result))
	s.Equal("test-signal-data", result)
}

func (s *WorkflowTestSuiteUnitTest) Test_TestWorkflowTimeoutInBusyLoop() {
	neverEndingWorkflow := func(ctx Context) error {
		for {
			_ = Sleep(ctx, time.Hour)
		}
	}

	env := s.NewTestWorkflowEnvironment()
	env.SetWorkflowRunTimeout((time.Hour * 10) + time.Minute)
	timerFiredCount := 0
	env.SetOnTimerFiredListener(func(timerID string) {
		timerFiredCount++
	})
	env.RegisterWorkflow(neverEndingWorkflow)

	env.ExecuteWorkflow(neverEndingWorkflow)
	s.Equal(10, timerFiredCount)
	err := env.GetWorkflowError()
	s.Error(err)

	var workflowErr *WorkflowExecutionError
	s.True(errors.As(err, &workflowErr))

	err = errors.Unwrap(workflowErr)
	var err1 *TimeoutError
	s.True(errors.As(err, &err1))
}

func (s *WorkflowTestSuiteUnitTest) Test_TestChildWorkflowTimeout() {
	childWorkflowFn := func(ctx Context) error {
		_ = Sleep(ctx, time.Hour*5)
		return nil
	}

	workflowFn := func(ctx Context) error {
		cwo := ChildWorkflowOptions{
			WorkflowRunTimeout: time.Hour * 3, // less than 5h that child workflow would take.
		}
		ctx = WithChildWorkflowOptions(ctx, cwo)
		err := ExecuteChildWorkflow(ctx, childWorkflowFn).Get(ctx, nil)

		s.Error(err)
		var childWorkflowErr *ChildWorkflowExecutionError
		if !errors.As(err, &childWorkflowErr) {
			return fmt.Errorf("error should be *ChildWorkflowExecutionError but got: %v", err)
		}

		err = errors.Unwrap(childWorkflowErr)
		var err1 *TimeoutError
		if !errors.As(err, &err1) {
			return fmt.Errorf("error cause should be *TimeoutError but got: %v", err)
		}

		return nil
	}

	env := s.NewTestWorkflowEnvironment()
	env.SetWorkflowRunTimeout(time.Hour * 10)
	timerFiredCount := 0
	env.SetOnTimerFiredListener(func(timerID string) {
		timerFiredCount++
	})
	env.RegisterWorkflow(childWorkflowFn)

	env.ExecuteWorkflow(workflowFn)
	s.NoError(env.GetWorkflowError())
}

func (s *WorkflowTestSuiteUnitTest) Test_SameActivityIDFromDifferentChildWorkflow() {
	childWorkflowFn := func(ctx Context) (string, error) {
		ao := ActivityOptions{
			ActivityID:             "per_workflow_unique_activity_id",
			ScheduleToStartTimeout: time.Minute,
			StartToCloseTimeout:    time.Minute,
		}
		ctx = WithActivityOptions(ctx, ao)

		info := GetWorkflowInfo(ctx)

		var result string
		err := ExecuteActivity(ctx, testActivityHello, info.WorkflowExecution.ID).Get(ctx, &result)
		if err != nil {
			return "", err
		}

		return result, nil
	}

	workflowFn := func(ctx Context) (string, error) {
		ctx1 := WithChildWorkflowOptions(ctx, ChildWorkflowOptions{
			WorkflowID:         "child_1",
			WorkflowRunTimeout: time.Minute,
		})
		f1 := ExecuteChildWorkflow(ctx1, childWorkflowFn)

		ctx2 := WithChildWorkflowOptions(ctx, ChildWorkflowOptions{
			WorkflowID:         "child_2",
			WorkflowRunTimeout: time.Minute,
		})
		f2 := ExecuteChildWorkflow(ctx2, childWorkflowFn)

		var result1, result2 string
		if err := f1.Get(ctx1, &result1); err != nil {
			return "", err
		}
		if err := f2.Get(ctx1, &result2); err != nil {
			return "", err
		}

		return result1 + " " + result2, nil
	}

	env := s.NewTestWorkflowEnvironment()
	env.RegisterWorkflow(childWorkflowFn)
	env.RegisterActivity(testActivityHello)

	env.ExecuteWorkflow(workflowFn)

	s.True(env.IsWorkflowCompleted())
	s.NoError(env.GetWorkflowError())
	var actualResult string
	s.NoError(env.GetWorkflowResult(&actualResult))
	s.Equal("hello_child_1 hello_child_2", actualResult)
}

func (s *WorkflowTestSuiteUnitTest) Test_MockChildWorkflowAlreadyRunning() {
	childWorkflowFn := func(ctx Context) error {
		return nil
	}

	runID := "run-id"
	workflowFn := func(ctx Context) error {
		cwo := ChildWorkflowOptions{
			WorkflowExecutionTimeout: time.Minute,
		}
		ctx = WithChildWorkflowOptions(ctx, cwo)
		err := ExecuteChildWorkflow(ctx, childWorkflowFn).Get(ctx, nil)
		s.Error(err)

		var alreadySytartedErr *serviceerror.WorkflowExecutionAlreadyStarted
		s.True(errors.As(err, &alreadySytartedErr))
		s.Equal(runID, alreadySytartedErr.RunId)

		return nil
	}

	env := s.NewTestWorkflowEnvironment()
	env.RegisterWorkflow(childWorkflowFn)

	env.OnWorkflow(childWorkflowFn, mock.Anything).
		Return(serviceerror.NewWorkflowExecutionAlreadyStarted("", "", runID))

	env.ExecuteWorkflow(workflowFn)
	s.NoError(env.GetWorkflowError())
}

func (s *WorkflowTestSuiteUnitTest) Test_ChildWorkflowAlreadyRunning() {
	workflowFn := func(ctx Context) (string, error) {
		ctx1 := WithChildWorkflowOptions(ctx, ChildWorkflowOptions{
			WorkflowID:            "Test_ChildWorkflowAlreadyRunning",
			WorkflowRunTimeout:    time.Minute,
			WorkflowIDReusePolicy: enumspb.WORKFLOW_ID_REUSE_POLICY_ALLOW_DUPLICATE_FAILED_ONLY,
		})

		var result1, result2 string
		err := ExecuteChildWorkflow(ctx1, testWorkflowHeartbeat, "child1", time.Millisecond).Get(ctx1, &result1)
		s.NoError(err)

		f2 := ExecuteChildWorkflow(ctx1, testWorkflowHeartbeat, "child2", time.Second)

		err = f2.Get(ctx1, &result2)
		s.Error(err)
		s.IsType(&serviceerror.WorkflowExecutionAlreadyStarted{}, err)

		return result1 + " " + result2, nil
	}

	env := s.NewTestWorkflowEnvironment()
	env.RegisterWorkflow(testWorkflowHeartbeat)
	env.RegisterActivity(testActivityHeartbeat)
	env.ExecuteWorkflow(workflowFn)

	s.True(env.IsWorkflowCompleted())
	err := env.GetWorkflowError()
	s.NoError(err)

	var result string
	s.NoError(env.GetWorkflowResult(&result))
	s.Equal("heartbeat_child1 ", result)
}

func (s *WorkflowTestSuiteUnitTest) Test_CronWorkflow() {

	failedCount, successCount, lastCompletionResult := 0, 0, 0
	cronWorkflow := func(ctx Context) (int, error) {
		info := GetWorkflowInfo(ctx)
		var result int
		if HasLastCompletionResult(ctx) {
			_ = GetLastCompletionResult(ctx, &result)
		}
		_ = Sleep(ctx, time.Second*3)
		if info.Attempt == 1 {
			failedCount++
			return 0, errors.New("please-retry")
		}
		successCount++
		result++
		lastCompletionResult = result
		return result, nil
	}

	testWorkflow := func(ctx Context) error {
		ctx1 := WithChildWorkflowOptions(ctx, ChildWorkflowOptions{
			WorkflowRunTimeout: time.Minute * 10,
			RetryPolicy: &RetryPolicy{
				MaximumAttempts:        5,
				InitialInterval:        time.Second,
				MaximumInterval:        time.Second * 10,
				BackoffCoefficient:     2,
				NonRetryableErrorTypes: []string{"bad-bug"},
			},
			CronSchedule: "0 * * * *", // hourly
		})

		cronFuture := ExecuteChildWorkflow(ctx1, cronWorkflow) // cron never stop so this future won't return

		timeoutTimer := NewTimer(ctx, time.Hour*3)
		selector := NewSelector(ctx)
		var err error
		selector.AddFuture(cronFuture, func(f Future) {
			err = errors.New("cron workflow returns, this is not expected")
		}).AddFuture(timeoutTimer, func(f Future) {
			// err will be nil
		}).Select(ctx)

		return err
	}

	env := s.NewTestWorkflowEnvironment()
	env.RegisterWorkflow(cronWorkflow)
	env.RegisterWorkflow(testWorkflow)

	startTime, _ := time.Parse(time.RFC3339, "2018-12-20T16:30:00+08:00")
	env.SetStartTime(startTime)
	env.ExecuteWorkflow(testWorkflow)

	s.True(env.IsWorkflowCompleted())
	err := env.GetWorkflowError()
	s.NoError(err)

	s.Equal(4, failedCount)
	s.Equal(4, successCount)
	s.Equal(4, lastCompletionResult)
}

func (s *WorkflowTestSuiteUnitTest) Test_CronHasLastResult() {
	cronWorkflow := func(ctx Context) (int, error) {
		var result int
		if HasLastCompletionResult(ctx) {
			_ = GetLastCompletionResult(ctx, &result)
		}

		return result + 1, nil
	}

	env := s.NewTestWorkflowEnvironment()
	env.RegisterWorkflow(cronWorkflow)
	lastResult := 3
	env.SetLastCompletionResult(lastResult)
	env.ExecuteWorkflow(cronWorkflow)

	s.True(env.IsWorkflowCompleted())
	s.NoError(env.GetWorkflowError())

	var result int
	err := env.GetWorkflowResult(&result)
	s.NoError(err)

	s.Equal(lastResult+1, result)
}

func (s *WorkflowTestSuiteUnitTest) Test_CronGetLastFailure() {
	const failstr = "some previous failure"
	cronWorkflow := func(ctx Context) (int, error) {
		var lastfail = GetLastError(ctx)
		if lastfail == nil || lastfail.Error() != failstr {
			return 1, errors.New("last failure did not contain expected message")
		}

		return 0, nil
	}

	env := s.NewTestWorkflowEnvironment()
	env.RegisterWorkflow(cronWorkflow)
	env.SetLastError(errors.New(failstr))
	env.ExecuteWorkflow(cronWorkflow)

	s.True(env.IsWorkflowCompleted())
	s.NoError(env.GetWorkflowError())
}

func (s *WorkflowTestSuiteUnitTest) Test_ActivityWithProgress() {
	activityFn := func(ctx context.Context) (int, error) {
		var progress int
		if HasHeartbeatDetails(ctx) {
			_ = GetHeartbeatDetails(ctx, &progress)
		}

		return progress + 1, nil
	}

	env := s.NewTestActivityEnvironment()
	env.RegisterActivity(activityFn)
	lastProgress := 3
	env.SetHeartbeatDetails(lastProgress)
	result, err := env.ExecuteActivity(activityFn)

	s.NoError(err)

	var newProgress int
	err = result.Get(&newProgress)
	s.NoError(err)

	s.Equal(lastProgress+1, newProgress)
}

func (s *WorkflowTestSuiteUnitTest) Test_ActivityHeartbeat() {
	env := s.NewTestActivityEnvironment()
	env.RegisterActivity(testActivityHeartbeat)
	v, err := env.ExecuteActivity(testActivityHeartbeat, "result", 1*time.Millisecond)
	s.NoError(err)
	var result string
	err = v.Get(&result)
	s.NoError(err)
	s.Equal("heartbeat_result", result)
}

func (s *WorkflowTestSuiteUnitTest) Test_ActivityGoexit() {
	fn := func(ctx context.Context) error {
		runtime.Goexit() // usually this is called by t.FailNow(), but can't call FailNow here since that would mark the test as failed.
		return nil
	}

	wf := func(ctx Context) error {
		ao := ActivityOptions{
			StartToCloseTimeout: 5 * time.Second,
		}
		ctx = WithActivityOptions(ctx, ao)
		err := ExecuteActivity(ctx, fn).Get(ctx, nil)
		return err
	}

	env := s.NewTestWorkflowEnvironment()
	env.RegisterActivity(fn)
	env.RegisterWorkflow(wf)
	env.ExecuteWorkflow(wf)
	err := env.GetWorkflowError()
	s.Error(err)
	var workflowErr *WorkflowExecutionError
	s.True(errors.As(err, &workflowErr))

	err = errors.Unwrap(workflowErr)
	var activityErr *ActivityError
	s.True(errors.As(err, &activityErr))

	err = errors.Unwrap(activityErr)
	var err1 *ApplicationError
	s.True(errors.As(err, &err1))

	s.EqualError(err1, "activity called runtime.Goexit")
}

func (s *WorkflowTestSuiteUnitTest) Test_SetWorkerStopChannel() {
	env := newTestWorkflowEnvironmentImpl(&s.WorkflowTestSuite, nil)
	c := make(chan struct{})
	env.setWorkerStopChannel(c)
	s.NotNil(env.workerStopChannel)
}

func (s *WorkflowTestSuiteUnitTest) Test_SetContinuedExecutionRunID() {
	env := newTestWorkflowEnvironmentImpl(&s.WorkflowTestSuite, nil)
	env.setContinuedExecutionRunID("some-run-id")
	s.NotNil(env.workflowInfo.ContinuedExecutionRunID)
}

func (s *WorkflowTestSuiteUnitTest) Test_ActivityTimeoutWithDetails() {
	count := 0
	timeoutFn := func() error {
		count++
		return NewTimeoutError("Activity timeout", enumspb.TIMEOUT_TYPE_START_TO_CLOSE, nil, testErrorDetails1)
	}

	timeoutWf := func(ctx Context) error {
		ao := ActivityOptions{
			StartToCloseTimeout: 5 * time.Second,
			RetryPolicy: &RetryPolicy{
				InitialInterval:    time.Second,
				BackoffCoefficient: 1.1,
				MaximumAttempts:    3,
			},
		}
		ctx = WithActivityOptions(ctx, ao)
		err := ExecuteActivity(ctx, timeoutFn).Get(ctx, nil)
		return err
	}

	wfEnv := s.NewTestWorkflowEnvironment()
	wfEnv.RegisterWorkflow(timeoutWf)
	wfEnv.RegisterActivity(timeoutFn)

	wfEnv.ExecuteWorkflow(timeoutWf)
	err := wfEnv.GetWorkflowError()
	s.Error(err)

	var workflowErr *WorkflowExecutionError
	s.True(errors.As(err, &workflowErr))

	err = errors.Unwrap(workflowErr)
	var activityErr *ActivityError
	s.True(errors.As(err, &activityErr))

	err = errors.Unwrap(activityErr)
	var timeoutErr *TimeoutError
	s.True(errors.As(err, &timeoutErr))

	s.Equal(enumspb.TIMEOUT_TYPE_START_TO_CLOSE, timeoutErr.TimeoutType())
	s.True(timeoutErr.HasLastHeartbeatDetails())
	var details string
	err = timeoutErr.LastHeartbeatDetails(&details)
	s.NoError(err)
	s.Equal(testErrorDetails1, details)
	s.Equal(3, count)

	activityEnv := s.NewTestActivityEnvironment()
	activityEnv.RegisterActivity(timeoutFn)

	_, err = activityEnv.ExecuteActivity(timeoutFn)
	s.Error(err)
	s.True(errors.As(err, &activityErr))

	err = errors.Unwrap(activityErr)
	s.True(errors.As(err, &timeoutErr))

	s.Equal(enumspb.TIMEOUT_TYPE_START_TO_CLOSE, timeoutErr.TimeoutType())
	s.True(timeoutErr.HasLastHeartbeatDetails())
	err = timeoutErr.LastHeartbeatDetails(&details)
	s.NoError(err)
	s.Equal(testErrorDetails1, details)
}

func (s *WorkflowTestSuiteUnitTest) Test_ActivityDeadlineExceeded() {
	timeoutFn := func(ctx context.Context) error {
		<-ctx.Done()
		return nil
	}

	timeoutWf := func(ctx Context) error {
		ao := ActivityOptions{
			ScheduleToStartTimeout: time.Minute,
			StartToCloseTimeout:    1 * time.Second,
		}
		ctx = WithActivityOptions(ctx, ao)
		err := ExecuteActivity(ctx, timeoutFn).Get(ctx, nil)
		return err
	}

	wfEnv := s.NewTestWorkflowEnvironment()
	wfEnv.RegisterActivity(timeoutFn)
	wfEnv.RegisterWorkflow(timeoutWf)
	wfEnv.ExecuteWorkflow(timeoutWf)
	err := wfEnv.GetWorkflowError()
	s.Error(err)

	var workflowErr *WorkflowExecutionError
	s.True(errors.As(err, &workflowErr))

	err = errors.Unwrap(workflowErr)
	var activityErr *ActivityError
	s.True(errors.As(err, &activityErr))

	err = errors.Unwrap(activityErr)
	var timeoutErr *TimeoutError
	s.True(errors.As(err, &timeoutErr))
	s.Equal(enumspb.TIMEOUT_TYPE_START_TO_CLOSE, timeoutErr.TimeoutType())
	s.Equal("context deadline exceeded", timeoutErr.cause.Error())
}

// Test_ActivityHeartbeatTimeout tests that an activity that doesn't heartbeat
// within the heartbeat timeout period will fail with a heartbeat timeout error.
// This is a regression test for https://github.com/temporalio/sdk-go/issues/1282
func (s *WorkflowTestSuiteUnitTest) Test_ActivityHeartbeatTimeout() {
	// Activity that sleeps without heartbeating
	noHeartbeatFn := func(ctx context.Context, sleepDuration time.Duration) error {
		time.Sleep(sleepDuration)
		return nil
	}

	workflowFn := func(ctx Context) error {
		ao := ActivityOptions{
			StartToCloseTimeout: 10 * time.Second,
			HeartbeatTimeout:    500 * time.Millisecond, // Short timeout for testing
			RetryPolicy: &RetryPolicy{
				MaximumAttempts: 1, // No retries
			},
		}
		ctx = WithActivityOptions(ctx, ao)
		// Activity sleeps for 2 seconds without heartbeating, should timeout after 500ms
		return ExecuteActivity(ctx, noHeartbeatFn, 2*time.Second).Get(ctx, nil)
	}

	env := s.NewTestWorkflowEnvironment()
	env.RegisterActivity(noHeartbeatFn)
	env.ExecuteWorkflow(workflowFn)

	s.True(env.IsWorkflowCompleted())
	err := env.GetWorkflowError()
	s.Error(err)

	var workflowErr *WorkflowExecutionError
	s.True(errors.As(err, &workflowErr))

	err = errors.Unwrap(workflowErr)
	var activityErr *ActivityError
	s.True(errors.As(err, &activityErr))

	err = errors.Unwrap(activityErr)
	var timeoutErr *TimeoutError
	s.True(errors.As(err, &timeoutErr))
	s.Equal(enumspb.TIMEOUT_TYPE_HEARTBEAT, timeoutErr.TimeoutType())
}

// Test_ActivityHeartbeatTimeout_WithHeartbeat tests that an activity that heartbeats
// regularly does NOT timeout, even if the heartbeat timeout is set.
func (s *WorkflowTestSuiteUnitTest) Test_ActivityHeartbeatTimeout_WithHeartbeat() {
	// Activity that heartbeats regularly
	heartbeatFn := func(ctx context.Context, sleepDuration time.Duration) error {
		// Heartbeat every 200ms
		ticker := time.NewTicker(200 * time.Millisecond)
		defer ticker.Stop()
		deadline := time.Now().Add(sleepDuration)
		for time.Now().Before(deadline) {
			select {
			case <-ctx.Done():
				return ctx.Err()
			case <-ticker.C:
				RecordActivityHeartbeat(ctx, "still alive")
			}
		}
		return nil
	}

	workflowFn := func(ctx Context) error {
		ao := ActivityOptions{
			StartToCloseTimeout: 10 * time.Second,
			HeartbeatTimeout:    500 * time.Millisecond,
			RetryPolicy: &RetryPolicy{
				MaximumAttempts: 1,
			},
		}
		ctx = WithActivityOptions(ctx, ao)
		// Activity runs for 1 second but heartbeats every 200ms
		return ExecuteActivity(ctx, heartbeatFn, 1*time.Second).Get(ctx, nil)
	}

	env := s.NewTestWorkflowEnvironment()
	env.RegisterActivity(heartbeatFn)
	env.ExecuteWorkflow(workflowFn)

	s.True(env.IsWorkflowCompleted())
	s.NoError(env.GetWorkflowError())
}

// Test_ActivityHeartbeatTimeout_WithDetails tests that heartbeat details are
// preserved when a heartbeat timeout occurs.
func (s *WorkflowTestSuiteUnitTest) Test_ActivityHeartbeatTimeout_WithDetails() {
	// Activity that sends one heartbeat with details then stops heartbeating
	partialHeartbeatFn := func(ctx context.Context) error {
		// Send one heartbeat with details
		RecordActivityHeartbeat(ctx, "last-heartbeat-data")
		// Then sleep without heartbeating
		time.Sleep(2 * time.Second)
		return nil
	}

	workflowFn := func(ctx Context) error {
		ao := ActivityOptions{
			StartToCloseTimeout: 10 * time.Second,
			HeartbeatTimeout:    500 * time.Millisecond,
			RetryPolicy: &RetryPolicy{
				MaximumAttempts: 1,
			},
		}
		ctx = WithActivityOptions(ctx, ao)
		return ExecuteActivity(ctx, partialHeartbeatFn).Get(ctx, nil)
	}

	env := s.NewTestWorkflowEnvironment()
	env.RegisterActivity(partialHeartbeatFn)
	env.ExecuteWorkflow(workflowFn)

	s.True(env.IsWorkflowCompleted())
	err := env.GetWorkflowError()
	s.Error(err)

	var workflowErr *WorkflowExecutionError
	s.True(errors.As(err, &workflowErr))

	err = errors.Unwrap(workflowErr)
	var activityErr *ActivityError
	s.True(errors.As(err, &activityErr))

	err = errors.Unwrap(activityErr)
	var timeoutErr *TimeoutError
	s.True(errors.As(err, &timeoutErr))
	s.Equal(enumspb.TIMEOUT_TYPE_HEARTBEAT, timeoutErr.TimeoutType())

	// Verify heartbeat details are preserved
	s.True(timeoutErr.HasLastHeartbeatDetails())
	var details string
	err = timeoutErr.LastHeartbeatDetails(&details)
	s.NoError(err)
	s.Equal("last-heartbeat-data", details)
}

// Test_ActivityStartToCloseTimeout tests that an activity that exceeds its
// StartToCloseTimeout will fail with a start-to-close timeout error, even if
// the activity ignores context cancellation.
func (s *WorkflowTestSuiteUnitTest) Test_ActivityStartToCloseTimeout() {
	// Activity that ignores context cancellation and runs longer than timeout
	longRunningFn := func(ctx context.Context, sleepDuration time.Duration) error {
		// Intentionally ignoring ctx.Done() to test external timeout enforcement
		time.Sleep(sleepDuration)
		return nil
	}

	workflowFn := func(ctx Context) error {
		ao := ActivityOptions{
			StartToCloseTimeout: 500 * time.Millisecond, // Short timeout for testing
			RetryPolicy: &RetryPolicy{
				MaximumAttempts: 1, // No retries
			},
		}
		ctx = WithActivityOptions(ctx, ao)
		// Activity sleeps for 2 seconds, should timeout after 500ms
		return ExecuteActivity(ctx, longRunningFn, 2*time.Second).Get(ctx, nil)
	}

	env := s.NewTestWorkflowEnvironment()
	env.RegisterActivity(longRunningFn)
	env.ExecuteWorkflow(workflowFn)

	s.True(env.IsWorkflowCompleted())
	err := env.GetWorkflowError()
	s.Error(err)

	var workflowErr *WorkflowExecutionError
	s.True(errors.As(err, &workflowErr))

	err = errors.Unwrap(workflowErr)
	var activityErr *ActivityError
	s.True(errors.As(err, &activityErr))

	err = errors.Unwrap(activityErr)
	var timeoutErr *TimeoutError
	s.True(errors.As(err, &timeoutErr))
	s.Equal(enumspb.TIMEOUT_TYPE_START_TO_CLOSE, timeoutErr.TimeoutType())
}

// Test_ActivityStartToCloseTimeout_Respects tests that an activity that completes
// within its StartToCloseTimeout does NOT timeout.
func (s *WorkflowTestSuiteUnitTest) Test_ActivityStartToCloseTimeout_Respects() {
	// Activity that completes quickly
	quickFn := func(ctx context.Context) error {
		time.Sleep(100 * time.Millisecond)
		return nil
	}

	workflowFn := func(ctx Context) error {
		ao := ActivityOptions{
			StartToCloseTimeout: 2 * time.Second,
			RetryPolicy: &RetryPolicy{
				MaximumAttempts: 1,
			},
		}
		ctx = WithActivityOptions(ctx, ao)
		return ExecuteActivity(ctx, quickFn).Get(ctx, nil)
	}

	env := s.NewTestWorkflowEnvironment()
	env.RegisterActivity(quickFn)
	env.ExecuteWorkflow(workflowFn)

	s.True(env.IsWorkflowCompleted())
	s.NoError(env.GetWorkflowError())
}

// Test_ActivityStartToCloseTimeout_HeartbeatPriority tests that when both
// HeartbeatTimeout and StartToCloseTimeout are set, the one that fires first wins.
func (s *WorkflowTestSuiteUnitTest) Test_ActivityStartToCloseTimeout_HeartbeatPriority() {
	// Activity that doesn't heartbeat - heartbeat timeout should fire first
	noHeartbeatFn := func(ctx context.Context) error {
		time.Sleep(2 * time.Second)
		return nil
	}

	workflowFn := func(ctx Context) error {
		ao := ActivityOptions{
			StartToCloseTimeout: 5 * time.Second,        // Longer timeout
			HeartbeatTimeout:    500 * time.Millisecond, // Shorter timeout - should fire first
			RetryPolicy: &RetryPolicy{
				MaximumAttempts: 1,
			},
		}
		ctx = WithActivityOptions(ctx, ao)
		return ExecuteActivity(ctx, noHeartbeatFn).Get(ctx, nil)
	}

	env := s.NewTestWorkflowEnvironment()
	env.RegisterActivity(noHeartbeatFn)
	env.ExecuteWorkflow(workflowFn)

	s.True(env.IsWorkflowCompleted())
	err := env.GetWorkflowError()
	s.Error(err)

	var workflowErr *WorkflowExecutionError
	s.True(errors.As(err, &workflowErr))

	err = errors.Unwrap(workflowErr)
	var activityErr *ActivityError
	s.True(errors.As(err, &activityErr))

	err = errors.Unwrap(activityErr)
	var timeoutErr *TimeoutError
	s.True(errors.As(err, &timeoutErr))
	// Heartbeat timeout should fire first since it's shorter
	s.Equal(enumspb.TIMEOUT_TYPE_HEARTBEAT, timeoutErr.TimeoutType())
}

// Test_ActivityStartToCloseTimeout_GracePeriod tests that SetActivityTimeoutGracePeriod
// delays when the monitoring goroutine forcibly times out activities. Activities that
// exceed the timeout but return within the grace period will still get a timeout error
// (via context.DeadlineExceeded), but the error path is through normal activity completion
// rather than the monitoring goroutine's forced timeout.
func (s *WorkflowTestSuiteUnitTest) Test_ActivityStartToCloseTimeout_GracePeriod() {
	// Activity that ignores context but completes within timeout + grace period
	slowButFinishesFn := func(ctx context.Context) error {
		// Takes 600ms total, exceeds 500ms timeout but within 500ms grace period
		time.Sleep(600 * time.Millisecond)
		return nil
	}

	workflowFn := func(ctx Context) error {
		ao := ActivityOptions{
			StartToCloseTimeout: 500 * time.Millisecond,
			RetryPolicy: &RetryPolicy{
				MaximumAttempts: 1,
			},
		}
		ctx = WithActivityOptions(ctx, ao)
		return ExecuteActivity(ctx, slowButFinishesFn).Get(ctx, nil)
	}

	env := s.NewTestWorkflowEnvironment()
	env.RegisterActivity(slowButFinishesFn)
	// Set grace period - monitoring won't fire until 1000ms (500ms + 500ms)
	// Activity finishes at 600ms, so it completes before monitoring fires
	env.SetActivityTimeoutGracePeriod(500 * time.Millisecond)
	env.ExecuteWorkflow(workflowFn)

	s.True(env.IsWorkflowCompleted())
	// Activity still times out because it exceeded StartToCloseTimeout,
	// but via context.DeadlineExceeded path (not monitoring's forced timeout)
	err := env.GetWorkflowError()
	s.Error(err)

	var workflowErr *WorkflowExecutionError
	s.True(errors.As(err, &workflowErr))

	err = errors.Unwrap(workflowErr)
	var activityErr *ActivityError
	s.True(errors.As(err, &activityErr))

	err = errors.Unwrap(activityErr)
	var timeoutErr *TimeoutError
	s.True(errors.As(err, &timeoutErr))
	s.Equal(enumspb.TIMEOUT_TYPE_START_TO_CLOSE, timeoutErr.TimeoutType())
}

// Test_ActivityStartToCloseTimeout_GracePeriodExceeded tests that activities are still
// timed out if they exceed both the timeout and the grace period.
func (s *WorkflowTestSuiteUnitTest) Test_ActivityStartToCloseTimeout_GracePeriodExceeded() {
	// Activity that ignores context cancellation entirely
	misbehavingFn := func(ctx context.Context) error {
		// Ignore ctx.Done() and sleep for a long time
		time.Sleep(2 * time.Second)
		return nil
	}

	workflowFn := func(ctx Context) error {
		ao := ActivityOptions{
			StartToCloseTimeout: 500 * time.Millisecond,
			RetryPolicy: &RetryPolicy{
				MaximumAttempts: 1,
			},
		}
		ctx = WithActivityOptions(ctx, ao)
		return ExecuteActivity(ctx, misbehavingFn).Get(ctx, nil)
	}

	env := s.NewTestWorkflowEnvironment()
	env.RegisterActivity(misbehavingFn)
	// Set a short grace period - activity will still exceed it
	env.SetActivityTimeoutGracePeriod(200 * time.Millisecond)
	env.ExecuteWorkflow(workflowFn)

	s.True(env.IsWorkflowCompleted())
	err := env.GetWorkflowError()
	s.Error(err)

	var workflowErr *WorkflowExecutionError
	s.True(errors.As(err, &workflowErr))

	err = errors.Unwrap(workflowErr)
	var activityErr *ActivityError
	s.True(errors.As(err, &activityErr))

	err = errors.Unwrap(activityErr)
	var timeoutErr *TimeoutError
	s.True(errors.As(err, &timeoutErr))
	s.Equal(enumspb.TIMEOUT_TYPE_START_TO_CLOSE, timeoutErr.TimeoutType())
}

func (s *WorkflowTestSuiteUnitTest) Test_AwaitWithTimeoutTimeout() {
	workflowFn := func(ctx Context) (bool, error) {
		return AwaitWithTimeout(ctx, time.Second, func() bool { return false })
	}

	env := s.NewTestWorkflowEnvironment()
	env.ExecuteWorkflow(workflowFn)
	s.True(env.IsWorkflowCompleted())
	s.NoError(env.GetWorkflowError())
	result := true
	_ = env.GetWorkflowResult(&result)
	s.False(result)
}

// awaitWithTimeoutConditionMetWorkflow is used by tests to verify timer cancellation behavior.
// Same logic as AwaitWithTimeoutNoTimerCancelWorkflow in test/replaytests/workflows.go.
func awaitWithTimeoutConditionMetWorkflow(ctx Context) (bool, error) {
	conditionMet := false

	Go(ctx, func(ctx Context) {
		_ = Sleep(ctx, 100*time.Millisecond)
		conditionMet = true
	})

	return AwaitWithTimeout(ctx, 10*time.Second, func() bool {
		return conditionMet
	})
}

// Test_AwaitWithTimeoutConditionMet_WithFlag verifies that when SDKFlagCancelAwaitTimerOnCondition
// is enabled (new behavior), the timer IS cancelled when the condition becomes true.
func (s *WorkflowTestSuiteUnitTest) Test_AwaitWithTimeoutConditionMet_WithFlag() {
	env := s.NewTestWorkflowEnvironment()

	// Track scheduled timers to identify the timeout timer
	var timeoutTimerID string
	env.SetOnTimerScheduledListener(func(timerID string, duration time.Duration) {
		if duration == 10*time.Second {
			timeoutTimerID = timerID
		}
	})

	// Explicitly enable the flag (it's not auto-enabled by default for new workflows)
	env.impl.sdkFlags.set(SDKFlagCancelAwaitTimerOnCondition)

	env.ExecuteWorkflow(awaitWithTimeoutConditionMetWorkflow)
	s.True(env.IsWorkflowCompleted())
	s.NoError(env.GetWorkflowError())

	result := false
	_ = env.GetWorkflowResult(&result)
	s.True(result, "AwaitWithTimeout should return true when condition is met")

	// With flag enabled, timer should be cancelled (removed from timers map)
	s.NotEmpty(timeoutTimerID, "Timeout timer should have been scheduled")
	_, timerExists := env.impl.timers[timeoutTimerID]
	s.False(timerExists, "Timer SHOULD be cancelled (removed from map) when SDKFlagCancelAwaitTimerOnCondition is enabled")
}

// Test_AwaitWithTimeoutConditionMet_WithoutFlag verifies that when SDKFlagCancelAwaitTimerOnCondition
// is disabled (old behavior), the timer is NOT cancelled when the condition becomes true.
func (s *WorkflowTestSuiteUnitTest) Test_AwaitWithTimeoutConditionMet_WithoutFlag() {
	env := s.NewTestWorkflowEnvironment()

	// Track scheduled timers to identify the timeout timer
	var timeoutTimerID string
	env.SetOnTimerScheduledListener(func(timerID string, duration time.Duration) {
		if duration == 10*time.Second {
			timeoutTimerID = timerID
		}
	})

	// Disable SdkMetadata capability to simulate old behavior (flag will return false)
	env.impl.sdkFlags = newSDKFlagSet(&workflowservice.GetSystemInfoResponse_Capabilities{SdkMetadata: false})

	env.ExecuteWorkflow(awaitWithTimeoutConditionMetWorkflow)
	s.True(env.IsWorkflowCompleted())
	s.NoError(env.GetWorkflowError())

	result := false
	_ = env.GetWorkflowResult(&result)
	s.True(result, "AwaitWithTimeout should return true when condition is met")

	// With flag disabled, timer should NOT be cancelled (still in timers map)
	s.NotEmpty(timeoutTimerID, "Timeout timer should have been scheduled")
	_, timerExists := env.impl.timers[timeoutTimerID]
	s.True(timerExists, "Timer should NOT be cancelled (still in map) when SDKFlagCancelAwaitTimerOnCondition is disabled")
}

func (s *WorkflowTestSuiteUnitTest) Test_NoDetachedChildWait() {
	// One cron+abandon and one request-cancel
	childOptionSet := []ChildWorkflowOptions{
		{
			WorkflowRunTimeout: time.Minute * 10,
			ParentClosePolicy:  enumspb.PARENT_CLOSE_POLICY_ABANDON,
			CronSchedule:       "0 * * * *",
		},
		{
			WorkflowRunTimeout: time.Minute * 10,
			ParentClosePolicy:  enumspb.PARENT_CLOSE_POLICY_REQUEST_CANCEL,
		},
	}
	for _, childOptions := range childOptionSet {
		var childCalledCount int
		childWorkflow := func(ctx Context) error {
			childCalledCount++
			return Sleep(ctx, 1000*time.Hour)
		}

		workflow := func(ctx Context) error {
			childFut := ExecuteChildWorkflow(WithChildWorkflowOptions(ctx, childOptions), childWorkflow)
			// Since the child future is _in front_ of the timer future, the child
			// will be called once
			NewSelector(ctx).
				AddFuture(childFut, func(Future) {}).
				AddFuture(NewTimer(ctx, time.Hour*3), func(Future) {}).
				Select(ctx)
			return nil
		}

		env := s.NewTestWorkflowEnvironment()
		// Without this, "ExecuteWorkflow" would run a long time
		env.SetDetachedChildWait(false)
		env.RegisterWorkflow(workflow)
		env.RegisterWorkflow(childWorkflow)
		env.ExecuteWorkflow(workflow)

		s.True(env.IsWorkflowCompleted())
		s.NoError(env.GetWorkflowError())

		s.GreaterOrEqual(childCalledCount, 1)
	}
}

func (s *WorkflowTestSuiteUnitTest) Test_ChildWorkflowActivityInfo() {
	type res struct {
		ParentWorkflowID     string
		ChildWorkflowID      string
		WorkflowIDInActivity string
	}
	activityFn := func(ctx context.Context) (res, error) {
		return res{WorkflowIDInActivity: GetActivityInfo(ctx).WorkflowExecution.ID}, nil
	}
	childWorkflowFn := func(ctx Context) (res res, err error) {
		err = ExecuteActivity(WithActivityOptions(ctx, s.activityOptions), activityFn).Get(ctx, &res)
		res.ChildWorkflowID = GetWorkflowInfo(ctx).WorkflowExecution.ID
		return
	}
	parentWorkflowFn := func(ctx Context) (res res, err error) {
		err = ExecuteChildWorkflow(ctx, childWorkflowFn).Get(ctx, &res)
		res.ParentWorkflowID = GetWorkflowInfo(ctx).WorkflowExecution.ID
		return
	}
	env := s.NewTestWorkflowEnvironment()
	env.RegisterWorkflow(childWorkflowFn)
	env.RegisterWorkflow(parentWorkflowFn)
	env.RegisterActivity(activityFn)
	env.ExecuteWorkflow(parentWorkflowFn)
	s.True(env.IsWorkflowCompleted())
	s.NoError(env.GetWorkflowError())
	var wfRes res
	s.NoError(env.GetWorkflowResult(&wfRes))
	s.NotEmpty(wfRes.ParentWorkflowID)
	s.NotEmpty(wfRes.ChildWorkflowID)
	s.NotEmpty(wfRes.WorkflowIDInActivity)
	s.NotEqual(wfRes.ParentWorkflowID, wfRes.ChildWorkflowID)
	s.Equal(wfRes.ChildWorkflowID, wfRes.WorkflowIDInActivity)
}

func (s *WorkflowTestSuiteUnitTest) Test_ActivityHeartbeatCancel() {
	var activityCallCount uint32
	env := s.NewTestWorkflowEnvironment()
	activityFn := func(ctx context.Context) error {
		atomic.AddUint32(&activityCallCount, 1)
		for {
			select {
			case <-ctx.Done():
				return nil
			case <-time.After(200 * time.Millisecond):
				RecordActivityHeartbeat(ctx)
				env.CancelWorkflow()
			}
		}
	}
	workflowFn := func(ctx Context) error {
		// Call activity function twice, second one will be with cancelled context
		ctx = WithActivityOptions(ctx, ActivityOptions{
			RetryPolicy:            &RetryPolicy{MaximumAttempts: 1},
			ScheduleToCloseTimeout: 5 * time.Second,
			HeartbeatTimeout:       1 * time.Second,
			WaitForCancellation:    true,
		})
		_ = ExecuteActivity(ctx, activityFn).Get(ctx, nil)
		return fmt.Errorf("activity error: %w", ExecuteActivity(ctx, activityFn).Get(ctx, nil))
	}
	env.RegisterActivity(activityFn)
	env.ExecuteWorkflow(workflowFn)
	s.True(env.IsWorkflowCompleted())
	s.Error(env.GetWorkflowError())
	s.Contains(env.GetWorkflowError().Error(), "activity error: canceled")
	s.Equal(1, int(atomic.LoadUint32(&activityCallCount)))
}

func (s *WorkflowTestSuiteUnitTest) Test_ActivityOnCancelledContext() {
	var activityCallCount uint32
	activityFn := func(ctx context.Context) error {
		atomic.AddUint32(&activityCallCount, 1)
		return nil
	}
	workflowFn := func(ctx Context) error {
		// Call activity function twice after cancel, neither should execute
		ctx = WithActivityOptions(ctx, ActivityOptions{
			RetryPolicy:            &RetryPolicy{MaximumAttempts: 1},
			ScheduleToCloseTimeout: 5 * time.Second,
			HeartbeatTimeout:       1 * time.Second,
			WaitForCancellation:    true,
		})
		ctx.Done().Receive(ctx, nil)
		_ = ExecuteActivity(ctx, activityFn).Get(ctx, nil)
		return fmt.Errorf("activity error: %w", ExecuteActivity(ctx, activityFn).Get(ctx, nil))
	}
	env := s.NewTestWorkflowEnvironment()
	env.RegisterActivity(activityFn)
	env.RegisterDelayedCallback(func() {
		env.CancelWorkflow()
	}, 10*time.Minute)
	env.ExecuteWorkflow(workflowFn)
	s.True(env.IsWorkflowCompleted())
	s.Error(env.GetWorkflowError())
	s.Contains(env.GetWorkflowError().Error(), "activity error: canceled")
	s.Equal(0, int(atomic.LoadUint32(&activityCallCount)))
}

func (s *WorkflowTestSuiteUnitTest) Test_WorkflowGetCurrentHistoryLength() {
	env := s.NewTestWorkflowEnvironment()
	env.SetCurrentHistoryLength(7)
	env.OnActivity(testActivityContext, mock.Anything).Return(func(ctx context.Context) (string, error) {
		env.SetCurrentHistoryLength(10)
		return "", nil
	})
	workflowFn := func(ctx Context) (int, error) {
		firstLen := GetWorkflowInfo(ctx).GetCurrentHistoryLength()
		ctx = WithActivityOptions(ctx, s.activityOptions)
		if err := ExecuteActivity(ctx, testActivityContext).Get(ctx, nil); err != nil {
			return 0, err
		}
		return firstLen + GetWorkflowInfo(ctx).GetCurrentHistoryLength(), nil
	}
	env.ExecuteWorkflow(workflowFn)
	s.NoError(env.GetWorkflowError())
	var result int
	s.NoError(env.GetWorkflowResult(&result))
	s.Equal(17, result)
}

type dummyWorkflow struct {
	a *dummyActivity
}

func (w *dummyWorkflow) SameFuncName(ctx Context, input string) error {
	return ExecuteActivity(WithActivityOptions(ctx, ActivityOptions{
		StartToCloseTimeout: time.Minute,
	}), w.a.SameFuncName, input).Get(ctx, nil)
}

type dummyActivity struct{}

func (a *dummyActivity) SameFuncName(ctx context.Context, input string) (string, error) {
	return input, nil
}

func (s *WorkflowTestSuiteUnitTest) Test_SameWorkflowAndActivityNames() {
	env := s.NewTestWorkflowEnvironment()

	env.OnActivity(new(dummyActivity).SameFuncName, mock.Anything, "input").Return("output", nil)

	env.ExecuteWorkflow(new(dummyWorkflow).SameFuncName, "input")

	s.Require().True(env.IsWorkflowCompleted())
	s.Require().NoError(env.GetWorkflowError())
}

func (s *WorkflowTestSuiteUnitTest) Test_SignalNotLost() {
	workflowFn := func(ctx Context) error {
		ch1 := GetSignalChannel(ctx, "test-signal")
		ch2 := GetSignalChannel(ctx, "test-signal-2")
		selector := NewSelector(ctx)
		var v string
		selector.AddReceive(ch1, func(c ReceiveChannel, more bool) {
			c.Receive(ctx, &v)
		})
		selector.AddDefault(func() {
			ch2.Receive(ctx, &v)
		})
		selector.Select(ctx)
		s.Require().Equal(ch1.Len(), 1)
		s.Require().Equal(v, "s2")
		selector.Select(ctx)
		s.Require().Equal(ch1.Len(), 0)
		s.Require().Equal(v, "s1")

		return nil
	}

	// send a signal after workflow has started
	env := s.NewTestWorkflowEnvironment()
	env.RegisterDelayedCallback(func() {
		env.SignalWorkflow("test-signal", "s1")
		env.SignalWorkflow("test-signal-2", "s2")
	}, 5*time.Second)
	env.ExecuteWorkflow(workflowFn)
	s.True(env.IsWorkflowCompleted())
	err := env.GetWorkflowError()
	s.NoError(err)
}

func (s *WorkflowTestSuiteUnitTest) Test_SignalLost() {
	orig := sdkFlagsAllowed[SDKFlagBlockedSelectorSignalReceive]
	sdkFlagsAllowed[SDKFlagBlockedSelectorSignalReceive] = false
	defer func() { sdkFlagsAllowed[SDKFlagBlockedSelectorSignalReceive] = orig }()

	workflowFn := func(ctx Context) error {
		ch1 := GetSignalChannel(ctx, "test-signal")
		ch2 := GetSignalChannel(ctx, "test-signal-2")
		selector := NewSelector(ctx)
		var v string
		selector.AddReceive(ch1, func(c ReceiveChannel, more bool) {
			c.Receive(ctx, &v)
		})
		selector.AddDefault(func() {
			ch2.Receive(ctx, &v)
		})
		selector.Select(ctx)
		s.Require().True(ch1.Len() == 0 && v == "s2")
		selector.Select(ctx)

		return nil
	}

	// send a signal after workflow has started
	env := s.NewTestWorkflowEnvironment()
	env.RegisterDelayedCallback(func() {
		env.SignalWorkflow("test-signal", "s1")
		env.SignalWorkflow("test-signal-2", "s2")
	}, 5*time.Second)
	env.ExecuteWorkflow(workflowFn)
	s.True(env.IsWorkflowCompleted())
	err := env.GetWorkflowError()
	s.Error(err)
	var workflowErr *WorkflowExecutionError
	s.True(errors.As(err, &workflowErr))
	s.Equal("deadline exceeded (type: ScheduleToClose)", workflowErr.cause.Error())
}

func (s *WorkflowTestSuiteUnitTest) TestChannelWorkerPattern() {
	// Two workers listening on the same channel with multiple items sent quickly.
	workflowFn := func(ctx Context) ([]int, error) {
		ch := NewChannel(ctx)
		var received []int

		Go(ctx, func(ctx Context) {
			ch.Send(ctx, 1)
			ch.Send(ctx, 2)
			ch.Send(ctx, 3)
			ch.Close()
		})

		// Two workers both selecting on the same channel
		wg := NewWaitGroup(ctx)
		wg.Add(2)
		for range 2 {
			Go(ctx, func(ctx Context) {
				defer wg.Done()
				for {
					selector := NewSelector(ctx)
					done := false
					selector.AddReceive(ch, func(c ReceiveChannel, more bool) {
						if more {
							var v int
							c.Receive(ctx, &v)
							received = append(received, v)
						} else {
							done = true
						}
					})
					selector.Select(ctx)
					if done {
						break
					}
				}
			})
		}

		wg.Wait(ctx)

		return received, nil
	}

	s.Run("OldBehaviorWithOnlyBlockedSelectorFlag", func() {
		origBlockedSelectorSignalReceive := sdkFlagsAllowed[SDKFlagBlockedSelectorSignalReceive]
		origChannelLostMsg := sdkFlagsAllowed[SDKFlagWorkflowNewChannelLostMessages]
		sdkFlagsAllowed[SDKFlagBlockedSelectorSignalReceive] = true
		sdkFlagsAllowed[SDKFlagWorkflowNewChannelLostMessages] = false
		defer func() {
			sdkFlagsAllowed[SDKFlagBlockedSelectorSignalReceive] = origBlockedSelectorSignalReceive
			sdkFlagsAllowed[SDKFlagWorkflowNewChannelLostMessages] = origChannelLostMsg
		}()

		env := s.NewTestWorkflowEnvironment()
		env.ExecuteWorkflow(workflowFn)

		s.True(env.IsWorkflowCompleted())
		s.NoError(env.GetWorkflowError())
		var received []int
		s.NoError(env.GetWorkflowResult(&received))
		// Without the fix: when multiple selector callbacks fire for the same
		// channel, each sets c.recValue immediately, overwriting the previous
		// value. The overwritten callback's readyBranch then finds c.recValue
		// already consumed, falls through to the closed channel, and receives
		// a zero value instead of the original item.
		s.Len(received, 3)
		s.ElementsMatch([]int{1, 3, 0}, received)
	})

	s.Run("DefaultBehavior", func() {
		s.Require().True(sdkFlagsAllowed[SDKFlagBlockedSelectorSignalReceive])
		s.Require().True(sdkFlagsAllowed[SDKFlagWorkflowNewChannelLostMessages])

		env := s.NewTestWorkflowEnvironment()
		env.ExecuteWorkflow(workflowFn)

		s.True(env.IsWorkflowCompleted())
		s.NoError(env.GetWorkflowError())
		var received []int
		s.NoError(env.GetWorkflowResult(&received))
		// With the fix: each callback's value is stored in its own readyBranch closure
		s.Len(received, 3)
		s.ElementsMatch([]int{1, 2, 3}, received)
	})
}
func (s *WorkflowTestSuiteUnitTest) Test_OnWorkflowMockSeesHeaderContext() {
	headerSeen := false

	childWorkflowFn := func(ctx Context) error {
		return nil
	}

	workflowFn := func(ctx Context) error {
		cwo := ChildWorkflowOptions{WorkflowRunTimeout: time.Hour}
		ctx = WithChildWorkflowOptions(ctx, cwo)
		return ExecuteChildWorkflow(ctx, childWorkflowFn).Get(ctx, nil)
	}

	env := s.NewTestWorkflowEnvironment()
	env.SetHeader(&commonpb.Header{
		Fields: map[string]*commonpb.Payload{
			testHeader: encodeString(s.T(), "test-data"),
		},
	})
	env.SetContextPropagators([]ContextPropagator{NewKeysPropagator([]string{testHeader})})
	env.RegisterWorkflow(childWorkflowFn)

	env.OnWorkflow(childWorkflowFn, mock.MatchedBy(func(ctx Context) bool {
		val := ctx.Value(contextKey(testHeader))
		if v, ok := val.(string); ok && v == "test-data" {
			headerSeen = true
		}
		return true
	})).Return(nil)

	env.ExecuteWorkflow(workflowFn)

	s.True(env.IsWorkflowCompleted())
	s.NoError(env.GetWorkflowError())
	s.True(headerSeen, "OnWorkflow mock should see propagated header in context")
	env.AssertExpectations(s.T())
}

func (s *WorkflowTestSuiteUnitTest) Test_CodecWorkflowTaskFailureErrorPreservesChain() {
	const failMatch = "codec-fail"
	cause := errors.New("codec unavailable")
	marker := converter.NewWorkflowTaskFailureError(cause)
	activityFn := func(ctx context.Context, input string) (string, error) { return input, nil }
	failingResultActivityFn := func(ctx context.Context) (string, error) { return failMatch, nil }
	childFn := func(ctx Context, input string) (string, error) { return input, nil }
	childActivityFn := func(ctx Context) error {
		return ExecuteActivity(WithActivityOptions(ctx, s.activityOptions), "activity", failMatch).Get(ctx, nil)
	}

	tests := []struct {
		name                  string
		failDecode            bool
		codecFailureConverter bool
		workflow              any
	}{
		{name: "child workflow input encode", workflow: func(ctx Context) error {
			return ExecuteChildWorkflow(ctx, "child", failMatch).Get(ctx, nil)
		}},
		{name: "activity input encode handled by workflow", workflow: func(ctx Context) error {
			_ = ExecuteActivity(WithActivityOptions(ctx, s.activityOptions), "activity", failMatch).Get(ctx, nil)
			return nil
		}},
		{name: "activity result decode", failDecode: true, workflow: func(ctx Context) error {
			var result string
			return ExecuteActivity(WithActivityOptions(ctx, s.activityOptions), "failingResultActivity").Get(ctx, &result)
		}},
		{name: "workflow result encode", workflow: func(ctx Context) (string, error) {
			return failMatch, nil
		}},
		{name: "child workflow task failure", workflow: func(ctx Context) error {
			return ExecuteChildWorkflow(ctx, "childActivity").Get(ctx, nil)
		}},
		{name: "failure details encode", codecFailureConverter: true, workflow: func(ctx Context) error {
			return NewApplicationError("failed", "type", false, nil, failMatch)
		}},
	}
	for _, tt := range tests {
		s.Run(tt.name, func() {
			var codec converter.PayloadCodec = &matchEncodeFailCodec{match: failMatch, encodeErr: marker}
			if tt.failDecode {
				codec = &matchDecodeFailCodec{match: failMatch, decodeErr: marker}
			}
			dc := converter.NewCodecDataConverter(converter.GetDefaultDataConverter(), codec)
			env := s.NewTestWorkflowEnvironment()
			env.SetDataConverter(dc)
			if tt.codecFailureConverter {
				env.SetFailureConverter(NewDefaultFailureConverter(DefaultFailureConverterOptions{DataConverter: dc}))
			}
			env.RegisterActivityWithOptions(activityFn, RegisterActivityOptions{Name: "activity"})
			env.RegisterActivityWithOptions(failingResultActivityFn, RegisterActivityOptions{Name: "failingResultActivity"})
			env.RegisterWorkflowWithOptions(childFn, RegisterWorkflowOptions{Name: "child"})
			env.RegisterWorkflowWithOptions(childActivityFn, RegisterWorkflowOptions{Name: "childActivity"})
			env.RegisterWorkflowWithOptions(tt.workflow, RegisterWorkflowOptions{Name: "workflow"})
			env.ExecuteWorkflow("workflow")

			err := env.GetWorkflowError()
			var markerErr *converter.WorkflowTaskFailureError
			s.ErrorAs(err, &markerErr)
			s.ErrorIs(err, cause)
			var panicErr *PanicError
			s.False(errors.As(err, &panicErr), "codec marker must not be converted to PanicError: %v", err)
		})
	}
}
