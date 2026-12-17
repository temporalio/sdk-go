package test_test

// Schedule time skipping (v2) integration tests.

import (
	"context"
	"fmt"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/stretchr/testify/require"
	"github.com/stretchr/testify/suite"
	commonpb "go.temporal.io/api/common/v1"
	enumspb "go.temporal.io/api/enums/v1"
	historypb "go.temporal.io/api/history/v1"
	"go.temporal.io/sdk/client"
	"go.temporal.io/sdk/internal/temporalcli"
	"go.temporal.io/sdk/testsuite"
	"go.temporal.io/sdk/timeskipping"
	"go.temporal.io/sdk/worker"
	"go.temporal.io/sdk/workflow"
)

type TimeSkippingScheduleTestSuite struct {
	*require.Assertions
	suite.Suite

	server *testsuite.DevServer
}

func TestTimeSkippingScheduleTestSuite(t *testing.T) {
	skipOnCloud(t, cloudRequiresLocalServer,
		"the suite starts a private dev server pinned to a time-skipping CLI build")
	suite.Run(t, new(TimeSkippingScheduleTestSuite))
}

func (s *TimeSkippingScheduleTestSuite) SetupTest() {
	s.Assertions = require.New(s.T())
}

func (s *TimeSkippingScheduleTestSuite) SetupSuite() {
	s.Assertions = require.New(s.T())

	srv, err := timeskipping.StartDevServer(context.Background(), testsuite.DevServerOptions{
		CachedDownload: testsuite.CachedDownload{Version: temporalcli.IntegrationServerVersion},
		ClientOptions:  &client.Options{Namespace: "default"},
		LogLevel:       "warn",
	})
	s.NoError(err)
	s.server = srv
}

func (s *TimeSkippingScheduleTestSuite) TearDownSuite() {
	if s.server != nil {
		s.NoError(s.server.Stop())
	}
}

func ScheduleTargetWorkflow(ctx workflow.Context) (string, error) {
	return "done", nil
}

func ScheduleSleepTargetWorkflow(ctx workflow.Context) (string, error) {
	if err := workflow.Sleep(ctx, time.Hour); err != nil {
		return "", err
	}
	return "done", nil
}

func (s *TimeSkippingScheduleTestSuite) startScheduleWorker(tq string) worker.Worker {
	w := worker.New(s.server.Client(), tq, worker.Options{})
	w.RegisterWorkflow(ScheduleTargetWorkflow)
	w.RegisterWorkflow(ScheduleSleepTargetWorkflow)
	s.NoError(w.Start())
	return w
}

// createSchedule makes a schedule firing every `every`, with its first tick
// `firstTick` from now. `firstTick` should be long enough to give the test
// time to finish any setup and start a fast forward, but shorter than `every`
// (so that it doesn't wrap and likewise become too short).
func (s *TimeSkippingScheduleTestSuite) createSchedule(
	ctx context.Context, tq string, wf any, every, firstTick time.Duration,
) client.ScheduleHandle {
	s.Lessf(firstTick, every,
		"firstTick=%v must be less than every=%v", firstTick, every)
	id := "sched-" + uuid.NewString()
	offset := time.Duration(time.Now().Add(firstTick).UnixNano()) % every
	handle, err := s.server.Client().ScheduleClient().Create(ctx, client.ScheduleOptions{
		ID: id,
		Spec: client.ScheduleSpec{
			Intervals: []client.ScheduleIntervalSpec{{
				Every:  every,
				Offset: offset,
			}},
		},
		Action: &client.ScheduleWorkflowAction{
			Workflow:                 wf,
			ID:                       "swf-" + uuid.NewString(),
			TaskQueue:                tq,
			WorkflowExecutionTimeout: 24 * time.Hour,
			WorkflowTaskTimeout:      time.Second,
		},
	})
	s.NoError(err)
	return handle
}

// scheduleBookkeepingWait bounds how long a test waits for the scheduler to
// finish recording what a fast-forward did.
const scheduleBookkeepingWait = 10 * time.Second

