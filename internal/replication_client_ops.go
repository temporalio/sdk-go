package internal

import (
	"context"
	"encoding/json"
	"errors"
	"strings"
	"sync"
	"time"

	"go.temporal.io/api/serviceerror"
	"go.temporal.io/api/workflowservice/v1"
	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/metadata"
)

// Replicated client operations on APIs whose request has no Header (cancel, terminate, reset, update
// workflow options, activity completion by token/ID, describe). See WithReplication.
//
// PROTOTYPE TRANSPORT: the options travel in the gRPC request metadata replicationRequestHeader (the
// same JSON as the ReplicationHeaderKey payload); the outcome comes back in the
// replicationStatusResponseHeader response header. A first-class request field replaces this after
// API review.

const replicationRequestHeader = "temporal-replication"

// replicatedClientMethods are the WorkflowService methods a WithReplication context applies to.
// Every other call made with such a context is sent unchanged (status stays ReplicationStatusNone).
var replicatedClientMethods = map[string]bool{
	workflowservice.WorkflowService_RequestCancelWorkflowExecution_FullMethodName:   true,
	workflowservice.WorkflowService_TerminateWorkflowExecution_FullMethodName:       true,
	workflowservice.WorkflowService_ResetWorkflowExecution_FullMethodName:           true,
	workflowservice.WorkflowService_UpdateWorkflowExecutionOptions_FullMethodName:   true,
	workflowservice.WorkflowService_RespondActivityTaskCompleted_FullMethodName:     true,
	workflowservice.WorkflowService_RespondActivityTaskCompletedById_FullMethodName: true,
	workflowservice.WorkflowService_RespondActivityTaskFailed_FullMethodName:        true,
	workflowservice.WorkflowService_RespondActivityTaskFailedById_FullMethodName:    true,
	workflowservice.WorkflowService_RespondActivityTaskCanceled_FullMethodName:      true,
	workflowservice.WorkflowService_RespondActivityTaskCanceledById_FullMethodName:  true,
	workflowservice.WorkflowService_DescribeWorkflowExecution_FullMethodName:        true,
}

// replicationClientCall is the per-context state of WithReplication.
type replicationClientCall struct {
	opts ReplicationOptions

	mu     sync.Mutex
	status ReplicationStatus
}

type replicationClientCallKey struct{}

// WithClientReplication returns a context that makes the client operations called with it synchronously
// replicated: the server commits the write as usual, but answers only once the namespace's passive
// cluster holds it (or fails / falls back per opts.OnUnavailable).
//
// Applies to: Client.CancelWorkflow, TerminateWorkflow, ResetWorkflowExecution,
// UpdateWorkflowExecutionOptions, CompleteActivity / CompleteActivityByID (also failure and
// cancellation), and DescribeWorkflowExecution (a replication-consistent read: it answers only once
// everything the answer reflects is on the passive). Starts, signals and updates have their own
// options (StartWorkflowOptions.Replication, SignalWorkflowWithReplication,
// UpdateWorkflowOptions.Replication); other calls ignore this context.
//
// Read the outcome of the latest such call with GetReplicationStatusFromContext. Errors:
// *ReplicationUnavailableError (passive known degraded, ReplicationFail: nothing was written) and
// *ReplicationUnconfirmedError (the write was committed but not confirmed in time: outcome UNKNOWN;
// it is either confirmed later or discarded by a forced failover — retry the same operation, which is
// idempotent for cancel, terminate and reset-with-request-ID).
//
// Exposed as: [go.temporal.io/sdk/client.WithReplication]
func WithClientReplication(ctx context.Context, opts ReplicationOptions) context.Context {
	return context.WithValue(ctx, replicationClientCallKey{}, &replicationClientCall{opts: opts})
}

// GetReplicationStatusFromContext returns the replication status of the latest replicated client
// operation made with a WithReplication context (ReplicationStatusNone if none, if the server did not
// report one, or if the operation is not one WithReplication applies to).
//
// Exposed as: [go.temporal.io/sdk/client.GetReplicationStatusFromContext]
func GetReplicationStatusFromContext(ctx context.Context) ReplicationStatus {
	if c := replicationClientCallFrom(ctx); c != nil {
		c.mu.Lock()
		defer c.mu.Unlock()
		return c.status
	}
	return ReplicationStatusNone
}

func replicationClientCallFrom(ctx context.Context) *replicationClientCall {
	c, _ := ctx.Value(replicationClientCallKey{}).(*replicationClientCall)
	return c
}

func (c *replicationClientCall) headerValue() (string, error) {
	if err := validateReplicationOptions(&c.opts); err != nil {
		return "", err
	}
	b, err := json.Marshal(replicationHeaderPayload{
		Mode:          "sync",
		OnUnavailable: c.opts.OnUnavailable.String(),
		TimeoutMs:     c.opts.Timeout.Milliseconds(),
	})
	return string(b), err
}

