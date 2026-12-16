package internal

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"net/url"
	"reflect"
	"runtime/debug"
	"slices"
	"sync/atomic"
	"time"

	"github.com/google/uuid"
	"github.com/nexus-rpc/sdk-go/nexus"
	"go.temporal.io/api/common/v1"
	enumspb "go.temporal.io/api/enums/v1"
	failurepb "go.temporal.io/api/failure/v1"
	nexuspb "go.temporal.io/api/nexus/v1"
	"go.temporal.io/api/notificationservice/v1"
	"go.temporal.io/api/proxy"
	apinexus "go.temporal.io/api/temporalnexus"
	"go.temporal.io/api/workflowservice/v1"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
	"google.golang.org/protobuf/encoding/protojson"
	"google.golang.org/protobuf/reflect/protoreflect"

	"go.temporal.io/sdk/converter"
	commonconverter "go.temporal.io/sdk/internal/common/converter"
	"go.temporal.io/sdk/internal/common/metrics"
	"go.temporal.io/sdk/log"
)

// errNexusTaskTimeout is returned when the Nexus task handler times out.
// It is used instead of context.DeadlineExceeded to allow the poller to differentiate between Nexus task handler
// timeout and other errors.
var errNexusTaskTimeout = errors.New("nexus task timeout")

// debugDisableTemporalFailureResponses is an internal debug switch to force the SDK
// to treat GetTemporalFailureResponses() as always returning false.
// This is only intended for testing purposes.
var debugDisableTemporalFailureResponses atomic.Bool

// SetDebugDisableTemporalFailureResponses sets the internal debug flag to disable
// temporal failure response support. This forces the SDK to use legacy error handling.
// This is only intended for testing purposes.
func SetDebugDisableTemporalFailureResponses(disable bool) {
	debugDisableTemporalFailureResponses.Store(disable)
}

// getEffectiveTemporalFailureResponses returns the effective value of the
// TemporalFailureResponses capability, taking into account any debug overrides.
func getEffectiveTemporalFailureResponses(serverValue bool) bool {
	if debugDisableTemporalFailureResponses.Load() {
		return false
	}
	return serverValue
}

type nexusTaskHandler struct {
	nexusHandler          nexus.Handler
	identity              string
	namespace             string
	taskQueueName         string
	client                Client
	dataConverter         converter.DataConverter
	failureConverter      converter.FailureConverter
	logger                log.Logger
	metricsHandler        metrics.Handler
	registry              *registry
	sourceAwareOperations []NexusCompletionSourceOperation
}

func newNexusTaskHandler(
	nexusHandler nexus.Handler,
	identity string,
	namespace string,
	taskQueueName string,
	client Client,
	dataConverter converter.DataConverter,
	failureConverter converter.FailureConverter,
	logger log.Logger,
	metricsHandler metrics.Handler,
	registry *registry,
) *nexusTaskHandler {
	return &nexusTaskHandler{
		nexusHandler:     nexusHandler,
		logger:           logger,
		dataConverter:    dataConverter,
		failureConverter: failureConverter,
		identity:         identity,
		namespace:        namespace,
		taskQueueName:    taskQueueName,
		client:           client,
		metricsHandler:   metricsHandler,
		registry:         registry,
	}
}

func (h *nexusTaskHandler) Execute(task *workflowservice.PollNexusTaskQueueResponse) (*workflowservice.RespondNexusTaskCompletedRequest, *workflowservice.RespondNexusTaskFailedRequest, error) {
	failureReasonSupport := getEffectiveTemporalFailureResponses(task.GetRequest().GetCapabilities().GetTemporalFailureResponses())
	nctx, handlerErr := h.newNexusOperationContext(task)
	if handlerErr != nil {
		failureRequest, err := h.fillInFailure(
			task,
			handlerErr,
			failureReasonSupport,
			h.failureConverter,
		)
		if err != nil {
			return nil, nil, err
		}
		return nil, failureRequest, nil
	}
	failureConverter := converter.WithFailureConverterSerializationContext(
		h.failureConverter,
		nctx.nexusSerializationContext,
	)
	res, handlerErr, err := h.execute(nctx, task)
	if err != nil {
		return nil, nil, err
	}
	if handlerErr != nil {
		failureRequest, err := h.fillInFailure(
			task,
			handlerErr,
			failureReasonSupport,
			failureConverter,
		)
		if err != nil {
			return nil, nil, err
		}
		return nil, failureRequest, nil
	}
	completedRequest, err := h.fillInCompletion(task, res, failureReasonSupport)
	if err != nil {
		return nil, nil, err
	}
	return completedRequest, nil, nil
}

