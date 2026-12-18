package internal

import (
	"context"
	"testing"
	"time"

	"github.com/golang/mock/gomock"
	"github.com/stretchr/testify/require"
	activitypb "go.temporal.io/api/activity/v1"
	commonpb "go.temporal.io/api/common/v1"
	enumspb "go.temporal.io/api/enums/v1"
	"go.temporal.io/api/workflowservice/v1"
	"go.temporal.io/api/workflowservicemock/v1"
	"go.temporal.io/sdk/converter"
	"google.golang.org/protobuf/proto"
	"google.golang.org/protobuf/types/known/durationpb"
	"google.golang.org/protobuf/types/known/timestamppb"
)

func TestExecuteActivityHandoffOptions(t *testing.T) {
	for _, tc := range []struct {
		name    string
		options *HandoffOptions
		start   time.Duration
		want    *activitypb.HandoffOptions
	}{
		{name: "absent", start: time.Minute},
		{name: "empty", start: time.Minute, options: &HandoffOptions{}, want: &activitypb.HandoffOptions{}},
		{name: "phase only", options: &HandoffOptions{
			StartToHandoffTimeout: time.Minute, HandoffToCloseTimeout: 2 * time.Minute,
			HeartbeatTimeout: 3 * time.Second, RetryPolicy: &RetryPolicy{MaximumAttempts: 7},
		}, want: &activitypb.HandoffOptions{
			StartToHandoffTimeout: durationpb.New(time.Minute),
			HandoffToCloseTimeout: durationpb.New(2 * time.Minute),
			HeartbeatTimeout:      durationpb.New(3 * time.Second),
			RetryPolicy:           ConvertToPBRetryPolicy(&RetryPolicy{MaximumAttempts: 7}),
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			service := workflowservicemock.NewMockWorkflowServiceClient(gomock.NewController(t))
			c := NewServiceClient(service, nil, ClientOptions{})
			c.capabilities = &workflowservice.GetSystemInfoResponse_Capabilities{}
			service.EXPECT().StartActivityExecution(gomock.Any(), gomock.Any()).
				DoAndReturn(func(_ context.Context, req *workflowservice.StartActivityExecutionRequest, _ ...any) (*workflowservice.StartActivityExecutionResponse, error) {
					require.True(t, proto.Equal(tc.want, req.HandoffOptions))
					require.Equal(t, tc.start, req.StartToCloseTimeout.AsDuration())
					require.Zero(t, req.ScheduleToCloseTimeout.AsDuration())
					return &workflowservice.StartActivityExecutionResponse{RunId: "run"}, nil
				})
			_, err := c.ExecuteActivity(t.Context(), ClientStartActivityOptions{
				ID: "activity", TaskQueue: "queue", StartToCloseTimeout: tc.start, HandoffOptions: tc.options,
			}, "activity")
			require.NoError(t, err)
		})
	}
}

func TestStartActivityHandoffValidation(t *testing.T) {
	for _, tc := range []struct {
		name    string
		options *HandoffOptions
		start   time.Duration
		sched   time.Duration
		err     string
	}{
		{name: "legacy uncovered", err: "at least one"},
		{name: "empty uncovered", options: &HandoffOptions{}, err: "both handoff phase timeouts"},
		{name: "one phase uncovered", options: &HandoffOptions{StartToHandoffTimeout: time.Minute}, err: "both handoff phase timeouts"},
		{name: "heartbeat is not coverage", options: &HandoffOptions{HeartbeatTimeout: time.Minute}, err: "both handoff phase timeouts"},
		{name: "start to close coverage", options: &HandoffOptions{}, start: time.Minute},
		{name: "schedule to close coverage", options: &HandoffOptions{}, sched: time.Minute},
		{name: "both phases cover", options: &HandoffOptions{StartToHandoffTimeout: time.Minute, HandoffToCloseTimeout: time.Minute}},
		{name: "negative start to handoff", start: time.Minute, options: &HandoffOptions{StartToHandoffTimeout: -time.Second}, err: "negative HandoffOptions.StartToHandoffTimeout"},
		{name: "negative handoff to close", start: time.Minute, options: &HandoffOptions{HandoffToCloseTimeout: -time.Second}, err: "negative HandoffOptions.HandoffToCloseTimeout"},
		{name: "negative heartbeat", start: time.Minute, options: &HandoffOptions{HeartbeatTimeout: -time.Second}, err: "negative HandoffOptions.HeartbeatTimeout"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			options := ClientStartActivityOptions{
				ID: "activity", TaskQueue: "queue", HandoffOptions: tc.options,
				StartToCloseTimeout: tc.start, ScheduleToCloseTimeout: tc.sched,
			}
			err := options.validateAndSetInRequest(&workflowservice.StartActivityExecutionRequest{}, converter.GetDefaultDataConverter())
			if tc.err != "" {
				require.ErrorContains(t, err, tc.err)
			} else {
				require.NoError(t, err)
			}
		})
	}
}

