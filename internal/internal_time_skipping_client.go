package internal

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/google/uuid"
	commonpb "go.temporal.io/api/common/v1"
	enumspb "go.temporal.io/api/enums/v1"
	historypb "go.temporal.io/api/history/v1"
	"go.temporal.io/api/serviceerror"
	"go.temporal.io/api/workflowservice/v1"
	"google.golang.org/grpc/codes"
	"google.golang.org/protobuf/types/known/durationpb"
)

const scheduleFastForwardPollInterval = 100 * time.Millisecond

// toProto converts the config to its proto counterpart.
func (c *TimeSkippingConfig) toProto() *commonpb.TimeSkippingConfig {
	if c == nil {
		return nil
	}
	return &commonpb.TimeSkippingConfig{
		Enabled:             c.Enabled,
		DisablePropagation:  c.DisablePropagation,
		MaxSessionSkipCount: c.MaxSessionSkipCount,
		FastForwardConfig:   c.FastForwardConfig.toProto(),
	}
}

// toProto converts the config to its proto counterpart.
func (c *FastForwardConfig) toProto() *commonpb.FastForwardConfig {
	if c == nil {
		return nil
	}
	return &commonpb.FastForwardConfig{
		Id:                           c.ID,
		Duration:                     durationpb.New(c.Duration),
		EnableFastForwardPropagation: c.EnableFastForwardPropagation,
	}
}

func timeSkippingConfigFromProto(p *commonpb.TimeSkippingConfig) *TimeSkippingConfig {
	if p == nil {
		return nil
	}
	return &TimeSkippingConfig{
		Enabled:             p.GetEnabled(),
		DisablePropagation:  p.GetDisablePropagation(),
		MaxSessionSkipCount: p.GetMaxSessionSkipCount(),
		FastForwardConfig:   fastForwardConfigFromProto(p.GetFastForwardConfig()),
	}
}

func fastForwardConfigFromProto(p *commonpb.FastForwardConfig) *FastForwardConfig {
	if p == nil {
		return nil
	}
	return &FastForwardConfig{
		ID:                           p.GetId(),
		Duration:                     p.GetDuration().AsDuration(),
		EnableFastForwardPropagation: p.GetEnableFastForwardPropagation(),
	}
}

func timeSkippingInfoFromProto(p *commonpb.TimeSkippingInfo) *TimeSkippingInfo {
	if p == nil {
		return nil
	}
	return &TimeSkippingInfo{
		CurrentTime:             safeAsTime(p.GetCurrentTime()),
		EffectiveConfig:         timeSkippingConfigFromProto(p.GetEffectiveConfig()),
		FastForwardInfo:         timeSkippingFastForwardInfoFromProto(p.GetFastForwardInfo()),
		CurrentSessionSkipCount: p.GetCurrentSessionSkipCount(),
	}
}

func timeSkippingFastForwardInfoFromProto(p *commonpb.TimeSkippingFastForwardInfo) *TimeSkippingFastForwardInfo {
	if p == nil {
		return nil
	}
	return &TimeSkippingFastForwardInfo{
		ID:           p.GetFastForwardId(),
		Duration:     p.GetFastForwardDuration().AsDuration(),
		TargetTime:   safeAsTime(p.GetTargetTime()),
		HasCompleted: p.GetHasCompleted(),
	}
}

