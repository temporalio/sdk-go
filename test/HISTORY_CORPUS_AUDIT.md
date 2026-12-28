# Bounded replay-corpus fixture audit

## Prospective export suspension

`TestWorkflowTypedSearchAttributes` and
`TestSignalWithStartWorkflowTypedSearchAttributes` no longer declare history
export, for either sleep input. The maintained release backport preserves their
ordinary live tests and assertions verbatim, apart from removing those export
statements. Original histories and strict receipts remain historical evidence;
the original workflow and factory remain available for recorded-source replay.
This suspension adds no runtime skip or replay whitelist.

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

Current receipts distinguish the six passing producer definitions (12 normal
histories, all strict replay passes) from the original worker-command
`worker_commands` capability skip (zero histories). The focused no-cache
standard-fixture subset contributes eight separate replay-passing variants.
The skipped row remains a server-capability blocker, not validated coverage or
an expected replay failure. No original capability gate is removed.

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

### Worker-cache unit fixture

Each of the following `internal/internal_worker_cache_test.go` methods was
reviewed through its complete body. They construct in-process
`sharedWorkerCache`/`newWorkerCache` instances and synthetic
`workflowExecutionContextImpl` objects with metrics-only task handlers and
literal run IDs. No client, workflow service, server, workflow run or schedule
action is constructed. Their unresolved calls are promoted testify assertions.

| Original `WorkerCacheSuite` method | Operations inspected |
|---|---|
| `TestBulkClearDoesNotCountForcedEviction` | In-memory context put, bulk cache clear and metrics assertions |
| `TestConcurrentReleaseIsIdempotent` | 100 joined goroutines releasing the same local lease; reference-count assertions |
| `TestCreateAndFree` | Local cache generations, context put and lease release |
| `TestFinalReleaseClearsWithoutMetric` | Synthetic context, final lease release and metrics assertions |
| `TestOldHandleCannotAffectLaterGeneration` | Local cache generations and stale-handle context removal |
| `TestReleasedHandleRejectsPut` | Released local lease rejects a synthetic context put |
| `TestStaleContextCannotRemoveReplacement` | Synthetic replacement/stale contexts and mutex unlock/error handling |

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

## Further standard-fixture declarations

These original methods exist in both the main-target sources and the original
v1.53.0 tag. Each body and named workflow implementation was reviewed; the
declaration is eligibility, not an inferred replay pass.

| Original `IntegrationTestSuite` method | Original configuration and implementation |
|---|---|
| `TestContinueAsNewOmitsUnsetSearchAttributes` | Standard worker and `ContinueAsNewAfterUnsetSearchAttribute`; original typed attributes, unset operation and successor implementation |
| `TestQueryWorkflowRejectNotOpen` | Standard `QueryTestWorkflow`; query rejection checks before/after clean completion |
| `TestQueryWorkflowRejectNotCompleteCleanly` | Same named implementation with the original failing signal payload; no workflow substitution |
| `TestUpdateWithMutex` | Standard `UpdateWithMutex`, workflow-local mutex, original validator/update/signal/cancellation sequencing |
| `TestUpdateWithSemaphore` | Standard `UpdateWithSemaphore`, workflow-local semaphore and original update cancellation |
| `TestWorkflowExecutionUpdateDeadline` | Standard `UpdateBasicWorkflow`; original five-second request deadline and finish signal; open prefix remains eligible |
| `TestWorkflowExecutionUpdateCancelled` | Same named workflow; original cancelled request context and finish signal |
| `TestSignalWithStartIdConflictPolicy` | Standard `IDConflictPolicy`; original use-existing and terminate-existing concrete runs are retained |
| `TestLocalActivityNextRetryDelay` | Named `LocalActivityNextRetryDelay`/`ErrorWithNextDelay`; original local retry marker/delay behavior |
| `TestRawValue` | Standard `WorkflowRawValue` and original activity; encoded payload bytes remain original |
| `TestRawValueQueryMetadata` | Original alternate zlib/no-protobuf client and standard worker; explicit same-owner observer is appended to that client. Replay preserves the worker's default converter, not an invented codec-worker configuration |

