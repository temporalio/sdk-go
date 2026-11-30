// Package timeskipping drives Temporal's per-workflow and per-schedule time
// skipping (v2) against a real server.
//
// Time skipping lets a test advance an execution's virtual clock instead of
// waiting out its timers, so an hour-long sleep or a week of scheduled runs
// completes in moments. It is a testing facility and is not intended for
// production workloads.
//
// Time skipping is switched on per execution, by passing a
// [go.temporal.io/sdk/client.TimeSkippingConfig] when the workflow is started
// or the schedule created. A workflow's configuration propagates to the
// children and scheduled workflows it starts, unless DisablePropagation is set.
//
// The server must have time skipping enabled; [StartDevServer] starts a dev
// server with the dynamic config it needs.
//
// All time-skipping functions require a workflow handle that fixes a chain. A
// handle obtained from ExecuteWorkflow already does this.
//
// A handle obtained with just a workflowID, such as through GetWorkflow(ctx,
// id, ""), lazily fetches and memoizes a runID, and this fetch can fail (such
// as through a stale context). If the caller attempts to use a handle that has
// no runID, time-skipping functions will return an error.
//
// A caller can obtain a handle that fixes the chain via [FixWorkflowRun].
package timeskipping

import (
	"context"
	"time"

	"go.temporal.io/sdk/client"
	"go.temporal.io/sdk/internal"
)

type (
	// FastForwardWorkflowOptions configures a single fast-forward on a workflow.
	//
	// NOTE: Experimental
	FastForwardWorkflowOptions = internal.FastForwardWorkflowOptions

	// ScheduleFastForwardOptions configures a single fast-forward on a schedule.
	//
	// NOTE: Experimental
	ScheduleFastForwardOptions = internal.ScheduleFastForwardOptions

	// PollWorkflowFastForwardOptions identifies the workflow fast-forward to wait
	// for.
	//
	// NOTE: Experimental
	PollWorkflowFastForwardOptions = internal.PollWorkflowFastForwardOptions

	// SchedulePollFastForwardOptions identifies the schedule fast-forward to wait
	// for.
	//
	// NOTE: Experimental
	SchedulePollFastForwardOptions = internal.SchedulePollFastForwardOptions

	// ScheduleSetTimeSkippingConfigOptions configures
	// [SetScheduleTimeSkippingConfig].
	//
	// NOTE: Experimental
	ScheduleSetTimeSkippingConfigOptions = internal.ScheduleSetTimeSkippingConfigOptions

	// FastForwardPollResult is the outcome of waiting for a fast-forward. A
	// fast-forward that stops without completing is reported in FailedReason
	// rather than as an error; errors mean the call itself failed.
	//
	// NOTE: Experimental
	FastForwardPollResult = internal.FastForwardPollResult
)

// FixWorkflowRun returns a handle pinned to a run, for use in place of one
// built from a workflow ID alone.
//
// A handle that already names a run, or that carries its execution chain, is
// returned unchanged, so this is free to call on any handle.
//
// Otherwise it pins the handle to whichever execution holds the workflow ID
// now. A handle built from an ID alone would do that by itself on its first
// use; what this changes is when, and on whose context. Call it right after
// building the handle, while the execution you mean is the one running, and
// every later call is confined to that execution. Call it after an unrelated
// workflow has taken the ID over and it pins that one instead, silently and
// for good — picking the moment is the caller's job, because the workflow ID
// alone does not say which execution was meant and the server cannot be asked.
//
// NOTE: Experimental
func FixWorkflowRun(
	ctx context.Context, c client.Client, run client.WorkflowRun,
) (client.WorkflowRun, error) {
	return internal.FixWorkflowRun(ctx, c, run)
}

// FastForwardWorkflow advances a running workflow's virtual clock and waits
// for the result.
//
// With a Duration the fast-forward is bounded: it completes once virtual time
// reaches the target, and time skipping switches itself off there. Returns true
// on completion, and false if the workflow ends or the fast-forward is cleared
// first. A fast-forward that a later one replaced returns an error, since it
// can never complete. Without a Duration it is unbounded: skipping stays on and
// the call waits for the workflow to end, always returning false.
//
// If time skipping is not already enabled on the workflow, this enables it,
// preserving any DisablePropagation and MaxSessionSkipCount already set.
//
// NOTE: Experimental
func FastForwardWorkflow(
	ctx context.Context, c client.Client, run client.WorkflowRun,
	options FastForwardWorkflowOptions,
) (bool, error) {
	return internal.FastForwardWorkflow(ctx, c, run, options)
}