// waitForScheduleActions waits until cond holds on the schedule's description.
func (s *TimeSkippingScheduleTestSuite) waitForScheduleActions(
	ctx context.Context,
	handle client.ScheduleHandle,
	msg string,
	cond func(*client.ScheduleDescription) bool,
) {
	require.Eventually(s.T(), func() bool {
		desc, err := handle.Describe(ctx)
		return err == nil && cond(desc)
	}, scheduleBookkeepingWait, 100*time.Millisecond, msg)
}

// hasStartedAction reports whether the schedule has recorded an action whose
// workflow actually started, which is what the propagation tests go on to read.
func hasStartedAction(d *client.ScheduleDescription) bool {
	return len(d.Info.RecentActions) > 0 && d.Info.RecentActions[0].StartWorkflowResult != nil
}

// actionStatePropagation fast-forwards a fresh schedule with the given options
// and returns the time-skipping state its first action inherited.
func (s *TimeSkippingScheduleTestSuite) actionStatePropagation(
	ctx context.Context, opts timeskipping.ScheduleFastForwardOptions,
) *commonpb.TimeSkippingStatePropagation {
	tq := "tq-" + uuid.NewString()
	w := s.startScheduleWorker(tq)
	defer w.Stop()

	handle := s.createSchedule(ctx, tq, ScheduleTargetWorkflow, time.Hour, 30*time.Minute)
	defer func() { _ = handle.Delete(ctx) }()

	ok, err := timeskipping.FastForwardSchedule(ctx, handle, opts)
	s.NoError(err)
	s.True(ok)

	s.waitForScheduleActions(ctx, handle,
		"expected the schedule to have started a workflow", hasStartedAction)
	desc, err := handle.Describe(ctx)
	s.NoError(err)
	started := desc.Info.RecentActions[0].StartWorkflowResult
	s.NotNil(started)

	run := s.server.Client().GetWorkflow(ctx, started.WorkflowID, started.FirstExecutionRunID)
	e, err := findHistoryEvent(ctx, s.server.Client(), run, func(e *historypb.HistoryEvent) bool {
		return e.GetEventType() == enumspb.EVENT_TYPE_WORKFLOW_EXECUTION_STARTED
	})
	s.NoError(err)
	s.NotNil(e)
	return e.GetWorkflowExecutionStartedEventAttributes().GetTimeSkippingStatePropagation()
}

func (s *TimeSkippingScheduleTestSuite) TestFastForwardSchedulePropagatesTargetToActions() {
	ctx, cancel := context.WithTimeout(context.Background(), ctxTimeout)
	defer cancel()

	prop := s.actionStatePropagation(ctx, timeskipping.ScheduleFastForwardOptions{
		Duration:                     2 * time.Hour,
		EnableFastForwardPropagation: true,
	})
	s.NotNil(prop)
	s.NotNilf(prop.GetFastForwardTargetTime(),
		"the schedule's action carries no fast_forward_target_time: %v", prop)
}

func (s *TimeSkippingScheduleTestSuite) TestFastForwardScheduleDoesNotPropagateTargetByDefault() {
	ctx, cancel := context.WithTimeout(context.Background(), ctxTimeout)
	defer cancel()

	prop := s.actionStatePropagation(ctx, timeskipping.ScheduleFastForwardOptions{
		Duration: 2 * time.Hour,
	})
	s.NotNil(prop)
	s.Nilf(prop.GetFastForwardTargetTime(),
		"the action inherited a fast-forward target without EnableFastForwardPropagation: %v", prop)
	s.Positivef(prop.GetInitialSkippedDuration().AsDuration(),
		"the action should still inherit the schedule's skipped duration: %v", prop)
}