// FastForwardWorkflow issues a fast-forward on the workflow and waits for it
// to complete.
//
// With a Duration: bounded — sends a [TimeSkippingConfig] carrying a fresh
// [FastForwardConfig] and long-polls PollWorkflowExecutionTimeSkipping for
// completion. Returns (true, nil) on FF completion; (false, nil) when the
// fast-forward is reset or cleared by time skipping being disabled;
// (false, [FastForwardInterruptedError]) when the workflow chain ends first;
// (false, err) when a different fast-forward has replaced this one, which it
// can never recover from.
//
// Without a Duration: unbounded — enables time skipping (no bounded FF) and
// waits for the execution to end, following the chain across retry,
// continue-as-new and cron. Returns (false, nil) once it ends.
//
// Exposed as: [go.temporal.io/sdk/timeskipping.FastForwardWorkflow]
//
// NOTE: Experimental
func FastForwardWorkflow(
	ctx context.Context, c Client, run WorkflowRun, options FastForwardWorkflowOptions,
) (bool, error) {
	wc, err := workflowClientFrom(c)
	if err != nil {
		return false, err
	}
	if options.Duration < 0 {
		return false, fmt.Errorf(
			"FastForwardWorkflow needs a Duration of zero (unbounded) or more, got %v",
			options.Duration)
	}
	if options.Duration == 0 {
		if options.EnableFastForwardPropagation {
			return false, errors.New(
				"FastForwardWorkflow needs a non-zero Duration to set EnableFastForwardPropagation")
		}
		return enableUnboundedAndWait(ctx, wc, run)
	}
	return doBoundedFastForward(
		ctx, wc, run, options.Duration, options.EnableFastForwardPropagation)
}

// GetWorkflowTimeSkippingInfo fetches the workflow's [TimeSkippingInfo] via
// [Client.DescribeWorkflow]. Returns (nil, nil) if the workflow has never had time
// skipping enabled.
//
// Exposed as: [go.temporal.io/sdk/timeskipping.GetWorkflowTimeSkippingInfo]
//
// NOTE: Experimental
func GetWorkflowTimeSkippingInfo(
	ctx context.Context, c Client, run WorkflowRun,
) (*TimeSkippingInfo, error) {
	live, err := targetLiveRun(ctx, c, run)
	if err != nil {
		return nil, err
	}
	return live.info, nil
}

// GetWorkflowCurrentTime returns the workflow's current virtual clock, read
// from [TimeSkippingInfo.CurrentTime]. If the workflow has never had time
// skipping enabled, returns the wall clock (virtual == wall in that case).
//
// Exposed as: [go.temporal.io/sdk/timeskipping.GetWorkflowCurrentTime]
//
// NOTE: Experimental
func GetWorkflowCurrentTime(
	ctx context.Context, c Client, run WorkflowRun,
) (time.Time, error) {
	tsi, err := GetWorkflowTimeSkippingInfo(ctx, c, run)
	if err != nil {
		return time.Time{}, err
	}
	return currentTimeFrom(tsi), nil
}

// currentTimeFrom reads the virtual clock out of a [TimeSkippingInfo], falling
// back to the wall clock when the resource has never skipped any time — the
// two are the same thing in that case.
func currentTimeFrom(tsi *TimeSkippingInfo) time.Time {
	if tsi == nil || tsi.CurrentTime.IsZero() {
		return time.Now().UTC()
	}
	return tsi.CurrentTime
}

// workflowClientFrom resolves the concrete client the time skipping calls need.
func workflowClientFrom(c Client) (*WorkflowClient, error) {
	wc, ok := c.(*WorkflowClient)
	if !ok {
		return nil, fmt.Errorf(
			"time skipping needs the SDK's own client implementation, got %T", c)
	}
	return wc, nil
}

// Copy in the fields that are needed from the existing config, because
// [TimeSkippingConfig] is always overwritten on the server as a unit.
func carryOverFrom(current *TimeSkippingConfig, tsc *TimeSkippingConfig) {
	if current == nil {
		return
	}
	tsc.DisablePropagation = current.DisablePropagation
	tsc.MaxSessionSkipCount = current.MaxSessionSkipCount
}

// applyTimeSkippingConfigAttempts bounds its compare-and-swap retries.
// Each retry costs one describe and one update, and only a run that closes
// between the two causes one, so a chain would have to be turning over
// continuously to exhaust these.
const applyTimeSkippingConfigAttempts = 5

