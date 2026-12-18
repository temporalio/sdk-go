package internal

import (
	"context"
	"errors"
	"net"
	"sync"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
	commonpb "go.temporal.io/api/common/v1"
	"go.temporal.io/api/serviceerror"
	"go.temporal.io/api/workflowservice/v1"
	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/metadata"
	"google.golang.org/grpc/status"

	"go.temporal.io/sdk/converter"
)

// ---------------------------------------------------------------- header / status / error mapping

func TestReplicationHeader_RoundTripAndWireFormat(t *testing.T) {
	orig := &commonpb.Header{Fields: map[string]*commonpb.Payload{"other": {Data: []byte("x")}}}
	h, err := withReplicationHeader(orig, &ReplicationOptions{OnUnavailable: ReplicationFail, Timeout: 2 * time.Second})
	require.NoError(t, err)

	// Wire format is the contract with the server: json/plain {"mode":"sync","onUnavailable":"fail","timeoutMs":2000}
	p := h.Fields[ReplicationHeaderKey]
	require.NotNil(t, p)
	require.Equal(t, "json/plain", string(p.Metadata[converter.MetadataEncoding]))
	require.JSONEq(t, `{"mode":"sync","onUnavailable":"fail","timeoutMs":2000}`, string(p.Data))

	// Other fields preserved, caller's map never mutated.
	require.Equal(t, "x", string(h.Fields["other"].Data))
	require.NotContains(t, orig.Fields, ReplicationHeaderKey)

	got, err := decodeReplicationHeader(h)
	require.NoError(t, err)
	require.Equal(t, &ReplicationOptions{OnUnavailable: ReplicationFail, Timeout: 2 * time.Second}, got)

	h2, err := withReplicationHeader(nil, &ReplicationOptions{OnUnavailable: ReplicationAsync})
	require.NoError(t, err)
	require.JSONEq(t, `{"mode":"sync","onUnavailable":"async","timeoutMs":0}`, string(h2.Fields[ReplicationHeaderKey].Data))

	// nil options = untouched header, no key.
	h3, err := withReplicationHeader(orig, nil)
	require.NoError(t, err)
	require.Same(t, orig, h3)
	none, err := decodeReplicationHeader(orig)
	require.NoError(t, err)
	require.Nil(t, none)

	// FailDispatchAfter: encoded only for activities, omitted when zero (= hold), never for starts.
	act, err := withActivityReplicationHeader(nil, &ReplicationOptions{FailDispatchAfter: 45 * time.Second})
	require.NoError(t, err)
	require.JSONEq(t, `{"mode":"sync","onUnavailable":"fail","timeoutMs":0,"failDispatchAfterMs":45000}`, string(act.Fields[ReplicationHeaderKey].Data))
	gotAct, err := decodeReplicationHeader(act)
	require.NoError(t, err)
	require.Equal(t, 45*time.Second, gotAct.FailDispatchAfter)
	actHold, err := withActivityReplicationHeader(nil, &ReplicationOptions{})
	require.NoError(t, err)
	require.NotContains(t, string(actHold.Fields[ReplicationHeaderKey].Data), "failDispatchAfterMs")
	start, err := withReplicationHeader(nil, &ReplicationOptions{FailDispatchAfter: 45 * time.Second})
	require.NoError(t, err)
	require.NotContains(t, string(start.Fields[ReplicationHeaderKey].Data), "failDispatchAfterMs")
	_, err = withActivityReplicationHeader(nil, &ReplicationOptions{FailDispatchAfter: -time.Second})
	require.Error(t, err)

	// Validation.
	_, err = withReplicationHeader(nil, &ReplicationOptions{Timeout: -time.Second})
	require.Error(t, err)
	_, err = withReplicationHeader(nil, &ReplicationOptions{OnUnavailable: 7})
	require.Error(t, err)
}

