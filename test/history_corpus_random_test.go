package test_test

import "go.temporal.io/sdk/worker"

const historyCorpusRandomFactory = "go.temporal.io/sdk/test:newWorkflowRandomHistoryReplayer"

func init() {
	historyCorpusFactories[historyCorpusRandomFactory] = newWorkflowRandomHistoryReplayer
}

func (ts *WorkflowRandomTestSuite) exportHistory(recipes ...string) {
	declareSharedHistoryCorpus(ts.T(), ts.historyCorpus, historyCorpusRandomFactory, recipes...)
}

func newWorkflowRandomHistoryReplayer() worker.WorkflowReplayer {
	r := worker.NewWorkflowReplayer()
	r.RegisterWorkflow(workflowRandomSimpleWorkflow)
	r.RegisterWorkflow(workflowRandomReplayWorkflow)
	r.RegisterWorkflow(workflowRandomResetWorkflow)
	r.RegisterWorkflow(workflowRandomResetLateSourceWorkflow)
	r.RegisterWorkflow(workflowRandomContinueAsNewWorkflow)
	return r
}