// applyTimeSkippingConfig enables time skipping on the live run of run's chain,
// optionally with a bounded fast-forward.
//
// The write uses the current runID, so that an attempt to update a run that
// has been superseded fails with NotFound, and is retried.
func applyTimeSkippingConfig(
	ctx context.Context, c Client, run WorkflowRun, firstExecutionRunID, ffID string, d *time.Duration,
	enablePropagation bool,
) error {
	workflowID := run.GetID()
	for attempt := 0; attempt < applyTimeSkippingConfigAttempts; attempt++ {
		live, err := describeLiveRun(ctx, c, workflowID)
		if err != nil {
			return err
		}
		if err := verifyLiveRun(live, workflowID, firstExecutionRunID); err != nil {
			return err
		}
		// The chain is the right one but has finished, so there is nothing left
		// to skip. Checked before writing, because otherwise the write would be
		// rejected for a closed run and read as the run having moved.
		if live.status != enumspb.WORKFLOW_EXECUTION_STATUS_RUNNING {
			return fmt.Errorf(
				"workflow %q has already finished (run %q is %v), so there is nothing left to "+
					"fast-forward",
				workflowID, live.runID, live.status)
		}

		tsc := TimeSkippingConfig{Enabled: true}
		if live.info != nil {
			carryOverFrom(live.info.EffectiveConfig, &tsc)
		}
		if d != nil {
			tsc.FastForwardConfig = &FastForwardConfig{
				ID:                           ffID,
				Duration:                     *d,
				EnableFastForwardPropagation: enablePropagation,
			}
		}

		err = updateTimeSkippingConfig(ctx, c, workflowID, live.runID, tsc)
		if err == nil {
			return nil
		}
		var notFound *serviceerror.NotFound
		if !errors.As(err, &notFound) {
			return err
		}
		// The run closed between the describe and the update. Either the chain
		// moved on (continue-as-new, cron, retry) and the next attempt writes
		// to its successor, or the chain has ended and we error.
	}
	return fmt.Errorf(
		"gave up enabling time skipping on workflow %q after %d attempts: each run closed between "+
			"being read and being configured, which means the chain is continuing-as-new faster "+
			"than it can be configured",
		workflowID, applyTimeSkippingConfigAttempts)
}

const executionEndedReason = "the execution ended before the fast-forward completed"

func (wc *WorkflowClient) pollWorkflowTimeSkipping(
	ctx context.Context, workflowID, fastForwardID string,
) (FastForwardPollResult, error) {
	if err := wc.ensureInitialized(ctx); err != nil {
		return FastForwardPollResult{}, err
	}
	if workflowID == "" {
		return FastForwardPollResult{}, errors.New("missing workflow id argument")
	}
	if fastForwardID == "" {
		return FastForwardPollResult{}, errors.New("missing fast forward id argument")
	}

	req := &workflowservice.PollWorkflowExecutionTimeSkippingRequest{
		Namespace: wc.namespace,
		WorkflowExecution: &commonpb.WorkflowExecution{
			WorkflowId: workflowID,
		},
		FastForwardId: fastForwardID,
	}
	for {
		grpcCtx, cancel := newGRPCContext(ctx, wc.rpcTimeout,
			grpcLongPoll(true), grpcTimeout(pollTimeSkippingTimeout), defaultGrpcRetryParameters(ctx))
		resp, err := wc.workflowService.PollWorkflowExecutionTimeSkipping(grpcCtx, req)
		lapsed := grpcCtx.Err() != nil
		cancel()

		if err != nil {
			if ctx.Err() != nil {
				return FastForwardPollResult{}, ctx.Err()
			}
			// A poll window closed rather than the call failing, so try again.
			if code := serviceerror.ToStatus(err).Code(); lapsed ||
				code == codes.DeadlineExceeded {
				continue
			}
			return FastForwardPollResult{}, err
		}

		switch resp.GetFastForwardPollingResult() {
		case enumspb.FAST_FORWARD_POLLING_RESULT_FAST_FORWARD_COMPLETED:
			return FastForwardPollResult{Completed: true}, nil
		case enumspb.FAST_FORWARD_POLLING_RESULT_FAST_FORWARD_INCOMPLETE:
			// The execution ended before the fast-forward reached its target,
			// so the time that was asked for was never skipped.
			reason := resp.GetFailedReason()
			if reason == "" {
				reason = executionEndedReason
			}
			return FastForwardPollResult{}, &FastForwardInterruptedError{
				FastForwardID: fastForwardID,
				TargetID:      workflowID,
				Reason:        reason,
			}
		case enumspb.FAST_FORWARD_POLLING_RESULT_FAST_FORWARD_FAILED:
			reason := resp.GetFailedReason()
			if reason == "" {
				reason = "the server reported the fast-forward as failed without a reason"
			}
			// The execution finished before the fast-forward reached its
			// target, so the time that was asked for was never skipped.
			if strings.Contains(reason, executionEndedReason) {
				return FastForwardPollResult{}, &FastForwardInterruptedError{
					FastForwardID: fastForwardID,
					TargetID:      workflowID,
					Reason:        reason,
				}
			}
			return FastForwardPollResult{
				FailedReason:    reason,
				FastForwardInfo: timeSkippingFastForwardInfoFromProto(resp.GetFastForwardInfo()),
			}, nil
		case enumspb.FAST_FORWARD_POLLING_RESULT_POLL_TIMEOUT:
			continue
		default:
			return FastForwardPollResult{}, fmt.Errorf(
				"PollWorkflowExecutionTimeSkipping returned unknown result %v",
				resp.GetFastForwardPollingResult())
		}
	}
}

