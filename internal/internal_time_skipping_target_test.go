package internal

import (
	"context"
	"testing"

	"github.com/stretchr/testify/require"
	commonpb "go.temporal.io/api/common/v1"
	workflowpb "go.temporal.io/api/workflow/v1"
	"go.temporal.io/api/workflowservice/v1"
)

// describeOnlyClient answers DescribeWorkflow and nothing else, so a test that
// calls anything further fails loudly rather than silently passing.
type describeOnlyClient struct {
	Client
	firstRunID string
	runID      string
	describes  int
}

func (d *describeOnlyClient) DescribeWorkflow(
	_ context.Context, _, _ string,
) (*WorkflowExecutionDescription, error) {
	d.describes++
	return &WorkflowExecutionDescription{
		RawResponse: &workflowservice.DescribeWorkflowExecutionResponse{
			WorkflowExecutionInfo: &workflowpb.WorkflowExecutionInfo{
				Execution:  &commonpb.WorkflowExecution{RunId: d.runID},
				FirstRunId: d.firstRunID,
			},
		},
	}, nil
}

// TestVerifyPollOutcome covers the re-check behind a poll that did not
// complete. The server reports an execution with no fast-forward under the
// polled ID as that fast-forward having failed, so a workflow ID taken over
// mid-wait is indistinguishable from a replaced fast-forward without it.
func TestVerifyPollOutcome(t *testing.T) {
	ctx := t.Context()

	t.Run("completed polls are not re-checked", func(t *testing.T) {
		c := &describeOnlyClient{firstRunID: "stranger", runID: "r9"}
		require.NoError(t, verifyPollOutcome(ctx, c, "wf", "mine",
			FastForwardPollResult{Completed: true}))
		require.Zero(t, c.describes, "a completed poll needs no server round trip")
	})

	t.Run("same chain passes the failure through", func(t *testing.T) {
		c := &describeOnlyClient{firstRunID: "mine", runID: "r2"}
		require.NoError(t, verifyPollOutcome(ctx, c, "wf", "mine", FastForwardPollResult{}))
		require.Equal(t, 1, c.describes)
	})

	t.Run("reused workflow id is named as such", func(t *testing.T) {
		c := &describeOnlyClient{firstRunID: "stranger", runID: "r9"}
		err := verifyPollOutcome(ctx, c, "wf", "mine", FastForwardPollResult{})
		require.ErrorContains(t, err, "no longer running the execution this handle refers to")
		require.ErrorContains(t, err, "stranger")
	})
}
