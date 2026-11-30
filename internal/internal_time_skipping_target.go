package internal

// A fast-forward configuration is attached to a chain of runs, not a workflow
// ID. Since workflows can reuse workflow IDs, an ID alone is not enough to
// specify the chain.
//
// A (workflowID, firstExecutionRunID) specifies a chain of runs, and so does a
// (workflowID, runID), since firstExecutionRunID can be obtained from runID.
//
// All time-skipping functions require a workflow handle that fixes a chain. A
// handle obtained from [Client.ExecuteWorkflow] already does this.
//
// A handle obtained with just a workflowID, such as through
// [Client.GetWorkflow] with an empty runID, lazily fetches and memoizes a runID, and this fetch can fail (such
// as through a stale context). If the caller attempts to use a handle that has
// no runID, time-skipping functions will return an error.
//
// A caller can obtain a handle that fixes the chain via [FixWorkflowRun].
//
// Verifying a call involves two lookups against different runs:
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
	// firstExecutionRunID specifies the execution chain runID belongs to.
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
	// GetRunID() either returns the existing runID if it already has it, or
	// fetches one and memoizes it if it doesn't.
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

// verifyLiveRun ensures that liveRun specifies the same chain as the caller's
// handle (passed as (workflowID, firstExecutionRunID)).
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
// using its workflow ID, and errors the two if they disagree.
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

// FixWorkflowRun returns the handle unchanged if it specifies a chain of runs.
// If not, it returns a new handle that specifies the current run.
//
// Call this right after creating or obtaining a handle, if you have any reason to
// suspect the handle does not specify the chain accurately.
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
