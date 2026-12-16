package internal

import (
	"context"
	"errors"
	"reflect"
	"sync"
	"testing"
	"time"

	"github.com/golang/mock/gomock"
	"github.com/nexus-rpc/sdk-go/nexus"
	"github.com/stretchr/testify/mock"
	"github.com/stretchr/testify/require"
	activitypb "go.temporal.io/api/activity/v1"
	commonpb "go.temporal.io/api/common/v1"
	enumspb "go.temporal.io/api/enums/v1"
	failurepb "go.temporal.io/api/failure/v1"
	historypb "go.temporal.io/api/history/v1"
	nexuspb "go.temporal.io/api/nexus/v1"
	"go.temporal.io/api/notificationservice/v1"
	protocolpb "go.temporal.io/api/protocol/v1"
	"go.temporal.io/api/proxy"
	updatepb "go.temporal.io/api/update/v1"
	"go.temporal.io/api/workflowservice/v1"
	"go.temporal.io/api/workflowservicemock/v1"
	"go.temporal.io/sdk/converter"
	"go.temporal.io/sdk/internal/common/metrics"
	"go.temporal.io/sdk/internal/extstore"
	ilog "go.temporal.io/sdk/internal/log"
	"go.temporal.io/sdk/internal/protocol"
	"google.golang.org/grpc"
	"google.golang.org/protobuf/proto"
	"google.golang.org/protobuf/types/known/durationpb"
	"google.golang.org/protobuf/types/known/timestamppb"
)

type capturedNexusSerializationCall struct {
	params    ExecuteNexusOperationParams
	started   func(string, error)
	completed func(*commonpb.Payload, error)
}

type captureNexusSerializationEnv struct {
	WorkflowEnvironment
	calls []*capturedNexusSerializationCall
}

func (e *captureNexusSerializationEnv) ExecuteNexusOperation(
	params ExecuteNexusOperationParams,
	completed func(*commonpb.Payload, error),
	started func(string, error),
) int64 {
	e.calls = append(e.calls, &capturedNexusSerializationCall{
		params:    params,
		started:   started,
		completed: completed,
	})
	return int64(len(e.calls))
}

func TestNexusSerializationContextInputAndResultIsolation(t *testing.T) {
	testEnv := new(WorkflowUnitTest).NewTestWorkflowEnvironment()
	testEnv.SetDataConverter(converter.NewCodecDataConverter(
		converter.GetDefaultDataConverter(),
		&serCtxSigningCodec{},
	))
	interceptor, ctx, err := newWorkflowContext(testEnv.impl, testEnv.impl.GetRegistry().interceptors)
	require.NoError(t, err)
	capture := &captureNexusSerializationEnv{WorkflowEnvironment: interceptor.env}
	interceptor.env = capture

	operationRef := mockOperationReference{name: "typed-operation", inputType: reflect.TypeFor[string]()}
	var results [2]string
	d, _ := newDispatcher(ctx, interceptor, func(ctx Context) {
		first := NewNexusClient("endpoint-a", "service-a").ExecuteOperation(
			ctx, operationRef, "input-a", NexusOperationOptions{},
		)
		second := NewNexusClient("endpoint-b", "service-b").ExecuteOperation(
			ctx, "string-operation", "input-b", NexusOperationOptions{},
		)

		// Complete in reverse order to prove that each future retains the
		// converter selected for its own operation.
		for i := len(capture.calls) - 1; i >= 0; i-- {
			call := capture.calls[i]
			payload, encodeErr := call.params.dataConverter.ToPayload("result-" + call.params.operation)
			if encodeErr != nil {
				panic(encodeErr)
			}
			call.started("token-"+call.params.operation, nil)
			call.completed(payload, nil)
		}

		if getErr := first.Get(ctx, &results[0]); getErr != nil {
			panic(getErr)
		}
		if getErr := second.Get(ctx, &results[1]); getErr != nil {
			panic(getErr)
		}
	}, func() bool { return false })
	d.interceptor = interceptor
	defer d.Close()

	requireNoExecuteErr(t, d.ExecuteUntilAllBlocked(defaultDeadlockDetectionTimeout))
	require.Len(t, capture.calls, 2)

	expected := []converter.NexusSerializationContext{
		{Endpoint: "endpoint-a", Service: "service-a", Operation: "typed-operation"},
		{Endpoint: "endpoint-b", Service: "service-b", Operation: "string-operation"},
	}
	for i, call := range capture.calls {
		require.Equal(t, expected[i].Operation, call.params.operation)
		require.Equal(
			t,
			expected[i].Endpoint+":"+expected[i].Service+":"+expected[i].Operation,
			string(call.params.input.Metadata["ctx-signature"]),
		)
		var input string
		require.NoError(t, call.params.dataConverter.FromPayload(call.params.input, &input))
		require.Equal(t, []string{"input-a", "input-b"}[i], input)
	}
	require.Equal(t, [2]string{"result-typed-operation", "result-string-operation"}, results)
}

func TestNexusBackedWorkflowStartSerializationContext(t *testing.T) {
	service := workflowservicemock.NewMockWorkflowServiceClient(gomock.NewController(t))
	dataConverter := converter.NewCodecDataConverter(
		converter.GetDefaultDataConverter(), &serCtxSigningCodec{})
	client := NewServiceClient(service, nil, ClientOptions{
		DataConverter: dataConverter, ContextPropagators: []ContextPropagator{codecKeysPropagator{NewKeysPropagator([]string{"header"})}},
	})
	client.capabilities = &workflowservice.GetSystemInfoResponse_Capabilities{}
	expectedContext := converter.NexusSerializationContext{Endpoint: "endpoint", Service: "service", Operation: "operation"}
	service.EXPECT().StartWorkflowExecution(gomock.Any(), gomock.Any(), gomock.Any()).
		DoAndReturn(func(_ context.Context, request *workflowservice.StartWorkflowExecutionRequest, _ ...grpc.CallOption) (*workflowservice.StartWorkflowExecutionResponse, error) {
			require.Equal(t, nexusSerializationContextToProto(expectedContext), request.GetPropagatedNexusSerializationContext())
			// Only the result goes back to the Nexus caller, so the input uses the workflow context.
			require.Equal(t, "workflow-id", string(request.GetInput().GetPayloads()[0].GetMetadata()["ctx-signature"]))
			require.Equal(t, "workflow-id", string(request.GetHeader().GetFields()["header"].GetMetadata()["ctx-signature"]))
			return &workflowservice.StartWorkflowExecutionResponse{RunId: "run-id"}, nil
		})

	ctx := context.WithValue(ContextWithNexusOperationContext(t.Context(), &NexusOperationContext{nexusSerializationContext: expectedContext}),
		contextKey("header"), "header")
	_, err := client.ExecuteWorkflow(ctx, StartWorkflowOptions{ID: "workflow-id", TaskQueue: "task-queue"}, "workflow", "input")
	require.NoError(t, err)
}

func TestNexusBackedActivityStartSerializationContext(t *testing.T) {
	service := workflowservicemock.NewMockWorkflowServiceClient(gomock.NewController(t))
	dataConverter := converter.NewCodecDataConverter(
		converter.GetDefaultDataConverter(), &serCtxSigningCodec{})
	client := NewServiceClient(service, nil, ClientOptions{
		DataConverter: dataConverter, ContextPropagators: []ContextPropagator{codecKeysPropagator{NewKeysPropagator([]string{"header"})}},
	})
	client.capabilities = &workflowservice.GetSystemInfoResponse_Capabilities{}
	expectedContext := converter.NexusSerializationContext{Endpoint: "endpoint", Service: "service", Operation: "operation"}
	service.EXPECT().StartActivityExecution(gomock.Any(), gomock.Any()).
		DoAndReturn(func(_ context.Context, request *workflowservice.StartActivityExecutionRequest, _ ...grpc.CallOption) (*workflowservice.StartActivityExecutionResponse, error) {
			require.Equal(t, nexusSerializationContextToProto(expectedContext), request.GetPropagatedNexusSerializationContext())
			// Only the result goes back to the Nexus caller, so the input uses the activity context.
			require.Equal(t, ":activity", string(request.GetInput().GetPayloads()[0].GetMetadata()["ctx-signature"]))
			require.Equal(t, ":activity", string(request.GetHeader().GetFields()["header"].GetMetadata()["ctx-signature"]))
			return &workflowservice.StartActivityExecutionResponse{RunId: "run-id"}, nil
		})
	resultPayloads, err := converter.WithDataConverterSerializationContext(dataConverter, expectedContext).ToPayloads("result")
	require.NoError(t, err)
	service.EXPECT().PollActivityExecution(gomock.Any(), gomock.Any(), gomock.Any()).
		Return(&workflowservice.PollActivityExecutionResponse{
			PropagatedNexusSerializationContext: nexusSerializationContextToProto(expectedContext),
			Outcome: &activitypb.ActivityExecutionOutcome{
				Value: &activitypb.ActivityExecutionOutcome_Result{Result: resultPayloads},
			},
		}, nil)
	inputPayloads, err := converter.WithDataConverterSerializationContext(dataConverter,
		converter.ActivitySerializationContext{ActivityType: "activity"}).ToPayloads("input")
	require.NoError(t, err)
	service.EXPECT().DescribeActivityExecution(gomock.Any(), gomock.Any(), gomock.Any()).
		Return(&workflowservice.DescribeActivityExecutionResponse{
			Info: &activitypb.ActivityExecutionInfo{
				ActivityId: "activity-id", ActivityType: &commonpb.ActivityType{Name: "activity"},
				TaskQueue: "task-queue", SearchAttributes: &commonpb.SearchAttributes{},
				PropagatedNexusSerializationContext: nexusSerializationContextToProto(expectedContext),
			},
			Input: inputPayloads,
			Outcome: &activitypb.ActivityExecutionOutcome{
				Value: &activitypb.ActivityExecutionOutcome_Result{Result: resultPayloads},
			},
		}, nil)

	ctx := context.WithValue(ContextWithNexusOperationContext(t.Context(), &NexusOperationContext{nexusSerializationContext: expectedContext}),
		contextKey("header"), "header")
	handle, err := client.ExecuteActivity(ctx, ClientStartActivityOptions{
		ID: "activity-id", TaskQueue: "task-queue", ScheduleToCloseTimeout: time.Minute,
	}, "activity", "input")
	require.NoError(t, err)
	var result string
	require.NoError(t, handle.Get(t.Context(), &result))
	require.Equal(t, "result", result)
	description, err := handle.Describe(t.Context(), ClientDescribeActivityOptions{IncludeInput: true, IncludeOutcome: true})
	require.NoError(t, err)
	var input string
	require.NoError(t, description.GetInput(&input))
	require.Equal(t, "input", input)
	require.NoError(t, description.GetResult(&result))
	require.Equal(t, "result", result)
}