func (s *TimeSkippingScheduleTestSuite) TestFastForwardScheduleRequiresPositiveDuration() {
	ctx, cancel := context.WithTimeout(context.Background(), ctxTimeout)
	defer cancel()
	tq := "tq-" + uuid.NewString()
	w := s.startScheduleWorker(tq)
	defer w.Stop()

	handle := s.createSchedule(ctx, tq, ScheduleTargetWorkflow, time.Hour, 30*time.Minute)
	defer func() { _ = handle.Delete(ctx) }()

	ok, err := timeskipping.FastForwardSchedule(ctx, handle, timeskipping.ScheduleFastForwardOptions{})
	s.Error(err)
	s.False(ok)
	s.Contains(err.Error(), "requires a Duration")

	ok, err = timeskipping.FastForwardSchedule(ctx, handle,
		timeskipping.ScheduleFastForwardOptions{Duration: -time.Hour})
	s.Error(err)
	s.False(ok)
	s.Contains(err.Error(), "greater than zero")
}

func (s *TimeSkippingScheduleTestSuite) TestScheduleTimeSkippingInfoNilWhenNeverEnabled() {
	ctx, cancel := context.WithTimeout(context.Background(), ctxTimeout)
	defer cancel()
	tq := "tq-" + uuid.NewString()
	w := s.startScheduleWorker(tq)
	defer w.Stop()

	handle := s.createSchedule(ctx, tq, ScheduleTargetWorkflow, time.Hour, 30*time.Minute)
	defer func() { _ = handle.Delete(ctx) }()

	tsi, err := timeskipping.GetScheduleTimeSkippingInfo(ctx, handle)
	s.NoError(err)
	s.Nil(tsi)
}

func (s *TimeSkippingScheduleTestSuite) TestFastForwardScheduleFiresActions() {
	ctx, cancel := context.WithTimeout(context.Background(), ctxTimeout)
	defer cancel()
	tq := "tq-" + uuid.NewString()
	w := s.startScheduleWorker(tq)
	defer w.Stop()

	handle := s.createSchedule(ctx, tq, ScheduleTargetWorkflow, time.Hour, 30*time.Minute)
	defer func() { _ = handle.Delete(ctx) }()

	wallStart := time.Now()
	ok, err := timeskipping.FastForwardSchedule(ctx, handle, timeskipping.ScheduleFastForwardOptions{Duration: 3 * time.Hour})
	s.NoError(err)
	s.True(ok)

	s.waitForScheduleActions(ctx, handle, "expected >= 3 actions after a 3h fast-forward",
		func(d *client.ScheduleDescription) bool { return d.Info.NumActions >= 3 })
	s.Lessf(time.Since(wallStart), 30*time.Second,
		"3h of schedule fires took %v wall time; time skipping did not engage",
		time.Since(wallStart))
}

func (s *TimeSkippingScheduleTestSuite) TestSequentialFastForwardsOnOneSchedule() {
	ctx, cancel := context.WithTimeout(context.Background(), ctxTimeout)
	defer cancel()
	tq := "tq-" + uuid.NewString()
	w := s.startScheduleWorker(tq)
	defer w.Stop()

	handle := s.createSchedule(ctx, tq, ScheduleTargetWorkflow, time.Hour, 30*time.Minute)
	defer func() { _ = handle.Delete(ctx) }()

	var prevActions int
	for i := 1; i <= 3; i++ {
		ok, err := timeskipping.FastForwardSchedule(ctx, handle, timeskipping.ScheduleFastForwardOptions{Duration: 2 * time.Hour})
		s.NoErrorf(err, "fast-forward #%d failed", i)
		s.Truef(ok, "fast-forward #%d did not report completion", i)

		prev := prevActions
		s.waitForScheduleActions(ctx, handle,
			fmt.Sprintf("fast-forward #%d fired no new actions (still %d)", i, prev),
			func(d *client.ScheduleDescription) bool { return d.Info.NumActions > prev })
		desc, err := handle.Describe(ctx)
		s.NoError(err)
		prevActions = desc.Info.NumActions
	}
}

