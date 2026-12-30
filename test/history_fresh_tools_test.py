import hashlib
import importlib.util
import json
from pathlib import Path
import tempfile
import unittest


SPEC = importlib.util.spec_from_file_location("history_fresh", Path(__file__).with_name("history-fresh.py"))
FRESH = importlib.util.module_from_spec(SPEC)
SPEC.loader.exec_module(FRESH)


class FreshReplayTests(unittest.TestCase):
    def setUp(self):
        self.output = Path(self.enterContext(tempfile.TemporaryDirectory()))
        self.record = {"source_revision": "source", "sdk_version": "sdk", "duration_seconds": 1,
                       "capture": {"returncode": 0}, "replay": {"returncode": 0}}
        self.write_record()

    def write_record(self):
        (self.output / "run.json").write_text(json.dumps(self.record))

    def export_case(self):
        history = b'{"events":[{"eventType":"EVENT_TYPE_WORKFLOW_TASK_COMPLETED"}]}'
        manifest = json.dumps({
            "schema_version": 1, "workflow_environment": "local", "source_revision": "source",
            "replay_factory_revision": "source", "sdk_version": "sdk",
            "history_sha256": hashlib.sha256(history).hexdigest(),
        }).encode()
        case = hashlib.sha256(manifest + history).hexdigest()
        directory = self.output / "cases" / case
        directory.mkdir(parents=True)
        (directory / "manifest.json").write_bytes(manifest)
        (directory / "history.json").write_bytes(history)
        return case

    def replay_outcomes(self, *cases):
        replay = self.output / "replay"
        replay.mkdir(exist_ok=True)
        rows = [dict(Package=FRESH.PACKAGE, Test=f"TestHistoryCorpusReplay/{case}", Action=action)
                for case, action in cases]
        rows += [dict(Package=FRESH.PACKAGE, Test="TestHistoryCorpusReplay", Action="pass"),
                 dict(Package=FRESH.PACKAGE, Action="pass")]
        (replay / "go-test.json").write_text("".join(json.dumps(row) + "\n" for row in rows))

    def test_verify_accepts_complete_strict_replay_without_collection_receipts(self):
        self.replay_outcomes((self.export_case(), "pass"))
        self.assertEqual(FRESH.verify(self.output)["histories"], 1)

    def test_empty_export_fails(self):
        with self.assertRaisesRegex(ValueError, "No fresh histories"):
            FRESH.verify(self.output)

    def test_capture_or_replay_command_failure_is_fatal(self):
        self.replay_outcomes((self.export_case(), "pass"))
        for phase in ("capture", "replay"):
            with self.subTest(phase=phase):
                self.record[phase]["returncode"] = 1
                self.write_record()
                with self.assertRaisesRegex(ValueError, "Capture or replay command failed"):
                    FRESH.verify(self.output)
                self.record[phase]["returncode"] = 0

    def test_replay_requires_exactly_one_pass_per_export(self):
        case = self.export_case()
        for outcomes in ([], [(case, "skip")], [(case, "fail")], [(case, "pass"), ("extra", "pass")],
                         [(case, "pass"), (case, "pass")]):
            with self.subTest(outcomes=outcomes):
                self.replay_outcomes(*outcomes)
                with self.assertRaises(ValueError):
                    FRESH.verify(self.output)

    def test_corrupt_history_fails(self):
        case = self.export_case()
        self.replay_outcomes((case, "pass"))
        (self.output / "cases" / case / "history.json").write_text("{}")
        with self.assertRaisesRegex(ValueError, "Fresh history checksum mismatch"):
            FRESH.verify(self.output)

    def test_ci_reuses_the_required_integration_run_without_gating_on_replay(self):
        workflow = (FRESH.ROOT / ".github/workflows/ci.yml").read_text()
        job = workflow.split("  integ-test-cache:\n", 1)[1].split("\n  cloud-test:", 1)[0]
        self.assertEqual(job.count("go run . integration-test -dev-server"), 1)
        self.assertIn("TEMPORAL_TEST_HISTORY_DIR:", job)
        step = job.split("      - name: Strictly replay fresh Go histories", 1)[1].split("      - name:", 1)[0]
        self.assertIn("continue-on-error: true", step)
        self.assertIn("python3 test/history-fresh.py replay", step)
        self.assertNotIn("path: .build/history-corpus", job)
        aggregate = workflow.split("  required-pr-checks:\n", 1)[1]
        self.assertIn("- integ-test-cache", aggregate)
        self.assertNotIn("history-replay", aggregate)


if __name__ == "__main__":
    unittest.main()