func TestNexusBackedWorkflowDetachedHandleResultSerializationContext(t *testing.T) {
	service := workflowservicemock.NewMockWorkflowServiceClient(gomock.NewController(t))
	dataConverter := converter.NewCodecDataConverter(converter.GetDefaultDataConverter(), &serCtxSigningCodec{})
	client := NewServiceClient(service, nil, ClientOptions{DataConverter: dataConverter})
	client.capabilities = &workflowservice.GetSystemInfoResponse_Capabilities{}
	nexusContext := converter.NexusSerializationContext{Endpoint: "endpoint", Service: "service", Operation: "operation"}
	result, err := converter.WithDataConverterSerializationContext(dataConverter, nexusContext).ToPayloads("result")
	require.NoError(t, err)
	service.EXPECT().GetWorkflowExecutionHistory(gomock.Any(), gomock.Any(), gomock.Any()).
		Return(&workflowservice.GetWorkflowExecutionHistoryResponse{
			History:                             &historypb.History{},
			NextPageToken:                       []byte("next-page"),
			PropagatedNexusSerializationContext: nexusSerializationContextToProto(nexusContext),
		}, nil)
	service.EXPECT().GetWorkflowExecutionHistory(gomock.Any(), gomock.Any(), gomock.Any()).
		DoAndReturn(func(_ context.Context, request *workflowservice.GetWorkflowExecutionHistoryRequest, _ ...grpc.CallOption) (*workflowservice.GetWorkflowExecutionHistoryResponse, error) {
			require.Equal(t, []byte("next-page"), request.GetNextPageToken())
			return &workflowservice.GetWorkflowExecutionHistoryResponse{
				History: &historypb.History{Events: []*historypb.HistoryEvent{{
					EventType: enumspb.EVENT_TYPE_WORKFLOW_EXECUTION_COMPLETED,
					Attributes: &historypb.HistoryEvent_WorkflowExecutionCompletedEventAttributes{
						WorkflowExecutionCompletedEventAttributes: &historypb.WorkflowExecutionCompletedEventAttributes{Result: result},
					},
				}}},
			}, nil
		})

	handle := client.GetWorkflow(t.Context(), "workflow-id", "run-id")
	var decoded string
	require.NoError(t, handle.Get(t.Context(), &decoded))
	require.Equal(t, "result", decoded)
}

func TestNexusBackedWorkflowDetachedHandleFailureSerializationContext(t *testing.T) {
	service := workflowservicemock.NewMockWorkflowServiceClient(gomock.NewController(t))
	failureConverter := newNexusCapturingFailureConverter()
	client := NewServiceClient(service, nil, ClientOptions{FailureConverter: failureConverter})
	client.capabilities = &workflowservice.GetSystemInfoResponse_Capabilities{}
	context := converter.NexusSerializationContext{Endpoint: "endpoint", Service: "service", Operation: "operation"}
	failure := GetDefaultFailureConverter().ErrorToFailure(NewApplicationError("failed", "FailureType", true, nil))
	service.EXPECT().GetWorkflowExecutionHistory(gomock.Any(), gomock.Any(), gomock.Any()).
		Return(&workflowservice.GetWorkflowExecutionHistoryResponse{
			PropagatedNexusSerializationContext: nexusSerializationContextToProto(context),
			History: &historypb.History{Events: []*historypb.HistoryEvent{{
				EventType: enumspb.EVENT_TYPE_WORKFLOW_EXECUTION_FAILED,
				Attributes: &historypb.HistoryEvent_WorkflowExecutionFailedEventAttributes{
					WorkflowExecutionFailedEventAttributes: &historypb.WorkflowExecutionFailedEventAttributes{Failure: failure},
				},
			}}},
		}, nil)

	handle := client.GetWorkflow(t.Context(), "workflow-id", "run-id")
	require.Error(t, handle.Get(t.Context(), nil))
	require.Equal(t, []nexusFailureConversion{{context: context, direction: "decode"}}, failureConverter.captured())
}

func TestNexusBackedActivityDetachedHandleResultSerializationContext(t *testing.T) {
	service := workflowservicemock.NewMockWorkflowServiceClient(gomock.NewController(t))
	dataConverter := converter.NewCodecDataConverter(converter.GetDefaultDataConverter(), &serCtxSigningCodec{})
	client := NewServiceClient(service, nil, ClientOptions{DataConverter: dataConverter})
	client.capabilities = &workflowservice.GetSystemInfoResponse_Capabilities{}
	context := converter.NexusSerializationContext{Endpoint: "endpoint", Service: "service", Operation: "operation"}
	result, err := converter.WithDataConverterSerializationContext(dataConverter, context).ToPayloads("result")
	require.NoError(t, err)
	service.EXPECT().PollActivityExecution(gomock.Any(), gomock.Any(), gomock.Any()).
		Return(&workflowservice.PollActivityExecutionResponse{
			PropagatedNexusSerializationContext: nexusSerializationContextToProto(context),
			Outcome: &activitypb.ActivityExecutionOutcome{
				Value: &activitypb.ActivityExecutionOutcome_Result{Result: result},
			},
		}, nil)

	handle := client.GetActivityHandle(ClientGetActivityHandleOptions{ActivityID: "activity-id", RunID: "run-id"})
	var decoded string
	require.NoError(t, handle.Get(t.Context(), &decoded))
	require.Equal(t, "result", decoded)
}

func TestNexusBackedActivityDetachedHandleFailureSerializationContext(t *testing.T) {
	service := workflowservicemock.NewMockWorkflowServiceClient(gomock.NewController(t))
	failureConverter := newNexusCapturingFailureConverter()
	client := NewServiceClient(service, nil, ClientOptions{FailureConverter: failureConverter})
	client.capabilities = &workflowservice.GetSystemInfoResponse_Capabilities{}
	context := converter.NexusSerializationContext{Endpoint: "endpoint", Service: "service", Operation: "operation"}
	failure := GetDefaultFailureConverter().ErrorToFailure(NewApplicationError("failed", "FailureType", true, nil))
	service.EXPECT().PollActivityExecution(gomock.Any(), gomock.Any(), gomock.Any()).
		Return(&workflowservice.PollActivityExecutionResponse{
			PropagatedNexusSerializationContext: nexusSerializationContextToProto(context),
			Outcome: &activitypb.ActivityExecutionOutcome{
				Value: &activitypb.ActivityExecutionOutcome_Failure{Failure: failure},
			},
		}, nil)

	handle := client.GetActivityHandle(ClientGetActivityHandleOptions{ActivityID: "activity-id", RunID: "run-id"})
	require.Error(t, handle.Get(t.Context(), nil))
	require.Equal(t, []nexusFailureConversion{{context: context, direction: "decode"}}, failureConverter.captured())
}

func TestNexusBackedActivityDetachedHandleDescribeSerializationContext(t *testing.T) {
	service := workflowservicemock.NewMockWorkflowServiceClient(gomock.NewController(t))
	dataConverter := converter.NewCodecDataConverter(converter.GetDefaultDataConverter(), &serCtxSigningCodec{})
	client := NewServiceClient(service, nil, ClientOptions{DataConverter: dataConverter})
	client.capabilities = &workflowservice.GetSystemInfoResponse_Capabilities{}
	context := converter.NexusSerializationContext{Endpoint: "endpoint", Service: "service", Operation: "operation"}
	input, err := converter.WithDataConverterSerializationContext(dataConverter,
		converter.ActivitySerializationContext{ActivityType: "activity"}).ToPayloads("input")
	require.NoError(t, err)
	heartbeatDetails, err := converter.WithDataConverterSerializationContext(dataConverter, context).ToPayloads("progress")
	require.NoError(t, err)
	result, err := converter.WithDataConverterSerializationContext(dataConverter, context).ToPayloads("result")
	require.NoError(t, err)
	service.EXPECT().DescribeActivityExecution(gomock.Any(), gomock.Any(), gomock.Any()).
		Return(&workflowservice.DescribeActivityExecutionResponse{
			Info: &activitypb.ActivityExecutionInfo{
				ActivityId: "activity-id", ActivityType: &commonpb.ActivityType{Name: "activity"},
				TaskQueue: "task-queue", SearchAttributes: &commonpb.SearchAttributes{},
				HeartbeatDetails:                    heartbeatDetails,
				PropagatedNexusSerializationContext: nexusSerializationContextToProto(context),
			},
			Input: input,
			Outcome: &activitypb.ActivityExecutionOutcome{
				Value: &activitypb.ActivityExecutionOutcome_Result{Result: result},
			},
		}, nil)

	handle := client.GetActivityHandle(ClientGetActivityHandleOptions{ActivityID: "activity-id", RunID: "run-id"})
	description, err := handle.Describe(t.Context(), ClientDescribeActivityOptions{IncludeInput: true, IncludeOutcome: true})
	require.NoError(t, err)
	var decoded string
	require.NoError(t, description.GetInput(&decoded))
	require.Equal(t, "input", decoded)
	require.NoError(t, description.GetHeartbeatDetails(&decoded))
	require.Equal(t, "progress", decoded)
	require.NoError(t, description.GetResult(&decoded))
	require.Equal(t, "result", decoded)
}

