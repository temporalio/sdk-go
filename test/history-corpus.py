"""Prepare archived original Go integration sources for approved corpus replay."""

import hashlib
import json
from pathlib import Path
import re
import subprocess
import tarfile


ROOT = Path(__file__).resolve().parents[1]
STAGE = ROOT / ".build/history-corpus"


def git(*args):
    return subprocess.check_output(["git", "-C", str(ROOT), *args], text=True).strip()


def committed_declarations(factory):
    if not git("ls-tree", "--name-only", factory, "--", "test/history_corpus_declarations_test.go"):
        return None
    return json.loads(subprocess.check_output(
        ["go", "run", "./internal/cmd/history-inventory", "-root", str(ROOT),
         "-declarations", "-revision", factory], cwd=ROOT, text=True
    ))


def backport_declaration(text, declaration):
    standalone = not declaration["receiver"]
    receiver_pattern = (r"(?P<test>\w+) \*[\w.]+"
                        if standalone else r"[^\n]*")
    function_pattern = (r"(^func " if standalone else
                        r"(^func \(\w+ \*" + re.escape(declaration["receiver"]) + r"\) ")
    opening = re.compile(
        function_pattern + re.escape(declaration["method"]) +
        r"\(" + receiver_pattern + r"\) \{\n)", re.M
    )
    matches = list(opening.finditer(text))
    if not matches:
        return text, False
    if len(matches) != 1:
        raise ValueError(f"Ambiguous original declaration: {declaration['id']}")
    match = matches[0]
    following = text[match.end():]
    receiver = (match.group("test") if standalone else
                re.search(r"\((\w+) \*", match.group(1)).group(1))
    call = "exportHistory(" if standalone else receiver + ".exportHistory("
    if re.match(r"\s*" + re.escape(call), following):
        return text, True
    # Explicit recipes avoid depending on a newer fixture's implicit defaults.
    arguments = (receiver + ", " if standalone else "") + json.dumps(declaration["recipe"])
    statement = "\t" + call + arguments + ")\n"
    return text[:match.end()] + statement + following, True


def backport_nexus_context_capture(text):
    if "observeNexusHistoryClient(t," in text:
        return text
    opening = text.find("func newTestContext(")
    if opening < 0:
        raise ValueError("Original Nexus context helper unavailable")
    following = re.search(r"^func ", text[opening + 1:], re.M)
    end = opening + 1 + following.start() if following else len(text)
    body = text[opening:end]
    edits = [
        ("\tc, err := clientBase.newDefaultClientContext(",
         "\tvar historyClient client.Client\n\tc, err := clientBase.newDefaultClientContext("),
        ("\t\tclientOptions.DataConverter = options.dataConverter\n",
         "\t\tclientOptions.DataConverter = options.dataConverter\n"
         "\t\tobserveNexusHistoryClient(t, clientOptions, func() client.Client { return historyClient })\n"),
        ("\t\tobserveNexusHistoryClient(t, clientOptions, func() client.Client { return historyClient })\n"
         "\t})\n\trequire.NoError(t, err)\n",
         "\t\tobserveNexusHistoryClient(t, clientOptions, func() client.Client { return historyClient })\n"
         "\t})\n\trequire.NoError(t, err)\n\thistoryClient = c\n"),
    ]
    for before, after in edits:
        if body.count(before) != 1:
            raise ValueError(f"Unreviewed original Nexus context lifecycle: {before!r}")
        body = body.replace(before, after, 1)
    return text[:opening] + body + text[end:]


def backport_storage_inline_capture(text):
    if "newHistoryCorpusSuiteObserver(options, s.T," in text:
        return text
    edits = [
        ("type ExternalStorageTestSuite struct {\n",
         "type ExternalStorageTestSuite struct {\n\thistoryCorpus *historyCorpusSuiteObserver\n"),
        ("\t\t\tPayloadSizeThreshold: extStoreThreshold,\n\t\t}\n",
         "\t\t\tPayloadSizeThreshold: extStoreThreshold,\n\t\t}\n"
         "\t\ts.historyCorpus = newHistoryCorpusSuiteObserver(options, s.T, func() client.Client { return s.client })\n"),
        ("\ts.worker = worker.New(s.client, s.taskQueueName, worker.Options{\n",
         "\ts.historyCorpus.begin(s.T())\n\ts.worker = worker.New(s.client, s.taskQueueName, worker.Options{\n"),
    ]
    # Only the original setup/teardown is adapted, not the workflow/test bodies.
    start = text.find("type ExternalStorageTestSuite struct {")
    end = text.find("// oversized ", start)
    if start < 0 or end < 0:
        raise ValueError("Unreviewed original storage fixture boundaries")
    body = text[start:end]
    closing = ("\tif s.client != nil {\n" if "\tif s.client != nil {\n" in body
               else "\ts.client.Close()\n")
    edits.append((closing, "\ts.historyCorpus.finish(s.T())\n" + closing))
    for before, after in edits:
        if body.count(before) != 1:
            raise ValueError(f"Unreviewed original storage fixture lifecycle: {before!r}")
        body = body.replace(before, after, 1)
    return text[:start] + body + text[end:]