func (h *nexusTaskHandler) ExecuteContext(nctx *NexusOperationContext, task *workflowservice.PollNexusTaskQueueResponse) (*workflowservice.RespondNexusTaskCompletedRequest, *workflowservice.RespondNexusTaskFailedRequest, error) {
	failureReasonSupport := getEffectiveTemporalFailureResponses(task.GetRequest().GetCapabilities().GetTemporalFailureResponses())
	failureConverter := converter.WithFailureConverterSerializationContext(
		h.failureConverter,
		nctx.nexusSerializationContext,
	)
	res, handlerErr, err := h.execute(nctx, task)
	if err != nil {
		return nil, nil, err
	}
	if handlerErr != nil {
		failureRequest, err := h.fillInFailure(
			task,
			handlerErr,
			failureReasonSupport,
			failureConverter,
		)
		if err != nil {
			return nil, nil, err
		}
		return nil, failureRequest, nil
	}
	completedRequest, err := h.fillInCompletion(task, res, failureReasonSupport)
	if err != nil {
		return nil, nil, err
	}
	return completedRequest, nil, nil
}

func (h *nexusTaskHandler) execute(nctx *NexusOperationContext, task *workflowservice.PollNexusTaskQueueResponse) (*nexuspb.Response, *nexus.HandlerError, error) {
	header := nexus.Header(task.GetRequest().GetHeader())
	if header == nil {
		header = nexus.Header{}
	}

	ctx, cancel, handlerErr := h.goContextForTask(nctx, header)
	if handlerErr != nil {
		return nil, handlerErr, nil
	}
	defer cancel()

	switch req := task.GetRequest().GetVariant().(type) {
	case *nexuspb.Request_StartOperation:
		return h.handleStartOperation(ctx, nctx, req.StartOperation, header)
	case *nexuspb.Request_CancelOperation:
		return h.handleCancelOperation(ctx, nctx, req.CancelOperation, header)
	default:
		return nil, nexus.NewHandlerErrorf(
			nexus.HandlerErrorTypeNotImplemented,
			"unknown request type",
		), nil
	}
}