func (s *TimeSkippingScheduleTestSuite) TestPollScheduleFastForwardIssuedSeparately() {
	ctx, cancel := context.WithTimeout(context.Background(), ctxTimeout)
	defer cancel()
	tq := "tq-" + uuid.NewString()
	w := s.startScheduleWorker(tq)
	defer w.Stop()

	handle := s.createSchedule(ctx, tq, ScheduleTargetWorkflow, time.Hour, 30*time.Minute)
	defer func() { _ = handle.Delete(ctx) }()

	ffID := uuid.NewString()
	s.NoError(timeskipping.SetScheduleTimeSkippingConfig(ctx, handle, timeskipping.ScheduleSetTimeSkippingConfigOptions{
		Config: &client.TimeSkippingConfig{
			Enabled:           true,
			FastForwardConfig: &client.FastForwardConfig{ID: ffID, Duration: 3 * time.Hour},
		},
	}))

	res, err := timeskipping.PollScheduleFastForward(ctx, handle,
		timeskipping.SchedulePollFastForwardOptions{FastForwardID: ffID})
	s.NoError(err)
	s.True(res.Completed)
	s.Empty(res.FailedReason)

	s.waitForScheduleActions(ctx, handle, "expected the fast-forward to have fired actions",
		func(d *client.ScheduleDescription) bool { return d.Info.NumActions > 0 })
}

func (s *TimeSkippingScheduleTestSuite) TestPollScheduleFastForwardRequiresID() {
	ctx, cancel := context.WithTimeout(context.Background(), ctxTimeout)
	defer cancel()
	tq := "tq-" + uuid.NewString()
	w := s.startScheduleWorker(tq)
	defer w.Stop()

	handle := s.createSchedule(ctx, tq, ScheduleTargetWorkflow, time.Hour, 30*time.Minute)
	defer func() { _ = handle.Delete(ctx) }()

	res, err := timeskipping.PollScheduleFastForward(ctx, handle,
		timeskipping.SchedulePollFastForwardOptions{})
	s.Error(err, "a missing argument is a failure of the call, not an outcome")
	s.False(res.Completed)
	s.Contains(err.Error(), "FastForwardID")
}

func (s *TimeSkippingScheduleTestSuite) TestPollScheduleFastForwardReportsTimeSkippingDisabled() {
	// Longer timeout because of the poll.
	ctx, cancel := context.WithTimeout(context.Background(), 60*time.Second)
	defer cancel()
	tq := "tq-" + uuid.NewString()
	w := s.startScheduleWorker(tq)
	defer w.Stop()

	handle := s.createSchedule(ctx, tq, ScheduleTargetWorkflow, time.Hour, 30*time.Minute)
	defer func() { _ = handle.Delete(ctx) }()

	// Pause first so the clock cannot advance and complete the fast-forward
	// before the disable lands.
	s.NoError(handle.Pause(ctx, client.SchedulePauseOptions{Note: "hold for disable test"}))

	ffID := uuid.NewString()
	s.NoError(timeskipping.SetScheduleTimeSkippingConfig(ctx, handle, timeskipping.ScheduleSetTimeSkippingConfigOptions{
		Config: &client.TimeSkippingConfig{
			Enabled:           true,
			FastForwardConfig: &client.FastForwardConfig{ID: ffID, Duration: 3 * time.Hour},
		},
	}))
	s.NoError(timeskipping.SetScheduleTimeSkippingConfig(ctx, handle, timeskipping.ScheduleSetTimeSkippingConfigOptions{
		Config: &client.TimeSkippingConfig{Enabled: false},
	}))

	waitCtx, cancelWait := context.WithTimeout(ctx, 20*time.Second)
	defer cancelWait()
	res, err := timeskipping.PollScheduleFastForward(waitCtx, handle,
		timeskipping.SchedulePollFastForwardOptions{FastForwardID: ffID})
	s.NoError(err, "stopping without completing is an outcome, not a call failure")
	s.False(res.Completed)
	s.Contains(res.FailedReason, "no longer enabled",
		"should diagnose, not wait out the deadline")
}

