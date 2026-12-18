package internal

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
	"go.temporal.io/api/serviceerror"
	"go.temporal.io/api/workflowservice/v1"
	"google.golang.org/grpc"
	"google.golang.org/grpc/metadata"
)

// signalFrontend wraps fakeFrontend with a SignalWorkflowExecution handler.
type signalFrontend struct{ *fakeFrontend }

func (f signalFrontend) SignalWorkflowExecution(ctx context.Context, req *workflowservice.SignalWorkflowExecutionRequest) (*workflowservice.SignalWorkflowExecutionResponse, error) {
	f.mu.Lock()
	f.sigs = append(f.sigs, req)
	attempt := len(f.sigs)
	f.mu.Unlock()
	st, err := f.sigScript(attempt)
	if st != "" {
		_ = grpc.SetHeader(ctx, metadata.Pairs(replicationStatusResponseHeader, st))
	}
	if err != nil {
		return nil, serviceerror.ToStatus(err).Err()
	}
	return &workflowservice.SignalWorkflowExecutionResponse{}, nil
}

func (f *fakeFrontend) signalRequests() []*workflowservice.SignalWorkflowExecutionRequest {
	f.mu.Lock()
	defer f.mu.Unlock()
	return append([]*workflowservice.SignalWorkflowExecutionRequest(nil), f.sigs...)
}

func startSignalFrontend(t *testing.T, f *fakeFrontend) Client {
	return startFakeFrontendWith(t, signalFrontend{f})
}

func replSignalOpts(id string) SignalWorkflowOptions {
	return SignalWorkflowOptions{
		WorkflowID: id, SignalName: "sig", Arg: "payload",
		Replication: &ReplicationOptions{OnUnavailable: ReplicationFail, Timeout: time.Second},
	}
}

func TestSyncSignal_Confirmed_HeaderAndStatus(t *testing.T) {
	f := &fakeFrontend{sigScript: func(int) (string, error) { return "confirmed", nil }}
	c := startSignalFrontend(t, f)
	st, err := SignalWorkflowWithReplication(context.Background(), c, replSignalOpts("wf-s1"))
	require.NoError(t, err)
	require.Equal(t, ReplicationConfirmed, st)
	reqs := f.signalRequests()
	require.Len(t, reqs, 1)
	require.NotEmpty(t, reqs[0].RequestId)
	require.Equal(t, "wf-s1", reqs[0].WorkflowExecution.WorkflowId)
	p := reqs[0].Header.GetFields()[ReplicationHeaderKey]
	require.NotNil(t, p)
	require.JSONEq(t, `{"mode":"sync","onUnavailable":"fail","timeoutMs":1000}`, string(p.Data))
}

func TestSyncSignal_AsyncFallback(t *testing.T) {
	f := &fakeFrontend{sigScript: func(int) (string, error) { return "async_fallback", nil }}
	c := startSignalFrontend(t, f)
	o := replSignalOpts("wf-s2")
	o.Replication.OnUnavailable = ReplicationAsync
	st, err := SignalWorkflowWithReplication(context.Background(), c, o)
	require.NoError(t, err)
	require.Equal(t, ReplicationAsyncFallback, st)
}

func TestSyncSignal_UnconfirmedRetriesKeepRequestID(t *testing.T) {
	f := &fakeFrontend{sigScript: func(attempt int) (string, error) {
		if attempt <= 2 {
			return "", serviceerror.NewUnavailable("ReplicationUnconfirmed: passive did not confirm")
		}
		return "confirmed", nil
	}}
	c := startSignalFrontend(t, f)
	st, err := SignalWorkflowWithReplication(context.Background(), c, replSignalOpts("wf-s3"))
	require.NoError(t, err)
	require.Equal(t, ReplicationConfirmed, st)
	reqs := f.signalRequests()
	require.Len(t, reqs, 3)
	for _, r := range reqs {
		require.Equal(t, reqs[0].RequestId, r.RequestId)
		require.Contains(t, r.Header.GetFields(), ReplicationHeaderKey)
	}
}

func TestSyncSignal_CallerRequestIDUsed(t *testing.T) {
	f := &fakeFrontend{sigScript: func(int) (string, error) { return "confirmed", nil }}
	c := startSignalFrontend(t, f)
	o := replSignalOpts("wf-s4")
	o.RequestID = "biz-sig-1"
	for i := 0; i < 2; i++ {
		_, err := SignalWorkflowWithReplication(context.Background(), c, o)
		require.NoError(t, err)
	}
	reqs := f.signalRequests()
	require.Len(t, reqs, 2)
	require.Equal(t, "biz-sig-1", reqs[0].RequestId)
	require.Equal(t, "biz-sig-1", reqs[1].RequestId)
}

