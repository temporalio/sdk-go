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
	replicationBusyPrefix           = "ReplicationBusy:"
	replicationRPCTimeoutMargin     = 5 * time.Second
	defaultServerReplicationTimeout = 2 * time.Second // server default barrier timeout (history.syncReplicationDefaultTimeout)
)

// ReplicationOnUnavailable selects what the server does when the passive cluster cannot confirm a replicated write
// (it is marked degraded by the control plane, or does not confirm before the deadline).
//
// Exposed as: [go.temporal.io/sdk/workflow.ReplicationOnUnavailable], [go.temporal.io/sdk/client.ReplicationOnUnavailable]
type ReplicationOnUnavailable int

const (
	// ReplicationFail keeps the guarantee: the call fails instead of silently becoming asynchronous.
	//   - Start rejected before commit (passive known degraded): ReplicationUnavailableError — definitely not started,
	//     PROVIDED no earlier attempt with the same request id had an unknown outcome.
	//   - Start committed but not confirmed in time: ReplicationUnconfirmedError — outcome UNKNOWN (the run exists on
	//     the active cluster and is held; it runs only once the passive has it). Retry with the same workflow ID and
	//     request ID, or describe the workflow, to resolve.
	//   - Activity whose scheduling cannot be confirmed: by DEFAULT the activity is HELD (not dispatched) until the
	//     passive confirms it, bounded only by the activity's own ScheduleToStart/ScheduleToClose timeouts. Only if
	//     ReplicationOptions.FailDispatchAfter > 0 (opt-in fail-fast) does the server instead fail it, never dispatched,
	//     with an ApplicationError of type ReplicationUnavailableFailureType once it has been unconfirmed that long
	//     (recorded in history, so replay is deterministic).
	//
	// Exposed as: [go.temporal.io/sdk/workflow.ReplicationFail], [go.temporal.io/sdk/client.ReplicationFail]
	ReplicationFail ReplicationOnUnavailable = iota
	// ReplicationAsync degrades to ordinary asynchronous replication instead of failing. The outcome is reported
	// (ReplicationAsyncFallback for starts); work accepted this way can be lost by a forced failover.
	//
	// Exposed as: [go.temporal.io/sdk/workflow.ReplicationAsync], [go.temporal.io/sdk/client.ReplicationAsync]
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
// Exposed as: [go.temporal.io/sdk/workflow.ReplicationOptions], [go.temporal.io/sdk/client.ReplicationOptions]
type ReplicationOptions struct {
	// OnUnavailable selects fail vs. fall back to async. Default: ReplicationFail.
	OnUnavailable ReplicationOnUnavailable
	// Timeout bounds how long the server waits for the passive to confirm ONE attempt. Zero uses the server default
	// (2s).
	//   - Client calls (start, signal, update) with ReplicationFail: when it elapses the server answers
	//     "unconfirmed", and the SDK automatically retries the same request (same request ID, so it dedupes and
	//     re-runs the confirmation). The call therefore returns ReplicationUnconfirmedError only when the call's own
	//     deadline runs out: the context deadline, or for starts and signals at most max(10s, Timeout+5s). Bound the
	//     total wait with the context, not with Timeout.
	//   - Client calls with ReplicationAsync: after Timeout the write is released unconfirmed and the call returns
	//     ReplicationAsyncFallback.
	//   - Activities with ReplicationAsync: how long an unconfirmed activity is held before it is released
	//     asynchronously. With ReplicationFail it only bounds each confirmation attempt; the hold itself is governed
	//     by FailDispatchAfter.
	Timeout time.Duration
	// FailDispatchAfter - OPT-IN fail-fast for replicated activities (and the AwaitReplicated barrier) with
	// ReplicationFail. Ignored for workflow and child-workflow starts.
	//
	// Zero (default): a replicated activity whose scheduling the passive has not yet confirmed is HELD — not
	// dispatched — until confirmation arrives, bounded only by the activity's own ScheduleToStart / ScheduleToClose
	// timeouts (which, if they fire, produce an ordinary activity timeout). The workflow simply waits; no new error
	// to handle. Choose this when correctness matters more than latency and the workflow has nothing better to do.
	//
	// >0: if the scheduling is still unconfirmed this long after the activity was scheduled, the server fails the
	// activity — it is never dispatched — with a non-retryable ApplicationError of type
	// temporal.ReplicationUnavailableFailureType. Choose this when the workflow can do something useful instead
	// (alert, take a fallback path, compensate) and must handle that error explicitly.
	FailDispatchAfter time.Duration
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
	msg       string
	requestID string
	cause     error
}

func (e *ReplicationUnconfirmedError) Error() string { return e.msg }

// RequestID returns the request ID the unconfirmed call was sent with (the generated one when the caller did not set
// StartWorkflowOptions.RequestID / SignalWorkflowOptions.RequestID), so an application-level retry can reuse it and
// dedupe to the same write. Empty for updates (they dedupe by UpdateID) and for errors created without one.
func (e *ReplicationUnconfirmedError) RequestID() string { return e.requestID }

// NewReplicationUnavailableError creates a ReplicationUnavailableError, e.g. to return it from a mocked client in
// tests.
//
// Exposed as: [go.temporal.io/sdk/temporal.NewReplicationUnavailableError]
func NewReplicationUnavailableError(msg string, cause error) *ReplicationUnavailableError {
	return &ReplicationUnavailableError{msg: msg, cause: cause}
}

// NewReplicationUnconfirmedError creates a ReplicationUnconfirmedError, e.g. to return it from a mocked client in
// tests.
//
// Exposed as: [go.temporal.io/sdk/temporal.NewReplicationUnconfirmedError]
func NewReplicationUnconfirmedError(msg, requestID string, cause error) *ReplicationUnconfirmedError {
	return &ReplicationUnconfirmedError{msg: msg, requestID: requestID, cause: cause}
}

// Unwrap returns the underlying service error.
func (e *ReplicationUnconfirmedError) Unwrap() error { return e.cause }

// ---------------------------------------------------------------- header encoding

type replicationHeaderPayload struct {
	Mode                string `json:"mode"`
	OnUnavailable       string `json:"onUnavailable"`
	TimeoutMs           int64  `json:"timeoutMs"`
	FailDispatchAfterMs int64  `json:"failDispatchAfterMs,omitempty"` // activities/barrier only; omitted = hold
}

func validateReplicationOptions(opts *ReplicationOptions) error {
	if opts == nil {
		return nil
	}
	if opts.Timeout < 0 {
		return errors.New("ReplicationOptions.Timeout must not be negative")
	}
	if opts.FailDispatchAfter < 0 {
		return errors.New("ReplicationOptions.FailDispatchAfter must not be negative")
	}
	if opts.OnUnavailable != ReplicationFail && opts.OnUnavailable != ReplicationAsync {
		return fmt.Errorf("invalid ReplicationOptions.OnUnavailable: %v", opts.OnUnavailable)
	}
	return nil
}

func encodeReplicationPayload(opts *ReplicationOptions, forActivity bool) (*commonpb.Payload, error) {
	v := replicationHeaderPayload{
		Mode:          "sync",
		OnUnavailable: opts.OnUnavailable.String(),
		TimeoutMs:     opts.Timeout.Milliseconds(),
	}
	if forActivity {
		v.FailDispatchAfterMs = opts.FailDispatchAfter.Milliseconds()
	}
	return converter.GetDefaultDataConverter().ToPayload(v)
}

// withReplicationHeader returns a header carrying opts for a START (workflow or child): FailDispatchAfter is not
// encoded. Copies the field map so shared maps are never mutated. A nil opts returns h unchanged.
func withReplicationHeader(h *commonpb.Header, opts *ReplicationOptions) (*commonpb.Header, error) {
	return withReplicationHeaderFor(h, opts, false)
}

// withActivityReplicationHeader is withReplicationHeader for activities (incl. the AwaitReplicated barrier):
// FailDispatchAfter is encoded as failDispatchAfterMs when > 0.
func withActivityReplicationHeader(h *commonpb.Header, opts *ReplicationOptions) (*commonpb.Header, error) {
	return withReplicationHeaderFor(h, opts, true)
}

func withReplicationHeaderFor(h *commonpb.Header, opts *ReplicationOptions, forActivity bool) (*commonpb.Header, error) {
	if opts == nil {
		return h, nil
	}
	if err := validateReplicationOptions(opts); err != nil {
		return nil, err
	}
	p, err := encodeReplicationPayload(opts, forActivity)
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
	opts := &ReplicationOptions{
		Timeout:           time.Duration(v.TimeoutMs) * time.Millisecond,
		FailDispatchAfter: time.Duration(v.FailDispatchAfterMs) * time.Millisecond,
	}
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
func mapReplicationError(err error, requestID string) error {
	if err == nil {
		return nil
	}
	st := serviceerror.ToStatus(err)
	switch {
	case st.Code() == codes.FailedPrecondition && strings.Contains(st.Message(), replicationUnavailablePrefix):
		return &ReplicationUnavailableError{msg: st.Message(), cause: err}
	case st.Code() == codes.ResourceExhausted && strings.Contains(st.Message(), replicationBusyPrefix):
		// SURF-W-PAUSEADMIT: a replicated signal not admitted within its timeout (or the "reject" in-flight policy):
		// rejected BEFORE commit, so it has the ReplicationUnavailableError meaning (not written; safe to retry).
		return &ReplicationUnavailableError{msg: st.Message(), cause: err}
	case st.Code() == codes.Unavailable && strings.Contains(st.Message(), replicationUnconfirmedPrefix):
		return &ReplicationUnconfirmedError{msg: st.Message(), requestID: requestID, cause: err}
	case st.Code() == codes.DeadlineExceeded || st.Code() == codes.Canceled ||
		errors.Is(err, context.DeadlineExceeded) || errors.Is(err, context.Canceled):
		return &ReplicationUnconfirmedError{
			msg:       replicationUnconfirmedPrefix + " call ended before the write was confirmed; outcome unknown: " + err.Error(),
			requestID: requestID,
			cause:     err,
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

// WithReplication returns a context whose workflow commands are synchronously replicated with opts, unless the command
// sets its own Replication option explicitly (explicit wins). It applies to activities, child workflows,
// SignalExternalWorkflow, ContinueAsNew (NewContinueAsNewError) and local activities. For a local activity, the
// activity's own side effect runs inside the workflow task and cannot be held (after a failover it may run again,
// like after a worker crash); what is held is everything the workflow task completion that records its result
// dispatches, plus the next workflow task (SURF-W-LA). It travels as a header on the local activity's existing
// marker command. It does not apply to things with no externally visible effect to hold: timers (Sleep/NewTimer),
// SideEffect, MutableSideEffect, GetVersion, search attribute / memo upserts, queries. A RequestCancelExternalWorkflow
// issued by a replicated run is replicated implicitly (the command has no header). The default for a whole workflow
// type is RegisterWorkflowOptions.Replication.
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
// By default (opts.FailDispatchAfter == 0) the barrier simply waits — the workflow blocks here until the passive
// confirms, however long that takes. With opts.FailDispatchAfter > 0 (opt-in) it gives up after that long.
//
// ReplicationAsync is rejected with ErrAwaitReplicatedAsync (SURF-W-AWAIT; workflows that already scheduled an
// async barrier before this change still replay). Returns nil once confirmed, *ReplicationUnavailableError if FailDispatchAfter elapsed without confirmation under ReplicationFail, or the
// activity/cancellation error otherwise. The outcome is recorded in history, so replay is deterministic.
//
// What it does NOT cover: commands issued AFTER the barrier. To make a later side effect safe from failover
// re-issue, set ActivityOptions.Replication on that activity (or use WithReplication).
//
// Requires a worker polling activities on the workflow's task queue (the default worker does; LocalActivityWorkerOnly
// workers do not). With FailDispatchAfter > 0 a missing poller surfaces as an explained schedule-to-start error a
// minute after FailDispatchAfter; in the default hold mode the barrier (deliberately) has no schedule-to-start bound,
// so a missing poller looks like a long hold.
//
// Exposed as: [go.temporal.io/sdk/workflow.AwaitReplicated]
func AwaitReplicated(ctx Context, opts ReplicationOptions) error {
	if err := validateReplicationOptions(&opts); err != nil {
		return err
	}
	// SURF-W-AWAIT: an ASYNC barrier returns nil whether or not anything was confirmed, so it is rejected. Gated by
	// an SDK flag so histories recorded before the change (which scheduled the barrier) still replay.
	if opts.OnUnavailable == ReplicationAsync && getWorkflowEnvironment(ctx).TryUse(SDKFlagAwaitReplicatedRejectAsync) {
		return ErrAwaitReplicatedAsync
	}
	stc := opts.Timeout + time.Minute
	// Schedule-to-start guard (no activity poller on the task queue -> explained error instead of a silent hang).
	// Held time counts toward schedule-to-start, so the guard can only be applied when the caller opted in to
	// fail-fast: then the server fails the barrier at FailDispatchAfter and the guard fires a minute later only if
	// nobody polls activities. In the default HOLD mode the barrier must be allowed to wait for confirmation as long
	// as it takes, so no schedule-to-start bound is set (the no-poller case then waits too — see the doc above).
	var sts time.Duration
	if opts.FailDispatchAfter > 0 {
		sts = opts.FailDispatchAfter + time.Minute
	}
	actCtx := WithActivityOptions(ctx, ActivityOptions{
		TaskQueue:              "", // workflow's own task queue
		StartToCloseTimeout:    stc,
		ScheduleToStartTimeout: sts,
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

// ErrAwaitReplicatedAsync is returned by AwaitReplicated called with ReplicationAsync: an asynchronous fallback
// cannot be distinguished from a confirmation, so the barrier would promise nothing. Use ReplicationFail (optionally
// with FailDispatchAfter to bound the wait).
//
// Exposed as: [go.temporal.io/sdk/workflow.ReplicationAsync], [go.temporal.io/sdk/workflow.ErrAwaitReplicatedAsync], [go.temporal.io/sdk/client.ReplicationAsync]
var ErrAwaitReplicatedAsync = errors.New("AwaitReplicated: ReplicationAsync is not supported (an async fallback is " +
	"indistinguishable from a confirmation, so the barrier would guarantee nothing); use ReplicationFail, optionally " +
	"with FailDispatchAfter")

// replicationBarrierActivity is the no-op body of the AwaitReplicated barrier.
func replicationBarrierActivity(ctx context.Context) error {
	// Fail closed (SURF-C-SDK1): a server with sync replication fails a FAIL-mode barrier itself when replication does
	// not apply, so the barrier is never dispatched. Reaching a worker connected to a server WITHOUT the capability
	// means the server ignored the option: nothing was confirmed, so a FAIL-mode barrier must not return nil.
	if ctx.Value(activityInterceptorContextKey) == nil {
		return nil // not running inside an activity (unit tests)
	}
	wc, ok := GetClient(ctx).(*WorkflowClient)
	if !ok || wc == nil {
		return nil
	}
	wc.capabilitiesLock.RLock()
	loaded, capable := wc.capabilities != nil, wc.syncReplicationCapable
	wc.capabilitiesLock.RUnlock()
	if !loaded || capable {
		return nil
	}
	if opts, err := decodeReplicationHeader(&commonpb.Header{Fields: Header(ctx)}); err == nil && opts != nil &&
		opts.OnUnavailable == ReplicationAsync {
		return nil
	}
	return NewApplicationErrorWithOptions(replicationUnavailablePrefix+" NOT_ENABLED: the server does not support "+
		"synchronous replication (capability absent); the barrier was not confirmed",
		ReplicationUnavailableFailureType, ApplicationErrorOptions{NonRetryable: true})
}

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

func copyReplicationOptions(o *ReplicationOptions) *ReplicationOptions {
	if o == nil {
		return nil
	}
	c := *o
	return &c
}

// ---------------------------------------------------------------- replicated client signals

// replicationStatusSinkKey carries an OUTPUT slot for the replication status of a call whose interceptor method
// returns only an error (SignalWorkflow). Options never travel this way (they are fields of the interceptor input, so
// interceptors can see and change them); losing the sink only loses the report (status None = not replicated), which
// is fail-safe.
type replicationStatusSinkKey struct{}

func withReplicationStatusSink(ctx context.Context, sink *ReplicationStatus) context.Context {
	return context.WithValue(ctx, replicationStatusSinkKey{}, sink)
}

func reportReplicationStatus(ctx context.Context, st ReplicationStatus) {
	if sink, ok := ctx.Value(replicationStatusSinkKey{}).(*ReplicationStatus); ok && sink != nil {
		*sink = st
	}
}

// SignalWorkflowOptions are the arguments of SignalWorkflowWithReplication.
//
// Exposed as: [go.temporal.io/sdk/client.SignalWorkflowOptions]
type SignalWorkflowOptions struct {
	WorkflowID string
	RunID      string
	SignalName string
	Arg        interface{}
	// RequestID dedupes the signal on the server; reuse it across application-level retries of the SAME logical
	// signal (e.g. after ReplicationUnconfirmedError). Generated if empty.
	RequestID string
	// Replication requests sync ("sync + hold") replication of the signal. Nil = ordinary signal.
	Replication *ReplicationOptions
}

// SignalWorkflowWithReplication sends a signal and reports its replication status (ReplicationStatusNone when not
// requested or not reported). With ReplicationConfirmed the signal is on both clusters. Errors are mapped like a sync
// start: *ReplicationUnavailableError (not committed) and *ReplicationUnconfirmedError (committed, outcome unknown;
// retry with the same RequestID). The Client interface is unchanged; c must be a client created by this SDK.
//
// Exposed as: [go.temporal.io/sdk/client.SignalWorkflowWithReplication]
func SignalWorkflowWithReplication(ctx context.Context, c Client, opts SignalWorkflowOptions) (ReplicationStatus, error) {
	if opts.Replication == nil && opts.RequestID == "" {
		return ReplicationStatusNone, c.SignalWorkflow(ctx, opts.WorkflowID, opts.RunID, opts.SignalName, opts.Arg)
	}
	wc, ok := c.(*WorkflowClient)
	if !ok {
		if opts.Replication == nil {
			return ReplicationStatusNone, c.SignalWorkflow(ctx, opts.WorkflowID, opts.RunID, opts.SignalName, opts.Arg)
		}
		return ReplicationStatusNone, fmt.Errorf("SignalWorkflowWithReplication: unsupported client type %T", c)
	}
	if err := validateReplicationOptions(opts.Replication); err != nil {
		return ReplicationStatusNone, err
	}
	if err := wc.ensureInitialized(ctx); err != nil {
		return ReplicationStatusNone, err
	}
	var status ReplicationStatus
	ctx = withReplicationStatusSink(contextWithNewHeader(ctx), &status)
	// Options travel in the interceptor input (visible to and overridable by interceptors), not in ctx.
	err := wc.interceptor.SignalWorkflow(ctx, &ClientSignalWorkflowInput{
		WorkflowID:  opts.WorkflowID,
		RunID:       opts.RunID,
		SignalName:  opts.SignalName,
		Arg:         opts.Arg,
		RequestID:   opts.RequestID,
		Replication: copyReplicationOptions(opts.Replication),
	})
	if err != nil {
		return ReplicationStatusNone, err
	}
	return status, nil
}

// mapUpdateReplicationError maps the sync-replication errors of an update call (UpdateWorkflowExecution,
// ExecuteMultiOperation). Unlike starts, a deadline/cancel keeps the update's usual timeout error.
func mapUpdateReplicationError(err error) error {
	if err == nil {
		return nil
	}
	st := serviceerror.ToStatus(err)
	switch {
	case st.Code() == codes.FailedPrecondition && strings.Contains(st.Message(), replicationUnavailablePrefix):
		return &ReplicationUnavailableError{msg: st.Message(), cause: err}
	case st.Code() == codes.Unavailable && strings.Contains(st.Message(), replicationUnconfirmedPrefix):
		return &ReplicationUnconfirmedError{msg: st.Message(), cause: err}
	}
	return err
}

// withUpdateReplicationAttempts records, across the gRPC retry loop of a REPLICATED update call, whether any attempt
// was answered ReplicationUnconfirmed (replicationAttemptInterceptor runs once per attempt). A call that did not request
// replication gets ctx unchanged and a nil recorder.
func withUpdateReplicationAttempts(ctx context.Context, replicated bool) (context.Context, *replicationAttempts) {
	if !replicated {
		return ctx, nil
	}
	a := &replicationAttempts{}
	return context.WithValue(ctx, replicationAttemptsKey{}, a), a
}

// updateCallTimeoutError is the error of an update call that ended with the caller's deadline or cancellation.
//
// INV-UPD-1: the SDK retries Unavailable("ReplicationUnconfirmed: ...") with the same update id until the call's
// deadline, so the final attempt usually ends DeadlineExceeded (in flight) and the Unconfirmed answers were swallowed.
// When an earlier attempt WAS answered Unconfirmed (the update reached its stage on the active; outcome unknown), the
// documented contract is ReplicationUnconfirmedError. It wraps the usual WorkflowUpdateServiceTimeoutOrCanceledError,
// so callers matching on that keep working. Without an unconfirmed attempt the usual error is returned unchanged.
func updateCallTimeoutError(err error, attempts *replicationAttempts) error {
	timeoutErr := NewWorkflowUpdateServiceTimeoutOrCanceledError(err)
	if attempts == nil || !attempts.sawUnconfirmed() {
		return timeoutErr
	}
	return &ReplicationUnconfirmedError{
		msg: replicationUnconfirmedPrefix + " the update reached its stage on the active cluster but the passive did " +
			"not confirm it before the call ended; outcome unknown: retry with the same update id: " + err.Error(),
		cause: timeoutErr,
	}
}

// GetUpdateReplicationStatus returns the replication status reported for an update (ReplicationStatusNone if the
// update did not request replication or the handle was not returned by UpdateWorkflow/UpdateWithStartWorkflow).
// When the outcome had to be fetched by polling, the status reflects the UpdateWorkflow response (the server holds
// the poll of a replicated update until its outcome is confirmed, or fails it with ReplicationUnconfirmed).
//
// Exposed as: [go.temporal.io/sdk/client.GetUpdateReplicationStatus]
func GetUpdateReplicationStatus(handle WorkflowUpdateHandle) ReplicationStatus {
	if p, ok := handle.(ReplicationStatusProvider); ok {
		return p.ReplicationStatus()
	}
	return ReplicationStatusNone
}
