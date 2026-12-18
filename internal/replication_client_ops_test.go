package internal

import (
	"context"
	"errors"
	"net"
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
	oldServer bool // GetSystemInfo without the sync replication capability
	workflowservice.UnimplementedWorkflowServiceServer
	mu        sync.Mutex
	calls     map[string]int
	headers   map[string][]string // method -> temporal-replication values seen (one per attempt)
	script    func(method string, attempt int) (status string, err error)
	cancelIDs []string
}

func (f *opsFrontend) GetSystemInfo(ctx context.Context, _ *workflowservice.GetSystemInfoRequest) (*workflowservice.GetSystemInfoResponse, error) {
	if !f.oldServer {
		_ = grpc.SetHeader(ctx, metadata.Pairs(replicationCapabilityHeader, "true"))
	}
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

func (f *opsFrontend) RequestCancelWorkflowExecution(ctx context.Context, req *workflowservice.RequestCancelWorkflowExecutionRequest) (*workflowservice.RequestCancelWorkflowExecutionResponse, error) {
	f.mu.Lock()
	f.cancelIDs = append(f.cancelIDs, req.GetRequestId())
	f.mu.Unlock()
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

func failOpts() *ReplicationOptions {
	return &ReplicationOptions{OnUnavailable: ReplicationFail, Timeout: time.Second}
}

func TestClientOps_SendsHeaderAndReadsStatus(t *testing.T) {
	f := &opsFrontend{script: func(string, int) (string, error) { return "confirmed", nil }}
	c := startFakeFrontendWith(t, f)
	ctx := context.Background()

	st, err := CancelWorkflowWithReplication(ctx, c, CancelWorkflowOptions{WorkflowID: "wf", Replication: failOpts()})
	require.NoError(t, err)
	require.Equal(t, ReplicationConfirmed, st)
	_, hdr := f.seen("cancel")
	require.Len(t, hdr, 1)
	require.JSONEq(t, `{"mode":"sync","onUnavailable":"fail","timeoutMs":1000}`, hdr[0])

	st, err = TerminateWorkflowWithReplication(ctx, c, TerminateWorkflowOptions{WorkflowID: "wf", Reason: "why", Replication: failOpts()})
	require.NoError(t, err)
	require.Equal(t, ReplicationConfirmed, st)
	st, err = CompleteActivityWithReplication(ctx, c, CompleteActivityOptions{TaskToken: []byte("tok"), Result: "r", Replication: failOpts()})
	require.NoError(t, err)
	require.Equal(t, ReplicationConfirmed, st)
	resp, st, err := ResetWorkflowExecutionWithReplication(ctx, c, ResetWorkflowExecutionOptions{
		Request: &workflowservice.ResetWorkflowExecutionRequest{}, Replication: failOpts()})
	require.NoError(t, err)
	require.Equal(t, "reset-run", resp.GetRunId())
	require.Equal(t, ReplicationConfirmed, st)
	for _, m := range []string{"terminate", "complete", "reset"} {
		_, hdr := f.seen(m)
		require.Len(t, hdr, 1, m)
	}
}

// R12: without Replication the helpers and the plain methods send no header and report None.
func TestClientOps_NoReplicationNoHeader(t *testing.T) {
	f := &opsFrontend{script: func(string, int) (string, error) { return "confirmed", nil }}
	c := startFakeFrontendWith(t, f)
	require.NoError(t, c.CancelWorkflow(context.Background(), "wf", ""))
	st, err := CancelWorkflowWithReplication(context.Background(), c, CancelWorkflowOptions{WorkflowID: "wf"})
	require.NoError(t, err)
	require.Equal(t, ReplicationStatusNone, st)
	require.NoError(t, c.TerminateWorkflow(context.Background(), "wf", "", "r"))
	n, hdr := f.seen("cancel")
	require.Equal(t, 2, n)
	require.Empty(t, hdr)
	_, hdr = f.seen("terminate")
	require.Empty(t, hdr)
}

func TestClientOps_AsyncFallback(t *testing.T) {
	f := &opsFrontend{script: func(string, int) (string, error) { return "async_fallback", nil }}
	c := startFakeFrontendWith(t, f)
	st, err := TerminateWorkflowWithReplication(context.Background(), c, TerminateWorkflowOptions{
		WorkflowID: "wf", Replication: &ReplicationOptions{OnUnavailable: ReplicationAsync}})
	require.NoError(t, err)
	require.Equal(t, ReplicationAsyncFallback, st)
	_, hdr := f.seen("terminate")
	require.JSONEq(t, `{"mode":"sync","onUnavailable":"async","timeoutMs":0}`, hdr[0])
}

func TestClientOps_UnavailableTypedNotRetried(t *testing.T) {
	f := &opsFrontend{script: func(string, int) (string, error) {
		return "", serviceerror.NewFailedPrecondition("ReplicationUnavailable: passive replica is degraded")
	}}
	c := startFakeFrontendWith(t, f)
	st, err := TerminateWorkflowWithReplication(context.Background(), c, TerminateWorkflowOptions{WorkflowID: "wf", Replication: failOpts()})
	var u *ReplicationUnavailableError
	require.True(t, errors.As(err, &u), "%v", err)
	var fp *serviceerror.FailedPrecondition
	require.True(t, errors.As(err, &fp), "unwraps to the service error")
	require.Equal(t, ReplicationStatusNone, st)
	n, _ := f.seen("terminate")
	require.Equal(t, 1, n, "Unavailable is not retried")
}

// Unconfirmed is retried by the SDK with the SAME request; a later confirmed attempt succeeds.
func TestClientOps_UnconfirmedRetriedSameRequestID(t *testing.T) {
	f := &opsFrontend{script: func(_ string, attempt int) (string, error) {
		if attempt == 1 {
			return "", serviceerror.NewUnavailable("ReplicationUnconfirmed: passive did not confirm")
		}
		return "confirmed", nil
	}}
	c := startFakeFrontendWith(t, f)
	st, err := CancelWorkflowWithReplication(context.Background(), c, CancelWorkflowOptions{WorkflowID: "wf", Replication: failOpts()})
	require.NoError(t, err)
	require.Equal(t, ReplicationConfirmed, st)
	n, _ := f.seen("cancel")
	require.Equal(t, 2, n)
	f.mu.Lock()
	ids := append([]string(nil), f.cancelIDs...)
	f.mu.Unlock()
	require.Len(t, ids, 2)
	require.Equal(t, ids[0], ids[1], "one request id across gRPC retries")
}

// Unconfirmed until the caller's deadline: typed Unconfirmed.
func TestClientOps_UnconfirmedFinal(t *testing.T) {
	f := &opsFrontend{script: func(string, int) (string, error) {
		return "", serviceerror.NewUnavailable("ReplicationUnconfirmed: passive did not confirm")
	}}
	c := startFakeFrontendWith(t, f)
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()
	_, err := TerminateWorkflowWithReplication(ctx, c, TerminateWorkflowOptions{WorkflowID: "wf", Replication: failOpts()})
	var u *ReplicationUnconfirmedError
	require.True(t, errors.As(err, &u), "%v", err)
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
	_, err := CompleteActivityWithReplication(context.Background(), c, CompleteActivityOptions{TaskToken: []byte("tok"), Replication: failOpts()})
	var u *ReplicationUnconfirmedError
	require.True(t, errors.As(err, &u), "%v", err)
	var nf *serviceerror.NotFound
	require.True(t, errors.As(err, &nf), "the cause stays inspectable")
}

// Without an earlier unconfirmed attempt, NotFound stays NotFound.
func TestClientOps_PlainNotFoundUnchanged(t *testing.T) {
	f := &opsFrontend{script: func(string, int) (string, error) { return "", serviceerror.NewNotFound("activity task not found") }}
	c := startFakeFrontendWith(t, f)
	_, err := CompleteActivityWithReplication(context.Background(), c, CompleteActivityOptions{TaskToken: []byte("tok"), Replication: failOpts()})
	var nf *serviceerror.NotFound
	require.True(t, errors.As(err, &nf), "%v", err)
	var u *ReplicationUnconfirmedError
	require.False(t, errors.As(err, &u))
}

func TestClientOps_InvalidOptions(t *testing.T) {
	f := &opsFrontend{}
	c := startFakeFrontendWith(t, f)
	_, err := CancelWorkflowWithReplication(context.Background(), c, CancelWorkflowOptions{WorkflowID: "wf", Replication: &ReplicationOptions{Timeout: -time.Second}})
	require.Error(t, err)
	n, _ := f.seen("cancel")
	require.Zero(t, n, "invalid options never reach the server")
}

// R3/R11: an interceptor sees Replication on the input and can set it as a default.
type replDefaultInterceptor struct {
	ClientInterceptorBase
	seen *[]*ReplicationOptions
}

func (i *replDefaultInterceptor) InterceptClient(next ClientOutboundInterceptor) ClientOutboundInterceptor {
	o := &replDefaultOutbound{seen: i.seen}
	o.Next = next
	return o
}

type replDefaultOutbound struct {
	ClientOutboundInterceptorBase
	seen *[]*ReplicationOptions
}

func (o *replDefaultOutbound) TerminateWorkflow(ctx context.Context, in *ClientTerminateWorkflowInput) error {
	*o.seen = append(*o.seen, in.Replication)
	if in.Replication == nil {
		in.Replication = &ReplicationOptions{OnUnavailable: ReplicationFail}
	}
	// Re-deriving the context (timeouts, tracing) must not drop replication.
	ctx, cancel := context.WithCancel(ctx)
	defer cancel()
	return o.Next.TerminateWorkflow(ctx, in)
}

func TestClientOps_InterceptorSeesAndSetsReplication(t *testing.T) {
	f := &opsFrontend{script: func(string, int) (string, error) { return "confirmed", nil }}
	l := startFakeListener(t, f)
	var seen []*ReplicationOptions
	c, err := DialClient(context.Background(), ClientOptions{HostPort: l, Namespace: "syncrepl",
		Interceptors: []ClientInterceptor{&replDefaultInterceptor{seen: &seen}}})
	require.NoError(t, err)
	defer c.Close()

	st, err := TerminateWorkflowWithReplication(context.Background(), c, TerminateWorkflowOptions{WorkflowID: "wf", Replication: failOpts()})
	require.NoError(t, err)
	require.Equal(t, ReplicationConfirmed, st)
	require.NoError(t, c.TerminateWorkflow(context.Background(), "wf", "", "plain call; interceptor default applies"))
	require.Len(t, seen, 2)
	require.NotNil(t, seen[0])
	require.Nil(t, seen[1])
	_, hdr := f.seen("terminate")
	require.Len(t, hdr, 2, "the interceptor's default made the plain call replicated")
}

// The per-call RPC timeout covers a barrier timeout longer than the default.
func TestClientOps_RPCTimeoutCoversBarrier(t *testing.T) {
	ctx := withReplicatedRPC(context.Background(), &ReplicationOptions{Timeout: 20 * time.Second})
	require.GreaterOrEqual(t, replicatedClientRPCTimeout(ctx, defaultRPCTimeout), 25*time.Second)
	require.Equal(t, defaultRPCTimeout, replicatedClientRPCTimeout(context.Background(), defaultRPCTimeout))
	sink, _ := withReplicationStatusOut(context.Background())
	require.Equal(t, defaultRPCTimeout, replicatedClientRPCTimeout(sink, defaultRPCTimeout), "an inactive sink changes nothing")
}

func startFakeListener(t *testing.T, f workflowservice.WorkflowServiceServer) string {
	l, err := net.Listen("tcp", "127.0.0.1:0")
	require.NoError(t, err)
	s := grpc.NewServer()
	workflowservice.RegisterWorkflowServiceServer(s, f)
	go func() { _ = s.Serve(l) }()
	t.Cleanup(s.Stop)
	return l.Addr().String()
}

// SURF-C-SDK1: an old server (no capability) + ReplicationFail is refused client-side, definitively, before anything
// is sent; ReplicationAsync and nil proceed.
func TestFailClosed_OldServer(t *testing.T) {
	f := &opsFrontend{oldServer: true, script: func(string, int) (string, error) { return "", nil }}
	c := startFakeFrontendWith(t, f)
	_, err := TerminateWorkflowWithReplication(context.Background(), c, TerminateWorkflowOptions{WorkflowID: "wf", Replication: failOpts()})
	var u *ReplicationUnavailableError
	require.True(t, errors.As(err, &u), "%v", err)
	require.Contains(t, err.Error(), "NOT_ENABLED")
	_, err = CompleteActivityWithReplication(context.Background(), c, CompleteActivityOptions{TaskToken: []byte("t"), Replication: failOpts()})
	require.True(t, errors.As(err, &u), "%v", err)
	n, _ := f.seen("terminate")
	require.Zero(t, n, "nothing was sent")

	st, err := TerminateWorkflowWithReplication(context.Background(), c, TerminateWorkflowOptions{WorkflowID: "wf",
		Replication: &ReplicationOptions{OnUnavailable: ReplicationAsync}})
	require.NoError(t, err)
	require.Equal(t, ReplicationStatusNone, st)
	require.NoError(t, c.TerminateWorkflow(context.Background(), "wf", "", "plain"))
}

func TestFailClosed_OldServerStartAndSignal(t *testing.T) {
	f := &fakeFrontend{oldServer: true, script: func(int) (string, error) { return "", nil },
		sigScript: func(int) (string, error) { return "", nil }}
	c := startSignalFrontend(t, f)
	_, err := c.ExecuteWorkflow(context.Background(), syncStartOptions("wf-old"), "Wf")
	var u *ReplicationUnavailableError
	require.True(t, errors.As(err, &u), "%v", err)
	require.Empty(t, f.signalRequests())
	_, err = SignalWorkflowWithReplication(context.Background(), c, replSignalOpts("wf-old"))
	require.True(t, errors.As(err, &u), "%v", err)
	require.Empty(t, f.signalRequests(), "nothing was sent")
}

// A capable server that (unexpectedly) answers a ReplicationFail write without a status: applied but unconfirmed.
func TestFailClosed_MissingStatusIsUnconfirmed(t *testing.T) {
	f := &opsFrontend{script: func(string, int) (string, error) { return "", nil }}
	c := startFakeFrontendWith(t, f)
	_, err := CancelWorkflowWithReplication(context.Background(), c, CancelWorkflowOptions{WorkflowID: "wf", Replication: failOpts()})
	var u *ReplicationUnconfirmedError
	require.True(t, errors.As(err, &u), "%v", err)
	require.NotEmpty(t, u.RequestID())
}

// Schedules: ScheduleWorkflowAction.Replication travels in the action's header (each scheduled run is a sync start)
// and round-trips through the proto conversion.
func TestScheduleActionReplicationRoundTrip(t *testing.T) {
	f := &opsFrontend{}
	c := startFakeFrontendWith(t, f).(*WorkflowClient)
	require.NoError(t, c.ensureInitialized(context.Background()))
	action := &ScheduleWorkflowAction{ID: "wf", Workflow: "Wf", TaskQueue: "tq", Replication: failOpts()}
	pb, err := convertToPBScheduleAction(contextWithNewHeader(context.Background()), c, action)
	require.NoError(t, err)
	p := pb.GetStartWorkflow().GetHeader().GetFields()[ReplicationHeaderKey]
	require.NotNil(t, p)
	require.JSONEq(t, `{"mode":"sync","onUnavailable":"fail","timeoutMs":1000}`, string(p.GetData()))
	back, err := convertFromPBScheduleAction(c.logger, c.dataConverter, pb)
	require.NoError(t, err)
	require.Equal(t, failOpts(), back.(*ScheduleWorkflowAction).Replication)

	plain, err := convertToPBScheduleAction(contextWithNewHeader(context.Background()), c, &ScheduleWorkflowAction{ID: "wf", Workflow: "Wf", TaskQueue: "tq"})
	require.NoError(t, err)
	require.Nil(t, plain.GetStartWorkflow().GetHeader().GetFields()[ReplicationHeaderKey])
}
