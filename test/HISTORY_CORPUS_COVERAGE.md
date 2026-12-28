# Replay-corpus coverage boundaries

An opt-in is a configuration declaration, not evidence of a recording or replay
pass. Count these separately:

- **Opted in:** an original test method declares `ts.exportHistory()` as its
  first statement (with an explicit recipe when needed), and the recipe
  registers its original workflows.
- **Current validated:** a history recorded from committed current sources
  passed replay on the current SDK.
- **Release validated:** a history recorded using a released SDK and its original
  committed test sources passed producing replay and current-SDK replay.

Use manifests and per-case receipts for validated counts. Do not infer release
validation from the presence of the same method name in an older tag. Failed
producing cases, skipped tests and executions without completed workflow tasks
do not count as cross-validated cases.

## Configured integration coverage

The current checkout has 309 `IntegrationTestSuite` methods across its test
files. The 166 explicit integration opt-ins comprise:

| Source | Original definitions | Opted in | Scenario families |
|---|---:|---:|---|
| `integration_test.go` | 266 | 144 | Activities, retries/timeouts/heartbeats, async completion, sessions, cancellation, queries, workflow ID reuse/conflict, children and parent-close policies, continue-as-new/retry/cron, context propagation, side effects/version markers, search attributes, reset, updates, update-with-start and server-created schedule actions |
| `event_groups_test.go` | 20 | 16 | Commands, local activity backoff/cancel, child/external operations, scope/nesting/re-entry/concurrency, aggregation, implicit update groups, labels and continue-as-new |
| Other files extending `IntegrationTestSuite` | 23 | 6 | Named cancellation-cause workflows and transfer-type round trips; remaining fixtures still need individual review |

In addition, `WorkerHeartbeatTestSuite.TestWorkerHeartbeatBasic` has an explicit
suite-client owner and separate default-converter factory. Its body registers
`workflowWithBlockingActivity`/`blockingActivity`; it changes poller/caching and
heartbeat settings, not workflow conversion or interceptors. The Nexus service
registered for worker-heartbeat metrics does not supply this workflow's commands.
Four further methods have individually reviewed entries using the same default
conversion and named-workflow factory: `TestWorkerHeartbeatWithActivityInFlight`
(`workflowWithBlockingActivity`), `TestWorkerHeartbeatMultipleWorkers`
(`simpleWorkflow`, both goroutines joined by `WaitGroup` before return),
`TestWorkerHeartbeatFailureMetrics` (`workflowWithFailingActivity`, activity-only
call counter), and `TestWorkerHeartbeatWorkflowTaskProcessed` (`simpleWorkflow`,
three awaited runs). Opt-in status still does not establish runtime success.

Two other shared-client fixture roots now have explicit lifecycle owners:
`DynamicWorkflowTestSuite.TestBasicDynamicWorkflowActivity` registers the
original `DynamicWorkflow` dynamic handler, and the two `AsyncBindingsTestSuite`
methods register the original asynchronous definition factories and child.
Observation is installed before namespace initialization can construct the
original suite client. Bootstrap starts remain ownerless. The original worker
setup/stop operations are unchanged, and replay uses separate exact factories.

### Remaining heartbeat-method accounting

All entries refer to original methods in `worker_heartbeat_test.go`.

| Original method | Concrete source behavior and disposition |
|---|---|
| `TestWorkerHeartbeatDeploymentVersion` | Registers `simpleWorkflow` and starts a versioned worker, but only queries worker metadata; no workflow start |
| `TestWorkerHeartbeatDisabled` | Separate disabled-heartbeat client/worker and `ListWorkers` assertions; no workflow start |
| `TestWorkerPollCompleteOnShutdown` | Separate RPC-observing client and poll/shutdown assertions; no workflow start |
| `TestStandaloneActivityCancelDeliveredWithoutActivityHeartbeat` | `newWorkerCommandClient` and standalone `ExecuteActivity`/cancel/describe; no workflow execution to export |
| `TestWorkerHeartbeatStickyCacheMiss` | Local `cacheMissWorkflow` captures local `cacheMissActivity`; original literal cannot be imported by the named-function factory. Requires a separately reviewed original-literal reconstruction approach, not a rewritten workflow |
| `TestWorkerHeartbeatResourceBasedTuner` | Local `tunerWorkflow` registered as `"tunerWorkflow"`; needs original-literal reconstruction, not an inferred named substitute |
| `TestWorkerHeartbeatSysInfoProviderWithoutResourceTuner` | Local `sysInfoWorkflow` registered as `"sysInfoWorkflow"`; same specific original-literal boundary |
| `TestWorkerHeartbeatWorkflowTaskFailureMetrics` | Original `failingWorkflow` reads `failingWorkflowShouldFail`, which the test changes during execution; no static global-state replay assumption is approved |
| `TestWorkerHeartbeatPlugins` | Declares the explicit plugin recipe. Its alternate-client callback appends the existing owner's observer; the recipe retains all three original Name/Version-only plugins and named `simpleWorkflow`. No converter/interceptor inference |
| `TestActivityCancelDeliveredWithoutHeartbeat` | Declares the explicit worker-command recipe for original `workerCommandCancelActivityWorkflow`. The separate capability-gated client appends observation after its original command-polling gRPC interceptor; cleanup and command bootstrap are unchanged |
| `TestWorkerHeartbeatStorageDrivers` | Named `simpleWorkflow` has no arguments and returns `"hello"`; the original storage client leaves the threshold at its 256 KiB default (`internal/extstore/extstore.go`). A bounded alternate-client capture can be eligible only with an explicit no-external-reference audit of every payload; do not infer a blanket storage exclusion or bypass the configured drivers. Any reference requires original payload retention/restoration before replay |