func (h *nexusTaskHandler) handleStartOperation(
	ctx context.Context,
	nctx *NexusOperationContext,
	req *nexuspb.StartOperationRequest,
	header nexus.Header,
) (*nexuspb.Response, *nexus.HandlerError, error) {
	var dataConverter converter.DataConverter
	if nctx.Endpoint == systemNexusEndpoint {
		// In production, System Nexus operations are handled by the temporal service.
		// This path is only exercised by unit tests with a mock system nexus handler.
		dataConverter = converter.NewCompositeDataConverter(converter.NewProtoPayloadConverter())
	} else {
		dataConverter = converter.WithDataConverterSerializationContext(
			h.dataConverter,
			nctx.nexusSerializationContext,
		)
	}
	failureConverter := converter.WithFailureConverterSerializationContext(
		h.failureConverter,
		nctx.nexusSerializationContext,
	)
	payload := req.GetPayload()
	serializer := &payloadSerializer{
		converter: dataConverter,
		payload:   payload,
	}
	isWorkerCallback := isNexusWorkerCallback(nctx, req)
	if isWorkerCallback && h.usesCallbackCompletionSource(req) {
		serializer.resolveSystemContext = func(transfer any) (*commonconverter.SystemNexusContext, error) {
			notification, ok := transfer.(*notificationservice.OnCompleteRequest)
			if !ok {
				return nil, errors.New("unexpected worker callback transfer type")
			}
			return callbackNotificationContext(h.dataConverter, dataConverter, notification)
		}
	}
	// Create a fake lazy value, Temporal server already converts Nexus content into payloads.
	input := nexus.NewLazyValue(
		serializer,
		&nexus.Reader{
			ReadCloser: emptyReaderNopCloser,
		},
	)
	// Ensure we don't pass nil values to handlers.
	callbackHeader := req.GetCallbackHeader()
	if callbackHeader == nil {
		callbackHeader = make(map[string]string)
	}
	nexusLinks := make([]nexus.Link, 0, len(req.GetLinks()))
	// requestLinks holds the inbound links in common.v1.Link form so the RPCs the handler
	// issues (e.g. signal, signalWithStart) can attach them to their request's links field, linking
	// the callee's history events back to the caller.
	var requestLinks []*common.Link
	for _, link := range req.GetLinks() {
		if link == nil {
			continue
		}
		linkURL, err := url.Parse(link.GetUrl())
		if err != nil {
			nctx.log.Error("Failed to parse link url", tagLinkURL, link.GetUrl(), tagError, err)
			return nil, nexus.NewHandlerErrorf(nexus.HandlerErrorTypeBadRequest, "failed to parse link url"), nil
		}
		nexusLinks = append(nexusLinks, nexus.Link{
			URL:  linkURL,
			Type: link.GetType(),
		})
		if commonLink, ok := apinexus.NexusLinkToCommonLink(link); ok {
			requestLinks = append(requestLinks, commonLink)
		}
	}
	if len(requestLinks) > 0 {
		ctx = context.WithValue(ctx, NexusOperationRequestLinksKey, requestLinks)
	}
	// Handle old servers that may not send a request ID. Generate one if missing.
	requestID := req.RequestId
	if requestID == "" {
		requestID = uuid.NewString()
	}
	nctx.RequestID = requestID
	startOptions := nexus.StartOperationOptions{
		RequestID:      requestID,
		CallbackURL:    req.Callback,
		Header:         header,
		CallbackHeader: callbackHeader,
		Links:          nexusLinks,
	}
	ctx = nexus.WithHandlerContext(ctx, nexus.HandlerInfo{
		Service:   req.GetService(),
		Operation: req.GetOperation(),
		Header:    header,
	})
	var opres nexus.HandlerStartOperationResult[any]
	var err error
	var panic bool
	func() {
		defer func() {
			recovered := recover()
			if recovered != nil {
				panic = true
				var ok bool
				err, ok = recovered.(error)
				if !ok {
					err = fmt.Errorf("panic: %v", recovered)
				}

				nctx.log.Error("Panic captured while handling Nexus task", tagStackTrace, string(debug.Stack()), tagError, err)
			}
		}()
		opres, err = h.nexusHandler.StartOperation(ctx, req.GetService(), req.GetOperation(), input, startOptions)
	}()
	if ctx.Err() != nil {
		if !panic {
			nctx.log.Error("Context error while processing Nexus task", tagError, ctx.Err())
		}
		return nil, nil, errNexusTaskTimeout
	}
	if err != nil {
		if !panic {
			nctx.log.Error("Handler returned error while processing Nexus task", tagError, err)
		}
		var unsuccessfulOperationErr *nexus.OperationError
		err = convertKnownErrors(err)
		if errors.As(err, &unsuccessfulOperationErr) {
			// Convert OperationError to a Temporal failure
			var tempoErr error
			switch unsuccessfulOperationErr.State {
			case nexus.OperationStateCanceled:
				tempoErr = NewCanceledErrorWithOptions(CanceledErrorOptions{
					Message: unsuccessfulOperationErr.Message,
					Cause:   unsuccessfulOperationErr.Cause,
				})
			case nexus.OperationStateFailed:
				tempoErr = NewApplicationErrorWithOptions(
					unsuccessfulOperationErr.Message,
					"OperationError",
					ApplicationErrorOptions{
						NonRetryable: true,
						Cause:        unsuccessfulOperationErr.Cause,
					},
				)
			default:
				return nil, nexus.NewHandlerErrorf(
					nexus.HandlerErrorTypeInternal,
					"handler returned an invalid operation error type: %s",
					unsuccessfulOperationErr.State,
				), nil
			}
			return &nexuspb.Response{
				Variant: &nexuspb.Response_StartOperation{
					StartOperation: &nexuspb.StartOperationResponse{
						Variant: &nexuspb.StartOperationResponse_Failure{
							Failure: failureConverter.ErrorToFailure(tempoErr),
						},
					},
				},
			}, nil, nil
		}
		var handlerErr *nexus.HandlerError
		if errors.As(err, &handlerErr) {
			return nil, handlerErr, nil
		}
		// Default to internal error.
		return nil, &nexus.HandlerError{
			Type:    nexus.HandlerErrorTypeInternal,
			Message: "internal handler error",
			Cause:   err,
		}, nil
	}
	switch t := opres.(type) {
	case *nexus.HandlerStartOperationResultAsync:
		nexusLinks := nexus.HandlerLinks(ctx)
		links := make([]*nexuspb.Link, len(nexusLinks))
		for i, nexusLink := range nexusLinks {
			links[i] = &nexuspb.Link{
				Url:  nexusLink.URL.String(),
				Type: nexusLink.Type,
			}
		}
		links = append(links, h.responseLinks(nctx)...)
		token := t.OperationToken
		return &nexuspb.Response{
			Variant: &nexuspb.Response_StartOperation{
				StartOperation: &nexuspb.StartOperationResponse{
					Variant: &nexuspb.StartOperationResponse_AsyncSuccess{
						AsyncSuccess: &nexuspb.StartOperationResponse_Async{
							OperationToken: token,
							Links:          links,
						},
					},
				},
			},
		}, nil, nil
	default:
		nexusLinks := nexus.HandlerLinks(ctx)
		links := make([]*nexuspb.Link, len(nexusLinks))
		for i, nexusLink := range nexusLinks {
			links[i] = &nexuspb.Link{
				Url:  nexusLink.URL.String(),
				Type: nexusLink.Type,
			}
		}
		links = append(links, h.responseLinks(nctx)...)
		// *nexus.HandlerStartOperationResultSync is generic, we can't type switch unfortunately.
		value := reflect.ValueOf(t).Elem().FieldByName("Value").Interface()
		resultConverter := dataConverter
		if isWorkerCallback {
			resultConverter = commonconverter.WithDataConverterSystemNexusContext(systemNexusDataConverter, dataConverter)
		}
		payload, err := resultConverter.ToPayload(value)
		if err != nil {
			nctx.log.Error("Cannot convert Nexus sync result", tagError, err)
			return nil, nexus.NewHandlerErrorf(
				nexus.HandlerErrorTypeInternal,
				"cannot convert nexus sync result: %v", err,
			), nil
		}
		return &nexuspb.Response{
			Variant: &nexuspb.Response_StartOperation{
				StartOperation: &nexuspb.StartOperationResponse{
					Variant: &nexuspb.StartOperationResponse_SyncSuccess{
						SyncSuccess: &nexuspb.StartOperationResponse_Sync{
							Payload: payload,
							Links:   links,
						},
					},
				},
			},
		}, nil, nil
	}
}

