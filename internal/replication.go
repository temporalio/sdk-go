package internal

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"time"

	commonpb "go.temporal.io/api/common/v1"
	enumspb "go.temporal.io/api/enums/v1"
	"go.temporal.io/api/serviceerror"
	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/metadata"

	"go.temporal.io/sdk/converter"
)

// Synchronous ("sync + hold") cross-cluster replication.
//
// PROTOTYPE TRANSPORT: until first-class API fields exist, options travel in the
// reserved Temporal header key ReplicationHeaderKey as a json/plain payload, the
// server reports the start outcome in the gRPC response header
// replicationStatusResponseHeader, and failures are recognized by status code +
// message prefix. See ~/projects/syncrepl/CONTRACT.md.

const (
	// ReplicationHeaderKey is the reserved Temporal header key carrying ReplicationOptions to the server.
	//
	// Exposed as: [go.temporal.io/sdk/client.ReplicationHeaderKey]
	ReplicationHeaderKey = "__temporal_replication"

	// ReplicationBarrierActivityName is the SDK-internal no-op activity used by AwaitReplicated. Workers register it
	// automatically (unless LocalActivityWorkerOnly is set).
	//
	// Exposed as: [go.temporal.io/sdk/workflow.ReplicationBarrierActivityName]
	ReplicationBarrierActivityName = "__temporal_replication_barrier"

	// ReplicationUnavailableFailureType is the ApplicationFailure type the server uses when it fails a replicated
	// activity (or the AwaitReplicated barrier) because the passive cluster could not confirm it and the caller chose
	// ReplicationFail.
	//
	// Exposed as: [go.temporal.io/sdk/temporal.ReplicationUnavailableFailureType]
	ReplicationUnavailableFailureType = "ReplicationUnavailable"

	replicationStatusResponseHeader = "temporal-replication-status"
	replicationUnavailablePrefix    = "ReplicationUnavailable:"
	replicationUnconfirmedPrefix    = "ReplicationUnconfirmed:"
	replicationRPCTimeoutMargin     = 5 * time.Second
	defaultServerReplicationTimeout = 2 * time.Second // server default barrier timeout (history.syncReplicationDefaultTimeout)
)

// ReplicationOnUnavailable selects what the server does when the passive cluster cannot confirm a replicated write
// (it is marked degraded by the control plane, or does not confirm before the deadline).
//
// Exposed as: [go.temporal.io/sdk/client.ReplicationOnUnavailable], [go.temporal.io/sdk/workflow.ReplicationOnUnavailable]
type ReplicationOnUnavailable int

const (
	// ReplicationFail keeps the guarantee: the call fails instead of silently becoming asynchronous.
	//   - Start rejected before commit (passive known degraded): ReplicationUnavailableError — definitely not started,
	//     PROVIDED no earlier attempt with the same request id had an unknown outcome.
	//   - Start committed but not confirmed in time: ReplicationUnconfirmedError — outcome UNKNOWN (the run exists on
	//     the active cluster and is held; it runs only once the passive has it). Retry with the same workflow ID and
	//     request ID, or describe the workflow, to resolve.
	//   - Activity whose dispatch cannot be confirmed: the activity fails with an ApplicationError of type
	//     ReplicationUnavailableFailureType (recorded in history, so replay is deterministic).
	//
	// Exposed as: [go.temporal.io/sdk/client.ReplicationFail], [go.temporal.io/sdk/workflow.ReplicationFail]
	ReplicationFail ReplicationOnUnavailable = iota
	// ReplicationAsync degrades to ordinary asynchronous replication instead of failing. The outcome is reported
	// (ReplicationAsyncFallback for starts); work accepted this way can be lost by a forced failover.
	//
	// Exposed as: [go.temporal.io/sdk/client.ReplicationAsync], [go.temporal.io/sdk/workflow.ReplicationAsync]
	ReplicationAsync
)

