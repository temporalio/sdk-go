package internal

import (
	"context"
	"errors"
	"net"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
	enumspb "go.temporal.io/api/enums/v1"
	"go.temporal.io/api/serviceerror"
	"go.temporal.io/api/workflowservice/v1"
	"google.golang.org/grpc"
)

// Review fixes (sdk-review): signal replication options travel in the interceptor input, the unconfirmed error
// carries the request id, and the typed errors have constructors.

func startFakeFrontendWithInterceptors(t *testing.T, f workflowservice.WorkflowServiceServer, ics ...ClientInterceptor) Client {
	l, err := net.Listen("tcp", "127.0.0.1:0")
	require.NoError(t, err)
	s := grpc.NewServer()
	workflowservice.RegisterWorkflowServiceServer(s, f)
	go func() { _ = s.Serve(l) }()
	t.Cleanup(s.Stop)
	c, err := DialClient(context.Background(), ClientOptions{HostPort: l.Addr().String(), Namespace: "syncrepl", Interceptors: ics})
	require.NoError(t, err)
	t.Cleanup(c.Close)
	return c
}

// signalTestInterceptor lets a test observe/modify ClientSignalWorkflowInput and optionally re-derive the context
// (a common interceptor pattern) before calling Next.
type signalTestInterceptor struct {
	ClientInterceptorBase
	seen         []*ClientSignalWorkflowInput
	setDefault   *ReplicationOptions
	freshContext bool
}

func (i *signalTestInterceptor) InterceptClient(next ClientOutboundInterceptor) ClientOutboundInterceptor {
	return &signalTestOutbound{ClientOutboundInterceptorBase: ClientOutboundInterceptorBase{Next: next}, root: i}
}

type signalTestOutbound struct {
	ClientOutboundInterceptorBase
	root *signalTestInterceptor
}

func (o *signalTestOutbound) SignalWorkflow(ctx context.Context, in *ClientSignalWorkflowInput) error {
	cp := *in
	o.root.seen = append(o.root.seen, &cp)
	if in.Replication == nil && o.root.setDefault != nil {
		in.Replication = o.root.setDefault
	}
	if o.root.freshContext {
		// Re-derive the context from scratch, keeping only the header (what e.g. a timeout-enforcing interceptor
		// may do). Before the fix this silently dropped replication (it rode in ctx.Value).
		nctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		ctx = context.WithValue(nctx, headerKey{}, ctx.Value(headerKey{}))
	}
	return o.Next.SignalWorkflow(ctx, in)
}

func TestReview_SignalReplicationVisibleToInterceptor(t *testing.T) {
	f := &fakeFrontend{sigScript: func(int) (string, error) { return "confirmed", nil }}
	ic := &signalTestInterceptor{}
	c := startFakeFrontendWithInterceptors(t, signalFrontend{f}, ic)
	o := replSignalOpts("wf-r1")
	o.RequestID = "rid-1"
	st, err := SignalWorkflowWithReplication(context.Background(), c, o)
	require.NoError(t, err)
	require.Equal(t, ReplicationConfirmed, st)
	require.Len(t, ic.seen, 1)
	require.Equal(t, "rid-1", ic.seen[0].RequestID)
	require.Equal(t, o.Replication, ic.seen[0].Replication)
	require.NotSame(t, o.Replication, ic.seen[0].Replication, "the caller's options are copied")
}

func TestReview_SignalReplicationSurvivesContextReDerivation(t *testing.T) {
	f := &fakeFrontend{sigScript: func(int) (string, error) { return "confirmed", nil }}
	ic := &signalTestInterceptor{freshContext: true}
	c := startFakeFrontendWithInterceptors(t, signalFrontend{f}, ic)
	st, err := SignalWorkflowWithReplication(context.Background(), c, replSignalOpts("wf-r2"))
	require.NoError(t, err)
	reqs := f.signalRequests()
	require.Len(t, reqs, 1)
	require.Contains(t, reqs[0].Header.GetFields(), ReplicationHeaderKey, "replication must not be dropped by an interceptor")
	// The status sink rode in the dropped context: the REPORT is lost (fail-safe: None = treat as not replicated),
	// but the guarantee was still requested.
	require.Equal(t, ReplicationStatusNone, st)
}

func TestReview_InterceptorCanSetClientWideSignalDefault(t *testing.T) {
	f := &fakeFrontend{sigScript: func(int) (string, error) { return "confirmed", nil }}
	ic := &signalTestInterceptor{setDefault: &ReplicationOptions{OnUnavailable: ReplicationFail, Timeout: 2 * time.Second}}
	c := startFakeFrontendWithInterceptors(t, signalFrontend{f}, ic)
	require.NoError(t, c.SignalWorkflow(context.Background(), "wf-r3", "", "sig", "x")) // plain API
	reqs := f.signalRequests()
	require.Len(t, reqs, 1)
	p := reqs[0].Header.GetFields()[ReplicationHeaderKey]
	require.NotNil(t, p)
	require.JSONEq(t, `{"mode":"sync","onUnavailable":"fail","timeoutMs":2000}`, string(p.Data))
}