func (s *TimeSkippingScheduleTestSuite) TestScheduleDescribeReturnsTimeSkippingInfo() {
	ctx, cancel := context.WithTimeout(context.Background(), ctxTimeout)
	defer cancel()
	tq := "tq-" + uuid.NewString()
	w := s.startScheduleWorker(tq)
	defer w.Stop()

	handle := s.createSchedule(ctx, tq, ScheduleTargetWorkflow, time.Hour, 30*time.Minute)
	defer func() { _ = handle.Delete(ctx) }()

	ok, err := timeskipping.FastForwardSchedule(ctx, handle, timeskipping.ScheduleFastForwardOptions{Duration: 2 * time.Hour})
	s.NoError(err)
	s.True(ok)

	tsi, err := timeskipping.GetScheduleTimeSkippingInfo(ctx, handle)
	s.NoError(err)
	s.NotNil(tsi)
	s.False(tsi.CurrentTime.IsZero(), "expected the schedule's virtual clock to be reported")

	s.True(tsi.FastForwardInfo.HasCompleted,
		"expected the fast-forward to be recorded as completed")
	s.False(tsi.EffectiveConfig.Enabled,
		"expected time skipping to auto-disable once the target time was reached")

	s.Greaterf(tsi.CurrentTime.Sub(time.Now()), 90*time.Minute,
		"expected the schedule clock to be ~2h ahead, got %v",
		tsi.CurrentTime)
}

func (s *TimeSkippingScheduleTestSuite) TestSchedulePropagatesTimeSkippingToWorkflows() {
	ctx, cancel := context.WithTimeout(context.Background(), ctxTimeout)
	defer cancel()
	tq := "tq-" + uuid.NewString()
	w := s.startScheduleWorker(tq)
	defer w.Stop()

	handle := s.createSchedule(ctx, tq, ScheduleSleepTargetWorkflow, time.Hour, 30*time.Minute)
	defer func() { _ = handle.Delete(ctx) }()

	wallStart := time.Now()
	ok, err := timeskipping.FastForwardSchedule(ctx, handle, timeskipping.ScheduleFastForwardOptions{Duration: 2 * time.Hour})
	s.NoError(err)
	s.True(ok)

	s.waitForScheduleActions(ctx, handle,
		"expected the schedule to have started a workflow", hasStartedAction)
	desc, err := handle.Describe(ctx)
	s.NoError(err)
	s.Lessf(time.Since(wallStart), 30*time.Second,
		"actions sleeping 1h each took %v wall time; skipping did not propagate",
		time.Since(wallStart))

	// The schedule's action should carry propagated time skipping state on its
	// WorkflowExecutionStarted event, the same way a child workflow does.
	started := desc.Info.RecentActions[0].StartWorkflowResult
	s.NotNil(started)
	run := s.server.Client().GetWorkflow(ctx, started.WorkflowID, started.FirstExecutionRunID)

	iter := s.server.Client().GetWorkflowHistory(ctx, run.GetID(), run.GetRunID(), false,
		enumspb.HISTORY_EVENT_FILTER_TYPE_ALL_EVENT)
	var startedAttrs *historypb.WorkflowExecutionStartedEventAttributes
	for iter.HasNext() {
		e, err := iter.Next()
		s.NoError(err)
		if e.GetEventType() == enumspb.EVENT_TYPE_WORKFLOW_EXECUTION_STARTED {
			startedAttrs = e.GetWorkflowExecutionStartedEventAttributes()
			break
		}
	}
	s.NotNil(startedAttrs)
	s.NotNilf(startedAttrs.GetTimeSkippingStatePropagation(),
		"schedule-started workflow has no time_skipping_state_propagation on its "+
			"WorkflowExecutionStarted event")

	// And it should actually skip: a 1h sleep must not cost an hour of wall time.
	s.NoError(run.Get(ctx, nil))
	s.Lessf(time.Since(wallStart), 60*time.Second,
		"the schedule's 1h-sleeping action took %v wall time", time.Since(wallStart))
}