The standard recipe includes the original default tracing and signal
interceptors, plus the activity-alias reconstruction needed by the public
replayer. That configuration-fidelity restoration is not an expected-failure
policy or a claimed fix for producing-SDK limitations.

## Named cancellation-cause and transfer-type fixtures

The four original methods in `cancellation_cause_test.go` declare the explicit
named cancellation-cause recipe: client cancellation (two legacy/new inputs),
external cancellation (two target/requester pairs), inherited external
cancellation (three target/requester pairs), and parent-to-child cancellation.
The recipe registers the same four original named workflows as the file's
existing strict replay helper. The workflows and parameter loops are unchanged.

Both original transfer-type round trips declare their explicit default-converter
recipe, registering `intTestTransferWorkflow` and
`intTestTransferActivityWorkflow`. Automatic original transfer conversion and
private-field checks remain intact. Their helper still creates the original
client/worker. Capture alone installs a declared fixture observer with a getter
for that exact owned client. Explicit deferred staging runs after worker shutdown
but before the original deferred client close; publication still waits for test
cleanup success. No suite-client replacement or payload rewriting is introduced.

## Activity-info and history identity fixtures

Seven further named original standard-fixture methods declare export:
`TestInspectActivityInfo`, `TestInspectActivityInfoLocalActivityWorkerOnly`,
`TestInspectLocalActivityInfo`,
`TestInspectLocalActivityInfoLocalActivityWorkerOnly`,
`TestClientGetNotFollowingRuns`, `TestRootWorkflow`, and `TestHistoryLength`.
Both inspector workflows use their original activity/local-activity info
implementations; the local-only worker option changes polling, not the workflow
or converter. The intentionally unserviced remote activity remains the original
timeout case. Continue-as-new and root/child identity cases preserve original
concrete execution links, while `HistoryLengths` retains alternating normal and
local activities and its recorded history-length observations. Declarations
remain distinct from strict replay validation.

Three more standard-fixture declarations cover `TestClientFromActivity`,
`TestGracefulActivityCompletion`, and `TestEndToEndLatencyMetrics`. Their original
registered implementations use ordinary/local activities; activity-client
visibility calls and metrics assertions remain outside workflow replay.
Graceful-stop capture preserves the original open prefix after the activity
completes without restarting the stopped worker to manufacture a closed history.

## Local test-environment receiver audit

The discovery command records exact local constructor/start bindings without
changing dispositions. A separately reviewed group of 114 baseline candidates
has every discovered start bound to a local SDK `NewTestWorkflowEnvironment`,
with SDK constructor and mock-workflow-service provenance:

| Source | Individually bound definitions |
|---|---:|
| `internal/serialization_context_test.go` | 16 |
| `internal/session_test.go` | 17 |
| `internal/internal_workflow_testsuite_test.go` | 81 |

The implementation constructs `TestWorkflowEnvironment` in
`internal/workflow_testsuite.go` and installs a mock clock and workflow service
in `internal/internal_workflow_testsuite.go`. These specific starts do not
produce real-server histories. The audit preserves each definition's source,
constructor and start locations; other methods in these files are not covered
by this conclusion. No unit workflow is rewritten into an integration fixture.

A further 112 individually witnessed definitions use an explicitly declared
`WorkflowTestSuite` in the internal package, or an imported
`go.temporal.io/sdk/testsuite.WorkflowTestSuite`. The public type is an alias of
the same internal mock-backed suite (`testsuite/testsuite.go`). These records
include lexical owner types/imports as well as constructor/start locations;
shadowed import aliases and opaque constructors remain unresolved. Combined
with the earlier reviewed unit cases, these are evidence-backed non-server
starts, not a file-wide exclusion or a reason to replace the tested environment.

## Named shared-client fixtures