def backport_serialization_context_capture(text):
    start = text.find("func (ts *IntegrationTestSuite) newSerCtxClientAndWorker(")
    end = text.find("\ntype intTestNexusInput ", start)
    if start < 0 or end < 0:
        raise ValueError("Unreviewed original serialization client fixture")
    body = text[start:end]
    if "ts.configureOwnedHistoryClient(options," not in body:
        opening = "\tc, err := ts.newDefaultClient("
        if body.count(opening) != 1:
            raise ValueError("Original serialization owned client construction unavailable")
        body = body.replace(opening, "\tvar c client.Client\n\tvar err error\n\tc, err = ts.newDefaultClient(", 1)
        before = "\t\toptions.DataConverter = codecDC\n"
        if body.count(before) != 1:
            raise ValueError("Original serialization converter binding unavailable")
        body = body.replace(before, before +
                            "\t\tts.configureOwnedHistoryClient(options, func() client.Client { return c })\n", 1)
    if "defer ts.stageHistoryCorpus()" not in body:
        before = "\tdefer c.Close()\n"
        if body.count(before) != 1:
            raise ValueError("Original serialization client cleanup unavailable")
        body = body.replace(before, before + "\tdefer ts.stageHistoryCorpus()\n", 1)
    return text[:start] + body + text[end:]


def backport_event_group_clients(text):
    for method in ["TestEventGroups_LabelPayloadCodec", "TestEventGroups_LabelPayloadIgnoresCustomConverter"]:
        start = text.find(f"func (ts *IntegrationTestSuite) {method}(")
        if start < 0:
            continue
        following = re.search(r"^func ", text[start + 1:], re.M)
        end = start + 1 + following.start() if following else len(text)
        body = text[start:end]
        if "ts.configureOwnedHistoryClient(options," not in body:
            builder = ("newIntegrationTestClient" if "ts.newIntegrationTestClient(" in body
                       else "newDefaultClient")
            before = f"\tc, err := ts.{builder}("
            if body.count(before) != 1:
                raise ValueError(f"Unreviewed original {method} client construction")
            body = body.replace(before, f"\tvar c client.Client\n\tvar err error\n\tc, err = ts.{builder}(", 1)
            converter_line = ("\t\toptions.DataConverter = codecDC\n" if method.endswith("Codec")
                              else "\t\toptions.DataConverter = customDC\n")
            if body.count(converter_line) != 1:
                raise ValueError(f"Original {method} converter binding unavailable")
            body = body.replace(converter_line, converter_line +
                                "\t\tts.configureOwnedHistoryClient(options, func() client.Client { return c })\n", 1)
        if "ts.T().Cleanup(ts.stageHistoryCorpus)" not in body:
            before = "\tts.T().Cleanup(c.Close)\n"
            if body.count(before) != 1:
                raise ValueError(f"Original {method} client cleanup unavailable")
            body = body.replace(before, before + "\tts.T().Cleanup(ts.stageHistoryCorpus)\n", 1)
        text = text[:start] + body + text[end:]
    return text


