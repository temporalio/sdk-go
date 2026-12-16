package internal

import (
	"context"
	"errors"
	"time"

	"github.com/nexus-rpc/sdk-go/nexus"
	commonpb "go.temporal.io/api/common/v1"
	enumspb "go.temporal.io/api/enums/v1"
	"go.temporal.io/api/proxy"
	taskqueuepb "go.temporal.io/api/taskqueue/v1"
	"go.temporal.io/api/workflowservice/v1"
	"go.temporal.io/sdk/converter"
	"go.temporal.io/sdk/internal/common/metrics"
	"go.temporal.io/sdk/internal/extstore"
	"go.temporal.io/sdk/log"
)

type nexusTaskPoller struct {
	basePoller
	namespace              string
	taskQueueName          string
	identity               string
	service                workflowservice.WorkflowServiceClient
	taskHandler            *nexusTaskHandler
	logger                 log.Logger
	numPollerMetric        *numPollerMetric
	storageParams          extstore.StorageParameters
	outboundPayloadVisitor PayloadVisitor
	backgroundContext      context.Context
	pollerGroups           *pollerGroupManager
}

type nexusTask struct {
	task *workflowservice.PollNexusTaskQueueResponse
}

var _ taskPoller = &nexusTaskPoller{}

func newNexusTaskPoller(
	taskHandler *nexusTaskHandler,
	service workflowservice.WorkflowServiceClient,
	params workerExecutionParameters,
	pollerGroups *pollerGroupManager,
) *nexusTaskPoller {
	backgroundContext := params.BackgroundContext
	if backgroundContext == nil {
		backgroundContext = context.Background()
	}
	return &nexusTaskPoller{
		basePoller: basePoller{
			metricsHandler:               params.MetricsHandler,
			rpcTimeout:                   params.RPCTimeout,
			stopC:                        params.WorkerStopChannel,
			workerBuildID:                params.getBuildID(),
			useBuildIDVersioning:         params.UseBuildIDForVersioning,
			workerDeploymentVersion:      params.DeploymentOptions.Version,
			capabilities:                 params.capabilities,
			pollTimeTracker:              params.pollTimeTracker,
			workerInstanceKey:            params.workerInstanceKey,
			pollerGroupSnapshotStore:     params.pollerGroupSnapshotStore,
			workerPollCompleteOnShutdown: params.workerPollCompleteOnShutdown,
		},
		taskHandler:     taskHandler,
		service:         service,
		namespace:       params.Namespace,
		taskQueueName:   params.TaskQueue,
		identity:        params.Identity,
		logger:          params.Logger,
		numPollerMetric: newNumPollerMetric(params.MetricsHandler, metrics.PollerTypeNexusTask),

		storageParams:          params.storageParams,
		outboundPayloadVisitor: params.outboundPayloadVisitor,
		backgroundContext:      backgroundContext,
		pollerGroups:           pollerGroups,
	}
}

// Poll the nexus task queue and update the num_poller metric
func (ntp *nexusTaskPoller) pollNexusTaskQueue(ctx context.Context, request *workflowservice.PollNexusTaskQueueRequest) (*workflowservice.PollNexusTaskQueueResponse, error) {
	ntp.numPollerMetric.increment()
	defer ntp.numPollerMetric.decrement()

	return ntp.service.PollNexusTaskQueue(ctx, request)
}

