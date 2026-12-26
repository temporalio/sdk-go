import runpy
from pathlib import Path
import unittest


TOOLS = runpy.run_path(str(Path(__file__).with_name("history-corpus.py")))


class HistoryCorpusSelectionTests(unittest.TestCase):
    def test_selection_uses_only_enabled_committed_map_entries(self):
        definitions = TOOLS["parse_history_definitions"](
            '''var historyCorpusTests = map[string]bool{
    "TestZulu": true,
    "TestDisabled": false,
    "TestAlpha_Subcase": true,
}
var unrelated = map[string]bool{"TestOutside": true}
'''
        )
        self.assertEqual(["TestAlpha_Subcase", "TestZulu"], definitions)
        self.assertEqual(
            "TestIntegrationSuite/^(TestAlpha_Subcase|TestZulu)$",
            TOOLS["selection_regex"](definitions),
        )

    def test_missing_map_fails_instead_of_selecting_the_entire_suite(self):
        with self.assertRaisesRegex(ValueError, "literal map"):
            TOOLS["parse_history_definitions"]("package test_test")

    def test_empty_selection_fails_instead_of_matching_every_test(self):
        with self.assertRaisesRegex(ValueError, "no explicit test opt-ins"):
            TOOLS["parse_history_definitions"](
                'var historyCorpusTests = map[string]bool{\n"TestDisabled": false,\n}'
            )


if __name__ == "__main__":
    unittest.main()
