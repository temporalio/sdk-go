package internal

import (
	"context"
	"errors"
	"strings"
	"testing"

	"github.com/golang/mock/gomock"
	"github.com/nexus-rpc/sdk-go/nexus"
	"github.com/stretchr/testify/require"
	commonpb "go.temporal.io/api/common/v1"
	enumspb "go.temporal.io/api/enums/v1"
	nexuspb "go.temporal.io/api/nexus/v1"
	"go.temporal.io/api/proxy"
	"go.temporal.io/api/workflowservice/v1"
	"go.temporal.io/api/workflowservicemock/v1"
	"google.golang.org/grpc"
	"google.golang.org/protobuf/proto"
	"google.golang.org/protobuf/types/known/timestamppb"

	"go.temporal.io/sdk/converter"
	commonconverter "go.temporal.io/sdk/internal/common/converter"
	"go.temporal.io/sdk/internal/common/metrics"
	"go.temporal.io/sdk/internal/extstore"
	ilog "go.temporal.io/sdk/internal/log"
)

func TestNexusTaskHandlerSystemPayloadSerializationContext(t *testing.T) {
	nexusContext := converter.NexusSerializationContext{
		Endpoint:  "endpoint",
		Service:   "service",
		Operation: "operation",
	}
	dc := converter.NewCodecDataConverter(
		converter.GetDefaultDataConverter(),
		&serCtxSigningCodec{},
		newSystemEnvelopeRejectingCodec(),
	)
	boundDC := converter.WithDataConverterSerializationContext(dc, nexusContext)
	payload, err := commonconverter.WithDataConverterSystemNexusContext(systemNexusDataConverter, boundDC).
		ToPayload(systemNexusModel{Value: "input"})
	require.NoError(t, err)

	operation := nexus.NewSyncOperation(
		nexusContext.Operation,
		func(_ context.Context, input systemNexusModel, _ nexus.StartOperationOptions) (string, error) {
			return input.Value, nil
		},
	)
	service := nexus.NewService(nexusContext.Service)
	require.NoError(t, service.Register(operation))
	reg := nexus.NewServiceRegistry()
	require.NoError(t, reg.Register(service))
	reg.Use(nexusMiddleware(nil, nil))
	handler, err := reg.NewHandler()
	require.NoError(t, err)
	taskHandler := newNexusTaskHandler(
		handler,
		"identity",
		"namespace",
		"task-queue",
		nil,
		dc,
		GetDefaultFailureConverter(),
		ilog.NewNopLogger(),
		metrics.NopHandler,
		newRegistry(),
	)

	completed, failed, err := taskHandler.Execute(&workflowservice.PollNexusTaskQueueResponse{
		TaskToken: []byte("token"),
		Request: &nexuspb.Request{
			Endpoint: nexusContext.Endpoint,
			Variant: &nexuspb.Request_StartOperation{
				StartOperation: &nexuspb.StartOperationRequest{
					Service:   nexusContext.Service,
					Operation: nexusContext.Operation,
					Payload:   payload,
				},
			},
		},
	})
	require.NoError(t, err)
	require.Nil(t, failed)
	require.NotNil(t, completed)
	output := completed.GetResponse().GetStartOperation().GetSyncSuccess().GetPayload()
	require.NotNil(t, output)
	require.NotContains(t, output.Metadata, proxy.SystemPayloadMetadataKey)
	var result string
	require.NoError(t, boundDC.FromPayload(output, &result))
	require.Equal(t, "input", result)
}

