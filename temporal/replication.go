package temporal

import "go.temporal.io/sdk/internal"

type (
	// ReplicationUnavailableError: the server refused a replicated write BEFORE committing it (passive known
	// unavailable, ReplicationFail). Definitive "not started" only if no earlier attempt with the same request ID had
	// an unknown outcome. Also returned by workflow.AwaitReplicated when the barrier cannot be confirmed.
	ReplicationUnavailableError = internal.ReplicationUnavailableError

	// ReplicationUnconfirmedError: the write was committed on the active cluster but not confirmed by the passive in
	// time. Outcome UNKNOWN — retry with the same workflow ID and request ID, or describe the workflow.
	ReplicationUnconfirmedError = internal.ReplicationUnconfirmedError
)

// ReplicationUnavailableFailureType is the ApplicationError type of a replicated activity that the server failed
// because its dispatch could not be confirmed (ReplicationFail).
const ReplicationUnavailableFailureType = internal.ReplicationUnavailableFailureType

// NewReplicationUnavailableError creates a ReplicationUnavailableError, e.g. to return it from a mocked client in tests.
//
// NOTE: Experimental
func NewReplicationUnavailableError(msg string, cause error) *ReplicationUnavailableError {
	return internal.NewReplicationUnavailableError(msg, cause)
}

// NewReplicationUnconfirmedError creates a ReplicationUnconfirmedError carrying the request ID of the unconfirmed call,
// e.g. to return it from a mocked client in tests.
//
// NOTE: Experimental
func NewReplicationUnconfirmedError(msg, requestID string, cause error) *ReplicationUnconfirmedError {
	return internal.NewReplicationUnconfirmedError(msg, requestID, cause)
}
