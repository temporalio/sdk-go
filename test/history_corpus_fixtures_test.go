package test_test

import (
	"os"
	"testing"

	"go.temporal.io/sdk/client"
)

// Install before namespace setup, which can create the original suite client
// while probing namespace readiness. Bootstrap starts still have no test owner.
func (ts *ConfigAndClientSuiteBase) configureHistoryCorpusSuite(currentTest func() *testing.T, observer **historyCorpusSuiteObserver) {
	if os.Getenv("TEMPORAL_TEST_HISTORY_DIR") == "" {
		return
	}
	if ts.client != nil || ts.historyCorpusClientOptions != nil {
		currentTest().Fatal("configure shared history observation before namespace/client initialization")
	}
	ts.historyCorpusClientOptions = func(options *client.Options) {
		if *observer != nil {
			currentTest().Fatal("shared history fixture constructed an additional client without an owned-client lifecycle")
		}
		*observer = newHistoryCorpusSuiteObserver(options, currentTest, func() client.Client { return ts.client })
	}
}

func declareSharedHistoryCorpus(t *testing.T, observer *historyCorpusSuiteObserver, defaultRecipe string, recipes ...string) {
	if os.Getenv("TEMPORAL_TEST_HISTORY_DIR") == "" {
		return
	}
	if observer == nil {
		t.Fatal("declared shared history fixture has no observed original suite client")
	}
	declareHistoryCorpus(t, defaultRecipe, recipes...)
	observer.activate(t)
}

func (ts *DynamicWorkflowTestSuite) exportHistory(recipes ...string) {
	declareSharedHistoryCorpus(ts.T(), ts.historyCorpus, historyCorpusDynamicFactory, recipes...)
}

func (ts *AsyncBindingsTestSuite) exportHistory(recipes ...string) {
	declareSharedHistoryCorpus(ts.T(), ts.historyCorpus, historyCorpusBindingsFactory, recipes...)
}

func (s *ExternalStorageTestSuite) exportHistory(recipes ...string) {
	declareSharedHistoryCorpus(s.T(), s.historyCorpus, historyCorpusStorageInlineFactory, recipes...)
}