func TestNexusPollerInvalidSystemPayload(t *testing.T) {
	const knownType = "temporal.api.common.v1.Payload"
	expectedContext := converter.NexusSerializationContext{
		Service:   "service",
		Operation: "operation",
	}
	for _, test := range []struct {
		name          string
		messageType   string
		encoding      string
		data          []byte
		visitErr      error
		errorType     nexus.HandlerErrorType
		retryBehavior nexus.HandlerErrorRetryBehavior
		message       string
		// legacyMessage is a substring of the failure message in the legacy HandlerError response.
		legacyMessage string
	}{
		{
			name:          "unknown type",
			messageType:   "temporal.api.workflowservice.v1.UnknownRequest",
			encoding:      converter.MetadataEncodingProto,
			errorType:     nexus.HandlerErrorTypeInternal,
			retryBehavior: nexus.HandlerErrorRetryBehaviorRetryable,
			message:       `unrecognized system Nexus envelope message type "temporal.api.workflowservice.v1.UnknownRequest"`,
			legacyMessage: `unknown message type "temporal.api.workflowservice.v1.UnknownRequest"`,
		},
		{
			name:          "missing type",
			encoding:      converter.MetadataEncodingProto,
			errorType:     nexus.HandlerErrorTypeBadRequest,
			retryBehavior: nexus.HandlerErrorRetryBehaviorUnspecified,
			message:       "invalid system Nexus operation input",
			legacyMessage: "missing the messageType metadata",
		},
		{
			name:          "invalid type",
			messageType:   "this isn't a valid message type",
			encoding:      converter.MetadataEncodingProto,
			errorType:     nexus.HandlerErrorTypeBadRequest,
			retryBehavior: nexus.HandlerErrorRetryBehaviorUnspecified,
			message:       "invalid system Nexus operation input",
			legacyMessage: "invalid message type",
		},
		{
			name:          "invalid encoding",
			messageType:   knownType,
			encoding:      converter.MetadataEncodingJSON,
			errorType:     nexus.HandlerErrorTypeBadRequest,
			retryBehavior: nexus.HandlerErrorRetryBehaviorUnspecified,
			message:       "invalid system Nexus operation input",
			legacyMessage: "must be encoded as binary/protobuf",
		},
		{
			name:          "malformed protobuf",
			messageType:   knownType,
			encoding:      converter.MetadataEncodingProto,
			data:          []byte{0xff},
			errorType:     nexus.HandlerErrorTypeBadRequest,
			retryBehavior: nexus.HandlerErrorRetryBehaviorUnspecified,
			message:       "invalid system Nexus operation input",
			legacyMessage: "failed to unmarshal system payload",
		},
		{
			// A storage failure inside a valid envelope must not be reported as an invalid envelope.
			name:          "nested storage failure",
			messageType:   "temporal.api.workflowservice.v1.SignalWithStartWorkflowExecutionRequest",
			encoding:      converter.MetadataEncodingProto,
			visitErr:      errors.New("driver unavailable"),
			errorType:     nexus.HandlerErrorTypeInternal,
			retryBehavior: nexus.HandlerErrorRetryBehaviorUnspecified,
			message:       `failed to retrieve Nexus operation input from external storage: storage driver "blocking-retrieve" retrieve failed: driver unavailable`,
		},
	} {
		t.Run(test.name, func(t *testing.T) {
			rpc := workflowservicemock.NewMockWorkflowServiceClient(gomock.NewController(t))
			failureConverter := newNexusCapturingFailureConverter()
			dc := converter.NewCodecDataConverter(converter.GetDefaultDataConverter(), nexusInputCodec{
				decode: func([]*commonpb.Payload) ([]*commonpb.Payload, error) {
					t.Fatal("invalid system envelope must not reach the codec")
					return nil, nil
				},
			})
			logger := ilog.NewMemoryLogger()
			metricsHandler := metrics.NewCapturingHandler()
			heartbeatMetrics := newHeartbeatMetricsHandler(metricsHandler)
			handler := newNexusTaskHandler(
				nil, // Invalid envelopes must be rejected before operation dispatch.
				"identity",
				"namespace",
				"task-queue",
				&WorkflowClient{workflowService: rpc},
				dc,
				failureConverter,
				logger,
				heartbeatMetrics,
				newRegistry(),
			)
			poller := &nexusTaskPoller{
				basePoller:          basePoller{metricsHandler: metrics.NopHandler},
				taskHandler:         handler,
				taskResponseContext: t.Context(),
			}
			if test.visitErr != nil {
				params, err := extstore.ExternalStorageToParams(converter.ExternalStorage{
					Drivers:              []converter.StorageDriver{&blockingRetrieveDriver{retrieveErr: test.visitErr}},
					PayloadSizeThreshold: 1,
				})
				require.NoError(t, err)
				// A plain reference goes straight to retrieval without the codec.
				ref, err := visitPayload(t.Context(), extstore.NewExternalStorageVisitor(params.WithoutEncodedReferenceWrites()), &commonpb.Payload{Data: []byte("stored")})
				require.NoError(t, err)
				poller.storageParams = params
				test.data = mustMarshalSignalWithStartInput(t, ref)
			}
			for _, temporalFailureResponses := range []bool{false, true} {
				task := &workflowservice.PollNexusTaskQueueResponse{
					TaskToken:     []byte("token"),
					PollerGroupId: "poller-group",
					Request: &nexuspb.Request{
						ScheduledTime: timestamppb.Now(),
						Capabilities: &nexuspb.Request_Capabilities{
							TemporalFailureResponses: temporalFailureResponses,
						},
						Variant: &nexuspb.Request_StartOperation{
							StartOperation: &nexuspb.StartOperationRequest{
								Service:   expectedContext.Service,
								Operation: expectedContext.Operation,
								Payload: &commonpb.Payload{
									Metadata: map[string][]byte{
										proxy.SystemPayloadMetadataKey: []byte("true"),
										converter.MetadataEncoding:     []byte(test.encoding),
										converter.MetadataMessageType:  []byte(test.messageType),
									},
									Data: test.data,
								},
							},
						},
					},
				}
				rpc.EXPECT().RespondNexusTaskFailed(gomock.Any(), gomock.Any(), gomock.Any()).
					DoAndReturn(func(_ context.Context, req *workflowservice.RespondNexusTaskFailedRequest, _ ...grpc.CallOption) (*workflowservice.RespondNexusTaskFailedResponse, error) {
						require.Equal(t, task.TaskToken, req.TaskToken)
						require.Equal(t, task.PollerGroupId, req.PollerGroupId)
						if temporalFailureResponses {
							var handlerErr *nexus.HandlerError
							require.ErrorAs(t, GetDefaultFailureConverter().FailureToError(req.Failure), &handlerErr)
							require.Equal(t, test.errorType, handlerErr.Type)
							require.Equal(t, test.retryBehavior, handlerErr.RetryBehavior)
							require.Equal(t, test.message, handlerErr.Message)
						} else {
							//lint:ignore SA1019 verify errors remain actionable on older servers
							handlerErr := req.GetError()
							require.Equal(t, string(test.errorType), handlerErr.GetErrorType())
							require.Equal(t, test.retryBehavior == nexus.HandlerErrorRetryBehaviorRetryable,
								handlerErr.GetRetryBehavior() == enumspb.NEXUS_HANDLER_ERROR_RETRY_BEHAVIOR_RETRYABLE)
							require.Contains(t, handlerErr.GetFailure().GetMessage(), test.legacyMessage)
						}
						return &workflowservice.RespondNexusTaskFailedResponse{}, nil
					})
				require.NoError(t, poller.ProcessTask(&nexusTask{task: task}))
			}
			warning := "Invalid system Nexus operation input"
			if test.visitErr != nil {
				warning = "Failed to retrieve Nexus operation input from external storage"
			}
			warnings := nexusWarningLines(logger)
			require.Len(t, warnings, 2)
			for _, line := range warnings {
				require.Contains(t, line, warning)
			}
			require.Equal(t,
				map[string]int64{"handler_error_" + string(test.errorType): 2},
				nexusTaskFailureCounts(t, metricsHandler, expectedContext),
			)
			require.Equal(t, int64(2), heartbeatMetrics.get(metrics.NexusTaskExecutionLatency))
			require.Equal(t, int64(2), heartbeatMetrics.get(metrics.NexusTaskExecutionFailedCounter))
			conversion := nexusFailureConversion{context: expectedContext, direction: "encode"}
			require.Equal(t, []nexusFailureConversion{conversion, conversion}, failureConverter.captured())
		})
	}
}

