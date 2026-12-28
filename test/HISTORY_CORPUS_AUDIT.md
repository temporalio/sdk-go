# Replay-corpus source accounting

Source accounting is independent of capture selection and replay success.
An undeclared test is not an exclusion, a declaration is not a recording,
and a passing original test is not evidence that its history replays.

## Inventory the producing revision

Run from the repository root:

```sh
go run ./internal/cmd/history-inventory \
  -revision v1.53.0 \
  -output .build/history-corpus/inventory/v1.53.0.json

go run ./internal/cmd/history-inventory -declarations
python3 test/history-corpus.py selection
```

The first command discovers the committed revision independently across its
modules, including suite methods, tests without direct start calls, examples,
benchmarks, build-gated source, helper-driven starts and table/subtest syntax.
The latter commands derive capture configuration from original first-statement
declarations. Do not use declarations as the discovery universe.

Use the full module-qualified inventory ID when joining evidence. A package
unit and an integration method can share a symbol, such as `TestRPCTimeout`.
Retain the source revision, original file/line and body hash for every decision.

## Review each definition and its variants

For every original definition, record one of the following with concrete evidence:

| Disposition | Required evidence |
|---|---|
| Original producer with validated cases | Original test outcome, concrete run IDs, raw history checksums and exact per-case producing/current replay receipts |
| Mixed producer outcomes | Individual passes and failures, exact errors and parameters; never a blanket test-level whitelist |
| Original runtime/unconditional skip | Original gate and actual skip receipt when run; no invented history or replay pass |
| No workflow producer | Original calls and helper/fixture bindings proving metadata-only, standalone-activity, mock-service, in-memory or replay-only behavior |
| No qualifying history in this invocation | Concrete collection evidence, such as a start with no completed workflow task or an active schedule with no observed action |
| Reconstruction or scope decision | Exact original implementation/configuration/lifetime dependency and the missing supported hook; not an approved exclusion |
| Unreviewed | Explicitly unresolved; never included in exclusion or validation totals |

An action descriptor, registered workflow, poller, namespace, worker heartbeat or
real server does not itself prove a workflow ran. Conversely, absence of a
direct `ExecuteWorkflow` call does not prove a non-producer: follow original
helpers, operation handlers, schedules and shared fixture setup.

Preserve original table/loop inputs and nested test identities. Runtime logs
identify actual `testing.T` instances; loops without `t.Run` keep their original
test identity and distinct concrete executions/payloads. Do not invent subtest
names or evaluate an arbitrary test program to infer missing parameters.

## Preserve original implementations

Historical generation uses the actual released SDK and that revision's original
tests/workflows. Backport capture plumbing and compatible replay factories only.
Do not replace an old workflow with a current one, copy a method-local workflow
body into a named substitute, or alter original waits, inputs, worker options or
capability gates to make a recording pass.

The registration adapter can invoke an original registration-only helper and
retain its workflows, activity aliases/options and Nexus service registrations
without running activities or Nexus handlers. It is not a test-body interpreter:
unsupported operations remain fail-closed. Method-local implementations that
cannot be obtained through an original callable factory need a separate reviewed
reconstruction decision.

Factories reconstruct the original required converters, interceptors, plugins,
context propagation, aliases and initial test configuration. A codec that changes
state during live retries, an endpoint captured by a closure, or different
implementations registered under one workflow type must not be guessed from the
current process's defaults.

## Keep receipts separate from policy

Use the canonical build tool from `internal/cmd/build`. Give each phase its own
`-log-dir` so a later helper/capture/replay invocation cannot overwrite its Go JSON
receipt. Check source/factory identity and the resolved SDK directory/version.
If HEAD advances, reconstruct the recorded committed test sources rather than
asserting their revision for different compiled code.

Capture stages only passing original tests and omits starts without a completed
workflow task. Preserve raw histories, original payload bytes, all fresh variants
and aggregate nonzero commands. A producing failure is not a candidate regression;
a candidate-only failure is not an expected exception without review.

Structural publication comparison happens after exact replay validation.
When workflow/configuration dependency equivalence is unresolved, retain the
original execution and explain the unresolved dependency. Do not add a
collection-time baseline, defer knob or runtime replay whitelist.

### Approved case-scoped publication exclusion

The user approved excluding only recorded case
`ea3a44a35433267877c1070feb7680c5bf7fcf8099c1018a2d1638c6db34086b`
from `TestIntegrationSuite/TestCancelTimerViaDeferAfterWFTFailure`,
history SHA-256
`0eb7196ca23225a22b6b1cf928bd9da91bf8577ae2a224035c807cb656c04c83`.
Its original v1.53.0 workflow increments process-global `cancelTimerDeferCount`
and intentionally panics on the first value; live retry depends on the advanced
process state. This approval is not a test-wide exclusion or permission to seed
that counter, change the live test, modify history, or suppress strict replay.
Preserve the raw case, both failure receipts and nonzero aggregate results.
The search-attribute replay mismatches have no exclusion approval.

### Prospective export suspensions

History export is suspended for both original definitions
`TestWorkflowTypedSearchAttributes` and
`TestSignalWithStartWorkflowTypedSearchAttributes`, covering their sleep and
no-sleep executions. Neither declares `exportHistory`; the ordinary live tests,
parameter loops and assertions still run unchanged.

This prospective test-level suspension is separate from historical case
classification. It does not turn prior no-sleep replay failures into passes or
runtime exceptions, invalidate passing historical variants, delete recordings,
or remove `UpsertTypedSearchAttributesWorkflow` from the reusable replay factory.
The original source revision `5c881a4c9b5e729968ff4a6229a47860f4409ad0`
and recorded factory `47faf5865c22e39df35630bf5d9bce32df094ba1` remain
available for exact historical reconstruction/replay. SDK-local reproduction
instructions and original four-case probes are retained under
`.build/history-corpus/search-attribute-investigation/`.

See [operations](HISTORY_CORPUS.md) and
[coverage boundaries](HISTORY_CORPUS_COVERAGE.md) for supported hooks and
configuration-specific constraints. Generated experiment receipts and accounting
belong under the ignored `.build/history-corpus/` staging root; they are not a
replacement selector or a failure allowlist.
