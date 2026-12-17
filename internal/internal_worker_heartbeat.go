package internal

import (
	"context"
	"fmt"
	"os"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/google/uuid"
	commonpb "go.temporal.io/api/common/v1"
	deploymentpb "go.temporal.io/api/deployment/v1"
	enumspb "go.temporal.io/api/enums/v1"
	nexuspb "go.temporal.io/api/nexus/v1"
	workerservicepb "go.temporal.io/api/nexusservices/workerservice/v1"
	taskqueuepb "go.temporal.io/api/taskqueue/v1"
	ilog "go.temporal.io/sdk/internal/log"

	workerpb "go.temporal.io/api/worker/v1"
	"go.temporal.io/api/workflowservice/v1"
	"go.temporal.io/sdk/internal/common/metrics"
	"go.temporal.io/sdk/log"
	"golang.org/x/time/rate"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
	"google.golang.org/protobuf/proto"
)

// heartbeatManager manages heartbeat workers across namespaces for a client.
type heartbeatManager struct {
	client   *WorkflowClient
	interval time.Duration
	logger   log.Logger
	// environmentInfo is reported once per worker, or nil when reporting is disabled.
	environmentInfo *workerpb.EnvironmentInfo

	workersMutex sync.Mutex
	workers      map[string]*sharedNamespaceWorker // namespace -> worker
}

// newHeartbeatManager creates a new heartbeatManager.
func newHeartbeatManager(client *WorkflowClient, interval time.Duration, logger log.Logger, disableEnvironmentInfo bool) *heartbeatManager {
	if logger == nil {
		logger = ilog.NewDefaultLogger()
	}
	var environmentInfo *workerpb.EnvironmentInfo
	if !disableEnvironmentInfo {
		environmentInfo = detectEnvironmentInfo()
	}
	return &heartbeatManager{
		client:          client,
		interval:        interval,
		logger:          logger,
		environmentInfo: environmentInfo,
		workers:         make(map[string]*sharedNamespaceWorker),
	}
}

func (m *heartbeatManager) sharedNamespaceWorkerFor(namespace string) *sharedNamespaceWorker {
	m.workersMutex.Lock()
	defer m.workersMutex.Unlock()
	return m.sharedNamespaceWorkerForLocked(namespace)
}

func (m *heartbeatManager) sharedNamespaceWorkerForLocked(namespace string) *sharedNamespaceWorker {
	hw := m.workers[namespace]
	if hw != nil {
		return hw
	}
	// If this is the first worker on the namespace, start a new shared namespace worker.
	workerCtx, workerCtxCancel := context.WithCancel(context.Background())
	controlTaskQueue := workerControlTaskQueue(namespace, m.client.workerGroupingKey)
	metricsHandler := m.client.metricsHandler
	if metricsHandler == nil {
		metricsHandler = metrics.NopHandler
	}
	hw = &sharedNamespaceWorker{
		client:                        m.client,
		namespace:                     namespace,
		interval:                      m.interval,
		workerCtx:                     workerCtx,
		workerCtxCancel:               workerCtxCancel,
		callbacks:                     make(map[string]func() *workerpb.WorkerHeartbeat),
		heartbeatSuccessCallbacks:     make(map[string]func()),
		activityCancellationCallbacks: newActivityCancellationCallbacks(),
		workerControlTaskQueue:        controlTaskQueue,
		workerInstanceKey:             uuid.NewString(),
		metricsHandler:                metricsHandler,
		stopC:                         make(chan struct{}),
		stoppedC:                      make(chan struct{}),
		logger:                        m.logger,
		pollerGroups:                  newPollerGroupManager(newPollerGroupSnapshotStore()),
	}
	m.workers[namespace] = hw
	return hw
}

// registerWorker registers a worker's heartbeat callback with the shared heartbeat worker for the namespace.
func (m *heartbeatManager) registerWorker(
	worker *AggregatedWorker,
) error {
	nsData, err := m.client.loadNamespaceData(worker.heartbeatMetrics)
	if err != nil {
		return fmt.Errorf("failed to get namespace capabilities: %w", err)
	}
	if !nsData.capabilities.GetWorkerHeartbeats() {
		if m.logger != nil {
			m.logger.Debug("Worker heartbeating configured, but server version does not support it.")
		}
		return nil
	}

	namespace := worker.executionParams.Namespace
	m.workersMutex.Lock()
	defer m.workersMutex.Unlock()

	hw := m.sharedNamespaceWorkerForLocked(namespace)
	hw.pollerGroups.updateGroups(nsData.pollerGroupsInfo)

	hw.callbacksMutex.Lock()
	hw.callbacks[worker.workerInstanceKey] = worker.heartbeatCallback
	hw.heartbeatSuccessCallbacks[worker.workerInstanceKey] = worker.heartbeatSuccess
	hw.callbacksMutex.Unlock()

	if hw.started.CompareAndSwap(false, true) {
		hw.workerCommandsSupported = nsData.capabilities.GetWorkerCommands()
		hw.workerPollCompleteOnShutdown = nsData.capabilities.GetWorkerPollCompleteOnShutdown()
		go hw.run()
	}

	return nil
}

