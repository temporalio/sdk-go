#!/usr/bin/env python3
"""Validate and strictly replay a pinned trusted Go corpus without a live server."""

import argparse
import base64
from collections import Counter
import hashlib
import importlib.util
import json
import os
from pathlib import Path, PurePosixPath
import re
import shutil
import subprocess
import tempfile


ROOT = Path(__file__).resolve().parents[2]
SDK_REMOTE = "https://github.com/temporalio/sdk-go.git"
SHA = re.compile(r"[0-9a-f]{40}")
CHECKSUM = re.compile(r"[0-9a-f]{64}")


def read_ref(path):
    try:
        value = path.read_text().strip()
    except FileNotFoundError as error:
        raise ValueError(f"{path}: corpus import/pin is not ready; add the reviewed corpus commit before CI activation") from error
    if not SHA.fullmatch(value):
        raise ValueError(f"{path}: pin a reviewed corpus commit as exactly 40 lowercase hexadecimal characters")
    return value


def child(root, relative):
    path = PurePosixPath(relative)
    if not relative or path.is_absolute() or ".." in path.parts or "\\" in relative:
        raise ValueError(f"unsafe corpus path: {relative!r}")
    target = root
    for part in path.parts:
        target = target / part
        if target.is_symlink():
            raise ValueError(f"corpus symlinks are not supported: {target}")
    if not target.resolve().is_relative_to(root.resolve()):
        raise ValueError(f"corpus path escapes root: {relative}")
    return target


def checked_bytes(path, expected):
    if path.is_symlink():
        raise ValueError(f"corpus symlinks are not supported: {path}")
    if not CHECKSUM.fullmatch(expected):
        raise ValueError(f"{path}: missing/invalid SHA-256")
    data = path.read_bytes()
    if hashlib.sha256(data).hexdigest() != expected:
        raise ValueError(f"{path}: SHA-256 mismatch")
    return data


def no_external_references(value):
    if isinstance(value, list):
        for item in value:
            no_external_references(item)
    elif isinstance(value, dict):
        metadata = value.get("metadata", {})
        if isinstance(metadata, dict):
            if "__temporal_external_storage_reference" in metadata:
                raise ValueError("this corpus runner does not restore external-storage payloads")
            encoding = metadata.get("encoding")
            if isinstance(encoding, str) and b"external-storage" in base64.b64decode(encoding):
                raise ValueError("this corpus runner does not restore external-storage payloads")
        for item in value.values():
            no_external_references(item)


