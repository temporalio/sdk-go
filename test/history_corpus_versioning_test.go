package test_test

import (
	"go.temporal.io/sdk/worker"
	"go.temporal.io/sdk/workflow"
)

const historyCorpusLegacyVersioningFactory = "go.temporal.io/sdk/test:newLegacyVersioningHistoryReplayer"
const historyCorpusDeploymentBuildIDFactory = "go.temporal.io/sdk/test:newDeploymentBuildIDHistoryReplayer"

func init() {
	historyCorpusFactories[historyCorpusLegacyVersioningFactory] = newLegacyVersioningHistoryReplayer
	historyCorpusFactories[historyCorpusDeploymentBuildIDFactory] = newDeploymentBuildIDHistoryReplayer
}

func (ts *WorkerVersioningTestSuite) exportHistory(recipes ...string) {
	declareSharedHistoryCorpus(ts.T(), ts.historyCorpus, historyCorpusLegacyVersioningFactory, recipes...)
}

func (ts *WorkerDeploymentTestSuite) exportHistory(recipes ...string) {
	declareSharedHistoryCorpus(ts.T(), ts.historyCorpus, historyCorpusDeploymentBuildIDFactory, recipes...)
}

func newLegacyVersioningHistoryReplayer() worker.WorkflowReplayer {
	r := worker.NewWorkflowReplayer()
	w := &Workflows{}
	r.RegisterWorkflow(w.BuildIDWorkflow)
	r.RegisterWorkflow(w.WaitSignalToStart)
	r.RegisterWorkflow(w.Basic)
	return r
}

func newDeploymentBuildIDHistoryReplayer() worker.WorkflowReplayer {
	r := worker.NewWorkflowReplayer()
	w := &Workflows{}
	r.RegisterWorkflowWithOptions(w.BuildIDWorkflow, workflow.RegisterOptions{
		Name: "BuildIDWorkflow", VersioningBehavior: workflow.VersioningBehaviorAutoUpgrade,
	})
	r.RegisterWorkflowWithOptions(w.BasicSession, workflow.RegisterOptions{
		Name: "SessionBuildIDWorkflow", VersioningBehavior: workflow.VersioningBehaviorAutoUpgrade,
	})
	return r
}