def backport_heartbeat_capture(text):
    if "newHistoryCorpusSuiteObserver" in text:
        return text
    edits = [
        ("\tConfigAndClientSuiteBase\n", "\tConfigAndClientSuiteBase\n\thistoryCorpus *historyCorpusSuiteObserver\n"),
        ('\t\toptions.Identity = "WorkerHeartbeatTest"\n',
         '\t\toptions.Identity = "WorkerHeartbeatTest"\n'
         '\t\tts.historyCorpus = newHistoryCorpusSuiteObserver(options, ts.T, func() client.Client { return ts.client })\n'),
        ('\tts.taskQueueName = taskQueuePrefix + "-" + ts.T().Name()\n',
         '\tts.taskQueueName = taskQueuePrefix + "-" + ts.T().Name()\n\tts.historyCorpus.begin(ts.T())\n'),
        ("func (ts *WorkerHeartbeatTestSuite) TearDownTest() {\n",
         "func (ts *WorkerHeartbeatTestSuite) TearDownTest() {\n\tdefer ts.historyCorpus.finish(ts.T())\n"),
    ]
    if "func workflowWithBlockingActivity(" not in text:
        raise ValueError("Original WorkerHeartbeat workflow unavailable; historical factory requires review")
    for before, after in edits:
        if text.count(before) != 1:
            raise ValueError(f"Unknown WorkerHeartbeat lifecycle; capture backport requires review: {before!r}")
        text = text.replace(before, after, 1)
    return text


def backport_heartbeat_alternate_clients(text):
    command_method = ("newWorkerCommandClient" if "func (ts *WorkerHeartbeatTestSuite) newWorkerCommandClient(" in text
                      else "TestActivityCancelDeliveredWithoutHeartbeat")
    for method in ["TestWorkerHeartbeatPlugins", command_method]:
        opening = re.search(r"^func \(ts \*WorkerHeartbeatTestSuite\) " + method + r"\(", text, re.M)
        if opening is None:
            raise ValueError(f"Original {method} unavailable; alternate-client capture requires review")
        following = re.search(r"^func ", text[opening.end():], re.M)
        end = opening.end() + following.start() if following else len(text)
        body = text[opening.start():end]
        if "ts.observeHistoryClient(options)" in body:
            continue
        if method == "TestActivityCancelDeliveredWithoutHeartbeat" and "ts.newDefaultClient(" not in body:
            if "ts.client.ExecuteWorkflow(" not in body or "worker.New(ts.client," not in body:
                raise ValueError("Unknown original worker-command client ownership; capture requires review")
            # v1.51 uses the already-observed original suite client.
            continue
        marker = ("\t\toptions.Plugins = []client.Plugin{clientPlugin}\n"
                  if method == "TestWorkerHeartbeatPlugins" else "\t\t}\n\t})")
        if body.count(marker) != 1:
            raise ValueError(f"Unknown original {method} client options; alternate-client capture requires review")
        replacement = (marker + "\t\tts.observeHistoryClient(options)\n"
                       if method == "TestWorkerHeartbeatPlugins" else "\t\t}\n\t\tts.observeHistoryClient(options)\n\t})")
        body = body.replace(marker, replacement, 1)
        text = text[:opening.start()] + body + text[end:]
    opening = re.search(r"^func \(ts \*WorkerHeartbeatTestSuite\) TestWorkerHeartbeatStorageDrivers\(", text, re.M)
    if opening is not None:
        following = re.search(r"^func ", text[opening.end():], re.M)
        end = opening.end() + following.start() if following else len(text)
        body = text[opening.start():end]
        if "ts.observeHistoryClient(options)" not in body:
            marker = '\t\toptions.Identity = "StorageDriverTest"\n'
            if body.count(marker) != 1:
                raise ValueError("Unreviewed original heartbeat storage-driver client options")
            body = body.replace(marker, marker + "\t\tts.observeHistoryClient(options)\n", 1)
            text = text[:opening.start()] + body + text[end:]
    return text


def backport_integration_alternate_clients(text):
    opening = re.search(r"^func \(ts \*IntegrationTestSuite\) TestRawValueQueryMetadata\(", text, re.M)
    if opening is None:
        return text
    following = re.search(r"^func ", text[opening.end():], re.M)
    end = opening.end() + following.start() if following else len(text)
    body = text[opening.start():end]
    if "ts.observeHistoryClient(options)" in body:
        return text
    marker = "\t\toptions.DataConverter = zlibConv\n"
    if body.count(marker) != 1:
        raise ValueError("Unknown original raw-value query client options; capture requires review")
    body = body.replace(marker, marker + "\t\tts.observeHistoryClient(options)\n", 1)
    return text[:opening.start()] + body + text[end:]