// responseLinks converts the response links accumulated on the operation context (from outbound RPCs
// the handler issued, such as signal or signalWithStart) into nexus.v1.Links to attach to the
// StartOperationResponse. Unsupported variants are skipped.
func (h *nexusTaskHandler) responseLinks(nctx *NexusOperationContext) []*nexuspb.Link {
	responseLinks := nctx.ResponseLinks()
	if len(responseLinks) == 0 {
		return nil
	}
	out := make([]*nexuspb.Link, 0, len(responseLinks))
	for _, responseLink := range responseLinks {
		if nexusLink, ok := apinexus.CommonLinkToNexusLink(responseLink); ok {
			out = append(out, nexusLink)
		}
	}
	return out
}

func (h *nexusTaskHandler) handleCancelOperation(ctx context.Context, nctx *NexusOperationContext, req *nexuspb.CancelOperationRequest, header nexus.Header) (*nexuspb.Response, *nexus.HandlerError, error) {
	cancelOptions := nexus.CancelOperationOptions{Header: header}
	ctx = nexus.WithHandlerContext(ctx, nexus.HandlerInfo{
		Service:   req.GetService(),
		Operation: req.GetOperation(),
		Header:    header,
	})
	var err error
	var panic bool
	func() {
		defer func() {
			recovered := recover()
			if recovered != nil {
				panic = true
				var ok bool
				err, ok = recovered.(error)
				if !ok {
					err = fmt.Errorf("panic: %v", recovered)
				}

				nctx.log.Error("Panic captured while handling Nexus task", tagStackTrace, string(debug.Stack()), tagError, err)
			}
		}()
		token := req.GetOperationToken()
		if token == "" {
			// Support servers older than 1.27.0.
			//lint:ignore SA1019 ignore deprecated
			token = req.GetOperationId()
		}
		err = h.nexusHandler.CancelOperation(ctx, req.GetService(), req.GetOperation(), token, cancelOptions)
	}()
	if ctx.Err() != nil {
		if !panic {
			nctx.log.Error("Context error while processing Nexus task", tagError, ctx.Err())
		}
		return nil, nil, errNexusTaskTimeout
	}
	if err != nil {
		if !panic {
			nctx.log.Error("Handler returned error while processing Nexus task", tagError, err)
		}
		err = convertKnownErrors(err)
		var handlerErr *nexus.HandlerError
		if errors.As(err, &handlerErr) {
			return nil, handlerErr, nil
		}
		// Default to internal error.
		return nil, &nexus.HandlerError{
			Type:    nexus.HandlerErrorTypeInternal,
			Message: "internal handler error",
			Cause:   err,
		}, nil
	}

	return &nexuspb.Response{
		Variant: &nexuspb.Response_CancelOperation{
			CancelOperation: &nexuspb.CancelOperationResponse{},
		},
	}, nil, nil
}

