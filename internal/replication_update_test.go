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
	enumspb "go.temporal.io/api/enums/v1"
	"go.temporal.io/api/serviceerror"
	updatepb "go.temporal.io/api/update/v1"
	"go.temporal.io/api/workflowservice/v1"
	"google.golang.org/grpc"
	"google.golang.org/grpc/metadata"

	"go.temporal.io/sdk/converter"
)

// fakeUpdateFrontend extends fakeFrontend with scripted UpdateWorkflowExecution / ExecuteMultiOperation.
type fakeUpdateFrontend struct {
	fakeFrontend
	umu     sync.Mutex
	updates []*workflowservice.UpdateWorkflowExecutionRequest
	multis  []*workflowservice.ExecuteMultiOperationRequest
	uScript func(attempt int) (status string, err error)
}

func completedUpdateResponse(ref *updatepb.UpdateRef, result string) *workflowservice.UpdateWorkflowExecutionResponse {
	p, _ := converter.GetDefaultDataConverter().ToPayloads(result)
	return &workflowservice.UpdateWorkflowExecutionResponse{
		UpdateRef: ref,
		Stage:     enumspb.UPDATE_WORKFLOW_EXECUTION_LIFECYCLE_STAGE_COMPLETED,
		Outcome:   &updatepb.Outcome{Value: &updatepb.Outcome_Success{Success: p}},
	}
}

func (f *fakeUpdateFrontend) UpdateWorkflowExecution(ctx context.Context, req *workflowservice.UpdateWorkflowExecutionRequest) (*workflowservice.UpdateWorkflowExecutionResponse, error) {
	f.umu.Lock()
	f.updates = append(f.updates, req)
	attempt := len(f.updates)
	f.umu.Unlock()
	st, err := f.uScript(attempt)
	if st != "" {
		_ = grpc.SetHeader(ctx, metadata.Pairs(replicationStatusResponseHeader, st))
	}
	if err != nil {
		return nil, serviceerror.ToStatus(err).Err()
	}
	return completedUpdateResponse(&updatepb.UpdateRef{
		WorkflowExecution: &commonpb.WorkflowExecution{WorkflowId: req.GetWorkflowExecution().GetWorkflowId(), RunId: "run-1"},
		UpdateId:          req.GetRequest().GetMeta().GetUpdateId(),
	}, "ok"), nil
}

func (f *fakeUpdateFrontend) ExecuteMultiOperation(ctx context.Context, req *workflowservice.ExecuteMultiOperationRequest) (*workflowservice.ExecuteMultiOperationResponse, error) {
	f.umu.Lock()
	f.multis = append(f.multis, req)
	attempt := len(f.multis)
	f.umu.Unlock()
	st, err := f.uScript(attempt)
	if st != "" {
		_ = grpc.SetHeader(ctx, metadata.Pairs(replicationStatusResponseHeader, st))
	}
	if err != nil {
		return nil, serviceerror.ToStatus(err).Err()
	}
	upd := req.GetOperations()[1].GetUpdateWorkflow()
	return &workflowservice.ExecuteMultiOperationResponse{Responses: []*workflowservice.ExecuteMultiOperationResponse_Response{
		{Response: &workflowservice.ExecuteMultiOperationResponse_Response_StartWorkflow{StartWorkflow: &workflowservice.StartWorkflowExecutionResponse{RunId: "run-1", Started: true}}},
		{Response: &workflowservice.ExecuteMultiOperationResponse_Response_UpdateWorkflow{UpdateWorkflow: completedUpdateResponse(&updatepb.UpdateRef{
			WorkflowExecution: &commonpb.WorkflowExecution{WorkflowId: upd.GetWorkflowExecution().GetWorkflowId(), RunId: "run-1"},
			UpdateId:          upd.GetRequest().GetMeta().GetUpdateId(),
		}, "ok")}},
	}}, nil
}

