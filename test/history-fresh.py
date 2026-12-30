#!/usr/bin/env python3
"""Release-intended, nonpublishing fresh history gate against the checkout SDK."""

import argparse
import hashlib
import json
import os
from pathlib import Path
import re
import subprocess
import tempfile
import time


ROOT = Path(__file__).resolve().parents[1]
PACKAGE = "go.temporal.io/sdk/test"


def require(condition, message):
    if not condition:
        raise ValueError(message)


def terminal_results(directory):
    results = {}
    files = list(directory.glob("*.json"))
    require(files, f"Missing structured test logs in {directory.name}")
    for path in files:
        for line in path.read_text().splitlines():
            event = json.loads(line)
            if event.get("Package") != PACKAGE or event.get("Action") not in ("pass", "fail", "skip"):
                continue
            test = event.get("Test", "")
            require(test not in results, f"Duplicate terminal result for {test or PACKAGE}")
            results[test] = event["Action"]
    require(results.get("") == "pass", "Integration package did not pass")
    require("fail" not in results.values(), "Structured test results contain a failure")
    return results


def validate_replay(case_ids, outcomes):
    require(case_ids and len(set(case_ids)) == len(case_ids), "Empty or duplicate replay cases")
    prefix = "TestHistoryCorpusReplay/"
    actual = {name[len(prefix):]: result for name, result in outcomes.items() if name.startswith(prefix)}
    require(set(actual) == set(case_ids), "Replay cases do not exactly match all fresh exports")
    require(all(result == "pass" for result in actual.values()), "Replay contains a failure or skip")
    require(outcomes.get("TestHistoryCorpusReplay") == "pass", "Replay parent test did not pass")


def verify(output):
    run = json.loads((output / "run.json").read_text())
    require(all(run.get(phase, {}).get("returncode") == 0 for phase in ("capture", "replay")),
            "Capture or replay command failed or has no completion receipt")
    ids = []
    for path in sorted((output / "cases").rglob("manifest.json")):
        manifest_bytes = path.read_bytes()
        manifest = json.loads(manifest_bytes)
        require(manifest["schema_version"] == 1 and manifest["workflow_environment"] == "local", "Invalid fresh manifest")
        require(manifest["source_revision"] == run["source_revision"]
                and manifest["replay_factory_revision"] == run["source_revision"]
                and manifest["sdk_version"] == run["sdk_version"], "Fresh provenance/SDK mismatch")
        history = (path.parent / "history.json").read_bytes()
        require(hashlib.sha256(history).hexdigest() == manifest["history_sha256"], "Fresh history checksum mismatch")
        require(hashlib.sha256(manifest_bytes + history).hexdigest() == path.parent.name,
                "Fresh manifest/history bytes no longer match the replay case identity")
        require(any(event.get("eventType") == "EVENT_TYPE_WORKFLOW_TASK_COMPLETED"
                    for event in json.loads(history)["events"]), "Export lacks a completed workflow task")
        ids.append(path.parent.name)
    require(ids, "No fresh histories exported")
    validate_replay(ids, terminal_results(output / "replay"))
    return {"status": "passed", "histories": len(ids), "source_revision": run["source_revision"],
            "sdk_version": run["sdk_version"], "duration_seconds": run["duration_seconds"]}


def git(*args):
    return subprocess.check_output(["git", *args], cwd=ROOT, text=True).strip()


def run_phase(output, phase, arguments, env):
    started = time.monotonic()
    with (output / f"{phase}.log").open("w") as log:
        result = subprocess.run(
            ["go", "run", ".", "integration-test", "-log-dir", str(output / phase), *arguments],
            cwd=ROOT / "internal/cmd/build", env=env, stdout=log, stderr=subprocess.STDOUT,
        )
    return {"returncode": result.returncode, "duration_seconds": round(time.monotonic() - started, 3)}