func (h *nexusTaskHandler) goContextForTask(nctx *NexusOperationContext, header nexus.Header) (context.Context, context.CancelFunc, *nexus.HandlerError) {
	// Associate the NexusOperationContext with the context.Context used to invoke operations.
	ctx := context.WithValue(context.Background(), nexusOperationContextKey, nctx)

	timeoutStr := header.Get(nexus.HeaderRequestTimeout)
	if timeoutStr != "" {
		timeout, err := time.ParseDuration(timeoutStr)
		if err != nil {
			return nil, nil, nexus.NewHandlerErrorf(nexus.HandlerErrorTypeBadRequest, "cannot parse request timeout")
		}

		ctx, cancel := context.WithTimeout(ctx, timeout)
		return ctx, cancel, nil
	}

	return ctx, func() {}, nil
}

func (h *nexusTaskHandler) newNexusOperationContext(response *workflowservice.PollNexusTaskQueueResponse) (*NexusOperationContext, *nexus.HandlerError) {
	var service, operation string

	switch req := response.GetRequest().GetVariant().(type) {
	case *nexuspb.Request_StartOperation:
		service = req.StartOperation.Service
		operation = req.StartOperation.Operation
	case *nexuspb.Request_CancelOperation:
		service = req.CancelOperation.Service
		operation = req.CancelOperation.Operation
	default:
		return nil, nexus.NewHandlerErrorf(nexus.HandlerErrorTypeNotImplemented, "unknown request type")
	}

	logger := log.With(h.logger,
		tagNexusService, service,
		tagNexusOperation, operation,
		tagTaskQueue, h.taskQueueName,
	)
	metricsHandler := h.metricsHandler.WithTags(metrics.NexusTags(service, operation, h.taskQueueName))

	return &NexusOperationContext{
		client:    h.client,
		Endpoint:  response.GetRequest().GetEndpoint(),
		Namespace: h.namespace,
		TaskQueue: h.taskQueueName,
		nexusSerializationContext: converter.NexusSerializationContext{
			Endpoint:  response.GetRequest().GetEndpoint(),
			Service:   service,
			Operation: operation,
		},
		metricsHandler: metricsHandler,
		log:            logger,
		registry:       h.registry,
	}, nil
}

func nexusTaskReplyContext(request *nexuspb.Request) *nexuspb.PropagatedSerializationContext {
	if request.GetEndpoint() == "" {
		return nil
	}
	if start := request.GetStartOperation(); start != nil {
		return &nexuspb.PropagatedSerializationContext{
			Endpoint: request.GetEndpoint(), Service: start.GetService(), Operation: start.GetOperation(),
		}
	}
	if cancel := request.GetCancelOperation(); cancel != nil {
		return &nexuspb.PropagatedSerializationContext{
			Endpoint: request.GetEndpoint(), Service: cancel.GetService(), Operation: cancel.GetOperation(),
		}
	}
	return nil
}

