package test_test

import (
	"context"
	"time"

	"github.com/google/uuid"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.temporal.io/sdk/activity"
	"go.temporal.io/sdk/client"
	"go.temporal.io/sdk/temporal"
)

func (ts *IntegrationTestSuite) TestActivityHandoffOptions() {
	ts.startClient()
	ts.requireActivityHandoff()
	w := ts.newWorker()
	t := ts.T()
	ctx, cancel := context.WithTimeout(t.Context(), ctxTimeout)
	defer cancel()
	release := make(chan struct{}, 1)
	defer close(release)
	started := make(chan activity.Info, 1)
	name := "handoff-options-" + uuid.NewString()
	w.RegisterActivityWithOptions(func(ctx context.Context) error {
		started <- activity.GetInfo(ctx)
		select {
		case <-release:
		case <-ctx.Done():
		}
		return activity.ErrResultPending
	}, activity.RegisterOptions{Name: name})
	ts.startRegisteredWorker(w)
	handle, err := ts.client.ExecuteActivity(ctx, client.StartActivityOptions{
		ID: uuid.NewString(), TaskQueue: ts.taskQueueName,
		StartToCloseTimeout: 5 * time.Minute,
		HeartbeatTimeout:    90 * time.Second,
		HandoffOptions: &temporal.HandoffOptions{
			StartToHandoffTimeout: time.Minute,
			HandoffToCloseTimeout: 2 * time.Minute,
			HeartbeatTimeout:      time.Minute,
			RetryPolicy:           &temporal.RetryPolicy{MaximumAttempts: 2},
		},
	}, name)
	require.NoError(t, err)
	var info activity.Info
	select {
	case info = <-started:
	case <-ctx.Done():
		t.Fatal("activity was not picked up:", ctx.Err())
	}
	original, err := handle.Describe(ctx, client.DescribeActivityOptions{})
	require.NoError(t, err)
	require.NotNil(t, original.HandoffOptions)
	require.Equal(t, 90*time.Second, original.HeartbeatTimeout)
	require.Equal(t, time.Minute, original.HandoffOptions.HeartbeatTimeout)
	require.False(t, original.HandedOff)
	require.True(t, original.HandoffTime.IsZero())
	require.EqualValues(t, 1, original.HandoffAttempt)

	toClose := 3 * time.Minute
	resolved, err := handle.UpdateOptions(ctx, client.ActivityOptionsUpdate{
		HandoffOptionsUpdate: &client.ActivityHandoffOptionsUpdate{
			HandoffToCloseTimeout: &client.ActivityOptionChange[time.Duration]{Value: &toClose},
		},
	})
	require.NoError(t, err)
	expected := *original.HandoffOptions
	expected.HandoffToCloseTimeout = toClose
	require.Equal(t, &expected, resolved.HandoffOptions, "member updates preserve unspecified configuration")

	policy := temporal.RetryPolicy{MaximumAttempts: 3}
	resolved, err = handle.UpdateOptions(ctx, client.ActivityOptionsUpdate{
		HandoffOptionsUpdate: &client.ActivityHandoffOptionsUpdate{
			HeartbeatTimeout: &client.ActivityOptionChange[time.Duration]{},
			RetryPolicy:      &client.ActivityOptionChange[temporal.RetryPolicy]{Value: &policy},
		},
	})
	require.NoError(t, err)
	require.NotNil(t, resolved.HandoffOptions, "clearing a member retains the group")
	require.Zero(t, resolved.HandoffOptions.HeartbeatTimeout)
	require.EqualValues(t, 3, resolved.HandoffOptions.RetryPolicy.MaximumAttempts)
	require.Equal(t, toClose, resolved.HandoffOptions.HandoffToCloseTimeout)

	enabled := true
	toClose = 4 * time.Minute
	resolved, err = handle.UpdateOptions(ctx, client.ActivityOptionsUpdate{
		HandoffEnabled: &enabled,
		HandoffOptionsUpdate: &client.ActivityHandoffOptionsUpdate{
			HandoffToCloseTimeout: &client.ActivityOptionChange[time.Duration]{Value: &toClose},
		},
	})
	require.NoError(t, err)
	require.Zero(t, resolved.HandoffOptions.StartToHandoffTimeout, "enable starts from an empty group")
	require.Zero(t, resolved.HandoffOptions.HeartbeatTimeout)
	require.Equal(t, toClose, resolved.HandoffOptions.HandoffToCloseTimeout)

	disabled := false
	resolved, err = handle.UpdateOptions(ctx, client.ActivityOptionsUpdate{HandoffEnabled: &disabled})
	require.NoError(t, err)
	require.Nil(t, resolved.HandoffOptions)
	description, err := handle.Describe(ctx, client.DescribeActivityOptions{})
	require.NoError(t, err)
	require.Nil(t, description.HandoffOptions)

	resolved, err = handle.RestoreOriginalOptions(ctx)
	require.NoError(t, err)
	require.Equal(t, original.HandoffOptions, resolved.HandoffOptions)
	release <- struct{}{}
	require.EventuallyWithT(t, func(c *assert.CollectT) {
		description, err = handle.Describe(ctx, client.DescribeActivityOptions{})
		require.NoError(c, err)
		require.True(c, description.HandedOff)
		require.False(c, description.HandoffTime.IsZero())
	}, ctxTimeout, 10*time.Millisecond)
	require.NoError(t, ts.client.RecordActivityHeartbeat(ctx, info.TaskToken, "external progress"))
	require.NoError(t, ts.client.CompleteActivity(ctx, info.TaskToken, "complete", nil))
	var result string
	require.NoError(t, handle.Get(ctx, &result))
	require.Equal(t, "complete", result)
}

func (ts *IntegrationTestSuite) TestActivityHandoffPhaseOnlyScheduling() {
	ts.startClient()
	ts.requireActivityHandoff()
	w := ts.newWorker()
	t := ts.T()
	ctx, cancel := context.WithTimeout(t.Context(), ctxTimeout)
	defer cancel()
	name := "handoff-phase-only-" + uuid.NewString()
	w.RegisterActivityWithOptions(func() (string, error) {
		return "complete", nil
	}, activity.RegisterOptions{Name: name})
	ts.startRegisteredWorker(w)
	handle, err := ts.client.ExecuteActivity(ctx, client.StartActivityOptions{
		ID: uuid.NewString(), TaskQueue: ts.taskQueueName,
		HandoffOptions: &temporal.HandoffOptions{
			StartToHandoffTimeout: time.Minute, HandoffToCloseTimeout: time.Minute,
		},
	}, name)
	require.NoError(t, err)
	var result string
	require.NoError(t, handle.Get(ctx, &result))
	require.Equal(t, "complete", result)
	description, err := handle.Describe(ctx, client.DescribeActivityOptions{})
	require.NoError(t, err)
	require.Zero(t, description.StartToCloseTimeout)
	require.Zero(t, description.ScheduleToCloseTimeout)
}
