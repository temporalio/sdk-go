package workflowstreams

import (
	"testing"
	"time"

	"github.com/stretchr/testify/require"
	"go.temporal.io/sdk/converter"
	"go.temporal.io/sdk/testsuite"
	"go.temporal.io/sdk/workflow"
)

// streamHostWorkflow hosts a WorkflowStream and runs until it receives a
// "finish" signal. priorState may be nil.
func streamHostWorkflow(ctx workflow.Context, priorState *WorkflowStreamState) error {
	_, err := NewWorkflowStream(ctx, priorState)
	if err != nil {
		return err
	}

	finished := false
	workflow.Go(ctx, func(ctx workflow.Context) {
		workflow.GetSignalChannel(ctx, "finish").Receive(ctx, nil)
		finished = true
	})

	return workflow.Await(ctx, func() bool { return finished })
}

type topicVal struct {
	topic string
	value any
}

func mustPublishInput(t *testing.T, publisherID string, seq int64, entries ...topicVal) PublishInput {
	t.Helper()
	in := PublishInput{PublisherID: publisherID, Sequence: seq}
	for _, e := range entries {
		payload, err := converter.GetDefaultDataConverter().ToPayload(e.value)
		require.NoError(t, err)
		data, err := encodePayloadWire(payload)
		require.NoError(t, err)
		in.Items = append(in.Items, PublishEntry{Topic: e.topic, Data: data})
	}
	return in
}

// byteOnlyPublishWorkflow restricts the stream to the byte-slice converter and
// returns whether publishing a string failed — it should, since that set has no
// converter for strings, whereas the default set's JSON fallback would accept
// it. A []byte must still publish cleanly.
func byteOnlyPublishWorkflow(ctx workflow.Context) (bool, error) {
	stream, err := NewWorkflowStream(ctx, nil, WithPayloadConverters(converter.NewByteSlicePayloadConverter()))
	if err != nil {
		return false, err
	}
	if err := stream.Topic("events").Publish([]byte("hi")); err != nil {
		return false, err
	}
	return stream.Topic("events").Publish("not-bytes") != nil, nil
}

func TestWorkflowPublishUsesConfiguredConverters(t *testing.T) {
	var ts testsuite.WorkflowTestSuite
	env := ts.NewTestWorkflowEnvironment()

	env.ExecuteWorkflow(byteOnlyPublishWorkflow)
	require.True(t, env.IsWorkflowCompleted())
	require.NoError(t, env.GetWorkflowError())

	var stringPublishFailed bool
	require.NoError(t, env.GetWorkflowResult(&stringPublishFailed))
	require.True(t, stringPublishFailed,
		"a string is unconvertible under the byte-slice-only set, proving WithPayloadConverters drives conversion")
}

func TestExternalPublishAndOffsetQuery(t *testing.T) {
	var ts testsuite.WorkflowTestSuite
	env := ts.NewTestWorkflowEnvironment()

	var offset int64
	env.RegisterDelayedCallback(func() {
		env.SignalWorkflow(PublishSignalName, mustPublishInput(t, "pub1", 1,
			topicVal{"events", "a"}, topicVal{"events", "b"}))
	}, time.Millisecond)
	env.RegisterDelayedCallback(func() {
		val, err := env.QueryWorkflow(OffsetQueryName)
		require.NoError(t, err)
		require.NoError(t, val.Get(&offset))
	}, 2*time.Millisecond)
	env.RegisterDelayedCallback(func() {
		env.SignalWorkflow("finish", nil)
	}, 3*time.Millisecond)

	env.ExecuteWorkflow(streamHostWorkflow, (*WorkflowStreamState)(nil))
	require.True(t, env.IsWorkflowCompleted())
	require.NoError(t, env.GetWorkflowError())
	require.EqualValues(t, 2, offset)
}