func (h *nexusTaskHandler) fillInCompletion(task *workflowservice.PollNexusTaskQueueResponse, res *nexuspb.Response, failureReasonSupport bool) (*workflowservice.RespondNexusTaskCompletedRequest, error) {
	// Handle conversion of Failure to OperationError for backwards compatibility with old servers.
	if res.GetStartOperation().GetFailure() != nil && !failureReasonSupport {
		// Convert to operation error for backwards compatibility.
		f := res.GetStartOperation().GetFailure()
		var state string
		if cf := f.GetCanceledFailureInfo(); cf != nil {
			state = string(nexus.OperationStateCanceled)
		} else if af := f.GetApplicationFailureInfo(); af != nil {
			state = string(nexus.OperationStateFailed)
		} else {
			return nil, fmt.Errorf("cannot convert failure to operation error without failure reason support")
		}
		failure, err := h.temporalFailureToNexusFailure(f.GetCause())
		if err != nil {
			return nil, err
		}
		res.Variant = &nexuspb.Response_StartOperation{
			StartOperation: &nexuspb.StartOperationResponse{
				Variant: &nexuspb.StartOperationResponse_OperationError{
					//lint:ignore SA1019 servers without Temporal failure responses require the legacy operation error variant
					OperationError: &nexuspb.UnsuccessfulOperationError{
						OperationState: state,
						Failure:        failure,
					},
				},
			},
		}
	}
	return &workflowservice.RespondNexusTaskCompletedRequest{
		Identity:                            h.identity,
		Namespace:                           h.namespace,
		TaskToken:                           task.GetTaskToken(),
		Response:                            res,
		PollerGroupId:                       task.GetPollerGroupId(),
		PropagatedNexusSerializationContext: nexusTaskReplyContext(task.GetRequest()),
	}, nil
}

func (h *nexusTaskHandler) fillInFailure(
	task *workflowservice.PollNexusTaskQueueResponse,
	handlerError *nexus.HandlerError,
	failureReasonSupport bool,
	failureConverter converter.FailureConverter,
) (*workflowservice.RespondNexusTaskFailedRequest, error) {
	r := &workflowservice.RespondNexusTaskFailedRequest{
		Identity:                            h.identity,
		Namespace:                           h.namespace,
		TaskToken:                           task.GetTaskToken(),
		PollerGroupId:                       task.GetPollerGroupId(),
		PropagatedNexusSerializationContext: nexusTaskReplyContext(task.GetRequest()),
	}
	if failureReasonSupport {
		r.Failure = failureConverter.ErrorToFailure(handlerError)
	} else {
		he, err := h.nexusHandlerErrorToProto(handlerError, failureConverter)
		if err != nil {
			return nil, err
		}
		//lint:ignore SA1019 ignore deprecated
		r.Error = he
	}
	return r, nil
}

var nexusFailureTypeString = string((&failurepb.Failure{}).ProtoReflect().Descriptor().FullName())
var nexusFailureMetadata = map[string]string{"type": nexusFailureTypeString}

func (h *nexusTaskHandler) errorToFailure(err error, failureConverter converter.FailureConverter) (*nexuspb.Failure, error) {
	failure := failureConverter.ErrorToFailure(err)
	if failure == nil {
		return nil, nil
	}

	message := failure.Message
	failure.Message = ""
	b, err := protojson.Marshal(failure)
	if err != nil {
		return nil, err
	}
	return &nexuspb.Failure{
		Message:  message,
		Metadata: nexusFailureMetadata,
		Details:  b,
	}, nil
}

func (h *nexusTaskHandler) temporalFailureToNexusFailure(failure *failurepb.Failure) (*nexuspb.Failure, error) {
	if failure == nil {
		return nil, nil
	}
	message := failure.Message
	failure.Message = ""
	b, err := protojson.Marshal(failure)
	if err != nil {
		return nil, err
	}
	return &nexuspb.Failure{
		Message:  message,
		Metadata: nexusFailureMetadata,
		Details:  b,
	}, nil
}

func (h *nexusTaskHandler) nexusHandlerErrorToProto(
	handlerErr *nexus.HandlerError,
	failureConverter converter.FailureConverter,
) (*nexuspb.HandlerError, error) {
	failure, err := h.errorToFailure(handlerErr.Cause, failureConverter)
	if err != nil {
		return nil, err
	}
	var retryBehavior enumspb.NexusHandlerErrorRetryBehavior
	switch handlerErr.RetryBehavior {
	case nexus.HandlerErrorRetryBehaviorRetryable:
		retryBehavior = enumspb.NEXUS_HANDLER_ERROR_RETRY_BEHAVIOR_RETRYABLE
	case nexus.HandlerErrorRetryBehaviorNonRetryable:
		retryBehavior = enumspb.NEXUS_HANDLER_ERROR_RETRY_BEHAVIOR_NON_RETRYABLE
	}
	return &nexuspb.HandlerError{
		ErrorType:     string(handlerErr.Type),
		Failure:       failure,
		RetryBehavior: retryBehavior,
	}, nil
}