def validate(corpus):
    if corpus.is_symlink():
        raise ValueError("corpus root cannot be a symlink")
    index = json.loads(child(corpus, "index.json").read_text())
    if index.get("schema_version") != 1 or not index.get("cases"):
        raise ValueError("expected a nonempty schema-version-1 Go corpus index")
    cases = []
    seen = set()
    for entry in index["cases"]:
        relative = entry["path"]
        if relative in seen:
            raise ValueError(f"duplicate indexed case: {relative}")
        seen.add(relative)
        directory = child(corpus, relative)
        manifest = json.loads(checked_bytes(directory / "manifest.json", entry["manifest_sha256"]))
        data = checked_bytes(directory / "history.json", entry["history_sha256"])
        sidecar = json.loads(checked_bytes(directory / "case.json", entry["case_sha256"]))
        if sidecar.get("schema_version") != 1 or sidecar.get("external_payloads") != []:
            raise ValueError(f"{relative}: unsupported case sidecars/payload restoration")
        if sidecar.get("manifest_sha256") != entry["manifest_sha256"] or sidecar.get("history_sha256") != entry["history_sha256"]:
            raise ValueError(f"{relative}: sidecar differs from original bytes")
        if manifest.get("schema_version") != 1 or manifest.get("workflow_environment") != "local":
            raise ValueError(f"{relative}: unsupported manifest or non-local history")
        for key in ("source_revision", "replay_factory_revision"):
            if not SHA.fullmatch(manifest.get(key, "")):
                raise ValueError(f"{relative}: invalid {key}")
            if manifest[key] != entry[key] or manifest[key] != index[key]:
                raise ValueError(f"{relative}: {key} differs from reviewed index")
        if manifest["sdk_version"] != entry["sdk_version"] or manifest["sdk_version"] != index["producing_sdk"]:
            raise ValueError(f"{relative}: producing SDK version differs from reviewed index")
        if manifest["replay_factory"] != entry["recipe"] or manifest["workflow_type"] != entry["workflow_type"]:
            raise ValueError(f"{relative}: recipe/workflow differs from reviewed index")
        if manifest["test_id"] != entry["test_id"] or not manifest.get("workflow_id") or not manifest.get("run_id"):
            raise ValueError(f"{relative}: missing concrete execution/test identity")
        if manifest["history_sha256"] != entry["history_sha256"]:
            raise ValueError(f"{relative}: history checksum differs from original manifest")
        history = json.loads(data)
        if not any(e.get("eventType") == "EVENT_TYPE_WORKFLOW_TASK_COMPLETED" for e in history.get("events", [])):
            raise ValueError(f"{relative}: no completed workflow task; refusing a skipped replay")
        no_external_references(history)
        cases.append((directory, manifest))
    actual = {p.parent.relative_to(corpus).as_posix() for p in corpus.rglob("manifest.json")}
    if actual != seen:
        raise ValueError("indexed cases do not exactly match corpus manifests")
    if index["counts"]["retained_histories"] != len(cases):
        raise ValueError("reviewed corpus count mismatch")
    return index, cases


def fetch_sources(cases):
    for revision in sorted({m[key] for _, m in cases for key in ("source_revision", "replay_factory_revision")}):
        probe = subprocess.run(["git", "-C", str(ROOT), "cat-file", "-e", revision + "^{commit}"],
                               stdout=subprocess.DEVNULL, stderr=subprocess.DEVNULL)
        if probe.returncode:
            subprocess.run(["git", "-C", str(ROOT), "fetch", "--no-tags", SDK_REMOTE, revision], check=True)


def run_logged(command, cwd, env, path):
    with path.open("w") as output:
        result = subprocess.run(command, cwd=cwd, env=env, stdout=output, stderr=subprocess.STDOUT)
    if result.returncode:
        raise RuntimeError(f"replay command failed ({result.returncode}); inspect {path}")


