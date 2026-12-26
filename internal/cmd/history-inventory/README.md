# Go history discovery

From the SDK root:

```sh
go run ./internal/cmd/history-inventory \
  -output .build/history-corpus/inventory/discovery.json
```

The command independently enumerates tracked and nonignored Go sources in every
`go.mod` boundary. It records each test declaration, its discoverable suite
runner, source references, named `Run` scopes and literal table names, local and
embedded-suite helper traversal, client/workflow starts, schedule trigger/backfill
configuration, shared-suite bootstrap starts, workflow registrations and
unresolved dispatch.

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
