#!/usr/bin/env python3
"""Reconstruct committed Go integration sources for local corpus experiments."""

import argparse
from collections import Counter
import hashlib
import json
import os
from pathlib import Path
import re
import shutil
import subprocess
import tarfile


ROOT = Path(__file__).resolve().parents[1]
STAGE = ROOT / ".build/history-corpus"


def git(*args):
    return subprocess.check_output(["git", "-C", str(ROOT), *args], text=True).strip()


def parse_history_definitions(source):
    opt_ins = re.search(r"var historyCorpusTests = map\[string\]bool\{(.*?)\n\}", source, re.S)
    if opt_ins is None:
        raise ValueError("Committed factory has no historyCorpusTests literal map")
    definitions = sorted(set(re.findall(r'"(Test\w+)":\s*true', opt_ins.group(1))))
    if not definitions:
        raise ValueError("Committed factory has no explicit test opt-ins")
    return definitions


def parse_suite_definitions(source):
    opt_ins = re.search(r"var historyCorpusSuiteTests = map\[string\]string\{(.*?)\n\}", source, re.S)
    if opt_ins is None:
        raise ValueError("Committed registry has no historyCorpusSuiteTests literal map")
    return sorted(set(re.findall(r'"(Test\w+/Test\w+)":', opt_ins.group(1))))


def selection_regex(definitions, suite_definitions=()):
    if not suite_definitions:
        return "TestIntegrationSuite/^(" + "|".join(definitions) + ")$"
    suites = {"TestIntegrationSuite"}
    methods = set(definitions)
    for definition in suite_definitions:
        suite, method = definition.split("/")
        suites.add(suite)
        methods.add(method)
    return "^(" + "|".join(sorted(suites)) + ")$/^(" + "|".join(sorted(methods)) + ")$"


def committed_declarations(factory):
    if not git("ls-tree", "--name-only", factory, "--", "test/history_corpus_declarations_test.go"):
        return None
    return json.loads(subprocess.check_output(
        ["go", "run", "./internal/cmd/history-inventory", "-root", str(ROOT),
         "-declarations", "-revision", factory], cwd=ROOT, text=True
    ))


def declaration_selection(declarations):
    if not declarations:
        raise ValueError("Committed sources have no explicit exportHistory declarations")
    suites = sorted({d["runner"] for d in declarations})
    methods = sorted({d["method"] for d in declarations})
    return "^(" + "|".join(suites) + ")$/^(" + "|".join(methods) + ")$"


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


def run(args, cwd, env, log):
    log.parent.mkdir(parents=True, exist_ok=True)
    print(f"{cwd}: {' '.join(map(str, args))} -> {log}", flush=True)
    with log.open("w") as output:
        result = subprocess.run(args, cwd=cwd, env=env, stdout=output, stderr=subprocess.STDOUT)
    if result.returncode:
        raise SystemExit(f"Command failed ({result.returncode}); inspect {log}. Do not rewrite original workflows to make compilation pass.")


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