// FastForwardSchedule advances a schedule's virtual clock by the given duration
// and waits for the fast-forward to finish.
//
// Duration is required: a schedule has no terminal state to skip to, so the
// server rejects unbounded time skipping on one.
//
// Returns true on completion, and false if the fast-forward stopped first —
// time skipping switched off, or the session's skip budget spent. A
// fast-forward that a later one replaced returns an error, since it can never
// complete.
//
// NOTE: Experimental
func FastForwardSchedule(
	ctx context.Context, handle client.ScheduleHandle, options ScheduleFastForwardOptions,
) (bool, error) {
	return internal.FastForwardSchedule(ctx, handle, options)
}

// SetScheduleTimeSkippingConfig applies a time skipping configuration to a
// schedule. A nil Config clears it.
//
// [FastForwardSchedule] sets its own configuration, so this is for the cases it
// does not cover, such as turning skipping off again.
//
// NOTE: Experimental
func SetScheduleTimeSkippingConfig(
	ctx context.Context, handle client.ScheduleHandle,
	options ScheduleSetTimeSkippingConfigOptions,
) error {
	return internal.SetScheduleTimeSkippingConfig(ctx, handle, options)
}

// PollWorkflowFastForward waits for the identified fast-forward on a workflow
// execution to complete. Use it when the fast-forward was issued elsewhere;
// [FastForwardWorkflow] already waits for its own.
//
// The wait is a server long poll, reissued until the caller's context ends, so
// the context is what bounds it.
//
// NOTE: Experimental
func PollWorkflowFastForward(
	ctx context.Context, c client.Client, run client.WorkflowRun,
	options PollWorkflowFastForwardOptions,
) (FastForwardPollResult, error) {
	return internal.PollWorkflowFastForward(ctx, c, run, options)
}

// PollScheduleFastForward waits for the identified fast-forward on a schedule
// to complete. Use it when the fast-forward was issued elsewhere;
// [FastForwardSchedule] already waits for its own.
//
// Schedules have no polling RPC, so this re-reads the schedule until the
// fast-forward resolves; the caller's context bounds the wait.
//
// NOTE: Experimental
func PollScheduleFastForward(
	ctx context.Context, handle client.ScheduleHandle, options SchedulePollFastForwardOptions,
) (FastForwardPollResult, error) {
	return internal.PollScheduleFastForward(ctx, handle, options)
}

// GetWorkflowTimeSkippingInfo returns the server's view of time skipping on a
// workflow, or nil if the workflow has never had it enabled.
//
// NOTE: Experimental
func GetWorkflowTimeSkippingInfo(
	ctx context.Context, c client.Client, run client.WorkflowRun,
) (*client.TimeSkippingInfo, error) {
	return internal.GetWorkflowTimeSkippingInfo(ctx, c, run)
}

// GetScheduleTimeSkippingInfo returns the server's view of time skipping on a
// schedule, or nil if the schedule has never had it enabled.
//
// The server leaves the last fast-forward's info in place after it finishes, so
// check HasCompleted rather than reading a non-nil FastForwardInfo as one still
// in flight.
//
// NOTE: Experimental
func GetScheduleTimeSkippingInfo(
	ctx context.Context, handle client.ScheduleHandle,
) (*client.TimeSkippingInfo, error) {
	return internal.GetScheduleTimeSkippingInfo(ctx, handle)
}

// GetWorkflowCurrentTime returns a workflow's current virtual clock. A workflow
// that has not skipped any time yet reports wall-clock time.
//
// NOTE: Experimental
func GetWorkflowCurrentTime(
	ctx context.Context, c client.Client, run client.WorkflowRun,
) (time.Time, error) {
	return internal.GetWorkflowCurrentTime(ctx, c, run)
}

// GetScheduleCurrentTime returns a schedule's current virtual clock. A schedule
// that has not skipped any time yet reports wall-clock time.
//
// NOTE: Experimental
func GetScheduleCurrentTime(
	ctx context.Context, handle client.ScheduleHandle,
) (time.Time, error) {
	return internal.GetScheduleCurrentTime(ctx, handle)
}