func TestReplicationStatus_Parse(t *testing.T) {
	require.Equal(t, ReplicationStatusNone, parseReplicationStatus(nil))
	require.Equal(t, ReplicationConfirmed, parseReplicationStatus(metadata.Pairs(replicationStatusResponseHeader, "confirmed")))
	require.Equal(t, ReplicationAsyncFallback, parseReplicationStatus(metadata.Pairs(replicationStatusResponseHeader, "async_fallback")))
	require.Equal(t, ReplicationConfirmed, parseReplicationStatus(metadata.Pairs(replicationStatusResponseHeader, " CONFIRMED ")))
	require.Equal(t, ReplicationStatusNone, parseReplicationStatus(metadata.Pairs(replicationStatusResponseHeader, "bogus")))
}

func TestReplicationError_Mapping(t *testing.T) {
	unavail := serviceerror.NewFailedPrecondition("ReplicationUnavailable: passive B degraded")
	var ue *ReplicationUnavailableError
	mapped := mapReplicationError(unavail, "")
	require.ErrorAs(t, mapped, &ue)
	require.Contains(t, ue.Error(), "passive B degraded")
	require.Same(t, unavail, errors.Unwrap(mapped))

	unconf := serviceerror.NewUnavailable("ReplicationUnconfirmed: barrier timed out")
	var ce *ReplicationUnconfirmedError
	require.ErrorAs(t, mapReplicationError(unconf, ""), &ce)

	// Raw gRPC status errors (not yet converted to serviceerror) map too.
	require.ErrorAs(t, mapReplicationError(status.Error(codes.Unavailable, "ReplicationUnconfirmed: x"), ""), &ce)

	// For a replicated start, a client-side deadline/cancel is an UNKNOWN outcome -> Unconfirmed, never "not started".
	dl := serviceerror.NewDeadlineExceeded("context deadline exceeded")
	require.ErrorAs(t, mapReplicationError(dl, ""), &ce)
	require.Same(t, dl, errors.Unwrap(mapReplicationError(dl, "")))
	require.ErrorAs(t, mapReplicationError(context.DeadlineExceeded, ""), &ce)
	require.ErrorAs(t, mapReplicationError(context.Canceled, ""), &ce)

	// Unrelated errors pass through; FailedPrecondition without the prefix is not a replication error.
	other := serviceerror.NewFailedPrecondition("something else")
	require.Same(t, other, mapReplicationError(other, ""))
	plainUnavailable := serviceerror.NewUnavailable("connection refused")
	require.Same(t, plainUnavailable, mapReplicationError(plainUnavailable, ""))
	require.NoError(t, mapReplicationError(nil, ""))

	// RPC timeout covers the server's barrier wait.
	require.Equal(t, defaultRPCTimeout, replicatedStartRPCTimeout(&ReplicationOptions{}))
	require.Equal(t, 35*time.Second, replicatedStartRPCTimeout(&ReplicationOptions{Timeout: 30 * time.Second}))
}

// ---------------------------------------------------------------- real gRPC round trips

// fakeFrontend is a minimal in-process WorkflowService. Each StartWorkflowExecution attempt is recorded; behavior is
// scripted per attempt.
type fakeFrontend struct {
	oldServer bool // GetSystemInfo without the sync replication capability
	workflowservice.UnimplementedWorkflowServiceServer
	mu        sync.Mutex
	starts    []*workflowservice.StartWorkflowExecutionRequest
	sws       []*workflowservice.SignalWithStartWorkflowExecutionRequest
	sigs      []*workflowservice.SignalWorkflowExecutionRequest
	sigScript func(attempt int) (status string, err error)
	script    func(attempt int) (status string, err error) // status "" = no header
	swScript  func(attempt int) (status string, err error)
}

func (f *fakeFrontend) GetSystemInfo(ctx context.Context, _ *workflowservice.GetSystemInfoRequest) (*workflowservice.GetSystemInfoResponse, error) {
	if !f.oldServer {
		_ = grpc.SetHeader(ctx, metadata.Pairs(replicationCapabilityHeader, "true"))
	}
	return &workflowservice.GetSystemInfoResponse{Capabilities: &workflowservice.GetSystemInfoResponse_Capabilities{}}, nil
}

