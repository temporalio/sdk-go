package timeskipping_test

import (
	"context"
	"time"

	"go.temporal.io/sdk/client"
	"go.temporal.io/sdk/timeskipping"
	"go.temporal.io/sdk/workflow"
)

func MyWorkflow(ctx workflow.Context) error {
	return workflow.Sleep(ctx, 2*time.Hour)
}

func ExampleFastForwardWorkflow() {
	ctx := context.Background()
	c, _ := client.Dial(client.Options{
		HostPort:  "localhost:7233",
		Namespace: "my-namespace",
	})

	run, err := c.ExecuteWorkflow(ctx, client.StartWorkflowOptions{
		ID:        "my-workflow-id",
		TaskQueue: "my-task-queue",
	}, MyWorkflow)
	if err != nil {
		return
	}

	// Advance ninety minutes of virtual time.
	completed, err := timeskipping.FastForwardWorkflow(ctx, c, run,
		timeskipping.FastForwardWorkflowOptions{Duration: 90 * time.Minute})
	if err != nil {
		return
	}
	if completed {
		// Virtual time reached the target and time skipping switched itself off
		// there. The workflow is ninety minutes into its two-hour sleep, having
		// waited no real time.
	}
}
