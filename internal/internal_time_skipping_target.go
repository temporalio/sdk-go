package internal

// Picking which execution a time skipping call acts on.
//
// # What identifies an execution
//
// A workflow ID does not. It is chosen by the caller and becomes free again
// once the execution using it ends, so the same ID can name a series of
// unrelated workflows over time.
//
// A run ID does not either, on its own: continue-as-new, cron and retry each
// close the current run and open a successor, so the run a caller named may be
// one link in a chain that has since moved on.
//
// What does identify an execution is the chain's first-execution run ID. Every
// run in a chain carries it, continue-as-new preserves it, and a new workflow
// reusing the ID gets a different one. That is the value these helpers resolve
// and compare, and a run ID matters here only as a key for looking it up.
//
// # A handle has to name a run
//
// Time skipping needs to know which execution a call is about, and the handle
// is the only thing that can say. One from ExecuteWorkflow carries its chain
// outright. One from GetWorkflow with a run ID names a run whose chain can be
// read back. One built from a workflow ID alone names nothing yet: it resolves
// a run the first time anything asks for one and keeps that answer, so the
// first time skipping call pins it and every later call is confined to what it
// pinned.
//
// That first resolve is the one step nothing can verify. The question it
// answers — which of the executions that have used this workflow ID did you
// mean? — cannot be put to the server, because the ID is all there is to go
// on. So it is answered by taking whichever execution holds the ID at that
// moment, and whether that is the right one depends on when the moment is.
// FixWorkflowRun exists so the caller can choose it, rather than leave it to
// whenever the first time skipping call happens.
//
// If the resolve yields nothing — the handle was built on a context that has
// since expired, or on an ID with no execution — the handle keeps that empty
// answer for good, and is refused with an error saying how to build a usable
// one.
//
// # The two describes
//
// Verifying a call involves two lookups against different runs, which is easy
// to conflate:
//
//   - executionChainOf describes the run the caller's handle names, to learn
//     which chain the caller meant. That run may be long closed; a run records
//     its own chain permanently, so this works anyway.
//   - describeLiveRun describes the workflow ID with an empty run ID, to learn
//     which chain currently holds that ID, and the live run's state.
//
// If those two chains differ, the ID was reused and the call is refused.

import (
	"context"
	"fmt"

	enumspb "go.temporal.io/api/enums/v1"
)

// liveRun is a time-skipping snapshot of the current run of a workflow.
type liveRun struct {
	// runID is the run that was current when the snapshot was taken.
	runID string
	// firstExecutionRunID names the execution chain runID belongs to.
	firstExecutionRunID string
	// info is the run's time skipping state, nil if it has never had any.
	info *TimeSkippingInfo
	// status is the run's execution status. Anything but running means the
	// chain has ended, since a run that continued-as-new is not the latest.
	status enumspb.WorkflowExecutionStatus
}

// describeLiveRun snapshots the currently running run of a workflow ID.
//
// The empty run ID is deliberate: the run that matters is whichever is live
// now, not the one the handle was built from.
func describeLiveRun(ctx context.Context, c Client, workflowID string) (liveRun, error) {
	desc, err := c.DescribeWorkflow(ctx, workflowID, "")
	if err != nil {
		return liveRun{}, err
	}
	execInfo := desc.RawResponse.GetWorkflowExecutionInfo()
	return liveRun{
		runID:               execInfo.GetExecution().GetRunId(),
		firstExecutionRunID: execInfo.GetFirstRunId(),
		info: timeSkippingInfoFromProto(
			desc.RawResponse.GetWorkflowExtendedInfo().GetTimeSkippingInfo()),
		status: execInfo.GetStatus(),
	}, nil
}