// PollWorkflowFastForward waits for the identified fast-forward on a workflow
// execution to complete.
//
// Returns a [FastForwardPollResult] with Completed true once it reaches its
// target. A fast-forward that stops without completing — superseded, reset, or
// time skipping disabled — reports Completed false with the server's
// FailedReason, not an error. A workflow chain that ends before the target is
// reached returns a [FastForwardInterruptedError]; any other error means the
// call itself failed.
//
// The wait is a server long poll, bounded by the caller's context.
//
// Exposed as: [go.temporal.io/sdk/timeskipping.PollWorkflowFastForward]
//
// NOTE: Experimental
func PollWorkflowFastForward(
	ctx context.Context, c Client, run WorkflowRun, options PollWorkflowFastForwardOptions,
) (FastForwardPollResult, error) {
	wc, err := workflowClientFrom(c)
	if err != nil {
		return FastForwardPollResult{}, err
	}
	if run.GetID() == "" {
		return FastForwardPollResult{}, errors.New("missing workflow id argument")
	}
	if options.FastForwardID == "" {
		return FastForwardPollResult{}, errors.New("missing fast forward id argument")
	}
	// Verify that the execution chain specified by the handle matches the
	// currently running chain.
	firstExecutionRunID, err := executionChainOf(ctx, c, run)
	if err != nil {
		return FastForwardPollResult{}, err
	}
	if err := verifyChainIsRunning(ctx, c, run.GetID(), firstExecutionRunID); err != nil {
		return FastForwardPollResult{}, err
	}
	res, err := wc.pollWorkflowTimeSkipping(ctx, run.GetID(), options.FastForwardID)
	if err != nil {
		return FastForwardPollResult{}, err
	}
	if err := verifyPollOutcome(ctx, c, run.GetID(), firstExecutionRunID, res); err != nil {
		return FastForwardPollResult{}, err
	}
	return res, nil
}

// Verify that the poll result specifies an execution chain that matches
// firstExecutionRunID.
func verifyPollOutcome(
	ctx context.Context, c Client, workflowID, firstExecutionRunID string,
	res FastForwardPollResult,
) error {
	if res.Completed {
		return nil
	}
	return verifyChainIsRunning(ctx, c, workflowID, firstExecutionRunID)
}

func doBoundedFastForward(
	ctx context.Context, wc *WorkflowClient, run WorkflowRun, d time.Duration,
	enablePropagation bool,
) (bool, error) {
	firstExecutionRunID, err := executionChainOf(ctx, wc, run)
	if err != nil {
		return false, err
	}
	ffID := uuid.NewString()
	if err := applyTimeSkippingConfig(
		ctx, wc, run, firstExecutionRunID, ffID, &d, enablePropagation,
	); err != nil {
		return false, err
	}
	res, err := wc.pollWorkflowTimeSkipping(ctx, run.GetID(), ffID)
	if err != nil {
		return false, err
	}
	if err := verifyPollOutcome(ctx, wc, run.GetID(), firstExecutionRunID, res); err != nil {
		return false, err
	}
	// Use the current fast-forward ID to tell a replaced fast-forward from one
	// that time skipping being turned off cleared.
	if cur := res.FastForwardInfo; cur != nil && cur.ID != "" && cur.ID != ffID {
		return false, fmt.Errorf(
			"fast_forward %q was replaced by fast_forward %q (server: %s)",
			ffID, cur.ID, res.FailedReason)
	}
	return res.Completed, nil
}