func (f *fakeFrontend) StartWorkflowExecution(ctx context.Context, req *workflowservice.StartWorkflowExecutionRequest) (*workflowservice.StartWorkflowExecutionResponse, error) {
	f.mu.Lock()
	f.starts = append(f.starts, req)
	attempt := len(f.starts)
	f.mu.Unlock()
	st, err := f.script(attempt)
	if st != "" {
		_ = grpc.SetHeader(ctx, metadata.Pairs(replicationStatusResponseHeader, st))
	}
	if err != nil {
		// Like the real frontend's error interceptor: serviceerror -> gRPC status (else gRPC reports Unknown).
		return nil, serviceerror.ToStatus(err).Err()
	}
	return &workflowservice.StartWorkflowExecutionResponse{RunId: "run-1", Started: true}, nil
}

func (f *fakeFrontend) SignalWithStartWorkflowExecution(ctx context.Context, req *workflowservice.SignalWithStartWorkflowExecutionRequest) (*workflowservice.SignalWithStartWorkflowExecutionResponse, error) {
	f.mu.Lock()
	f.sws = append(f.sws, req)
	attempt := len(f.sws)
	f.mu.Unlock()
	st, err := f.swScript(attempt)
	if st != "" {
		_ = grpc.SetHeader(ctx, metadata.Pairs(replicationStatusResponseHeader, st))
	}
	if err != nil {
		return nil, serviceerror.ToStatus(err).Err()
	}
	return &workflowservice.SignalWithStartWorkflowExecutionResponse{RunId: "run-sws", Started: true}, nil
}

func (f *fakeFrontend) startRequests() []*workflowservice.StartWorkflowExecutionRequest {
	f.mu.Lock()
	defer f.mu.Unlock()
	return append([]*workflowservice.StartWorkflowExecutionRequest(nil), f.starts...)
}

func startFakeFrontend(t *testing.T, f *fakeFrontend) Client {
	return startFakeFrontendWith(t, f)
}

func startFakeFrontendWith(t *testing.T, f workflowservice.WorkflowServiceServer) Client {
	l, err := net.Listen("tcp", "127.0.0.1:0")
	require.NoError(t, err)
	s := grpc.NewServer()
	workflowservice.RegisterWorkflowServiceServer(s, f)
	go func() { _ = s.Serve(l) }()
	t.Cleanup(s.Stop)
	c, err := DialClient(context.Background(), ClientOptions{HostPort: l.Addr().String(), Namespace: "syncrepl"})
	require.NoError(t, err)
	t.Cleanup(c.Close)
	return c
}

func syncStartOptions(id string) StartWorkflowOptions {
	return StartWorkflowOptions{
		ID:          id,
		TaskQueue:   "tq",
		Replication: &ReplicationOptions{OnUnavailable: ReplicationFail, Timeout: time.Second},
	}
}

func TestSyncStart_Confirmed_SendsHeaderAndReadsStatus(t *testing.T) {
	f := &fakeFrontend{script: func(int) (string, error) { return "confirmed", nil }}
	c := startFakeFrontend(t, f)

	run, err := c.ExecuteWorkflow(context.Background(), syncStartOptions("wf-1"), "Wf")
	require.NoError(t, err)
	require.Equal(t, ReplicationConfirmed, GetReplicationStatus(run))
	p, ok := run.(ReplicationStatusProvider)
	require.True(t, ok)
	require.Equal(t, ReplicationConfirmed, p.ReplicationStatus())

	reqs := f.startRequests()
	require.Len(t, reqs, 1)
	opts, err := decodeReplicationHeader(reqs[0].Header)
	require.NoError(t, err)
	require.Equal(t, &ReplicationOptions{OnUnavailable: ReplicationFail, Timeout: time.Second}, opts)

	// FailDispatchAfter is activity-only: setting it on a start must not change the start header.
	o := syncStartOptions("wf-1b")
	o.Replication.FailDispatchAfter = time.Minute
	_, err = c.ExecuteWorkflow(context.Background(), o, "Wf")
	require.NoError(t, err)
	require.NotContains(t, string(f.startRequests()[1].Header.Fields[ReplicationHeaderKey].Data), "failDispatchAfterMs")
}

