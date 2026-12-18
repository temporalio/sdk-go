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
