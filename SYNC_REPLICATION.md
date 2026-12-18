# Synchronous ("sync + hold") replication — Go SDK guide (EXPERIMENTAL, prototype)

Normally a replicated namespace copies writes to the passive cluster asynchronously, so a forced failover can lose
recent work. With `Replication` set on a call, the server commits locally as usual but **holds every externally
visible consumer of that write** — the client response and the dispatch of tasks it creates — until the passive
cluster confirms it holds the write.

| You set | Guarantee |
|---|---|
| `StartWorkflowOptions.Replication` | A start that returns successfully with `ReplicationConfirmed` survives losing either cluster. |
| `ActivityOptions.Replication` | The activity is not dispatched until its scheduling is on the passive, and the workflow sees its result only once the result is on the passive. A failover then **looks exactly like a worker crash**: at-least-once execution as always, but never "forgotten and re-issued". |
| `ChildWorkflowOptions.Replication` | The child's start is a sync start; the parent sees the child's result only once it's on the passive. |
| `workflow.AwaitReplicated` | Everything the workflow did up to this point is on the passive. |

Cost: about one cross-cluster round trip plus a commit on the passive, per replicated write.

## Client: sync start

```go
run, err := c.ExecuteWorkflow(ctx, client.StartWorkflowOptions{
    ID:                       "payment-" + orderID,            // deterministic business ID = reconciliation key
    RequestID:                "payment-" + orderID + "-start", // reuse across app-level retries -> same run
    TaskQueue:                "payments",
    WorkflowIDConflictPolicy: enumspb.WORKFLOW_ID_CONFLICT_POLICY_USE_EXISTING,
    Replication: &client.ReplicationOptions{
        OnUnavailable: client.ReplicationFail, // or client.ReplicationAsync
        Timeout:       2 * time.Second,        // 0 = server default
    },
}, PaymentWorkflow, req)

var unavailable *temporal.ReplicationUnavailableError
var unconfirmed *temporal.ReplicationUnconfirmedError
switch {
case err == nil:
    switch client.GetReplicationStatus(run) {
    case client.ReplicationConfirmed:     // durable on both clusters
    case client.ReplicationAsyncFallback: // only with ReplicationAsync: started, may be lost in a forced failover
    case client.ReplicationStatusNone:    // server did not report: treat as NOT replicated
    }
case errors.As(err, &unavailable):
    // Rejected before commit. Definitely not started by THIS attempt; definitive overall only if no earlier
    // attempt with the same RequestID ended in an unknown outcome.
case errors.As(err, &unconfirmed):
    // Committed but not confirmed: OUTCOME UNKNOWN. The run is held (nothing executes) until the passive has it.
    // Resolve: retry with the same ID + RequestID (dedupes to the same run), or DescribeWorkflowExecution(ID).
    // Never compensate on this error. Key everything on the workflow ID, not the run ID.
}
```

Notes:
- The SDK retries `ReplicationUnconfirmed` (gRPC `Unavailable`) automatically and every retry carries the **same
  request ID**. A client-side deadline or cancellation on a replicated start is also reported as
  `ReplicationUnconfirmedError`, because the start may have been committed.
- The per-call RPC timeout is extended to cover the server's barrier wait (`Timeout + 5s`, minimum 10s). Your own
  `ctx` deadline still wins.
- `Replication` + `EnableEagerStart` is rejected: an eager start would hand the first workflow task to this worker
  before the passive confirmed it.
- Also honored for `SignalWithStartWorkflow` (the status is read from the returned run). It is sent for the start in
  `UpdateWithStartWorkflow`, where server support is phase 2.

## Workflow: replicated activities, children, barriers

```go
func PaymentWorkflow(ctx workflow.Context, req PaymentRequest) error {
    ctx = workflow.WithActivityOptions(ctx, workflow.ActivityOptions{StartToCloseTimeout: time.Minute})

    // Everything issued with rctx is sync + hold (activities and children; explicit options win).
    rctx := workflow.WithReplication(ctx, workflow.ReplicationOptions{OnUnavailable: workflow.ReplicationFail})

    // Default: if the passive can't confirm yet, ChargeCard is simply HELD (not dispatched) until it can.
    // The workflow just waits — nothing new to handle.
    var charge ChargeResult
    if err := workflow.ExecuteActivity(rctx, ChargeCard, req).Get(ctx, &charge); err != nil {
        return err
    }

    // Explicit per-activity options override the ctx default.
    shipCtx := workflow.WithActivityOptions(ctx, workflow.ActivityOptions{
        StartToCloseTimeout: time.Minute,
        Replication:         &workflow.ReplicationOptions{OnUnavailable: workflow.ReplicationAsync},
    })
    return workflow.ExecuteActivity(shipCtx, ShipOrder, req).Get(ctx, nil)
}
```

