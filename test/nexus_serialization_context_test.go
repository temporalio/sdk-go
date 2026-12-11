package test_test

import (
	"context"
	"fmt"
	"os"
	"time"

	"github.com/google/uuid"
	commonpb "go.temporal.io/api/common/v1"
	enumspb "go.temporal.io/api/enums/v1"
	nexuspb "go.temporal.io/api/nexus/v1"
	"go.temporal.io/api/operatorservice/v1"
	"go.temporal.io/sdk/activity"
	"go.temporal.io/sdk/client"
	"go.temporal.io/sdk/converter"
	"go.temporal.io/sdk/workflow"
	"google.golang.org/protobuf/proto"
)

type nexusContextSigningCodec struct {
	signature string
}

func (c *nexusContextSigningCodec) WithSerializationContext(ctx converter.SerializationContext) converter.PayloadCodec {
	switch value := ctx.(type) {
	case converter.NexusSerializationContext:
		return &nexusContextSigningCodec{signature: "nexus:" + value.Endpoint + ":" + value.Service + ":" + value.Operation}
	case converter.WorkflowSerializationContext:
		return &nexusContextSigningCodec{signature: "workflow:" + value.WorkflowID}
	case converter.ActivitySerializationContext:
		return &nexusContextSigningCodec{signature: "activity:" + value.ActivityType}
	default:
		return c
	}
}

func (c *nexusContextSigningCodec) Encode(payloads []*commonpb.Payload) ([]*commonpb.Payload, error) {
	result := make([]*commonpb.Payload, len(payloads))
	for i, payload := range payloads {
		copy := proto.Clone(payload).(*commonpb.Payload)
		if c.signature != "" {
			if copy.Metadata == nil {
				copy.Metadata = make(map[string][]byte)
			}
			copy.Metadata["serialization-context-signature"] = []byte(c.signature)
		}
		result[i] = copy
	}
	return result, nil
}

func (c *nexusContextSigningCodec) Decode(payloads []*commonpb.Payload) ([]*commonpb.Payload, error) {
	result := make([]*commonpb.Payload, len(payloads))
	for i, payload := range payloads {
		got := string(payload.GetMetadata()["serialization-context-signature"])
		if got != c.signature {
			return nil, fmt.Errorf("serialization context mismatch: got %q, want %q", got, c.signature)
		}
		copy := proto.Clone(payload).(*commonpb.Payload)
		delete(copy.Metadata, "serialization-context-signature")
		result[i] = copy
	}
	return result, nil
}