// The server is the source of truth: if it does not report a propagated context, the activity
// worker did not see one either, so results must decode with the default activity context even
// when the handle was returned from a Nexus-backed start.
func TestNexusBackedActivityHandleWithoutPropagatedContextUsesActivityContext(t *testing.T) {
	service := workflowservicemock.NewMockWorkflowServiceClient(gomock.NewController(t))
	dataConverter := converter.NewCodecDataConverter(converter.GetDefaultDataConverter(), &serCtxSigningCodec{})
	client := NewServiceClient(service, nil, ClientOptions{DataConverter: dataConverter})
	client.capabilities = &workflowservice.GetSystemInfoResponse_Capabilities{}
	nexusContext := converter.NexusSerializationContext{Endpoint: "endpoint", Service: "service", Operation: "operation"}
	service.EXPECT().StartActivityExecution(gomock.Any(), gomock.Any()).
		Return(&workflowservice.StartActivityExecutionResponse{RunId: "run-id"}, nil)
	result, err := converter.WithDataConverterSerializationContext(dataConverter,
		converter.ActivitySerializationContext{Namespace: client.namespace}).ToPayloads("result")
	require.NoError(t, err)
	service.EXPECT().PollActivityExecution(gomock.Any(), gomock.Any(), gomock.Any()).
		Return(&workflowservice.PollActivityExecutionResponse{
			Outcome: &activitypb.ActivityExecutionOutcome{
				Value: &activitypb.ActivityExecutionOutcome_Result{Result: result},
			},
		}, nil)

	ctx := ContextWithNexusOperationContext(t.Context(), &NexusOperationContext{nexusSerializationContext: nexusContext})
	handle, err := client.ExecuteActivity(ctx, ClientStartActivityOptions{
		ID: "activity-id", TaskQueue: "task-queue", ScheduleToCloseTimeout: time.Minute,
	}, "activity", "input")
	require.NoError(t, err)
	var decoded string
	require.NoError(t, handle.Get(t.Context(), &decoded))
	require.Equal(t, "result", decoded)
}

func TestNexusBackedWorkflowExecutorInputAndResultSerializationContext(t *testing.T) {
	nexusContext := converter.NexusSerializationContext{Endpoint: "endpoint", Service: "service", Operation: "operation"}
	wfInfo := &WorkflowInfo{
		Namespace:                           "namespace",
		WorkflowExecution:                   WorkflowExecution{ID: "workflow-id", RunID: "run-id"},
		WorkflowType:                        WorkflowType{Name: "workflow"},
		TaskQueueName:                       "task-queue",
		propagatedNexusSerializationContext: nexusSerializationContextToProto(nexusContext),
	}
	dataConverter := converter.NewCodecDataConverter(converter.GetDefaultDataConverter(), &serCtxSigningCodec{})
	eventHandler := newWorkflowExecutionEventHandler(
		wfInfo, nil, ilog.NewNopLogger(), false, metrics.NopHandler, newRegistry(),
		dataConverter, GetDefaultFailureConverter(), nil, 0, nil, nil,
	).(*workflowExecutionEventHandlerImpl)
	_, ctx, err := newWorkflowContext(eventHandler.workflowEnvironmentImpl, nil)
	require.NoError(t, err)
	input, err := converter.WithDataConverterSerializationContext(dataConverter,
		converter.WorkflowSerializationContext{Namespace: "namespace", WorkflowID: "workflow-id"}).ToPayloads("input")
	require.NoError(t, err)
	executor := &workflowExecutor{
		workflowType: "workflow",
		fn: func(_ Context, value string) (string, error) {
			require.Equal(t, "input", value)
			return "result", nil
		},
	}
	result, err := executor.Execute(ctx, input)
	require.NoError(t, err)
	require.Equal(t, "endpoint:service:operation", string(result.GetPayloads()[0].GetMetadata()["ctx-signature"]))
	var decoded string
	require.NoError(t, converter.WithDataConverterSerializationContext(dataConverter, nexusContext).FromPayloads(result, &decoded))
	require.Equal(t, "result", decoded)
}

func TestNexusBackedUpdateOutcomeSerializationContext(t *testing.T) {
	nexusContext := converter.NexusSerializationContext{Endpoint: "endpoint", Service: "service", Operation: "operation"}
	workflowContext := converter.WorkflowSerializationContext{Namespace: "namespace", WorkflowID: "workflow-id"}
	for _, tc := range []struct {
		name              string
		propagated        *nexuspb.PropagatedSerializationContext
		expectedContext   converter.SerializationContext
		expectedSignature string
	}{
		// A Nexus handler returns the update's outcome to its caller.
		{name: "nexus-backed", propagated: nexusSerializationContextToProto(nexusContext), expectedContext: nexusContext, expectedSignature: "endpoint:service:operation"},
		{name: "not nexus-backed", expectedContext: workflowContext, expectedSignature: "workflow-id"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			dataConverter := converter.NewCodecDataConverter(converter.GetDefaultDataConverter(), &serCtxSigningCodec{})
			failureConverter := newNexusCapturingFailureConverter()
			env := &workflowEnvironmentImpl{
				sdkFlags:             testSDKFlags,
				commandsHelper:       newCommandsHelper(),
				rootDataConverter:    dataConverter,
				rootFailureConverter: failureConverter,
				dataConverter:        converter.WithDataConverterSerializationContext(dataConverter, workflowContext),
				failureConverter:     converter.WithFailureConverterSerializationContext(failureConverter, workflowContext),
			}
			startUpdate := func(id string) *updateProtocol {
				up := newUpdateProtocol(id, func(string, string, *commonpb.Payloads, *commonpb.Header, UpdateCallbacks) {}, env)
				require.NoError(t, up.HandleMessage(&protocolpb.Message{
					Id:                 id + "/request",
					ProtocolInstanceId: id,
					Body:               protocol.MustMarshalAny(&updatepb.Request{PropagatedNexusSerializationContext: tc.propagated}),
				}))
				return up
			}

			succeeded := startUpdate("succeeded")
			succeeded.Accept()
			succeeded.Complete("result", nil)
			failed := startUpdate("failed")
			failed.Accept()
			failed.Complete(nil, errors.New("failed"))
			startUpdate("rejected").Reject(errors.New("rejected"))

			var response updatepb.Response
			require.NoError(t, env.outbox[1].msg.GetBody().UnmarshalTo(&response))
			require.Equal(t, tc.expectedSignature, string(response.GetOutcome().GetSuccess().GetPayloads()[0].GetMetadata()["ctx-signature"]))
			require.Equal(t, []nexusFailureConversion{
				{context: tc.expectedContext, direction: "encode"},
				{context: tc.expectedContext, direction: "encode"},
			}, failureConverter.captured())
		})
	}
}

func TestNexusBackedUpdateClientSerializationContext(t *testing.T) {
	service := workflowservicemock.NewMockWorkflowServiceClient(gomock.NewController(t))
	dataConverter := converter.NewCodecDataConverter(converter.GetDefaultDataConverter(), &serCtxSigningCodec{})
	client := NewServiceClient(service, nil, ClientOptions{DataConverter: dataConverter})
	client.capabilities = &workflowservice.GetSystemInfoResponse_Capabilities{}
	nexusContext := converter.NexusSerializationContext{Endpoint: "endpoint", Service: "service", Operation: "operation"}
	result, err := converter.WithDataConverterSerializationContext(dataConverter, nexusContext).ToPayloads("result")
	require.NoError(t, err)
	updateRef := &updatepb.UpdateRef{WorkflowExecution: &commonpb.WorkflowExecution{WorkflowId: "workflow-id", RunId: "run-id"}, UpdateId: "update-id"}
	service.EXPECT().UpdateWorkflowExecution(gomock.Any(), gomock.Any(), gomock.Any()).
		DoAndReturn(func(_ context.Context, request *workflowservice.UpdateWorkflowExecutionRequest, _ ...grpc.CallOption) (*workflowservice.UpdateWorkflowExecutionResponse, error) {
			require.Equal(t, nexusSerializationContextToProto(nexusContext), request.GetRequest().GetPropagatedNexusSerializationContext())
			// The update's arguments are not returned to the Nexus caller, so they use the workflow context.
			require.Equal(t, "workflow-id", string(request.GetRequest().GetInput().GetArgs().GetPayloads()[0].GetMetadata()["ctx-signature"]))
			return &workflowservice.UpdateWorkflowExecutionResponse{
				UpdateRef:                           updateRef,
				Stage:                               enumspb.UPDATE_WORKFLOW_EXECUTION_LIFECYCLE_STAGE_ACCEPTED,
				PropagatedNexusSerializationContext: nexusSerializationContextToProto(nexusContext),
			}, nil
		})
	service.EXPECT().PollWorkflowExecutionUpdate(gomock.Any(), gomock.Any(), gomock.Any()).
		Return(&workflowservice.PollWorkflowExecutionUpdateResponse{
			Outcome:                             &updatepb.Outcome{Value: &updatepb.Outcome_Success{Success: result}},
			Stage:                               enumspb.UPDATE_WORKFLOW_EXECUTION_LIFECYCLE_STAGE_COMPLETED,
			UpdateRef:                           updateRef,
			PropagatedNexusSerializationContext: nexusSerializationContextToProto(nexusContext),
		}, nil)

	ctx := ContextWithNexusOperationContext(t.Context(), &NexusOperationContext{nexusSerializationContext: nexusContext})
	handle, err := client.UpdateWorkflow(ctx, UpdateWorkflowOptions{
		WorkflowID: "workflow-id", UpdateName: "update", Args: []any{"input"}, WaitForStage: WorkflowUpdateStageAccepted,
	})
	require.NoError(t, err)
	var decoded string
	require.NoError(t, handle.Get(t.Context(), &decoded))
	require.Equal(t, "result", decoded)
}

