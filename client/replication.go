package client

import (
	"context"

	"go.temporal.io/api/workflowservice/v1"

	"go.temporal.io/sdk/internal"
)

// Synchronous ("sync + hold") cross-cluster replication. See StartWorkflowOptions.Replication and
// SYNC_REPLICATION.md.
//
// NOTE: Experimental.

type (
	// ReplicationOptions requests synchronous replication of a write to the namespace's passive cluster.
	ReplicationOptions = internal.ReplicationOptions

	// ReplicationOnUnavailable selects fail vs. fall back to async when the passive cannot confirm.
	ReplicationOnUnavailable = internal.ReplicationOnUnavailable

	// ReplicationStatus reports how a replicated start was acknowledged.
	ReplicationStatus = internal.ReplicationStatus

	// ReplicationStatusProvider is implemented by runs returned from ExecuteWorkflow / SignalWithStartWorkflow.
	ReplicationStatusProvider = internal.ReplicationStatusProvider
)

const (
	// ReplicationFail fails the call rather than silently degrading to asynchronous replication.
	ReplicationFail = internal.ReplicationFail
	// ReplicationAsync falls back to asynchronous replication (reported as ReplicationAsyncFallback).
	ReplicationAsync = internal.ReplicationAsync

	// ReplicationStatusNone - no status reported; treat as NOT synchronously replicated.
	ReplicationStatusNone = internal.ReplicationStatusNone
	// ReplicationConfirmed - the passive confirmed the start; it survives losing either cluster.
	ReplicationConfirmed = internal.ReplicationConfirmed
	// ReplicationAsyncFallback - started, but only asynchronously replicated.
	ReplicationAsyncFallback = internal.ReplicationAsyncFallback

	// ReplicationHeaderKey is the reserved header key carrying replication options (prototype transport).
	ReplicationHeaderKey = internal.ReplicationHeaderKey
)

// GetReplicationStatus returns the replication status of a started run (ReplicationStatusNone if not reported).
func GetReplicationStatus(run WorkflowRun) ReplicationStatus {
	return internal.GetReplicationStatus(run)
}

// SignalWorkflowOptions are the arguments of SignalWorkflowWithReplication.
type SignalWorkflowOptions = internal.SignalWorkflowOptions

// SignalWorkflowWithReplication sends a signal, optionally with sync replication, and reports its replication status
// (ReplicationStatusNone when not requested or not reported). Errors: *temporal.ReplicationUnavailableError (not
// committed) and *temporal.ReplicationUnconfirmedError (committed, outcome unknown: retry with the same RequestID).
//
// NOTE: Experimental.
func SignalWorkflowWithReplication(ctx context.Context, c Client, opts SignalWorkflowOptions) (ReplicationStatus, error) {
	return internal.SignalWorkflowWithReplication(ctx, c, opts)
}

// GetUpdateReplicationStatus returns the replication status of an update returned by UpdateWorkflow /
// UpdateWithStartWorkflow with UpdateWorkflowOptions.Replication (ReplicationStatusNone if not reported).
//
// NOTE: Experimental
func GetUpdateReplicationStatus(handle WorkflowUpdateHandle) ReplicationStatus {
	return internal.GetUpdateReplicationStatus(handle)
}

// CancelWorkflowOptions are the arguments of CancelWorkflowWithReplication.
type CancelWorkflowOptions = internal.CancelWorkflowOptions

// TerminateWorkflowOptions are the arguments of TerminateWorkflowWithReplication.
type TerminateWorkflowOptions = internal.TerminateWorkflowOptions

// DescribeWorkflowOptions are the arguments of DescribeWorkflowWithReplication.
type DescribeWorkflowOptions = internal.DescribeWorkflowOptions

// ResetWorkflowExecutionOptions are the arguments of ResetWorkflowExecutionWithReplication.
type ResetWorkflowExecutionOptions = internal.ResetWorkflowExecutionOptions

// CompleteActivityOptions are the arguments of CompleteActivityWithReplication.
type CompleteActivityOptions = internal.CompleteActivityOptions

// CancelWorkflowWithReplication requests cancellation and reports the replication status of the cancel request.
// Errors: *temporal.ReplicationUnavailableError (not applied) and *temporal.ReplicationUnconfirmedError (committed,
// outcome unknown; retrying is safe, a cancel request is idempotent).
//
// NOTE: Experimental.
func CancelWorkflowWithReplication(ctx context.Context, c Client, opts CancelWorkflowOptions) (ReplicationStatus, error) {
	return internal.CancelWorkflowWithReplication(ctx, c, opts)
}

// TerminateWorkflowWithReplication terminates a workflow and reports the replication status of the termination.
// Retrying after *temporal.ReplicationUnconfirmedError is safe: terminating an already terminated run succeeds.
//
// NOTE: Experimental.
func TerminateWorkflowWithReplication(ctx context.Context, c Client, opts TerminateWorkflowOptions) (ReplicationStatus, error) {
	return internal.TerminateWorkflowWithReplication(ctx, c, opts)
}

// DescribeWorkflowWithReplication is a replication-consistent DescribeWorkflow: with ReplicationConfirmed everything
// the description reflects is on both clusters.
//
// NOTE: Experimental.
func DescribeWorkflowWithReplication(ctx context.Context, c Client, opts DescribeWorkflowOptions) (*WorkflowExecutionDescription, ReplicationStatus, error) {
	return internal.DescribeWorkflowWithReplication(ctx, c, opts)
}

// ResetWorkflowExecutionWithReplication resets a workflow and reports the replication status of the reset. Retry
// with the same Request.RequestId after *temporal.ReplicationUnconfirmedError.
//
// NOTE: Experimental.
func ResetWorkflowExecutionWithReplication(ctx context.Context, c Client, opts ResetWorkflowExecutionOptions) (*workflowservice.ResetWorkflowExecutionResponse, ReplicationStatus, error) {
	return internal.ResetWorkflowExecutionWithReplication(ctx, c, opts)
}

// UpdateWorkflowExecutionOptionsWithReplication is UpdateWorkflowExecutionOptions that also reports the replication
// status of request.Replication.
//
// NOTE: Experimental.
func UpdateWorkflowExecutionOptionsWithReplication(ctx context.Context, c Client, request UpdateWorkflowExecutionOptionsRequest) (WorkflowExecutionOptions, ReplicationStatus, error) {
	return internal.UpdateWorkflowExecutionOptionsWithReplication(ctx, c, request)
}

// CompleteActivityWithReplication completes an activity (by task token or by ID) and reports the replication status
// of its result.
//
// NOTE: Experimental.
func CompleteActivityWithReplication(ctx context.Context, c Client, opts CompleteActivityOptions) (ReplicationStatus, error) {
	return internal.CompleteActivityWithReplication(ctx, c, opts)
}