// unregisterWorker removes a worker's heartbeat callback. If no callbacks remain for the namespace,
// the shared heartbeat worker is stopped.
func (m *heartbeatManager) unregisterWorker(worker *AggregatedWorker) {
	m.workersMutex.Lock()
	defer m.workersMutex.Unlock()

	namespace := worker.executionParams.Namespace
	hw, ok := m.workers[namespace]
	if !ok {
		return
	}

	hw.callbacksMutex.Lock()
	delete(hw.callbacks, worker.workerInstanceKey)
	delete(hw.heartbeatSuccessCallbacks, worker.workerInstanceKey)
	remaining := len(hw.callbacks)
	hw.callbacksMutex.Unlock()

	if remaining == 0 {
		hw.stop()
		delete(m.workers, namespace)
	}
}

// sharedNamespaceWorker handles heartbeating for all workers in a specific namespace for a specific client.
type sharedNamespaceWorker struct {
	client    *WorkflowClient
	namespace string
	interval  time.Duration
	logger    log.Logger

	// Cancellation of workerCtx means stopC has closed or sendHeartbeats returned an error.
	workerCtx       context.Context
	workerCtxCancel context.CancelFunc

	// callbacksMutex should only be unlocked under
	callbacksMutex sync.RWMutex
	callbacks      map[string]func() *workerpb.WorkerHeartbeat // workerInstanceKey -> callback
	// heartbeatSuccessCallbacks are invoked after the server accepts a heartbeat batch that
	// included the corresponding worker. Guarded by callbacksMutex.
	heartbeatSuccessCallbacks map[string]func() // workerInstanceKey -> callback

	activityCancellationCallbacks *activityCancellationCallbacks
	workerCommandsSupported       bool
	workerPollCompleteOnShutdown  bool
	workerCommandsRunning         atomic.Bool
	workerControlTaskQueue        string
	workerInstanceKey             string
	metricsHandler                metrics.Handler
	pollerGroups                  *pollerGroupManager

	// stopC is created when the namespace heartbeat worker starts and closed by
	// sharedNamespaceWorker.stop() to tell run() to exit.
	stopC chan struct{}
	// stoppedC is created with stopC and closed by sharedNamespaceWorker.run()
	// after the heartbeat loop exits. stop() waits on it before returning.
	stoppedC chan struct{}
	started  atomic.Bool
}

// Only advertise the queue while its command poller is running.
func (hw *sharedNamespaceWorker) controlTaskQueue() string {
	if hw == nil || !hw.workerCommandsRunning.Load() {
		return ""
	}
	return hw.workerControlTaskQueue
}

func (hw *sharedNamespaceWorker) run() {
	defer close(hw.stoppedC)

	if hw.workerCommandsSupported {
		// Use a separate poll context so the server can finish in-flight polls after heartbeats stop.
		pollCtx, cancelPoll := context.WithCancel(context.WithoutCancel(hw.workerCtx))
		workerCommandsDone := make(chan struct{})
		go func() {
			defer close(workerCommandsDone)
			hw.runWorkerCommands(pollCtx)
		}()
		defer func() {
			hw.workerCtxCancel()
			if hw.workerPollCompleteOnShutdown {
				select {
				case <-hw.stopC:
					hw.tryCompleteWorkerCommandPolls(workerCommandsDone)
				default:
				}
			}
			cancelPoll()
			<-workerCommandsDone
		}()
	}

	ticker := time.NewTicker(hw.interval)
	defer ticker.Stop()

	if err := hw.sendHeartbeats(); err != nil {
		hw.logger.Warn("Stopping heartbeat worker", "error", err)
		return
	}

	for {
		select {
		case <-ticker.C:
			if err := hw.sendHeartbeats(); err != nil {
				hw.logger.Warn("Stopping heartbeat worker", "error", err)
				return
			}
		case <-hw.stopC:
			return
		}
	}
}