func enableUnboundedAndWait(
	ctx context.Context, wc *WorkflowClient, run WorkflowRun,
) (bool, error) {
	firstExecutionRunID, err := executionChainOf(ctx, wc, run)
	if err != nil {
		return false, err
	}
	if err := applyTimeSkippingConfig(
		ctx, wc, run, firstExecutionRunID, "", nil, false,
	); err != nil {
		return false, err
	}
	// Watch history until the full execution chain ends.
	watchRunID := run.GetRunID()
	for {
		iter := wc.GetWorkflowHistory(ctx, run.GetID(), watchRunID, true,
			enumspb.HISTORY_EVENT_FILTER_TYPE_CLOSE_EVENT)
		var nextRunID string
		var closed bool
		for iter.HasNext() {
			event, err := iter.Next()
			if err != nil {
				return false, err
			}
			if nextRunID, closed = runClosedBy(event); closed {
				break
			}
		}
		if !closed || nextRunID == "" {
			return false, nil
		}
		watchRunID = nextRunID
	}
}

// updateTimeSkippingConfig sets the config on one specific run.
func updateTimeSkippingConfig(
	ctx context.Context, c Client, workflowID, runID string, config TimeSkippingConfig,
) error {
	_, err := c.UpdateWorkflowExecutionOptions(ctx, UpdateWorkflowExecutionOptionsRequest{
		WorkflowId: workflowID,
		RunId:      runID,
		WorkflowExecutionOptionsChanges: WorkflowExecutionOptionsChanges{
			TimeSkippingConfig: &TimeSkippingConfigChange{Value: &config},
		},
	})
	return err
}

// runClosedBy reports whether e closes a run, and if not, returns the next run ID.
func runClosedBy(e *historypb.HistoryEvent) (nextRunID string, closed bool) {
	switch e.GetEventType() {
	case enumspb.EVENT_TYPE_WORKFLOW_EXECUTION_COMPLETED:
		return e.GetWorkflowExecutionCompletedEventAttributes().GetNewExecutionRunId(), true
	case enumspb.EVENT_TYPE_WORKFLOW_EXECUTION_FAILED:
		return e.GetWorkflowExecutionFailedEventAttributes().GetNewExecutionRunId(), true
	case enumspb.EVENT_TYPE_WORKFLOW_EXECUTION_TIMED_OUT:
		return e.GetWorkflowExecutionTimedOutEventAttributes().GetNewExecutionRunId(), true
	case enumspb.EVENT_TYPE_WORKFLOW_EXECUTION_CONTINUED_AS_NEW:
		return e.GetWorkflowExecutionContinuedAsNewEventAttributes().GetNewExecutionRunId(), true
	case enumspb.EVENT_TYPE_WORKFLOW_EXECUTION_TERMINATED,
		enumspb.EVENT_TYPE_WORKFLOW_EXECUTION_CANCELED:
		return "", true
	}
	return "", false
}

type scheduleTimeSkipper interface {
	SetTimeSkippingConfig(ctx context.Context, options ScheduleSetTimeSkippingConfigOptions) error
}

// Exposed as: [go.temporal.io/sdk/timeskipping.SetScheduleTimeSkippingConfig]
//
// NOTE: Experimental
func SetScheduleTimeSkippingConfig(
	ctx context.Context, handle ScheduleHandle, options ScheduleSetTimeSkippingConfigOptions,
) error {
	ts, ok := handle.(scheduleTimeSkipper)
	if !ok {
		return fmt.Errorf(
			"time skipping needs a schedule handle with a SetTimeSkippingConfig method, got %T",
			handle)
	}
	return ts.SetTimeSkippingConfig(ctx, options)
}

