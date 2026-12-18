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
	updatepb "go.temporal.io/api/update/v1"
	"go.temporal.io/api/workflowservice/v1"
	"go.temporal.io/sdk/converter"
	"google.golang.org/grpc"
)

// fakePollFrontend answers PollWorkflowExecutionUpdate from a script (attempt numbers start at 1).
type fakePollFrontend struct {
	fakeFrontend
	pmu     sync.Mutex
	polls   int
	pScript func(attempt int) (*workflowservice.PollWorkflowExecutionUpdateResponse, error)
}

func (f *fakePollFrontend) PollWorkflowExecutionUpdate(ctx context.Context, req *workflowservice.PollWorkflowExecutionUpdateRequest) (*workflowservice.PollWorkflowExecutionUpdateResponse, error) {
	f.pmu.Lock()
	f.polls++
	attempt := f.polls
	f.pmu.Unlock()
	resp, err := f.pScript(attempt)
	if err != nil {
		return nil, serviceerror.ToStatus(err).Err() // what a real frontend sends on the wire
	}
	return resp, nil
}

func (f *fakePollFrontend) pollCount() int {
	f.pmu.Lock()
	defer f.pmu.Unlock()
	return f.polls
}

func startFakePollFrontend(t *testing.T, f *fakePollFrontend) Client {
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

func pollHandle(c Client, updateID string) WorkflowUpdateHandle {
	return c.GetWorkflowUpdateHandle(GetWorkflowUpdateHandleOptions{WorkflowID: "wf", UpdateID: updateID})
}

func unconfirmedPoll(hold time.Duration) func(int) (*workflowservice.PollWorkflowExecutionUpdateResponse, error) {
	return func(int) (*workflowservice.PollWorkflowExecutionUpdateResponse, error) {
		time.Sleep(hold) // the server holds each poll for the update's barrier timeout
		return nil, serviceerror.NewUnavailable("ReplicationUnconfirmed: the update outcome is not yet confirmed by the passive")
	}
}

// INV-UPD-2: handle.Get on a replicated update whose outcome stays held (partition) used to retry the
// Unconfirmed answer until the caller's deadline and return a bare WorkflowUpdateServiceTimeoutOrCanceledError.
// It must surface ReplicationUnconfirmedError (outcome unknown; retry with the same update id), with the
// usual timeout error still reachable through Unwrap.
func TestSyncUpdatePoll_DeadlineDuringUnconfirmedRetry_IsUnconfirmed(t *testing.T) {
	f := &fakePollFrontend{pScript: unconfirmedPoll(300 * time.Millisecond)}
	c := startFakePollFrontend(t, f)
	ctx, cancel := context.WithTimeout(context.Background(), 1200*time.Millisecond)
	defer cancel()
	var v string
	err := pollHandle(c, "u-held").Get(ctx, &v)
	var unconfirmed *ReplicationUnconfirmedError
	require.ErrorAs(t, err, &unconfirmed, "got %T %v", err, err)
	var timeout *WorkflowUpdateServiceTimeoutOrCanceledError
	require.ErrorAs(t, err, &timeout, "the usual update timeout error stays reachable")
	var unavailable *ReplicationUnavailableError
	require.False(t, errors.As(err, &unavailable), "unknown outcome must never look like a definitive rejection")
	require.GreaterOrEqual(t, f.pollCount(), 2, "Unconfirmed is still retried until the deadline")
}

// A poll deadline with NO unconfirmed answer (the outcome simply is not there yet) keeps the usual timeout error.
func TestSyncUpdatePoll_DeadlineWithoutUnconfirmed_KeepsTimeoutError(t *testing.T) {
	f := &fakePollFrontend{pScript: func(int) (*workflowservice.PollWorkflowExecutionUpdateResponse, error) {
		time.Sleep(2 * time.Second)
		return &workflowservice.PollWorkflowExecutionUpdateResponse{}, nil
	}}
	c := startFakePollFrontend(t, f)
	ctx, cancel := context.WithTimeout(context.Background(), 300*time.Millisecond)
	defer cancel()
	var v string
	err := pollHandle(c, "u-slow").Get(ctx, &v)
	var timeout *WorkflowUpdateServiceTimeoutOrCanceledError
	require.ErrorAs(t, err, &timeout, "got %T %v", err, err)
	var unconfirmed *ReplicationUnconfirmedError
	require.False(t, errors.As(err, &unconfirmed))
}

// Unconfirmed answers are retried, so once the passive confirms (heal) the poll returns the outcome normally.
func TestSyncUpdatePoll_UnconfirmedThenOutcome_ReturnsResult(t *testing.T) {
	p, err := converter.GetDefaultDataConverter().ToPayloads("done")
	require.NoError(t, err)
	f := &fakePollFrontend{pScript: func(attempt int) (*workflowservice.PollWorkflowExecutionUpdateResponse, error) {
		if attempt < 3 {
			return nil, serviceerror.NewUnavailable("ReplicationUnconfirmed: not yet confirmed")
		}
		return &workflowservice.PollWorkflowExecutionUpdateResponse{
			Outcome: &updatepb.Outcome{Value: &updatepb.Outcome_Success{Success: p}},
		}, nil
	}}
	c := startFakePollFrontend(t, f)
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	var v string
	require.NoError(t, pollHandle(c, "u-heal").Get(ctx, &v))
	require.Equal(t, "done", v)
	require.GreaterOrEqual(t, f.pollCount(), 3)
}

// A definitive replication rejection on the poll is typed, not left as a raw gRPC error.
func TestSyncUpdatePoll_UnavailableIsTyped(t *testing.T) {
	f := &fakePollFrontend{pScript: func(int) (*workflowservice.PollWorkflowExecutionUpdateResponse, error) {
		return nil, serviceerror.NewFailedPrecondition("ReplicationUnavailable: passive replica is degraded")
	}}
	c := startFakePollFrontend(t, f)
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	var v string
	err := pollHandle(c, "u-rej").Get(ctx, &v)
	var unavailable *ReplicationUnavailableError
	require.ErrorAs(t, err, &unavailable, "got %T %v", err, err)
}
