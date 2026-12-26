# Bounded replay-corpus fixture audit

This is source-accounting evidence, not a test selector or a failure allowlist.
Selection is maintained only by first-statement declarations in original tests.
An eligible/declarative row needs concrete capture and strict replay receipts
before it counts as validated coverage. Generated per-batch reports under
`.build/history-corpus/inventory/` retain source revisions, row IDs, original
dispositions and remaining unreviewed counts.

## Standard fixture and alternate heartbeat clients

The initial breadth-audit baseline has 733 `history-start-review-required` rows
and 149 `unresolved-local-helper` rows. This batch reviews the following methods
from those sets, retaining their original implementations.

### Producer eligibility

| Original test | Fixture, replay configuration and ownership evidence |
|---|---|
| `IntegrationTestSuite.TestAdvancedPostCancellation` | Default `startWorker()`/suite client; five original `AdvancedPostCancellation` inputs exercise activity/timer cancellation and disconnected contexts. Original named registration and activity aliases; no alternate conversion |
| `IntegrationTestSuite.TestAdvancedPostCancellationChildWithDone` | Default fixture; original named workflow starts `SleepForDuration` child, then performs a disconnected activity after cancellation. Child/successor traversal stays enabled; no synthetic child implementation |
| `IntegrationTestSuite.TestTimerCancellationConcurrentWithOtherCommandDoesNotCausePanic` | Default fixture; signal-with-start invokes original `CancelTimerConcurrentWithOtherCommandWorkflow`. Only workflow task timeout changes |
| `IntegrationTestSuite.TestTerminationWithOptions` | Default fixture and original `Basic`; request first-run ID, termination reason and details remain original. A start with no completed task must still be reported/omitted, not claimed as replay coverage |
| `IntegrationTestSuite.TestUserMetadata` | Default fixture; named `UserMetadata` and `SimplestWorkflow` child use ordinary conversion for workflow/activity/timer/child metadata. No global state replacement |
| `WorkerHeartbeatTestSuite.TestWorkerHeartbeatPlugins` | Explicit plugin recipe preserves original `simpleWorkflow`, client plugin `(test-client-plugin, 1.0.0)`, worker plugin `(test-worker-plugin, 2.0.0)` and duplicate-name plugin. All options/callbacks other than Name/Version are absent; original client and worker plugin execution remain intact |
| `WorkerHeartbeatTestSuite.TestActivityCancelDeliveredWithoutHeartbeat` | Explicit named worker-command workflow recipe; original alternate client retains capability gate, heartbeat, command-polling gRPC interceptor and bootstrap/cleanup. Added capture callback appends only the observer |

Both alternate clients attach to the already declared test owner, not to a
method-name registry. Namespace/server equality is checked before attachment.
Raw histories are fetched through the still-live same-namespace suite client,
not through an alternate client that the original test has already closed.
Uncertain ownership or cross-namespace/server attachment fails closed.

### Original methods that do not start workflows

| Original test | Concrete evidence |
|---|---|
| `WorkerHeartbeatTestSuite.TestWorkerPollCompleteOnShutdown` | Registers a workflow but never executes it; assertions inspect namespace capability, pollers, shutdown RPC and poll context errors |
| `WorkerHeartbeatTestSuite.TestStandaloneActivityCancelDeliveredWithoutActivityHeartbeat` | Uses standalone `ExecuteActivity`, activity cancellation and describe APIs only; no workflow execution or schedule action |
| `TimeSkippingV2TestSuite.TestFastForwardPropagationRequiresDuration` | Builds a `GetWorkflow` handle for a generated unknown ID and checks fast-forward option validation; no start |
| `TimeSkippingV2TestSuite.TestFastForwardRejectsHandleThatResolvesNoRun` | Builds an unknown `GetWorkflow` handle and checks rejection when no live run resolves; no start |
| `TimeSkippingV2TestSuite.TestFastForwardWorkflowRejectsNegativeDuration` | Unknown handle plus negative-duration option validation; no start |
| `TimeSkippingV2TestSuite.TestPollFastForwardValidatesArgs` | Empty/unknown handles plus polling argument validation; no start |

The four time-skipping rows above are classified by their actual bodies, not
merely the suite name. Their private `timeskipping.StartDevServer` fixture is
also not a permitted source for this real-server corpus. Other methods in that
fixture require separate action/start review and are not excluded by this table.

### Original unconditional skips

`IntegrationTestSuite.TestUpsertMemoFromNil`,
`TestUpsertMemoFromEmptyMap` and `TestUpsertMemoWithExistingMemo` begin with
`ts.T().Skip("temporal server 1.18.0 has a bug")`.
`TestAwaitWithTimeoutCancelTimerOnCondition` unconditionally skips because the
timer-cancellation SDK flag is disabled by default. These exact original skips
prevent their later start syntax from executing. They are not enrolled and are
not claimed as producer/replay evidence; no skip is removed.

### Specific reconstruction blockers

| Original heartbeat test | Concrete blocker |
|---|---|
| `TestWorkerHeartbeatStickyCacheMiss` | Local `cacheMissWorkflow` closes over local `cacheMissActivity`, whose channels are test-local; no importable original named workflow factory |
| `TestWorkerHeartbeatResourceBasedTuner` | Local original `tunerWorkflow` is registered under an explicit name; a named substitute is not the original implementation |
| `TestWorkerHeartbeatSysInfoProviderWithoutResourceTuner` | Local original `sysInfoWorkflow` is likewise not importable by the named recipe |

No literal extraction/interpreter or workflow substitution is approved for
these three rows. The separate storage-client case is not part of this batch;
payload reference/provenance checks remain necessary before enrollment.