### Individually reviewed default-fixture additions

These original methods use `startWorker()` without per-test converter,
interceptor or registration replacement, and the integration factory uses their
original `Workflows.register` entries:

| Method | Original workflow/configuration evidence |
|---|---|
| `TestCancellationWithOptions` | `Basic`; cancel request reason and concrete first-run ID, no worker configuration change |
| `TestAwaitWithTimeoutConditionAlreadyTrue` | `AwaitWithTimeoutConditionAlreadyTrue`; already-true predicate, no timer/fixture override |
| `TestAwaitWithTimeoutTimerNotCancelledByDefault` | `AwaitWithTimeoutCancelTimerOnCondition`; recorded SDK flags select the original timer behavior |
| `TestAwaitWithOptionsTimeout` | `AwaitWithOptions`; default-converter timer summary payload |
| `TestSelectorNoBlock` | `SelectorBlockSignal`; original registered `Prefix_ToUpper` normal activity name |
| `TestWorkflowLocalVar` | `WorkflowLocalVar`, parent/child and continue-as-new helpers; workflow-local state, query/update/signal handlers, no process-global state substitution |

These reviews establish factory/ownership eligibility, not runtime success.
`TestAwaitWithTimeoutCancelTimerOnCondition` and the three
`TestUpsertMemoFromNil`, `TestUpsertMemoFromEmptyMap`,
`TestUpsertMemoWithExistingMemo` methods contain unconditional original skips.
Their skip statements remain unchanged; no recordings are inferred from the
start syntax below those skips. `TestWorkflowTaskCompletionPagination` uses the
default fixture with a 10-second deadlock timeout and a roughly 5 MiB completion,
and conditionally skips on the server capability. It remains a separate bounded
large-payload validation candidate, not an architectural exclusion.