`DynamicWorkflowTestSuite.TestBasicDynamicWorkflowActivity` retains the original
dynamic handler and default options. The two `AsyncBindingsTestSuite` methods
retain `EmptyWorkflowDefinitionFactory`, `SingleActivityWorkflowDefinitionFactory`,
their `"empty"`/`"singleActivity"` registration names and original `ChildWorkflow`.
Each suite declares capture locally and stages before closing its original
client. Observation is configured before namespace setup because readiness
probing may create that same client; bootstrap RPCs do not acquire test ownership.

The dynamic versioning method remains a separate configuration review: it uses
`EmptyDynamic` with `LoadDynamicRuntimeOptions`, rather than the opted-in basic
dynamic handler. Do not infer its recipe from the shared suite.

`IntegrationTestSuite.TestHeaderCodec` is a concrete payload-restoration blocker,
not a blanket codec exclusion. Its original client uses threshold-1 external
storage and context-signed, compressed headers; its original replayer reuses
the populated memory driver and context propagator. Export requires retaining
the original referenced payload bytes and keys and restoring the exact converter,
driver and propagator. The current trusted-corpus sidecar contract rejects
external payload restoration. No inline replacement or re-encoding is approved.

## Non-producing and mocked RPC definitions

The following additional source reviews are definition-specific. They do not
exclude neighboring methods merely because they share a suite or file:

- Five main integration replay methods (`TestActivityCancelUsingReplay`,
  `TestActivityStartedAtSameTimeAsTimerCancel_Replay`,
  `TestCancelTimerAfterActivity_Replay`,
  `TestWorkflowWithParallelLocalActivitiesUsingReplay`, and
  `TestWorkflowWithParallelSideEffectsUsingReplay`) only consume committed JSON
  histories. They create no new workflow executions.
- `TestNoVersioningBehaviorPanics` only checks versioning registration panics
  and worker start/stop; `TestNumPollersCounter` only observes poller gauges.
- `TestScheduleCalendarDefault` remains paused. `TestScheduleCreateDuplicate`
  and `TestSchedulePause` use empty tick specifications and no trigger/backfill.
  The action helper only constructs metadata, so these three methods produce
  no scheduled workflow actions.
- 51 reviewed `workflowRunSuite`/`workflowClientTestSuite` definitions in
  `internal/internal_workflow_client_test.go` use the original suite clients
  created by `NewServiceClient` over injected `MockWorkflowServiceClient`
  objects with nil transport connections. Their converter-specific replacements
  retain the same mock; local `client` variables are explicit type assertions
  of that client. Each record preserves its start/expectation locations and
  source hash. Mock start responses and fabricated histories are not server
  recordings.
- Two `mocks/mock_test.go` client/reset methods use explicit testify mock
  objects. The two start/update-with-start serialization-context methods use
  `newSerCtxMockClient`. The standalone update-result-timeout and stored-result
  methods construct a gomock service locally. The empty-page iterator method
  consumes a fabricated mock response. None creates a real Temporal execution.
- The three payload-codec gRPC-interceptor methods use `startTestGRPCServer`.
  Its local `testGRPCServer.StartWorkflowExecution` only stores the request
  and returns an empty response. An actual socket does not make this a Temporal
  server or a source of workflow histories.
- Three `ScalableTaskPollerSuite` methods inspect slot-supplier fields,
  concurrent gauge publication and poller initialization panics. They exercise
  local callbacks/probe pollers, not workflow execution.

Ten further local-environment methods were reviewed manually because they
reassign `env`: `TestWorkflowIDInsideTestWorkflow`, `Test_ChildWithChild`,
`Test_MockActivityWait`, `Test_MockActivityWaitFn`, `Test_MockUpsertMemo`,
`Test_MockUpsertSearchAttributes`, `Test_MockUpsertTypedSearchAttributes`,
`Test_MockWorkflowWait`, `Test_WorkflowHeartbeatMock`, and
`Test_WorkflowRegistration`. Every initialization/reassignment in each method
constructs the original SDK in-memory environment. The lexical discovery
remains conservative about reassignment; these explicit source reviews are
not a general alias-interpreter or automatic exclusion rule.