func TestPublisherDedup(t *testing.T) {
	var ts testsuite.WorkflowTestSuite
	env := ts.NewTestWorkflowEnvironment()

	var offset int64
	env.RegisterDelayedCallback(func() {
		env.SignalWorkflow(PublishSignalName, mustPublishInput(t, "pub1", 1, topicVal{"events", "a"}))
	}, time.Millisecond)
	env.RegisterDelayedCallback(func() {
		// Same publisher + sequence: must be dropped.
		env.SignalWorkflow(PublishSignalName, mustPublishInput(t, "pub1", 1, topicVal{"events", "dup"}))
	}, 2*time.Millisecond)
	env.RegisterDelayedCallback(func() {
		env.SignalWorkflow(PublishSignalName, mustPublishInput(t, "pub1", 2, topicVal{"events", "c"}))
	}, 3*time.Millisecond)
	env.RegisterDelayedCallback(func() {
		val, err := env.QueryWorkflow(OffsetQueryName)
		require.NoError(t, err)
		require.NoError(t, val.Get(&offset))
	}, 4*time.Millisecond)
	env.RegisterDelayedCallback(func() {
		env.SignalWorkflow("finish", nil)
	}, 5*time.Millisecond)

	env.ExecuteWorkflow(streamHostWorkflow, (*WorkflowStreamState)(nil))
	require.True(t, env.IsWorkflowCompleted())
	require.NoError(t, env.GetWorkflowError())
	require.EqualValues(t, 2, offset, "duplicate batch should be dropped")
}

func TestPollReturnsItemsWithTopicFilter(t *testing.T) {
	var ts testsuite.WorkflowTestSuite
	env := ts.NewTestWorkflowEnvironment()

	var result PollResult
	var pollErr error
	env.RegisterDelayedCallback(func() {
		env.SignalWorkflow(PublishSignalName, mustPublishInput(t, "pub1", 1,
			topicVal{"a", "1"}, topicVal{"b", "2"}, topicVal{"a", "3"}))
	}, time.Millisecond)
	env.RegisterDelayedCallback(func() {
		env.UpdateWorkflow(PollUpdateName, "poll1", &testsuite.TestUpdateCallback{
			OnAccept: func() {},
			OnReject: func(err error) { pollErr = err },
			OnComplete: func(success any, err error) {
				if err != nil {
					pollErr = err
					return
				}
				result = success.(PollResult)
			},
		}, PollInput{Topics: []string{"a"}, FromOffset: 0})
	}, 2*time.Millisecond)
	env.RegisterDelayedCallback(func() {
		env.SignalWorkflow("finish", nil)
	}, 3*time.Millisecond)

	env.ExecuteWorkflow(streamHostWorkflow, (*WorkflowStreamState)(nil))
	require.True(t, env.IsWorkflowCompleted())
	require.NoError(t, env.GetWorkflowError())
	require.NoError(t, pollErr)

	// Only topic "a" items, with global offsets 0 and 2.
	require.Len(t, result.Items, 2)
	require.Equal(t, "a", result.Items[0].Topic)
	require.EqualValues(t, 0, result.Items[0].Offset)
	require.Equal(t, "a", result.Items[1].Topic)
	require.EqualValues(t, 2, result.Items[1].Offset)
	require.EqualValues(t, 3, result.NextOffset)
	require.False(t, result.MoreReady)

	payload, err := decodePayloadWire(result.Items[1].Data)
	require.NoError(t, err)
	var v string
	require.NoError(t, converter.GetDefaultDataConverter().FromPayload(payload, &v))
	require.Equal(t, "3", v)
}