def main():
    parser = argparse.ArgumentParser(description=__doc__)
    sub = parser.add_subparsers(dest="command", required=True)
    sub.add_parser("selection", help="Print the Go -run expression for every committed explicit opt-in")
    sample = sub.add_parser("sample", help="Capture and replay one original release on its SDK, then on this SDK")
    sample.add_argument("release")
    sample.add_argument("--run", help="Override the default selection of every explicit test opt-in")
    sample.add_argument("--dev-server", action="store_true", help="Start the canonical real CLI dev server")
    plan = sub.add_parser("publication-plan", help="Conservative post-validation plan; never modifies cases")
    plan.add_argument("corpus", type=Path)
    plan.add_argument("--output", type=Path, required=True)
    args = parser.parse_args()
    if args.command == "publication-plan":
        cases = sorted(args.corpus.rglob("manifest.json"))
        args.output.write_text(json.dumps({
            "schema_version": 1,
            "cases": [{"manifest": str(p), "decision": "keep", "unresolved_reason":
                       "Go workflow/configuration dependency equivalence has not been proven; no structural deduplication applied"}
                      for p in cases],
        }, indent=2) + "\n")
        return
    factory = git("rev-parse", "HEAD")
    try:
        declarations = committed_declarations(factory)
        if declarations is None:
            definitions = parse_history_definitions(git("show", f"{factory}:test/history_corpus_test.go"))
            suite_definitions = []
            registry_path = "test/history_corpus_registry_test.go"
            if git("ls-tree", "--name-only", factory, "--", registry_path):
                suite_definitions = parse_suite_definitions(git("show", f"{factory}:{registry_path}"))
            selection = selection_regex(definitions, suite_definitions)
        else:
            definitions = [d["id"] for d in declarations]
            suite_definitions = []
            selection = declaration_selection(declarations)
    except ValueError as error:
        parser.error(str(error))
    if args.command == "selection":
        print(selection)
        return
    if not re.fullmatch(r"v[0-9]+\.[0-9]+\.[0-9]+", args.release):
        raise SystemExit("sample requires an exact released vMAJOR.MINOR.PATCH tag")
    if git("status", "--porcelain", "--untracked-files=normal", "--", "test"):
        raise SystemExit("Commit tests and corpus tooling before sampling")
    if args.run is None:
        args.run = selection
    source, dest, archive_sum = prepare(args.release, factory)
    cases = STAGE / "cases" / factory / args.release
    logs = STAGE / "logs" / factory / args.release
    env = dict(os.environ, TEMPORAL_HISTORY_SOURCE_REVISION=source,
               TEMPORAL_HISTORY_FACTORY_REVISION=factory, TEMPORAL_HISTORY_SDK_VERSION=args.release,
               GOWORK="off")
    env.pop("TEMPORAL_TEST_HISTORY_DIR", None)
    env.pop("TEMPORAL_REPLAY_HISTORY_DIR", None)
    notes = {"release": args.release, "source_revision": source, "factory_revision": factory,
             "archive_sha256": archive_sum, "sdk_under_test": str(ROOT),
             "sdk_under_test_revision": git("rev-parse", "HEAD"),
             "sdk_under_test_status": git("status", "--porcelain", "--untracked-files=normal"),
             "go_version": subprocess.check_output(["go", "version"], text=True).strip(),
             "run": args.run, "opted_in_definitions": definitions,
             "opted_in_suite_definitions": suite_definitions, "phases": {}}
    STAGE.mkdir(parents=True, exist_ok=True)
    report = STAGE / f"{args.release}-{factory}-experiment.json"

    def phase(name, command, cwd, extra, expected_module_dir=None):
        notes["phases"][name] = "started"
        report.write_text(json.dumps(notes, indent=2) + "\n")
        try:
            run(command, cwd, dict(env, **extra), logs / f"{name}.log")
            if expected_module_dir is not None:
                identity = json.loads((logs / f"{name}.log").read_text())
                if Path(identity["Dir"]).resolve() != expected_module_dir.resolve():
                    raise SystemExit(f"{name}: loaded SDK directory {identity['Dir']}, expected {expected_module_dir}")
                notes.setdefault("module_identities", {})[name] = identity
            notes["phases"][name] = "passed"
        except SystemExit:
            notes["phases"][name] = "failed"
            raise
        finally:
            test_logs = dest / ".build/test-logs"
            if name in ("capture", "producing-replay", "current-replay") and test_logs.exists():
                shutil.copytree(test_logs, logs / f"{name}-test-logs", dirs_exist_ok=True)
            manifests = [json.loads(p.read_text()) for p in cases.rglob("manifest.json")]
            notes["coverage"] = {
                "test_definitions_with_histories": len({"/".join(m["test_id"].split("/")[:2]) for m in manifests}),
                "test_instances_with_histories": len({m["test_id"] for m in manifests}),
                "histories": len(manifests),
                "histories_by_test": dict(sorted(Counter(m["test_id"] for m in manifests).items())),
                "workflow_types": sorted({m["workflow_type"] for m in manifests}),
            }
            report.write_text(json.dumps(notes, indent=2) + "\n")

    build = dest / "internal/cmd/build"
    phase("producing-sdk-identity", ["go", "list", "-m", "-json", "go.temporal.io/sdk"], dest / "test", {}, dest)
    command = ["go", "run", ".", "integration-test"]
    if args.dev_server:
        command.append("-dev-server")
    phase("capture", command + ["-run", args.run], build, {"TEMPORAL_TEST_HISTORY_DIR": str(cases)})
    phase("producing-replay", ["go", "run", ".", "integration-test", "-run", "^TestHistoryCorpusReplay$"],
          build, {"TEMPORAL_REPLAY_HISTORY_DIR": str(cases),
                  "TEMPORAL_HISTORY_REPLAY_SDK_VERSION": args.release})
    # Reuse every original source file. Change only the module implementation being tested.
    subprocess.run(["go", "mod", "edit", f"-replace=go.temporal.io/sdk={ROOT}"], cwd=dest / "test", check=True)
    phase("current-sdk-identity", ["go", "list", "-m", "-json", "go.temporal.io/sdk"], dest / "test", {"GOFLAGS": "-mod=mod"}, ROOT)
    # The historical builder itself continues to use its original SDK; its test subprocess
    # respects the test module's replacement. Modern Go requires dependency reconciliation.
    current_version = re.search(r'SDKVersion = "([^"]+)"', (ROOT / "internal/version.go").read_text()).group(1)
    phase("current-replay", ["go", "run", ".", "integration-test", "-run", "^TestHistoryCorpusReplay$"],
          build, {"TEMPORAL_REPLAY_HISTORY_DIR": str(cases), "GOFLAGS": "-mod=mod",
                  "TEMPORAL_HISTORY_REPLAY_SDK_VERSION": current_version,
                  "GOTOOLCHAIN": "go" + notes["go_version"].split()[2].removeprefix("go")})
    validated = STAGE / "validated" / factory / args.release
    shutil.copytree(cases, validated)
    notes["validated_cases"] = str(validated)
    report.write_text(json.dumps(notes, indent=2) + "\n")
    print(json.dumps(notes, indent=2))


if __name__ == "__main__":
    main()