func TestSyncStart_AsyncFallbackStatus(t *testing.T) {
	f := &fakeFrontend{script: func(int) (string, error) { return "async_fallback", nil }}
	c := startFakeFrontend(t, f)
	o := syncStartOptions("wf-2")
	o.Replication.OnUnavailable = ReplicationAsync
	run, err := c.ExecuteWorkflow(context.Background(), o, "Wf")
	require.NoError(t, err)
	require.Equal(t, ReplicationAsyncFallback, GetReplicationStatus(run))
	opts, err := decodeReplicationHeader(f.startRequests()[0].Header)
	require.NoError(t, err)
	require.Equal(t, ReplicationAsync, opts.OnUnavailable)
}

// The SDK's gRPC retry interceptor retries Unavailable("ReplicationUnconfirmed: ..."). Every attempt must carry the
// SAME request id so the server's dedupe re-runs the barrier for the same run instead of creating a new one.
func TestSyncStart_UnconfirmedRetriesKeepRequestID(t *testing.T) {
	f := &fakeFrontend{script: func(attempt int) (string, error) {
		if attempt <= 2 {
			return "", serviceerror.NewUnavailable("ReplicationUnconfirmed: passive did not confirm in 1s")
		}
		return "confirmed", nil
	}}
	c := startFakeFrontend(t, f)
	run, err := c.ExecuteWorkflow(context.Background(), syncStartOptions("wf-3"), "Wf")
	require.NoError(t, err)
	require.Equal(t, ReplicationConfirmed, GetReplicationStatus(run))

	reqs := f.startRequests()
	require.Len(t, reqs, 3)
	require.NotEmpty(t, reqs[0].RequestId)
	for _, r := range reqs {
		require.Equal(t, reqs[0].RequestId, r.RequestId)
		require.Equal(t, "wf-3", r.WorkflowId)
		require.Contains(t, r.Header.GetFields(), ReplicationHeaderKey)
	}
}

func TestSyncStart_PersistentlyUnconfirmed_SurfacesUnknownOutcome(t *testing.T) {
	f := &fakeFrontend{script: func(int) (string, error) {
		return "", serviceerror.NewUnavailable("ReplicationUnconfirmed: passive did not confirm")
	}}
	c := startFakeFrontend(t, f)
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()
	_, err := c.ExecuteWorkflow(ctx, syncStartOptions("wf-4"), "Wf")
	var ce *ReplicationUnconfirmedError
	require.ErrorAs(t, err, &ce, "got %T: %v", err, err)
	var ue *ReplicationUnavailableError
	require.False(t, errors.As(err, &ue), "unknown outcome must never look like a definitive rejection")

	reqs := f.startRequests()
	require.GreaterOrEqual(t, len(reqs), 2)
	for _, r := range reqs {
		require.Equal(t, reqs[0].RequestId, r.RequestId)
	}
}

func TestSyncStart_PreCommitRejection_NotRetried(t *testing.T) {
	f := &fakeFrontend{script: func(int) (string, error) {
		return "", serviceerror.NewFailedPrecondition("ReplicationUnavailable: passive cluster B is degraded")
	}}
	c := startFakeFrontend(t, f)
	_, err := c.ExecuteWorkflow(context.Background(), syncStartOptions("wf-5"), "Wf")
	var ue *ReplicationUnavailableError
	require.ErrorAs(t, err, &ue)
	var fp *serviceerror.FailedPrecondition
	require.ErrorAs(t, err, &fp, "underlying service error stays reachable")
	require.Len(t, f.startRequests(), 1, "FailedPrecondition is not retried")
}

func TestSyncStart_CallerRequestIDUsed(t *testing.T) {
	f := &fakeFrontend{script: func(int) (string, error) { return "confirmed", nil }}
	c := startFakeFrontend(t, f)
	o := syncStartOptions("wf-6")
	o.RequestID = "biz-req-42"
	_, err := c.ExecuteWorkflow(context.Background(), o, "Wf")
	require.NoError(t, err)
	_, err = c.ExecuteWorkflow(context.Background(), o, "Wf") // app-level retry
	require.NoError(t, err)
	reqs := f.startRequests()
	require.Len(t, reqs, 2)
	require.Equal(t, "biz-req-42", reqs[0].RequestId)
	require.Equal(t, "biz-req-42", reqs[1].RequestId)
}