func (hw *sharedNamespaceWorker) sendHeartbeats() error {
	hw.callbacksMutex.RLock()
	callbacks := make([]func() *workerpb.WorkerHeartbeat, 0, len(hw.callbacks))
	successCallbacks := make([]func(), 0, len(hw.callbacks))
	for key, cb := range hw.callbacks {
		if cb != nil {
			callbacks = append(callbacks, cb)
			if onSuccess := hw.heartbeatSuccessCallbacks[key]; onSuccess != nil {
				successCallbacks = append(successCallbacks, onSuccess)
			}
		}
	}
	hw.callbacksMutex.RUnlock()

	if len(callbacks) == 0 {
		return nil
	}

	heartbeats := make([]*workerpb.WorkerHeartbeat, 0, len(callbacks))
	for _, cb := range callbacks {
		heartbeats = append(heartbeats, cb())
	}

	_, err := hw.client.recordWorkerHeartbeat(hw.workerCtx, &workflowservice.RecordWorkerHeartbeatRequest{
		Namespace:       hw.namespace,
		Identity:        hw.client.identity,
		WorkerHeartbeat: heartbeats,
		ResourceId:      fmt.Sprintf("worker:%s", hw.client.workerGroupingKey),
	})
	if err != nil {
		if status.Code(err) == codes.Unimplemented {
			// Server doesn't support heartbeats; return error to stop the worker.
			return fmt.Errorf("server does not support worker heartbeats: %w", err)
		}
		// For other errors, log and continue heartbeating
		hw.logger.Warn("Failed to send heartbeat", "Error", err)
		return nil
	}

	for _, onSuccess := range successCallbacks {
		onSuccess()
	}
	return nil
}

const maxWorkerCommandSlots = 5

func (hw *sharedNamespaceWorker) runWorkerCommands(pollCtx context.Context) {
	if hw.workerCtx.Err() != nil {
		return
	}

	workerMetrics := metrics.NopHandler
	if strings.EqualFold(os.Getenv("TEMPORAL_ENABLE_WORKER_COMMAND_METRICS"), "true") {
		workerMetrics = hw.metricsHandler.
			WithTags(metrics.TaskQueueTags(hw.workerControlTaskQueue)).
			WithTags(metrics.WorkerTags("NexusWorker"))
	}
	workerMetrics.Counter(metrics.WorkerStartCounter).Inc(1)
	workerMetrics.Counter(metrics.PollerStartCounter).Inc(1)
	commands := &workerCommandTaskWorker{
		worker:        hw,
		pollCtx:       pollCtx,
		workerMetrics: workerMetrics,
		numPollers:    newNumPollerMetric(workerMetrics, metrics.PollerTypeNexusTask),
	}
	poller := newScalableTaskPoller(
		commands,
		hw.logger,
		&pollerBehaviorAutoscaling{
			initialNumberOfPollers: 1,
			minimumNumberOfPollers: 1,
			maximumNumberOfPollers: 1,
		},
		metrics.PollerTypeNexusTask,
		nil,
		hw.pollerGroups,
	)
	poller.pollKind = enumspb.TASK_QUEUE_KIND_WORKER_COMMANDS
	slots, _ := NewFixedSizeSlotSupplier(maxWorkerCommandSlots)
	worker := newBaseWorker(baseWorkerOptions{
		slotSupplier:     slots,
		maxTaskPerSecond: float64(rate.Inf),
		taskPollers:      []scalableTaskPoller{poller},
		taskProcessor:    commands,
		workerType:       "NexusWorker",
		identity:         hw.client.identity,
		logger:           log.With(hw.logger, tagTaskQueue, hw.workerControlTaskQueue),
		// Keep worker-command metrics on their opt-in path.
		metricsHandler: metrics.NopHandler,
		slotReservationData: slotReservationData{
			taskQueue:     hw.workerControlTaskQueue,
			taskQueueKind: enumspb.TASK_QUEUE_KIND_WORKER_COMMANDS,
		},
		// The shared worker owns the poll context and drains matched commands on shutdown.
		waitForTaskDrain: true,
	})

	hw.workerCommandsRunning.Store(true)
	worker.Start()
	<-hw.workerCtx.Done()
	hw.workerCommandsRunning.Store(false)
	worker.Stop()
}

type workerCommandTaskWorker struct {
	worker        *sharedNamespaceWorker
	pollCtx       context.Context
	workerMetrics metrics.Handler
	numPollers    *numPollerMetric
}