func (ntp *nexusTaskPoller) poll(
	ctx context.Context,
	lease pollerGroupLease,
) (taskForWorker, error) {
	if lease.owner != nil && lease.owner != ntp.pollerGroups {
		return nil, errors.New("nexus poller-group lease belongs to a different manager")
	}

	traceLog(func() {
		ntp.logger.Debug("nexusTaskPoller::Poll")
	})
	request := &workflowservice.PollNexusTaskQueueRequest{
		Namespace: ntp.namespace,
		TaskQueue: &taskqueuepb.TaskQueue{Name: ntp.taskQueueName, Kind: enumspb.TASK_QUEUE_KIND_NORMAL},
		Identity:  ntp.identity,
		//lint:ignore SA1019 retain legacy Build ID versioning metadata for older servers
		WorkerVersionCapabilities: &commonpb.WorkerVersionCapabilities{
			BuildId:              ntp.workerBuildID,
			UseVersioning:        ntp.useBuildIDVersioning,
			DeploymentSeriesName: ntp.workerDeploymentVersion.DeploymentName,
		},
		DeploymentOptions: workerDeploymentOptionsToProto(
			ntp.useBuildIDVersioning,
			ntp.workerDeploymentVersion,
		),
		WorkerInstanceKey: ntp.workerInstanceKey,
		PollerPoolInfo:    ntp.getPollerPoolInfo(),
	}

	request.PollerGroupId = lease.groupIDOrEmpty()

	response, err := ntp.pollNexusTaskQueue(ctx, request)
	if err != nil {
		return nil, err
	}
	if response != nil && response.GetPollerGroupsInfo() != nil {
		ntp.updatePollerGroups(response.GetPollerGroupsInfo())
	}
	if response == nil || len(response.TaskToken) == 0 {
		// No operation info is available on empty poll. Emit using base scope.
		ntp.metricsHandler.Counter(metrics.NexusPollNoTaskCounter).Inc(1)
		return nil, nil
	}

	ntp.pollTimeTracker.recordPollSuccess(metrics.PollerTypeNexusTask)

	return &nexusTask{task: response}, nil
}

// PollTask polls a new task
func (ntp *nexusTaskPoller) PollTask(lease pollerGroupLease) (taskForWorker, error) {
	return ntp.doPoll(func(ctx context.Context) (taskForWorker, error) {
		return ntp.poll(ctx, lease)
	})
}