func TestNexusBackedUpdateCompletedResponseSerializationContext(t *testing.T) {
	service := workflowservicemock.NewMockWorkflowServiceClient(gomock.NewController(t))
	failureConverter := newNexusCapturingFailureConverter()
	client := NewServiceClient(service, nil, ClientOptions{FailureConverter: failureConverter})
	client.capabilities = &workflowservice.GetSystemInfoResponse_Capabilities{}
	nexusContext := converter.NexusSerializationContext{Endpoint: "endpoint", Service: "service", Operation: "operation"}
	failure := GetDefaultFailureConverter().ErrorToFailure(NewApplicationError("failed", "FailureType", true, nil))
	service.EXPECT().UpdateWorkflowExecution(gomock.Any(), gomock.Any(), gomock.Any()).
		Return(&workflowservice.UpdateWorkflowExecutionResponse{
			UpdateRef:                           &updatepb.UpdateRef{WorkflowExecution: &commonpb.WorkflowExecution{WorkflowId: "workflow-id"}, UpdateId: "update-id"},
			Stage:                               enumspb.UPDATE_WORKFLOW_EXECUTION_LIFECYCLE_STAGE_COMPLETED,
			Outcome:                             &updatepb.Outcome{Value: &updatepb.Outcome_Failure{Failure: failure}},
			PropagatedNexusSerializationContext: nexusSerializationContextToProto(nexusContext),
		}, nil)

	handle, err := client.UpdateWorkflow(t.Context(), UpdateWorkflowOptions{
		WorkflowID: "workflow-id", UpdateName: "update", WaitForStage: WorkflowUpdateStageCompleted,
	})
	require.NoError(t, err)
	require.Error(t, handle.Get(t.Context(), nil))
	require.Equal(t, []nexusFailureConversion{{context: nexusContext, direction: "decode"}}, failureConverter.captured())
}

func TestNexusBackedUpdateCompletedResponseSuccessSerializationContext(t *testing.T) {
	service := workflowservicemock.NewMockWorkflowServiceClient(gomock.NewController(t))
	dataConverter := converter.NewCodecDataConverter(converter.GetDefaultDataConverter(), &serCtxSigningCodec{})
	client := NewServiceClient(service, nil, ClientOptions{DataConverter: dataConverter})
	client.capabilities = &workflowservice.GetSystemInfoResponse_Capabilities{}
	nexusContext := converter.NexusSerializationContext{Endpoint: "endpoint", Service: "service", Operation: "operation"}
	result, err := converter.WithDataConverterSerializationContext(dataConverter, nexusContext).ToPayloads("result")
	require.NoError(t, err)
	service.EXPECT().UpdateWorkflowExecution(gomock.Any(), gomock.Any(), gomock.Any()).
		Return(&workflowservice.UpdateWorkflowExecutionResponse{
			UpdateRef:                           &updatepb.UpdateRef{WorkflowExecution: &commonpb.WorkflowExecution{WorkflowId: "workflow-id"}, UpdateId: "update-id"},
			Stage:                               enumspb.UPDATE_WORKFLOW_EXECUTION_LIFECYCLE_STAGE_COMPLETED,
			Outcome:                             &updatepb.Outcome{Value: &updatepb.Outcome_Success{Success: result}},
			PropagatedNexusSerializationContext: nexusSerializationContextToProto(nexusContext),
		}, nil)

	handle, err := client.UpdateWorkflow(t.Context(), UpdateWorkflowOptions{
		WorkflowID: "workflow-id", UpdateName: "update", WaitForStage: WorkflowUpdateStageCompleted,
	})
	require.NoError(t, err)
	var decoded string
	require.NoError(t, handle.Get(t.Context(), &decoded))
	require.Equal(t, "result", decoded)
}

func TestNexusBackedWorkflowCompletionFailureSerializationContext(t *testing.T) {
	nexusContext := converter.NexusSerializationContext{Endpoint: "endpoint", Service: "service", Operation: "operation"}
	wfInfo := &WorkflowInfo{
		Namespace:                           "namespace",
		WorkflowExecution:                   WorkflowExecution{ID: "workflow-id", RunID: "run-id"},
		WorkflowType:                        WorkflowType{Name: "workflow"},
		propagatedNexusSerializationContext: nexusSerializationContextToProto(nexusContext),
	}
	failureConverter := newNexusCapturingFailureConverter()
	eventHandler := newWorkflowExecutionEventHandler(
		wfInfo, nil, ilog.NewNopLogger(), false, metrics.NopHandler, newRegistry(),
		converter.GetDefaultDataConverter(), failureConverter, nil, 0, nil, nil,
	).(*workflowExecutionEventHandlerImpl)
	wth := &workflowTaskHandlerImpl{
		namespace:        "namespace",
		failureConverter: failureConverter,
		metricsHandler:   metrics.NopHandler,
	}
	completion := wth.completeWorkflow(
		eventHandler,
		&workflowservice.PollWorkflowTaskQueueResponse{
			WorkflowExecution: &commonpb.WorkflowExecution{WorkflowId: "workflow-id", RunId: "run-id"},
		},
		&workflowExecutionContextImpl{workflowInfo: wfInfo, err: errors.New("failed")},
		nil, nil, false,
	)
	request, ok := completion.rawRequest.(*workflowservice.RespondWorkflowTaskCompletedRequest)
	require.True(t, ok)
	require.Len(t, request.Commands, 1)
	require.NotNil(t, request.Commands[0].GetFailWorkflowExecutionCommandAttributes())
	require.Equal(t, []nexusFailureConversion{{context: nexusContext, direction: "encode"}}, failureConverter.captured())
}

func TestNexusBackedActivityWorkerSerializationContext(t *testing.T) {
	nexusContext := converter.NexusSerializationContext{Endpoint: "endpoint", Service: "service", Operation: "operation"}
	activityContext := converter.ActivitySerializationContext{Namespace: "namespace", ActivityType: "activity", TaskQueue: "task-queue"}
	for _, tc := range []struct {
		name                        string
		propagated                  *nexuspb.PropagatedSerializationContext
		resultAndHeartbeatContext   converter.SerializationContext
		resultAndHeartbeatSignature string
	}{
		// The result and heartbeat details are returned to the Nexus caller (the server includes the
		// last heartbeat details in timeout failures), so they use the Nexus context. Input does not.
		{
			name:                        "propagated",
			propagated:                  nexusSerializationContextToProto(nexusContext),
			resultAndHeartbeatContext:   nexusContext,
			resultAndHeartbeatSignature: "endpoint:service:operation",
		},
		{
			name:                        "not propagated",
			resultAndHeartbeatContext:   activityContext,
			resultAndHeartbeatSignature: ":activity",
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			dataConverter := converter.NewCodecDataConverter(converter.GetDefaultDataConverter(), &serCtxSigningCodec{})
			input, err := converter.WithDataConverterSerializationContext(dataConverter, activityContext).ToPayloads("input")
			require.NoError(t, err)
			// Details recorded by the previous attempt must decode on retry.
			previousHeartbeatDetails, err := converter.WithDataConverterSerializationContext(dataConverter,
				tc.resultAndHeartbeatContext).ToPayloads("previous progress")
			require.NoError(t, err)
			registry := newRegistry()
			registry.RegisterActivityWithOptions(func(ctx context.Context, value string) (string, error) {
				require.Equal(t, "input", value)
				var progress string
				require.NoError(t, GetHeartbeatDetails(ctx, &progress))
				require.Equal(t, "previous progress", progress)
				RecordActivityHeartbeat(ctx, "progress")
				return "result", nil
			}, RegisterActivityOptions{Name: "activity"})
			service := workflowservicemock.NewMockWorkflowServiceClient(gomock.NewController(t))
			var recordedHeartbeatDetails *commonpb.Payloads
			service.EXPECT().RecordActivityTaskHeartbeat(gomock.Any(), gomock.Any(), gomock.Any()).
				DoAndReturn(func(_ context.Context, req *workflowservice.RecordActivityTaskHeartbeatRequest, _ ...grpc.CallOption) (*workflowservice.RecordActivityTaskHeartbeatResponse, error) {
					recordedHeartbeatDetails = req.GetDetails()
					return &workflowservice.RecordActivityTaskHeartbeatResponse{}, nil
				})
			ath := &activityTaskHandlerImpl{
				client:           NewServiceClient(service, nil, ClientOptions{}),
				namespace:        "namespace",
				logger:           ilog.NewNopLogger(),
				metricsHandler:   metrics.NopHandler,
				registry:         registry,
				dataConverter:    dataConverter,
				failureConverter: GetDefaultFailureConverter(),
			}
			now := timestamppb.Now()
			completion, err := ath.Execute("task-queue", &workflowservice.PollActivityTaskQueueResponse{
				TaskToken:                           []byte("task-token"),
				WorkflowNamespace:                   "namespace",
				ActivityId:                          "activity-id",
				ActivityRunId:                       "run-id",
				ActivityType:                        &commonpb.ActivityType{Name: "activity"},
				Input:                               input,
				HeartbeatDetails:                    previousHeartbeatDetails,
				ScheduledTime:                       now,
				StartedTime:                         now,
				ScheduleToCloseTimeout:              durationpb.New(time.Minute),
				StartToCloseTimeout:                 durationpb.New(time.Minute),
				HeartbeatTimeout:                    durationpb.New(time.Minute),
				PropagatedNexusSerializationContext: tc.propagated,
			})
			require.NoError(t, err)
			request, ok := completion.response.(*workflowservice.RespondActivityTaskCompletedRequest)
			require.True(t, ok)
			require.Equal(t, tc.resultAndHeartbeatSignature, string(request.GetResult().GetPayloads()[0].GetMetadata()["ctx-signature"]))
			require.Equal(t, tc.resultAndHeartbeatSignature, string(recordedHeartbeatDetails.GetPayloads()[0].GetMetadata()["ctx-signature"]))
		})
	}
}

