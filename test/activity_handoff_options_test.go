package test_test

import (
	"context"
	"time"

	"github.com/google/uuid"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	enumspb "go.temporal.io/api/enums/v1"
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
	require.NotNil(t, resolved.HandoffOptions.RetryPolicy)
	require.Zero(t, resolved.HandoffOptions.RetryPolicy.MaximumAttempts, "enable resets the custom retry policy")
	reset, err := handle.Describe(ctx, client.DescribeActivityOptions{})
	require.NoError(t, err)
	require.Equal(t, resolved.HandoffOptions, reset.HandoffOptions)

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

func (ts *IntegrationTestSuite) TestActivityHandoffLiveTimeoutExtension() {
	ts.startClient()
	ts.requireActivityHandoff()
	t := ts.T()
	ctx, cancel := context.WithTimeout(t.Context(), ctxTimeout)
	defer cancel()
	started := make(chan activity.Info, 1)
	expired := make(chan error, 1)
	w := ts.newWorker()
	name := "handoff-timeout-extension-" + uuid.NewString()
	w.RegisterActivityWithOptions(func(ctx context.Context) error {
		started <- activity.GetInfo(ctx)
		<-ctx.Done()
		expired <- ctx.Err()
		return activity.ErrResultPending
	}, activity.RegisterOptions{Name: name})
	ts.startRegisteredWorker(w)
	const originalTimeout = 5 * time.Second
	handle, err := ts.client.ExecuteActivity(ctx, client.StartActivityOptions{
		ID: uuid.NewString(), TaskQueue: ts.taskQueueName,
		StartToCloseTimeout: time.Minute,
		RetryPolicy:         &temporal.RetryPolicy{MaximumAttempts: 1},
		HandoffOptions: &temporal.HandoffOptions{
			StartToHandoffTimeout: originalTimeout,
			RetryPolicy:           &temporal.RetryPolicy{MaximumAttempts: 1},
		},
	}, name)
	require.NoError(t, err)
	var info activity.Info
	select {
	case info = <-started:
	case <-ctx.Done():
		t.Fatal(ctx.Err())
	}
	extended := time.Minute
	resolved, err := handle.UpdateOptions(ctx, client.ActivityOptionsUpdate{
		HandoffOptionsUpdate: &client.ActivityHandoffOptionsUpdate{
			StartToHandoffTimeout: &client.ActivityOptionChange[time.Duration]{Value: &extended},
		},
	})
	require.NoError(t, err)
	require.Equal(t, extended, resolved.HandoffOptions.StartToHandoffTimeout)
	select {
	case err := <-expired:
		require.ErrorIs(t, err, context.DeadlineExceeded)
	case <-ctx.Done():
		t.Fatal("worker deadline was unexpectedly extended:", ctx.Err())
	}
	// Observe beyond the old server timeout as well as the worker's local deadline.
	require.EventuallyWithT(t, func(c *assert.CollectT) {
		require.True(c, time.Now().After(info.StartedTime.Add(2*originalTimeout)))
		description, err := handle.Describe(ctx, client.DescribeActivityOptions{})
		require.NoError(c, err)
		require.Equal(c, enumspb.ACTIVITY_EXECUTION_STATUS_RUNNING, description.Status)
		require.EqualValues(c, 1, description.HandoffAttempt)
		require.False(c, description.HandedOff, "the expired worker must not report handoff")
	}, ctxTimeout, 20*time.Millisecond)
	require.NoError(t, ts.client.CompleteActivity(ctx, info.TaskToken, "complete", nil))
	var result string
	require.NoError(t, handle.Get(ctx, &result))
	require.Equal(t, "complete", result)
}

func (ts *IntegrationTestSuite) TestActivityHandoffTimeoutCapping() {
	ts.startClient()
	ts.requireActivityHandoff()
	t := ts.T()
	ctx, cancel := context.WithTimeout(t.Context(), ctxTimeout)
	defer cancel()
	handle, err := ts.client.ExecuteActivity(ctx, client.StartActivityOptions{
		ID: uuid.NewString(), TaskQueue: ts.taskQueueName,
		StartToCloseTimeout: time.Minute,
		HandoffOptions: &temporal.HandoffOptions{
			StartToHandoffTimeout: 10 * time.Minute,
		},
	}, "unpolled-activity")
	require.NoError(t, err)
	defer func() {
		require.NoError(t, handle.Terminate(ctx, client.TerminateActivityOptions{}))
	}()
	description, err := handle.Describe(ctx, client.DescribeActivityOptions{})
	require.NoError(t, err)
	require.Equal(t, time.Minute, description.HandoffOptions.StartToHandoffTimeout)

	longer := 20 * time.Minute
	resolved, err := handle.UpdateOptions(ctx, client.ActivityOptionsUpdate{
		StartToCloseTimeout: &client.ActivityOptionChange[time.Duration]{Value: &longer},
	})
	require.NoError(t, err)
	require.Equal(t, longer, resolved.StartToCloseTimeout)
	require.Equal(t, time.Minute, resolved.HandoffOptions.StartToHandoffTimeout)
}
