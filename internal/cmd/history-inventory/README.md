# Go history discovery

From the SDK root:

```sh
go run ./internal/cmd/history-inventory \
  -output .build/history-corpus/inventory/discovery.json
```

For an independent census of an original published source revision, including
tests without direct starts and helper/table syntax:

```sh
go run ./internal/cmd/history-inventory -revision v1.53.0 \
  -output .build/history-corpus/release-audit/v1.53.0-inventory.json
```

This reads the committed tree and blobs, not a backported checkout, working edits
or an archive's enclosing Git repository. An explicit `-revision HEAD` also
means committed bytes. Omitting the flag preserves working-tree discovery.
The full census also records Go examples, fuzz targets and benchmarks with
separate `kind` values, signatures, build-version gates and source-body hashes.
Their presence is not a claim that normal tests execute benchmarks or examples
without output directives. Join concrete runtime events and retain unmatched
started instances explicitly rather than inventing a pass.

`workflow_literal_bindings` links workflow-registration arguments to original
inline or compiler-bound local function implementations, retaining lifecycle
scope. Activity callbacks, shadowed named functions, reassigned variables and
address-escaped bindings are not reported as proven workflow literals. Shared
suite registrations are not evidence that every test executes those workflows.
These records identify factory-review points; they do not approve exclusions or
authorize copying original workflow bodies into replacement implementations.
Method-local captures retain the original binding name and declaration location;
their values are not evaluated, guessed or replaced by this source inventory.

For the exact maintained export selection, without running tests:

```sh
go run ./internal/cmd/history-inventory -declarations -revision HEAD
```

This parses first-statement `exportHistory` calls, their actual suite runners and
default/explicit recipe constants. Omit `-revision` to inspect working edits.
Late declarations and unresolved recipes/runners fail closed. The Python
selection/sampling driver uses this committed-source output; no current central
method-name list is maintained.

The command independently enumerates tracked and nonignored Go sources in every
`go.mod` boundary. It records each test declaration, its discoverable suite
runner, source references, named `Run` scopes and literal table names, local and
embedded-suite helper traversal, client/workflow starts, schedule trigger/backfill
configuration, shared-suite bootstrap starts, workflow registrations and
unresolved dispatch.

`local_environment_bindings` links a direct `ExecuteWorkflow` call to its exact
lexical `NewTestWorkflowEnvironment` constructor. Shadowed clients, reassigned
bindings and address-escaped bindings are not linked. These are constructor/use
witnesses, not automatic exclusions: confirm SDK constructor ownership and the
mock-service implementation before accounting for a row as in-memory-only.
For locally declared constructor owners, the witnesses also report the explicit
Go type and resolved import path. A shadowed package alias or opaque factory
does not establish SDK ownership. No whole-program type inference is attempted.
Bindings use `go/types` objects, not the deprecated parser object resolver.
Files are not required to type-check independently: unresolved types/imports
remain unproven, and only bindings actually recorded by the compiler are emitted.

Shared `SetupSuite`/`TearDownSuite` starts are not attributed as test-body starts.
For example, namespace-readiness bootstrap does not make a metadata-only schedule
Create test a workflow-producing test. Trigger, Backfill and creation-time
ScheduleBackfill are independent action-producing paths.

This is an evidence inventory, **not** a workflow interpreter or an automatic
exclusion policy. In particular:

- No resolved start is not proof of no production through an external or dynamic
  helper. Unresolved ownership remains a review item.
- A reachable function literal is not automatically classified as the workflow.
- Literal table names are reported as syntax evidence, not invented combinations
  for dynamic variant expressions.
- Opt-in declarations do not imply runtime coverage. Join actual manifests and
  per-case receipts by source revision and recorded test identity.
- A parse error or undiscovered suite runner is visible in the output and must
  not silently drop a test.

The regression test exercises embedded helper-driven starts, schedule actions
beyond direct starts, metadata-only Create, shared bootstrap separation, and
positional/keyed named variants.