// ProcessTask processes a new task
func (ntp *nexusTaskPoller) ProcessTask(task any) error {
	if !ntp.shouldDrainOnShutdown() && ntp.stopping() {
		return errStop
	}

	response := task.(*nexusTask).task
	if response.GetRequest() == nil {
		// We didn't get a request, poll must have timed out.
		traceLog(func() {
			ntp.logger.Debug("Empty Nexus poll response")
		})
		return nil
	}

	executionStartTime := time.Now()

	// Schedule-to-start (from the time the request hit the frontend).
	// Note that this metric does not include the service and operation name as they are not relevant when polling from
	// the Nexus task queue.
	scheduleToStartLatency := executionStartTime.Sub(response.GetRequest().GetScheduledTime().AsTime())
	ntp.metricsHandler.WithTags(metrics.TaskQueueTags(ntp.taskQueueName)).Timer(metrics.NexusTaskScheduleToStartLatency).Record(scheduleToStartLatency)

	nctx, handlerErr := ntp.taskHandler.newNexusOperationContext(response)
	if handlerErr != nil {
		return ntp.respondTaskFailed(response, handlerErr, ntp.taskHandler.failureConverter)
	}

	// Retrieve any operation input payloads that were offloaded to external storage
	// before the handler consumes them. A Nexus task carries at most one input and
	// one result payload, so payload visits are unconcurrent (the configurable
	// visit concurrency is scoped to workflow tasks).
	inboundCtx := context.WithoutCancel(ntp.backgroundContext)
	var inboundPayloadVisitor PayloadVisitor
	start := response.GetRequest().GetStartOperation()
	if isNexusWorkerCallback(nctx, start) && ntp.taskHandler.usesCallbackCompletionSource(start) {
		inboundCtx = withReferenceSerializationContext(inboundCtx, nctx.nexusSerializationContext)
		inboundPayloadVisitor = &nexusCallbackReferenceVisitor{
			compositePayloadVisitor: newInboundPayloadVisitor(ntp.taskHandler.dataConverter, ntp.storageParams),
			receiving:               nctx.nexusSerializationContext,
		}
	} else {
		inboundPayloadVisitor = newInboundPayloadVisitor(
			converter.WithDataConverterSerializationContext(ntp.taskHandler.dataConverter, nctx.nexusSerializationContext),
			ntp.storageParams,
		)
	}
	// Worker shutdown is left to the handler, so it doesn't turn into a failed retrieval.
	if visitErr := visitProtoPayloads(inboundCtx, inboundPayloadVisitor, response, 0); visitErr != nil {
		// A task that fails before its handler runs counts as processed and failed.
		nctx.metricsHandler.Timer(metrics.NexusTaskExecutionLatency).Record(time.Since(executionStartTime))
		var systemPayloadErr *proxy.SystemPayloadError
		if errors.As(visitErr, &systemPayloadErr) {
			return ntp.failTask(
				response,
				nctx,
				systemPayloadErrorToHandlerError(systemPayloadErr),
				"Invalid system Nexus operation input",
				visitErr,
			)
		}
		var callbackErr *nexus.HandlerError
		if errors.As(visitErr, &callbackErr) {
			return ntp.failTask(response, nctx, callbackErr, "Invalid worker callback context", visitErr)
		}
		return ntp.reportExternalStorageFailure(response, nctx, "retrieve Nexus operation input from external storage", visitErr)
	}

	// Process the nexus task.
	res, failure, err := ntp.taskHandler.ExecuteContext(nctx, response)

	// Execution latency (in-SDK processing time).
	nctx.metricsHandler.Timer(metrics.NexusTaskExecutionLatency).Record(time.Since(executionStartTime))

	// Offload any large result or failure payloads to external storage before the failure count below. A storage
	// failure replaces the task outcome, so the task counts as failed only once.
	if err == nil {
		outboundCtx := withReferenceSerializationContext(ntp.backgroundContext, nctx.nexusSerializationContext)
		if res != nil {
			if visitErr := visitProtoPayloads(outboundCtx, ntp.outboundPayloadVisitor, res, 0); visitErr != nil {
				return ntp.reportExternalStorageFailure(response, nctx, "store Nexus operation result in external storage", visitErr)
			}
		} else if failure != nil {
			if visitErr := visitProtoPayloads(outboundCtx, ntp.outboundPayloadVisitor, failure, 0); visitErr != nil {
				return ntp.reportExternalStorageFailure(response, nctx, "store Nexus operation failure in external storage", visitErr)
			}
		}
	}

	// Increment failure in all forms of errors:
	// Internal error processing the task.
	// Failure from user handler.
	// Special case for the start response with operation error.
	if err != nil {
		var failureTag string
		if err == errNexusTaskTimeout {
			failureTag = "timeout"
		} else {
			failureTag = "internal_sdk_error"
		}
		nctx.log.Error("Error processing nexus task", "error", err)
		recordNexusTaskFailure(nctx.metricsHandler, failureTag)
	} else if failure != nil {
		//lint:ignore SA1019 handle legacy operation error format for backward compatibility.
		taskErr := failure.GetError()
		if taskErr != nil {
			recordNexusTaskFailure(nctx.metricsHandler, "handler_error_"+taskErr.GetErrorType())
		} else if failure.GetFailure() != nil {
			// Failure must contain a NexusHandlerFailureInfo
			recordNexusTaskFailure(nctx.metricsHandler, "handler_error_"+failure.GetFailure().GetNexusHandlerFailureInfo().GetType())
		}
		//lint:ignore SA1019 handle legacy operation error format for backward compatibility.
	} else if e := res.Response.GetStartOperation().GetOperationError(); e != nil {
		recordNexusTaskFailure(nctx.metricsHandler, "operation_"+e.GetOperationState())
	} else if f := res.Response.GetStartOperation().GetFailure(); f != nil {
		if sf := f.GetApplicationFailureInfo(); sf != nil {
			recordNexusTaskFailure(nctx.metricsHandler, "operation_"+string(nexus.OperationStateFailed))
		} else if cf := f.GetCanceledFailureInfo(); cf != nil {
			recordNexusTaskFailure(nctx.metricsHandler, "operation_"+string(nexus.OperationStateCanceled))
		}
	}

	// Let the poller machinery drop the task, nothing to report back.
	// This is only expected due to context deadline errors.
	if err != nil {
		return err
	}

	if err := ntp.reportCompletion(res, failure); err != nil {
		traceLog(func() {
			ntp.logger.Debug("reportNexusTaskComplete failed", tagError, err)
		})
		return err
	}

	// E2E latency, from frontend until we finished reporting completion.
	nctx.metricsHandler.
		Timer(metrics.NexusTaskEndToEndLatency).
		Record(time.Since(response.GetRequest().GetScheduledTime().AsTime()))
	return nil
}

