package internal

import (
	"context"
	"fmt"

	"go.temporal.io/api/workflowservice/v1"
)

// Package-level entry points for replicated header-less client operations (review-sdk R4: the Client methods with
// positional arguments are unchanged in the prototype; final API = options-struct Client methods, SDK-4).

// CancelWorkflowOptions are the arguments of CancelWorkflowWithReplication.
//
// Exposed as: [go.temporal.io/sdk/client.CancelWorkflowOptions]
type CancelWorkflowOptions struct {
	WorkflowID string
	RunID      string
	// Replication - requests synchronous replication of the cancel request.
	//
	// Optional: nil is an ordinary CancelWorkflow.
	//
	// NOTE: Experimental
	Replication *ReplicationOptions
}

// TerminateWorkflowOptions are the arguments of TerminateWorkflowWithReplication.
//
// Exposed as: [go.temporal.io/sdk/client.TerminateWorkflowOptions]
type TerminateWorkflowOptions struct {
	WorkflowID string
	RunID      string
	Reason     string
	Details    []interface{}
	// Replication - requests synchronous replication of the termination.
	//
	// Optional: nil is an ordinary TerminateWorkflow.
	//
	// NOTE: Experimental
	Replication *ReplicationOptions
}

// DescribeWorkflowOptions are the arguments of DescribeWorkflowWithReplication.
//
// Exposed as: [go.temporal.io/sdk/client.DescribeWorkflowOptions]
type DescribeWorkflowOptions struct {
	WorkflowID string
	RunID      string
	// Replication - requests a replication-consistent read.
	//
	// Optional: nil is an ordinary DescribeWorkflow.
	//
	// NOTE: Experimental
	Replication *ReplicationOptions
}

// ResetWorkflowExecutionOptions are the arguments of ResetWorkflowExecutionWithReplication.
//
// Exposed as: [go.temporal.io/sdk/client.ResetWorkflowExecutionOptions]
type ResetWorkflowExecutionOptions struct {
	// Request is the reset request. Set Request.RequestId and reuse it when retrying the SAME reset (e.g. after
	// ReplicationUnconfirmedError): the server dedupes a reset by request id. Generated if empty.
	Request *workflowservice.ResetWorkflowExecutionRequest
	// Replication - requests synchronous replication of the reset.
	//
	// Optional: nil is an ordinary ResetWorkflowExecution.
	//
	// NOTE: Experimental
	Replication *ReplicationOptions
}

// CompleteActivityOptions are the arguments of CompleteActivityWithReplication. Identify the activity either by
// TaskToken, or by Namespace + WorkflowID (+ RunID) + ActivityID.
//
// Exposed as: [go.temporal.io/sdk/client.CompleteActivityOptions]
type CompleteActivityOptions struct {
	TaskToken  []byte
	Namespace  string
	WorkflowID string
	RunID      string
	ActivityID string
	// Result of a successful activity (Err == nil).
	Result interface{}
	// Err fails the activity (a CanceledError reports cancellation), as for Client.CompleteActivity.
	Err error
	// Replication - requests synchronous replication of the activity's result.
	//
	// Optional: nil is an ordinary CompleteActivity / CompleteActivityByID.
	//
	// NOTE: Experimental
	Replication *ReplicationOptions
}

func replicatedClient(c Client, fn string, replication *ReplicationOptions) (*WorkflowClient, error) {
	wc, ok := c.(*WorkflowClient)
	if !ok && replication != nil {
		return nil, fmt.Errorf("%s: unsupported client type %T", fn, c)
	}
	if err := validateReplicationOptions(replication); err != nil {
		return nil, err
	}
	return wc, nil
}

// replicatedClientChecked is replicatedClient plus the fail-closed capability check, for helpers that call a
// public method without an interceptor input (reset, activity completion).
func replicatedClientChecked(ctx context.Context, c Client, fn string, replication *ReplicationOptions) error {
	wc, err := replicatedClient(c, fn, replication)
	if err != nil || wc == nil {
		return err
	}
	return wc.checkSyncReplicationSupported(ctx, replication)
}