func (s *TimeSkippingScheduleTestSuite) TestScheduleWithPropagationDisabled() {
	ctx, cancel := context.WithTimeout(context.Background(), ctxTimeout)
	defer cancel()
	tq := "tq-" + uuid.NewString()
	w := s.startScheduleWorker(tq)
	defer w.Stop()

	handle := s.createSchedule(ctx, tq, ScheduleTargetWorkflow, time.Hour, 30*time.Minute)
	defer func() { _ = handle.Delete(ctx) }()

	s.NoError(timeskipping.SetScheduleTimeSkippingConfig(ctx, handle, timeskipping.ScheduleSetTimeSkippingConfigOptions{
		Config: &client.TimeSkippingConfig{DisablePropagation: true},
	}))
	// Ask for propagation anyway: DisablePropagation has to win.
	ok, err := timeskipping.FastForwardSchedule(ctx, handle,
		timeskipping.ScheduleFastForwardOptions{
			Duration:                     2 * time.Hour,
			EnableFastForwardPropagation: true,
		})
	s.NoError(err)
	s.True(ok, "the schedule's own clock should still fast-forward")

	s.waitForScheduleActions(ctx, handle,
		"expected the schedule to have started a workflow", hasStartedAction)
	desc, err := handle.Describe(ctx)
	s.NoError(err)

	started := desc.Info.RecentActions[0].StartWorkflowResult
	s.NotNil(started)
	run := s.server.Client().GetWorkflow(ctx, started.WorkflowID, started.FirstExecutionRunID)

	iter := s.server.Client().GetWorkflowHistory(ctx, run.GetID(), run.GetRunID(), false,
		enumspb.HISTORY_EVENT_FILTER_TYPE_ALL_EVENT)
	var startedAttrs *historypb.WorkflowExecutionStartedEventAttributes
	for iter.HasNext() {
		e, err := iter.Next()
		s.NoError(err)
		if e.GetEventType() == enumspb.EVENT_TYPE_WORKFLOW_EXECUTION_STARTED {
			startedAttrs = e.GetWorkflowExecutionStartedEventAttributes()
			break
		}
	}
	s.NotNil(startedAttrs)

	prop := startedAttrs.GetTimeSkippingStatePropagation()
	s.NotNil(prop, "virtual start time should still propagate")
	s.Nilf(prop.GetFastForwardTargetTime(),
		"DisablePropagation was set, but the action inherited a fast-forward target: %v", prop)

	tsi, err := timeskipping.GetWorkflowTimeSkippingInfo(ctx, s.server.Client(), run)
	s.NoError(err)
	if tsi != nil && tsi.EffectiveConfig != nil {
		s.False(tsi.EffectiveConfig.Enabled,
			"DisablePropagation was set, but the action has time skipping enabled")
	}
}

func (s *TimeSkippingScheduleTestSuite) TestScheduleCurrentTimeAdvances() {
	ctx, cancel := context.WithTimeout(context.Background(), ctxTimeout)
	defer cancel()
	tq := "tq-" + uuid.NewString()
	w := s.startScheduleWorker(tq)
	defer w.Stop()

	handle := s.createSchedule(ctx, tq, ScheduleTargetWorkflow, time.Hour, 30*time.Minute)
	defer func() { _ = handle.Delete(ctx) }()

	before, err := timeskipping.GetScheduleCurrentTime(ctx, handle)
	s.NoError(err)
	s.WithinDuration(time.Now(), before, time.Minute,
		"a schedule that has never skipped time should report the wall clock")

	ok, err := timeskipping.FastForwardSchedule(ctx, handle,
		timeskipping.ScheduleFastForwardOptions{Duration: 3 * time.Hour})
	s.NoError(err)
	s.True(ok)

	after, err := timeskipping.GetScheduleCurrentTime(ctx, handle)
	s.NoError(err)
	s.WithinDurationf(before.Add(3*time.Hour), after, 5*time.Minute,
		"expected the virtual clock to advance ~3h, went from %v to %v", before, after)
}