func TestNexusPollerOutboundStorageFailure(t *testing.T) {
	expectedContext := converter.NexusSerializationContext{
		Endpoint:  "endpoint",
		Service:   "service",
		Operation: "operation",
	}
	for _, test := range []struct {
		name string
		// opErr is returned by the operation. Its details give the failure a payload to offload.
		opErr   error
		message string
		warning string
		// conversions counts failure conversions: the storage failure, plus opErr when set.
		conversions int
	}{
		{
			name:        "result",
			message:     "failed to store Nexus operation result in external storage: driver unavailable",
			warning:     "Failed to store Nexus operation result in external storage",
			conversions: 1,
		},
		{
			name: "failure",
			opErr: &nexus.HandlerError{
				Type:  nexus.HandlerErrorTypeBadRequest,
				Cause: NewApplicationError("operation failed", "", false, nil, "details"),
			},
			message:     "failed to store Nexus operation failure in external storage: driver unavailable",
			warning:     "Failed to store Nexus operation failure in external storage",
			conversions: 2,
		},
	} {
		t.Run(test.name, func(t *testing.T) {
			operation := nexus.NewSyncOperation(
				expectedContext.Operation,
				func(_ context.Context, input string, _ nexus.StartOperationOptions) (string, error) {
					return input, test.opErr
				},
			)
			service := nexus.NewService(expectedContext.Service)
			require.NoError(t, service.Register(operation))
			reg := nexus.NewServiceRegistry()
			require.NoError(t, reg.Register(service))
			reg.Use(nexusMiddleware(nil, nil))
			nexusHandler, err := reg.NewHandler()
			require.NoError(t, err)

			rpc := workflowservicemock.NewMockWorkflowServiceClient(gomock.NewController(t))
			failureConverter := newNexusCapturingFailureConverter()
			logger := ilog.NewMemoryLogger()
			metricsHandler := metrics.NewCapturingHandler()
			heartbeatMetrics := newHeartbeatMetricsHandler(metricsHandler)
			handler := newNexusTaskHandler(
				nexusHandler,
				"identity",
				"namespace",
				"task-queue",
				&WorkflowClient{workflowService: rpc},
				converter.GetDefaultDataConverter(),
				failureConverter,
				logger,
				heartbeatMetrics,
				newRegistry(),
			)
			poller := &nexusTaskPoller{
				basePoller:          basePoller{metricsHandler: metrics.NopHandler},
				taskHandler:         handler,
				taskResponseContext: t.Context(),
				outboundPayloadVisitor: visitorFunc(func(*proxy.VisitPayloadsContext, []*commonpb.Payload) ([]*commonpb.Payload, error) {
					return nil, errors.New("driver unavailable")
				}),
			}
			input, err := converter.GetDefaultDataConverter().ToPayload("input")
			require.NoError(t, err)
			task := &workflowservice.PollNexusTaskQueueResponse{
				TaskToken: []byte("token"),
				Request: &nexuspb.Request{
					Endpoint:      expectedContext.Endpoint,
					ScheduledTime: timestamppb.Now(),
					Capabilities:  &nexuspb.Request_Capabilities{TemporalFailureResponses: true},
					Variant: &nexuspb.Request_StartOperation{
						StartOperation: &nexuspb.StartOperationRequest{
							Service:   expectedContext.Service,
							Operation: expectedContext.Operation,
							Payload:   input,
						},
					},
				},
			}
			rpc.EXPECT().RespondNexusTaskFailed(gomock.Any(), gomock.Any(), gomock.Any()).
				DoAndReturn(func(_ context.Context, req *workflowservice.RespondNexusTaskFailedRequest, _ ...grpc.CallOption) (*workflowservice.RespondNexusTaskFailedResponse, error) {
					var handlerErr *nexus.HandlerError
					require.ErrorAs(t, GetDefaultFailureConverter().FailureToError(req.Failure), &handlerErr)
					require.Equal(t, nexus.HandlerErrorTypeInternal, handlerErr.Type)
					require.Equal(t, test.message, handlerErr.Message)
					return &workflowservice.RespondNexusTaskFailedResponse{}, nil
				})
			require.NoError(t, poller.ProcessTask(&nexusTask{task: task}))

			warnings := nexusWarningLines(logger)
			require.Len(t, warnings, 1)
			require.Contains(t, warnings[0], test.warning)
			// The storage failure replaces the failure from opErr, so the task is counted once.
			require.Equal(t,
				map[string]int64{"handler_error_INTERNAL": 1},
				nexusTaskFailureCounts(t, metricsHandler, expectedContext),
			)
			require.Equal(t, int64(1), heartbeatMetrics.get(metrics.NexusTaskExecutionLatency))
			require.Equal(t, int64(1), heartbeatMetrics.get(metrics.NexusTaskExecutionFailedCounter))
			conversion := nexusFailureConversion{context: expectedContext, direction: "encode"}
			expected := make([]nexusFailureConversion, test.conversions)
			for i := range expected {
				expected[i] = conversion
			}
			require.Equal(t, expected, failureConverter.captured())
		})
	}
}

