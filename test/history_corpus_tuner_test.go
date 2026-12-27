package test_test

import (
	"go.temporal.io/sdk/interceptor"
	"go.temporal.io/sdk/worker"
)

const historyCorpusTunerFactory = "go.temporal.io/sdk/test:newTunerHistoryReplayer"

func init() {
	historyCorpusFactories[historyCorpusTunerFactory] = newTunerHistoryReplayer
}

func (ts *WorkerTunerTestSuite) exportHistory(recipes ...string) {
	declareSharedHistoryCorpus(ts.T(), ts.historyCorpus, historyCorpusTunerFactory, recipes...)
}

func newTunerHistoryReplayer() worker.WorkflowReplayer {
	activityAliases := map[string]string{}
	// The original tuner workflow passes function values for both activity kinds.
	aliases := &historyCorpusActivityAliases{Aliases: activityAliases, RemoteAliases: activityAliases}
	r, err := worker.NewWorkflowReplayerWithOptions(worker.WorkflowReplayerOptions{
		Interceptors: []interceptor.WorkerInterceptor{aliases},
	})
	if err != nil {
		panic(err)
	}
	registrations := &historyCorpusRegistrationAdapter{Replayer: r, Aliases: aliases.Aliases}
	(&Workflows{}).register(registrations)
	(&Activities{}).register(registrations)
	return r
}