// CancelWorkflowWithReplication requests cancellation of a workflow and reports the replication status of the cancel
// request. With ReplicationConfirmed the cancel request is on both clusters (it does NOT mean the workflow has
// finished canceling). Retrying after ReplicationUnconfirmedError is safe: a repeated cancel request is idempotent
// and re-runs the confirmation. Until confirmed, the workflow task that would deliver the request is held.
//
// Exposed as: [go.temporal.io/sdk/client.CancelWorkflowWithReplication]
func CancelWorkflowWithReplication(ctx context.Context, c Client, opts CancelWorkflowOptions) (ReplicationStatus, error) {
	wc, err := replicatedClient(c, "CancelWorkflowWithReplication", opts.Replication)
	if err != nil {
		return ReplicationStatusNone, err
	}
	if wc == nil {
		return ReplicationStatusNone, c.CancelWorkflow(ctx, opts.WorkflowID, opts.RunID)
	}
	if err := wc.ensureInitialized(ctx); err != nil {
		return ReplicationStatusNone, err
	}
	ctx, out := withReplicationStatusOut(contextWithNewHeader(ctx))
	err = wc.interceptor.CancelWorkflow(ctx, &ClientCancelWorkflowInput{
		WorkflowID: opts.WorkflowID, RunID: opts.RunID, Replication: copyReplicationOptions(opts.Replication),
	})
	if err != nil {
		return ReplicationStatusNone, err
	}
	return out.Status(), nil
}

// TerminateWorkflowWithReplication terminates a workflow and reports the replication status of the termination.
// With ReplicationConfirmed the termination is on both clusters: no failover can resurrect the run. Until then every
// consumer of the close (parent notification, parent close policy, visibility, callbacks, result waiters) is held.
// Retrying after ReplicationUnconfirmedError is safe: terminating a run that is already terminated succeeds (and
// re-runs the confirmation); a run that closed some other way returns today's error. An unconfirmed termination is
// either confirmed later, discarded by a forced failover, or applied later when the old active's branch is
// reapplied: retry until it is confirmed.
//
// Exposed as: [go.temporal.io/sdk/client.TerminateWorkflowWithReplication]
func TerminateWorkflowWithReplication(ctx context.Context, c Client, opts TerminateWorkflowOptions) (ReplicationStatus, error) {
	wc, err := replicatedClient(c, "TerminateWorkflowWithReplication", opts.Replication)
	if err != nil {
		return ReplicationStatusNone, err
	}
	if wc == nil {
		return ReplicationStatusNone, c.TerminateWorkflow(ctx, opts.WorkflowID, opts.RunID, opts.Reason, opts.Details...)
	}
	if err := wc.ensureInitialized(ctx); err != nil {
		return ReplicationStatusNone, err
	}
	ctx, out := withReplicationStatusOut(contextWithNewHeader(ctx))
	err = wc.interceptor.TerminateWorkflow(ctx, &ClientTerminateWorkflowInput{
		WorkflowID: opts.WorkflowID, RunID: opts.RunID, Reason: opts.Reason, Details: opts.Details,
		Replication: copyReplicationOptions(opts.Replication),
	})
	if err != nil {
		return ReplicationStatusNone, err
	}
	return out.Status(), nil
}

// DescribeWorkflowWithReplication describes a workflow with a replication-consistent read: with
// ReplicationConfirmed, everything the description reflects is on both clusters, so no forced failover can roll it
// back. ReplicationUnconfirmedError: the description could include state that is not yet on the passive (retry).
//
// Exposed as: [go.temporal.io/sdk/client.DescribeWorkflowWithReplication]
func DescribeWorkflowWithReplication(ctx context.Context, c Client, opts DescribeWorkflowOptions) (*WorkflowExecutionDescription, ReplicationStatus, error) {
	wc, err := replicatedClient(c, "DescribeWorkflowWithReplication", opts.Replication)
	if err != nil {
		return nil, ReplicationStatusNone, err
	}
	if wc == nil {
		d, err := c.DescribeWorkflow(ctx, opts.WorkflowID, opts.RunID)
		return d, ReplicationStatusNone, err
	}
	if err := wc.ensureInitialized(ctx); err != nil {
		return nil, ReplicationStatusNone, err
	}
	ctx, out := withReplicationStatusOut(contextWithNewHeader(ctx))
	resp, err := wc.interceptor.DescribeWorkflow(ctx, &ClientDescribeWorkflowInput{
		WorkflowID: opts.WorkflowID, RunID: opts.RunID, Replication: copyReplicationOptions(opts.Replication),
	})
	if err != nil {
		return nil, ReplicationStatusNone, err
	}
	return resp.Response, out.Status(), nil
}