func (w *workerCommandTaskWorker) PollTask(lease pollerGroupLease) (taskForWorker, error) {
	hw := w.worker
	if hw.workerCtx.Err() != nil {
		return nil, nil
	}

	w.numPollers.increment()
	task, err := hw.pollWorkerCommand(w.pollCtx, lease)
	w.numPollers.decrement()
	if err != nil && hw.workerCtx.Err() == nil {
		// Worker commands use a fixed delay after poll failures.
		hw.logger.Warn("Failed polling worker command task", tagTaskQueue, hw.workerControlTaskQueue, "Error", err)
		timer := time.NewTimer(time.Second)
		defer timer.Stop()
		select {
		case <-timer.C:
		case <-hw.workerCtx.Done():
		}
	}
	if task == nil {
		return nil, nil
	}
	return &nexusTask{task: task}, nil
}

func (w *workerCommandTaskWorker) ProcessTask(task any) error {
	hw := w.worker
	if err := hw.handleWorkerCommandTask(task.(*nexusTask).task, w.workerMetrics); err != nil {
		hw.logger.Warn("Failed handling worker command task", tagTaskQueue, hw.workerControlTaskQueue, "Error", err)
	}
	return nil
}

func (hw *sharedNamespaceWorker) pollWorkerCommand(
	ctx context.Context,
	lease pollerGroupLease,
) (
	*workflowservice.PollNexusTaskQueueResponse,
	error,
) {
	task, err := hw.pollWorkerCommandTask(ctx, lease.groupIDOrEmpty())
	if err != nil {
		return nil, err
	}
	if task != nil {
		hw.pollerGroups.updateGroups(task.GetPollerGroupsInfo())
	}
	if task == nil || len(task.TaskToken) == 0 {
		return nil, nil
	}
	if task.GetRequest() == nil {
		hw.logger.Warn("Received worker command task with nil request")
		return nil, nil
	}
	return task, nil
}

func (hw *sharedNamespaceWorker) pollWorkerCommandTask(
	ctx context.Context,
	pollerGroupID string,
) (*workflowservice.PollNexusTaskQueueResponse, error) {
	grpcCtx, cancel := newGRPCContext(
		ctx,
		hw.client.rpcTimeout,
		grpcMetricsHandler(hw.metricsHandler),
		grpcContextValue(metrics.WorkerCommandContextKey{}, true),
		grpcLongPoll(true),
		grpcTimeout(pollTaskServiceTimeOut),
		defaultGrpcRetryParameters(ctx),
	)
	defer cancel()

	return hw.client.workflowService.PollNexusTaskQueue(grpcCtx, &workflowservice.PollNexusTaskQueueRequest{
		Namespace: hw.namespace,
		TaskQueue: &taskqueuepb.TaskQueue{
			Name: hw.workerControlTaskQueue,
			Kind: enumspb.TASK_QUEUE_KIND_WORKER_COMMANDS,
		},
		Identity:          hw.client.identity,
		WorkerInstanceKey: hw.workerInstanceKey,
		DeploymentOptions: &deploymentpb.WorkerDeploymentOptions{
			BuildId:              "1.0",
			WorkerVersioningMode: enumspb.WORKER_VERSIONING_MODE_UNVERSIONED,
		},
		PollerGroupId: pollerGroupID,
	})
}