func TestReview_PlainSignalUnchanged(t *testing.T) {
	f := &fakeFrontend{sigScript: func(int) (string, error) { return "", nil }}
	c := startSignalFrontend(t, f)
	require.NoError(t, c.SignalWorkflow(context.Background(), "wf-r4", "", "sig", "x"))
	reqs := f.signalRequests()
	require.Len(t, reqs, 1)
	require.NotEmpty(t, reqs[0].RequestId)
	require.NotContains(t, reqs[0].Header.GetFields(), ReplicationHeaderKey)
}

func TestReview_UnconfirmedStartCarriesGeneratedRequestID(t *testing.T) {
	f := &fakeFrontend{script: func(int) (string, error) {
		return "", serviceerror.NewUnavailable("ReplicationUnconfirmed: passive did not confirm")
	}}
	c := startFakeFrontend(t, f)
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()
	_, err := c.ExecuteWorkflow(ctx, syncStartOptions("wf-r5"), "Wf") // no caller RequestID
	var ce *ReplicationUnconfirmedError
	require.ErrorAs(t, err, &ce)
	f.mu.Lock()
	sent := f.starts[0].RequestId
	f.mu.Unlock()
	require.NotEmpty(t, sent)
	require.Equal(t, sent, ce.RequestID(), "the app can retry with the generated id")

	// The retry with that id is a normal start carrying it.
	f.script = func(int) (string, error) { return "confirmed", nil }
	o := syncStartOptions("wf-r5")
	o.RequestID = ce.RequestID()
	run, err := c.ExecuteWorkflow(context.Background(), o, "Wf")
	require.NoError(t, err)
	require.Equal(t, ReplicationConfirmed, GetReplicationStatus(run))
	f.mu.Lock()
	require.Equal(t, sent, f.starts[len(f.starts)-1].RequestId)
	f.mu.Unlock()
}

func TestReview_UnconfirmedSignalCarriesRequestID(t *testing.T) {
	f := &fakeFrontend{sigScript: func(int) (string, error) {
		return "", serviceerror.NewUnavailable("ReplicationUnconfirmed: passive did not confirm")
	}}
	c := startSignalFrontend(t, f)
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()
	_, err := SignalWorkflowWithReplication(ctx, c, replSignalOpts("wf-r6"))
	var ce *ReplicationUnconfirmedError
	require.ErrorAs(t, err, &ce)
	require.Equal(t, f.signalRequests()[0].RequestId, ce.RequestID())
}

func TestReview_ErrorConstructors(t *testing.T) {
	cause := serviceerror.NewUnavailable("x")
	var err error = NewReplicationUnconfirmedError("ReplicationUnconfirmed: test", "rid", cause)
	var ce *ReplicationUnconfirmedError
	require.ErrorAs(t, err, &ce)
	require.Equal(t, "rid", ce.RequestID())
	require.Same(t, cause, errors.Unwrap(err))
	var su *serviceerror.Unavailable
	require.ErrorAs(t, err, &su, "errors.As reaches the service error")

	err = NewReplicationUnavailableError("ReplicationUnavailable: test", nil)
	var ue *ReplicationUnavailableError
	require.ErrorAs(t, err, &ue)
	require.Nil(t, errors.Unwrap(err))
}

func TestReview_UpdateWithStartRunCarriesReplicationStatus(t *testing.T) {
	f := &fakeUpdateFrontend{uScript: func(int) (string, error) { return "confirmed", nil }}
	c := startFakeUpdateFrontend(t, f)
	op := c.NewWithStartWorkflowOperation(StartWorkflowOptions{
		ID: "wf", TaskQueue: "tq", WorkflowIDConflictPolicy: enumspb.WORKFLOW_ID_CONFLICT_POLICY_USE_EXISTING,
		Replication: &ReplicationOptions{OnUnavailable: ReplicationFail},
	}, "Wf")
	h, err := c.UpdateWithStartWorkflow(context.Background(), UpdateWithStartWorkflowOptions{
		StartWorkflowOperation: op, UpdateOptions: syncUpdateOptions("u1"),
	})
	require.NoError(t, err)
	require.Equal(t, ReplicationConfirmed, GetUpdateReplicationStatus(h))
	run, err := op.Get(context.Background())
	require.NoError(t, err)
	require.Equal(t, ReplicationConfirmed, GetReplicationStatus(run), "the start's run reports the shared status (UPD-7)")

	// Without replication, the run reports None.
	op2 := c.NewWithStartWorkflowOperation(StartWorkflowOptions{
		ID: "wf2", TaskQueue: "tq", WorkflowIDConflictPolicy: enumspb.WORKFLOW_ID_CONFLICT_POLICY_USE_EXISTING,
	}, "Wf")
	uo := syncUpdateOptions("u2")
	uo.Replication = nil
	_, err = c.UpdateWithStartWorkflow(context.Background(), UpdateWithStartWorkflowOptions{StartWorkflowOperation: op2, UpdateOptions: uo})
	require.NoError(t, err)
	run2, err := op2.Get(context.Background())
	require.NoError(t, err)
	require.Equal(t, ReplicationStatusNone, GetReplicationStatus(run2))
}