The 247 test-local declarations are the sole maintained selection source.
Prospective export is suspended for `TestWorkflowTypedSearchAttributes` and
`TestSignalWithStartWorkflowTypedSearchAttributes`, including all sleep/no-sleep
inputs. Their original live tests, assertions and historical replay registration
remain intact; prior recordings and strict failures are not reclassified.
The additional standalone `TestNexusWorkflowRunOperation` uses its original
`newTestContext` client/worker lifecycle and named `waitForCancelWorkflow`,
with a separate no-interceptor replay factory. It is not a method on a suite.
`ExternalStorageTestSuite.TestNoStorageWhenBelowThreshold` is independently
declared with its original named small-payload workflow and a plain factory.
The original test asserts that no storage operations occurred; this does not
claim opaque-reference or sidecar coverage for the other storage scenarios.
The five `WorkflowRandomTestSuite` methods preserve original named implementations
for run IDs, reset points and continue-as-new. `WorkflowReadOnlyTestSuite.TestIsReadOnly`
preserves its original named workflow, recorder initialization and plugin.
These factories are staged only when the producing revision contains the
corresponding original fixture files; missing original methods remain reported.
The five named `WorkerTunerTestSuite` scenarios reuse the original workflow and
activity registration routines, without the integration fixture's tracing or
context propagators. Original repeated small-slot invocations remain separate
executions, not collection-time duplicates.
Additional integration declarations retain the original activity pause/reset,
cache-eviction variants, partial-history fuzzer, string-named local activity,
query-validation and retry-options cases. Active calendar/cron spec tests are
observed without forcing an action; a passing invocation with no action remains
distinct from validated workflow coverage.
Five legacy worker-versioning scenarios and two deployment build-ID/session
scenarios keep the same original named implementations across workers. Their
plain factories preserve original workflow aliases and versioning behavior.
This does not select an arbitrary V1/V2 implementation for the remaining
deployment cases that register different code under one workflow type.
The two query-boundary tests retain their original named workflows, including
the original real-server no-command task response. The serialization-context
end-to-end test uses its original signing codec and stages before its alternate
client closes; no external storage or endpoint-dependent codec selector is
substituted.
The additional named restart/heartbeat/query/interceptor scenarios retain
original test behavior. Determinism diagnostics explicitly reconstruct their
original initial `forcedNonDeterminismCounter=0`; later injected query faults
are not copied into fresh replay initialization. Every actual replay failure
still remains nonzero and case-specific.
The remaining three Event Groups methods use their original custom converter,
zlib codec or worker interceptor in separate recipes, with original owned-client
cleanup order retained. The dynamic versioning case preserves `EmptyDynamic`
and the original workflow-type-based runtime-options callback.
Original session-worker shutdown/failure, child/update reset, sticky-cache,
resource-slot and metering scenarios remain normal tests with opt-in capture.
The original initial `shouldEmitCommand=true` setting is reconstructed for its
determinism diagnostic; no later injected fault state is guessed during replay.
Root integration telemetry scenarios preserve the original SDK tracing
interceptors, provider setup and explicit message/baggage options in named
recipes. Separate contrib test modules remain a different capture-registry
boundary, not silently replaced by these root workflows.
The standalone Nexus factory invokes the original registration helper through
the registration adapter, retaining its original anonymous backing workflows
without copying their bodies or executing handlers. Heartbeat storage-driver
metadata uses the original small named workflow; this is not opaque-payload
sidecar coverage.
`history-inventory -declarations` parses their actual suite runners, method names,
and default/explicit recipe identifiers. Factories register named original
implementations, including helpers used by children/successors; opting in never
rewrites a test body or reconstructs a missing workflow.

Start RPCs record the actual `testing.T` name, including nested `ts.Run` scopes.
Children and successor runs retain that identity. A nested subtest with no
successful start contributes no execution, while multiple workflow runs in one
test can contribute multiple histories. Definition counts group by the suite
method; instance counts use the full recorded test identity.

## Uncovered or intentionally bounded areas

These are remaining coverage gaps, not claims that these SDK features cannot be
replayed:

| Suite/scenario | Current boundary and needed follow-up |
|---|---|
| Standalone Nexus tests and Temporal-backed Nexus integration scenarios | Several workflows are inline closures capturing randomized endpoint names, or read mutable `temporalOpEndpoint` state. They need an explicitly reconstructible original factory/configuration and observation of their actual clients; substituting a new workflow or inferring commands from history is not acceptable. |
| Event Group codec/custom-converter cases | Two use separate clients/converters outside the observed default client. Their original codec/converter must be represented in a separate compatible factory and their client lifecycle observed. |
| Event Group Nexus/interceptor cases | The Nexus workflow captures an endpoint in a closure; the interceptor case intentionally changes command groups. Neither uses the default factory configuration. |
| External storage and external-storage Nexus suites | Histories alone are insufficient. Capture/restore the actual in-memory payload objects and driver configuration before opting in; remote S3/GCS dependencies remain excluded. |
| Worker versioning/deployment, heartbeat and tuner suites | Different fixture roots and worker/client lifecycles; some change implementations under the same workflow name. Add case-specific faithful factories and hooks rather than treating the default factory as equivalent. |
| Dynamic workflows, internal bindings, random/read-only and payload-limit suites | Need individual factory/lifecycle review; some are inline or intentionally exercise invalid/nondeterministic workflow behavior. Large-payload cases also require an explicit artifact/runtime budget. |
| Newer cancellation-cause, stale-query and serialization-context files | Separate named/configured workflow sets; some are absent in older releases. Current-only support must not silently break the released-source factory boundary. |
| Time-skipping suites | Not eligible for this real-local-server corpus. |

An automated producing replay failure remains a failure even when a different
case from the same test method passes. Historical per-case exclusions require
explicit review, retain raw evidence, and never become a test-wide fresh-history
whitelist.

## Independent repository discovery

The suite summary above is not a repository-wide exclusion inventory. Run
`go run ./internal/cmd/history-inventory` as documented in
`internal/cmd/history-inventory/README.md` for per-declaration source references,
helper and action evidence across all current modules. Its unresolved rows are
review work, not exclusions justified by this category table.