func (o ReplicationOnUnavailable) String() string {
	switch o {
	case ReplicationFail:
		return "fail"
	case ReplicationAsync:
		return "async"
	default:
		return fmt.Sprintf("ReplicationOnUnavailable(%d)", int(o))
	}
}

// ReplicationOptions requests synchronous ("sync + hold") replication of a write to the namespace's passive cluster.
//
// When set, the server commits the write locally as usual but holds every externally visible consumer of it — the
// client response, and the dispatch of the tasks it creates — until the passive cluster confirms it holds the write.
// Consequences:
//   - A confirmed start survives the loss of either cluster (RPO 0 for that start).
//   - For activities: the activity task is not dispatched until its scheduling is on the passive, and the workflow
//     does not observe the activity's result until the result is on the passive. A failover therefore looks to the
//     workflow exactly like a worker crash: activities remain AT-LEAST-ONCE (use idempotency keys) but a failover
//     can no longer "forget" and re-issue a scheduled activity.
//   - Each replicated write costs roughly one cross-cluster round trip plus a commit on the passive.
//
// Requires a server with sync replication enabled for the namespace; servers that do not understand the option
// ignore it (start status is then ReplicationStatusNone — treat that as NOT replicated).
//
// Exposed as: [go.temporal.io/sdk/client.ReplicationOptions], [go.temporal.io/sdk/workflow.ReplicationOptions]
type ReplicationOptions struct {
	// OnUnavailable selects fail vs. fall back to async. Default: ReplicationFail.
	OnUnavailable ReplicationOnUnavailable
	// Timeout bounds how long the server waits for the passive to confirm. Zero uses the server default.
	Timeout time.Duration
}

// ReplicationStatus reports how a replicated start was acknowledged.
//
// Exposed as: [go.temporal.io/sdk/client.ReplicationStatus]
type ReplicationStatus int

const (
	// ReplicationStatusNone - no replication status was reported (replication not requested, server does not support
	// it, or the run was returned via an already-started path). Treat as NOT synchronously replicated.
	//
	// Exposed as: [go.temporal.io/sdk/client.ReplicationStatusNone]
	ReplicationStatusNone ReplicationStatus = iota
	// ReplicationConfirmed - the passive cluster confirmed the start; it survives the loss of either cluster.
	//
	// Exposed as: [go.temporal.io/sdk/client.ReplicationConfirmed]
	ReplicationConfirmed
	// ReplicationAsyncFallback - started, but only asynchronously replicated (ReplicationAsync was requested and the
	// passive was unavailable). A forced failover may lose it.
	//
	// Exposed as: [go.temporal.io/sdk/client.ReplicationAsyncFallback]
	ReplicationAsyncFallback
)

func (s ReplicationStatus) String() string {
	switch s {
	case ReplicationStatusNone:
		return "None"
	case ReplicationConfirmed:
		return "Confirmed"
	case ReplicationAsyncFallback:
		return "AsyncFallback"
	default:
		return fmt.Sprintf("ReplicationStatus(%d)", int(s))
	}
}

// ReplicationStatusProvider is implemented by WorkflowRun values returned from ExecuteWorkflow and
// SignalWithStartWorkflow.
//
// Exposed as: [go.temporal.io/sdk/client.ReplicationStatusProvider]
type ReplicationStatusProvider interface {
	ReplicationStatus() ReplicationStatus
}

// GetReplicationStatus returns the replication status of a run, or ReplicationStatusNone if the run does not carry
// one.
//
// Exposed as: [go.temporal.io/sdk/client.GetReplicationStatus]
func GetReplicationStatus(run WorkflowRun) ReplicationStatus {
	if p, ok := run.(ReplicationStatusProvider); ok {
		return p.ReplicationStatus()
	}
	return ReplicationStatusNone
}