// executionChainOf resolves the first-execution run ID of the chain the handle
// refers to, using ctx for any lookup it has to make. A handle that names no
// run is refused; see the file comment.
func executionChainOf(ctx context.Context, c Client, run WorkflowRun) (string, error) {
	workflowID := run.GetID()
	if firstExecutionRunID := run.GetFirstExecutionRunID(); firstExecutionRunID != "" {
		return firstExecutionRunID, nil
	}
	// GetRunID is the handle's own record of which run it names, and reading it
	// here is what pins the handle: one built without a run ID resolves one on
	// first use and keeps it, so every later call targets that same run. Empty
	// means it had nothing to resolve, or resolved nothing, and never will.
	runID := run.GetRunID()
	if runID == "" {
		return "", fmt.Errorf(
			"this handle for workflow %q names no run and could not resolve one, so a time "+
				"skipping call cannot tell which execution it means; build the handle with "+
				"GetWorkflow(ctx, workflowID, runID), or pass it through "+
				"timeskipping.FixWorkflowRun and use what that returns",
			workflowID)
	}
	desc, err := c.DescribeWorkflow(ctx, workflowID, runID)
	if err != nil {
		return "", fmt.Errorf(
			"cannot tell which execution chain workflow %q run %q belongs to: %w",
			workflowID, runID, err)
	}
	firstExecutionRunID := desc.RawResponse.GetWorkflowExecutionInfo().GetFirstRunId()
	if firstExecutionRunID == "" {
		return "", fmt.Errorf(
			"server reported no first-execution run ID for workflow %q run %q, so a time "+
				"skipping call cannot be confined to the execution this handle refers to",
			workflowID, runID)
	}
	return firstExecutionRunID, nil
}

// verifyLiveRun refuses a live run that belongs to a different chain than the
// caller's handle, so a reused workflow ID cannot be mistaken for the original.
func verifyLiveRun(live liveRun, workflowID, firstExecutionRunID string) error {
	if live.firstExecutionRunID == "" {
		return fmt.Errorf(
			"server reported no first-execution run ID for the current run of workflow %q, so "+
				"the call cannot be confined to the execution this handle refers to", workflowID)
	}
	if live.firstExecutionRunID != firstExecutionRunID {
		return fmt.Errorf(
			"workflow %q is no longer running the execution this handle refers to: the handle's "+
				"chain starts at run %q, but the workflow ID now holds a chain starting at run %q",
			workflowID, firstExecutionRunID, live.firstExecutionRunID)
	}
	return nil
}

// targetLiveRun resolves the handle's chain, snapshots the run currently
// holding its workflow ID, and refuses the two if they disagree.
//
// Callers that work in a loop resolve the chain once with executionChainOf and
// then call describeLiveRun and verifyLiveRun per attempt, so the chain lookup
// is not repeated.
func targetLiveRun(ctx context.Context, c Client, run WorkflowRun) (liveRun, error) {
	firstExecutionRunID, err := executionChainOf(ctx, c, run)
	if err != nil {
		return liveRun{}, err
	}
	live, err := describeLiveRun(ctx, c, run.GetID())
	if err != nil {
		return liveRun{}, err
	}
	if err := verifyLiveRun(live, run.GetID(), firstExecutionRunID); err != nil {
		return liveRun{}, err
	}
	return live, nil
}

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
// Exposed as: [go.temporal.io/sdk/timeskipping.FixWorkflowRun]
//
// NOTE: Experimental
func FixWorkflowRun(ctx context.Context, c Client, run WorkflowRun) (WorkflowRun, error) {
	workflowID := run.GetID()
	if workflowID == "" {
		return nil, fmt.Errorf("missing workflow id argument")
	}
	if run.GetFirstExecutionRunID() != "" || run.GetRunID() != "" {
		return run, nil
	}
	live, err := describeLiveRun(ctx, c, workflowID)
	if err != nil {
		return nil, fmt.Errorf("cannot resolve a run for workflow %q: %w", workflowID, err)
	}
	if live.runID == "" {
		return nil, fmt.Errorf("server reported no run for workflow %q", workflowID)
	}
	return c.GetWorkflow(ctx, workflowID, live.runID), nil
}

// verifyChainStillHolds re-checks that the workflow ID is still held by the
// chain the caller's handle named.
func verifyChainStillHolds(
	ctx context.Context, c Client, workflowID, firstExecutionRunID string,
) error {
	live, err := describeLiveRun(ctx, c, workflowID)
	if err != nil {
		return err
	}
	return verifyLiveRun(live, workflowID, firstExecutionRunID)
}