func TestActivityHandoffOptionsUpdateMasks(t *testing.T) {
	enabled, disabled := true, false
	timeout, zero := time.Minute, time.Duration(0)
	policy := RetryPolicy{MaximumAttempts: 3}
	for _, tc := range []struct {
		name   string
		update ClientActivityOptionsUpdate
		paths  []string
		want   *activitypb.HandoffOptions
	}{
		{name: "enable empty", update: ClientActivityOptionsUpdate{HandoffEnabled: &enabled},
			paths: []string{"handoff_options"}, want: &activitypb.HandoffOptions{}},
		{name: "enable resets unspecified members", update: ClientActivityOptionsUpdate{
			HandoffEnabled: &enabled, HandoffOptionsUpdate: &ClientActivityHandoffOptionsUpdate{
				HandoffToCloseTimeout: &ClientActivityOptionChange[time.Duration]{Value: &timeout},
			}},
			paths: []string{"handoff_options"}, want: &activitypb.HandoffOptions{HandoffToCloseTimeout: durationpb.New(timeout)}},
		{name: "enable with clears", update: ClientActivityOptionsUpdate{
			HandoffEnabled: &enabled, HandoffOptionsUpdate: &ClientActivityHandoffOptionsUpdate{
				HeartbeatTimeout: &ClientActivityOptionChange[time.Duration]{},
			}},
			paths: []string{"handoff_options"}, want: &activitypb.HandoffOptions{}},
		{name: "disable", update: ClientActivityOptionsUpdate{HandoffEnabled: &disabled}, paths: []string{"handoff_options"}},
		{name: "disable with empty changes", update: ClientActivityOptionsUpdate{
			HandoffEnabled: &disabled, HandoffOptionsUpdate: &ClientActivityHandoffOptionsUpdate{},
		}, paths: []string{"handoff_options"}},
		{name: "set phase timeouts", update: ClientActivityOptionsUpdate{HandoffOptionsUpdate: &ClientActivityHandoffOptionsUpdate{
			StartToHandoffTimeout: &ClientActivityOptionChange[time.Duration]{Value: &timeout},
			HandoffToCloseTimeout: &ClientActivityOptionChange[time.Duration]{Value: &timeout},
		}}, paths: []string{"handoff_options.start_to_handoff_timeout", "handoff_options.handoff_to_close_timeout"},
			want: &activitypb.HandoffOptions{StartToHandoffTimeout: durationpb.New(timeout), HandoffToCloseTimeout: durationpb.New(timeout)}},
		{name: "clear member retains group", update: ClientActivityOptionsUpdate{HandoffOptionsUpdate: &ClientActivityHandoffOptionsUpdate{
			HeartbeatTimeout: &ClientActivityOptionChange[time.Duration]{},
		}}, paths: []string{"handoff_options.heartbeat_timeout"}, want: &activitypb.HandoffOptions{}},
		{name: "explicit zero", update: ClientActivityOptionsUpdate{HandoffOptionsUpdate: &ClientActivityHandoffOptionsUpdate{
			HeartbeatTimeout: &ClientActivityOptionChange[time.Duration]{Value: &zero},
		}}, paths: []string{"handoff_options.heartbeat_timeout"}, want: &activitypb.HandoffOptions{HeartbeatTimeout: durationpb.New(0)}},
		{name: "replace retry policy as unit", update: ClientActivityOptionsUpdate{HandoffOptionsUpdate: &ClientActivityHandoffOptionsUpdate{
			RetryPolicy: &ClientActivityOptionChange[RetryPolicy]{Value: &policy},
		}}, paths: []string{"handoff_options.retry_policy"}, want: &activitypb.HandoffOptions{RetryPolicy: ConvertToPBRetryPolicy(&policy)}},
		{name: "clear retry policy", update: ClientActivityOptionsUpdate{HandoffOptionsUpdate: &ClientActivityHandoffOptionsUpdate{
			RetryPolicy: &ClientActivityOptionChange[RetryPolicy]{},
		}}, paths: []string{"handoff_options.retry_policy"}, want: &activitypb.HandoffOptions{}},
		{name: "empty nested changes with another update", update: ClientActivityOptionsUpdate{
			HeartbeatTimeout: &ClientActivityOptionChange[time.Duration]{}, HandoffOptionsUpdate: &ClientActivityHandoffOptionsUpdate{},
		}, paths: []string{"heartbeat_timeout"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			service := workflowservicemock.NewMockWorkflowServiceClient(gomock.NewController(t))
			c := NewServiceClient(service, nil, ClientOptions{})
			c.capabilities = &workflowservice.GetSystemInfoResponse_Capabilities{}
			service.EXPECT().UpdateActivityExecutionOptions(gomock.Any(), gomock.Any()).
				DoAndReturn(func(_ context.Context, req *workflowservice.UpdateActivityExecutionOptionsRequest, _ ...any) (*workflowservice.UpdateActivityExecutionOptionsResponse, error) {
					require.ElementsMatch(t, tc.paths, req.UpdateMask.Paths)
					require.True(t, proto.Equal(tc.want, req.ActivityOptions.HandoffOptions))
					return &workflowservice.UpdateActivityExecutionOptionsResponse{}, nil
				})
			handle := c.GetActivityHandle(ClientGetActivityHandleOptions{ActivityID: "activity"})
			_, err := handle.UpdateOptions(t.Context(), tc.update)
			require.NoError(t, err)
		})
	}
}