def replay(corpus, work, producing):
    if os.environ.get("TEMPORAL_TEST_HISTORY_DIR"):
        raise ValueError("unset TEMPORAL_TEST_HISTORY_DIR: approved-corpus replay never exports live histories")
    index, cases = validate(corpus)
    fetch_sources(cases)
    spec = importlib.util.spec_from_file_location("go_history_tools", ROOT / "test/history-corpus.py")
    tools = importlib.util.module_from_spec(spec)
    spec.loader.exec_module(tools)
    work.mkdir(parents=True, exist_ok=True)
    run = Path(tempfile.mkdtemp(prefix="replay-", dir=work))
    tools.STAGE = run
    groups = {}
    for directory, manifest in cases:
        key = (manifest["source_revision"], manifest["replay_factory_revision"], manifest["sdk_version"])
        groups.setdefault(key, []).append((directory, manifest))
    receipts = []
    for number, ((source, factory, version), group) in enumerate(sorted(groups.items())):
        _, archive, archive_sum = tools.prepare(source, factory)
        group_dir = run / f"group-{number}"
        group_dir.mkdir()
        staged = group_dir / "cases"
        # A private copy isolates the trusted input and preserves the exact bytes checked above.
        for n, (directory, _) in enumerate(group):
            shutil.copytree(directory, staged / str(n))
        env = dict(os.environ, GOWORK="off",
                   TEMPORAL_HISTORY_SOURCE_REVISION=source,
                   TEMPORAL_HISTORY_FACTORY_REVISION=factory,
                   TEMPORAL_REPLAY_HISTORY_DIR=str(staged))
        env.pop("TEMPORAL_TEST_HISTORY_DIR", None)
        env.pop("GOFLAGS", None)
        env.pop("TEMPORAL_HISTORY_SDK_VERSION", None)
        roles = ("producing", "current") if producing else ("current",)
        for role in roles:
            if role == "current":
                subprocess.run(["go", "mod", "edit", f"-replace=go.temporal.io/sdk={ROOT}"], cwd=archive / "test", check=True)
                env["GOFLAGS"] = "-mod=mod"
                env["GOTOOLCHAIN"] = "go" + subprocess.check_output(["go", "version"], cwd=ROOT, text=True).split()[2].removeprefix("go")
                expected = ROOT
                sdk_version = re.search(r'SDKVersion = "([^"]+)"', (ROOT / "internal/version.go").read_text())[1]
            else:
                expected, sdk_version = archive, version
            identity = json.loads(subprocess.check_output(
                ["go", "list", "-m", "-json", "go.temporal.io/sdk"], cwd=archive / "test", env=env, text=True))
            if Path(identity["Dir"]).resolve() != expected.resolve():
                raise ValueError(f"{role}: loaded unexpected SDK directory {identity['Dir']}")
            env["TEMPORAL_HISTORY_REPLAY_SDK_VERSION"] = sdk_version
            log = group_dir / f"{role}.log"
            command = ["go", "run", ".", "integration-test", "-run", "^TestHistoryCorpusReplay$"]
            run_logged(command, archive / "internal/cmd/build", env, log)
            logs = archive / ".build/test-logs"
            shutil.copytree(logs, group_dir / f"{role}-test-logs")
            events = [json.loads(line) for line in (logs / "go-test.json").read_text().splitlines() if line.startswith("{")]
            outcomes = {e["Test"]: e["Action"] for e in events if e.get("Test", "").startswith("TestHistoryCorpusReplay/")
                        and e.get("Action") in ("pass", "skip", "fail")}
            if len(outcomes) != len(group) or set(outcomes.values()) != {"pass"}:
                raise ValueError(f"{role}: expected {len(group)} case passes and no skips/failures, got {Counter(outcomes.values())}")
            receipts.append({"role": role, "cases": len(group), "source_revision": source,
                             "factory_revision": factory, "source_archive_sha256": archive_sum,
                             "sdk_module": identity, "compiled_sdk_version": sdk_version,
                             "command": command, "log": str(log), "outcomes": outcomes})
            # Validate the trusted corpus bytes again after execution.
            validate(corpus)
    (run / "receipt.json").write_text(json.dumps({"dataset": index["dataset"], "receipts": receipts}, indent=2) + "\n")
    print(run / "receipt.json")
    return run


def main():
    parser = argparse.ArgumentParser(description=__doc__)
    sub = parser.add_subparsers(dest="command", required=True)
    ref = sub.add_parser("ref")
    ref.add_argument("--github-output", type=Path)
    ref.add_argument("--path", type=Path, default=ROOT / ".github/history-corpus-revision")
    for name in ("validate", "fetch-sources", "replay"):
        command = sub.add_parser(name)
        command.add_argument("corpus", type=Path)
        if name == "replay":
            command.add_argument("--work-dir", type=Path, default=ROOT / ".build/history-corpus/approved-replay")
            command.add_argument("--producing", action="store_true", help="also validate using the original released SDK")
    args = parser.parse_args()
    if args.command == "ref":
        value = read_ref(args.path)
        if args.github_output:
            with args.github_output.open("a") as output:
                output.write(f"sha={value}\n")
        print(value)
    elif args.command == "replay":
        replay(args.corpus.resolve(), args.work_dir.resolve(), args.producing)
    else:
        _, cases = validate(args.corpus.resolve())
        if args.command == "fetch-sources":
            fetch_sources(cases)
        print(f"validated {len(cases)} indexed original histories")


if __name__ == "__main__":
    main()