func TestNexusPollerStoresResponseDuringWorkerShutdown(t *testing.T) {
	type contextKey struct{}
	for _, test := range []struct {
		name  string
		opErr error
	}{
		{name: "result"},
		{name: "failure", opErr: &nexus.HandlerError{
			Type:  nexus.HandlerErrorTypeBadRequest,
			Cause: NewApplicationError("operation failed", "", false, nil, "details"),
		}},
	} {
		t.Run(test.name, func(t *testing.T) {
			callerCtx := context.WithValue(t.Context(), contextKey{}, "caller")
			backgroundCtx, shutdown := context.WithCancelCause(callerCtx)
			defer shutdown(nil)

			service := nexus.NewService("service")
			require.NoError(t, service.Register(nexus.NewSyncOperation(
				"operation",
				func(context.Context, string, nexus.StartOperationOptions) (string, error) {
					shutdown(ErrWorkerShutdown)
					return "result", test.opErr
				},
			)))
			reg := nexus.NewServiceRegistry()
			require.NoError(t, reg.Register(service))
			reg.Use(nexusMiddleware(nil, nil))
			nexusHandler, err := reg.NewHandler()
			require.NoError(t, err)

			rpc := workflowservicemock.NewMockWorkflowServiceClient(gomock.NewController(t))
			handler := newNexusTaskHandler(nexusHandler, "identity", "namespace", "task-queue",
				&WorkflowClient{workflowService: rpc}, converter.GetDefaultDataConverter(),
				GetDefaultFailureConverter(), ilog.NewNopLogger(), metrics.NopHandler, newRegistry())
			stored := false
			poller := newNexusTaskPoller(handler, rpc, workerExecutionParameters{
				MetricsHandler:      metrics.NopHandler,
				Logger:              ilog.NewNopLogger(),
				BackgroundContext:   backgroundCtx,
				taskResponseContext: callerCtx,
				outboundPayloadVisitor: visitorFunc(func(ctx *proxy.VisitPayloadsContext, payloads []*commonpb.Payload) ([]*commonpb.Payload, error) {
					stored = true
					require.Equal(t, "caller", ctx.Value(contextKey{}))
					return payloads, ctx.Err()
				}),
			}, nil)

			if test.opErr == nil {
				rpc.EXPECT().RespondNexusTaskCompleted(gomock.Any(), gomock.Any(), gomock.Any()).
					Return(&workflowservice.RespondNexusTaskCompletedResponse{}, nil)
			} else {
				rpc.EXPECT().RespondNexusTaskFailed(gomock.Any(), gomock.Any(), gomock.Any()).
					DoAndReturn(func(_ context.Context, req *workflowservice.RespondNexusTaskFailedRequest, _ ...grpc.CallOption) (*workflowservice.RespondNexusTaskFailedResponse, error) {
						var handlerErr *nexus.HandlerError
						require.ErrorAs(t, GetDefaultFailureConverter().FailureToError(req.Failure), &handlerErr)
						require.Equal(t, nexus.HandlerErrorTypeBadRequest, handlerErr.Type)
						return &workflowservice.RespondNexusTaskFailedResponse{}, nil
					})
			}
			input, err := converter.GetDefaultDataConverter().ToPayload("input")
			require.NoError(t, err)
			require.NoError(t, poller.ProcessTask(&nexusTask{task: &workflowservice.PollNexusTaskQueueResponse{
				TaskToken: []byte("token"),
				Request: &nexuspb.Request{
					Endpoint:      "endpoint",
					ScheduledTime: timestamppb.Now(),
					Capabilities:  &nexuspb.Request_Capabilities{TemporalFailureResponses: true},
					Variant: &nexuspb.Request_StartOperation{StartOperation: &nexuspb.StartOperationRequest{
						Service: "service", Operation: "operation", Payload: input,
					}},
				},
			}}))
			require.ErrorIs(t, context.Cause(backgroundCtx), ErrWorkerShutdown)
			require.True(t, stored)
		})
	}
}

