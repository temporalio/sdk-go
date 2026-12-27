import hashlib
import importlib.util
import json
import os
from pathlib import Path
import tempfile
import unittest
from unittest.mock import patch


SPEC = importlib.util.spec_from_file_location("history_ci", Path(__file__).with_name("history_ci.py"))
CI = importlib.util.module_from_spec(SPEC)
SPEC.loader.exec_module(CI)


def sha(data):
    return hashlib.sha256(data).hexdigest()


class HistoryCITests(unittest.TestCase):
    def setUp(self):
        self.temp = tempfile.TemporaryDirectory()
        self.addCleanup(self.temp.cleanup)
        self.root = Path(self.temp.name)
        case = self.root / "1.53.0" / "recipe" / "case"
        case.mkdir(parents=True)
        self.case = case
        history = json.dumps({"events": [{"eventType": "EVENT_TYPE_WORKFLOW_TASK_COMPLETED"}]}).encode()
        manifest = {
            "schema_version": 1, "workflow_environment": "local", "sdk_version": "v1.53.0",
            "source_revision": "a" * 40, "replay_factory_revision": "b" * 40,
            "replay_factory": "example:original", "workflow_type": "original",
            "test_id": "OriginalSuite/TestOriginal", "workflow_id": "workflow", "run_id": "run",
            "history_sha256": sha(history),
        }
        manifest_bytes = json.dumps(manifest).encode()
        sidecar = json.dumps({
            "schema_version": 1, "external_payloads": [],
            "manifest_sha256": sha(manifest_bytes), "history_sha256": sha(history),
        }).encode()
        (case / "history.json").write_bytes(history)
        (case / "manifest.json").write_bytes(manifest_bytes)
        (case / "case.json").write_bytes(sidecar)
        self.index = {
            "schema_version": 1, "dataset": "fixture", "producing_sdk": "v1.53.0",
            "source_revision": "a" * 40, "replay_factory_revision": "b" * 40,
            "counts": {"retained_histories": 1},
            "cases": [dict(manifest, path="1.53.0/recipe/case", recipe=manifest["replay_factory"],
                           manifest_sha256=sha(manifest_bytes), case_sha256=sha(sidecar))],
        }
        self.save_index()

    def save_index(self):
        (self.root / "index.json").write_text(json.dumps(self.index))

    def test_valid_original_bytes_and_pin(self):
        _, cases = CI.validate(self.root)
        self.assertEqual(1, len(cases))
        ref = self.root / "ref"
        ref.write_text("c" * 40 + "\n")
        self.assertEqual("c" * 40, CI.read_ref(ref))
        ref.write_text("main\n")
        with self.assertRaisesRegex(ValueError, "pin a reviewed corpus commit"):
            CI.read_ref(ref)
        ref.unlink()
        with self.assertRaisesRegex(ValueError, "corpus import/pin is not ready"):
            CI.read_ref(ref)

    def test_corruption_is_fatal(self):
        (self.case / "history.json").write_text("{}")
        with self.assertRaisesRegex(ValueError, "SHA-256 mismatch"):
            CI.validate(self.root)

    def test_paths_and_symlinks_are_rejected(self):
        for value in ("../outside", "/outside", "a\\b"):
            with self.assertRaises(ValueError):
                CI.child(self.root, value)
        (self.case / "history.json").unlink()
        (self.case / "history.json").symlink_to(self.root / "index.json")
        with self.assertRaisesRegex(ValueError, "symlinks"):
            CI.validate(self.root)

    def test_unindexed_manifests_are_rejected(self):
        (self.root / "manifest.json").write_text("{}")
        with self.assertRaisesRegex(ValueError, "exactly match"):
            CI.validate(self.root)

    def test_missing_task_is_not_a_skip(self):
        data = b'{"events":[]}'
        (self.case / "history.json").write_bytes(data)
        entry = self.index["cases"][0]
        manifest = json.loads((self.case / "manifest.json").read_text())
        manifest["history_sha256"] = sha(data)
        mb = json.dumps(manifest).encode()
        (self.case / "manifest.json").write_bytes(mb)
        sidecar = {"schema_version": 1, "external_payloads": [], "manifest_sha256": sha(mb), "history_sha256": sha(data)}
        sb = json.dumps(sidecar).encode()
        (self.case / "case.json").write_bytes(sb)
        entry.update(manifest_sha256=sha(mb), history_sha256=sha(data), case_sha256=sha(sb))
        self.save_index()
        with self.assertRaisesRegex(ValueError, "refusing a skipped replay"):
            CI.validate(self.root)

    def test_external_payload_references_are_not_silently_ignored(self):
        with self.assertRaisesRegex(ValueError, "does not restore"):
            CI.no_external_references({"metadata": {"__temporal_external_storage_reference": "dHJ1ZQ=="}})

    def test_live_export_environment_is_rejected(self):
        with patch.dict(os.environ, {"TEMPORAL_TEST_HISTORY_DIR": "/not-allowed"}):
            with self.assertRaisesRegex(ValueError, "never exports live histories"):
                CI.replay(self.root, self.root / "work", False)


if __name__ == "__main__":
    unittest.main()