// ReplicationUnavailableError means the server refused the write BEFORE committing it because the passive cluster is
// known to be unavailable and ReplicationFail was requested. Nothing was written by this attempt. It is a definitive
// "not started" only if the caller had no earlier attempt (same request id) with an unknown outcome; otherwise that
// earlier attempt may still exist on the other cluster.
//
// Also returned by workflow.AwaitReplicated when the barrier could not be confirmed.
//
// Exposed as: [go.temporal.io/sdk/temporal.ReplicationUnavailableError]
type ReplicationUnavailableError struct {
	msg   string
	cause error
}

func (e *ReplicationUnavailableError) Error() string { return e.msg }

// Unwrap returns the underlying service or activity error.
func (e *ReplicationUnavailableError) Unwrap() error { return e.cause }

// ReplicationUnconfirmedError means the write WAS committed on the active cluster but the passive did not confirm it
// before the deadline (ReplicationFail). The outcome is UNKNOWN: the write is held (nothing runs) until the passive
// has it, after which it proceeds; if a forced failover happens first it is discarded. Resolve by retrying with the
// same workflow ID and request ID (StartWorkflowOptions.RequestID) or by describing the workflow. Never treat this
// error as "not started".
//
// Exposed as: [go.temporal.io/sdk/temporal.ReplicationUnconfirmedError]
type ReplicationUnconfirmedError struct {
	msg   string
	cause error
}

func (e *ReplicationUnconfirmedError) Error() string { return e.msg }

// Unwrap returns the underlying service error.
func (e *ReplicationUnconfirmedError) Unwrap() error { return e.cause }

// ---------------------------------------------------------------- header encoding

type replicationHeaderPayload struct {
	Mode          string `json:"mode"`
	OnUnavailable string `json:"onUnavailable"`
	TimeoutMs     int64  `json:"timeoutMs"`
}

func validateReplicationOptions(opts *ReplicationOptions) error {
	if opts == nil {
		return nil
	}
	if opts.Timeout < 0 {
		return errors.New("ReplicationOptions.Timeout must not be negative")
	}
	if opts.OnUnavailable != ReplicationFail && opts.OnUnavailable != ReplicationAsync {
		return fmt.Errorf("invalid ReplicationOptions.OnUnavailable: %v", opts.OnUnavailable)
	}
	return nil
}

func encodeReplicationPayload(opts *ReplicationOptions) (*commonpb.Payload, error) {
	return converter.GetDefaultDataConverter().ToPayload(replicationHeaderPayload{
		Mode:          "sync",
		OnUnavailable: opts.OnUnavailable.String(),
		TimeoutMs:     opts.Timeout.Milliseconds(),
	})
}

// withReplicationHeader returns a header carrying opts, copying the field map so shared maps are never mutated.
// A nil opts returns h unchanged.
func withReplicationHeader(h *commonpb.Header, opts *ReplicationOptions) (*commonpb.Header, error) {
	if opts == nil {
		return h, nil
	}
	if err := validateReplicationOptions(opts); err != nil {
		return nil, err
	}
	p, err := encodeReplicationPayload(opts)
	if err != nil {
		return nil, fmt.Errorf("encoding replication header: %w", err)
	}
	fields := make(map[string]*commonpb.Payload, len(h.GetFields())+1)
	for k, v := range h.GetFields() {
		fields[k] = v
	}
	fields[ReplicationHeaderKey] = p
	return &commonpb.Header{Fields: fields}, nil
}

// decodeReplicationHeader extracts ReplicationOptions from a header (nil if absent).
func decodeReplicationHeader(h *commonpb.Header) (*ReplicationOptions, error) {
	p, ok := h.GetFields()[ReplicationHeaderKey]
	if !ok || p == nil {
		return nil, nil
	}
	var v replicationHeaderPayload
	if err := converter.GetDefaultDataConverter().FromPayload(p, &v); err != nil {
		return nil, err
	}
	if v.Mode != "sync" {
		return nil, fmt.Errorf("unknown replication mode %q", v.Mode)
	}
	opts := &ReplicationOptions{Timeout: time.Duration(v.TimeoutMs) * time.Millisecond}
	switch v.OnUnavailable {
	case "fail":
		opts.OnUnavailable = ReplicationFail
	case "async":
		opts.OnUnavailable = ReplicationAsync
	default:
		return nil, fmt.Errorf("unknown onUnavailable %q", v.OnUnavailable)
	}
	return opts, nil
}

