package test_test

import (
	"go.temporal.io/sdk/interceptor"
	"go.temporal.io/sdk/temporal"
	"go.temporal.io/sdk/worker"
)

const historyCorpusReadOnlyFactory = "go.temporal.io/sdk/test:newReadOnlyHistoryReplayer"

func init() {
	historyCorpusFactories[historyCorpusReadOnlyFactory] = newReadOnlyHistoryReplayer
}

func (ts *WorkflowReadOnlyTestSuite) exportHistory(recipes ...string) {
	declareSharedHistoryCorpus(ts.T(), ts.historyCorpus, historyCorpusReadOnlyFactory, recipes...)
}

func newReadOnlyHistoryReplayer() worker.WorkflowReplayer {
	isReadOnlyRec = &isReadOnlyRecorder{calls: map[string]bool{}}
	plugin, err := temporal.NewSimplePlugin(temporal.SimplePluginOptions{
		Name:               "is-readonly-plugin",
		WorkerInterceptors: []interceptor.WorkerInterceptor{&isReadOnlyWorkerInterceptor{}},
	})
	if err != nil {
		panic(err)
	}
	r, err := worker.NewWorkflowReplayerWithOptions(worker.WorkflowReplayerOptions{
		Plugins: []worker.Plugin{plugin},
	})
	if err != nil {
		panic(err)
	}
	r.RegisterWorkflow(isReadOnlyWorkflow)
	return r
}
