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

    def test_shared_suite_selection(self):
        definitions = TOOLS["parse_suite_definitions"](
            'var historyCorpusSuiteTests = map[string]string{\n'
            '"TestWorkerHeartbeatSuite/TestWorkerHeartbeatBasic": historyCorpusHeartbeatFactory,\n}'
        )
        self.assertEqual(
            "^(TestIntegrationSuite|TestWorkerHeartbeatSuite)$/^(TestBasic|TestWorkerHeartbeatBasic)$",
            TOOLS["selection_regex"](["TestBasic"], definitions),
        )

    def test_unknown_shared_lifecycle_fails_closed(self):
        with self.assertRaisesRegex(ValueError, "workflow unavailable"):
            TOOLS["backport_heartbeat_capture"]("package test_test")

    def test_shared_client_capture_preserves_original_bootstrap_and_worker_lifecycle(self):
        base = '''type ConfigAndClientSuiteBase struct {
\t\ttaskQueueName string
}
func (ts *ConfigAndClientSuiteBase) newDefaultClientOptions(opts ...ConfigureClientOptions) client.Options {
\tfor _, opt := range opts { opt(&options) }
\treturn options
}
'''
        patched = TOOLS["backport_shared_client_options"](base)
        self.assertLess(patched.index("opt(&options)"), patched.index("historyCorpusClientOptions(&options)"))
        self.assertEqual(patched, TOOLS["backport_shared_client_options"](patched))
        for receiver, teardown in [
            ("DynamicWorkflowTestSuite", ""), ("AsyncBindingsTestSuite", "originalWorkerStop()"),
            ("WorkflowRandomTestSuite", "originalWorkerStop()"),
            ("WorkflowReadOnlyTestSuite", "originalWorkerStop()"),
            ("WorkerTunerTestSuite", ""),
            ("WorkerVersioningTestSuite", ""),
            ("WorkerDeploymentTestSuite", ""),
        ]:
            original = f'''type {receiver} struct {{
\tConfigAndClientSuiteBase
}}
func (ts *{receiver}) SetupSuite() {{
\tts.InitConfigAndNamespace()
\tts.InitClient()
}}
func (ts *{receiver}) SetupTest() {{
\tts.taskQueueName = taskQueuePrefix + "-" + ts.T().Name()
\toriginalWorkerSetup()
}}
'''
            if teardown:
                original += f"func (ts *{receiver}) TearDownTest() {{\n\t{teardown}\n}}\n"
            result = TOOLS["backport_shared_suite_capture"](original, receiver)
            self.assertLess(result.index("configureHistoryCorpusSuite"), result.index("InitConfigAndNamespace"))
            self.assertIn("originalWorkerSetup()", result)
            if teardown:
                self.assertIn("defer ts.historyCorpus.finish(ts.T())\n\toriginalWorkerStop()", result)
            self.assertEqual(result, TOOLS["backport_shared_suite_capture"](result, receiver))
        with self.assertRaisesRegex(ValueError, "Unreviewed shared"):
            TOOLS["backport_shared_suite_capture"]("unknown", "UnreviewedSuite")

    def test_declaration_selector_and_capture_only_backport(self):
        declaration = {
            "id": "TestOriginalSuite/TestOriginal", "receiver": "OriginalSuite",
            "runner": "TestOriginalSuite", "method": "TestOriginal",
            "recipe": "example:original-recipe",
        }
        original = "func (s *OriginalSuite) TestOriginal() {\n\toriginalBehavior()\n}\n"
        patched, found = TOOLS["backport_declaration"](original, declaration)
        self.assertTrue(found)
        self.assertEqual(
            original.replace("{\n", '{\n\ts.exportHistory("example:original-recipe")\n', 1),
            patched,
        )
        self.assertEqual((patched, True), TOOLS["backport_declaration"](patched, declaration))
        self.assertEqual((original, False), TOOLS["backport_declaration"](
            original, dict(declaration, method="TestAbsent")
        ))
        self.assertEqual(
            "^(TestOriginalSuite)$/^(TestOriginal)$",
            TOOLS["declaration_selection"]([declaration]),
        )
        with self.assertRaisesRegex(ValueError, "no explicit exportHistory"):
            TOOLS["declaration_selection"]([])
        standalone = dict(declaration, id="TestStandalone", receiver="",
                          runner="TestStandalone", method="TestStandalone")
        original_standalone = "func TestStandalone(test *testing.T) {\n\toriginalBehavior()\n}\n"
        patched_standalone, found = TOOLS["backport_declaration"](original_standalone, standalone)
        self.assertTrue(found)
        self.assertEqual(
            original_standalone.replace("{\n", '{\n\texportHistory(test, "example:original-recipe")\n', 1),
            patched_standalone,
        )
        self.assertEqual((patched_standalone, True),
                         TOOLS["backport_declaration"](patched_standalone, standalone))

    def test_nexus_context_backport_preserves_original_client_options(self):
        original = '''func newTestContext(t *testing.T, ctx context.Context, optionFuncs ...testContextOption) *testContext {
\tc, err := clientBase.newDefaultClientContext(ctx, func(clientOptions *client.Options) {
\t\tclientOptions.DataConverter = options.dataConverter
\t})
\trequire.NoError(t, err)
\t_, err = c.OperatorService().CreateNexusEndpoint(ctx, &originalEndpoint{
\t})
\trequire.NoError(t, err)
\treturn originalContext(c)
}
func nextOriginalHelper() {}
'''
        patched = TOOLS["backport_nexus_context_capture"](original)
        restored = patched.replace("\tvar historyClient client.Client\n", "").replace(
            "\t\tobserveNexusHistoryClient(t, clientOptions, func() client.Client { return historyClient })\n", ""
        ).replace("\thistoryClient = c\n", "")
        self.assertEqual(original, restored)
        self.assertEqual(patched, TOOLS["backport_nexus_context_capture"](patched))
        with self.assertRaisesRegex(ValueError, "unavailable"):
            TOOLS["backport_nexus_context_capture"]("unknown")

    def test_owned_storage_fixture_backport_preserves_original_lifecycle(self):
        original = '''type ExternalStorageTestSuite struct {
\tworker worker.Worker
}
func (s *ExternalStorageTestSuite) SetupTest() {
\ts.client, err = s.newDefaultClient(func(options *client.Options) {
\t\toptions.ExternalStorage = converter.ExternalStorage{
\t\t\tDrivers: []converter.StorageDriver{s.driver},
\t\t\tPayloadSizeThreshold: extStoreThreshold,
\t\t}
\t})
\ts.worker = worker.New(s.client, s.taskQueueName, worker.Options{
\t})
}
func (s *ExternalStorageTestSuite) TearDownTest() {
\ts.worker.Stop()
\tif s.client != nil {
\t\ts.client.Close()
\t}
}
// oversized returns original test data.
func originalWorkflow() {}
'''
        patched = TOOLS["backport_storage_inline_capture"](original)
        self.assertLess(patched.index("s.worker.Stop()"), patched.index("s.historyCorpus.finish"))
        self.assertLess(patched.index("s.historyCorpus.finish"), patched.index("s.client.Close()"))
        restored = patched
        for line in [
            "\thistoryCorpus *historyCorpusSuiteObserver\n",
            "\t\ts.historyCorpus = newHistoryCorpusSuiteObserver(options, s.T, func() client.Client { return s.client })\n",
            "\ts.historyCorpus.begin(s.T())\n",
            "\ts.historyCorpus.finish(s.T())\n",
        ]:
            restored = restored.replace(line, "")
        self.assertEqual(original, restored)
        self.assertEqual(patched, TOOLS["backport_storage_inline_capture"](patched))
        released = original.replace("\tif s.client != nil {\n\t\ts.client.Close()\n\t}\n",
                                    "\ts.client.Close()\n")
        released_patched = TOOLS["backport_storage_inline_capture"](released)
        self.assertIn("\ts.worker.Stop()\n\ts.historyCorpus.finish(s.T())\n\ts.client.Close()\n",
                      released_patched)

    def test_transfer_client_backport_stages_before_original_close(self):
        source = '''func (ts *IntegrationTestSuite) newTransferTypesClientAndWorker(taskQueue string) (client.Client, worker.Worker) {
\tc, err := ts.newIntegrationTestClient()
\tts.NoError(err)
\treturn c, worker.New(c, taskQueue, worker.Options{})
}
func (ts *IntegrationTestSuite) TestOne() {
\tdefer c.Close()
\tdefer w.Stop()
}
func (ts *IntegrationTestSuite) TestTwo() {
\tdefer c.Close()
\tdefer w.Stop()
}
'''
        result = TOOLS["backport_transfer_client_capture"](source)
        self.assertEqual(2, result.count("defer ts.stageHistoryCorpus()"))
        self.assertEqual(1, result.count("configureOwnedHistoryClient(options"))
        self.assertEqual(2, result.count("defer c.Close()\n\tdefer ts.stageHistoryCorpus()\n\tdefer w.Stop()"))
        self.assertEqual(result, TOOLS["backport_transfer_client_capture"](result))
        released = source.replace("newIntegrationTestClient()", "newDefaultClient()")
        released_result = TOOLS["backport_transfer_client_capture"](released)
        self.assertIn("ts.newDefaultClient(func(options", released_result)
        self.assertNotIn("newIntegrationTestClient", released_result)
        self.assertEqual(2, released_result.count("defer ts.stageHistoryCorpus()"))

    def test_serialization_client_backport_retains_codec_and_cleanup_order(self):
        source = '''func (ts *IntegrationTestSuite) newSerCtxClientAndWorker(taskQueue string) {
\tc, err := ts.newDefaultClient(func(options *client.Options) {
\t\toptions.DataConverter = codecDC
\t})
}
func (ts *IntegrationTestSuite) TestSerializationContext_EndToEnd() {
\tdefer c.Close()
\tdefer w.Stop()
\toriginalBehavior()
}
type intTestNexusInput struct {}
'''
        patched = TOOLS["backport_serialization_context_capture"](source)
        restored = patched.replace(
            "\t\tts.configureOwnedHistoryClient(options, func() client.Client { return c })\n", ""
        ).replace("\tdefer ts.stageHistoryCorpus()\n", "").replace(
            "\tvar c client.Client\n\tvar err error\n\tc, err = ts.newDefaultClient(",
            "\tc, err := ts.newDefaultClient(",
        )
        self.assertEqual(source, restored)
        self.assertIn("defer c.Close()\n\tdefer ts.stageHistoryCorpus()\n\tdefer w.Stop()", patched)
        self.assertEqual(patched, TOOLS["backport_serialization_context_capture"](patched))

    def test_event_group_client_backport_preserves_original_converter_variants(self):
        for method, converter_name in [
            ("TestEventGroups_LabelPayloadCodec", "codecDC"),
            ("TestEventGroups_LabelPayloadIgnoresCustomConverter", "customDC"),
        ]:
            source = f'''func (ts *IntegrationTestSuite) {method}() {{
\tc, err := ts.newDefaultClient(func(options *client.Options) {{
\t\toptions.DataConverter = {converter_name}
\t}})
\tts.T().Cleanup(c.Close)
\toriginalBehavior()
}}
'''
            patched = TOOLS["backport_event_group_clients"](source)
            restored = patched.replace(
                "\tvar c client.Client\n\tvar err error\n\tc, err = ts.newDefaultClient(",
                "\tc, err := ts.newDefaultClient(",
            ).replace("\t\tts.configureOwnedHistoryClient(options, func() client.Client { return c })\n", "").replace(
                "\tts.T().Cleanup(ts.stageHistoryCorpus)\n", "")
            self.assertEqual(source, restored)
            self.assertEqual(patched, TOOLS["backport_event_group_clients"](patched))

    def test_integration_codec_client_backport_preserves_converter(self):
        source = '''func (ts *IntegrationTestSuite) TestRawValueQueryMetadata() {
\tc, err := ts.newDefaultClient(func(options *client.Options) {
\t\toptions.DataConverter = zlibConv
\t})
}
'''
        result = TOOLS["backport_integration_alternate_clients"](source)
        self.assertEqual(source, result.replace("\t\tts.observeHistoryClient(options)\n", ""))
        self.assertEqual(1, result.count("ts.observeHistoryClient(options)"))
        self.assertEqual(result, TOOLS["backport_integration_alternate_clients"](result))

    def test_alternate_client_backport_preserves_original_options(self):
        original = '''func (ts *WorkerHeartbeatTestSuite) TestWorkerHeartbeatPlugins() {
    // original plugin options
\t\toptions.Plugins = []client.Plugin{clientPlugin}
}
func (ts *WorkerHeartbeatTestSuite) newWorkerCommandClient(ctx context.Context) client.Client {
\tc, err := ts.newDefaultClient(func(options *client.Options) {
\t\toptions.ConnectionOptions.DialOptions = []grpc.DialOption{
\t\t\tgrpc.WithUnaryInterceptor(originalObserver),
\t\t}
\t})
}
'''
        patched = TOOLS["backport_heartbeat_alternate_clients"](original)
        self.assertEqual(2, patched.count("ts.observeHistoryClient(options)"))
        self.assertEqual(original, patched.replace("\t\tts.observeHistoryClient(options)\n", ""))
        self.assertEqual(patched, TOOLS["backport_heartbeat_alternate_clients"](patched))
        inline = original.replace("newWorkerCommandClient(ctx context.Context) client.Client", "TestActivityCancelDeliveredWithoutHeartbeat()")
        self.assertEqual(2, TOOLS["backport_heartbeat_alternate_clients"](inline).count("ts.observeHistoryClient(options)"))
        suite_owned = original[:original.index("func (ts *WorkerHeartbeatTestSuite) newWorkerCommandClient")] + '''func (ts *WorkerHeartbeatTestSuite) TestActivityCancelDeliveredWithoutHeartbeat() {
\tw := worker.New(ts.client, tq, worker.Options{})
\trun, err := ts.client.ExecuteWorkflow(ctx, opts, originalWorkflow)
}
'''
        self.assertEqual(1, TOOLS["backport_heartbeat_alternate_clients"](suite_owned).count("ts.observeHistoryClient(options)"))
        with self.assertRaisesRegex(ValueError, "unavailable"):
            TOOLS["backport_heartbeat_alternate_clients"]("package test_test")

    def test_empty_selection_fails_instead_of_matching_every_test(self):
        with self.assertRaisesRegex(ValueError, "no explicit test opt-ins"):
            TOOLS["parse_history_definitions"](
                'var historyCorpusTests = map[string]bool{\n"TestDisabled": false,\n}'
            )


if __name__ == "__main__":
    unittest.main()