// ---------------------------------------------------------------- response / errors

func parseReplicationStatus(md metadata.MD) ReplicationStatus {
	vals := md.Get(replicationStatusResponseHeader)
	if len(vals) == 0 {
		return ReplicationStatusNone
	}
	switch strings.ToLower(strings.TrimSpace(vals[len(vals)-1])) {
	case "confirmed":
		return ReplicationConfirmed
	case "async_fallback":
		return ReplicationAsyncFallback
	default:
		return ReplicationStatusNone
	}
}

// mapReplicationError converts server replication failures of a REPLICATED start into typed SDK errors.
//
// A client-side deadline or cancellation is also mapped to ReplicationUnconfirmedError: the start may have been
// committed (and may be held waiting for the passive), so its outcome is unknown and it must never be treated as
// "not started".
func mapReplicationError(err error) error {
	if err == nil {
		return nil
	}
	st := serviceerror.ToStatus(err)
	switch {
	case st.Code() == codes.FailedPrecondition && strings.Contains(st.Message(), replicationUnavailablePrefix):
		return &ReplicationUnavailableError{msg: st.Message(), cause: err}
	case st.Code() == codes.Unavailable && strings.Contains(st.Message(), replicationUnconfirmedPrefix):
		return &ReplicationUnconfirmedError{msg: st.Message(), cause: err}
	case st.Code() == codes.DeadlineExceeded || st.Code() == codes.Canceled ||
		errors.Is(err, context.DeadlineExceeded) || errors.Is(err, context.Canceled):
		return &ReplicationUnconfirmedError{
			msg:   replicationUnconfirmedPrefix + " call ended before the start was confirmed; outcome unknown: " + err.Error(),
			cause: err,
		}
	}
	return err
}

// replicationCallTracker captures the gRPC response header (start replication status) of a replicated start.
type replicationCallTracker struct {
	header metadata.MD
}

func (t *replicationCallTracker) callOptions() []grpc.CallOption {
	return []grpc.CallOption{grpc.Header(&t.header)}
}

// replicatedStartRPCTimeout: the server may legitimately hold the response for up to the barrier timeout, so the
// per-call timeout must cover it (the caller's own deadline still caps it).
func replicatedStartRPCTimeout(opts *ReplicationOptions) time.Duration {
	barrier := opts.Timeout
	if barrier == 0 {
		barrier = defaultServerReplicationTimeout
	}
	if t := barrier + replicationRPCTimeoutMargin; t > defaultRPCTimeout {
		return t
	}
	return defaultRPCTimeout
}

// ---------------------------------------------------------------- workflow side

type replicationContextKey struct{}

// WithReplication returns a context whose activities and child workflows are synchronously replicated with opts,
// unless they set ActivityOptions.Replication / ChildWorkflowOptions.Replication explicitly (explicit wins). Local
// activities are not affected (they cannot be held before dispatch; see LocalActivityOptions.Replication).
//
// Exposed as: [go.temporal.io/sdk/workflow.WithReplication]
func WithReplication(ctx Context, opts ReplicationOptions) Context {
	o := opts
	return WithValue(ctx, replicationContextKey{}, &o)
}

// GetReplication returns the context default set by WithReplication, or nil.
//
// Exposed as: [go.temporal.io/sdk/workflow.GetReplication]
func GetReplication(ctx Context) *ReplicationOptions {
	if v, ok := ctx.Value(replicationContextKey{}).(*ReplicationOptions); ok && v != nil {
		o := *v
		return &o
	}
	return nil
}

// resolveReplication: explicit option wins, else the context default.
func resolveReplication(ctx Context, explicit *ReplicationOptions) *ReplicationOptions {
	if explicit != nil {
		return explicit
	}
	return GetReplication(ctx)
}

