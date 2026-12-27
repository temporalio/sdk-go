package test_test

import (
	"go.temporal.io/sdk/worker"
	"go.temporal.io/sdk/workflow"
)

const historyCorpusDynamicVersioningFactory = "go.temporal.io/sdk/test:newDynamicVersioningHistoryReplayer"

func init() {
	historyCorpusFactories[historyCorpusDynamicVersioningFactory] = newDynamicVersioningHistoryReplayer
}

func newDynamicVersioningHistoryReplayer() worker.WorkflowReplayer {
	r := worker.NewWorkflowReplayer()
	r.RegisterDynamicWorkflow(EmptyDynamic, workflow.DynamicRegisterOptions{
		LoadDynamicRuntimeOptions: func(details workflow.LoadDynamicRuntimeOptionsDetails) (workflow.DynamicRuntimeOptions, error) {
			var options workflow.DynamicRuntimeOptions
			switch details.WorkflowType.Name {
			case "some-workflow":
				options.VersioningBehavior = workflow.VersioningBehaviorAutoUpgrade
			case "behavior-pinned":
				options.VersioningBehavior = workflow.VersioningBehaviorPinned
			default:
				options.VersioningBehavior = workflow.VersioningBehaviorUnspecified
			}
			return options, nil
		},
	})
	return r
}
