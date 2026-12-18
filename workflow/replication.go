package workflow

import "go.temporal.io/sdk/internal"

type (
	// ReplicationOptions requests synchronous ("sync + hold") cross-cluster replication for activities, child
	// workflows, or a barrier. See ActivityOptions.Replication, ChildWorkflowOptions.Replication, WithReplication and
	// AwaitReplicated.
	//
	// NOTE: Experimental.
	ReplicationOptions = internal.ReplicationOptions

	// ReplicationOnUnavailable selects fail vs. fall back to async when the passive cannot confirm.
	ReplicationOnUnavailable = internal.ReplicationOnUnavailable
)

const (
	// ReplicationFail fails instead of silently degrading to asynchronous replication.
	ReplicationFail = internal.ReplicationFail
	// ReplicationAsync falls back to asynchronous replication.
	ReplicationAsync = internal.ReplicationAsync
	// ReplicationBarrierActivityName is the SDK-internal no-op activity behind AwaitReplicated.
	ReplicationBarrierActivityName = internal.ReplicationBarrierActivityName
)

// WithReplication returns a context whose commands are synchronously replicated with opts: activities, local
// activities, child workflows, SignalExternalWorkflow and ContinueAsNew (an explicit per-command Replication option
// wins). Timers, SideEffect, MutableSideEffect, GetVersion and search attribute / memo upserts have no externally
// visible effect to hold and are not affected. For a whole workflow type use RegisterOptions.Replication.
func WithReplication(ctx Context, opts ReplicationOptions) Context {
	return internal.WithReplication(ctx, opts)
}

// GetReplication returns the context default set by WithReplication, or nil.
func GetReplication(ctx Context) *ReplicationOptions {
	return internal.GetReplication(ctx)
}

// AwaitReplicated blocks until everything this workflow has done so far is held by the passive cluster. It does not
// protect commands issued after it — set ActivityOptions.Replication on later side-effecting activities for that.
// Returns *temporal.ReplicationUnavailableError if the barrier could not be confirmed under ReplicationFail.
func AwaitReplicated(ctx Context, opts ReplicationOptions) error {
	return internal.AwaitReplicated(ctx, opts)
}

// ErrAwaitReplicatedAsync is returned by AwaitReplicated with ReplicationAsync (not supported: it would guarantee
// nothing).
var ErrAwaitReplicatedAsync = internal.ErrAwaitReplicatedAsync
