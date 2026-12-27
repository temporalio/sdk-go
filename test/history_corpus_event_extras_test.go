package test_test

import (
	"go.temporal.io/sdk/converter"
	"go.temporal.io/sdk/interceptor"
	"go.temporal.io/sdk/worker"
)

const historyCorpusEventGroupCustomFactory = "go.temporal.io/sdk/test:newEventGroupCustomHistoryReplayer"
const historyCorpusEventGroupCodecFactory = "go.temporal.io/sdk/test:newEventGroupCodecHistoryReplayer"
const historyCorpusEventGroupInterceptorFactory = "go.temporal.io/sdk/test:newEventGroupInterceptorHistoryReplayer"

func init() {
	historyCorpusFactories[historyCorpusEventGroupCustomFactory] = newEventGroupCustomHistoryReplayer
	historyCorpusFactories[historyCorpusEventGroupCodecFactory] = newEventGroupCodecHistoryReplayer
	historyCorpusFactories[historyCorpusEventGroupInterceptorFactory] = newEventGroupInterceptorHistoryReplayer
}

func newEventGroupCustomHistoryReplayer() worker.WorkflowReplayer {
	r, err := worker.NewWorkflowReplayerWithOptions(worker.WorkflowReplayerOptions{
		DataConverter: converter.NewCompositeDataConverter(
			converter.NewNilPayloadConverter(), converter.NewByteSlicePayloadConverter(),
			converter.NewProtoJSONPayloadConverter(), converter.NewProtoPayloadConverter(),
			customStringPayloadConverter{}, converter.NewJSONPayloadConverter(),
		),
	})
	if err != nil {
		panic(err)
	}
	r.RegisterWorkflow(eventGroupsLabelPayloadControlWorkflow)
	return r
}

func newEventGroupCodecHistoryReplayer() worker.WorkflowReplayer {
	r, err := worker.NewWorkflowReplayerWithOptions(worker.WorkflowReplayerOptions{
		DataConverter: converter.NewCodecDataConverter(converter.GetDefaultDataConverter(),
			converter.NewZlibCodec(converter.ZlibCodecOptions{AlwaysEncode: true})),
	})
	if err != nil {
		panic(err)
	}
	r.RegisterWorkflow(eventGroupsLabelPayloadCodecWorkflow)
	return r
}

func newEventGroupInterceptorHistoryReplayer() worker.WorkflowReplayer {
	r, err := worker.NewWorkflowReplayerWithOptions(worker.WorkflowReplayerOptions{
		Interceptors: []interceptor.WorkerInterceptor{&eventGroupWorkerInterceptor{}},
	})
	if err != nil {
		panic(err)
	}
	r.RegisterWorkflow(eventGroupsInterceptorWorkflow)
	return r
}