func TestNexusBackedActivityCompletionFailureSerializationContext(t *testing.T) {
	nexusContext := converter.NexusSerializationContext{Endpoint: "endpoint", Service: "service", Operation: "operation"}
	dataConverter := converter.NewCodecDataConverter(
		converter.GetDefaultDataConverter(), &serCtxSigningCodec{})
	bound := converter.WithDataConverterSerializationContext(dataConverter,
		converter.ActivitySerializationContext{Namespace: "namespace", ActivityType: "activity", TaskQueue: "task-queue"})
	header, err := bound.ToPayload("header")
	require.NoError(t, err)
	input, err := bound.ToPayloads("input")
	require.NoError(t, err)
	failureConverter := newNexusCapturingFailureConverter()
	registry := newRegistry()
	registry.RegisterActivityWithOptions(func(ctx context.Context, value string) error {
		require.Equal(t, "input", value)
		require.Equal(t, "header", ctx.Value(contextKey("header")))
		return errors.New("failed")
	}, RegisterActivityOptions{Name: "activity"})
	service := workflowservicemock.NewMockWorkflowServiceClient(gomock.NewController(t))
	ath := &activityTaskHandlerImpl{
		client:             NewServiceClient(service, nil, ClientOptions{DataConverter: dataConverter}),
		namespace:          "namespace",
		logger:             ilog.NewNopLogger(),
		metricsHandler:     metrics.NopHandler,
		registry:           registry,
		dataConverter:      dataConverter,
		failureConverter:   failureConverter,
		contextPropagators: []ContextPropagator{codecKeysPropagator{NewKeysPropagator([]string{"header"})}},
	}
	now := timestamppb.Now()
	completion, err := ath.Execute("task-queue", &workflowservice.PollActivityTaskQueueResponse{
		TaskToken:                           []byte("task-token"),
		WorkflowNamespace:                   "namespace",
		ActivityId:                          "activity-id",
		ActivityRunId:                       "run-id",
		ActivityType:                        &commonpb.ActivityType{Name: "activity"},
		ScheduledTime:                       now,
		StartedTime:                         now,
		ScheduleToCloseTimeout:              durationpb.New(time.Minute),
		StartToCloseTimeout:                 durationpb.New(time.Minute),
		PropagatedNexusSerializationContext: nexusSerializationContextToProto(nexusContext),
		Header:                              &commonpb.Header{Fields: map[string]*commonpb.Payload{"header": header}},
		Input:                               input,
	})
	require.NoError(t, err)
	request, ok := completion.response.(*workflowservice.RespondActivityTaskFailedRequest)
	require.True(t, ok)
	require.Equal(t, "failed", request.GetFailure().GetMessage())
	require.Equal(t, []nexusFailureConversion{{context: nexusContext, direction: "encode"}}, failureConverter.captured())
}

func TestNexusBackedActivityInfoSerializationContext(t *testing.T) {
	nexusContext := converter.NexusSerializationContext{Endpoint: "endpoint", Service: "service", Operation: "operation"}
	for _, tc := range []struct {
		name       string
		propagated *nexuspb.PropagatedSerializationContext
		expected   *converter.NexusSerializationContext
	}{
		{name: "propagated", propagated: nexusSerializationContextToProto(nexusContext), expected: &nexusContext},
		{name: "not propagated"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var info ActivityInfo
			registry := newRegistry()
			registry.RegisterActivityWithOptions(func(ctx context.Context) error {
				info = GetActivityInfo(ctx)
				return nil
			}, RegisterActivityOptions{Name: "activity"})
			ath := &activityTaskHandlerImpl{
				client:           NewServiceClient(workflowservicemock.NewMockWorkflowServiceClient(gomock.NewController(t)), nil, ClientOptions{}),
				namespace:        "namespace",
				logger:           ilog.NewNopLogger(),
				metricsHandler:   metrics.NopHandler,
				registry:         registry,
				dataConverter:    converter.GetDefaultDataConverter(),
				failureConverter: GetDefaultFailureConverter(),
			}
			now := timestamppb.Now()
			_, err := ath.Execute("task-queue", &workflowservice.PollActivityTaskQueueResponse{
				TaskToken:                           []byte("task-token"),
				WorkflowNamespace:                   "namespace",
				ActivityId:                          "activity-id",
				ActivityRunId:                       "run-id",
				ActivityType:                        &commonpb.ActivityType{Name: "activity"},
				ScheduledTime:                       now,
				StartedTime:                         now,
				ScheduleToCloseTimeout:              durationpb.New(time.Minute),
				StartToCloseTimeout:                 durationpb.New(time.Minute),
				PropagatedNexusSerializationContext: tc.propagated,
			})
			require.NoError(t, err)
			require.Equal(t, tc.expected, info.NexusSerializationContext)
		})
	}
}

// Async completion can't learn the propagated context from the task token, so callers pass the
// value from ActivityInfo.NexusSerializationContext to encode the result and failure for the Nexus caller.
func TestAsyncActivityCompletionNexusSerializationContext(t *testing.T) {
	nexusContext := converter.NexusSerializationContext{Endpoint: "endpoint", Service: "service", Operation: "operation"}
	activityContext := converter.ActivitySerializationContext{
		Namespace: "default", WorkflowID: "workflow-id", ActivityType: "activity",
	}
	type completeFunc func(*WorkflowClient, *workflowservicemock.MockWorkflowServiceClient,
		any, error, *converter.NexusSerializationContext, func(*commonpb.Payloads)) error
	complete := completeFunc(func(client *WorkflowClient, service *workflowservicemock.MockWorkflowServiceClient,
		result any, err error, nexusContext *converter.NexusSerializationContext, onResult func(*commonpb.Payloads),
	) error {
		if err == nil {
			service.EXPECT().RespondActivityTaskCompleted(gomock.Any(), gomock.Any(), gomock.Any()).
				DoAndReturn(func(_ context.Context, req *workflowservice.RespondActivityTaskCompletedRequest, _ ...grpc.CallOption) (*workflowservice.RespondActivityTaskCompletedResponse, error) {
					onResult(req.GetResult())
					return &workflowservice.RespondActivityTaskCompletedResponse{}, nil
				})
		} else {
			service.EXPECT().RespondActivityTaskFailed(gomock.Any(), gomock.Any(), gomock.Any()).
				Return(&workflowservice.RespondActivityTaskFailedResponse{}, nil)
		}
		return client.CompleteActivityWithOptions(t.Context(), CompleteActivityOptions{
			TaskToken:                 []byte("task-token"),
			Result:                    result,
			Err:                       err,
			WorkflowID:                activityContext.WorkflowID,
			ActivityType:              activityContext.ActivityType,
			NexusSerializationContext: nexusContext,
		})
	})
	completeByActivityID := completeFunc(func(client *WorkflowClient, service *workflowservicemock.MockWorkflowServiceClient,
		result any, err error, nexusContext *converter.NexusSerializationContext, onResult func(*commonpb.Payloads),
	) error {
		if err == nil {
			service.EXPECT().RespondActivityTaskCompletedById(gomock.Any(), gomock.Any(), gomock.Any()).
				DoAndReturn(func(_ context.Context, req *workflowservice.RespondActivityTaskCompletedByIdRequest, _ ...grpc.CallOption) (*workflowservice.RespondActivityTaskCompletedByIdResponse, error) {
					onResult(req.GetResult())
					return &workflowservice.RespondActivityTaskCompletedByIdResponse{}, nil
				})
		} else {
			service.EXPECT().RespondActivityTaskFailedById(gomock.Any(), gomock.Any(), gomock.Any()).
				Return(&workflowservice.RespondActivityTaskFailedByIdResponse{}, nil)
		}
		return client.CompleteActivityByActivityIDWithOptions(t.Context(), CompleteActivityByActivityIDOptions{
			Namespace:                 activityContext.Namespace,
			ActivityID:                "activity-id",
			Result:                    result,
			Err:                       err,
			WorkflowID:                activityContext.WorkflowID,
			ActivityType:              activityContext.ActivityType,
			NexusSerializationContext: nexusContext,
		})
	})

	for _, tc := range []struct {
		name     string
		complete completeFunc
	}{
		{name: "CompleteActivityWithOptions", complete: complete},
		{name: "CompleteActivityByActivityIDWithOptions", complete: completeByActivityID},
	} {
		for _, contextCase := range []struct {
			name              string
			nexusContext      *converter.NexusSerializationContext
			expectedContext   converter.SerializationContext
			expectedSignature string
		}{
			{name: "nexus context", nexusContext: &nexusContext, expectedContext: nexusContext, expectedSignature: "endpoint:service:operation"},
			{name: "activity context", expectedContext: activityContext, expectedSignature: "workflow-id:activity"},
		} {
			t.Run(tc.name+"/"+contextCase.name+"/result", func(t *testing.T) {
				service := workflowservicemock.NewMockWorkflowServiceClient(gomock.NewController(t))
				dataConverter := converter.NewCodecDataConverter(converter.GetDefaultDataConverter(), &serCtxSigningCodec{})
				client := NewServiceClient(service, nil, ClientOptions{DataConverter: dataConverter})
				client.capabilities = &workflowservice.GetSystemInfoResponse_Capabilities{}
				var result *commonpb.Payloads
				require.NoError(t, tc.complete(client, service, "result", nil, contextCase.nexusContext,
					func(p *commonpb.Payloads) { result = p }))
				require.Equal(t, contextCase.expectedSignature, string(result.GetPayloads()[0].GetMetadata()["ctx-signature"]))
			})
			t.Run(tc.name+"/"+contextCase.name+"/failure", func(t *testing.T) {
				service := workflowservicemock.NewMockWorkflowServiceClient(gomock.NewController(t))
				failureConverter := newNexusCapturingFailureConverter()
				client := NewServiceClient(service, nil, ClientOptions{FailureConverter: failureConverter})
				client.capabilities = &workflowservice.GetSystemInfoResponse_Capabilities{}
				require.NoError(t, tc.complete(client, service, nil, errors.New("failed"), contextCase.nexusContext, nil))
				require.Equal(t, []nexusFailureConversion{{context: contextCase.expectedContext, direction: "encode"}},
					failureConverter.captured())
			})
		}
	}
}

