package internal

import (
	"testing"

	"github.com/golang/mock/gomock"
	"github.com/stretchr/testify/require"
	enumspb "go.temporal.io/api/enums/v1"
	"go.temporal.io/api/workflowservice/v1"
	"go.temporal.io/api/workflowservicemock/v1"
)

// A mocked test for FAST_FORWARD_POLLING_RESULT_FAST_FORWARD_INCOMPLETE. Remove
// when the server supports it.
func TestPollReportsIncompleteFastForward(t *testing.T) {
	poll := func(t *testing.T, failedReason string) error {
		ctrl := gomock.NewController(t)
		service := workflowservicemock.NewMockWorkflowServiceClient(ctrl)
		service.EXPECT().GetSystemInfo(gomock.Any(), gomock.Any(), gomock.Any()).
			Return(&workflowservice.GetSystemInfoResponse{}, nil).AnyTimes()
		service.EXPECT().PollWorkflowExecutionTimeSkipping(gomock.Any(), gomock.Any(), gomock.Any()).
			Return(&workflowservice.PollWorkflowExecutionTimeSkippingResponse{
				FastForwardPollingResult: enumspb.FAST_FORWARD_POLLING_RESULT_FAST_FORWARD_INCOMPLETE,
				FailedReason:             failedReason,
			}, nil)

		_, err := NewServiceClient(service, nil, ClientOptions{}).
			pollWorkflowTimeSkipping(t.Context(), "wf", "ff")
		return err
	}

	t.Run("carries the server's reason", func(t *testing.T) {
		err := poll(t, "the workflow completed")
		var interrupted *FastForwardInterruptedError
		require.ErrorAs(t, err, &interrupted)
		require.Equal(t, "ff", interrupted.FastForwardID)
		require.Equal(t, "wf", interrupted.TargetID)
		require.Equal(t, "the workflow completed", interrupted.Reason)
	})

	t.Run("supplies a reason when the server gives none", func(t *testing.T) {
		err := poll(t, "")
		var interrupted *FastForwardInterruptedError
		require.ErrorAs(t, err, &interrupted)
		require.Equal(t, executionEndedReason, interrupted.Reason)
	})
}