def checkout_identity():
    env = dict(os.environ, GOWORK="off")
    forbidden = [name for name in env if name.startswith(("TEMPORAL_HISTORY_", "TEMPORAL_TEST_HISTORY_",
                                                         "TEMPORAL_REPLAY_HISTORY_"))]
    require(not forbidden, "Unset inherited history export/replay overrides before running the fresh gate")
    identity = json.loads(subprocess.check_output(
        ["go", "list", "-m", "-json", "go.temporal.io/sdk"], cwd=ROOT / "test", env=env, text=True))
    require(Path(identity["Dir"]).resolve() == ROOT, "Integration module is not using the checkout SDK")
    version = re.search(r'SDKVersion\s*=\s*"([^"]+)"', (ROOT / "internal/version.go").read_text())
    require(version is not None, "Cannot identify checkout SDK version")
    return env, {"source_revision": git("rev-parse", "HEAD"), "sdk_version": version.group(1),
                 "sdk_module_is_checkout": True}


def replay(output, record, env):
    require(list((output / "cases").rglob("manifest.json")), "No fresh histories exported")
    record["replay"] = run_phase(
        output, "replay", ["-module", "test", "-packages", ".", "-run", "^TestHistoryCorpusReplay$"],
        dict(env, TEMPORAL_REPLAY_HISTORY_DIR=str(output / "cases"),
             TEMPORAL_HISTORY_REPLAY_SDK_VERSION=record["sdk_version"]),
    )
    require(record["replay"]["returncode"] == 0, "Strict fresh replay failed; inspect local replay.log")


def replay_existing(output, capture_logs):
    started = time.monotonic()
    env, record = checkout_identity()
    terminal_results(capture_logs)
    record["capture"] = {"returncode": 0}
    require(output.is_dir(), "No fresh histories exported")
    require(not (output / "run.json").exists(), "Fresh histories already have a replay receipt")
    try:
        replay(output, record, env)
    finally:
        record["duration_seconds"] = round(time.monotonic() - started, 3)
        (output / "run.json").write_text(json.dumps(record, indent=2) + "\n")
    return verify(output)


def run(output):
    started = time.monotonic()
    require(not git("status", "--porcelain", "--untracked-files=normal"),
            "Commit checkout sources and recipes before fresh capture")
    require(not output.exists(), "Fresh output directory already exists; choose a new directory")
    output.mkdir(parents=True)
    env, record = checkout_identity()
    try:
        record["capture"] = run_phase(
            output, "capture", ["-dev-server"],
            dict(env, TEMPORAL_TEST_HISTORY_DIR=str(output / "cases")),
        )
        require(record["capture"]["returncode"] == 0, "Fresh capture failed; inspect local capture.log")
        replay(output, record, env)
    finally:
        record["duration_seconds"] = round(time.monotonic() - started, 3)
        (output / "run.json").write_text(json.dumps(record, indent=2) + "\n")
    return verify(output)


def main():
    parser = argparse.ArgumentParser(description=__doc__)
    commands = parser.add_subparsers(dest="command", required=True)
    fresh = commands.add_parser("run", help="Run integration tests with export enabled and strictly replay every original")
    fresh.add_argument("--output", type=Path)
    existing = commands.add_parser("replay", help="Replay histories exported by a successful integration test run")
    existing.add_argument("output", type=Path)
    existing.add_argument("--capture-logs", type=Path, required=True)
    check = commands.add_parser("verify", help="Recheck exact local files and complete capture/replay outcomes")
    check.add_argument("output", type=Path)
    args = parser.parse_args()
    output = args.output
    if output is None:
        parent = ROOT / ".build/history-corpus/fresh"
        parent.mkdir(parents=True, exist_ok=True)
        # Reserve a unique name without accepting stale files from any previous run.
        output = Path(tempfile.mkdtemp(prefix="checkout-", dir=parent))
        output.rmdir()
    output = output.resolve()
    existed = output.exists()
    try:
        if args.command == "run":
            summary = run(output)
        elif args.command == "replay":
            summary = replay_existing(output, args.capture_logs)
        else:
            summary = verify(output)
    except (ValueError, KeyError, OSError, subprocess.CalledProcessError) as error:
        summary = {"status": "failed", "error": str(error)}
    if args.command == "run" and not existed and output.exists():
        (output / "summary.json").write_text(json.dumps(summary, indent=2) + "\n")
    print(json.dumps(summary, indent=2))
    return 0 if summary["status"] == "passed" else 1


if __name__ == "__main__":
    raise SystemExit(main())