func startFakeUpdateFrontend(t *testing.T, f *fakeUpdateFrontend) Client {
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

func syncUpdateOptions(updateID string) UpdateWorkflowOptions {
	return UpdateWorkflowOptions{
		WorkflowID: "wf", UpdateID: updateID, UpdateName: "upd", WaitForStage: WorkflowUpdateStageCompleted,
		Replication: &ReplicationOptions{OnUnavailable: ReplicationFail, Timeout: time.Second},
	}
}

func TestSyncUpdate_SendsHeaderInInputAndReadsStatus(t *testing.T) {
	f := &fakeUpdateFrontend{uScript: func(int) (string, error) { return "confirmed", nil }}
	c := startFakeUpdateFrontend(t, f)
	h, err := c.UpdateWorkflow(context.Background(), syncUpdateOptions("u1"))
	require.NoError(t, err)
	require.Equal(t, ReplicationConfirmed, GetUpdateReplicationStatus(h))
	var out string
	require.NoError(t, h.Get(context.Background(), &out))
	require.Equal(t, "ok", out)

	require.Len(t, f.updates, 1)
	opts, err := decodeReplicationHeader(f.updates[0].GetRequest().GetInput().GetHeader())
	require.NoError(t, err)
	require.Equal(t, &ReplicationOptions{OnUnavailable: ReplicationFail, Timeout: time.Second}, opts)

	// Not requested: no header key, no status.
	o := syncUpdateOptions("u2")
	o.Replication = nil
	h, err = c.UpdateWorkflow(context.Background(), o)
	require.NoError(t, err)
	require.Equal(t, ReplicationStatusNone, GetUpdateReplicationStatus(h))
	require.NotContains(t, f.updates[1].GetRequest().GetInput().GetHeader().GetFields(), ReplicationHeaderKey)
}

// ReplicationUnconfirmed is retried by the SDK with the SAME update id (the server dedupes and re-runs the
// confirmation); a persistent one surfaces as ReplicationUnconfirmedError (outcome unknown).
func TestSyncUpdate_UnconfirmedRetriesSameUpdateID(t *testing.T) {
	f := &fakeUpdateFrontend{uScript: func(attempt int) (string, error) {
		if attempt <= 2 {
			return "", serviceerror.NewUnavailable("ReplicationUnconfirmed: passive did not confirm")
		}
		return "confirmed", nil
	}}
	c := startFakeUpdateFrontend(t, f)
	h, err := c.UpdateWorkflow(context.Background(), syncUpdateOptions(""))
	require.NoError(t, err)
	require.Equal(t, ReplicationConfirmed, GetUpdateReplicationStatus(h))
	require.Len(t, f.updates, 3)
	id := f.updates[0].GetRequest().GetMeta().GetUpdateId()
	require.NotEmpty(t, id, "SDK generates the update id once")
	for _, r := range f.updates {
		require.Equal(t, id, r.GetRequest().GetMeta().GetUpdateId())
	}

	f2 := &fakeUpdateFrontend{uScript: func(int) (string, error) {
		return "", serviceerror.NewUnavailable("ReplicationUnconfirmed: passive did not confirm")
	}}
	c2 := startFakeUpdateFrontend(t, f2)
	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
	defer cancel()
	_, err = c2.UpdateWorkflow(ctx, syncUpdateOptions("u-stuck"))
	require.Error(t, err)
	// INV-UPD-1: the documented contract (UpdateWorkflowOptions.Replication, ReplicationOptions.Timeout) is
	// ReplicationUnconfirmedError once the call's deadline runs out after an unconfirmed attempt. The update's usual
	// timeout error stays reachable through Unwrap for callers that match on it.
	var unconfirmed *ReplicationUnconfirmedError
	require.ErrorAs(t, err, &unconfirmed, "got %T %v", err, err)
	var timeout *WorkflowUpdateServiceTimeoutOrCanceledError
	require.ErrorAs(t, err, &timeout, "the usual update timeout error stays reachable")
	require.Contains(t, err.Error(), replicationUnconfirmedPrefix)
	require.GreaterOrEqual(t, len(f2.updates), 2, "Unconfirmed is still retried until the deadline")
}

// INV-UPD-1 (e2e TestUpdate_LostAckRetryDedupes / TestUpdate_UnconfirmedOntoClosedWinnerDropped): every attempt is
// answered Unconfirmed after the server's per-attempt barrier timeout, and the caller's deadline expires while a
// retry is IN FLIGHT (the last attempt ends DeadlineExceeded, not Unconfirmed). Both the ACCEPTED and the COMPLETED
// wait stages must still surface ReplicationUnconfirmedError.
func TestSyncUpdate_DeadlineDuringUnconfirmedRetry_IsUnconfirmed(t *testing.T) {
	for _, stage := range []WorkflowUpdateStage{WorkflowUpdateStageAccepted, WorkflowUpdateStageCompleted} {
		f := &fakeUpdateFrontend{uScript: func(int) (string, error) {
			time.Sleep(400 * time.Millisecond) // the server holds each attempt for its barrier timeout
			return "", serviceerror.NewUnavailable("ReplicationUnconfirmed: passive did not confirm in time")
		}}
		c := startFakeUpdateFrontend(t, f)
		ctx, cancel := context.WithTimeout(context.Background(), 1500*time.Millisecond)
		o := syncUpdateOptions("u-held")
		o.WaitForStage = stage
		_, err := c.UpdateWorkflow(ctx, o)
		cancel()
		var unconfirmed *ReplicationUnconfirmedError
		require.ErrorAs(t, err, &unconfirmed, "stage %v: got %T %v", stage, err, err)
		var unavailable *ReplicationUnavailableError
		require.False(t, errors.As(err, &unavailable), "unknown outcome must never look like a definitive rejection")
		require.GreaterOrEqual(t, len(f.updates), 2)
	}
}

// A deadline with NO unconfirmed attempt (the server never answered) keeps the update's usual timeout error: nothing
// says the update reached a stage.
func TestSyncUpdate_DeadlineWithoutUnconfirmed_KeepsTimeoutError(t *testing.T) {
	f := &fakeUpdateFrontend{uScript: func(int) (string, error) {
		time.Sleep(2 * time.Second)
		return "confirmed", nil
	}}
	c := startFakeUpdateFrontend(t, f)
	ctx, cancel := context.WithTimeout(context.Background(), 300*time.Millisecond)
	defer cancel()
	_, err := c.UpdateWorkflow(ctx, syncUpdateOptions("u-slow"))
	var timeout *WorkflowUpdateServiceTimeoutOrCanceledError
	require.ErrorAs(t, err, &timeout, "got %T %v", err, err)
	var unconfirmed *ReplicationUnconfirmedError
	require.False(t, errors.As(err, &unconfirmed))
}

// Not replicated: a persistent Unavailable is the plain update timeout error, unchanged.
func TestUpdate_NotReplicated_TimeoutUnchanged(t *testing.T) {
	f := &fakeUpdateFrontend{uScript: func(int) (string, error) {
		return "", serviceerror.NewUnavailable("ReplicationUnconfirmed: (a non-replicated call never maps this)")
	}}
	c := startFakeUpdateFrontend(t, f)
	ctx, cancel := context.WithTimeout(context.Background(), 800*time.Millisecond)
	defer cancel()
	o := syncUpdateOptions("u-plain")
	o.Replication = nil
	_, err := c.UpdateWorkflow(ctx, o)
	var timeout *WorkflowUpdateServiceTimeoutOrCanceledError
	require.ErrorAs(t, err, &timeout, "got %T %v", err, err)
	var unconfirmed *ReplicationUnconfirmedError
	require.False(t, errors.As(err, &unconfirmed))
}

// UpdateWithStart (ExecuteMultiOperation) has the same retry loop and the same contract.
func TestSyncUpdateWithStart_DeadlineDuringUnconfirmedRetry_IsUnconfirmed(t *testing.T) {
	f := &fakeUpdateFrontend{uScript: func(int) (string, error) {
		time.Sleep(300 * time.Millisecond)
		return "", serviceerror.NewUnavailable("ReplicationUnconfirmed: passive did not confirm in time")
	}}
	c := startFakeUpdateFrontend(t, f)
	op := c.NewWithStartWorkflowOperation(StartWorkflowOptions{
		ID: "wf", TaskQueue: "tq", WorkflowIDConflictPolicy: enumspb.WORKFLOW_ID_CONFLICT_POLICY_USE_EXISTING,
	}, "Wf")
	ctx, cancel := context.WithTimeout(context.Background(), 1200*time.Millisecond)
	defer cancel()
	_, err := c.UpdateWithStartWorkflow(ctx, UpdateWithStartWorkflowOptions{
		StartWorkflowOperation: op, UpdateOptions: syncUpdateOptions("u-uws"),
	})
	var unconfirmed *ReplicationUnconfirmedError
	require.ErrorAs(t, err, &unconfirmed, "got %T %v", err, err)
	require.GreaterOrEqual(t, len(f.multis), 2)
}

func TestSyncUpdate_PreAdmissionRejection(t *testing.T) {
	f := &fakeUpdateFrontend{uScript: func(int) (string, error) {
		return "", serviceerror.NewFailedPrecondition("ReplicationUnavailable: passive replica is degraded; the update was not admitted")
	}}
	c := startFakeUpdateFrontend(t, f)
	_, err := c.UpdateWorkflow(context.Background(), syncUpdateOptions("u1"))
	var unavailable *ReplicationUnavailableError
	require.ErrorAs(t, err, &unavailable)
	require.Len(t, f.updates, 1, "a pre-admission rejection is not retried")
}

func TestSyncUpdateWithStart_StatusAndHeaders(t *testing.T) {
	f := &fakeUpdateFrontend{uScript: func(int) (string, error) { return "confirmed", nil }}
	c := startFakeUpdateFrontend(t, f)
	op := c.NewWithStartWorkflowOperation(StartWorkflowOptions{
		ID: "wf", TaskQueue: "tq", WorkflowIDConflictPolicy: enumspb.WORKFLOW_ID_CONFLICT_POLICY_USE_EXISTING,
	}, "Wf")
	h, err := c.UpdateWithStartWorkflow(context.Background(), UpdateWithStartWorkflowOptions{
		StartWorkflowOperation: op, UpdateOptions: syncUpdateOptions("u1"),
	})
	require.NoError(t, err)
	require.Equal(t, ReplicationConfirmed, GetUpdateReplicationStatus(h))
	require.Len(t, f.multis, 1)
	upd := f.multis[0].GetOperations()[1].GetUpdateWorkflow()
	require.Contains(t, upd.GetRequest().GetInput().GetHeader().GetFields(), ReplicationHeaderKey)
	require.NotContains(t, f.multis[0].GetOperations()[0].GetStartWorkflow().GetHeader().GetFields(), ReplicationHeaderKey,
		"only the update asked; the server treats either header as both (UPD-7)")
}