func TestActivityHandoffOptionsUpdateValidation(t *testing.T) {
	disabled := false
	negative := -time.Second
	for _, tc := range []struct {
		name   string
		update ClientActivityOptionsUpdate
		err    string
	}{
		{name: "disable with set", update: ClientActivityOptionsUpdate{
			HandoffEnabled: &disabled, HandoffOptionsUpdate: &ClientActivityHandoffOptionsUpdate{
				HeartbeatTimeout: &ClientActivityOptionChange[time.Duration]{Value: &negative},
			}}, err: "cannot be combined"},
		{name: "disable with clear", update: ClientActivityOptionsUpdate{
			HandoffEnabled: &disabled, HandoffOptionsUpdate: &ClientActivityHandoffOptionsUpdate{
				RetryPolicy: &ClientActivityOptionChange[RetryPolicy]{},
			}}, err: "cannot be combined"},
		{name: "negative member", update: ClientActivityOptionsUpdate{HandoffOptionsUpdate: &ClientActivityHandoffOptionsUpdate{
			StartToHandoffTimeout: &ClientActivityOptionChange[time.Duration]{Value: &negative},
		}}, err: "negative HandoffOptionsUpdate.StartToHandoffTimeout"},
		{name: "empty aggregate follows existing convention", update: ClientActivityOptionsUpdate{
			HandoffOptionsUpdate: &ClientActivityHandoffOptionsUpdate{},
		}, err: "at least one option change"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			c := NewServiceClient(workflowservicemock.NewMockWorkflowServiceClient(gomock.NewController(t)), nil, ClientOptions{})
			c.capabilities = &workflowservice.GetSystemInfoResponse_Capabilities{}
			handle := c.GetActivityHandle(ClientGetActivityHandleOptions{ActivityID: "activity"})
			_, err := handle.UpdateOptions(t.Context(), tc.update)
			require.ErrorContains(t, err, tc.err)
			if !tc.update.isEmpty() {
				_, err = c.interceptor.UpdateActivityOptions(t.Context(), &ClientUpdateActivityOptionsInput{
					ActivityID: "activity", Update: &tc.update,
				})
				require.ErrorContains(t, err, tc.err, "interceptors must not bypass validation")
			}
		})
	}
}

