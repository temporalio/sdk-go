# Go history corpus

## Fresh export and replay

From a clean committed SDK checkout, using the Go version in `go.mod` and
Python 3.12 or later:

```sh
PYTHONDONTWRITEBYTECODE=1 python3 test/history-fresh.py run \
  --output .build/history-corpus/fresh-local
```

This is the same nonpublishing check that runs in `fresh-history-replay` CI.
It runs the normal race-enabled integration tests with export enabled and a
real local Temporal dev server, then strictly replays every exported history
against the checkout SDK. This job and approved replay are advisory; required
CI still runs the cached Ubuntu stable integration lane without export.
The output directory must not exist. The check does not
fetch the approved corpus or upload raw histories, payloads or logs.

Keep the output local. It contains raw cases, test logs, `run.json`,
and `summary.json`. A test can legitimately produce no history, for example if
no execution completed a workflow task. Capture failures, empty aggregate
export, corruption, and any missing, skipped or failed replay are fatal.
Recheck existing output with:

```sh
python3 test/history-fresh.py verify .build/history-corpus/fresh-local
```

## Opt a test into export

Add the declaration as the first statement of the original test:

```go
func (ts *IntegrationTestSuite) TestExample() {
    ts.exportHistory()
    // Original test body.
}
```

The declaration is a no-op without `TEMPORAL_TEST_HISTORY_DIR`. Use the
standard integration fixture's default recipe or pass an explicit named recipe
for a nonstandard fixture. An eligible standalone test passes its `testing.T`
and an explicit recipe to `exportHistory`. The recipe must reconstruct the
original registered workflows, aliases, converters, interceptors and context
propagators needed for replay. The approved replay archive builder resolves
declarations from the recorded factory revision; inspect them with:

```sh
go run ./internal/cmd/history-inventory -declarations -revision HEAD
```

Capture binds starts to concrete execution IDs and follows same-namespace child
and successor runs. Schedule collection reconciles observed actions with
visibility rather than treating the bounded `RecentActions` window as complete.
Only passing, non-skipped tests export, after teardown; capture errors fail the
test. Histories are not normalized or rewritten. Do not export secrets or use
remote servers, time-skipping environments or histories with opaque external
payload references.

To debug a subset from `internal/cmd/build`, use the canonical runner with
export enabled, then replay the original files without a server:

```sh
TEMPORAL_TEST_HISTORY_DIR="$PWD/../../../.build/history-corpus/cases/current" \
  go run . integration-test -dev-server -run 'TestIntegrationSuite/^TestBasic$'
TEMPORAL_REPLAY_HISTORY_DIR="$PWD/../../../.build/history-corpus/cases/current" \
  go run . integration-test -run '^TestHistoryCorpusReplay$'
```

Use an unused output path for capture so old cases cannot be mistaken for fresh
ones. This focused command does not replace the fresh gate.

## Approved corpus replay

The independent `history-replay` CI job checks out
`temporalio/sdk-history-corpus` at `main` and records the checked-out commit in
the job summary. Replay uses that same snapshot throughout the job. To reproduce
a run, check out the recorded commit before using the commands below from the
SDK root:

```sh
PYTHONDONTWRITEBYTECODE=1 python3 .github/scripts/history_ci.py \
  fetch-sources /path/to/sdk-history-corpus/go
PYTHONDONTWRITEBYTECODE=1 python3 .github/scripts/history_ci.py \
  replay /path/to/sdk-history-corpus/go
```

The runner validates the reviewed index and original bytes, fetches only the
recorded SDK commits, and uses `test/history-corpus.py` to prepare source
archives with the recorded compatible replay factories and their backports.
It replaces only the SDK module under test, checks the loaded and compiled SDK
identity, and requires one pass per indexed case. There is no server, export,
expected-failure list or broad skip. Use only a reviewed corpus: replay executes
its recorded test-source code.

For reviewed corpus imports, `replay --producing` checks the producing SDK
before the checkout SDK, using identical staged bytes. Preserve the original
histories, source revisions, factory revisions and replay configuration. No
automatic structural deduplication is applied.
