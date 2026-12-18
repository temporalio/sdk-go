package internal

import (
	"context"
	"errors"
	"sync"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
	"go.temporal.io/api/serviceerror"
	"go.temporal.io/api/workflowservice/v1"
	"google.golang.org/grpc"
	"google.golang.org/grpc/metadata"
)

// opsFrontend scripts the header-less client operations covered by WithClientReplication.
type opsFrontend struct {
	workflowservice.UnimplementedWorkflowServiceServer
	mu      sync.Mutex
	calls   map[string]int
	headers map[string][]string // method -> temporal-replication values seen (one per attempt)
	script  func(method string, attempt int) (status string, err error)
}

func (f *opsFrontend) GetSystemInfo(context.Context, *workflowservice.GetSystemInfoRequest) (*workflowservice.GetSystemInfoResponse, error) {
	return &workflowservice.GetSystemInfoResponse{Capabilities: &workflowservice.GetSystemInfoResponse_Capabilities{}}, nil
}

func (f *opsFrontend) handle(ctx context.Context, method string) error {
	md, _ := metadata.FromIncomingContext(ctx)
	f.mu.Lock()
	if f.calls == nil {
		f.calls, f.headers = map[string]int{}, map[string][]string{}
	}
	f.calls[method]++
	attempt := f.calls[method]
	f.headers[method] = append(f.headers[method], md.Get(replicationRequestHeader)...)
	f.mu.Unlock()
	st, err := "", error(nil)
	if f.script != nil {
		st, err = f.script(method, attempt)
	}
	if st != "" {
		_ = grpc.SetHeader(ctx, metadata.Pairs(replicationStatusResponseHeader, st))
	}
	if err != nil {
		return serviceerror.ToStatus(err).Err()
	}
	return nil
}

func (f *opsFrontend) seen(method string) (int, []string) {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.calls[method], append([]string(nil), f.headers[method]...)
}

func (f *opsFrontend) RequestCancelWorkflowExecution(ctx context.Context, _ *workflowservice.RequestCancelWorkflowExecutionRequest) (*workflowservice.RequestCancelWorkflowExecutionResponse, error) {
	return &workflowservice.RequestCancelWorkflowExecutionResponse{}, f.handle(ctx, "cancel")
}

func (f *opsFrontend) TerminateWorkflowExecution(ctx context.Context, _ *workflowservice.TerminateWorkflowExecutionRequest) (*workflowservice.TerminateWorkflowExecutionResponse, error) {
	return &workflowservice.TerminateWorkflowExecutionResponse{}, f.handle(ctx, "terminate")
}

func (f *opsFrontend) ResetWorkflowExecution(ctx context.Context, _ *workflowservice.ResetWorkflowExecutionRequest) (*workflowservice.ResetWorkflowExecutionResponse, error) {
	return &workflowservice.ResetWorkflowExecutionResponse{RunId: "reset-run"}, f.handle(ctx, "reset")
}

func (f *opsFrontend) RespondActivityTaskCompleted(ctx context.Context, _ *workflowservice.RespondActivityTaskCompletedRequest) (*workflowservice.RespondActivityTaskCompletedResponse, error) {
	return &workflowservice.RespondActivityTaskCompletedResponse{}, f.handle(ctx, "complete")
}

func (f *opsFrontend) DescribeWorkflowExecution(ctx context.Context, _ *workflowservice.DescribeWorkflowExecutionRequest) (*workflowservice.DescribeWorkflowExecutionResponse, error) {
	return &workflowservice.DescribeWorkflowExecutionResponse{}, f.handle(ctx, "describe")
}

func (f *opsFrontend) SignalWorkflowExecution(ctx context.Context, _ *workflowservice.SignalWorkflowExecutionRequest) (*workflowservice.SignalWorkflowExecutionResponse, error) {
	return &workflowservice.SignalWorkflowExecutionResponse{}, f.handle(ctx, "signal")
}

func failOpts() ReplicationOptions {
	return ReplicationOptions{OnUnavailable: ReplicationFail, Timeout: time.Second}
}

func TestClientOps_SendsHeaderAndReadsStatus(t *testing.T) {
	f := &opsFrontend{script: func(string, int) (string, error) { return "confirmed", nil }}
	c := startFakeFrontendWith(t, f)
	ctx := WithClientReplication(context.Background(), failOpts())

	require.NoError(t, c.CancelWorkflow(ctx, "wf", ""))
	require.Equal(t, ReplicationConfirmed, GetReplicationStatusFromContext(ctx))
	_, hdr := f.seen("cancel")
	require.Len(t, hdr, 1)
	require.JSONEq(t, `{"mode":"sync","onUnavailable":"fail","timeoutMs":1000}`, hdr[0])

	require.NoError(t, c.TerminateWorkflow(ctx, "wf", "", "why"))
	require.NoError(t, c.CompleteActivity(ctx, []byte("token"), "result", nil))
	_, err := c.ResetWorkflowExecution(ctx, &workflowservice.ResetWorkflowExecutionRequest{})
	require.NoError(t, err)
	_, err = c.DescribeWorkflowExecution(ctx, "wf", "")
	require.NoError(t, err)
	for _, m := range []string{"terminate", "complete", "reset", "describe"} {
		_, hdr := f.seen(m)
		require.Len(t, hdr, 1, m)
	}
	require.Equal(t, ReplicationConfirmed, GetReplicationStatusFromContext(ctx))
}