func (hw *sharedNamespaceWorker) handleWorkerCommandTask(task *workflowservice.PollNexusTaskQueueResponse, workerMetrics metrics.Handler) error {
	executionStart := time.Now()
	req := task.GetRequest()
	startOp := req.GetStartOperation()
	if startOp == nil {
		return fmt.Errorf("worker command nexus task has unexpected request variant")
	}

	var execReq workerservicepb.ExecuteCommandsRequest
	if err := proto.Unmarshal(startOp.GetPayload().GetData(), &execReq); err != nil {
		return fmt.Errorf("decoding ExecuteCommandsRequest: %w", err)
	}

	results := make([]*workerpb.WorkerCommandResult, 0, len(execReq.GetCommands()))
	for _, command := range execReq.GetCommands() {
		switch cmd := command.GetType().(type) {
		case *workerpb.WorkerCommand_CancelActivity:
			if cmd.CancelActivity != nil && hw.activityCancellationCallbacks != nil {
				hw.activityCancellationCallbacks.cancel(cmd.CancelActivity.GetTaskToken())
			}
			results = append(results, &workerpb.WorkerCommandResult{
				Type: &workerpb.WorkerCommandResult_CancelActivity{
					CancelActivity: &workerpb.CancelActivityResult{},
				},
			})
		default:
			hw.logger.Warn("Worker command has unsupported command type")
			results = append(results, &workerpb.WorkerCommandResult{})
		}
	}

	responsePayload, err := proto.Marshal(&workerservicepb.ExecuteCommandsResponse{Results: results})
	workerMetrics.WithTags(metrics.NexusTags(startOp.GetService(), startOp.GetOperation(), hw.workerControlTaskQueue)).
		Timer(metrics.NexusTaskExecutionLatency).Record(time.Since(executionStart))
	if err != nil {
		return fmt.Errorf("encode ExecuteCommandsResponse: %w", err)
	}

	grpcCtx, cancel := newGRPCContext(
		context.Background(),
		hw.client.rpcTimeout,
		grpcMetricsHandler(hw.metricsHandler),
		grpcContextValue(metrics.WorkerCommandContextKey{}, true),
		defaultGrpcRetryParameters(context.Background()),
	)
	defer cancel()
	_, err = hw.client.workflowService.RespondNexusTaskCompleted(grpcCtx, &workflowservice.RespondNexusTaskCompletedRequest{
		Namespace:     hw.namespace,
		Identity:      hw.client.identity,
		TaskToken:     task.TaskToken,
		PollerGroupId: task.PollerGroupId,
		Response: &nexuspb.Response{
			Variant: &nexuspb.Response_StartOperation{
				StartOperation: &nexuspb.StartOperationResponse{
					Variant: &nexuspb.StartOperationResponse_SyncSuccess{
						SyncSuccess: &nexuspb.StartOperationResponse_Sync{
							Payload: &commonpb.Payload{Data: responsePayload},
						},
					},
				},
			},
		},
	})
	if err != nil {
		return fmt.Errorf("complete worker command nexus task: %w", err)
	}
	return nil
}

func (hw *sharedNamespaceWorker) tryCompleteWorkerCommandPolls(workerCommandsDone <-chan struct{}) {
	// Skip the shutdown RPC if the command poller has already exited.
	select {
	case <-workerCommandsDone:
		return
	default:
	}

	ctx, cancel := newGRPCContext(context.Background(), hw.client.rpcTimeout, grpcMetricsHandler(hw.metricsHandler))
	defer cancel()

	_, err := hw.client.workflowService.ShutdownWorker(ctx, &workflowservice.ShutdownWorkerRequest{
		Namespace:         hw.namespace,
		Identity:          hw.client.identity,
		Reason:            "graceful shutdown",
		WorkerInstanceKey: hw.workerInstanceKey,
		TaskQueue:         hw.workerControlTaskQueue,
		TaskQueueTypes:    []enumspb.TaskQueueType{enumspb.TASK_QUEUE_TYPE_NEXUS},
	})
	if err != nil {
		hw.logger.Warn("ShutdownWorker RPC failed for worker command queue", "TaskQueue", hw.workerControlTaskQueue, "Error", err)
		return
	}

	select {
	case <-workerCommandsDone:
	case <-ctx.Done():
		hw.logger.Warn("Timed out waiting for worker command polls to complete", "TaskQueue", hw.workerControlTaskQueue)
	}
}

func (hw *sharedNamespaceWorker) stop() {
	if !hw.started.CompareAndSwap(true, false) {
		return
	}
	close(hw.stopC)
	if hw.workerCtxCancel != nil {
		hw.workerCtxCancel()
	}

	<-hw.stoppedC
}

// pollerTargetTracker holds each poller type's target supplier, read live by the heartbeat.
// A type that never registers is reported as 0, which the proto defines as unknown.
type pollerTargetTracker struct {
	targets sync.Map // pollerType (string) -> func() int32
}

func (p *pollerTargetTracker) record(pollerType string, target func() int32) {
	if p == nil || pollerType == "" || target == nil {
		return
	}
	p.targets.Store(pollerType, target)
}

// pollTimeTracker tracks the last successful poll time for each poller type.
type pollTimeTracker struct {
	times sync.Map // pollerType (string) -> time.Time (stored as int64 nanos)
}

func (p *pollTimeTracker) recordPollSuccess(pollerType string) {
	p.times.Store(pollerType, time.Now().UnixNano())
}

func (p *pollTimeTracker) getLastPollTime(pollerType string) time.Time {
	if v, ok := p.times.Load(pollerType); ok {
		return time.Unix(0, v.(int64))
	}
	return time.Time{}
}