// replicationClientInterceptor is the OUTERMOST unary interceptor: for a WithReplication context and
// a covered method it sends the request header, captures the status response header and maps the
// final error to the typed replication errors.
func replicationClientInterceptor(ctx context.Context, method string, req, reply interface{}, cc *grpc.ClientConn, invoker grpc.UnaryInvoker, opts ...grpc.CallOption) error {
	call := replicationClientCallFrom(ctx)
	if call == nil || !replicatedClientMethods[method] {
		return invoker(ctx, method, req, reply, cc, opts...)
	}
	v, err := call.headerValue()
	if err != nil {
		return err
	}
	var header metadata.MD
	attempt := &replicationAttempts{}
	ctx = context.WithValue(ctx, replicationAttemptsKey{}, attempt)
	ctx = metadata.AppendToOutgoingContext(ctx, replicationRequestHeader, v)
	err = invoker(ctx, method, req, reply, cc, append(opts, grpc.Header(&header))...)
	call.mu.Lock()
	call.status = ReplicationStatusNone
	if err == nil {
		call.status = parseReplicationStatus(header)
	}
	call.mu.Unlock()
	return mapClientOpReplicationError(err, attempt.sawUnconfirmed())
}

// replicationAttempts records, across the SDK's automatic gRPC retries, whether an attempt was
// committed-but-unconfirmed. A later attempt that then fails because the earlier one took effect
// (e.g. an activity completion retried after its own commit: "activity not found") is reported as
// ReplicationUnconfirmedError instead of a misleading NotFound.
type replicationAttempts struct {
	mu          sync.Mutex
	unconfirmed bool
}

type replicationAttemptsKey struct{}

func (a *replicationAttempts) sawUnconfirmed() bool {
	a.mu.Lock()
	defer a.mu.Unlock()
	return a.unconfirmed
}

// replicationAttemptInterceptor runs INSIDE the retry loop (once per attempt).
func replicationAttemptInterceptor(ctx context.Context, method string, req, reply interface{}, cc *grpc.ClientConn, invoker grpc.UnaryInvoker, opts ...grpc.CallOption) error {
	err := invoker(ctx, method, req, reply, cc, opts...)
	if a, ok := ctx.Value(replicationAttemptsKey{}).(*replicationAttempts); ok && err != nil && isUnconfirmedStatus(err) {
		a.mu.Lock()
		a.unconfirmed = true
		a.mu.Unlock()
	}
	return err
}

func isUnconfirmedStatus(err error) bool {
	st := serviceerror.ToStatus(err)
	return st.Code() == codes.Unavailable && strings.Contains(st.Message(), replicationUnconfirmedPrefix)
}

// mapClientOpReplicationError maps the final error of a replicated client operation.
func mapClientOpReplicationError(err error, earlierUnconfirmed bool) error {
	if err == nil {
		return nil
	}
	st := serviceerror.ToStatus(err)
	switch {
	case st.Code() == codes.FailedPrecondition && strings.Contains(st.Message(), replicationUnavailablePrefix):
		if earlierUnconfirmed {
			// An earlier attempt of this call was committed: "not applied" is not definitive.
			return &ReplicationUnconfirmedError{msg: replicationUnconfirmedPrefix +
				" an earlier attempt was committed but not confirmed; later attempt rejected: " + st.Message(), cause: err}
		}
		return &ReplicationUnavailableError{msg: st.Message(), cause: err}
	case isUnconfirmedStatus(err):
		return &ReplicationUnconfirmedError{msg: st.Message(), cause: err}
	case st.Code() == codes.DeadlineExceeded || st.Code() == codes.Canceled ||
		errors.Is(err, context.DeadlineExceeded) || errors.Is(err, context.Canceled):
		return &ReplicationUnconfirmedError{
			msg:   replicationUnconfirmedPrefix + " call ended before the write was confirmed; outcome unknown: " + err.Error(),
			cause: err,
		}
	case earlierUnconfirmed && st.Code() == codes.NotFound:
		// The retry found the target gone/closed: most likely closed by this call's own earlier,
		// committed-but-unconfirmed attempt.
		return &ReplicationUnconfirmedError{msg: replicationUnconfirmedPrefix +
			" an earlier attempt was committed but not confirmed; the retry found the target already closed: " + st.Message(), cause: err}
	}
	return err
}

// replicatedClientRPCTimeout raises the per-call gRPC timeout for a WithReplication context so the
// server can hold the reply for the barrier timeout (the caller's own deadline still caps it).
func replicatedClientRPCTimeout(ctx context.Context, current time.Duration) time.Duration {
	call := replicationClientCallFrom(ctx)
	if call == nil {
		return current
	}
	if t := replicatedStartRPCTimeout(&call.opts); t > current {
		return t
	}
	return current
}