func isNexusWorkerCallback(nctx *NexusOperationContext, req *nexuspb.StartOperationRequest) bool {
	payload := req.GetPayload()
	return nctx.Endpoint == "" &&
		string(payload.GetMetadata()[proxy.SystemPayloadMetadataKey]) == "true" &&
		string(payload.GetMetadata()[converter.MetadataMessageType]) == string((&notificationservice.OnCompleteRequest{}).ProtoReflect().Descriptor().FullName())
}

func (h *nexusTaskHandler) usesCallbackCompletionSource(req *nexuspb.StartOperationRequest) bool {
	return slices.Contains(h.sourceAwareOperations, NexusCompletionSourceOperation{
		Service: req.GetService(), Operation: req.GetOperation(),
	})
}

func callbackSourceSerializationContext(notification *notificationservice.OnCompleteRequest) (converter.NexusSerializationContext, error) {
	source := notification.GetSource().GetNexus()
	if source.GetEndpoint() == "" || source.GetService() == "" || source.GetOperation() == "" {
		return converter.NexusSerializationContext{}, nexus.NewHandlerErrorf(nexus.HandlerErrorTypeBadRequest, "worker callback requires the original Nexus endpoint, service and operation")
	}
	return converter.NexusSerializationContext{
		Endpoint: source.GetEndpoint(), Service: source.GetService(), Operation: source.GetOperation(),
	}, nil
}

func callbackNotificationContext(base, receiving converter.DataConverter, notification *notificationservice.OnCompleteRequest) (*commonconverter.SystemNexusContext, error) {
	source, err := callbackSourceSerializationContext(notification)
	if err != nil {
		return nil, err
	}
	return &commonconverter.SystemNexusContext{
		DataConverter: receiving,
		DecodeContexts: map[string]converter.DataConverter{
			callbackSourceOperationContext:    converter.WithDataConverterSerializationContext(base, source),
			callbackReceivingOperationContext: receiving,
		},
	}, nil
}

// payloadSerializer is a fake nexus Serializer that uses a data converter to read from an embedded payload instead of
// using the given nexus.Context. Supports only Deserialize.
type payloadSerializer struct {
	converter            converter.DataConverter
	payload              *common.Payload
	decoded              bool
	resolveSystemContext func(any) (*commonconverter.SystemNexusContext, error)
}

// systemPayloadErrorToHandlerError converts an invalid system envelope error from payload visitation to a Nexus
// handler error. Only a well-formed but unknown message type is retryable, because a newer worker may know it.
func systemPayloadErrorToHandlerError(err *proxy.SystemPayloadError) *nexus.HandlerError {
	var cause error = err
	if err.Reason == proxy.SystemPayloadErrorUnknownMessageType {
		if protoreflect.FullName(err.MessageType).IsValid() {
			return &nexus.HandlerError{
				Type:          nexus.HandlerErrorTypeInternal,
				Message:       fmt.Sprintf("unrecognized system Nexus envelope message type %q", err.MessageType),
				Cause:         err,
				RetryBehavior: nexus.HandlerErrorRetryBehaviorRetryable,
			}
		}
		cause = fmt.Errorf("invalid message type %q: %w", err.MessageType, err)
	}
	return &nexus.HandlerError{
		Type:    nexus.HandlerErrorTypeBadRequest,
		Message: "invalid system Nexus operation input",
		Cause:   cause,
	}
}

