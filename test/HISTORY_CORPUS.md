# Local replay corpus

The integration suite can opt in to capturing histories from a **real local
Temporal server**. Normal tests neither fetch histories nor validate factories.
Time-skipping suites, remote servers, in-memory test environments, external
payload stores, and secrets are not supported.

## Fresh PR and release gate

From a clean committed SDK checkout:

```sh
PYTHONDONTWRITEBYTECODE=1 python3 test/history-fresh.py run \
  --output .build/history-corpus/fresh-release
```

This is the canonical nonpublishing entrypoint intended for PR and release
validation. The output directory must not exist. It discovers the full committed
test-local export selection, verifies the integration module resolves to this
checkout's SDK, exports from the canonical race-enabled real dev-server runner,
then strictly replays **every fresh original before deduplication** against that
same SDK build. It neither fetches a corpus nor uses a pin, comparator, publisher
or expected-failure list. It validates the checkout build, not a published module
zip or an older SDK release.

`run.json`, `summary.json`, structured test logs, per-invocation `collection/`
receipts and original cases remain under the ignored output directory.
Successful selected tests require completed collection receipts, whose traversal
and exported-file counts must reconcile. Zero-history invocations explicitly
report no observed starts/actions or no completed workflow task; these are
invocation evidence, not permanent source-level exclusions. Original live-test
skips are reported separately. Empty export, missing outcomes/receipts, incomplete
collection, corruption and any skipped, missing or failed replay case fail closed.
No automatic reviewed-case policy is applied.

The fork-safe `fresh-history-replay` CI job invokes this same command without
secrets and does not upload raw histories, payloads or logs. `Required PR Checks`
requires this job's result to be `success`, including failure when it is skipped
or cancelled. The existing intentional Cloud skip on forks is unchanged.
Existing local evidence can be rechecked without recording or publishing:

```sh
python3 test/history-fresh.py verify .build/history-corpus/fresh-release
```

## Approved corpus replay in CI

The independent `history-replay` CI job checks out
`temporalio/sdk-history-corpus` at the exact commit in `.github/history-corpus-revision`.
The pin must contain exactly one 40-character lowercase commit SHA; a missing
or invalid pin fails the job. Moving branches/tags and empty/disabled replay
successes are not supported.

```sh
python3 .github/scripts/history_ci.py fetch-sources /path/to/sdk-history-corpus/go
python3 .github/scripts/history_ci.py replay /path/to/sdk-history-corpus/go
```

The trusted index enumerates all manifests and original history checksums.
Replay fetches only recorded SDK commits from the fixed public SDK repository,
reconstructs original released tests plus their exact compatible replay recipes,
and replaces only the SDK module with this checkout. It invokes the canonical
race-enabled replay test, checks loaded/compiled SDK identity and requires one
pass for every indexed case. Missing sources, payload references requiring
unsupported restoration, corruption, absent completed tasks and any skipped or
failed case are fatal. No server, export, expected-failure list or broad skip is
part of this job. Use only a reviewed corpus: replay executes its recorded
test-source code in an isolated runner.

For corpus publication, the same command with `--producing` first checks the
original producing SDK and then this checkout, using identical staged bytes.
Activation requires the exact replay-factory commit to have a durable public
SDK ref, followed by the reviewed corpus import/commit, followed by its exact
SDK pin. Until those refs exist the CI change is not ready to land; never invent
a SHA or suppress the job to make it appear validated.

## Capture

Commit the test sources and factory first. To capture the **entire checked-in
selection**, run from the repository root:

```sh
ROOT="$(git rev-parse --show-toplevel)"
RUN="$(python3 "$ROOT/test/history-corpus.py" selection)"
cd "$ROOT/internal/cmd/build"
TEMPORAL_TEST_HISTORY_DIR="$ROOT/.build/history-corpus/cases/current-full" \
  go run . integration-test -dev-server -run "$RUN"
TEMPORAL_REPLAY_HISTORY_DIR="$ROOT/.build/history-corpus/cases/current-full" \
  go run . integration-test -run '^TestHistoryCorpusReplay$'
```

`selection` and released sampling derive the same committed test-local declarations. This command
does not silently narrow to a smoke set or run all unopted suite methods. Both
capture and replay must be checked: a successful normal capture does not imply a
successful producing replay. Keep any replay command's nonzero result and exact
per-case failures visible; do not turn a reviewed historical limitation into an
automatic fresh-history whitelist.