### Activity dispatch: hold (default) vs. fail fast (opt-in)

When the passive cannot confirm a replicated activity's scheduling (degraded, partitioned, slow), what happens is
controlled by `ReplicationOptions.FailDispatchAfter`:

| `FailDispatchAfter` | Behavior | Use when |
|---|---|---|
| `0` (**default**) | The activity is **held** — not dispatched — until the passive confirms, bounded only by the activity's own `ScheduleToStartTimeout` / `ScheduleToCloseTimeout` (an ordinary activity timeout if they fire). The workflow just waits. | Correctness over latency; the workflow has nothing better to do than wait. No new error to handle. |
| `> 0` (**opt-in fail fast**) | If still unconfirmed that long after scheduling, the server fails the activity — **never dispatched** — with a non-retryable `ApplicationError` of type `temporal.ReplicationUnavailableFailureType`. | The workflow can do something useful instead (alert, fallback path, compensate) **and** handles that error explicitly. |

```go
ffCtx := workflow.WithActivityOptions(ctx, workflow.ActivityOptions{
    StartToCloseTimeout: time.Minute,
    Replication: &workflow.ReplicationOptions{
        OnUnavailable:     workflow.ReplicationFail,
        FailDispatchAfter: 30 * time.Second, // opt in: give up after 30s unconfirmed
    },
})
err := workflow.ExecuteActivity(ffCtx, ChargeCard, req).Get(ctx, &charge)
var appErr *temporal.ApplicationError
if errors.As(err, &appErr) && appErr.Type() == temporal.ReplicationUnavailableFailureType {
    // Never dispatched: ChargeCard did NOT run. Take the fallback path.
}
```

Notes:
- **Starts and child starts ignore it.** `FailDispatchAfter` is only sent for activities and the `AwaitReplicated`
  barrier.
- **`ReplicationAsync` activities** are released asynchronously after `Timeout` instead of being held.
- **Context default:** `FailDispatchAfter` set via `workflow.WithReplication` is inherited by every activity issued
  with that ctx. An explicit `ActivityOptions.Replication` replaces the whole default, so leaving the field zero there
  means hold.

Barrier at an arbitrary point:

```go
// Default: waits here until the passive confirms, however long that takes.
if err := workflow.AwaitReplicated(ctx, workflow.ReplicationOptions{}); err != nil {
    return err
}

// Opt-in fail fast: give up after 30s unconfirmed.
if err := workflow.AwaitReplicated(ctx, workflow.ReplicationOptions{FailDispatchAfter: 30 * time.Second}); err != nil {
    var u *temporal.ReplicationUnavailableError
    if errors.As(err, &u) { /* not confirmed within 30s (ReplicationFail) */ }
    return err
}
```

`AwaitReplicated` runs the SDK-internal no-op activity `__temporal_replication_barrier` (auto-registered by every
worker that polls activities) **on the workflow's own task queue**, with `Replication` set. The server holds its result
until the passive confirms it, which implies every earlier transition is confirmed too. The result is recorded in
history, so replay is deterministic. A barrier protects what came **before** it. For a later side effect, put
`Replication` on that activity.

## Signals

```go
status, err := client.SignalWorkflowWithReplication(ctx, c, client.SignalWorkflowOptions{
    WorkflowID:  "payment-" + orderID,
    SignalName:  "approve",
    Arg:         approval,
    RequestID:   "payment-" + orderID + "-approve-1", // reuse across app-level retries of the SAME signal
    Replication: &client.ReplicationOptions{OnUnavailable: client.ReplicationFail, Timeout: 2 * time.Second},
})
```

- `ReplicationConfirmed` means the signal is on both clusters. The workflow task that delivers it is held until
  that is true, so the workflow never acts on a signal the passive could lose.
- If a workflow task is already in flight, the confirmation waits for it to finish. That can exceed `Timeout`, in
  which case you get `ReplicationUnconfirmedError` (committed, outcome unknown): retry with the **same `RequestID`**
  (the server dedupes by request ID and re-runs the barrier). The SDK already retries `Unavailable` automatically
  with the same request ID. `ReplicationUnavailableError` means not committed. `ReplicationBusy:` (ResourceExhausted)
  is left to normal gRPC retry.
- `Replication == nil` behaves exactly like `Client.SignalWorkflow` (status `ReplicationStatusNone`). The `Client`
  interface is unchanged; `SignalWorkflowWithReplication` needs a client created by this SDK.
