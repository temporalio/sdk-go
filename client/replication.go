package client

import (
	"context"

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

// WithReplication returns a context that makes client operations called with it synchronously replicated: the server
// answers only once the namespace's passive cluster holds the write. It applies to CancelWorkflow, TerminateWorkflow,
// ResetWorkflowExecution, UpdateWorkflowExecutionOptions, CompleteActivity / CompleteActivityByID (results, failures
// and cancellations), and DescribeWorkflowExecution (replication-consistent read). Read the outcome with
// GetReplicationStatusFromContext. Errors: *temporal.ReplicationUnavailableError (nothing written) and
// *temporal.ReplicationUnconfirmedError (committed, outcome unknown: retry the same operation).
//
//	rctx := client.WithReplication(ctx, client.ReplicationOptions{OnUnavailable: client.ReplicationFail})
//	err := c.TerminateWorkflow(rctx, workflowID, "", "fraud detected")
//	confirmed := err == nil && client.GetReplicationStatusFromContext(rctx) == client.ReplicationConfirmed
//
// NOTE: Experimental.
func WithReplication(ctx context.Context, opts ReplicationOptions) context.Context {
	return internal.WithClientReplication(ctx, opts)
}

// GetReplicationStatusFromContext returns the replication status of the latest operation made with a WithReplication
// context (ReplicationStatusNone if none was reported).
//
// NOTE: Experimental.
func GetReplicationStatusFromContext(ctx context.Context) ReplicationStatus {
	return internal.GetReplicationStatusFromContext(ctx)
}