// AwaitReplicated blocks until everything this workflow has done so far is held by the passive cluster, so it
// survives the loss of either cluster. It schedules the SDK-internal no-op activity ReplicationBarrierActivityName on
// the workflow's own task queue with opts; the server holds the barrier's result until the passive confirms it, and a
// confirmed result implies every earlier transition of the run is confirmed too.
//
// Returns nil once confirmed (or once the server fell back to async under ReplicationAsync — not distinguishable
// here), *ReplicationUnavailableError if the server could not confirm under ReplicationFail, or the activity/
// cancellation error otherwise. The outcome is recorded in history, so replay is deterministic.
//
// What it does NOT cover: commands issued AFTER the barrier. To make a later side effect safe from failover
// re-issue, set ActivityOptions.Replication on that activity (or use WithReplication).
//
// Requires a worker polling activities on the workflow's task queue (the default worker does; LocalActivityWorkerOnly
// workers do not).
//
// Exposed as: [go.temporal.io/sdk/workflow.AwaitReplicated]
func AwaitReplicated(ctx Context, opts ReplicationOptions) error {
	if err := validateReplicationOptions(&opts); err != nil {
		return err
	}
	stc := opts.Timeout + time.Minute
	actCtx := WithActivityOptions(ctx, ActivityOptions{
		TaskQueue:           "", // workflow's own task queue
		StartToCloseTimeout: stc,
		// The server releases or fails the barrier by its deadline (opts.Timeout), so a barrier still not picked up a
		// minute later means no activity worker polls this task queue (e.g. only LocalActivityWorkerOnly workers).
		// Without this the workflow would hang silently.
		ScheduleToStartTimeout: stc,
		Replication:            &opts,
		Summary:                "await replicated",
	})
	err := ExecuteActivity(actCtx, ReplicationBarrierActivityName).Get(ctx, nil)
	if err == nil {
		return nil
	}
	var appErr *ApplicationError
	if errors.As(err, &appErr) && appErr.Type() == ReplicationUnavailableFailureType {
		return &ReplicationUnavailableError{msg: "ReplicationUnavailable: replication barrier not confirmed: " + appErr.Error(), cause: err}
	}
	var toErr *TimeoutError
	if errors.As(err, &toErr) && toErr.TimeoutType() == enumspb.TIMEOUT_TYPE_SCHEDULE_TO_START {
		return fmt.Errorf("AwaitReplicated: the replication barrier activity (%s) was never picked up: it runs on the "+
			"workflow's own task queue and needs a worker polling activities there (LocalActivityWorkerOnly workers "+
			"do not): %w", ReplicationBarrierActivityName, err)
	}
	return err
}

// replicationBarrierActivity is the no-op body of the AwaitReplicated barrier.
func replicationBarrierActivity(context.Context) error { return nil }

// registerReplicationBarrierActivity installs the barrier activity. The name uses the reserved "__temporal_" prefix,
// which the public registration path refuses, so it is inserted directly (idempotent).
func registerReplicationBarrierActivity(r *registry) {
	r.Lock()
	defer r.Unlock()
	if _, ok := r.activityFuncMap[ReplicationBarrierActivityName]; ok {
		return
	}
	r.activityFuncMap[ReplicationBarrierActivityName] = &activityExecutor{
		name: ReplicationBarrierActivityName,
		fn:   replicationBarrierActivity,
	}
}

var errReplicationOnLocalActivity = errors.New(
	"replication is not supported for local activities: a local activity runs inside the workflow task, so its side " +
		"effect happens before the server records anything and cannot be held; use a regular activity with " +
		"ActivityOptions.Replication, or call workflow.AwaitReplicated after the local activity to protect its result")

func copyReplicationOptions(o *ReplicationOptions) *ReplicationOptions {
	if o == nil {
		return nil
	}
	c := *o
	return &c
}