func TestSyncSignal_PersistentlyUnconfirmed_IsUnknownOutcome(t *testing.T) {
	f := &fakeFrontend{sigScript: func(int) (string, error) {
		return "", serviceerror.NewUnavailable("ReplicationUnconfirmed: passive did not confirm")
	}}
	c := startSignalFrontend(t, f)
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()
	st, err := SignalWorkflowWithReplication(ctx, c, replSignalOpts("wf-s5"))
	var ce *ReplicationUnconfirmedError
	require.ErrorAs(t, err, &ce, "got %T: %v", err, err)
	require.Equal(t, ReplicationStatusNone, st)
}

func TestSyncSignal_PreCommitRejection_Unavailable(t *testing.T) {
	f := &fakeFrontend{sigScript: func(int) (string, error) {
		return "", serviceerror.NewFailedPrecondition("ReplicationUnavailable: passive degraded")
	}}
	c := startSignalFrontend(t, f)
	_, err := SignalWorkflowWithReplication(context.Background(), c, replSignalOpts("wf-s6"))
	var ue *ReplicationUnavailableError
	require.ErrorAs(t, err, &ue)
	require.Len(t, f.signalRequests(), 1)
}

func TestSyncSignal_NilReplication_NoHeaderStatusNone(t *testing.T) {
	f := &fakeFrontend{sigScript: func(int) (string, error) { return "confirmed", nil }} // ignored
	c := startSignalFrontend(t, f)
	st, err := SignalWorkflowWithReplication(context.Background(), c, SignalWorkflowOptions{WorkflowID: "wf-s7", SignalName: "sig"})
	require.NoError(t, err)
	require.Equal(t, ReplicationStatusNone, st)
	reqs := f.signalRequests()
	require.Len(t, reqs, 1)
	require.NotContains(t, reqs[0].Header.GetFields(), ReplicationHeaderKey)

	// RequestID without replication: deduping id is honoured, still no header.
	_, err = SignalWorkflowWithReplication(context.Background(), c, SignalWorkflowOptions{WorkflowID: "wf-s7", SignalName: "sig", RequestID: "r1"})
	require.NoError(t, err)
	reqs = f.signalRequests()
	require.Equal(t, "r1", reqs[1].RequestId)
	require.NotContains(t, reqs[1].Header.GetFields(), ReplicationHeaderKey)
}

func TestSyncSignal_InvalidOptions(t *testing.T) {
	f := &fakeFrontend{sigScript: func(int) (string, error) { return "confirmed", nil }}
	c := startSignalFrontend(t, f)
	o := replSignalOpts("wf-s8")
	o.Replication.Timeout = -time.Second
	_, err := SignalWorkflowWithReplication(context.Background(), c, o)
	require.Error(t, err)
	require.Empty(t, f.signalRequests())
	require.False(t, errors.Is(err, context.Canceled))
}

// ---------------------------------------------------------------- workflow side

func TestReplication_SignalExternalCommandCarriesHeaderOnlyWhenSet(t *testing.T) {
	wf := func(ctx Context) error {
		SignalExternalWorkflow(ctx, "target-1", "", "sig", "a") // plain
		rctx := WithReplication(ctx, ReplicationOptions{OnUnavailable: ReplicationAsync, Timeout: 3 * time.Second})
		SignalExternalWorkflow(rctx, "target-2", "", "sig", "b") // replicated
		return nil
	}
	resp, err := processTask(t, "SigWf", wf, replStartedEvents(), 0)
	require.NoError(t, err)
	require.Len(t, resp.Commands, 3)

	plain := resp.Commands[0].GetSignalExternalWorkflowExecutionCommandAttributes()
	require.Equal(t, "target-1", plain.Execution.WorkflowId)
	require.Nil(t, decodeCmdReplication(t, plain.Header))

	repl := resp.Commands[1].GetSignalExternalWorkflowExecutionCommandAttributes()
	require.Equal(t, "target-2", repl.Execution.WorkflowId)
	require.Equal(t, &ReplicationOptions{OnUnavailable: ReplicationAsync, Timeout: 3 * time.Second}, decodeCmdReplication(t, repl.Header))
}

func TestReplication_SignalExternalInvalidOptionsFailFuture(t *testing.T) {
	wf := func(ctx Context) error {
		rctx := WithReplication(ctx, ReplicationOptions{Timeout: -time.Second})
		return SignalExternalWorkflow(rctx, "t", "", "sig", nil).Get(ctx, nil)
	}
	resp, err := processTask(t, "SigBadWf", wf, replStartedEvents(), 0)
	require.NoError(t, err)
	for _, c := range resp.Commands {
		require.Nil(t, c.GetSignalExternalWorkflowExecutionCommandAttributes(), "no signal command for invalid options")
	}
}
