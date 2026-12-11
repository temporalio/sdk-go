package internal

import (
	"fmt"
	"time"
)

type (
	// TimeSkippingConfig is the time skipping (v2) configuration for an execution or a
	// schedule. It mirrors temporal.api.common.v1.TimeSkippingConfig.
	//
	// Time skipping is a testing facility and is not intended for production workloads.
	//
	// Exposed as: [go.temporal.io/sdk/client.TimeSkippingConfig]
	//
	// NOTE: Experimental
	TimeSkippingConfig struct {
		// Enabled controls whether time skipping is on.
		Enabled bool

		// FastForwardConfig is the one-shot fast-forward, if any. Nil means no bounded
		// fast-forward.
		FastForwardConfig *FastForwardConfig

		// DisablePropagation stops the enabled flag from propagating to executions started
		// by this one — a child workflow, or a workflow started by a schedule. It also
		// stops EnableFastForwardPropagation, which has no effect once propagation is
		// off. Virtual start time still propagates.
		DisablePropagation bool

		// MaxSessionSkipCount caps the number of skips within one time skipping session,
		// which runs from one configuration update to the next. Reaching it disables time
		// skipping. Zero means use the server default.
		MaxSessionSkipCount int32
	}

	// FastForwardInterruptedError reports a workflow that ended before the
	// fast-forward reached its target time, or a schedule whose EndAt fell
	// before that target time, so part of the skipped span had no schedule
	// left to act.
	//
	// Exposed as: [go.temporal.io/sdk/timeskipping.FastForwardInterruptedError]
	//
	// NOTE: Experimental
	FastForwardInterruptedError struct {
		// FastForwardID is the fast-forward that was interrupted.
		FastForwardID string

		// TargetID is the workflow ID or schedule ID it was running against.
		TargetID string

		// Reason says what ended first, in caller terms.
		Reason string
	}

	// FastForwardConfig is a one-shot fast-forward inside a [TimeSkippingConfig]. ID
	// and Duration are required.
	//
	// Exposed as: [go.temporal.io/sdk/client.FastForwardConfig]
	//
	// NOTE: Experimental
	FastForwardConfig struct {
		// ID identifies this fast-forward when waiting for it to complete.
		ID string

		// Duration advances virtual time by this amount. Reaching the resulting target
		// time completes the fast-forward and disables time skipping.
		Duration time.Duration

		// EnableFastForwardPropagation applies this fast-forward's target time to
		// executions started by this one — a parent's child workflows, or a
		// schedule's actions. DisablePropagation overrides it: with propagation
		// off, the target reaches nothing.
		EnableFastForwardPropagation bool
	}

	// TimeSkippingInfo is the server's view of time skipping on an execution or a
	// schedule.
	//
	// Exposed as: [go.temporal.io/sdk/client.TimeSkippingInfo]
	//
	// NOTE: Experimental
	TimeSkippingInfo struct {
		// CurrentTime is the current virtual time. An execution that has not skipped
		// any time yet reports wall-clock time here.
		CurrentTime time.Time

		// EffectiveConfig is the configuration actually in force, which can differ from
		// the one last set: defaulted fields are filled in, and Enabled goes false once
		// skipping stops.
		EffectiveConfig *TimeSkippingConfig

		// FastForwardInfo is the current fast-forward, if any. The server leaves it in
		// place after completion, so check HasCompleted rather than treating a non-nil
		// value as one still in flight.
		FastForwardInfo *TimeSkippingFastForwardInfo

		// CurrentSessionSkipCount is the number of skips accumulated in the current
		// session, bounded by MaxSessionSkipCount. It resets whenever that cap changes.
		CurrentSessionSkipCount int32
	}

	// TimeSkippingFastForwardInfo is the server's view of one fast-forward.
	//
	// Exposed as: [go.temporal.io/sdk/client.TimeSkippingFastForwardInfo]
	//
	// NOTE: Experimental
	TimeSkippingFastForwardInfo struct {
		// ID is the fast-forward's client-supplied identifier.
		ID string

		// Duration is the client-supplied amount of virtual time to advance by.
		Duration time.Duration

		// TargetTime is the virtual time at which the fast-forward completes.
		TargetTime time.Time

		// HasCompleted reports whether TargetTime has been reached.
		HasCompleted bool
	}

	// FastForwardWorkflowOptions configures a single fast-forward on a workflow.
	//
	// Exposed as: [go.temporal.io/sdk/timeskipping.FastForwardWorkflowOptions]
	//
	// NOTE: Experimental
	FastForwardWorkflowOptions struct {
		// Duration to advance virtual time by. Must not be negative; the server
		// requires a positive fast-forward duration.
		//
		// Zero is a client-side convention for unbounded: no fast-forward is sent
		// at all, time skipping is simply enabled and the call waits for the
		// execution to end.
		Duration time.Duration

		// EnableFastForwardPropagation applies the fast-forward's target time to
		// this workflow's children too. Needs a non-zero Duration, and has no
		// effect if the workflow's config sets DisablePropagation.
		EnableFastForwardPropagation bool
	}

	// ScheduleFastForwardOptions configures a single fast-forward on a schedule.
	//
	// Exposed as: [go.temporal.io/sdk/timeskipping.ScheduleFastForwardOptions]
	//
	// NOTE: Experimental
	ScheduleFastForwardOptions struct {
		// Duration to advance the schedule's virtual clock by. Must be positive.
		//
		// Zero is not "unbounded" here as it is for a workflow: a schedule has no
		// terminal state to skip to, and the server requires a fast-forward
		// whenever time skipping is enabled on a schedule.
		Duration time.Duration

		// EnableFastForwardPropagation applies the fast-forward's target time to the
		// workflows this schedule starts. It has no effect if the schedule's config
		// sets DisablePropagation.
		EnableFastForwardPropagation bool
	}

	// FastForwardPollResult is the outcome of waiting for a fast-forward.
	//
	// A fast-forward that stops without completing is reported here rather than as
	// an error: it is an outcome of the wait, not a failure of the call.
	//
	// Exposed as: [go.temporal.io/sdk/timeskipping.FastForwardPollResult]
	//
	// NOTE: Experimental
	FastForwardPollResult struct {
		// Completed is true when the fast-forward reached its target time.
		Completed bool

		// FailedReason says why the fast-forward stopped without completing, and is
		// empty when Completed is true. For a workflow it is the server's own
		// failed_reason; for a schedule, which has no polling RPC, it is derived
		// from the schedule's reported state.
		FailedReason string

		// FastForwardInfo is the fast-forward the resource is on now, which is not
		// necessarily the one that was waited for. It is nil when there is none,
		// which is how a cleared fast-forward is told apart from a replaced one:
		// the server gives the same FailedReason for both.
		FastForwardInfo *TimeSkippingFastForwardInfo
	}

	// PollWorkflowFastForwardOptions identifies the workflow fast-forward to
	// wait for.
	//
	// Exposed as: [go.temporal.io/sdk/timeskipping.PollWorkflowFastForwardOptions]
	//
	// NOTE: Experimental
	PollWorkflowFastForwardOptions struct {
		// FastForwardID of the fast-forward to wait for, as set in
		// [FastForwardConfig.ID]. Required.
		FastForwardID string
	}

	// SchedulePollFastForwardOptions identifies the schedule fast-forward to wait
	// for.
	//
	// Exposed as: [go.temporal.io/sdk/timeskipping.SchedulePollFastForwardOptions]
	//
	// NOTE: Experimental
	SchedulePollFastForwardOptions struct {
		// FastForwardID of the fast-forward to wait for, as set in
		// [FastForwardConfig.ID]. Required.
		FastForwardID string
	}

	// ScheduleSetTimeSkippingConfigOptions configures
	// [go.temporal.io/sdk/timeskipping.SetScheduleTimeSkippingConfig].
	//
	// Exposed as: [go.temporal.io/sdk/timeskipping.ScheduleSetTimeSkippingConfigOptions]
	//
	// NOTE: Experimental
	ScheduleSetTimeSkippingConfigOptions struct {
		// Config to apply. A nil Config clears the Schedule's time skipping configuration.
		Config *TimeSkippingConfig
	}
)

// Error implements the error interface.
func (e *FastForwardInterruptedError) Error() string {
	return fmt.Sprintf("fast-forward %q on %q was interrupted: %s",
		e.FastForwardID, e.TargetID, e.Reason)
}