To capture a deliberately focused subset instead, from `internal/cmd/build`:

```sh
TEMPORAL_TEST_HISTORY_DIR="$PWD/../../../.build/history-corpus/cases/current" \
  go run . integration-test -dev-server \
  -run 'TestIntegrationSuite/^(TestBasic|TestContinueAsNew|TestSignalWorkflow)$'
```

Declare export as the first statement of the original test:

```go
func (ts *IntegrationTestSuite) TestExample() {
    ts.exportHistory()
    ts.startWorker()
    // Original test behavior.
}
```

There is no maintained method-name selection list. The helper uses the current
`testing.T` identity, is a no-op without `TEMPORAL_TEST_HISTORY_DIR`, and selects
the standard fixture's named `newHistoryCorpusReplayer` recipe. A nonstandard
fixture declares an explicit named recipe, for example
`ts.exportHistory(historyCorpusHeartbeatFactory)`. The recipe identifier is
stored unchanged in each manifest. The recipe must reconstruct the original
workflows and required configuration, including child and successor runs.
If strict producing replay rejects an original recording, retain its exact
error and raw case; do not add a runtime exception or claim a green cohort.
Standalone Nexus tests using the original `newTestContext` helper can declare
`exportHistory(t, historyCorpusNexusRunFactory)` first. The same observer/recipe
registry stages at `testing.T.Cleanup`, after original worker cleanups. The
maintained standalone test has no nested subtests. Declaration discovery rejects
direct standalone `t.Run` variants because the shared Go `-run` expression would
otherwise narrow them; those require a separately reviewed command group.
Configure converters, workflow aliases, interceptors and context propagators in
the factory when the workflow requires them. Tests changing implementations or
depending on mutable process globals need a separate reproducible factory before
opting in. Named recipes cover default and explicitly configured custom
conversion; opaque external-storage references remain unsupported and are
rejected. Inline/below-threshold storage scenarios do not establish payload
restoration support. The original `Workflows.register` and `Activities.register` routines
populate a replay registration adapter, preserving workflow registration options
and deriving activity aliases from the original activity registrations.
Remote-alias restoration is explicit for audited function-based workflows,
not a blanket rewrite of string activity names.
Activity implementations/options are retained, but never executed during replay;
struct prefixes are not mistaken for function aliases.
The factory preserves the suite's original two context propagators. Explicit
opt-ins cover activity retries/timeouts, cancellation, child workflows, local
activities, context propagation, side effects/version markers, typed search
attributes, signals, updates, start delay, and cron/continue-as-new successors.
Additional opt-ins cover sessions, asynchronous completion, ID reuse/conflict,
queries, reset, update-with-start, update ordering/handler lifecycle, and Event
Groups. See [coverage boundaries](HISTORY_CORPUS_COVERAGE.md) for the suite audit
and the distinction between configured, current-validated and release-validated
coverage.

Successful start, signal-with-start, update-with-start and reset RPC responses
supply concrete run IDs. Starts retain the actual nested `ts.Run` test identity;
children and successor runs inherit it. The suite fetches full paginated histories before the client closes and
follows recorded same-namespace children and continue-as-new, retry and cron successors.
Opted-in schedules require a successful creation and deletion, server creation
timestamp, creation request ID and an observed action count. Collection fully
paginates visibility inside that invocation fence, reconciles the complete count
and current RecentActions IDs, and fails on unknown, stale, extra or incomplete
attribution. The bounded RecentActions window is never treated as a complete
backfill listing. Per-case manifests include the schedule reconciliation receipt.
Metadata-only schedule creation is not opted in.

The declared heartbeat tests use their original named workflows and default
conversion without the integration suite's propagators.
Its suite-scoped client observer exists only during capture. Explicit per-test
begin/finish hooks bind ownership; the test-local declaration activates capture.
They retain nested test identities and drain
observed start RPCs before staging. Overlapping or changed ownership fails
capture instead of transferring executions to another test. Heartbeat timing,
worker identity and poller limits are unchanged; test bodies only gain the
declaration, and workflow bodies are unchanged.
For fixtures that create clients in setup, the capture-mode observer is installed
dormant before the first test statement and is activated only by the declaration.
Undeclared tests can run normally but contribute no exported executions.

Other clients created directly by tests and unregistered suite setup remain
unaccounted for until their fixture ownership and replay configuration are
reviewed. Their absence from capture is not an approved exclusion or proof of
non-producing behavior.