func (s *TimeSkippingScheduleTestSuite) TestNilConfigClearsActiveFastForward() {
	// Longer timeout because of the poll.
	ctx, cancel := context.WithTimeout(context.Background(), 60*time.Second)
	defer cancel()
	tq := "tq-" + uuid.NewString()
	w := s.startScheduleWorker(tq)
	defer w.Stop()

	handle := s.createSchedule(ctx, tq, ScheduleTargetWorkflow, time.Hour, 30*time.Minute)
	defer func() { _ = handle.Delete(ctx) }()

	// Pause first so the clock cannot advance and complete the fast-forward
	// before the clear lands.
	s.NoError(handle.Pause(ctx, client.SchedulePauseOptions{Note: "hold for nil-clear test"}))

	ffID := uuid.NewString()
	s.NoError(timeskipping.SetScheduleTimeSkippingConfig(ctx, handle, timeskipping.ScheduleSetTimeSkippingConfigOptions{
		Config: &client.TimeSkippingConfig{
			Enabled:           true,
			FastForwardConfig: &client.FastForwardConfig{ID: ffID, Duration: 3 * time.Hour},
		},
	}))

	tsi, err := timeskipping.GetScheduleTimeSkippingInfo(ctx, handle)
	s.NoError(err)
	s.NotNil(tsi)
	s.True(tsi.EffectiveConfig.Enabled, "expected the fast-forward to be in flight before clearing")

	s.NoError(timeskipping.SetScheduleTimeSkippingConfig(ctx, handle, timeskipping.ScheduleSetTimeSkippingConfigOptions{Config: nil}))

	tsi, err = timeskipping.GetScheduleTimeSkippingInfo(ctx, handle)
	s.NoError(err)
	s.NotNil(tsi)
	s.False(tsi.EffectiveConfig.Enabled, "expected a nil Config to clear time skipping")

	waitCtx, cancelWait := context.WithTimeout(ctx, 20*time.Second)
	defer cancelWait()
	res, err := timeskipping.PollScheduleFastForward(waitCtx, handle,
		timeskipping.SchedulePollFastForwardOptions{FastForwardID: ffID})
	s.NoError(err, "stopping without completing is an outcome, not a call failure")
	s.False(res.Completed, "the cleared fast-forward must not complete")
}

func (s *TimeSkippingScheduleTestSuite) TestFastForwardScheduleRejectsAReplacedFastForward() {
	// Longer timeout because of the poll.
	ctx, cancel := context.WithTimeout(context.Background(), 60*time.Second)
	defer cancel()
	tq := "tq-" + uuid.NewString()
	w := s.startScheduleWorker(tq)
	defer w.Stop()

	handle := s.createSchedule(ctx, tq, ScheduleTargetWorkflow, time.Hour, 30*time.Minute)
	defer func() { _ = handle.Delete(ctx) }()

	// Paused so the clock cannot advance and complete the first fast-forward
	// before the replacement lands.
	s.NoError(handle.Pause(ctx, client.SchedulePauseOptions{Note: "hold for replacement test"}))

	type result struct {
		ok  bool
		err error
	}
	done := make(chan result, 1)

	// Start the first fast-forward.
	go func() {
		ok, err := timeskipping.FastForwardSchedule(ctx, handle,
			timeskipping.ScheduleFastForwardOptions{Duration: 3 * time.Hour})
		done <- result{ok, err}
	}()

	// Wait for the fast-forward under test to reach the server before replacing it.
	s.waitForScheduleActions(ctx, handle, "expected the fast-forward to be recorded",
		func(d *client.ScheduleDescription) bool {
			return d.Info.TimeSkippingInfo != nil && d.Info.TimeSkippingInfo.FastForwardInfo != nil
		})
	replacementID := uuid.NewString()
	s.NoError(timeskipping.SetScheduleTimeSkippingConfig(ctx, handle, timeskipping.ScheduleSetTimeSkippingConfigOptions{
		Config: &client.TimeSkippingConfig{
			Enabled:           true,
			FastForwardConfig: &client.FastForwardConfig{ID: replacementID, Duration: 9 * time.Hour},
		},
	}))

	res := <-done
	s.Error(res.err)
	s.False(res.ok)
	s.Contains(res.err.Error(), "was replaced by")
	s.Contains(res.err.Error(), replacementID,
		"the error must name the replacement, not the fast-forward it replaced")

	tsi, err := timeskipping.GetScheduleTimeSkippingInfo(ctx, handle)
	s.NoError(err)
	s.NotNil(tsi)
	s.NotNil(tsi.FastForwardInfo)
	s.Equal(replacementID, tsi.FastForwardInfo.ID,
		"the replacement should be the schedule's current fast-forward")
}