// Client heartbeats can't learn the propagated context from the task token, so callers pass the
// value from ActivityInfo.NexusSerializationContext to match how the worker decodes the details.
func TestRecordActivityHeartbeatNexusSerializationContext(t *testing.T) {
	nexusContext := converter.NexusSerializationContext{Endpoint: "endpoint", Service: "service", Operation: "operation"}
	for _, tc := range []struct {
		name              string
		nexusContext      *converter.NexusSerializationContext
		expectedSignature string
	}{
		{name: "nexus context", nexusContext: &nexusContext, expectedSignature: "endpoint:service:operation"},
		{name: "activity context", expectedSignature: "workflow-id:activity"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			service := workflowservicemock.NewMockWorkflowServiceClient(gomock.NewController(t))
			dataConverter := converter.NewCodecDataConverter(converter.GetDefaultDataConverter(), &serCtxSigningCodec{})
			client := NewServiceClient(service, nil, ClientOptions{DataConverter: dataConverter})
			client.capabilities = &workflowservice.GetSystemInfoResponse_Capabilities{}
			var details *commonpb.Payloads
			service.EXPECT().RecordActivityTaskHeartbeat(gomock.Any(), gomock.Any(), gomock.Any()).
				DoAndReturn(func(_ context.Context, req *workflowservice.RecordActivityTaskHeartbeatRequest, _ ...grpc.CallOption) (*workflowservice.RecordActivityTaskHeartbeatResponse, error) {
					details = req.GetDetails()
					return &workflowservice.RecordActivityTaskHeartbeatResponse{}, nil
				})
			require.NoError(t, client.RecordActivityHeartbeatWithOptions(t.Context(), RecordActivityHeartbeatOptions{
				TaskToken:                 []byte("task-token"),
				Details:                   []any{"progress"},
				WorkflowID:                "workflow-id",
				ActivityType:              "activity",
				NexusSerializationContext: tc.nexusContext,
			}))
			require.Equal(t, tc.expectedSignature, string(details.GetPayloads()[0].GetMetadata()["ctx-signature"]))
		})
	}
}

type nexusFailureConversion struct {
	context   converter.SerializationContext
	direction string
}

type nexusCapturingFailureConverter struct {
	converter.FailureConverter
	mu          *sync.Mutex
	conversions *[]nexusFailureConversion
	context     converter.SerializationContext
}

func newNexusCapturingFailureConverter() *nexusCapturingFailureConverter {
	conversions := make([]nexusFailureConversion, 0)
	return &nexusCapturingFailureConverter{
		FailureConverter: GetDefaultFailureConverter(),
		mu:               &sync.Mutex{},
		conversions:      &conversions,
	}
}

func (c *nexusCapturingFailureConverter) WithSerializationContext(
	ctx converter.SerializationContext,
) converter.FailureConverter {
	return &nexusCapturingFailureConverter{
		FailureConverter: c.FailureConverter,
		mu:               c.mu,
		conversions:      c.conversions,
		context:          ctx,
	}
}

func (c *nexusCapturingFailureConverter) record(direction string) {
	c.mu.Lock()
	defer c.mu.Unlock()
	*c.conversions = append(*c.conversions, nexusFailureConversion{
		context:   c.context,
		direction: direction,
	})
}

func (c *nexusCapturingFailureConverter) ErrorToFailure(err error) *failurepb.Failure {
	c.record("encode")
	return c.FailureConverter.ErrorToFailure(err)
}

func (c *nexusCapturingFailureConverter) FailureToError(failure *failurepb.Failure) error {
	c.record("decode")
	return c.FailureConverter.FailureToError(failure)
}

func (c *nexusCapturingFailureConverter) captured() []nexusFailureConversion {
	c.mu.Lock()
	defer c.mu.Unlock()
	result := make([]nexusFailureConversion, len(*c.conversions))
	copy(result, *c.conversions)
	return result
}

func TestNexusTaskHandlerSerializationContextInputAndSyncResult(t *testing.T) {
	expectedContext := converter.NexusSerializationContext{
		Endpoint:  "handler-endpoint",
		Service:   "handler-service",
		Operation: "handler-operation",
	}
	dataConverter := converter.NewCodecDataConverter(
		converter.GetDefaultDataConverter(),
		&serCtxSigningCodec{},
	)
	contextualDataConverter := converter.WithDataConverterSerializationContext(dataConverter, expectedContext)
	inputPayload, err := contextualDataConverter.ToPayload("handler-input")
	require.NoError(t, err)

	operation := nexus.NewSyncOperation(
		expectedContext.Operation,
		func(_ context.Context, input string, _ nexus.StartOperationOptions) (string, error) {
			require.Equal(t, "handler-input", input)
			return "handler-result", nil
		},
	)
	service := nexus.NewService(expectedContext.Service)
	require.NoError(t, service.Register(operation))
	registry := nexus.NewServiceRegistry()
	require.NoError(t, registry.Register(service))
	registry.Use(nexusMiddleware(nil, nil))
	handler, err := registry.NewHandler()
	require.NoError(t, err)

	taskHandler := newNexusTaskHandler(
		handler,
		"identity",
		"namespace",
		"task-queue",
		nil,
		dataConverter,
		GetDefaultFailureConverter(),
		ilog.NewNopLogger(),
		metrics.NopHandler,
		newRegistry(),
	)
	completed, failed, err := taskHandler.Execute(&workflowservice.PollNexusTaskQueueResponse{
		TaskToken: []byte("task-token"),
		Request: &nexuspb.Request{
			Endpoint: expectedContext.Endpoint,
			Variant: &nexuspb.Request_StartOperation{
				StartOperation: &nexuspb.StartOperationRequest{
					Service:   expectedContext.Service,
					Operation: expectedContext.Operation,
					Payload:   inputPayload,
				},
			},
		},
	})
	require.NoError(t, err)
	require.Nil(t, failed)

	resultPayload := completed.GetResponse().GetStartOperation().GetSyncSuccess().GetPayload()
	require.Equal(t, "handler-endpoint:handler-service:handler-operation", string(resultPayload.Metadata["ctx-signature"]))
	var result string
	require.NoError(t, contextualDataConverter.FromPayload(resultPayload, &result))
	require.Equal(t, "handler-result", result)
}

func TestNexusTaskHandlerFailureSerializationContext(t *testing.T) {
	expectedContext := converter.NexusSerializationContext{
		Endpoint:  "handler-endpoint",
		Service:   "handler-service",
		Operation: "handler-operation",
	}
	inputPayload, err := converter.GetDefaultDataConverter().ToPayload("handler-input")
	require.NoError(t, err)

	tests := []struct {
		name             string
		err              error
		expectCompletion bool
	}{
		{
			name:             "operation failure",
			err:              nexus.NewOperationFailedErrorf("operation failed"),
			expectCompletion: true,
		},
		{
			name: "handler failure",
			err: &nexus.HandlerError{
				Type:  nexus.HandlerErrorTypeBadRequest,
				Cause: errors.New("handler failed"),
			},
		},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			failureConverter := newNexusCapturingFailureConverter()
			operation := nexus.NewSyncOperation(
				expectedContext.Operation,
				func(context.Context, string, nexus.StartOperationOptions) (string, error) {
					return "", test.err
				},
			)
			service := nexus.NewService(expectedContext.Service)
			require.NoError(t, service.Register(operation))
			registry := nexus.NewServiceRegistry()
			require.NoError(t, registry.Register(service))
			registry.Use(nexusMiddleware(nil, nil))
			handler, err := registry.NewHandler()
			require.NoError(t, err)

			taskHandler := newNexusTaskHandler(
				handler,
				"identity",
				"namespace",
				"task-queue",
				nil,
				converter.GetDefaultDataConverter(),
				failureConverter,
				ilog.NewNopLogger(),
				metrics.NopHandler,
				newRegistry(),
			)
			completed, failed, err := taskHandler.Execute(&workflowservice.PollNexusTaskQueueResponse{
				TaskToken: []byte("task-token"),
				Request: &nexuspb.Request{
					Endpoint: expectedContext.Endpoint,
					Capabilities: &nexuspb.Request_Capabilities{
						TemporalFailureResponses: true,
					},
					Variant: &nexuspb.Request_StartOperation{
						StartOperation: &nexuspb.StartOperationRequest{
							Service:   expectedContext.Service,
							Operation: expectedContext.Operation,
							Payload:   inputPayload,
						},
					},
				},
			})
			require.NoError(t, err)
			if test.expectCompletion {
				require.NotNil(t, completed)
				require.Nil(t, failed)
			} else {
				require.Nil(t, completed)
				require.NotNil(t, failed)
			}
			require.Equal(t, []nexusFailureConversion{{
				context:   expectedContext,
				direction: "encode",
			}}, failureConverter.captured())
		})
	}
}

func TestNexusSerializationContextFailureConverterInTestEnvironment(t *testing.T) {
	env := new(WorkflowUnitTest).NewTestWorkflowEnvironment()
	failureConverter := newNexusCapturingFailureConverter()
	env.SetFailureConverter(failureConverter)
	op := nexus.NewOperationReference[string, string]("failed-operation")
	env.OnNexusOperation("failure-service", op, "input", mock.Anything).
		Return(nil, errors.New("handler failed"))

	env.ExecuteWorkflow(func(ctx Context) error {
		return NewNexusClient("failure-endpoint", "failure-service").
			ExecuteOperation(ctx, op, "input", NexusOperationOptions{}).
			Get(ctx, nil)
	})
	require.True(t, env.IsWorkflowCompleted())
	require.Error(t, env.GetWorkflowError())

	expected := converter.NexusSerializationContext{
		Endpoint:  "failure-endpoint",
		Service:   "failure-service",
		Operation: "failed-operation",
	}
	var found bool
	for _, conversion := range failureConverter.captured() {
		if conversion.direction == "decode" && conversion.context == expected {
			found = true
			break
		}
	}
	require.True(t, found, "Nexus failure should be decoded with its operation context")
}

