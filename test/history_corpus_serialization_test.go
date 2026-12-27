package test_test

import (
	"go.temporal.io/sdk/converter"
	"go.temporal.io/sdk/worker"
)

const historyCorpusSerializationFactory = "go.temporal.io/sdk/test:newSerializationContextHistoryReplayer"

func init() {
	historyCorpusFactories[historyCorpusSerializationFactory] = newSerializationContextHistoryReplayer
}

func newSerializationContextHistoryReplayer() worker.WorkflowReplayer {
	r, err := worker.NewWorkflowReplayerWithOptions(worker.WorkflowReplayerOptions{
		DataConverter: converter.NewCodecDataConverter(converter.GetDefaultDataConverter(), &intTestSigningCodec{}),
	})
	if err != nil {
		panic(err)
	}
	r.RegisterWorkflow(intTestCombinedWorkflow)
	r.RegisterWorkflow(intTestChildWorkflow)
	return r
}