Five additional original definitions unconditionally skip before test-body
work: the replay-suite history generator, `TestGrpcMessageTooLarge`,
`TestStandaloneActivityHeartbeatDetailsRegression`, `TestReachabilityVersions`,
and `TestReachabilityVersionsWithRules`. Their original skip statements and
reasons remain intact. They are not opted in by deleting gates or manufacturing
executions.

## Cancellation and child-transition regressions

Eight original default-fixture methods declare export: `TestActivityCancelRepro`,
`TestActivityStartedAtSameTimeAsTimerCancel`,
`TestCancelChildAndExecuteActivityRace`,
`TestCancelChildWorkflowAndParentWorkflow`,
`TestCancelChildWorkflowUnusualTransitions`,
`TestCantStartChildAfterBeingCancelled`,
`TestChildWorkflowDuplicateGetExecutionStuck_Regression`, and
`TestChildWorkflowDuplicatePanic_Regression`.
Their original named implementations and child functions are registered by
`Workflows.register`; they use the existing converter/interceptor/alias recipe.
Original test waits, activity task queues, cancellation ordering and duplicate
child IDs remain unchanged. Successful declarations do not establish captured
or replayed history counts; retain no-completed-task omissions and actual
per-execution replay outcomes separately.

Twelve further helper-driven unit definitions have explicit in-memory
provenance. The five `TestWorkflowDuplicateIDDedup*` methods call
`duplicateIDDedup`, whose local `WorkflowTestSuite` constructs the sole
environment before executing its update workflow. Six `TestWorkflowEnvPlugin*`
methods construct through `newEnvPluginWorkflowEnv`, which returns a local
`TestWorkflowEnvironment` configured with original plugin options.
`TestVariousActivitySchedulingOption` calls two helpers that each construct
a local environment, including its original test data converter. These exact
helper paths produce mock-backed unit executions, not real-server histories;
the misleading "dev server" comment in the duplicate-update helper does not
override the constructor evidence.

Additional inspected non-server paths include the two Nexus JSON-replay methods
in `test/replaytests/replay_test.go`; four signal-limit tests using
`newSignalLimitTestClient`; and three signal-link tests using
`newSignalLinkTestClient`. Both client helpers inject a gomock workflow service
with a nil transport connection. `TestTransferTypesMockClientWorkflowInput`
likewise uses `newTransferTestClient`, while
`TestNexusBackedWorkflowStartSerializationContext` constructs its mock explicitly.
`TestSystemNexusMock`, the Nexus failure-converter test-environment method and
the two system-Nexus workflow-service methods execute local SDK environments or
dispatchers with injected callbacks, not Temporal server histories.

`TestDoubleStartGuard`, `TestStartUpdateWithStartWorkflowGuards` and the
Go-1.27-gated `TestNexusClientStartWorkflow` return local validation errors before
the execution callback. The lazy client in the update-with-start guard test
only constructs start-operation options. The source build constraint is
recorded separately; no newer-toolchain execution is claimed.
`Test_ApplicationError_Pointer`, `TestNexusClientStartWorkflowSmoke` and
`TestNexusDynamicWorkflowTestEnvironmentCancel` each construct explicit
mock-backed SDK environments, including the nested backing Nexus workflow.
These are individual constructor/guard reviews, not a blanket Nexus exclusion.

## Timeout, heartbeat-failure and local-activity scenarios

Seven named default-fixture methods declare export: `TestActivityTimeoutsWorkflow`,
`TestEndToEndLatencyOnFailureMetrics`, `TestWorkflowWithLocalActivityStartToClose`,
`TestWorkflowWithParallelLongLocalActivityAndHeartbeat`, and the three
`TestLongRunningActivityWithHBAnd*RpcDeadline` methods. They preserve original
activity options, local-activity retries, traffic-controller heartbeat failures
and metrics assertions. The original parallel-local-activity method does no work
when the cache is disabled; a passing no-cache test is not counted as a recording.
The activity-options test's invalid-option executions can have no completed
workflow task; keep those omissions and concrete identities explicit.