def backport_transfer_client_capture(text):
    if "ts.configureOwnedHistoryClient(options" in text:
        return text
    constructors = [name for name in ("newIntegrationTestClient", "newDefaultClient")
                    if text.count(f"\tc, err := ts.{name}()\n") == 1]
    if len(constructors) != 1:
        raise ValueError("Unknown original transfer-type client ownership; capture requires review")
    constructor = constructors[0]
    original = f"\tc, err := ts.{constructor}()\n"
    replacement = ("\tvar observed client.Client\n"
                   f"\tc, err := ts.{constructor}(func(options *client.Options) {{\n"
                   "\t\tts.configureOwnedHistoryClient(options, func() client.Client { return observed })\n"
                   "\t})\n\tobserved = c\n")
    text = text.replace(original, replacement, 1)
    if text.count("\tdefer c.Close()\n") != 2:
        raise ValueError("Unknown original transfer-type client cleanup; capture requires review")
    return text.replace("\tdefer c.Close()\n", "\tdefer c.Close()\n\tdefer ts.stageHistoryCorpus()\n")


def backport_shared_client_options(text):
    if "historyCorpusClientOptions" in text:
        return text
    fields = list(re.finditer(r"^\t\ttaskQueueName\s+string\n", text, re.M))
    if len(fields) != 1:
        raise ValueError("Unknown original base suite fields; shared-client capture requires review")
    match = fields[0]
    text = text[:match.end()] + "\t\thistoryCorpusClientOptions ConfigureClientOptions\n" + text[match.end():]
    opening = "func (ts *ConfigAndClientSuiteBase) newDefaultClientOptions("
    start = text.index(opening)
    following = re.search(r"^func ", text[start + len(opening):], re.M)
    end = start + len(opening) + following.start() if following else len(text)
    body = text[start:end]
    marker = "\treturn options\n"
    if body.count(marker) != 1:
        raise ValueError("Unknown original client-options constructor; shared-client capture requires review")
    body = body.replace(marker, "\tif ts.historyCorpusClientOptions != nil {\n"
                        "\t\tts.historyCorpusClientOptions(&options)\n\t}\n" + marker, 1)
    return text[:start] + body + text[end:]


def backport_shared_suite_capture(text, receiver):
    if receiver not in ("DynamicWorkflowTestSuite", "AsyncBindingsTestSuite",
                        "WorkflowRandomTestSuite", "WorkflowReadOnlyTestSuite", "WorkerTunerTestSuite",
                        "WorkerVersioningTestSuite", "WorkerDeploymentTestSuite"):
        raise ValueError(f"Unreviewed shared history fixture: {receiver}")
    if "ts.configureHistoryCorpusSuite(" in text:
        return text
    marker = "\tConfigAndClientSuiteBase\n"
    if text.count(marker) != 1:
        raise ValueError(f"Unknown original {receiver} base; capture requires review")
    text = text.replace(marker, marker + "\thistoryCorpus *historyCorpusSuiteObserver\n", 1)
    marker = f"func (ts *{receiver}) SetupSuite() {{\n"
    if text.count(marker) != 1:
        raise ValueError(f"Unknown original {receiver} setup; capture requires review")
    # Namespace initialization may construct the original suite client itself.
    text = text.replace(marker, marker + "\tts.configureHistoryCorpusSuite(ts.T, &ts.historyCorpus)\n", 1)
    marker = '\tts.taskQueueName = taskQueuePrefix + "-" + ts.T().Name()\n'
    if text.count(marker) != 1:
        raise ValueError(f"Unknown original {receiver} per-test lifecycle; capture requires review")
    text = text.replace(marker, marker + "\tts.historyCorpus.begin(ts.T())\n", 1)
    marker = f"func (ts *{receiver}) TearDownTest() {{\n"
    if text.count(marker) == 1:
        text = text.replace(marker, marker + "\tdefer ts.historyCorpus.finish(ts.T())\n", 1)
    elif marker not in text:
        text += "\n" + marker + "\tts.historyCorpus.finish(ts.T())\n}\n"
    else:
        raise ValueError(f"Ambiguous original {receiver} teardown; capture requires review")
    return text