Executions without a completed workflow task are logged and omitted. Open
prefixes are retained without waiting for background executions. Only passing,
non-skipped tests publish; teardown and client cleanup failures suppress their
staged histories. Capture errors fail tests. Capture does not terminate workflows.

Each immutable case contains `manifest.json` and `history.json`, serialized from
the original fetched history without normalization or payload rewriting. Payload
bytes remain their original base64 values. Manifests record producing version,
test and factory identity, original source revision, committed factory revision,
namespace, workflow/run IDs, closure status and history SHA-256. Different
recordings remain fresh variants. No structural deduplication happens at capture.

## Replay

Compile the factory and workflows from the recorded source revision, not their
current equivalents. For cases produced from the current committed sources:

```sh
cd internal/cmd/build
TEMPORAL_REPLAY_HISTORY_DIR="$PWD/../../../.build/history-corpus/cases/current" \
  go run . integration-test -run '^TestHistoryCorpusReplay$'
```

Replay needs no running server. The runner validates source identity, schema,
factory and checksums; each case fails independently. No failures are whitelisted.
The `TEMPORAL_HISTORY_SOURCE_REVISION`, `TEMPORAL_HISTORY_FACTORY_REVISION` and
`TEMPORAL_HISTORY_SDK_VERSION` variables are reserved for the archive driver, which
resolves committed Git objects and copies the committed factory.

## Released SDK sampling

From the repository root, with Go satisfying the current `go.mod`, Python 3.12+
and Temporal CLI available:

```sh
python3 test/history-corpus.py sample v1.51.0 --dev-server
python3 test/history-corpus.py sample v1.52.0 --dev-server
python3 test/history-corpus.py sample v1.53.0 --dev-server
```

The driver extracts plain source archives under ignored
`.build/history-corpus/internal/sources` (the `internal` subtree also excludes
archived public packages from the repository's documentation-link scanner),
backports only client capture/teardown hooks and the compatible factory, and runs
the canonical build tool from that release. The archive contains the release's
actual SDK implementation and original test/workflow sources. It captures and
replays on that SDK, then replaces only the SDK module in the original test module
to replay with the current SDK. Both loaded SDK module directories are checked
against their intended sources, with ambient Go workspaces disabled. SDK module
identity, command logs, archive checksum and phase outcomes are staged alongside
the cases. Canonical JSON/plain test logs are copied separately after each phase,
so candidate replay cannot overwrite producing receipts. It never copies current
workflow implementations into old releases.
For declaration-based factories it adds capture-only first statements to the
original methods in the workspace archive and records both found and missing
original methods in `declaration-backport.json`. Released tags and existing
recordings are never edited. Older factory revisions with central maps remain
readable by the historical tooling; those maps are not maintained for current
suite export.
The default selection comes from first-statement `exportHistory` calls parsed
from committed Go test syntax, not a duplicate list; `--run` can narrow
the experiment. Each distinct factory revision gets its own source archive,
recordings, logs and report.
Only after both replay phases pass are cases copied into
`.build/history-corpus/validated/<factory-revision>/<release>`. The `cases` tree
contains fresh experimental recordings, including failures, and is not an import
or publication source.

Producing replay failures always fail automated sampling, including fresh-history
CI; there is no automatic expected-failure policy or partial-green result. For
an explicitly reviewed historical experiment, a separate selection may include
only cases with individual producing-pass receipts. Each still needs a current
SDK pass before publication. Preserve excluded histories and exact errors, and
leave the original producing run's nonzero outcome visible.

A version string alone is not source identity. Development snapshots can share a
released `SDKVersion`; distinguish them using the full producing source revision,
factory revision, checked module directory and SDK-under-test revision.

If compilation requires rewriting/slicing original workflows or substantial
harness changes, stop and obtain a decision rather than interpreting those
sources or substituting newer workflows. A failed phase remains `failed` in the
experiment report and its exact error remains in its log.

## Publication

Validate fresh variants on producing and current SDKs before central import.
The driver can emit a conservative publication plan:

```sh
python3 test/history-corpus.py publication-plan .build/history-corpus/validated \
  --output .build/history-corpus/publication-plan.json
```

This is a separate, non-mutating post-validation step. All cases are currently
kept with an explicit unresolved dependency-equivalence reason: Go structural
deduplication is not implemented. A whole-source or version match is not evidence
of workflow/configuration equivalence. Neither this tool nor tests modify the
central corpus repository.
