import copy
import importlib.util
from pathlib import Path
import unittest


SPEC = importlib.util.spec_from_file_location("history_fresh", Path(__file__).with_name("history-fresh.py"))
FRESH = importlib.util.module_from_spec(SPEC)
SPEC.loader.exec_module(FRESH)


class FreshSelectionTests(unittest.TestCase):
    def test_selection_uses_declared_runners_and_methods(self):
        declarations = [
            {"runner": "TestSuite", "method": "TestZulu"},
            {"runner": "TestStandalone", "method": "TestStandalone"},
            {"runner": "TestSuite", "method": "TestAlpha"},
        ]
        self.assertEqual("^(TestStandalone|TestSuite)$/^(TestAlpha|TestStandalone|TestZulu)$",
                         FRESH.declaration_selection(declarations))

    def test_empty_selection_fails_instead_of_matching_every_test(self):
        with self.assertRaisesRegex(ValueError, "No committed export declarations"):
            FRESH.declaration_selection([])


class FreshAccountingTests(unittest.TestCase):
    def setUp(self):
        self.definitions = ["Suite/TestProducer", "Suite/TestNoStarts", "Suite/TestSkipped"]
        self.cases = [{"test_id": "Suite/TestProducer/nested"}]
        self.outcomes = {name: "pass" for name in self.definitions}
        self.outcomes["Suite/TestSkipped"] = "skip"
        empty = dict(starts=0, schedules=0, schedule_actions=0, executions=0,
                     without_completed_task=0, histories=0)
        self.receipts = [
            dict(empty, test_id="Suite/TestProducer", starts=1, executions=2,
                 without_completed_task=1, histories=1),
            dict(empty, test_id="Suite/TestNoStarts"),
        ]

    def check(self):
        return FRESH.validate_collection(self.definitions, self.cases, self.receipts, self.outcomes)

    def test_explicit_nonproducing_invocations_and_original_skips(self):
        result = self.check()
        self.assertEqual(result["histories"], 1)
        self.assertEqual(result["nonproducing_invocations"], [
            {"test_id": "Suite/TestNoStarts", "invocation_reasons": ["no-start-or-schedule-observed"]},
        ])
        self.assertEqual(result["original_test_skips"], ["Suite/TestSkipped"])

    def test_empty_export_fails(self):
        self.cases.clear()
        with self.assertRaisesRegex(ValueError, "No fresh histories"):
            self.check()

    def test_missing_outcome_or_receipt_fails(self):
        for missing in ("outcome", "receipt"):
            with self.subTest(missing=missing):
                outcomes, receipts = copy.deepcopy(self.outcomes), copy.deepcopy(self.receipts)
                if missing == "outcome":
                    del outcomes["Suite/TestNoStarts"]
                else:
                    receipts.pop()
                with self.assertRaises(ValueError):
                    FRESH.validate_collection(self.definitions, self.cases, receipts, outcomes)

    def test_missing_export_and_incomplete_traversal_fail(self):
        for field in ("histories", "executions"):
            with self.subTest(field=field):
                receipts = copy.deepcopy(self.receipts)
                receipts[0][field] += 1
                with self.assertRaises(ValueError):
                    FRESH.validate_collection(self.definitions, self.cases, receipts, self.outcomes)

    def test_no_completed_task_and_zero_action_schedule_are_explicit(self):
        for overrides, reason in [
            (dict(starts=1, executions=1, without_completed_task=1), "no-completed-workflow-task"),
            (dict(schedules=1), "schedule-no-action-observed"),
        ]:
            with self.subTest(reason=reason):
                receipts = copy.deepcopy(self.receipts)
                receipts[1].update(overrides)
                result = FRESH.validate_collection(self.definitions, self.cases, receipts, self.outcomes)
                self.assertEqual(result["nonproducing_invocations"][0]["invocation_reasons"], [reason])

    def test_strict_replay_requires_every_case_without_skips(self):
        FRESH.validate_replay(["case"], {"TestHistoryCorpusReplay": "pass",
                                        "TestHistoryCorpusReplay/case": "pass"})
        for outcome in (None, "skip", "fail"):
            with self.subTest(outcome=outcome):
                results = {"TestHistoryCorpusReplay": "pass"}
                if outcome is not None:
                    results["TestHistoryCorpusReplay/case"] = outcome
                with self.assertRaises(ValueError):
                    FRESH.validate_replay(["case"], results)

    def test_ci_is_fork_safe_required_and_does_not_upload_raw_data(self):
        workflow = (FRESH.ROOT / ".github/workflows/ci.yml").read_text()
        job = workflow.split("  fresh-history-replay:\n", 1)[1].split("  history-replay:\n", 1)[0]
        self.assertIn("python3 test/history-fresh.py run", job)
        for forbidden in ("secrets.", "upload-artifact", "history_ci.py", "pull_request_target", "\n    if:"):
            self.assertNotIn(forbidden, job)
        aggregate = workflow.split("  required-pr-checks:\n", 1)[1]
        self.assertIn("- fresh-history-replay", aggregate)
        self.assertIn("always()", aggregate)
        self.assertIn("needs.fresh-history-replay.result", aggregate)
        self.assertIn('test "$FRESH_HISTORY_RESULT" = success', aggregate)


if __name__ == "__main__":
    unittest.main()