// ResetWorkflowExecutionWithReplication resets a workflow and reports the replication status of the reset. With
// ReplicationConfirmed the reset run is the current run on both clusters; until then its first workflow task is
// held. Retry with the same Request.RequestId after ReplicationUnconfirmedError (the server dedupes it to the same
// reset run).
//
// Exposed as: [go.temporal.io/sdk/client.ResetWorkflowExecutionWithReplication]
func ResetWorkflowExecutionWithReplication(ctx context.Context, c Client, opts ResetWorkflowExecutionOptions) (*workflowservice.ResetWorkflowExecutionResponse, ReplicationStatus, error) {
	if err := replicatedClientChecked(ctx, c, "ResetWorkflowExecutionWithReplication", opts.Replication); err != nil {
		return nil, ReplicationStatusNone, err
	}
	ctx, out := withReplicationStatusOut(ctx)
	resp, err := c.ResetWorkflowExecution(withReplicatedRPC(ctx, opts.Replication), opts.Request)
	if err != nil {
		return nil, ReplicationStatusNone, err
	}
	return resp, out.Status(), nil
}

// UpdateWorkflowExecutionOptionsWithReplication is Client.UpdateWorkflowExecutionOptions that also reports the
// replication status of request.Replication.
//
// Exposed as: [go.temporal.io/sdk/client.UpdateWorkflowExecutionOptionsWithReplication]
func UpdateWorkflowExecutionOptionsWithReplication(ctx context.Context, c Client, request UpdateWorkflowExecutionOptionsRequest) (WorkflowExecutionOptions, ReplicationStatus, error) {
	if _, err := replicatedClient(c, "UpdateWorkflowExecutionOptionsWithReplication", request.Replication); err != nil {
		return WorkflowExecutionOptions{}, ReplicationStatusNone, err
	}
	ctx, out := withReplicationStatusOut(ctx)
	opts, err := c.UpdateWorkflowExecutionOptions(ctx, request)
	if err != nil {
		return WorkflowExecutionOptions{}, ReplicationStatusNone, err
	}
	return opts, out.Status(), nil
}

// CompleteActivityWithReplication completes an activity by task token or by ID (as Client.CompleteActivity /
// CompleteActivityByID) and reports the replication status of the result. With ReplicationConfirmed the result is
// on both clusters; until then the workflow task that reacts to it is held. ReplicationUnconfirmedError: the result
// is either confirmed later or discarded by a forced failover, in which case the activity is retried as after a
// worker crash (at-least-once); do not complete it again with a different result.
//
// Exposed as: [go.temporal.io/sdk/client.CompleteActivityWithReplication]
func CompleteActivityWithReplication(ctx context.Context, c Client, opts CompleteActivityOptions) (ReplicationStatus, error) {
	if err := replicatedClientChecked(ctx, c, "CompleteActivityWithReplication", opts.Replication); err != nil {
		return ReplicationStatusNone, err
	}
	ctx, out := withReplicationStatusOut(ctx)
	ctx = withReplicatedRPC(ctx, opts.Replication)
	var err error
	if opts.TaskToken != nil {
		err = c.CompleteActivity(ctx, opts.TaskToken, opts.Result, opts.Err)
	} else {
		err = c.CompleteActivityByID(ctx, opts.Namespace, opts.WorkflowID, opts.RunID, opts.ActivityID, opts.Result, opts.Err)
	}
	if err != nil {
		return ReplicationStatusNone, err
	}
	return out.Status(), nil
}