func (ntp *nexusTaskPoller) reportCompletion(
	completion *workflowservice.RespondNexusTaskCompletedRequest,
	failure *workflowservice.RespondNexusTaskFailedRequest,
) error {
	ctx := context.Background()
	// No workflow or activity tags to report.
	// Task queue expected to be empty for Respond*Task... requests.
	rpcMetricsHandler := ntp.metricsHandler.WithTags(metrics.RPCTags(metrics.NoneTagValue, metrics.NoneTagValue, metrics.NoneTagValue))
	ctx, cancel := newGRPCContext(ctx, ntp.rpcTimeout, grpcMetricsHandler(rpcMetricsHandler),
		defaultGrpcRetryParameters(ctx))
	defer cancel()

	if failure != nil {
		_, err := ntp.taskHandler.client.WorkflowService().RespondNexusTaskFailed(ctx, failure)
		return err
	}
	_, err := ntp.taskHandler.client.WorkflowService().RespondNexusTaskCompleted(ctx, completion)
	return err
}

func (ntp *nexusTaskPoller) respondTaskFailed(
	response *workflowservice.PollNexusTaskQueueResponse,
	handlerErr *nexus.HandlerError,
	failureConverter converter.FailureConverter,
) error {
	failedRequest, err := ntp.taskHandler.fillInFailure(
		response,
		handlerErr,
		getEffectiveTemporalFailureResponses(response.GetRequest().GetCapabilities().GetTemporalFailureResponses()),
		failureConverter,
	)
	if err != nil {
		return err
	}
	return ntp.reportCompletion(nil, failedRequest)
}

// reportExternalStorageFailure fails the task with a retryable internal error when
// external storage retrieval or offload fails, so the server redelivers the task.
func (ntp *nexusTaskPoller) reportExternalStorageFailure(
	response *workflowservice.PollNexusTaskQueueResponse,
	nctx *NexusOperationContext,
	action string,
	cause error,
) error {
	handlerErr := nexus.NewHandlerErrorf(nexus.HandlerErrorTypeInternal, "failed to %s: %v", action, cause)
	return ntp.failTask(response, nctx, handlerErr, "Failed to "+action, cause)
}

// failTask logs the failure, counts it, and fails the task with handlerErr.
func (ntp *nexusTaskPoller) failTask(
	response *workflowservice.PollNexusTaskQueueResponse,
	nctx *NexusOperationContext,
	handlerErr *nexus.HandlerError,
	logMessage string,
	cause error,
) error {
	nctx.log.Warn(logMessage, tagError, cause)
	recordNexusTaskFailure(nctx.metricsHandler, "handler_error_"+string(handlerErr.Type))
	return ntp.respondTaskFailed(
		response,
		handlerErr,
		converter.WithFailureConverterSerializationContext(ntp.taskHandler.failureConverter, nctx.nexusSerializationContext),
	)
}

func recordNexusTaskFailure(metricsHandler metrics.Handler, failureTag string) {
	metricsHandler.
		WithTags(metrics.NexusTaskFailureTags(failureTag)).
		Counter(metrics.NexusTaskExecutionFailedCounter).
		Inc(1)
}