func (p *payloadSerializer) Deserialize(_ *nexus.Content, v any) error {
	if p.decoded {
		// Only the Temporal dynamic handler reads this input, and codecs already ran.
		raw, ok := v.(*converter.RawValue)
		if !ok {
			return fmt.Errorf("dynamic Temporal operation input can only be read as converter.RawValue, got %T", v)
		}
		*raw = converter.NewRawValue(p.payload)
		return nil
	}
	dc := p.converter
	// The poller validates the envelope during payload visitation, before the handler reads the input.
	if p.resolveSystemContext != nil {
		dc = commonconverter.WithSystemNexusTransferContext(systemNexusDataConverter, p.resolveSystemContext)
	} else if string(p.payload.GetMetadata()[proxy.SystemPayloadMetadataKey]) == "true" {
		dc = commonconverter.WithDataConverterSystemNexusContext(systemNexusDataConverter, dc)
	}
	err := dc.FromPayload(p.payload, v)
	if err == nil {
		return nil
	}
	// The Nexus SDK propagates serializer errors as-is, so errors that already carry an intent for the caller are
	// passed through and converted by the regular error handling path. Anything else means the input could not be
	// read and is reported as a bad request.
	// Not using errors.As to be consistent ApplicationError checking with the rest of the SDK.
	if appErr, ok := err.(*ApplicationError); ok {
		// A non-retryable payload validation error means the input itself is invalid, which is a bad request rather
		// than a handler failure.
		if appErr.NonRetryable() && appErr.Type() == payloadValidationErrorType {
			return &nexus.HandlerError{
				Type:    nexus.HandlerErrorTypeBadRequest,
				Message: "invalid operation input",
				Cause:   err,
			}
		}
		return err
	}
	var handlerErr *nexus.HandlerError
	if errors.As(err, &handlerErr) {
		return err
	}
	return &nexus.HandlerError{
		Type:    nexus.HandlerErrorTypeBadRequest,
		Message: "cannot deserialize operation input",
		Cause:   err,
	}
}

func (p *payloadSerializer) Serialize(v any) (*nexus.Content, error) {
	panic("unimplemented") // not used - operation outputs are directly serialized to payload.
}

var emptyReaderNopCloser = io.NopCloser(bytes.NewReader([]byte{}))

// convertKnownErrors converts known errors to corresponding Nexus HandlerError.
func convertKnownErrors(err error) error {
	// Not using errors.As to be consistent ApplicationError checking with the rest of the SDK.
	if appErr, ok := err.(*ApplicationError); ok && appErr.NonRetryable() {
		return &nexus.HandlerError{
			Type:          nexus.HandlerErrorTypeInternal,
			Message:       "handler failed with non-retryable application error",
			Cause:         appErr,
			RetryBehavior: nexus.HandlerErrorRetryBehaviorNonRetryable,
		}
	}
	return convertServiceError(err)
}

// convertServiceError converts a serviceerror into a Nexus HandlerError if possible.
// If exposeDetails is true, the error message from the given error is exposed in the converted HandlerError, otherwise,
// a default message with minimal information is attached to the returned error.
// Roughly taken from https://github.com/googleapis/googleapis/blob/master/google/rpc/code.proto
// and
// https://github.com/grpc-ecosystem/grpc-gateway/blob/a7cf811e6ffabeaddcfb4ff65602c12671ff326e/runtime/errors.go#L56.
func convertServiceError(err error) error {
	var st *status.Status

	// Temporal serviceerrors have a Status() method.
	stGetter, ok := err.(interface{ Status() *status.Status })
	if !ok {
		// Not a serviceerror, passthrough.
		return err
	}

	st = stGetter.Status()

	switch st.Code() {
	case codes.InvalidArgument:
		return &nexus.HandlerError{Type: nexus.HandlerErrorTypeBadRequest, Cause: err}
	case codes.AlreadyExists, codes.FailedPrecondition, codes.OutOfRange:
		return &nexus.HandlerError{Type: nexus.HandlerErrorTypeInternal, Cause: err, RetryBehavior: nexus.HandlerErrorRetryBehaviorNonRetryable}
	case codes.Aborted, codes.Unavailable:
		return &nexus.HandlerError{Type: nexus.HandlerErrorTypeUnavailable, Cause: err}
	case codes.Canceled, codes.DataLoss, codes.Internal, codes.Unknown, codes.Unauthenticated, codes.PermissionDenied:
		// Note that codes.Unauthenticated, codes.PermissionDenied have Nexus error types but we convert to internal
		// because this is not a client auth error and happens when the handler fails to auth with Temporal and should
		// be considered retryable.
		return &nexus.HandlerError{Type: nexus.HandlerErrorTypeInternal, Cause: err}
	case codes.NotFound:
		return &nexus.HandlerError{Type: nexus.HandlerErrorTypeNotFound, Cause: err}
	case codes.ResourceExhausted:
		return &nexus.HandlerError{Type: nexus.HandlerErrorTypeResourceExhausted, Cause: err}
	case codes.Unimplemented:
		return &nexus.HandlerError{Type: nexus.HandlerErrorTypeNotImplemented, Cause: err}
	case codes.DeadlineExceeded:
		return &nexus.HandlerError{Type: nexus.HandlerErrorTypeUpstreamTimeout, Cause: err}
	}

	return err
}