func TestActivityHandoffResolvedOptions(t *testing.T) {
	options := &activitypb.ActivityOptions{
		HeartbeatTimeout: durationpb.New(time.Minute),
		RetryPolicy:      &commonpb.RetryPolicy{MaximumAttempts: 2},
		HandoffOptions: &activitypb.HandoffOptions{
			StartToHandoffTimeout: durationpb.New(time.Minute),
			HandoffToCloseTimeout: durationpb.New(2 * time.Minute),
			HeartbeatTimeout:      durationpb.New(3 * time.Second),
			RetryPolicy:           &commonpb.RetryPolicy{MaximumAttempts: 7},
		},
	}
	resolved := activityOptionsFromProto(options)
	require.Equal(t, time.Minute, resolved.HeartbeatTimeout)
	require.EqualValues(t, 2, resolved.RetryPolicy.MaximumAttempts)
	require.Equal(t, &HandoffOptions{
		StartToHandoffTimeout: time.Minute, HandoffToCloseTimeout: 2 * time.Minute,
		HeartbeatTimeout: 3 * time.Second, RetryPolicy: &RetryPolicy{MaximumAttempts: 7},
	}, resolved.HandoffOptions)
	require.Nil(t, activityOptionsFromProto(nil).HandoffOptions)
	require.Equal(t, &HandoffOptions{}, handoffOptionsFromProto(&activitypb.HandoffOptions{}))
}

func TestDescribeActivityHandoffState(t *testing.T) {
	handoffTime := timestamppb.New(time.Unix(1000, 0))
	for _, tc := range []struct {
		name      string
		timestamp *timestamppb.Timestamp
		handedOff bool
	}{
		{name: "absent time is zero"},
		{name: "retained time is not active handoff", timestamp: handoffTime},
		{name: "pending operator command retains handoff", timestamp: handoffTime, handedOff: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			service := workflowservicemock.NewMockWorkflowServiceClient(gomock.NewController(t))
			c := NewServiceClient(service, nil, ClientOptions{})
			c.capabilities = &workflowservice.GetSystemInfoResponse_Capabilities{}
			service.EXPECT().DescribeActivityExecution(gomock.Any(), gomock.Any()).
				Return(&workflowservice.DescribeActivityExecutionResponse{Info: &activitypb.ActivityExecutionInfo{
					SearchAttributes: &commonpb.SearchAttributes{},
					RunState:         enumspb.PENDING_ACTIVITY_STATE_CANCEL_REQUESTED,
					HandoffOptions:   &activitypb.HandoffOptions{}, HandoffAttempt: 3,
					HandoffTime: tc.timestamp, HandedOff: tc.handedOff,
				}}, nil)
			handle := c.GetActivityHandle(ClientGetActivityHandleOptions{ActivityID: "activity"})
			description, err := handle.Describe(t.Context(), ClientDescribeActivityOptions{})
			require.NoError(t, err)
			require.Equal(t, tc.handedOff, description.HandedOff)
			require.EqualValues(t, 3, description.HandoffAttempt)
			require.Equal(t, &HandoffOptions{}, description.HandoffOptions)
			if tc.timestamp == nil {
				require.True(t, description.HandoffTime.IsZero())
			} else {
				require.True(t, tc.timestamp.AsTime().Equal(description.HandoffTime))
			}
		})
	}
}