func (ts *IntegrationTestSuite) TestNexusSerializationContextPropagation() {
	if os.Getenv("DISABLE_NEXUS_SERIALIZATION_CONTEXT_TESTS") != "" {
		ts.T().Skip("server does not support propagated Nexus serialization context")
	}
	skipOnCloud(ts.T(), cloudRequiresProvisioning, "Nexus serialization context test creates an endpoint through Operator Service")

	ts.startClient(func(opts *client.Options) {
		opts.DataConverter = converter.NewCodecDataConverter(converter.GetDefaultDataConverter(), &nexusContextSigningCodec{})
	})
	ts.startWorker()

	ctx, cancel := context.WithTimeout(context.Background(), ctxTimeout)
	defer cancel()

	endpoint := "nexus-serialization-context-" + uuid.NewString()
	created, err := ts.client.OperatorService().CreateNexusEndpoint(ctx, &operatorservice.CreateNexusEndpointRequest{
		Spec: &nexuspb.EndpointSpec{
			Name: endpoint,
			Target: &nexuspb.EndpointTarget{Variant: &nexuspb.EndpointTarget_Worker_{
				Worker: &nexuspb.EndpointTarget_Worker{Namespace: ts.config.Namespace, TaskQueue: ts.taskQueueName},
			}},
		},
	})
	ts.Require().NoError(err)
	defer func() {
		cleanupCtx, cleanupCancel := context.WithTimeout(context.Background(), ctxTimeout)
		defer cleanupCancel()
		_, err := ts.client.OperatorService().DeleteNexusEndpoint(cleanupCtx, &operatorservice.DeleteNexusEndpointRequest{
			Id: created.GetEndpoint().GetId(), Version: created.GetEndpoint().GetVersion(),
		})
		ts.Require().NoError(err)
	}()

	temporalOpEndpoint = endpoint
	for _, testCase := range []struct {
		operation string
		workflow  func(workflow.Context, string) (string, error)
	}{
		{operation: "async-typed-op", workflow: ts.workflows.TemporalOpAsyncTypedCaller},
		{operation: "async-continue-as-new-op", workflow: ts.workflows.TemporalOpAsyncContinueAsNewCaller},
		{operation: "async-activity-op", workflow: ts.workflows.TemporalOpAsyncActivityCaller},
		{operation: "async-update-op", workflow: ts.workflows.TemporalOpAsyncUpdateCaller},
	} {
		ts.Run(testCase.operation, func() {
			input := uuid.NewString()
			if testCase.operation == "async-update-op" {
				_, err := ts.client.ExecuteWorkflow(ctx, client.StartWorkflowOptions{ID: input, TaskQueue: ts.taskQueueName},
					ts.workflows.TemporalOpUpdateTarget)
				ts.Require().NoError(err)
			}
			run, err := ts.client.ExecuteWorkflow(ctx, client.StartWorkflowOptions{
				ID: "caller-" + input, TaskQueue: ts.taskQueueName, WorkflowTaskTimeout: 10 * time.Second,
			}, testCase.workflow, input)
			ts.Require().NoError(err)
			var result string
			ts.Require().NoError(run.Get(ctx, &result))
			ts.Equal(input, result)
			var backingResult string
			switch testCase.operation {
			case "async-typed-op", "async-continue-as-new-op":
				ts.Require().NoError(ts.client.GetWorkflow(ctx, input, "").Get(ctx, &backingResult))
				iter := ts.client.GetWorkflowHistory(ctx, input, "", false, enumspb.HISTORY_EVENT_FILTER_TYPE_ALL_EVENT)
				ts.Require().True(iter.HasNext())
				started, err := iter.Next()
				ts.Require().NoError(err)
				ts.Equal(&nexuspb.PropagatedSerializationContext{
					Endpoint: endpoint, Service: temporalOpServiceName, Operation: testCase.operation,
				}, started.GetWorkflowExecutionStartedEventAttributes().GetPropagatedNexusSerializationContext())
				if testCase.operation == "async-continue-as-new-op" {
					// The server carries the context into the continued run, whose result reaches the caller.
					ts.NotEmpty(started.GetWorkflowExecutionStartedEventAttributes().GetContinuedExecutionRunId())
				}
			case "async-activity-op":
				handle := ts.client.GetActivityHandle(client.GetActivityHandleOptions{ActivityID: "act-" + input})
				ts.Require().NoError(handle.Get(ctx, &backingResult))
			case "async-update-op":
				handle := ts.client.GetWorkflowUpdateHandle(client.GetWorkflowUpdateHandleOptions{WorkflowID: input, UpdateID: input})
				ts.Require().NoError(handle.Get(ctx, &backingResult))
			}
			ts.Equal(input, backingResult)
		})
	}

	// The completing client can't learn the propagated context from the task token, so it passes
	// the value the activity read from activity.Info. The caller's codec rejects any other context.
	for _, testCase := range []struct {
		name     string
		complete func(info activity.Info, result string) error
	}{
		{name: "CompleteActivityWithOptions", complete: func(info activity.Info, result string) error {
			return ts.client.CompleteActivityWithOptions(ctx, client.CompleteActivityOptions{
				TaskToken:                 info.TaskToken,
				Result:                    result,
				ActivityType:              info.ActivityType.Name,
				NexusSerializationContext: info.NexusSerializationContext,
			})
		}},
		{name: "CompleteActivityByActivityIDWithOptions", complete: func(info activity.Info, result string) error {
			return ts.client.CompleteActivityByActivityIDWithOptions(ctx, client.CompleteActivityByActivityIDOptions{
				Namespace:                 info.Namespace,
				ActivityID:                info.ActivityID,
				ActivityRunID:             info.ActivityRunID,
				Result:                    result,
				ActivityType:              info.ActivityType.Name,
				NexusSerializationContext: info.NexusSerializationContext,
			})
		}},
	} {
		ts.Run("async-completion-activity-op/"+testCase.name, func() {
			input := uuid.NewString()
			infoCh := make(chan activity.Info, 1)
			pendingNexusAsyncCompletions.Store("act-"+input, infoCh)
			defer pendingNexusAsyncCompletions.Delete("act-" + input)
			run, err := ts.client.ExecuteWorkflow(ctx, client.StartWorkflowOptions{
				ID: "caller-" + input, TaskQueue: ts.taskQueueName, WorkflowTaskTimeout: 10 * time.Second,
			}, ts.workflows.TemporalOpAsyncCompletionActivityCaller, input)
			ts.Require().NoError(err)

			var info activity.Info
			select {
			case info = <-infoCh:
			case <-ctx.Done():
				ts.FailNow("timed out waiting for the activity to start")
			}
			ts.Equal(&converter.NexusSerializationContext{
				Endpoint: endpoint, Service: temporalOpServiceName, Operation: "async-completion-activity-op",
			}, info.NexusSerializationContext)
			ts.Require().NoError(testCase.complete(info, input))

			var result string
			ts.Require().NoError(run.Get(ctx, &result))
			ts.Equal(input, result)
			var backingResult string
			ts.Require().NoError(ts.client.GetActivityHandle(client.GetActivityHandleOptions{ActivityID: "act-" + input}).
				Get(ctx, &backingResult))
			ts.Equal(input, backingResult)
		})
	}
}