// createScheduleEndingAt makes a schedule ending at endAt whose spec defines no
// firing times at all, so NextActionTimes stays empty. A schedule with an
// action pending before endAt would read as still acting, which is the state
// these tests must not be in.
func (s *TimeSkippingScheduleTestSuite) createScheduleEndingAt(
	ctx context.Context, tq string, endAt time.Time,
) client.ScheduleHandle {
	handle, err := s.server.Client().ScheduleClient().Create(ctx, client.ScheduleOptions{
		ID:   "sched-" + uuid.NewString(),
		Spec: client.ScheduleSpec{EndAt: endAt},
		Action: &client.ScheduleWorkflowAction{
			Workflow:                 ScheduleTargetWorkflow,
			ID:                       "swf-" + uuid.NewString(),
			TaskQueue:                tq,
			WorkflowExecutionTimeout: 24 * time.Hour,
			WorkflowTaskTimeout:      time.Second,
		},
	})
	s.NoError(err)
	return handle
}

func (s *TimeSkippingScheduleTestSuite) TestFastForwardScheduleCompletesWhenEndAtIsAfterTarget() {
	ctx, cancel := context.WithTimeout(context.Background(), ctxTimeout)
	defer cancel()
	tq := "tq-" + uuid.NewString()

	handle := s.createScheduleEndingAt(ctx, tq, time.Now().UTC().Add(30*time.Minute))
	defer func() { s.NoError(handle.Delete(ctx)) }()

	before, err := timeskipping.GetScheduleCurrentTime(ctx, handle)
	s.NoError(err)

	ok, err := timeskipping.FastForwardSchedule(ctx, handle,
		timeskipping.ScheduleFastForwardOptions{Duration: time.Minute})
	s.NoError(err, "EndAt is after the target, so the fast-forward was not interrupted")
	s.True(ok)

	after, err := timeskipping.GetScheduleCurrentTime(ctx, handle)
	s.NoError(err)
	s.GreaterOrEqual(after.Sub(before), time.Minute,
		"the virtual clock must have advanced; time skipping did not engage")
}

func (s *TimeSkippingScheduleTestSuite) TestFastForwardScheduleIsInterruptedWhenEndAtIsBeforeTarget() {
	ctx, cancel := context.WithTimeout(context.Background(), ctxTimeout)
	defer cancel()
	tq := "tq-" + uuid.NewString()

	handle := s.createScheduleEndingAt(ctx, tq, time.Now().UTC().Add(time.Minute))
	defer func() { s.NoError(handle.Delete(ctx)) }()

	before, err := timeskipping.GetScheduleCurrentTime(ctx, handle)
	s.NoError(err)

	_, err = timeskipping.FastForwardSchedule(ctx, handle,
		timeskipping.ScheduleFastForwardOptions{Duration: time.Hour})
	var interrupted *timeskipping.FastForwardInterruptedError
	s.Require().ErrorAs(err, &interrupted,
		"expected an interruption when EndAt precedes the target, got %v", err)
	s.Equal(handle.GetID(), interrupted.TargetID)
	s.Contains(interrupted.Reason, "EndAt")

	after, err := timeskipping.GetScheduleCurrentTime(ctx, handle)
	s.NoError(err)
	s.GreaterOrEqual(after.Sub(before), time.Hour,
		"the virtual clock must have advanced; time skipping did not engage")
}