// FastForwardSchedule advances a schedule's virtual clock by the given
// duration and waits for the fast-forward to finish.
//
// Duration is required, since they don't have an end like workflows do.
//
// Returns (true, nil) once the fast-forward completes, and (false, nil) if it
// stopped first — time skipping switched off, or the session's skip budget
// spent. A schedule whose EndAt falls before the fast-forward's target time
// returns a [FastForwardInterruptedError], and a fast-forward that a later one
// replaced returns an error, since it can never complete.
//
// Exposed as: [go.temporal.io/sdk/timeskipping.FastForwardSchedule]
//
// NOTE: Experimental
func FastForwardSchedule(
	ctx context.Context, handle ScheduleHandle, options ScheduleFastForwardOptions,
) (bool, error) {
	if options.Duration <= 0 {
		return false, fmt.Errorf(
			"FastForwardSchedule requires a Duration greater than zero, got %v: a "+
				"schedule has no terminal state to skip to, so the server rejects "+
				"unbounded time skipping on it", options.Duration)
	}

	ffID := uuid.NewString()
	tsc := TimeSkippingConfig{
		Enabled: true,
		FastForwardConfig: &FastForwardConfig{
			ID:                           ffID,
			Duration:                     options.Duration,
			EnableFastForwardPropagation: options.EnableFastForwardPropagation,
		},
	}
	cur, err := GetScheduleTimeSkippingInfo(ctx, handle)
	if err != nil {
		return false, err
	}
	if cur != nil {
		carryOverFrom(cur.EffectiveConfig, &tsc)
	}
	if err := SetScheduleTimeSkippingConfig(ctx, handle,
		ScheduleSetTimeSkippingConfigOptions{Config: &tsc}); err != nil {
		return false, err
	}
	res, err := PollScheduleFastForward(ctx, handle, SchedulePollFastForwardOptions{FastForwardID: ffID})
	if err != nil {
		return false, err
	}

	if cur := res.FastForwardInfo; cur != nil && cur.ID != "" && cur.ID != ffID {
		return false, fmt.Errorf(
			"fast_forward %q was replaced by fast_forward %q (schedule: %s)",
			ffID, cur.ID, res.FailedReason)
	}
	return res.Completed, nil
}

// GetScheduleTimeSkippingInfo returns the schedule's server-side
// [TimeSkippingInfo], or nil if it has never had time skipping enabled.
//
// The server always returns the most recent info, so check
// [TimeSkippingFastForwardInfo.HasCompleted] to check for completion.
//
// Exposed as: [go.temporal.io/sdk/timeskipping.GetScheduleTimeSkippingInfo]
//
// NOTE: Experimental
func GetScheduleTimeSkippingInfo(
	ctx context.Context, handle ScheduleHandle,
) (*TimeSkippingInfo, error) {
	desc, err := handle.Describe(ctx)
	if err != nil {
		return nil, err
	}
	return desc.Info.TimeSkippingInfo, nil
}

// GetScheduleCurrentTime returns the schedule's current virtual clock, read
// from [TimeSkippingInfo.CurrentTime]. If the schedule has never had time
// skipping enabled, returns the wall clock (virtual == wall in that case).
//
// Exposed as: [go.temporal.io/sdk/timeskipping.GetScheduleCurrentTime]
//
// NOTE: Experimental
func GetScheduleCurrentTime(
	ctx context.Context, handle ScheduleHandle,
) (time.Time, error) {
	tsi, err := GetScheduleTimeSkippingInfo(ctx, handle)
	if err != nil {
		return time.Time{}, err
	}
	return currentTimeFrom(tsi), nil
}

// scheduleExpiredBeforeTarget reports why a schedule stopped acting inside the
// span a fast-forward skipped, or the empty string if it did not.
func scheduleExpiredBeforeTarget(desc *ScheduleDescription, targetTime time.Time) string {
	spec := desc.Schedule.Spec
	if spec == nil || spec.EndAt.IsZero() || targetTime.IsZero() {
		return ""
	}
	if !spec.EndAt.Before(targetTime) {
		return ""
	}
	return fmt.Sprintf(
		"the schedule passed its EndAt (%v) before the fast-forward reached its "+
			"target time (%v)", spec.EndAt, targetTime)
}