def prepare(revision, factory):
    source = git("rev-parse", f"{revision}^{{commit}}")
    dest = STAGE / "internal/sources" / source / factory
    if dest.exists():
        raise SystemExit(f"Archive already exists: {dest}; use its recorded commands or choose a fresh staging directory")
    dest.mkdir(parents=True)
    archive = dest / "source.tar"
    subprocess.run(["git", "-C", str(ROOT), "archive", "--format=tar", f"--output={archive}", source], check=True)
    with tarfile.open(archive) as entries:
        entries.extractall(dest, filter="data")
    # Capture plumbing only; workflow/test bodies remain the producing release's originals.
    plumbing = subprocess.check_output(["git", "-C", str(ROOT), "show", f"{factory}:test/history_corpus_test.go"])
    (dest / "test/history_corpus_test.go").write_bytes(plumbing)
    # Older factories still reference the collection receipt type removed from current capture.
    for path in ["test/history_corpus_schedule_test.go", "test/history_corpus_registry_test.go",
                 "test/history_corpus_collection_test.go",
                 "test/history_corpus_declarations_test.go", "test/history_corpus_fixtures_test.go"]:
        if git("ls-tree", "--name-only", factory, "--", path):
            (dest / path).write_bytes(subprocess.check_output(["git", "-C", str(ROOT), "show", f"{factory}:{path}"]))
    tracing_plumbing = "test/history_corpus_tracing_test.go"
    if git("ls-tree", "--name-only", factory, "--", tracing_plumbing):
        (dest / tracing_plumbing).write_bytes(subprocess.check_output(
            ["git", "-C", str(ROOT), "show", f"{factory}:{tracing_plumbing}"]
        ))
    standalone_nexus_plumbing = "test/history_corpus_standalone_nexus_test.go"
    if ("registerStandaloneNexusOperations" in (dest / "test/integration_test.go").read_text() and
            git("ls-tree", "--name-only", factory, "--", standalone_nexus_plumbing)):
        (dest / standalone_nexus_plumbing).write_bytes(subprocess.check_output(
            ["git", "-C", str(ROOT), "show", f"{factory}:{standalone_nexus_plumbing}"]
        ))
    for fixture, optional_plumbing in [
        ("test/workflow_random_test.go", "test/history_corpus_random_test.go"),
        ("test/workflow_readonly_test.go", "test/history_corpus_readonly_test.go"),
        ("test/worker_tuner_test.go", "test/history_corpus_tuner_test.go"),
        (("test/worker_versioning_test.go", "test/worker_deployment_test.go"),
         "test/history_corpus_versioning_test.go"),
        ("test/query_replay_test.go", "test/history_corpus_query_boundary_test.go"),
        ("test/serialization_context_test.go", "test/history_corpus_serialization_test.go"),
    ]:
        fixtures = (fixture,) if isinstance(fixture, str) else fixture
        if all((dest / path).exists() for path in fixtures) and git("ls-tree", "--name-only", factory, "--", optional_plumbing):
            (dest / optional_plumbing).write_bytes(subprocess.check_output(
                ["git", "-C", str(ROOT), "show", f"{factory}:{optional_plumbing}"]
            ))
    for fixture, marker, optional_plumbing in [
        ("test/dynamic_workflows_test.go", "TestBasicDynamicWorkflowActivityWithVersioning",
         "test/history_corpus_dynamic_versioning_test.go"),
        ("test/event_groups_test.go", "TestEventGroups_LabelPayloadIgnoresCustomConverter",
         "test/history_corpus_event_extras_test.go"),
    ]:
        if ((dest / fixture).exists() and marker in (dest / fixture).read_text() and
                git("ls-tree", "--name-only", factory, "--", optional_plumbing)):
            (dest / optional_plumbing).write_bytes(subprocess.check_output(
                ["git", "-C", str(ROOT), "show", f"{factory}:{optional_plumbing}"]
            ))
    heartbeat = dest / "test/worker_heartbeat_test.go"
    if (dest / "test/history_corpus_registry_test.go").exists():
        heartbeat.write_text(backport_heartbeat_capture(heartbeat.read_text()))
        if "func (ts *WorkerHeartbeatTestSuite) observeHistoryClient" in (dest / "test/history_corpus_registry_test.go").read_text():
            heartbeat.write_text(backport_heartbeat_alternate_clients(heartbeat.read_text()))
    declarations = committed_declarations(factory)
    if declarations is not None:
        migrated, missing = [], []
        for declaration in declarations:
            path = dest / declaration["file"]
            if not path.exists():
                missing.append(declaration["id"])
                continue
            updated, found = backport_declaration(path.read_text(), declaration)
            if found:
                path.write_text(updated)
                migrated.append(declaration["id"])
            else:
                missing.append(declaration["id"])
        (dest / "declaration-backport.json").write_text(json.dumps(
            {"declared_original_methods": migrated, "missing_original_methods": missing}, indent=2
        ) + "\n")
        if any(not d["receiver"] and d["file"] == "test/nexus_test.go" for d in declarations):
            nexus_context = dest / "test/nexus_test.go"
            nexus_context.write_text(backport_nexus_context_capture(nexus_context.read_text()))
        if any(d["receiver"] == "ExternalStorageTestSuite" for d in declarations):
            storage_fixture = dest / "test/external_storage_test.go"
            storage_fixture.write_text(backport_storage_inline_capture(storage_fixture.read_text()))
        if any(d["method"] == "TestSerializationContext_EndToEnd" for d in declarations):
            serialization = dest / "test/serialization_context_test.go"
            serialization.write_text(backport_serialization_context_capture(serialization.read_text()))
        if any(d["method"] in ["TestEventGroups_LabelPayloadCodec",
                              "TestEventGroups_LabelPayloadIgnoresCustomConverter"] for d in declarations):
            event_groups = dest / "test/event_groups_test.go"
            if event_groups.exists():
                event_groups.write_text(backport_event_group_clients(event_groups.read_text()))
        shared = {
            "DynamicWorkflowTestSuite": "test/dynamic_workflows_test.go",
            "AsyncBindingsTestSuite": "test/bindings_test.go",
            "WorkflowRandomTestSuite": "test/workflow_random_test.go",
            "WorkflowReadOnlyTestSuite": "test/workflow_readonly_test.go",
            "WorkerTunerTestSuite": "test/worker_tuner_test.go",
            "WorkerVersioningTestSuite": "test/worker_versioning_test.go",
            "WorkerDeploymentTestSuite": "test/worker_deployment_test.go",
        }
        active = {d["receiver"] for d in declarations} & shared.keys()
        if active:
            base = dest / "test/test_utils_test.go"
            base.write_text(backport_shared_client_options(base.read_text()))
            for receiver in sorted(active):
                path = dest / shared[receiver]
                if path.exists():
                    path.write_text(backport_shared_suite_capture(path.read_text(), receiver))
    integration = dest / "test/integration_test.go"
    text = integration.read_text()
    registry = dest / "test/history_corpus_registry_test.go"
    if registry.exists() and "func (ts *IntegrationTestSuite) observeHistoryClient" in registry.read_text():
        text = backport_integration_alternate_clients(text)
    if declarations is not None and not re.search(r"\bhistoryCorpus\s+\*historyCorpusSuiteObserver", text):
        opening = "type IntegrationTestSuite struct {\n"
        if text.count(opening) != 1:
            raise SystemExit("Unknown integration fixture; declaration observer backport needs review")
        text = text.replace(opening, opening + "\thistoryCorpus *historyCorpusSuiteObserver\n", 1)
    if "ts.configureHistoryCorpus(options)" not in text:
        opening = "\tts.client, err = client.Dial(client.Options{"
        callback = "\t\toptions.Interceptors = clientInterceptors\n\t})"
        if text.count(opening) == 1:
            start = text.index(opening)
            end = text.index("\n\t})", start)
            text = (text[:start] + text[start:end].replace(opening, "\tcorpusOptions := client.Options{", 1)
                    + "\n\t}\n\tts.configureHistoryCorpus(&corpusOptions)\n\tts.client, err = client.Dial(corpusOptions)"
                    + text[end + len("\n\t})"):])
        elif text.count(callback) == 1:
            text = text.replace(callback, "\t\toptions.Interceptors = clientInterceptors\n\t\tts.configureHistoryCorpus(options)\n\t})", 1)
        else:
            raise SystemExit("Unknown client setup; capture backport needs review")
        teardown = "func (ts *IntegrationTestSuite) TearDownTest() {\n"
        if text.count(teardown) != 1:
            raise SystemExit("Unknown teardown; capture backport needs review")
        text = text.replace(teardown, teardown + "\tts.stageHistoryCorpus()\n", 1)
    integration.write_text(text)
    transfer = dest / "test/transfer_types_test.go"
    if transfer.exists() and b"func (ts *IntegrationTestSuite) configureOwnedHistoryClient" in plumbing:
        transfer.write_text(backport_transfer_client_capture(transfer.read_text()))
    subprocess.run(["gofmt", "-w", str(integration), str(dest / "test/history_corpus_test.go")], check=True)
    return source, dest, hashlib.sha256(archive.read_bytes()).hexdigest()
