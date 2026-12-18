package internal

import (
	"context"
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
// workflow options, activity completion by token/ID, describe). See CancelWorkflowWithReplication and friends.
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

// replicationClientCall is the per-RPC state of a replicated header-less client operation. It is put on the
// context ONLY by SDK code (the root workflowClientInterceptor methods and the *WithReplication helpers), right
// before the gRPC call: options never travel in a user-visible context value (review-sdk R3). A helper may place an
// inactive call first, as an OUTPUT sink for the status; losing it only loses the report (status None, fail-safe).
type replicationClientCall struct {
	active bool
	opts   ReplicationOptions

	mu     sync.Mutex
	status ReplicationStatus
}

type replicationClientCallKey struct{}

// withReplicationStatusOut places an output sink for the status of the next replicated client operation.
func withReplicationStatusOut(ctx context.Context) (context.Context, *replicationClientCall) {
	c := &replicationClientCall{}
	return context.WithValue(ctx, replicationClientCallKey{}, c), c
}

// withReplicatedRPC activates replication for the gRPC call made with the returned context, reusing a status sink
// placed by a helper when present. opts == nil returns ctx unchanged (no header, no behavior change).
func withReplicatedRPC(ctx context.Context, opts *ReplicationOptions) context.Context {
	if opts == nil {
		return ctx
	}
	if c := replicationClientCallFrom(ctx); c != nil && !c.active {
		c.active, c.opts = true, *opts
		return ctx
	}
	return context.WithValue(ctx, replicationClientCallKey{}, &replicationClientCall{active: true, opts: *opts})
}

func (c *replicationClientCall) Status() ReplicationStatus {
	if c == nil {
		return ReplicationStatusNone
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.status
}

func replicationClientCallFrom(ctx context.Context) *replicationClientCall {
	c, _ := ctx.Value(replicationClientCallKey{}).(*replicationClientCall)
	return c
}

func (c *replicationClientCall) headerValue() (string, error) {
	if err := validateReplicationOptions(&c.opts); err != nil {
		return "", err
	}
	// Same encoding as the ReplicationHeaderKey payload of a start (review-sdk R9).
	p, err := encodeReplicationPayload(&c.opts, false)
	if err != nil {
		return "", err
	}
	return string(p.GetData()), nil
}

// replicationClientInterceptor is the OUTERMOST unary interceptor: for a WithReplication context and
// a covered method it sends the request header, captures the status response header and maps the
// final error to the typed replication errors.
func replicationClientInterceptor(ctx context.Context, method string, req, reply interface{}, cc *grpc.ClientConn, invoker grpc.UnaryInvoker, opts ...grpc.CallOption) error {
	if sink, ok := ctx.Value(replicationCapabilitySinkKey{}).(*replicationCapabilitySink); ok && method == workflowservice.WorkflowService_GetSystemInfo_FullMethodName {
		var header metadata.MD
		err := invoker(ctx, method, req, reply, cc, append(opts, grpc.Header(&header))...)
		sink.capable = err == nil && parseReplicationCapability(header)
		return err
	}
	call := replicationClientCallFrom(ctx)
	if call == nil || !call.active || !replicatedClientMethods[method] {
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
	status := call.status
	call.mu.Unlock()
	var requestID string
	if r, ok := req.(interface{ GetRequestId() string }); ok {
		requestID = r.GetRequestId() // cancel, reset: the server dedupes on it
	}
	if err == nil && status == ReplicationStatusNone && call.opts.OnUnavailable == ReplicationFail {
		return errNoReplicationStatus(requestID)
	}
	return mapClientOpReplicationError(err, attempt.sawUnconfirmed(), requestID)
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
func mapClientOpReplicationError(err error, earlierUnconfirmed bool, requestID string) error {
	if err == nil {
		return nil
	}
	st := serviceerror.ToStatus(err)
	switch {
	case st.Code() == codes.FailedPrecondition && strings.Contains(st.Message(), replicationUnavailablePrefix):
		if earlierUnconfirmed {
			// An earlier attempt of this call was committed: "not applied" is not definitive.
			return &ReplicationUnconfirmedError{requestID: requestID, msg: replicationUnconfirmedPrefix +
				" an earlier attempt was committed but not confirmed; later attempt rejected: " + st.Message(), cause: err}
		}
		return &ReplicationUnavailableError{msg: st.Message(), cause: err}
	case isUnconfirmedStatus(err):
		return &ReplicationUnconfirmedError{requestID: requestID, msg: st.Message(), cause: err}
	case st.Code() == codes.DeadlineExceeded || st.Code() == codes.Canceled ||
		errors.Is(err, context.DeadlineExceeded) || errors.Is(err, context.Canceled):
		return &ReplicationUnconfirmedError{requestID: requestID,
			msg:   replicationUnconfirmedPrefix + " call ended before the write was confirmed; outcome unknown: " + err.Error(),
			cause: err,
		}
	case earlierUnconfirmed && st.Code() == codes.NotFound:
		// The retry found the target gone/closed: most likely closed by this call's own earlier,
		// committed-but-unconfirmed attempt.
		return &ReplicationUnconfirmedError{requestID: requestID, msg: replicationUnconfirmedPrefix +
			" an earlier attempt was committed but not confirmed; the retry found the target already closed: " + st.Message(), cause: err}
	}
	return err
}

// replicatedClientRPCTimeout raises the per-call gRPC timeout for a WithReplication context so the
// server can hold the reply for the barrier timeout (the caller's own deadline still caps it).
func replicatedClientRPCTimeout(ctx context.Context, current time.Duration) time.Duration {
	call := replicationClientCallFrom(ctx)
	if call == nil || !call.active {
		return current
	}
	if t := replicatedStartRPCTimeout(&call.opts); t > current {
		return t
	}
	return current
}

// ---------------------------------------------------------------- fail closed (SURF-C-SDK1)

// replicationCapabilityHeader is the GetSystemInfo response header with which a server advertises sync replication
// (prototype stand-in for GetSystemInfoResponse.Capabilities.sync_replication, docs/api-proposal.md).
const replicationCapabilityHeader = "temporal-capability-sync-replication"

// replicationCapabilitySink receives the capability from the GetSystemInfo response header (captured by
// replicationClientInterceptor, so the GetSystemInfo call itself is unchanged).
type replicationCapabilitySink struct{ capable bool }

type replicationCapabilitySinkKey struct{}

func parseReplicationCapability(md metadata.MD) bool {
	v := md.Get(replicationCapabilityHeader)
	return len(v) > 0 && strings.EqualFold(strings.TrimSpace(v[len(v)-1]), "true")
}

// checkSyncReplicationSupported fails CLOSED before anything is sent: a ReplicationFail request to a server that does
// not advertise sync replication (an old server would ignore the option and apply the write asynchronously) is
// refused client-side with a definitive ReplicationUnavailableError. ReplicationAsync and nil pass.
func (wc *WorkflowClient) checkSyncReplicationSupported(ctx context.Context, opts *ReplicationOptions) error {
	if opts == nil || opts.OnUnavailable != ReplicationFail {
		return nil
	}
	if err := wc.ensureInitialized(ctx); err != nil {
		return err
	}
	wc.capabilitiesLock.RLock()
	ok := wc.syncReplicationCapable
	wc.capabilitiesLock.RUnlock()
	if ok {
		return nil
	}
	return &ReplicationUnavailableError{msg: replicationUnavailablePrefix + " NOT_ENABLED: the server does not support " +
		"synchronous replication (capability absent); nothing was sent. Use ReplicationAsync to proceed without it."}
}

// errNoReplicationStatus: a ReplicationFail write succeeded but the server reported no replication status. A server
// with the capability always reports one, so this means the write was applied WITHOUT sync replication (e.g. an
// intermediary dropped the header). It was applied, so it is not "unavailable" (that would claim nothing happened):
// it is reported as unconfirmed.
func errNoReplicationStatus(requestID string) error {
	return &ReplicationUnconfirmedError{requestID: requestID, msg: replicationUnconfirmedPrefix +
		" the server reported no replication status for a ReplicationFail write: it may have been applied without " +
		"synchronous replication; treat it as unconfirmed"}
}