// PollScheduleFastForward waits for the identified fast-forward on a schedule to
// complete, returning (true, nil) when it does.
//
// A schedule whose EndAt falls before the fast-forward's target time returns a
// [FastForwardInterruptedError].
//
// "Poll" here is client-side, unlike for workflows.
//
// The caller's context bounds the wait; there is no internal timeout.
//
// Exposed as: [go.temporal.io/sdk/timeskipping.PollScheduleFastForward]
//
// NOTE: Experimental
func PollScheduleFastForward(
	ctx context.Context, handle ScheduleHandle, options SchedulePollFastForwardOptions,
) (FastForwardPollResult, error) {
	ffID := options.FastForwardID
	if ffID == "" {
		return FastForwardPollResult{}, errors.New("missing FastForwardID argument")
	}
	ticker := time.NewTicker(scheduleFastForwardPollInterval)
	defer ticker.Stop()

	// Kept for the timeout message.
	var lastPaused bool
	var lastActions int

	for {
		desc, err := handle.Describe(ctx)
		if err != nil {
			if ctxErr := ctx.Err(); ctxErr != nil {
				return FastForwardPollResult{}, scheduleFastForwardTimeout(handle, ffID, lastPaused, lastActions, ctxErr)
			}
			return FastForwardPollResult{}, fmt.Errorf(
				"reading schedule %q while waiting for fast_forward %q: %w",
				handle.GetID(), ffID, err)
		}
		lastPaused = desc.Schedule.State != nil && desc.Schedule.State.Paused
		lastActions = desc.Info.NumActions

		// A differing id means a later fast-forward replaced ours; in this
		// case, querying this ID will never complete. No time skipping state at
		// all means the schedule has never had it enabled.
		if desc.Info.TimeSkippingInfo == nil {
			return FastForwardPollResult{
				FailedReason: "time skipping has never been enabled on this schedule",
			}, nil
		}

		// FastForwardInfo absent while time skipping is configured means the
		// patch has not been applied yet.
		ffi := desc.Info.TimeSkippingInfo.FastForwardInfo
		if ffi != nil {
			switch {
			case ffi.ID == ffID:
				if ffi.HasCompleted {
					// The clock reached the target, but the schedule may have
					// expired partway: the rest was skipped with nothing left
					// to fire into.
					if reason := scheduleExpiredBeforeTarget(desc, ffi.TargetTime); reason != "" {
						return FastForwardPollResult{}, &FastForwardInterruptedError{
							FastForwardID: ffID,
							TargetID:      handle.GetID(),
							Reason:        reason,
						}
					}
					return FastForwardPollResult{Completed: true}, nil
				}
			case ffi.ID != "":
				return FastForwardPollResult{
					FailedReason: fmt.Sprintf(
						"the schedule's current fast-forward is %q, so this one was replaced "+
							"by a later call", ffi.ID),
					FastForwardInfo: ffi,
				}, nil
			}
		}

		if tsi := desc.Info.TimeSkippingInfo; tsi != nil &&
			tsi.EffectiveConfig != nil && !tsi.EffectiveConfig.Enabled {
			return FastForwardPollResult{FailedReason: "time skipping is no longer enabled on " +
				"this schedule — it was either disabled by another caller or stopped because " +
				"MaxSessionSkipCount was reached"}, nil
		}

		select {
		case <-ctx.Done():
			return FastForwardPollResult{}, scheduleFastForwardTimeout(handle, ffID, lastPaused, lastActions, ctx.Err())
		case <-ticker.C:
		}
	}
}

// scheduleFastForwardTimeout reports a fast-forward that outlived the caller's
// context, with the last state recorded.
func scheduleFastForwardTimeout(
	handle ScheduleHandle, ffID string, paused bool, actions int, cause error,
) error {
	return fmt.Errorf(
		"gave up waiting for fast_forward %q on schedule %q (paused=%v, actions so far=%d): "+
			"%w. A schedule's clock only advances while it is idle, so check whether it is "+
			"paused, closed, migrating, backfilling, or has starts still in flight",
		ffID, handle.GetID(), paused, actions, cause)
}