func TestWorkflowContinueAsNew(t *testing.T) {
	for _, tc := range []struct {
		name        string
		withOptions bool
		behavior    workflow.ContinueAsNewVersioningBehavior
	}{
		{name: "default", behavior: workflow.ContinueAsNewVersioningBehaviorUnspecified},
		{name: "with options", withOptions: true, behavior: workflow.ContinueAsNewVersioningBehaviorAutoUpgrade},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var ts testsuite.WorkflowTestSuite
			env := ts.NewTestWorkflowEnvironment()
			env.RegisterWorkflow(streamHostWorkflow)

			var pollResult PollResult
			var pollErr error
			var pollCompleted, pollFinishedBeforeSnapshot bool
			env.RegisterDelayedCallback(func() {
				env.UpdateWorkflow(PollUpdateName, "poll1", &testsuite.TestUpdateCallback{
					OnAccept: func() {},
					OnReject: func(err error) { pollErr = err },
					OnComplete: func(success any, err error) {
						pollCompleted = true
						pollErr = err
						if err == nil {
							pollResult = success.(PollResult)
						}
					},
				}, PollInput{FromOffset: 1})
				env.SignalWorkflow("continue", nil)
			}, time.Millisecond)

			env.ExecuteWorkflow(func(ctx workflow.Context) error {
				stream, err := NewWorkflowStream(ctx, nil)
				if err != nil {
					return err
				}
				if err := stream.Topic("events").Publish("hello"); err != nil {
					return err
				}

				workflow.GetSignalChannel(ctx, "continue").Receive(ctx, nil)
				// Wait for the poll handler to start; its offset is past the published item.
				if err := workflow.Await(ctx, func() bool { return !workflow.AllHandlersFinished(ctx) }); err != nil {
					return err
				}

				buildArgs := func(state *WorkflowStreamState) []any {
					pollFinishedBeforeSnapshot = pollCompleted
					return []any{state}
				}
				if tc.withOptions {
					return stream.NewContinueAsNewErrorWithOptions(ctx, workflow.ContinueAsNewErrorOptions{
						InitialVersioningBehavior: tc.behavior,
					}, streamHostWorkflow, buildArgs)
				}
				return stream.NewContinueAsNewError(ctx, streamHostWorkflow, buildArgs)
			})

			require.True(t, env.IsWorkflowCompleted())
			var continueErr *workflow.ContinueAsNewError
			require.ErrorAs(t, env.GetWorkflowError(), &continueErr)
			require.Equal(t, tc.behavior, continueErr.InitialVersioningBehavior)
			require.NoError(t, pollErr)
			require.True(t, pollFinishedBeforeSnapshot, "the outstanding poll must finish before buildArgs runs")
			require.Empty(t, pollResult.Items)
			require.EqualValues(t, 1, pollResult.NextOffset)

			var state WorkflowStreamState
			require.NoError(t, converter.GetDefaultDataConverter().FromPayloads(continueErr.Input, &state))
			require.Len(t, state.Log, 1)
			require.Equal(t, "events", state.Log[0].Topic)
			payload, err := decodePayloadWire(state.Log[0].Data)
			require.NoError(t, err)
			var value string
			require.NoError(t, converter.GetDefaultDataConverter().FromPayload(payload, &value))
			require.Equal(t, "hello", value)
		})
	}
}

func rolloverWorkflow(ctx workflow.Context, priorState *WorkflowStreamState) error {
	stream, err := NewWorkflowStream(ctx, priorState)
	if err != nil {
		return err
	}
	workflow.GetSignalChannel(ctx, "rollover").Receive(ctx, nil)
	return stream.NewContinueAsNewError(ctx, rolloverWorkflow, func(state *WorkflowStreamState) []any {
		return []any{state}
	})
}

func TestContinueAsNewKeepsPublishFromSameWorkflowTask(t *testing.T) {
	var ts testsuite.WorkflowTestSuite
	env := ts.NewTestWorkflowEnvironment()
	env.RegisterDelayedCallback(func() {
		env.SignalWorkflowSkippingWorkflowTask(PublishSignalName,
			mustPublishInput(t, "pub", 1, topicVal{"events", "hello"}))
		env.SignalWorkflow("rollover", nil)
	}, time.Millisecond)

	env.ExecuteWorkflow(rolloverWorkflow, (*WorkflowStreamState)(nil))

	var canErr *workflow.ContinueAsNewError
	require.ErrorAs(t, env.GetWorkflowError(), &canErr)
	var state WorkflowStreamState
	require.NoError(t, converter.GetDefaultDataConverter().FromPayloads(canErr.Input, &state))
	require.Len(t, state.Log, 1)
	require.EqualValues(t, 1, state.PublisherSeqs["pub"])
}