- The options travel in `interceptor.ClientSignalWorkflowInput.Replication` / `.RequestID`, so client interceptors see
  them and can set a client-wide default (an interceptor that sets `in.Replication` makes every `SignalWorkflow`
  replicated). The status is reported back through the call; if an interceptor replaces the context, the status
  reads `ReplicationStatusNone` (treat as not confirmed) but the request is still replicated.
- `ReplicationUnconfirmedError.RequestID()` returns the request id the unconfirmed start/signal was sent with (also
  the generated one), so an application-level retry can reuse it. `temporal.NewReplicationUnavailableError` /
  `temporal.NewReplicationUnconfirmedError` construct the errors for tests with a mocked client.
- From a workflow, `workflow.SignalExternalWorkflow` (and `SignalChildWorkflow`) carries the replication header on
  its command when the context has `workflow.WithReplication`: the source's dispatch is held until confirmed, the
  target signal is replicated, and the source's reaction is held. No new errors; the server just holds.
- Cancel requests (`RequestCancelExternalWorkflow`) have no header. A cancel issued by a REPLICATED run (one that was
  sync-started, or that has issued any replicated command) is replicated implicitly (SURF-W-CANCEL).

## Workflow-wide surface (surface-wf)

```go
// "This workflow type is always sync": every command it (and its signal/update handlers) issues is replicated.
w.RegisterWorkflowWithOptions(Payment, workflow.RegisterOptions{
    Replication: &workflow.ReplicationOptions{OnUnavailable: workflow.ReplicationFail},
})

// Local activities follow the context default. The local activity itself is NOT held: it runs inside the
// workflow task, so after a failover it may run again, as after a worker crash. Everything the workflow does in
// reaction to its result in that workflow task is held, and so is the next workflow task, until the result is on
// both clusters.
rctx := workflow.WithReplication(ctx, workflow.ReplicationOptions{})
workflow.ExecuteLocalActivity(workflow.WithLocalActivityOptions(rctx, lao), Lookup, id)

// Continue-as-new: the CAN close is held, and so is the next run's first workflow task; the chain stays replicated.
return workflow.NewContinueAsNewErrorWithOptions(ctx, workflow.ContinueAsNewErrorOptions{
    Replication: &workflow.ReplicationOptions{},
}, Payment, state)
```

| Command | Replicable? | Notes |
|---|---|---|
| activities, children, SignalExternal | yes | per-command option or the context/type default |
| local activities | yes (context/type default) | the local activity itself is at-least-once; its reaction is held (SURF-W-LA) |
| continue-as-new | yes | `ContinueAsNewErrorOptions.Replication` or the context/type default (SURF-W-CAN) |
| complete / fail / cancel / terminate / timeout | implied | the close of a replicated run is held (G20) |
| RequestCancelExternal | implied for replicated runs | no header (SURF-W-CANCEL) |
| timers, SideEffect, MutableSideEffect, GetVersion | no | nothing externally visible; use `AwaitReplicated` to pin |
| UpsertSearchAttributes / UpsertMemo mid-run | no | close visibility is held; mid-run upserts are not (SURF-W-VIS) |
| Nexus operations | no | deferred (SURF-W-NEXUS) |

`AwaitReplicated` with `ReplicationAsync` is rejected (`workflow.ErrAwaitReplicatedAsync`), because an async barrier
guarantees nothing. The server completes the barrier itself once it is confirmed (SDK-5), so it needs no activity
poller.

## Limitations (prototype)

- **Local activities**: the local activity's own side effect cannot be held (see above). Only its reaction is held.
- **Activities stay at-least-once.** Replication removes the failover "forget and re-issue" duplicate, not retries.
  Use idempotency keys.
- **Heartbeat details** replicate asynchronously. After a failover an activity may resume from an older checkpoint.
- **Eager activity execution** is disabled for replicated activities. The server should also refuse eager dispatch of
  tagged activities.
- **AwaitReplicated without an activity poller** works: the server completes the barrier itself
  (`history.syncReplicationServerCompletesBarrier`, default on). With that setting off, it needs an activity poller on
  the workflow's task queue, as before.
- **Transport** is a reserved header (`__temporal_replication`, json/plain
  `{"mode":"sync","onUnavailable":"fail|async","timeoutMs":N[,"failDispatchAfterMs":M]}`, where
  `failDispatchAfterMs` is only present for activities and only when > 0), a gRPC response header
  (`temporal-replication-status`), and error message prefixes (`ReplicationUnavailable:` / `ReplicationUnconfirmed:`).
  The production design replaces these with first-class proto fields and typed failures.
- **`TestWorkflowEnvironment`** accepts all replication options and treats them as no-ops (`AwaitReplicated` succeeds
  immediately).