func nexusWarningLines(logger *ilog.MemoryLogger) []string {
	var warnings []string
	for _, line := range logger.Lines() {
		if strings.HasPrefix(line, "WARN") {
			warnings = append(warnings, line)
		}
	}
	return warnings
}

// nexusTaskFailureCounts returns NexusTaskExecutionFailedCounter values by failure reason. It requires every counter to
// carry the operation's tags.
func nexusTaskFailureCounts(
	t *testing.T,
	handler *metrics.CapturingHandler,
	nexusContext converter.NexusSerializationContext,
) map[string]int64 {
	t.Helper()
	counts := map[string]int64{}
	for _, counter := range handler.Counters() {
		if counter.Name != metrics.NexusTaskExecutionFailedCounter {
			continue
		}
		require.Equal(t, nexusContext.Service, counter.Tags[metrics.NexusServiceTagName])
		require.Equal(t, nexusContext.Operation, counter.Tags[metrics.NexusOperationTagName])
		require.Equal(t, "task-queue", counter.Tags[metrics.TaskQueueTagName])
		counts[counter.Tags[metrics.FailureReasonTagName]] += counter.Value()
	}
	return counts
}

func mustMarshalSignalWithStartInput(t *testing.T, input *commonpb.Payload) []byte {
	t.Helper()
	data, err := proto.Marshal(&workflowservice.SignalWithStartWorkflowExecutionRequest{
		Input: &commonpb.Payloads{Payloads: []*commonpb.Payload{input}},
	})
	require.NoError(t, err)
	return data
}