func TestClientOps_NoContextNoHeader(t *testing.T) {
	f := &opsFrontend{script: func(string, int) (string, error) { return "", nil }}
	c := startFakeFrontendWith(t, f)
	require.NoError(t, c.CancelWorkflow(context.Background(), "wf", ""))
	_, hdr := f.seen("cancel")
	require.Empty(t, hdr)
	require.Equal(t, ReplicationStatusNone, GetReplicationStatusFromContext(context.Background()))
}

func TestClientOps_UncoveredMethodIgnoresContext(t *testing.T) {
	f := &opsFrontend{script: func(string, int) (string, error) { return "", nil }}
	c := startFakeFrontendWith(t, f)
	ctx := WithClientReplication(context.Background(), failOpts())
	require.NoError(t, c.SignalWorkflow(ctx, "wf", "", "sig", nil))
	_, hdr := f.seen("signal")
	require.Empty(t, hdr, "signals use SignalWorkflowWithReplication; the context does not apply")
	require.Equal(t, ReplicationStatusNone, GetReplicationStatusFromContext(ctx))
}

func TestClientOps_AsyncFallback(t *testing.T) {
	f := &opsFrontend{script: func(string, int) (string, error) { return "async_fallback", nil }}
	c := startFakeFrontendWith(t, f)
	ctx := WithClientReplication(context.Background(), ReplicationOptions{OnUnavailable: ReplicationAsync})
	require.NoError(t, c.TerminateWorkflow(ctx, "wf", "", "why"))
	require.Equal(t, ReplicationAsyncFallback, GetReplicationStatusFromContext(ctx))
	_, hdr := f.seen("terminate")
	require.JSONEq(t, `{"mode":"sync","onUnavailable":"async","timeoutMs":0}`, hdr[0])
}

func TestClientOps_UnavailableTyped(t *testing.T) {
	f := &opsFrontend{script: func(string, int) (string, error) {
		return "", serviceerror.NewFailedPrecondition("ReplicationUnavailable: passive replica is degraded")
	}}
	c := startFakeFrontendWith(t, f)
	ctx := WithClientReplication(context.Background(), failOpts())
	err := c.TerminateWorkflow(ctx, "wf", "", "why")
	var u *ReplicationUnavailableError
	require.True(t, errors.As(err, &u), "%v", err)
	require.Equal(t, ReplicationStatusNone, GetReplicationStatusFromContext(ctx))
}

// Unconfirmed is retried by the SDK (same request); a later confirmed attempt succeeds.
func TestClientOps_UnconfirmedRetriedThenConfirmed(t *testing.T) {
	f := &opsFrontend{script: func(_ string, attempt int) (string, error) {
		if attempt == 1 {
			return "", serviceerror.NewUnavailable("ReplicationUnconfirmed: passive did not confirm")
		}
		return "confirmed", nil
	}}
	c := startFakeFrontendWith(t, f)
	ctx := WithClientReplication(context.Background(), failOpts())
	require.NoError(t, c.CancelWorkflow(ctx, "wf", ""))
	require.Equal(t, ReplicationConfirmed, GetReplicationStatusFromContext(ctx))
	n, _ := f.seen("cancel")
	require.Equal(t, 2, n)
}

// A retry that finds the target already closed by this call's own committed-but-unconfirmed attempt
// (activity completion has no request id) is reported as Unconfirmed, not NotFound.
func TestClientOps_RetryAfterUnconfirmedNotFoundIsUnconfirmed(t *testing.T) {
	f := &opsFrontend{script: func(_ string, attempt int) (string, error) {
		if attempt == 1 {
			return "", serviceerror.NewUnavailable("ReplicationUnconfirmed: passive did not confirm")
		}
		return "", serviceerror.NewNotFound("activity task not found")
	}}
	c := startFakeFrontendWith(t, f)
	ctx := WithClientReplication(context.Background(), failOpts())
	err := c.CompleteActivity(ctx, []byte("token"), "result", nil)
	var u *ReplicationUnconfirmedError
	require.True(t, errors.As(err, &u), "%v", err)
	var nf *serviceerror.NotFound
	require.True(t, errors.As(err, &nf), "the cause stays inspectable")
}

// Without an earlier unconfirmed attempt, NotFound is NotFound.
func TestClientOps_PlainNotFoundUnchanged(t *testing.T) {
	f := &opsFrontend{script: func(string, int) (string, error) { return "", serviceerror.NewNotFound("activity task not found") }}
	c := startFakeFrontendWith(t, f)
	ctx := WithClientReplication(context.Background(), failOpts())
	err := c.CompleteActivity(ctx, []byte("token"), "result", nil)
	var nf *serviceerror.NotFound
	require.True(t, errors.As(err, &nf), "%v", err)
	var u *ReplicationUnconfirmedError
	require.False(t, errors.As(err, &u))
}

func TestClientOps_InvalidOptions(t *testing.T) {
	f := &opsFrontend{}
	c := startFakeFrontendWith(t, f)
	ctx := WithClientReplication(context.Background(), ReplicationOptions{Timeout: -time.Second})
	require.Error(t, c.CancelWorkflow(ctx, "wf", ""))
	n, _ := f.seen("cancel")
	require.Zero(t, n, "invalid options never reach the server")
}

// The per-call RPC timeout covers a barrier timeout longer than the default.
func TestClientOps_RPCTimeoutCoversBarrier(t *testing.T) {
	ctx := WithClientReplication(context.Background(), ReplicationOptions{Timeout: 20 * time.Second})
	require.GreaterOrEqual(t, replicatedClientRPCTimeout(ctx, defaultRPCTimeout), 25*time.Second)
	require.Equal(t, defaultRPCTimeout, replicatedClientRPCTimeout(context.Background(), defaultRPCTimeout))
}