func TestStandaloneNexusSerializationContextInputAndResult(t *testing.T) {
	service := workflowservicemock.NewMockWorkflowServiceClient(gomock.NewController(t))
	dataConverter := converter.NewCodecDataConverter(
		converter.GetDefaultDataConverter(),
		&serCtxSigningCodec{},
	)
	client := NewServiceClient(service, nil, ClientOptions{DataConverter: dataConverter})
	client.capabilities = &workflowservice.GetSystemInfoResponse_Capabilities{}

	expectedContext := converter.NexusSerializationContext{
		Endpoint:  "standalone-endpoint",
		Service:   "standalone-service",
		Operation: "standalone-operation",
	}
	resultPayload, err := converter.WithDataConverterSerializationContext(
		dataConverter,
		expectedContext,
	).ToPayload("standalone-result")
	require.NoError(t, err)

	service.EXPECT().
		StartNexusOperationExecution(gomock.Any(), gomock.Any(), gomock.Any()).
		DoAndReturn(func(
			_ context.Context,
			request *workflowservice.StartNexusOperationExecutionRequest,
			_ ...grpc.CallOption,
		) (*workflowservice.StartNexusOperationExecutionResponse, error) {
			require.Equal(t, "standalone-endpoint:standalone-service:standalone-operation", string(request.Input.Metadata["ctx-signature"]))
			require.Empty(t, request.UserMetadata.GetSummary().Metadata["ctx-signature"])
			return &workflowservice.StartNexusOperationExecutionResponse{RunId: "standalone-run-id"}, nil
		})
	service.EXPECT().
		PollNexusOperationExecution(gomock.Any(), gomock.Any(), gomock.Any()).
		Return(&workflowservice.PollNexusOperationExecutionResponse{
			Outcome: &workflowservice.PollNexusOperationExecutionResponse_Result{
				Result: resultPayload,
			},
		}, nil)

	nexusClient, err := client.NewNexusClient(ClientNexusClientOptions{
		Endpoint: expectedContext.Endpoint,
		Service:  expectedContext.Service,
	})
	require.NoError(t, err)
	handle, err := nexusClient.ExecuteOperation(
		t.Context(),
		expectedContext.Operation,
		"standalone-input",
		ClientStartNexusOperationOptions{
			ID:      "standalone-operation-id",
			Summary: "standalone-summary",
		},
	)
	require.NoError(t, err)

	var result string
	require.NoError(t, handle.Get(t.Context(), &result))
	require.Equal(t, "standalone-result", result)
}

func TestStandaloneNexusSerializationContextFailure(t *testing.T) {
	service := workflowservicemock.NewMockWorkflowServiceClient(gomock.NewController(t))
	failureConverter := newNexusCapturingFailureConverter()
	client := NewServiceClient(service, nil, ClientOptions{FailureConverter: failureConverter})
	client.capabilities = &workflowservice.GetSystemInfoResponse_Capabilities{}

	expectedContext := converter.NexusSerializationContext{
		Endpoint:  "failure-endpoint",
		Service:   "failure-service",
		Operation: "failure-operation",
	}
	failure := GetDefaultFailureConverter().ErrorToFailure(
		NewApplicationError("operation failed", "FailureType", true, nil),
	)
	service.EXPECT().
		StartNexusOperationExecution(gomock.Any(), gomock.Any(), gomock.Any()).
		Return(&workflowservice.StartNexusOperationExecutionResponse{RunId: "failure-run-id"}, nil)
	service.EXPECT().
		PollNexusOperationExecution(gomock.Any(), gomock.Any(), gomock.Any()).
		Return(&workflowservice.PollNexusOperationExecutionResponse{
			Outcome: &workflowservice.PollNexusOperationExecutionResponse_Failure{
				Failure: failure,
			},
		}, nil)

	nexusClient, err := client.NewNexusClient(ClientNexusClientOptions{
		Endpoint: expectedContext.Endpoint,
		Service:  expectedContext.Service,
	})
	require.NoError(t, err)
	handle, err := nexusClient.ExecuteOperation(
		t.Context(),
		expectedContext.Operation,
		"input",
		ClientStartNexusOperationOptions{ID: "failure-operation-id"},
	)
	require.NoError(t, err)
	require.Error(t, handle.Get(t.Context(), nil))
	require.Equal(t, []nexusFailureConversion{{
		context:   expectedContext,
		direction: "decode",
	}}, failureConverter.captured())
}

func TestStandaloneNexusSerializationContextUseExisting(t *testing.T) {
	service := workflowservicemock.NewMockWorkflowServiceClient(gomock.NewController(t))
	dataConverter := converter.NewCodecDataConverter(
		converter.GetDefaultDataConverter(),
		&serCtxSigningCodec{},
	)
	client := NewServiceClient(service, nil, ClientOptions{DataConverter: dataConverter})
	client.capabilities = &workflowservice.GetSystemInfoResponse_Capabilities{}

	requestContext := converter.NexusSerializationContext{
		Endpoint:  "requested-endpoint",
		Service:   "requested-service",
		Operation: "requested-operation",
	}
	existingContext := converter.NexusSerializationContext{
		Endpoint:  "existing-endpoint",
		Service:   "existing-service",
		Operation: "existing-operation",
	}
	resultPayload, err := converter.WithDataConverterSerializationContext(
		dataConverter,
		existingContext,
	).ToPayload("existing-result")
	require.NoError(t, err)

	service.EXPECT().
		StartNexusOperationExecution(gomock.Any(), gomock.Any(), gomock.Any()).
		Return(&workflowservice.StartNexusOperationExecutionResponse{
			RunId:   "existing-run-id",
			Started: false,
		}, nil)
	service.EXPECT().
		PollNexusOperationExecution(gomock.Any(), gomock.Any(), gomock.Any()).
		Return(&workflowservice.PollNexusOperationExecutionResponse{
			PropagatedNexusSerializationContext: nexusSerializationContextToProto(existingContext),
			Outcome: &workflowservice.PollNexusOperationExecutionResponse_Result{
				Result: resultPayload,
			},
		}, nil)

	nexusClient, err := client.NewNexusClient(ClientNexusClientOptions{
		Endpoint: requestContext.Endpoint,
		Service:  requestContext.Service,
	})
	require.NoError(t, err)
	handle, err := nexusClient.ExecuteOperation(
		t.Context(),
		requestContext.Operation,
		"input",
		ClientStartNexusOperationOptions{
			ID:               "existing-operation-id",
			IDConflictPolicy: enumspb.NEXUS_OPERATION_ID_CONFLICT_POLICY_USE_EXISTING,
		},
	)
	require.NoError(t, err)

	var result string
	require.NoError(t, handle.Get(t.Context(), &result))
	require.Equal(t, "existing-result", result)
}

func TestStandaloneNexusSerializationContextDetachedHandle(t *testing.T) {
	service := workflowservicemock.NewMockWorkflowServiceClient(gomock.NewController(t))
	dataConverter := converter.NewCodecDataConverter(converter.GetDefaultDataConverter(), &serCtxSigningCodec{})
	client := NewServiceClient(service, nil, ClientOptions{DataConverter: dataConverter})
	client.capabilities = &workflowservice.GetSystemInfoResponse_Capabilities{}
	context := converter.NexusSerializationContext{Endpoint: "endpoint", Service: "service", Operation: "operation"}
	resultPayload, err := converter.WithDataConverterSerializationContext(dataConverter, context).ToPayload("result")
	require.NoError(t, err)
	service.EXPECT().PollNexusOperationExecution(gomock.Any(), gomock.Any(), gomock.Any()).
		Return(&workflowservice.PollNexusOperationExecutionResponse{
			PropagatedNexusSerializationContext: nexusSerializationContextToProto(context),
			Outcome: &workflowservice.PollNexusOperationExecutionResponse_Result{
				Result: resultPayload,
			},
		}, nil)

	handle := client.GetNexusOperationHandle(ClientGetNexusOperationHandleOptions{OperationID: "operation-id", RunID: "run-id"})
	var result string
	require.NoError(t, handle.Get(t.Context(), &result))
	require.Equal(t, "result", result)
}

func TestStandaloneNexusSerializationContextDetachedHandleFailure(t *testing.T) {
	service := workflowservicemock.NewMockWorkflowServiceClient(gomock.NewController(t))
	failureConverter := newNexusCapturingFailureConverter()
	client := NewServiceClient(service, nil, ClientOptions{FailureConverter: failureConverter})
	client.capabilities = &workflowservice.GetSystemInfoResponse_Capabilities{}
	context := converter.NexusSerializationContext{Endpoint: "endpoint", Service: "service", Operation: "operation"}
	failure := GetDefaultFailureConverter().ErrorToFailure(NewApplicationError("failed", "FailureType", true, nil))
	service.EXPECT().PollNexusOperationExecution(gomock.Any(), gomock.Any(), gomock.Any()).
		Return(&workflowservice.PollNexusOperationExecutionResponse{
			PropagatedNexusSerializationContext: nexusSerializationContextToProto(context),
			Outcome: &workflowservice.PollNexusOperationExecutionResponse_Failure{
				Failure: failure,
			},
		}, nil)

	handle := client.GetNexusOperationHandle(ClientGetNexusOperationHandleOptions{OperationID: "operation-id", RunID: "run-id"})
	require.Error(t, handle.Get(t.Context(), nil))
	require.Equal(t, []nexusFailureConversion{{context: context, direction: "decode"}}, failureConverter.captured())
}

func TestStandaloneNexusSerializationContextDescribeFailures(t *testing.T) {
	service := workflowservicemock.NewMockWorkflowServiceClient(gomock.NewController(t))
	failureConverter := newNexusCapturingFailureConverter()
	client := NewServiceClient(service, nil, ClientOptions{FailureConverter: failureConverter})
	client.capabilities = &workflowservice.GetSystemInfoResponse_Capabilities{}

	expectedContext := converter.NexusSerializationContext{
		Endpoint:  "describe-endpoint",
		Service:   "describe-service",
		Operation: "describe-operation",
	}
	failure := GetDefaultFailureConverter().ErrorToFailure(
		NewApplicationError("attempt failed", "AttemptFailureType", true, nil),
	)
	service.EXPECT().
		DescribeNexusOperationExecution(gomock.Any(), gomock.Any(), gomock.Any()).
		Return(&workflowservice.DescribeNexusOperationExecutionResponse{
			Info: &nexuspb.NexusOperationExecutionInfo{
				OperationId:        "describe-operation-id",
				RunId:              "describe-run-id",
				Endpoint:           expectedContext.Endpoint,
				Service:            expectedContext.Service,
				Operation:          expectedContext.Operation,
				LastAttemptFailure: failure,
				CancellationInfo: &nexuspb.NexusOperationExecutionCancellationInfo{
					LastAttemptFailure: failure,
				},
			},
		}, nil)

	handle := client.GetNexusOperationHandle(ClientGetNexusOperationHandleOptions{
		OperationID: "describe-operation-id",
		RunID:       "describe-run-id",
	})
	description, err := handle.Describe(t.Context(), ClientDescribeNexusOperationOptions{})
	require.NoError(t, err)
	require.Error(t, description.GetLastAttemptFailure())
	require.Error(t, description.CancellationInfo.GetLastAttemptFailure())
	require.Equal(t, []nexusFailureConversion{
		{context: expectedContext, direction: "decode"},
		{context: expectedContext, direction: "decode"},
	}, failureConverter.captured())
}

