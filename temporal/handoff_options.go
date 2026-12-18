package temporal

import "go.temporal.io/sdk/internal"

// HandoffOptions configures the worker-submission and external-completion phases
// of an activity. Individual zero timeouts are disabled. At least one activity
// StartToClose or ScheduleToClose timeout, or both phase timeouts, must be positive.
//
// The server clamps handoff timeouts to the activity's StartToCloseTimeout and
// ScheduleToCloseTimeout.
//
// External submissions must be idempotent: a retry does not stop external work.
// Upgrade every worker on the task queue before enabling handoff options.
//
// NOTE: Experimental
type HandoffOptions = internal.HandoffOptions
