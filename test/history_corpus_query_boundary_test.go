package test_test

import "go.temporal.io/sdk/worker"

const historyCorpusQueryBoundaryFactory = "go.temporal.io/sdk/test:newQueryBoundaryHistoryReplayer"

func init() {
	historyCorpusFactories[historyCorpusQueryBoundaryFactory] = newQueryBoundaryHistoryReplayer
}

func newQueryBoundaryHistoryReplayer() worker.WorkflowReplayer {
	r := worker.NewWorkflowReplayer()
	r.RegisterWorkflow(queryClosedWorkflowWithPendingSignal)
	r.RegisterWorkflow(staleQueryReplayWorkflow)
	return r
}