type nexusEventFailureConverter struct {
	err                 error
	failureToErrorCalls int
}

func (c *nexusEventFailureConverter) ErrorToFailure(error) *failurepb.Failure {
	return nil
}

func (c *nexusEventFailureConverter) FailureToError(*failurepb.Failure) error {
	c.failureToErrorCalls++
	return c.err
}

func TestNexusOperationFailureEventsUseScheduledFailureConverter(t *testing.T) {
	tests := []struct {
		name          string
		cancelRequest bool
		event         func(int64, *failurepb.Failure) *historypb.HistoryEvent
	}{
		{
			name: "failed",
			event: func(scheduledEventID int64, failure *failurepb.Failure) *historypb.HistoryEvent {
				return &historypb.HistoryEvent{
					EventType: enumspb.EVENT_TYPE_NEXUS_OPERATION_FAILED,
					Attributes: &historypb.HistoryEvent_NexusOperationFailedEventAttributes{
						NexusOperationFailedEventAttributes: &historypb.NexusOperationFailedEventAttributes{
							ScheduledEventId: scheduledEventID,
							Failure:          failure,
						},
					},
				}
			},
		},
		{
			name: "canceled",
			event: func(scheduledEventID int64, failure *failurepb.Failure) *historypb.HistoryEvent {
				return &historypb.HistoryEvent{
					EventType: enumspb.EVENT_TYPE_NEXUS_OPERATION_CANCELED,
					Attributes: &historypb.HistoryEvent_NexusOperationCanceledEventAttributes{
						NexusOperationCanceledEventAttributes: &historypb.NexusOperationCanceledEventAttributes{
							ScheduledEventId: scheduledEventID,
							Failure:          failure,
						},
					},
				}
			},
		},
		{
			name: "timed out",
			event: func(scheduledEventID int64, failure *failurepb.Failure) *historypb.HistoryEvent {
				return &historypb.HistoryEvent{
					EventType: enumspb.EVENT_TYPE_NEXUS_OPERATION_TIMED_OUT,
					Attributes: &historypb.HistoryEvent_NexusOperationTimedOutEventAttributes{
						NexusOperationTimedOutEventAttributes: &historypb.NexusOperationTimedOutEventAttributes{
							ScheduledEventId: scheduledEventID,
							Failure:          failure,
						},
					},
				}
			},
		},
		{
			name:          "cancel request failed",
			cancelRequest: true,
			event: func(scheduledEventID int64, failure *failurepb.Failure) *historypb.HistoryEvent {
				return &historypb.HistoryEvent{
					EventType: enumspb.EVENT_TYPE_NEXUS_OPERATION_CANCEL_REQUEST_FAILED,
					Attributes: &historypb.HistoryEvent_NexusOperationCancelRequestFailedEventAttributes{
						NexusOperationCancelRequestFailedEventAttributes: &historypb.NexusOperationCancelRequestFailedEventAttributes{
							ScheduledEventId: scheduledEventID,
							Failure:          failure,
						},
					},
				}
			},
		},
	}

	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			commandsHelper := newCommandsHelper()
			commandsHelper.setCurrentWorkflowTaskStartedEventID(1)
			selectedErr := errors.New("selected Nexus failure converter")
			selectedConverter := &nexusEventFailureConverter{err: selectedErr}
			fallbackConverter := &nexusEventFailureConverter{err: errors.New("fallback failure converter")}
			env := &workflowEnvironmentImpl{
				commandsHelper:   commandsHelper,
				dataConverter:    converter.GetDefaultDataConverter(),
				failureConverter: fallbackConverter,
				logger:           ilog.NewNopLogger(),
			}

			var callbackErr error
			seq := env.ExecuteNexusOperation(ExecuteNexusOperationParams{
				client:           NewNexusClient("endpoint", "service"),
				operation:        "operation",
				options:          NexusOperationOptions{CancellationType: NexusOperationCancellationTypeWaitRequested},
				failureConverter: selectedConverter,
			}, func(_ *commonpb.Payload, err error) {
				callbackErr = err
			}, nil)

			commandsHelper.getCommands(true)
			const scheduledEventID = 10
			commandsHelper.handleNexusOperationScheduled(&historypb.HistoryEvent{
				EventId:   scheduledEventID,
				EventType: enumspb.EVENT_TYPE_NEXUS_OPERATION_SCHEDULED,
			})
			weh := &workflowExecutionEventHandlerImpl{workflowEnvironmentImpl: env}
			if test.cancelRequest {
				env.RequestCancelNexusOperation(seq)
				commandsHelper.getCommands(true)
				require.NoError(t, weh.handleNexusOperationCancelRequested(&historypb.HistoryEvent{
					EventType: enumspb.EVENT_TYPE_NEXUS_OPERATION_CANCEL_REQUESTED,
					Attributes: &historypb.HistoryEvent_NexusOperationCancelRequestedEventAttributes{
						NexusOperationCancelRequestedEventAttributes: &historypb.NexusOperationCancelRequestedEventAttributes{
							ScheduledEventId: scheduledEventID,
						},
					},
				}))
				require.NoError(t, weh.handleNexusOperationCancelRequestDelivered(
					test.event(scheduledEventID, &failurepb.Failure{Message: "failure"}),
				))
			} else {
				require.NoError(t, weh.handleNexusOperationCompleted(
					test.event(scheduledEventID, &failurepb.Failure{Message: "failure"}),
				))
			}

			require.ErrorIs(t, callbackErr, selectedErr)
			require.Equal(t, 1, selectedConverter.failureToErrorCalls)
			require.Zero(t, fallbackConverter.failureToErrorCalls)
		})
	}
}

func TestNexusWorkerCallbackNotificationCompletionSource(t *testing.T) {
	dc := converter.GetDefaultDataConverter()
	valid := &notificationservice.CompletionSource{Kind: &notificationservice.CompletionSource_Nexus{
		Nexus: &notificationservice.NexusCompletionSource{Endpoint: "endpoint", Service: "service", Operation: "operation"},
	}}
	for _, tc := range []struct {
		name      string
		source    *notificationservice.CompletionSource
		wantError string
	}{
		{"source aware without descriptor", nil, "requires the original Nexus endpoint"},
		{"source aware with incomplete descriptor", &notificationservice.CompletionSource{Kind: &notificationservice.CompletionSource_Nexus{
			Nexus: &notificationservice.NexusCompletionSource{Endpoint: "endpoint"},
		}}, "requires the original Nexus endpoint"},
		{"source aware with descriptor", valid, ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			got, err := callbackNotificationContext(dc, dc, &notificationservice.OnCompleteRequest{
				Source: tc.source,
			})
			if tc.wantError != "" {
				require.ErrorContains(t, err, tc.wantError)
				return
			}
			require.NoError(t, err)
			require.Equal(t, dc, got.DataConverter)
			require.Equal(t, dc, got.DecodeContexts[callbackSourceOperationContext])
			require.Equal(t, dc, got.DecodeContexts[callbackReceivingOperationContext])
		})
	}
}

// The payload visitor runs before NexGen deserializes the callback. Both stages
// must use the same role mapping or an offloaded outcome may be unreadable.
func TestNexusWorkerCallbackReferenceDecodeContexts(t *testing.T) {
	source := converter.NexusSerializationContext{Endpoint: "export", Service: "reports", Operation: "start"}
	receiving := converter.NexusSerializationContext{Service: "notify", Operation: "onComplete"}
	for _, failed := range []bool{false, true} {
		name := "success"
		if failed {
			name = "failure"
		}
		t.Run(name, func(t *testing.T) {
			var decoded []converter.SerializationContext
			codec := contextRecordingCodec{decoded: &decoded}
			dc := converter.NewCodecDataConverter(converter.GetDefaultDataConverter(), codec)
			notification := &notificationservice.OnCompleteRequest{
				Source: &notificationservice.CompletionSource{
					Kind: &notificationservice.CompletionSource_Nexus{
						Nexus: &notificationservice.NexusCompletionSource{
							Endpoint: source.Endpoint, Service: source.Service, Operation: source.Operation,
						},
					},
				},
				SourceContext: encodedReference(t, codec),
				Result:        &notificationservice.OnCompleteRequest_Success{Success: encodedReference(t, codec)},
			}
			if failed {
				notification.Result = &notificationservice.OnCompleteRequest_Failure{
					Failure: &failurepb.Failure{Cause: &failurepb.Failure{
						EncodedAttributes: encodedReference(t, codec),
					}},
				}
			}
			data, err := proto.Marshal(notification)
			require.NoError(t, err)
			payload := &commonpb.Payload{
				Metadata: map[string][]byte{
					proxy.SystemPayloadMetadataKey: []byte("true"),
					converter.MetadataEncoding:     []byte("binary/protobuf"),
					converter.MetadataMessageType:  []byte(notification.ProtoReflect().Descriptor().FullName()),
				},
				Data: data,
			}
			visitor := &nexusCallbackReferenceVisitor{
				compositePayloadVisitor: &compositePayloadVisitor{visitors: []PayloadVisitor{
					extstore.NewReferenceOnlyDecodingVisitor(newReferenceCodecProvider(dc)),
				}},
				receiving: receiving,
			}

			poll := &workflowservice.PollNexusTaskQueueResponse{
				Request: &nexuspb.Request{
					Variant: &nexuspb.Request_StartOperation{StartOperation: &nexuspb.StartOperationRequest{Payload: payload}},
				},
			}
			require.NoError(t, visitProtoPayloads(t.Context(), visitor, poll, 0))
			require.Equal(t, []converter.SerializationContext{receiving, source}, decoded)
		})
	}
}