func TestSyncStart_NotRequested_NoHeaderNoStatus(t *testing.T) {
	f := &fakeFrontend{script: func(int) (string, error) { return "confirmed", nil }} // server status ignored
	c := startFakeFrontend(t, f)
	run, err := c.ExecuteWorkflow(context.Background(), StartWorkflowOptions{ID: "wf-7", TaskQueue: "tq"}, "Wf")
	require.NoError(t, err)
	require.Equal(t, ReplicationStatusNone, GetReplicationStatus(run))
	require.NotContains(t, f.startRequests()[0].Header.GetFields(), ReplicationHeaderKey)
}

func TestSyncStart_ServerWithoutSupport_StatusNone(t *testing.T) {
	f := &fakeFrontend{script: func(int) (string, error) { return "", nil }} // old server: no status header
	c := startFakeFrontend(t, f)
	run, err := c.ExecuteWorkflow(context.Background(), syncStartOptions("wf-8"), "Wf")
	require.NoError(t, err)
	require.Equal(t, ReplicationStatusNone, GetReplicationStatus(run), "no status = not replicated")
}

func TestSyncStart_RejectsEagerStartCombination(t *testing.T) {
	f := &fakeFrontend{script: func(int) (string, error) { return "confirmed", nil }}
	c := startFakeFrontend(t, f)
	o := syncStartOptions("wf-9")
	o.EnableEagerStart = true
	_, err := c.ExecuteWorkflow(context.Background(), o, "Wf")
	require.ErrorContains(t, err, "EnableEagerStart")
	require.Empty(t, f.startRequests())
}

func TestSyncStart_InvalidOptions(t *testing.T) {
	f := &fakeFrontend{script: func(int) (string, error) { return "confirmed", nil }}
	c := startFakeFrontend(t, f)
	o := syncStartOptions("wf-10")
	o.Replication.Timeout = -time.Second
	_, err := c.ExecuteWorkflow(context.Background(), o, "Wf")
	require.Error(t, err)
	require.Empty(t, f.startRequests())
}

func TestSyncSignalWithStart_HeaderStatusAndErrors(t *testing.T) {
	f := &fakeFrontend{swScript: func(attempt int) (string, error) {
		if attempt == 1 {
			return "", serviceerror.NewUnavailable("ReplicationUnconfirmed: retry me")
		}
		return "confirmed", nil
	}}
	c := startFakeFrontend(t, f)
	o := syncStartOptions("wf-sws")
	o.RequestID = "sws-req"
	run, err := c.SignalWithStartWorkflow(context.Background(), "wf-sws", "sig", "arg", o, "Wf")
	require.NoError(t, err)
	require.Equal(t, ReplicationConfirmed, GetReplicationStatus(run))
	f.mu.Lock()
	defer f.mu.Unlock()
	require.Len(t, f.sws, 2)
	for _, r := range f.sws {
		require.Equal(t, "sws-req", r.RequestId)
		require.Contains(t, r.Header.GetFields(), ReplicationHeaderKey)
	}
}

// The server may hold a replicated start's response while it waits for the passive. If the caller's deadline fires
// first, the start may already be committed: the SDK must report UNKNOWN (Unconfirmed), never a plain failure.
func TestSyncStart_CallerDeadlineDuringServerHold_IsUnknownOutcome(t *testing.T) {
	f := &fakeFrontend{script: func(int) (string, error) {
		time.Sleep(3 * time.Second)
		return "confirmed", nil
	}}
	c := startFakeFrontend(t, f)
	ctx, cancel := context.WithTimeout(context.Background(), 1*time.Second)
	defer cancel()
	_, err := c.ExecuteWorkflow(ctx, syncStartOptions("wf-hold"), "Wf")
	var ce *ReplicationUnconfirmedError
	require.ErrorAs(t, err, &ce, "got %T: %v", err, err)
}
