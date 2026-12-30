package internal

import (
	"context"
	"encoding/binary"
	"errors"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	"github.com/golang/mock/gomock"
	"github.com/google/uuid"
	"github.com/stretchr/testify/require"
	commandpb "go.temporal.io/api/command/v1"
	commonpb "go.temporal.io/api/common/v1"
	enumspb "go.temporal.io/api/enums/v1"
	historypb "go.temporal.io/api/history/v1"
	protocolpb "go.temporal.io/api/protocol/v1"
	"go.temporal.io/api/proxy"
	querypb "go.temporal.io/api/query/v1"
	sdkpb "go.temporal.io/api/sdk/v1"
	"go.temporal.io/api/serviceerror"
	taskqueuepb "go.temporal.io/api/taskqueue/v1"
	"go.temporal.io/api/update/v1"
	"go.temporal.io/api/workflowservice/v1"
	"go.temporal.io/api/workflowservicemock/v1"
	"go.temporal.io/sdk/converter"
	"go.temporal.io/sdk/internal/common/metrics"
	"go.temporal.io/sdk/internal/extstore"
	ilog "go.temporal.io/sdk/internal/log"
	"go.temporal.io/sdk/internal/payloadlimits"
	"go.temporal.io/sdk/internal/protocol"
	"google.golang.org/grpc"
	"google.golang.org/protobuf/types/known/durationpb"
	"google.golang.org/protobuf/types/known/timestamppb"
)

type countingTaskHandler struct {
	WorkflowTaskHandler
	ProcessWorkflowTaskInvocationCount atomic.Uint32
}

func TestLocalActivityTaskPollerReturnsNilWhenTunnelStops(t *testing.T) {
	stopCh := make(chan struct{})
	tunnel := newLocalActivityTunnel(stopCh)
	queuedTasks := []*localActivityTask{{}, {}}
	require.True(t, tunnel.sendTask(queuedTasks[0]))
	require.True(t, tunnel.sendTask(queuedTasks[1]))
	close(stopCh)
	poller := &localActivityTaskPoller{
		laTunnel: tunnel,
	}

	require.False(t, tunnel.sendTask(&localActivityTask{}))
	task, err := poller.PollTask(pollerGroupLease{})
	require.NoError(t, err)
	if task != nil {
		t.Fatalf("PollTask() returned a non-nil task of type %T", task)
	}
	require.Nil(t, tunnel.taskQueueHead)
	require.Nil(t, tunnel.taskQueueTail)
	for _, task := range queuedTasks {
		require.Nil(t, task.nextQueuedTask)
	}
}

func TestLocalActivityTunnelTaskQueueGrowsWithDemand(t *testing.T) {
	stopCh := make(chan struct{})
	defer func() {
		select {
		case <-stopCh:
		default:
			close(stopCh)
		}
	}()
	tunnel := newLocalActivityTunnel(stopCh)
	const taskCount = 100001
	tasks := make([]localActivityTask, taskCount)

	enqueueDone := make(chan bool, 1)
	go func() {
		for i := range tasks {
			if !tunnel.sendTask(&tasks[i]) {
				enqueueDone <- false
				return
			}
		}
		enqueueDone <- true
	}()

	timer := time.NewTimer(10 * time.Second)
	defer timer.Stop()
	select {
	case completed := <-enqueueDone:
		require.True(t, completed)
	case <-timer.C:
		close(stopCh)
		t.Fatal("local activity task submission blocked without a consumer")
	}

	for i := range tasks {
		if received := tunnel.getTask(); received != &tasks[i] {
			t.Fatalf("getTask() returned task %p, want %p", received, &tasks[i])
		}
		require.Nil(t, tasks[i].nextQueuedTask)
	}
	require.Nil(t, tunnel.taskQueueHead)
	require.Nil(t, tunnel.taskQueueTail)
}

func TestLocalActivityTunnelTaskQueuePreservesOrder(t *testing.T) {
	stopCh := make(chan struct{})
	defer close(stopCh)
	tunnel := newLocalActivityTunnel(stopCh)
	tasks := make([]*localActivityTask, 32)
	for i := range tasks {
		tasks[i] = &localActivityTask{}
	}

	for _, task := range tasks[:16] {
		require.True(t, tunnel.sendTask(task))
	}
	for _, task := range tasks[:10] {
		require.Same(t, task, tunnel.getTask())
	}
	for _, task := range tasks[16:] {
		require.True(t, tunnel.sendTask(task))
	}
	for _, task := range tasks[10:] {
		require.Same(t, task, tunnel.getTask())
		require.Nil(t, task.nextQueuedTask)
	}
	require.Nil(t, tunnel.taskQueueHead)
	require.Nil(t, tunnel.taskQueueTail)

	require.True(t, tunnel.sendTask(tasks[0]))
	require.Same(t, tasks[0], tunnel.getTask())
	require.Nil(t, tasks[0].nextQueuedTask)
}

func (wth *countingTaskHandler) ProcessWorkflowTask(
	task *workflowTask,
	wfctx *workflowExecutionContextImpl,
	hb workflowTaskHeartbeatFunc,
) (*workflowTaskCompletion, error) {
	wth.ProcessWorkflowTaskInvocationCount.Add(1)
	return wth.WorkflowTaskHandler.ProcessWorkflowTask(task, wfctx, hb)
}

func TestPollRequestsIncludeWorkerControlTaskQueue(t *testing.T) {
	t.Parallel()

	ctrl := gomock.NewController(t)
	service := workflowservicemock.NewMockWorkflowServiceClient(ctrl)
	const (
		namespace    = "test-ns"
		taskQueue    = "test-task-queue"
		identity     = "test-worker"
		controlQueue = "temporal-sys/worker-commands/test-ns/grouping-key"
	)

	hw := &sharedNamespaceWorker{workerControlTaskQueue: controlQueue}
	for _, state := range []string{"disabled", "not started", "running", "stopped"} {
		t.Run(state, func(t *testing.T) {
			var namespaceWorker *sharedNamespaceWorker
			expectedQueue := ""
			if state != "disabled" {
				namespaceWorker = hw
			}
			hw.workerCommandsRunning.Store(state == "running")
			if state == "running" {
				expectedQueue = controlQueue
			}

			service.EXPECT().PollWorkflowTaskQueue(gomock.Any(), gomock.Any(), gomock.Any()).
				DoAndReturn(func(_ context.Context, req *workflowservice.PollWorkflowTaskQueueRequest, _ ...grpc.CallOption) (*workflowservice.PollWorkflowTaskQueueResponse, error) {
					require.Equal(t, expectedQueue, req.WorkerControlTaskQueue)
					require.Equal(t, taskQueue, req.TaskQueue.GetName())
					return &workflowservice.PollWorkflowTaskQueueResponse{}, nil
				})

			base := basePoller{
				metricsHandler:  metrics.NopHandler,
				workerBuildID:   "test-build-id",
				namespaceWorker: namespaceWorker,
			}
			wtp := &workflowTaskPoller{
				basePoller:            base,
				mode:                  NonSticky,
				namespace:             namespace,
				taskQueueName:         taskQueue,
				identity:              identity,
				service:               service,
				logger:                ilog.NewDefaultLogger(),
				numNormalPollerMetric: newNumPollerMetric(metrics.NopHandler, metrics.PollerTypeWorkflowTask),
			}
			_, err := wtp.poll(t.Context(), pollerGroupLease{})
			require.NoError(t, err)

			service.EXPECT().PollActivityTaskQueue(gomock.Any(), gomock.Any(), gomock.Any()).
				DoAndReturn(func(_ context.Context, req *workflowservice.PollActivityTaskQueueRequest, _ ...grpc.CallOption) (*workflowservice.PollActivityTaskQueueResponse, error) {
					require.Equal(t, expectedQueue, req.WorkerControlTaskQueue)
					require.Equal(t, taskQueue, req.TaskQueue.GetName())
					return &workflowservice.PollActivityTaskQueueResponse{}, nil
				})

			atp := &activityTaskPoller{
				basePoller:      base,
				namespace:       namespace,
				taskQueueName:   taskQueue,
				identity:        identity,
				service:         service,
				logger:          ilog.NewDefaultLogger(),
				numPollerMetric: newNumPollerMetric(metrics.NopHandler, metrics.PollerTypeActivityTask),
			}
			_, err = atp.poll(t.Context(), pollerGroupLease{})
			require.NoError(t, err)
		})
	}
}

func TestReportGrpcMessageTooLargeQueryForwardsPollerGroupID(t *testing.T) {
	t.Parallel()

	ctrl := gomock.NewController(t)
	service := workflowservicemock.NewMockWorkflowServiceClient(ctrl)
	const pollerGroupID = "poller-group"

	service.EXPECT().RespondQueryTaskCompleted(gomock.Any(), gomock.Any(), gomock.Any()).
		DoAndReturn(func(_ context.Context, req *workflowservice.RespondQueryTaskCompletedRequest, _ ...grpc.CallOption) (*workflowservice.RespondQueryTaskCompletedResponse, error) {
			require.Equal(t, pollerGroupID, req.GetPollerGroupId())
			require.Equal(t, enumspb.QUERY_RESULT_TYPE_FAILED, req.GetCompletedType())
			require.Equal(t, enumspb.WORKFLOW_TASK_FAILED_CAUSE_GRPC_MESSAGE_TOO_LARGE, req.GetCause())
			return &workflowservice.RespondQueryTaskCompletedResponse{}, nil
		})

	processor := &workflowTaskProcessor{
		basePoller:       basePoller{metricsHandler: metrics.NopHandler},
		namespace:        "test-namespace",
		service:          service,
		logger:           ilog.NewDefaultLogger(),
		failureConverter: GetDefaultFailureConverter(),
	}
	task := &workflowservice.PollWorkflowTaskQueueResponse{
		TaskToken:     []byte("task-token"),
		PollerGroupId: pollerGroupID,
	}
	taskCompletion := &workflowTaskCompletion{
		rawRequest: &workflowservice.RespondQueryTaskCompletedRequest{},
	}

	emitFailMetric, err := processor.reportGrpcMessageTooLarge(
		t.Context(),
		taskCompletion,
		task,
		errors.New("message too large"),
	)
	require.NoError(t, err)
	require.False(t, emitFailMetric)
}

func TestFixedActivityPollerPublishesPollerGroupsToSharedStore(t *testing.T) {
	t.Parallel()

	ctrl := gomock.NewController(t)
	service := workflowservicemock.NewMockWorkflowServiceClient(ctrl)
	const groupID = "poller-group"
	groupStore := newPollerGroupSnapshotStore()

	service.EXPECT().PollActivityTaskQueue(gomock.Any(), gomock.Any(), gomock.Any()).
		DoAndReturn(func(_ context.Context, req *workflowservice.PollActivityTaskQueueRequest, _ ...grpc.CallOption) (*workflowservice.PollActivityTaskQueueResponse, error) {
			require.Empty(t, req.GetPollerGroupId(), "fixed poller should remain ungrouped")
			return &workflowservice.PollActivityTaskQueueResponse{
				PollerGroupsInfo: testPollerGroupsInfo(1, []*taskqueuepb.PollerGroupInfo{{Id: groupID, Weight: 1}}),
			}, nil
		})

	poller := &activityTaskPoller{
		basePoller: basePoller{
			metricsHandler:           metrics.NopHandler,
			pollerGroupSnapshotStore: groupStore,
		},
		service:         service,
		numPollerMetric: newNumPollerMetric(metrics.NopHandler, metrics.PollerTypeActivityTask),
	}
	_, err := poller.poll(t.Context(), pollerGroupLease{})
	require.NoError(t, err)

	internalManager := newPollerGroupManager(groupStore)
	lease := internalManager.reserve()
	defer lease.release()
	require.Equal(t, groupID, lease.groupIDOrEmpty())
}

func TestPollWithoutGroupStore(t *testing.T) {
	t.Parallel()

	ctrl := gomock.NewController(t)
	service := workflowservicemock.NewMockWorkflowServiceClient(ctrl)
	service.EXPECT().PollActivityTaskQueue(gomock.Any(), gomock.Any(), gomock.Any()).
		Return(&workflowservice.PollActivityTaskQueueResponse{
			PollerGroupsInfo: testPollerGroupsInfo(1, []*taskqueuepb.PollerGroupInfo{{Id: "group", Weight: 1}}),
		}, nil)

	poller := &activityTaskPoller{
		basePoller:      basePoller{metricsHandler: metrics.NopHandler},
		service:         service,
		numPollerMetric: newNumPollerMetric(metrics.NopHandler, metrics.PollerTypeActivityTask),
	}
	_, err := poller.poll(t.Context(), pollerGroupLease{})
	require.NoError(t, err)
}

func TestFixedNexusPollerUsesEmptyLease(t *testing.T) {
	t.Parallel()

	ctrl := gomock.NewController(t)
	service := workflowservicemock.NewMockWorkflowServiceClient(ctrl)
	service.EXPECT().PollNexusTaskQueue(gomock.Any(), gomock.Any(), gomock.Any()).
		DoAndReturn(func(_ context.Context, req *workflowservice.PollNexusTaskQueueRequest, _ ...grpc.CallOption) (*workflowservice.PollNexusTaskQueueResponse, error) {
			require.Empty(t, req.GetPollerGroupId())
			return &workflowservice.PollNexusTaskQueueResponse{}, nil
		})

	poller := &nexusTaskPoller{
		basePoller: basePoller{
			metricsHandler:           metrics.NopHandler,
			pollerGroupSnapshotStore: newPollerGroupSnapshotStore(),
		},
		service:         service,
		numPollerMetric: newNumPollerMetric(metrics.NopHandler, metrics.PollerTypeNexusTask),
	}
	_, err := poller.poll(t.Context(), pollerGroupLease{})
	require.NoError(t, err)
}

func TestActivityPollUsesPreReservedPollerGroup(t *testing.T) {
	t.Parallel()

	ctrl := gomock.NewController(t)
	service := workflowservicemock.NewMockWorkflowServiceClient(ctrl)
	pollerGroups := newTestPollerGroupManager()
	pollerGroups.updateGroups(testPollerGroupsInfo(1, []*taskqueuepb.PollerGroupInfo{
		{Id: "old-group", Weight: 1},
	}))
	lease := pollerGroups.reserve()
	defer lease.release()
	pollerGroups.updateGroups(testPollerGroupsInfo(2, []*taskqueuepb.PollerGroupInfo{
		{Id: "new-group", Weight: 1},
	}))

	service.EXPECT().PollActivityTaskQueue(gomock.Any(), gomock.Any(), gomock.Any()).
		DoAndReturn(func(_ context.Context, req *workflowservice.PollActivityTaskQueueRequest, _ ...grpc.CallOption) (*workflowservice.PollActivityTaskQueueResponse, error) {
			require.Equal(t, "old-group", req.GetPollerGroupId())
			return &workflowservice.PollActivityTaskQueueResponse{}, nil
		})

	poller := &activityTaskPoller{
		basePoller: basePoller{
			metricsHandler: metrics.NopHandler,
			workerBuildID:  "test-build-id",
		},
		service:         service,
		numPollerMetric: newNumPollerMetric(metrics.NopHandler, metrics.PollerTypeActivityTask),
		pollerGroups:    pollerGroups,
	}
	_, err := poller.PollTask(lease)
	require.NoError(t, err)
}

func TestWorkflowPollUsesPreReservedRunnerQueueKind(t *testing.T) {
	t.Parallel()

	ctrl := gomock.NewController(t)
	service := workflowservicemock.NewMockWorkflowServiceClient(ctrl)
	const (
		namespace       = "test-ns"
		taskQueue       = "test-task-queue"
		requestGroupID  = "request-group"
		responseGroupID = "response-group"
	)
	groupStore := newPollerGroupSnapshotStore()
	groupStore.updateGroups(testPollerGroupsInfo(1, []*taskqueuepb.PollerGroupInfo{
		{Id: requestGroupID, Weight: 1},
		{Id: responseGroupID, Weight: 0},
	}))
	balancer := newTestWorkflowAutoscalingBalancer(4)
	balancer.groupStore = groupStore
	lease, err := balancer.acquire(t.Context(), enumspb.TASK_QUEUE_KIND_STICKY)
	require.NoError(t, err)
	defer lease.release()

	service.EXPECT().PollWorkflowTaskQueue(gomock.Any(), gomock.Any(), gomock.Any()).
		DoAndReturn(func(_ context.Context, req *workflowservice.PollWorkflowTaskQueueRequest, _ ...grpc.CallOption) (*workflowservice.PollWorkflowTaskQueueResponse, error) {
			require.Equal(t, requestGroupID, req.GetPollerGroupId())
			require.Equal(t, enumspb.TASK_QUEUE_KIND_STICKY, req.GetTaskQueue().GetKind())
			return &workflowservice.PollWorkflowTaskQueueResponse{
				PollerGroupId:    responseGroupID,
				BacklogCountHint: 2,
			}, nil
		})

	poller := &workflowTaskPoller{
		basePoller: basePoller{
			metricsHandler:  metrics.NopHandler,
			workerBuildID:   "test-build-id",
			pollTimeTracker: &pollTimeTracker{},
		},
		mode:                  Sticky,
		namespace:             namespace,
		taskQueueName:         taskQueue,
		service:               service,
		logger:                ilog.NewDefaultLogger(),
		stickyUUID:            "sticky-worker",
		stickyCacheSize:       1,
		autoscalingBalancer:   balancer,
		numNormalPollerMetric: newNumPollerMetric(metrics.NopHandler, metrics.PollerTypeWorkflowTask),
		numStickyPollerMetric: newNumPollerMetric(metrics.NopHandler, metrics.PollerTypeWorkflowStickyTask),
	}

	task, err := poller.PollTask(lease)
	require.NoError(t, err)
	require.True(t, task.isEmpty())
	require.Zero(t, balancer.groups[requestGroupID].stickyBacklog)
	require.Equal(t, int64(2), balancer.groups[responseGroupID].stickyBacklog)
}

func TestWorkflowPollRejectsLeaseFromDifferentManager(t *testing.T) {
	t.Parallel()

	pollerGroups := newTestPollerGroupManager()
	poller := &workflowTaskPoller{
		mode:         NonSticky,
		pollerGroups: pollerGroups,
	}

	_, err := poller.poll(t.Context(), pollerGroupLease{
		owner: newTestPollerGroupManager(),
	})
	require.EqualError(t, err, "workflow poller-group lease belongs to a different manager")
}

func TestWorkflowStickyBacklogTracksPollerGroups(t *testing.T) {
	groupStore := newPollerGroupSnapshotStore()
	groupStore.updateGroups(testPollerGroupsInfo(1, []*taskqueuepb.PollerGroupInfo{
		{Id: "group-a", Weight: 1},
		{Id: "group-b", Weight: 1},
	}))
	balancer := newTestWorkflowAutoscalingBalancer(3)
	balancer.groupStore = groupStore
	poller := &workflowTaskPoller{
		mode:                Sticky,
		stickyCacheSize:     1,
		autoscalingBalancer: balancer,
	}

	poller.updateBacklog(enumspb.TASK_QUEUE_KIND_STICKY, "group-a", 1)
	poller.updateBacklog(enumspb.TASK_QUEUE_KIND_STICKY, "group-b", 2)
	require.Equal(t, int64(1), balancer.groups["group-a"].stickyBacklog)
	require.Equal(t, int64(2), balancer.groups["group-b"].stickyBacklog)

	poller.updateBacklog(enumspb.TASK_QUEUE_KIND_STICKY, "group-a", 0)
	require.Zero(t, balancer.groups["group-a"].stickyBacklog)
	require.Equal(t, int64(2), balancer.groups["group-b"].stickyBacklog)
}

func TestWorkflowUngroupedPollErrorClearsStickyBacklog(t *testing.T) {
	ctrl := gomock.NewController(t)
	service := workflowservicemock.NewMockWorkflowServiceClient(ctrl)
	pollErr := errors.New("poll failed")
	firstPoll := service.EXPECT().PollWorkflowTaskQueue(gomock.Any(), gomock.Any(), gomock.Any()).
		DoAndReturn(func(_ context.Context, req *workflowservice.PollWorkflowTaskQueueRequest, _ ...grpc.CallOption) (*workflowservice.PollWorkflowTaskQueueResponse, error) {
			// The backlog hint initially selects the sticky queue.
			require.Equal(t, enumspb.TASK_QUEUE_KIND_STICKY, req.GetTaskQueue().GetKind())
			return nil, pollErr
		})
	service.EXPECT().PollWorkflowTaskQueue(gomock.Any(), gomock.Any(), gomock.Any()).
		After(firstPoll).
		DoAndReturn(func(_ context.Context, req *workflowservice.PollWorkflowTaskQueueRequest, _ ...grpc.CallOption) (*workflowservice.PollWorkflowTaskQueueResponse, error) {
			// Clearing the hint lets pending-poll balancing select normal.
			require.Equal(t, enumspb.TASK_QUEUE_KIND_NORMAL, req.GetTaskQueue().GetKind())
			return &workflowservice.PollWorkflowTaskQueueResponse{}, nil
		})

	poller := &workflowTaskPoller{
		basePoller: basePoller{
			metricsHandler: metrics.NopHandler,
			workerBuildID:  "test-build-id",
		},
		mode:                   Mixed,
		taskQueueName:          "task-queue",
		service:                service,
		stickyCacheSize:        1,
		stickyUUID:             "sticky-worker",
		mixedStickyBacklog:     3,
		pendingStickyPollCount: 1,
		numNormalPollerMetric:  newNumPollerMetric(metrics.NopHandler, metrics.PollerTypeWorkflowTask),
		numStickyPollerMetric:  newNumPollerMetric(metrics.NopHandler, metrics.PollerTypeWorkflowStickyTask),
	}

	_, err := poller.poll(t.Context(), pollerGroupLease{})
	// The sticky poll returns its service error.
	require.ErrorIs(t, err, pollErr)

	_, err = poller.poll(t.Context(), pollerGroupLease{})
	// The following normal poll succeeds.
	require.NoError(t, err)
}

func TestWorkflowSimpleMaximumEmptyPollClearsStickyBacklog(t *testing.T) {
	ctrl := gomock.NewController(t)
	service := workflowservicemock.NewMockWorkflowServiceClient(ctrl)
	firstPoll := service.EXPECT().PollWorkflowTaskQueue(gomock.Any(), gomock.Any(), gomock.Any()).
		DoAndReturn(func(_ context.Context, req *workflowservice.PollWorkflowTaskQueueRequest, _ ...grpc.CallOption) (*workflowservice.PollWorkflowTaskQueueResponse, error) {
			// The backlog hint initially selects the sticky queue.
			require.Equal(t, enumspb.TASK_QUEUE_KIND_STICKY, req.GetTaskQueue().GetKind())
			return &workflowservice.PollWorkflowTaskQueueResponse{BacklogCountHint: 3}, nil
		})
	service.EXPECT().PollWorkflowTaskQueue(gomock.Any(), gomock.Any(), gomock.Any()).
		After(firstPoll).
		DoAndReturn(func(_ context.Context, req *workflowservice.PollWorkflowTaskQueueRequest, _ ...grpc.CallOption) (*workflowservice.PollWorkflowTaskQueueResponse, error) {
			// Empty polls clear the hint so pending-poll balancing selects normal.
			require.Equal(t, enumspb.TASK_QUEUE_KIND_NORMAL, req.GetTaskQueue().GetKind())
			return &workflowservice.PollWorkflowTaskQueueResponse{}, nil
		})

	poller := &workflowTaskPoller{
		basePoller: basePoller{
			metricsHandler: metrics.NopHandler,
			workerBuildID:  "test-build-id",
		},
		mode:                   Mixed,
		taskQueueName:          "task-queue",
		service:                service,
		stickyCacheSize:        1,
		stickyUUID:             "sticky-worker",
		mixedStickyBacklog:     3,
		pendingStickyPollCount: 1,
		numNormalPollerMetric:  newNumPollerMetric(metrics.NopHandler, metrics.PollerTypeWorkflowTask),
		numStickyPollerMetric:  newNumPollerMetric(metrics.NopHandler, metrics.PollerTypeWorkflowStickyTask),
	}

	_, err := poller.poll(t.Context(), pollerGroupLease{})
	// The empty sticky poll succeeds despite its positive backlog hint.
	require.NoError(t, err)

	_, err = poller.poll(t.Context(), pollerGroupLease{})
	// The following normal poll succeeds.
	require.NoError(t, err)
}

func TestWorkflowAutoscalingPollErrorRetainsUngroupedStickyBacklog(t *testing.T) {
	ctrl := gomock.NewController(t)
	service := workflowservicemock.NewMockWorkflowServiceClient(ctrl)
	service.EXPECT().PollWorkflowTaskQueue(gomock.Any(), gomock.Any(), gomock.Any()).
		Return(nil, errors.New("poll failed"))

	balancer := newTestWorkflowAutoscalingBalancer(2)
	balancer.setStickyBacklog(3)
	poller := &workflowTaskPoller{
		basePoller: basePoller{
			metricsHandler: metrics.NopHandler,
			workerBuildID:  "test-build-id",
		},
		mode:                  Sticky,
		taskQueueName:         "task-queue",
		service:               service,
		stickyCacheSize:       1,
		autoscalingBalancer:   balancer,
		numStickyPollerMetric: newNumPollerMetric(metrics.NopHandler, metrics.PollerTypeWorkflowStickyTask),
	}
	lease, err := balancer.acquire(t.Context(), enumspb.TASK_QUEUE_KIND_STICKY)
	require.NoError(t, err)
	defer lease.release()

	_, err = poller.poll(t.Context(), lease)
	require.EqualError(t, err, "poll failed")
	require.Equal(t, int64(3), balancer.ungroupedStickyBacklog)
}

func TestWorkflowPollErrorRetainsStickyBacklog(t *testing.T) {
	ctrl := gomock.NewController(t)
	service := workflowservicemock.NewMockWorkflowServiceClient(ctrl)
	service.EXPECT().PollWorkflowTaskQueue(gomock.Any(), gomock.Any(), gomock.Any()).
		Return(nil, errors.New("poll failed"))

	groupStore := newPollerGroupSnapshotStore()
	groupStore.updateGroups(testPollerGroupsInfo(1, []*taskqueuepb.PollerGroupInfo{
		{Id: "group-a", Weight: 1},
	}))
	balancer := newTestWorkflowAutoscalingBalancer(2)
	balancer.groupStore = groupStore
	balancer.setStickyGroupBacklog("group-a", 3)
	poller := &workflowTaskPoller{
		basePoller: basePoller{
			metricsHandler:  metrics.NopHandler,
			workerBuildID:   "test-build-id",
			pollTimeTracker: &pollTimeTracker{},
		},
		mode:                  Sticky,
		taskQueueName:         "task-queue",
		service:               service,
		stickyCacheSize:       1,
		autoscalingBalancer:   balancer,
		numStickyPollerMetric: newNumPollerMetric(metrics.NopHandler, metrics.PollerTypeWorkflowStickyTask),
	}
	lease, err := balancer.acquire(t.Context(), enumspb.TASK_QUEUE_KIND_STICKY)
	require.NoError(t, err)
	defer lease.release()

	_, err = poller.poll(t.Context(), lease)
	require.EqualError(t, err, "poll failed")
	require.Equal(t, int64(3), balancer.groups["group-a"].stickyBacklog)
}

// This test simulates a namespace going from non-MCN to MCN
func TestWorkflowPollResponseSeedsPollerGroupsAfterUngroupedTaskPoll(t *testing.T) {
	t.Parallel()

	ctrl := gomock.NewController(t)
	service := workflowservicemock.NewMockWorkflowServiceClient(ctrl)
	const (
		namespace = "test-ns"
		taskQueue = "test-task-queue"
		identity  = "test-worker"
		groupID   = "poller-group-1"
	)

	now := timestamppb.Now()
	service.EXPECT().PollWorkflowTaskQueue(gomock.Any(), gomock.Any(), gomock.Any()).
		DoAndReturn(func(_ context.Context, req *workflowservice.PollWorkflowTaskQueueRequest, _ ...grpc.CallOption) (*workflowservice.PollWorkflowTaskQueueResponse, error) {
			require.Empty(t, req.GetPollerGroupId())
			require.Equal(t, enumspb.TASK_QUEUE_KIND_NORMAL, req.GetTaskQueue().GetKind())
			return &workflowservice.PollWorkflowTaskQueueResponse{
				TaskToken:         []byte("task-token"),
				WorkflowExecution: &commonpb.WorkflowExecution{WorkflowId: "workflow-id", RunId: "run-id"},
				WorkflowType:      &commonpb.WorkflowType{Name: "workflow-type"},
				ScheduledTime:     now,
				StartedTime:       now,
				PollerGroupId:     groupID,
				PollerGroupsInfo: testPollerGroupsInfo(1, []*taskqueuepb.PollerGroupInfo{
					{Id: groupID, Weight: 1},
				}),
			}, nil
		})
	service.EXPECT().PollWorkflowTaskQueue(gomock.Any(), gomock.Any(), gomock.Any()).
		DoAndReturn(func(_ context.Context, req *workflowservice.PollWorkflowTaskQueueRequest, _ ...grpc.CallOption) (*workflowservice.PollWorkflowTaskQueueResponse, error) {
			require.Equal(t, groupID, req.GetPollerGroupId())
			require.Equal(t, enumspb.TASK_QUEUE_KIND_NORMAL, req.GetTaskQueue().GetKind())
			return &workflowservice.PollWorkflowTaskQueueResponse{}, nil
		})

	pollerGroups := newTestPollerGroupManager()
	wtp := &workflowTaskPoller{
		basePoller: basePoller{
			metricsHandler:           metrics.NopHandler,
			workerBuildID:            "test-build-id",
			pollTimeTracker:          &pollTimeTracker{},
			pollerGroupSnapshotStore: pollerGroups.groupStore,
		},
		mode:                  NonSticky,
		namespace:             namespace,
		taskQueueName:         taskQueue,
		identity:              identity,
		service:               service,
		logger:                ilog.NewDefaultLogger(),
		pollerGroups:          pollerGroups,
		numNormalPollerMetric: newNumPollerMetric(metrics.NopHandler, metrics.PollerTypeWorkflowTask),
		numStickyPollerMetric: newNumPollerMetric(metrics.NopHandler, metrics.PollerTypeWorkflowStickyTask),
	}

	firstLease := pollerGroups.reserve()
	task, err := wtp.poll(t.Context(), firstLease)
	firstLease.release()
	require.NoError(t, err)
	require.NotNil(t, task)
	require.Equal(t, []byte("task-token"), task.(*workflowTask).task.GetTaskToken())

	secondLease := pollerGroups.reserve()
	_, err = wtp.poll(t.Context(), secondLease)
	secondLease.release()
	require.NoError(t, err)
}

func TestWorkflowPollEmptyPollerGroupsClearsKnownPollerGroups(t *testing.T) {
	t.Parallel()

	ctrl := gomock.NewController(t)
	service := workflowservicemock.NewMockWorkflowServiceClient(ctrl)
	const (
		namespace = "test-ns"
		taskQueue = "test-task-queue"
		identity  = "test-worker"
		groupID   = "poller-group"
	)

	pollerGroups := newTestPollerGroupManager()
	pollerGroups.updateGroups(testPollerGroupsInfo(1, []*taskqueuepb.PollerGroupInfo{
		{Id: groupID, Weight: 1},
	}))

	service.EXPECT().PollWorkflowTaskQueue(gomock.Any(), gomock.Any(), gomock.Any()).
		DoAndReturn(func(_ context.Context, req *workflowservice.PollWorkflowTaskQueueRequest, _ ...grpc.CallOption) (*workflowservice.PollWorkflowTaskQueueResponse, error) {
			require.Equal(t, groupID, req.GetPollerGroupId())
			require.Equal(t, enumspb.TASK_QUEUE_KIND_NORMAL, req.GetTaskQueue().GetKind())
			return &workflowservice.PollWorkflowTaskQueueResponse{
				PollerGroupsInfo: testPollerGroupsInfo(2, nil),
			}, nil
		})
	service.EXPECT().PollWorkflowTaskQueue(gomock.Any(), gomock.Any(), gomock.Any()).
		DoAndReturn(func(_ context.Context, req *workflowservice.PollWorkflowTaskQueueRequest, _ ...grpc.CallOption) (*workflowservice.PollWorkflowTaskQueueResponse, error) {
			require.Empty(t, req.GetPollerGroupId())
			require.Equal(t, enumspb.TASK_QUEUE_KIND_NORMAL, req.GetTaskQueue().GetKind())
			return &workflowservice.PollWorkflowTaskQueueResponse{}, nil
		})

	wtp := &workflowTaskPoller{
		basePoller: basePoller{
			metricsHandler:           metrics.NopHandler,
			workerBuildID:            "test-build-id",
			pollTimeTracker:          &pollTimeTracker{},
			pollerGroupSnapshotStore: pollerGroups.groupStore,
		},
		mode:                  NonSticky,
		namespace:             namespace,
		taskQueueName:         taskQueue,
		identity:              identity,
		service:               service,
		logger:                ilog.NewDefaultLogger(),
		pollerGroups:          pollerGroups,
		numNormalPollerMetric: newNumPollerMetric(metrics.NopHandler, metrics.PollerTypeWorkflowTask),
		numStickyPollerMetric: newNumPollerMetric(metrics.NopHandler, metrics.PollerTypeWorkflowStickyTask),
	}

	firstLease := pollerGroups.reserve()
	task, err := wtp.poll(t.Context(), firstLease)
	firstLease.release()
	require.NoError(t, err)
	require.True(t, task.isEmpty())

	secondLease := pollerGroups.reserve()
	task, err = wtp.poll(t.Context(), secondLease)
	secondLease.release()
	require.NoError(t, err)
	require.True(t, task.isEmpty())
}

func TestWFTRacePrevention(t *testing.T) {
	params := workerExecutionParameters{cache: newTestWorkerCache(t)}
	ensureRequiredParams(&params)
	var (
		taskQueue    = taskqueuepb.TaskQueue{Name: t.Name() + "task-queue"}
		startedAttrs = historypb.WorkflowExecutionStartedEventAttributes{
			TaskQueue: &taskQueue,
		}
		startedEvent     = createTestEventWorkflowExecutionStarted(1, &startedAttrs)
		history          = historypb.History{Events: []*historypb.HistoryEvent{startedEvent}}
		runID            = t.Name() + "-run-id"
		wfID             = t.Name() + "-workflow-id"
		wfe              = commonpb.WorkflowExecution{RunId: runID, WorkflowId: wfID}
		wfType           = commonpb.WorkflowType{Name: t.Name() + "-workflow-type"}
		ctrl             = gomock.NewController(t)
		client           = workflowservicemock.NewMockWorkflowServiceClient(ctrl)
		resultsChan      = make(chan error, 2)
		innerTaskHandler = newWorkflowTaskHandler(params, nil, newRegistry())
		taskHandler      = &countingTaskHandler{WorkflowTaskHandler: innerTaskHandler}
		contextManager   = taskHandler
		codec            = binary.LittleEndian
		completionChans  = []chan struct{}{make(chan struct{}), make(chan struct{})}
		pollResp0        = workflowservice.PollWorkflowTaskQueueResponse{
			Attempt:           1,
			WorkflowExecution: &wfe,
			WorkflowType:      &wfType,
			History:           &history,
			// encode the task pseudo-ID into the token; 0 here and 1 for
			// pollResp1 below. The mock will use this as an index into
			// `completionChans` (above) to get a task-specific control channel.
			TaskToken: codec.AppendUint32(nil, 0),
		}
		pollResp1 = workflowservice.PollWorkflowTaskQueueResponse{
			Attempt:           1,
			WorkflowExecution: &wfe,
			WorkflowType:      &wfType,
			History:           &history,
			TaskToken:         codec.AppendUint32(nil, 1),
		}
		task0 = workflowTask{task: &pollResp0}
		task1 = workflowTask{task: &pollResp1}
	)

	t.Log("Didn't register any workflows so expect both future WFTs to " +
		"end up calling RespondWorkflowTaskFailed")
	client.EXPECT().RespondWorkflowTaskFailed(gomock.Any(), gomock.Any()).
		Times(2).
		DoAndReturn(func(
			_ context.Context,
			req *workflowservice.RespondWorkflowTaskFailedRequest,
			_ ...grpc.CallOption,
		) (*workflowservice.RespondWorkflowTaskFailedResponse, error) {
			// find the appropriate channel for this task - the index is encoded
			// into the TaskToken
			ch := completionChans[int(codec.Uint32(req.TaskToken))]
			<-ch
			// these two reads ^v allow the test code to capture a task processing
			// goroutine exactly here
			<-ch
			return &workflowservice.RespondWorkflowTaskFailedResponse{}, nil
		})

	poller := newWorkflowTaskProcessor(taskHandler, contextManager, client, params, uuid.NewString())

	t.Log("Issue task0")
	go func() { resultsChan <- poller.processWorkflowTask(&task0) }()

	completionChans[0] <- struct{}{}
	require.EqualValues(t, 1, taskHandler.ProcessWorkflowTaskInvocationCount.Load(),
		"TaskHandler.ProcessWorkflowTask should have been called once")
	t.Log("task0 has called TaskHandler.ProcessWorkflowTask and is blocked " +
		"in the mock RespondWorkflowTaskFailed")

	t.Log("Issue task1")
	go func() { resultsChan <- poller.processWorkflowTask(&task1) }()

	require.EqualValues(t, 1, taskHandler.ProcessWorkflowTaskInvocationCount.Load(),
		"TaskHandler.ProcessWorkflowTask should only have been called once")

	t.Log("Unblock task0 allowing poller.processWorkflowTask to return")
	close(completionChans[0])
	require.NoError(t, <-resultsChan)

	t.Log("task1 should now proceed and block in the mock RespondWorkflowTaskFailed")
	completionChans[1] <- struct{}{}
	require.EqualValues(t, 2, taskHandler.ProcessWorkflowTaskInvocationCount.Load(),
		"TaskHandler.ProcessWorkflowTask should have been called twice")

	t.Log("Unblock task1 allowing poller.processWorkflowTask to return")
	close(completionChans[1])
	require.NoError(t, <-resultsChan)
}

func TestWFTCorruption(t *testing.T) {
	cache := newTestWorkerCache(t)
	params := workerExecutionParameters{cache: cache}
	ensureRequiredParams(&params)
	wfType := commonpb.WorkflowType{Name: t.Name() + "-workflow-type"}
	reg := newRegistry()
	reg.RegisterWorkflowWithOptions(func(ctx Context) error {
		return Await(ctx, func() bool {
			return false
		})
	}, RegisterWorkflowOptions{
		Name: wfType.Name,
	})
	var (
		taskQueue    = taskqueuepb.TaskQueue{Name: t.Name() + "task-queue"}
		startedAttrs = historypb.WorkflowExecutionStartedEventAttributes{
			TaskQueue: &taskQueue,
		}
		startedEvent     = createTestEventWorkflowExecutionStarted(1, &startedAttrs)
		history          = historypb.History{Events: []*historypb.HistoryEvent{startedEvent}}
		runID            = t.Name() + "-run-id"
		wfID             = t.Name() + "-workflow-id"
		wfe              = commonpb.WorkflowExecution{RunId: runID, WorkflowId: wfID}
		ctrl             = gomock.NewController(t)
		client           = workflowservicemock.NewMockWorkflowServiceClient(ctrl)
		innerTaskHandler = newWorkflowTaskHandler(params, nil, reg)
		taskHandler      = &countingTaskHandler{WorkflowTaskHandler: innerTaskHandler}
		contextManager   = taskHandler
		completionChans  = []chan struct{}{make(chan struct{}), make(chan struct{})}
		codec            = binary.LittleEndian
		pollResp0        = workflowservice.PollWorkflowTaskQueueResponse{
			Attempt:           1,
			WorkflowExecution: &wfe,
			WorkflowType:      &wfType,
			History:           &history,
			// encode the task pseudo-ID into the token; 0 here and 1 for
			// pollResp1 below. The mock will use this as an index into
			// `completionChans` (above) to get a task-specific control channel.
			TaskToken: codec.AppendUint32(nil, 0),
		}
		task0 = workflowTask{task: &pollResp0}
	)

	// Return an error on respond workflow task complete, the SDK should flush the workflow from cache
	client.EXPECT().RespondWorkflowTaskCompleted(gomock.Any(), gomock.Any()).
		DoAndReturn(func(
			_ context.Context,
			req *workflowservice.RespondWorkflowTaskCompletedRequest,
			_ ...grpc.CallOption,
		) (*workflowservice.RespondWorkflowTaskCompletedResponse, error) {
			// find the appropriate channel for this task - the index is encoded
			// into the TaskToken
			ch := completionChans[int(codec.Uint32(req.TaskToken))]
			<-ch
			// these two reads ^v allow the test code to capture a task processing
			// goroutine exactly here
			<-ch
			return nil, errors.New("Failure responding to workflow task")
		})

	poller := newWorkflowTaskProcessor(taskHandler, contextManager, client, params, uuid.NewString())
	processTaskDone := make(chan struct{})
	go func() {
		require.Error(t, poller.processWorkflowTask(&task0))
		close(processTaskDone)
	}()
	completionChans[0] <- struct{}{}
	// Until RespondWorkflowTaskCompleted returns an error the workflow should be in cache
	require.True(t, cache.getWorkflowCache().Exist(runID))
	close(completionChans[0])
	<-processTaskDone
	// Workflow should not be in cache
	require.Nil(t, cache.getWorkflowContext(runID))
}

func TestWFTReset(t *testing.T) {
	cache := newTestWorkerCache(t)
	params := workerExecutionParameters{
		cache: cache,
	}
	ensureRequiredParams(&params)
	wfType := commonpb.WorkflowType{Name: t.Name() + "-workflow-type"}
	reg := newRegistry()
	reg.RegisterWorkflowWithOptions(func(ctx Context) error {
		_ = SetUpdateHandler(ctx, "update", func(ctx Context) error {
			return nil
		}, UpdateHandlerOptions{
			Validator: func(ctx Context) error {
				return errors.New("rejecting for test")
			},
		})
		_ = Sleep(ctx, time.Second)
		return Sleep(ctx, time.Second)
	}, RegisterWorkflowOptions{
		Name: wfType.Name,
	})
	var (
		taskQueue = taskqueuepb.TaskQueue{Name: t.Name() + "task-queue"}
		history0  = historypb.History{Events: []*historypb.HistoryEvent{
			createTestEventWorkflowExecutionStarted(1, &historypb.WorkflowExecutionStartedEventAttributes{
				TaskQueue: &taskQueue,
			}),
			createTestEventWorkflowTaskScheduled(2, &historypb.WorkflowTaskScheduledEventAttributes{
				TaskQueue:           &taskQueue,
				StartToCloseTimeout: &durationpb.Duration{Seconds: 10},
				Attempt:             1,
			}),
			createTestEventWorkflowTaskStarted(3),
			createTestEventWorkflowTaskCompleted(4, &historypb.WorkflowTaskCompletedEventAttributes{
				ScheduledEventId: 2,
				StartedEventId:   3,
			}),
			createTestEventTimerStarted(5, 5),
			createTestEventWorkflowTaskScheduled(6, &historypb.WorkflowTaskScheduledEventAttributes{
				TaskQueue:           &taskQueue,
				StartToCloseTimeout: &durationpb.Duration{Seconds: 10},
				Attempt:             1,
			}),
			createTestEventWorkflowTaskStarted(7),
		}}
		messages = []*protocolpb.Message{
			createTestProtocolMessageUpdateRequest("test-update", 6, &update.Request{
				Meta: &update.Meta{
					UpdateId: "test-update",
				},
				Input: &update.Input{
					Name: "update",
				},
			}),
		}
		history1 = historypb.History{Events: []*historypb.HistoryEvent{
			createTestEventWorkflowTaskCompleted(4, &historypb.WorkflowTaskCompletedEventAttributes{
				ScheduledEventId: 2,
				StartedEventId:   3,
			}),
			createTestEventTimerStarted(5, 5),
			createTestEventWorkflowTaskScheduled(6, &historypb.WorkflowTaskScheduledEventAttributes{
				TaskQueue:           &taskQueue,
				StartToCloseTimeout: &durationpb.Duration{Seconds: 10},
				Attempt:             1,
			}),
			createTestEventWorkflowTaskStarted(7),
		}}
		history2 = historypb.History{Events: []*historypb.HistoryEvent{
			createTestEventWorkflowTaskCompleted(4, &historypb.WorkflowTaskCompletedEventAttributes{
				ScheduledEventId: 2,
				StartedEventId:   3,
			}),
			createTestEventTimerStarted(5, 5),
			createTestEventTimerFired(6, 5),
			createTestEventWorkflowTaskScheduled(7, &historypb.WorkflowTaskScheduledEventAttributes{
				TaskQueue:           &taskQueue,
				StartToCloseTimeout: &durationpb.Duration{Seconds: 10},
				Attempt:             1,
			}),
			createTestEventWorkflowTaskStarted(8),
		}}
		runID            = t.Name() + "-run-id"
		wfID             = t.Name() + "-workflow-id"
		wfe              = commonpb.WorkflowExecution{RunId: runID, WorkflowId: wfID}
		ctrl             = gomock.NewController(t)
		client           = workflowservicemock.NewMockWorkflowServiceClient(ctrl)
		innerTaskHandler = newWorkflowTaskHandler(params, nil, reg)
		taskHandler      = &countingTaskHandler{WorkflowTaskHandler: innerTaskHandler}
		contextManager   = taskHandler
		pollResp0        = workflowservice.PollWorkflowTaskQueueResponse{
			Attempt:                1,
			WorkflowExecution:      &wfe,
			WorkflowType:           &wfType,
			History:                &history0,
			Messages:               messages,
			PreviousStartedEventId: 3,
		}
		task0     = workflowTask{task: &pollResp0}
		pollResp1 = workflowservice.PollWorkflowTaskQueueResponse{
			Attempt:                1,
			WorkflowExecution:      &wfe,
			WorkflowType:           &wfType,
			History:                &history1,
			PreviousStartedEventId: 3,
		}
		task1     = workflowTask{task: &pollResp1}
		pollResp2 = workflowservice.PollWorkflowTaskQueueResponse{
			Attempt:                1,
			WorkflowExecution:      &wfe,
			WorkflowType:           &wfType,
			History:                &history2,
			PreviousStartedEventId: 3,
		}
		task2 = workflowTask{task: &pollResp2}
	)

	// Return a workflow task to reset the workflow to a previous state
	client.EXPECT().RespondWorkflowTaskCompleted(gomock.Any(), gomock.Any()).
		Return(&workflowservice.RespondWorkflowTaskCompletedResponse{
			ResetHistoryEventId: 3,
		}, nil).Times(3)
	// Return a workflow task to complete the workflow
	client.EXPECT().RespondWorkflowTaskCompleted(gomock.Any(), gomock.Any()).
		Return(&workflowservice.RespondWorkflowTaskCompletedResponse{}, nil)

	poller := newWorkflowTaskProcessor(taskHandler, contextManager, client, params, uuid.NewString())
	// Send a full history as part of the speculative WFT
	require.NoError(t, poller.processWorkflowTask(&task0))
	originalCachedExecution := cache.getWorkflowContext(runID)
	require.NotNil(t, originalCachedExecution)
	require.Equal(t, int64(3), originalCachedExecution.previousStartedEventID)
	require.Equal(t, int64(5), originalCachedExecution.lastHandledEventID)
	// Send some fake speculative WFTs to ensure the workflow is reset properly
	require.NoError(t, poller.processWorkflowTask(&task1))
	cachedExecution := cache.getWorkflowContext(runID)
	require.True(t, originalCachedExecution == cachedExecution)
	require.Equal(t, int64(3), cachedExecution.previousStartedEventID)
	require.Equal(t, int64(5), cachedExecution.lastHandledEventID)
	require.NoError(t, poller.processWorkflowTask(&task1))
	cachedExecution = cache.getWorkflowContext(runID)
	// Check the cached execution is the same as the original
	require.True(t, originalCachedExecution == cachedExecution)
	require.Equal(t, int64(3), cachedExecution.previousStartedEventID)
	require.Equal(t, int64(5), cachedExecution.lastHandledEventID)
	// Send a real WFT with new events
	require.NoError(t, poller.processWorkflowTask(&task2))
	cachedExecution = cache.getWorkflowContext(runID)
	require.True(t, originalCachedExecution == cachedExecution)
}

func TestSDKFlagsResentUntilRecorded(t *testing.T) {
	cache := newTestWorkerCache(t)
	params := workerExecutionParameters{cache: cache, capabilities: &metadataEnabled}
	ensureRequiredParams(&params)
	wfType := commonpb.WorkflowType{Name: t.Name() + "-workflow-type"}
	reg := newRegistry()
	reg.RegisterWorkflowWithOptions(func(ctx Context) error {
		signals := GetSignalChannel(ctx, "signal")
		signals.Receive(ctx, nil)
		signals.Receive(ctx, nil)
		signals.Receive(ctx, nil)
		return nil
	}, RegisterWorkflowOptions{Name: wfType.Name})

	const flag = uint32(SDKPriorityUpdateHandling)
	taskQueue := &taskqueuepb.TaskQueue{Name: t.Name() + "task-queue"}
	scheduled := func(eventID int64) *historypb.HistoryEvent {
		return createTestEventWorkflowTaskScheduled(eventID, &historypb.WorkflowTaskScheduledEventAttributes{TaskQueue: taskQueue})
	}
	completed := func(eventID int64, flags []uint32) *historypb.HistoryEvent {
		return createTestEventWorkflowTaskCompleted(eventID, &historypb.WorkflowTaskCompletedEventAttributes{
			ScheduledEventId: eventID - 2,
			StartedEventId:   eventID - 1,
			SdkMetadata:      &sdkpb.WorkflowTaskCompletedMetadata{LangUsedFlags: flags},
		})
	}
	ctrl := gomock.NewController(t)
	client := workflowservicemock.NewMockWorkflowServiceClient(ctrl)
	taskHandler := newWorkflowTaskHandler(params, nil, reg)
	poller := newWorkflowTaskProcessor(taskHandler, taskHandler, client, params, uuid.NewString())
	runID := t.Name() + "-run-id"

	// process runs a workflow task and returns the flags sent on its completion.
	process := func(previousStarted, resetEventID int64, messages []*protocolpb.Message, events ...*historypb.HistoryEvent) (flags []uint32) {
		client.EXPECT().RespondWorkflowTaskCompleted(gomock.Any(), gomock.Any(), gomock.Any()).DoAndReturn(
			func(_ context.Context, req *workflowservice.RespondWorkflowTaskCompletedRequest, _ ...grpc.CallOption) (*workflowservice.RespondWorkflowTaskCompletedResponse, error) {
				flags = req.GetSdkMetadata().GetLangUsedFlags()
				return &workflowservice.RespondWorkflowTaskCompletedResponse{ResetHistoryEventId: resetEventID}, nil
			})
		require.NoError(t, poller.processWorkflowTask(&workflowTask{task: &workflowservice.PollWorkflowTaskQueueResponse{
			Attempt:                1,
			WorkflowExecution:      &commonpb.WorkflowExecution{RunId: runID, WorkflowId: t.Name()},
			WorkflowType:           &wfType,
			History:                &historypb.History{Events: events},
			Messages:               messages,
			PreviousStartedEventId: previousStarted,
			StartedEventId:         events[len(events)-1].GetEventId(),
		}}))
		return flags
	}

	first := process(0, 0, nil,
		createTestEventWorkflowExecutionStarted(1, &historypb.WorkflowExecutionStartedEventAttributes{TaskQueue: taskQueue}),
		scheduled(2),
		createTestEventWorkflowTaskStarted(3))
	require.NotContains(t, first, flag)
	execution := cache.getWorkflowContext(runID)
	require.NotNil(t, execution)

	// The update has no handler, so each completion is only a rejection, which the server discards.
	for range 2 {
		rejected := createTestProtocolMessageUpdateRequest("update", 5, &update.Request{
			Meta: &update.Meta{UpdateId: "update"}, Input: &update.Input{Name: "missing"},
		})
		require.Contains(t, process(3, 3, []*protocolpb.Message{rejected},
			completed(4, first), scheduled(5), createTestEventWorkflowTaskStarted(6)), flag)
	}

	recorded := process(3, 0, nil,
		completed(4, first), createTestEventWorkflowExecutionSignaled(5, "signal"), scheduled(6), createTestEventWorkflowTaskStarted(7))
	require.Contains(t, recorded, flag, "the discarded completions didn't record the flag")

	require.Empty(t, process(7, 0, nil,
		completed(8, recorded), createTestEventWorkflowExecutionSignaled(9, "signal"), scheduled(10), createTestEventWorkflowTaskStarted(11)),
		"flags recorded in history aren't sent again")
	require.Same(t, execution, cache.getWorkflowContext(runID), "every task must use the same cached execution")
}

type panickingTaskHandler struct {
	WorkflowTaskHandler
}

func (wth *panickingTaskHandler) ProcessWorkflowTask(
	task *workflowTask,
	wfctx *workflowExecutionContextImpl,
	hb workflowTaskHeartbeatFunc,
) (*workflowTaskCompletion, error) {
	panic("panickingTaskHandler")
}

func TestWFTPanicInTaskHandler(t *testing.T) {
	cache := newTestWorkerCache(t)
	params := workerExecutionParameters{cache: cache}
	ensureRequiredParams(&params)
	wfType := commonpb.WorkflowType{Name: t.Name() + "-workflow-type"}
	reg := newRegistry()
	reg.RegisterWorkflowWithOptions(func(ctx Context) error {
		return nil
	}, RegisterWorkflowOptions{
		Name: wfType.Name,
	})
	var (
		taskQueue    = taskqueuepb.TaskQueue{Name: t.Name() + "task-queue"}
		startedAttrs = historypb.WorkflowExecutionStartedEventAttributes{
			TaskQueue: &taskQueue,
		}
		startedEvent     = createTestEventWorkflowExecutionStarted(1, &startedAttrs)
		history          = historypb.History{Events: []*historypb.HistoryEvent{startedEvent}}
		runID            = t.Name() + "-run-id"
		wfID             = t.Name() + "-workflow-id"
		wfe              = commonpb.WorkflowExecution{RunId: runID, WorkflowId: wfID}
		ctrl             = gomock.NewController(t)
		client           = workflowservicemock.NewMockWorkflowServiceClient(ctrl)
		innerTaskHandler = newWorkflowTaskHandler(params, nil, newRegistry())
		taskHandler      = &panickingTaskHandler{WorkflowTaskHandler: innerTaskHandler}
		contextManager   = taskHandler
		codec            = binary.LittleEndian
		pollResp0        = workflowservice.PollWorkflowTaskQueueResponse{
			Attempt:           1,
			WorkflowExecution: &wfe,
			WorkflowType:      &wfType,
			History:           &history,
			TaskToken:         codec.AppendUint32(nil, 0),
		}
		task0 = workflowTask{task: &pollResp0}
	)

	poller := newWorkflowTaskProcessor(taskHandler, contextManager, client, params, uuid.NewString())
	require.Error(t, poller.processWorkflowTask(&task0))
	// Workflow should not be in cache
	require.Nil(t, cache.getWorkflowContext(runID))
}

func TestLegacyQueryProcessingFailureReportedAsQueryFailure(t *testing.T) {
	params := workerExecutionParameters{
		cache:     newTestWorkerCache(t),
		Namespace: "test-namespace",
	}
	ensureRequiredParams(&params)

	ctrl := gomock.NewController(t)
	client := workflowservicemock.NewMockWorkflowServiceClient(ctrl)

	taskHandler := newWorkflowTaskHandler(params, nil, newRegistry())
	poller := newWorkflowTaskProcessor(taskHandler, taskHandler, client, params, "")

	taskToken := []byte("legacy-query-token")
	taskErr := errors.New("failure while replaying history to serve a query")

	task := &workflowservice.PollWorkflowTaskQueueResponse{
		TaskToken: taskToken,
		Attempt:   1,
		WorkflowExecution: &commonpb.WorkflowExecution{
			WorkflowId: "workflow-id",
			RunId:      "run-id",
		},
		WorkflowType: &commonpb.WorkflowType{
			Name: "workflow-type",
		},
		Query: &querypb.WorkflowQuery{
			QueryType: "status",
		},
	}

	client.EXPECT().
		RespondQueryTaskCompleted(gomock.Any(), gomock.Any()).
		DoAndReturn(func(
			_ context.Context,
			req *workflowservice.RespondQueryTaskCompletedRequest,
			_ ...grpc.CallOption,
		) (*workflowservice.RespondQueryTaskCompletedResponse, error) {
			require.Equal(t, taskToken, req.TaskToken)
			require.Equal(t, enumspb.QUERY_RESULT_TYPE_FAILED, req.CompletedType)
			require.Equal(t, taskErr.Error(), req.ErrorMessage)
			require.Equal(t, "test-namespace", req.Namespace)
			require.NotNil(t, req.Failure)
			return &workflowservice.RespondQueryTaskCompletedResponse{}, nil
		})

	_, err := poller.RespondTaskCompletedWithMetrics(
		nil,
		taskErr,
		task,
		time.Now(),
		&workflowTaskStorageMetrics{},
		nil,
	)
	require.NoError(t, err)
}

func TestLegacyQueryOutboundVisitorFailureReportedAsQueryFailure(t *testing.T) {
	params := workerExecutionParameters{
		cache:     newTestWorkerCache(t),
		Namespace: "test-namespace",
	}
	ensureRequiredParams(&params)

	visitorErr := errors.New("outbound payload visitor failure")
	params.outboundPayloadVisitor = visitorFunc(
		func(
			_ *proxy.VisitPayloadsContext,
			_ []*commonpb.Payload,
		) ([]*commonpb.Payload, error) {
			return nil, visitorErr
		},
	)

	ctrl := gomock.NewController(t)
	client := workflowservicemock.NewMockWorkflowServiceClient(ctrl)

	taskHandler := newWorkflowTaskHandler(params, nil, newRegistry())
	poller := newWorkflowTaskProcessor(taskHandler, taskHandler, client, params, "")

	taskToken := []byte("legacy-query-outbound-token")

	task := &workflowservice.PollWorkflowTaskQueueResponse{
		TaskToken: taskToken,
		Attempt:   1,
		WorkflowExecution: &commonpb.WorkflowExecution{
			WorkflowId: "workflow-id",
			RunId:      "run-id",
		},
		WorkflowType: &commonpb.WorkflowType{
			Name: "workflow-type",
		},
		Query: &querypb.WorkflowQuery{
			QueryType: "status",
		},
	}

	taskCompletion := &workflowTaskCompletion{
		rawRequest: &workflowservice.RespondQueryTaskCompletedRequest{
			TaskToken: taskToken,
			QueryResult: &commonpb.Payloads{
				Payloads: []*commonpb.Payload{
					{Data: []byte("query-result")},
				},
			},
		},
	}

	client.EXPECT().
		RespondQueryTaskCompleted(gomock.Any(), gomock.Any()).
		DoAndReturn(func(
			_ context.Context,
			req *workflowservice.RespondQueryTaskCompletedRequest,
			_ ...grpc.CallOption,
		) (*workflowservice.RespondQueryTaskCompletedResponse, error) {
			require.Equal(t, taskToken, req.TaskToken)
			require.Equal(t, enumspb.QUERY_RESULT_TYPE_FAILED, req.CompletedType)
			require.Equal(t, visitorErr.Error(), req.ErrorMessage)
			require.Equal(t, "test-namespace", req.Namespace)
			require.NotNil(t, req.Failure)
			return &workflowservice.RespondQueryTaskCompletedResponse{}, nil
		})

	_, err := poller.RespondTaskCompletedWithMetrics(
		taskCompletion,
		nil,
		task,
		time.Now(),
		&workflowTaskStorageMetrics{},
		nil,
	)
	require.NoError(t, err)
}

func TestLegacyQueryInboundVisitorFailureReportedAsQueryFailure(t *testing.T) {
	params := workerExecutionParameters{
		cache:     newTestWorkerCache(t),
		Namespace: "test-namespace",
	}
	ensureRequiredParams(&params)

	ctrl := gomock.NewController(t)
	client := workflowservicemock.NewMockWorkflowServiceClient(ctrl)

	taskHandler := newWorkflowTaskHandler(params, nil, newRegistry())
	poller := newWorkflowTaskProcessor(taskHandler, taskHandler, client, params, "")

	taskToken := []byte("legacy-query-inbound-token")
	visitorErr := errors.New("inbound payload visitor failure")
	const pollerGroupID = "poller-group"

	task := &workflowservice.PollWorkflowTaskQueueResponse{
		TaskToken:     taskToken,
		PollerGroupId: pollerGroupID,
		Attempt:       1,
		WorkflowExecution: &commonpb.WorkflowExecution{
			WorkflowId: "workflow-id",
			RunId:      "run-id",
		},
		WorkflowType: &commonpb.WorkflowType{
			Name: "workflow-type",
		},
		Query: &querypb.WorkflowQuery{
			QueryType: "status",
		},
	}

	client.EXPECT().
		RespondQueryTaskCompleted(gomock.Any(), gomock.Any()).
		DoAndReturn(func(
			_ context.Context,
			req *workflowservice.RespondQueryTaskCompletedRequest,
			_ ...grpc.CallOption,
		) (*workflowservice.RespondQueryTaskCompletedResponse, error) {
			require.Equal(t, taskToken, req.TaskToken)
			require.Equal(t, enumspb.QUERY_RESULT_TYPE_FAILED, req.CompletedType)
			require.Equal(t, visitorErr.Error(), req.ErrorMessage)
			require.Equal(t, "test-namespace", req.Namespace)
			require.Equal(t, pollerGroupID, req.GetPollerGroupId())
			require.NotNil(t, req.Failure)
			return &workflowservice.RespondQueryTaskCompletedResponse{}, nil
		})

	poller.handleInboundVisitorError(&workflowTask{task: task, startTime: time.Now(), downloadMetrics: &workflowTaskStorageMetrics{}}, visitorErr)
}

func TestErrorToFailWorkflowTaskCause(t *testing.T) {
	params := workerExecutionParameters{cache: newTestWorkerCache(t)}
	ensureRequiredParams(&params)

	taskHandler := newWorkflowTaskHandler(params, nil, newRegistry())
	poller := newWorkflowTaskProcessor(taskHandler, taskHandler, nil, params, "")

	tests := []struct {
		name  string
		err   error
		cause enumspb.WorkflowTaskFailedCause
	}{
		{
			name:  "generic error",
			err:   errors.New("something went wrong"),
			cause: enumspb.WORKFLOW_TASK_FAILED_CAUSE_WORKFLOW_WORKER_UNHANDLED_FAILURE,
		},
		{
			name:  "history mismatch",
			err:   historyMismatchError{},
			cause: enumspb.WORKFLOW_TASK_FAILED_CAUSE_NON_DETERMINISTIC_ERROR,
		},
		{
			name:  "unknown sdk flag",
			err:   unknownSdkFlagError{},
			cause: enumspb.WORKFLOW_TASK_FAILED_CAUSE_NON_DETERMINISTIC_ERROR,
		},
		{
			name:  "payload size error",
			err:   payloadlimits.NewError(&payloadlimits.Violation{Severity: payloadlimits.SeverityError, Size: 100, Limit: 50}),
			cause: enumspb.WORKFLOW_TASK_FAILED_CAUSE_PAYLOADS_TOO_LARGE,
		},
		{
			name:  "external storage error",
			err:   externalStorageFailure(t),
			cause: enumspb.WORKFLOW_TASK_FAILED_CAUSE_EXTERNAL_STORAGE_FAILURE,
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			resp := poller.errorToFailWorkflowTask([]byte("token"), "test-workflow-id", tc.err)
			require.Equal(t, tc.cause, resp.Cause)
		})
	}
}

type mockTask struct{}

func (mockTask) scaleDecision() (pollerScaleDecision, bool) { return pollerScaleDecision{}, false }
func (mockTask) isEmpty() bool                              { return false }

func TestActivityScheduleToStartLatencyAcrossShutdown(t *testing.T) {
	for _, delivery := range []string{"polled", "eager"} {
		for _, shutdown := range []string{"running", "drain", "legacy"} {
			t.Run(delivery+"/"+shutdown, func(t *testing.T) {
				stopC := make(chan struct{})
				graceful := &atomic.Bool{}
				graceful.Store(shutdown == "drain")
				captured := metrics.NewCapturingHandler()
				metricsHandler := captured.WithTags(map[string]string{"namespace": "test-namespace"})
				handler := &pendingActivityTaskHandler{executed: make(chan struct{})}
				poller := newActivityTaskPoller(handler, nil, workerExecutionParameters{
					TaskQueue:                    "test-task-queue",
					WorkerStopChannel:            stopC,
					MetricsHandler:               metricsHandler,
					Logger:                       ilog.NewDefaultLogger(),
					workerPollCompleteOnShutdown: graceful,
					pollTimeTracker:              &pollTimeTracker{},
				}, nil)
				now := time.Now()
				response := &workflowservice.PollActivityTaskQueueResponse{
					TaskToken:                   []byte("task-token"),
					WorkflowType:                &commonpb.WorkflowType{Name: "workflow"},
					ActivityType:                &commonpb.ActivityType{Name: "activity"},
					StartedTime:                 timestamppb.New(now.Add(250 * time.Millisecond)),
					CurrentAttemptScheduledTime: timestamppb.New(now),
					ScheduledTime:               timestamppb.New(now.Add(-10 * time.Second)),
					Attempt:                     2,
				}
				// An in-flight request can deliver a task after shutdown begins.
				if shutdown != "running" {
					close(stopC)
				}
				var task any
				if delivery == "eager" {
					exec := newEagerActivityExecutor(eagerActivityExecutorOptions{
						taskQueue:      "test-task-queue",
						metricsHandler: metricsHandler,
						maxPerTask:     defaultMaxEagerActivityReservationsPerWorkflowTask,
					})
					exec.activityWorker = &eagerWorkerMock{
						processTaskAsyncCallback: func(eager eagerTask) { task = eager.task },
					}
					exec.handleResponse(&workflowservice.RespondWorkflowTaskCompletedResponse{}, nil)
					for _, timer := range captured.Timers() {
						if timer.Name == metrics.ActivityScheduleToStartLatency {
							require.Zero(t, timer.Count())
						}
					}
					exec.handleResponse(&workflowservice.RespondWorkflowTaskCompletedResponse{
						ActivityTasks: []*workflowservice.PollActivityTaskQueueResponse{response},
					}, []*SlotPermit{{}})
				} else {
					service := workflowservicemock.NewMockWorkflowServiceClient(gomock.NewController(t))
					service.EXPECT().PollActivityTaskQueue(gomock.Any(), gomock.Any(), gomock.Any()).Return(response, nil)
					poller.service = service
					var err error
					task, err = poller.poll(t.Context(), pollerGroupLease{})
					require.NoError(t, err)
				}

				// Receipt counts even if shutdown prevents execution. Retry backoff is excluded.
				var latency *metrics.CapturedTimer
				for _, timer := range captured.Timers() {
					if timer.Name == metrics.ActivityScheduleToStartLatency {
						require.Nil(t, latency, "only one activity latency series should be recorded")
						latency = timer
					}
				}
				require.NotNil(t, latency)
				require.Equal(t, 250*time.Millisecond, latency.Value())
				require.Equal(t, int64(1), latency.Count())
				require.Subset(t, latency.Tags, map[string]string{
					"namespace": "test-namespace", "task_queue": "test-task-queue",
					"workflow_type": "workflow", "activity_type": "activity",
				})

				err := poller.ProcessTask(task)
				if shutdown == "legacy" {
					require.ErrorIs(t, err, errStop)
				} else {
					require.NoError(t, err)
				}
				var executed bool
				select {
				case <-handler.executed:
					executed = true
				default:
				}
				require.Equal(t, shutdown != "legacy", executed)
				require.Equal(t, int64(1), latency.Count(), "processing must not count the task again")
			})
		}
	}
}

func TestWorkflowTaskProcessAfterStopMatchesShutdownMode(t *testing.T) {
	tests := []struct {
		name                         string
		workerPollCompleteOnShutdown *atomic.Bool
		wantErr                      error
	}{
		{
			name:    "nil capability",
			wantErr: errStop,
		},
		{
			name:                         "false capability",
			workerPollCompleteOnShutdown: &atomic.Bool{},
			wantErr:                      errStop,
		},
		{
			name: "true capability",
			workerPollCompleteOnShutdown: func() *atomic.Bool {
				enabled := &atomic.Bool{}
				enabled.Store(true)
				return enabled
			}(),
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			stopC := make(chan struct{})
			close(stopC)
			wtp := &workflowTaskProcessor{
				basePoller: basePoller{
					stopC:                        stopC,
					workerPollCompleteOnShutdown: tt.workerPollCompleteOnShutdown,
				},
				logger: ilog.NewNopLogger(),
			}

			err := wtp.ProcessTask(&workflowTask{})
			if tt.wantErr != nil {
				require.ErrorIs(t, err, tt.wantErr)
			} else {
				require.NoError(t, err)
			}
		})
	}
}

type pendingActivityTaskHandler struct {
	executed chan struct{}
}

func (h *pendingActivityTaskHandler) Execute(string, *workflowservice.PollActivityTaskQueueResponse) (activityTaskResult, error) {
	close(h.executed)
	return activityTaskResult{response: ErrActivityResultPending}, nil
}

func TestDoPollGracefulShutdown(t *testing.T) {
	tests := []struct {
		name            string
		gracefulEnabled bool
		wantErrStop     bool
	}{
		{
			name:            "graceful enabled, waits for poll completion",
			gracefulEnabled: true,
		},
		{
			name:            "graceful disabled, returns errStop",
			gracefulEnabled: false,
			wantErrStop:     true,
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			stopC := make(chan struct{})
			graceful := &atomic.Bool{}
			graceful.Store(tc.gracefulEnabled)

			bp := basePoller{
				stopC:                        stopC,
				workerPollCompleteOnShutdown: graceful,
			}

			pollStarted := make(chan struct{})
			pollRelease := make(chan struct{})
			expectedTask := &mockTask{}

			pollFunc := func(ctx context.Context) (taskForWorker, error) {
				close(pollStarted)
				select {
				case <-pollRelease:
					return expectedTask, nil
				case <-ctx.Done():
					return nil, ctx.Err()
				}
			}

			type pollResult struct {
				task taskForWorker
				err  error
			}
			resultC := make(chan pollResult, 1)

			go func() {
				task, err := bp.doPoll(pollFunc)
				resultC <- pollResult{task, err}
			}()

			<-pollStarted
			close(stopC)
			if tc.gracefulEnabled {
				// Graceful mode: doPoll waits for poll to finish
				close(pollRelease)
			}
			// Legacy mode: doPoll cancels context and returns immediately;
			// goroutine exits via ctx.Done()

			r := <-resultC

			if tc.wantErrStop {
				require.ErrorIs(t, r.err, errStop)
				require.Nil(t, r.task)
			} else {
				require.NoError(t, r.err)
				require.Equal(t, expectedTask, r.task)
			}
		})
	}
}

func TestParseWFTDurationWarnThreshold(t *testing.T) {
	for _, tt := range []struct {
		name  string
		value string
		want  time.Duration
	}{
		{"unset falls back to the default", "", defaultWFTDurationWarnThreshold},
		{"parses seconds", "10", 10 * time.Second},
		{"zero warns on every task", "0", 0},
		{"negative falls back to the default", "-5", defaultWFTDurationWarnThreshold},
		{"unparsable falls back to the default", "abc", defaultWFTDurationWarnThreshold},
		{"fractional falls back to the default", "1.5", defaultWFTDurationWarnThreshold},
		// Parsed as 32-bit so seconds cannot overflow time.Duration's int64 nanoseconds.
		{"absurdly large falls back to the default", "99999999999999999999", defaultWFTDurationWarnThreshold},
	} {
		t.Run(tt.name, func(t *testing.T) {
			require.Equal(t, tt.want, parseWFTDurationWarnThreshold(tt.value))
		})
	}
}

func TestWorkflowTaskStorageMetricsTotalDuration(t *testing.T) {
	base := time.Now()

	t.Run("no batches", func(t *testing.T) {
		metrics := &workflowTaskStorageMetrics{}
		require.Equal(t, time.Duration(0), metrics.TotalDuration())
	})

	t.Run("concurrent batches counted once", func(t *testing.T) {
		metrics := &workflowTaskStorageMetrics{}
		metrics.PayloadBatchCompleted(2, 1024, base, base.Add(10*time.Second), []string{"s3"})
		metrics.PayloadBatchCompleted(3, 2048, base.Add(5*time.Second), base.Add(15*time.Second), []string{"gcs"})

		// Summing each batch's duration would report 20s.
		require.Equal(t, 15*time.Second, metrics.TotalDuration())
		require.Equal(t, 5, metrics.payloadCount)
		require.Equal(t, int64(3072), metrics.totalSize)
		require.Equal(t, []string{"gcs", "s3"}, metrics.GetDriverNames())
	})

	t.Run("disjoint batches summed", func(t *testing.T) {
		metrics := &workflowTaskStorageMetrics{}
		metrics.PayloadBatchCompleted(1, 1, base, base.Add(10*time.Second), nil)
		metrics.PayloadBatchCompleted(1, 1, base.Add(20*time.Second), base.Add(30*time.Second), nil)
		require.Equal(t, 20*time.Second, metrics.TotalDuration())
	})

	t.Run("adjacent and nested batches merged", func(t *testing.T) {
		metrics := &workflowTaskStorageMetrics{}
		metrics.PayloadBatchCompleted(1, 1, base, base.Add(10*time.Second), nil)
		metrics.PayloadBatchCompleted(1, 1, base.Add(10*time.Second), base.Add(20*time.Second), nil)
		metrics.PayloadBatchCompleted(1, 1, base.Add(12*time.Second), base.Add(18*time.Second), nil)
		require.Equal(t, 20*time.Second, metrics.TotalDuration())
	})
}

func TestAutoscalingNexusPollRequestsCarryCurrentPollerTarget(t *testing.T) {
	t.Parallel()

	ctrl := gomock.NewController(t)
	service := workflowservicemock.NewMockWorkflowServiceClient(ctrl)
	const initialPollers = 6

	var reported []*taskqueuepb.PollerPoolInfo
	service.EXPECT().PollNexusTaskQueue(gomock.Any(), gomock.Any(), gomock.Any()).
		DoAndReturn(func(_ context.Context, req *workflowservice.PollNexusTaskQueueRequest, _ ...grpc.CallOption) (*workflowservice.PollNexusTaskQueueResponse, error) {
			reported = append(reported, req.GetPollerPoolInfo())
			return &workflowservice.PollNexusTaskQueueResponse{}, nil
		}).AnyTimes()

	ntp := &nexusTaskPoller{
		basePoller:      basePoller{metricsHandler: metrics.NopHandler},
		namespace:       "test-ns",
		taskQueueName:   "test-task-queue",
		identity:        "test-worker",
		service:         service,
		logger:          ilog.NewNopLogger(),
		numPollerMetric: newNumPollerMetric(metrics.NopHandler, metrics.PollerTypeNexusTask),
	}

	serverSupportsAutoscaling := &atomic.Bool{}
	serverSupportsAutoscaling.Store(true)
	pool := newScalableTaskPoller(
		ntp,
		ilog.NewNopLogger(),
		&pollerBehaviorAutoscaling{
			initialNumberOfPollers: initialPollers,
			maximumNumberOfPollers: 100,
			minimumNumberOfPollers: 1,
		},
		metrics.PollerTypeNexusTask,
		serverSupportsAutoscaling,
		nil,
	)

	pollTarget := func() int32 {
		t.Helper()
		_, err := ntp.poll(t.Context(), pollerGroupLease{})
		require.NoError(t, err)
		return reported[len(reported)-1].GetTargetPollers()
	}

	require.Equal(t, int32(initialPollers), pollTarget())

	// The report follows the autoscaler rather than being snapshotted at construction.
	pool.pollerAutoscaler.handleError(serviceerror.NewResourceExhausted(
		enumspb.RESOURCE_EXHAUSTED_CAUSE_CONCURRENT_LIMIT, ""))
	require.Equal(t, int32(initialPollers/2), pollTarget())
}

// The reported target follows the autoscaler as it moves, rather than being snapshotted
// when the poller was built.
func TestAutoscalingPollRequestsCarryCurrentPollerTarget(t *testing.T) {
	t.Parallel()

	ctrl := gomock.NewController(t)
	service := workflowservicemock.NewMockWorkflowServiceClient(ctrl)
	const (
		namespace      = "test-ns"
		taskQueue      = "test-task-queue"
		identity       = "test-worker"
		initialPollers = 8
	)

	var workflowReported, activityReported []*taskqueuepb.PollerPoolInfo
	service.EXPECT().PollWorkflowTaskQueue(gomock.Any(), gomock.Any(), gomock.Any()).
		DoAndReturn(func(_ context.Context, req *workflowservice.PollWorkflowTaskQueueRequest, _ ...grpc.CallOption) (*workflowservice.PollWorkflowTaskQueueResponse, error) {
			workflowReported = append(workflowReported, req.GetPollerPoolInfo())
			return &workflowservice.PollWorkflowTaskQueueResponse{}, nil
		}).AnyTimes()
	service.EXPECT().PollActivityTaskQueue(gomock.Any(), gomock.Any(), gomock.Any()).
		DoAndReturn(func(_ context.Context, req *workflowservice.PollActivityTaskQueueRequest, _ ...grpc.CallOption) (*workflowservice.PollActivityTaskQueueResponse, error) {
			activityReported = append(activityReported, req.GetPollerPoolInfo())
			return &workflowservice.PollActivityTaskQueueResponse{}, nil
		}).AnyTimes()

	base := basePoller{metricsHandler: metrics.NopHandler}
	wtp := &workflowTaskPoller{
		basePoller:            base,
		mode:                  NonSticky,
		namespace:             namespace,
		taskQueueName:         taskQueue,
		identity:              identity,
		service:               service,
		logger:                ilog.NewNopLogger(),
		numNormalPollerMetric: newNumPollerMetric(metrics.NopHandler, metrics.PollerTypeWorkflowTask),
	}
	atp := &activityTaskPoller{
		basePoller:      base,
		namespace:       namespace,
		taskQueueName:   taskQueue,
		identity:        identity,
		service:         service,
		logger:          ilog.NewNopLogger(),
		numPollerMetric: newNumPollerMetric(metrics.NopHandler, metrics.PollerTypeActivityTask),
	}

	serverSupportsAutoscaling := &atomic.Bool{}
	serverSupportsAutoscaling.Store(true)
	autoscaling := func(poller taskPoller, pollerType string) scalableTaskPoller {
		return newScalableTaskPoller(
			poller,
			ilog.NewNopLogger(),
			&pollerBehaviorAutoscaling{
				initialNumberOfPollers: initialPollers,
				maximumNumberOfPollers: 100,
				minimumNumberOfPollers: 1,
			},
			pollerType,
			serverSupportsAutoscaling,
			nil,
		)
	}
	workflowPool := autoscaling(wtp, metrics.PollerTypeWorkflowTask)
	activityPool := autoscaling(atp, metrics.PollerTypeActivityTask)

	pollTargets := func() (int32, int32) {
		t.Helper()
		_, err := wtp.poll(t.Context(), pollerGroupLease{})
		require.NoError(t, err)
		_, err = atp.poll(t.Context(), pollerGroupLease{})
		require.NoError(t, err)
		return workflowReported[len(workflowReported)-1].GetTargetPollers(),
			activityReported[len(activityReported)-1].GetTargetPollers()
	}

	workflowTarget, activityTarget := pollTargets()
	require.Equal(t, int32(initialPollers), workflowTarget)
	require.Equal(t, int32(initialPollers), activityTarget)

	// Halving on ResourceExhausted has to reach the very next poll.
	resourceExhausted := serviceerror.NewResourceExhausted(enumspb.RESOURCE_EXHAUSTED_CAUSE_CONCURRENT_LIMIT, "")
	workflowPool.pollerAutoscaler.handleError(resourceExhausted)
	activityPool.pollerAutoscaler.handleError(resourceExhausted)
	workflowTarget, activityTarget = pollTargets()
	require.Equal(t, int32(initialPollers/2), workflowTarget)
	require.Equal(t, int32(initialPollers/2), activityTarget)

	// ...and so does scaling back up, so the report is not a one-way ratchet.
	workflowPool.pollerAutoscaler.updateTarget(func(target int64) int64 { return target + 5 })
	activityPool.pollerAutoscaler.updateTarget(func(target int64) int64 { return target + 5 })
	workflowTarget, activityTarget = pollTargets()
	require.Equal(t, int32(initialPollers/2+5), workflowTarget)
	require.Equal(t, int32(initialPollers/2+5), activityTarget)

	// Each poll carries its own message, so an in-flight request cannot be rewritten by
	// a later scaling decision.
	require.NotSame(t, workflowReported[0], workflowReported[1])
	require.NotSame(t, activityReported[0], activityReported[1])
}

// A fixed pool reports its configured size; reporting nothing would skew a fleet-wide
// poller count and be indistinguishable from an SDK too old to report.
func TestFixedSizePollRequestsReportConfiguredPollerCount(t *testing.T) {
	t.Parallel()

	ctrl := gomock.NewController(t)
	service := workflowservicemock.NewMockWorkflowServiceClient(ctrl)
	const maximumPollers = 2

	var reported []*taskqueuepb.PollerPoolInfo
	service.EXPECT().PollWorkflowTaskQueue(gomock.Any(), gomock.Any(), gomock.Any()).
		DoAndReturn(func(_ context.Context, req *workflowservice.PollWorkflowTaskQueueRequest, _ ...grpc.CallOption) (*workflowservice.PollWorkflowTaskQueueResponse, error) {
			reported = append(reported, req.GetPollerPoolInfo())
			return &workflowservice.PollWorkflowTaskQueueResponse{}, nil
		}).AnyTimes()

	wtp := &workflowTaskPoller{
		basePoller:            basePoller{metricsHandler: metrics.NopHandler},
		mode:                  NonSticky,
		namespace:             "test-ns",
		taskQueueName:         "test-task-queue",
		identity:              "test-worker",
		service:               service,
		logger:                ilog.NewNopLogger(),
		numNormalPollerMetric: newNumPollerMetric(metrics.NopHandler, metrics.PollerTypeWorkflowTask),
	}
	pool := newScalableTaskPoller(
		wtp,
		ilog.NewNopLogger(),
		NewPollerBehaviorSimpleMaximum(PollerBehaviorSimpleMaximumOptions{MaximumNumberOfPollers: maximumPollers}),
		metrics.PollerTypeWorkflowTask,
		&atomic.Bool{},
		nil,
	)
	require.Nil(t, pool.pollerAutoscaler)

	for range 2 {
		_, err := wtp.poll(t.Context(), pollerGroupLease{})
		require.NoError(t, err)
	}
	require.Len(t, reported, 2)
	for _, info := range reported {
		require.Equal(t, int32(maximumPollers), info.GetTargetPollers())
	}
	require.NotSame(t, reported[0], reported[1])
}

// A fixed-size nexus pool reports on its poll request too, not only on the heartbeat.
func TestFixedSizeNexusPollRequestsReportConfiguredPollerCount(t *testing.T) {
	t.Parallel()

	ctrl := gomock.NewController(t)
	service := workflowservicemock.NewMockWorkflowServiceClient(ctrl)
	const maximumPollers = 3

	var reported *taskqueuepb.PollerPoolInfo
	service.EXPECT().PollNexusTaskQueue(gomock.Any(), gomock.Any(), gomock.Any()).
		DoAndReturn(func(_ context.Context, req *workflowservice.PollNexusTaskQueueRequest, _ ...grpc.CallOption) (*workflowservice.PollNexusTaskQueueResponse, error) {
			reported = req.GetPollerPoolInfo()
			return &workflowservice.PollNexusTaskQueueResponse{}, nil
		})

	ntp := &nexusTaskPoller{
		basePoller:      basePoller{metricsHandler: metrics.NopHandler},
		namespace:       "test-ns",
		taskQueueName:   "test-task-queue",
		identity:        "test-worker",
		service:         service,
		logger:          ilog.NewNopLogger(),
		numPollerMetric: newNumPollerMetric(metrics.NopHandler, metrics.PollerTypeNexusTask),
	}
	newScalableTaskPoller(
		ntp,
		ilog.NewNopLogger(),
		NewPollerBehaviorSimpleMaximum(PollerBehaviorSimpleMaximumOptions{MaximumNumberOfPollers: maximumPollers}),
		metrics.PollerTypeNexusTask,
		&atomic.Bool{},
		nil,
	)

	_, err := ntp.poll(t.Context(), pollerGroupLease{})
	require.NoError(t, err)
	require.Equal(t, int32(maximumPollers), reported.GetTargetPollers())
}

type storageTargetRecordingVisitor struct {
	targets map[string]converter.StorageDriverTargetInfo
}

func (v *storageTargetRecordingVisitor) Visit(ctx *proxy.VisitPayloadsContext, payloads []*commonpb.Payload) ([]*commonpb.Payload, error) {
	for _, p := range payloads {
		var label string
		if err := converter.GetDefaultDataConverter().FromPayload(p, &label); err != nil {
			return nil, err
		}
		v.targets[label] = extstore.StorageTargetFromContext(ctx)
	}
	return payloads, nil
}

func TestCommandAwarePayloadVisitorStorageTargets(t *testing.T) {
	dc := converter.GetDefaultDataConverter()
	payload := func(label string) *commonpb.Payload {
		p, err := dc.ToPayload(label)
		require.NoError(t, err)
		return p
	}
	summary := func(label string) *sdkpb.UserMetadata {
		return &sdkpb.UserMetadata{Summary: payload(label)}
	}
	eventGroupLabel := func(label string) *sdkpb.EventGroupMarker {
		return &sdkpb.EventGroupMarker{Variant: &sdkpb.EventGroupMarker_Label_{
			Label: &sdkpb.EventGroupMarker_Label{Id: label, Label: payload(label)},
		}}
	}
	systemNexus := &commandpb.ScheduleNexusOperationCommandAttributes{
		Endpoint: systemNexusEndpoint, Service: "system-service", Operation: "system-operation",
		Input: payload("system nexus input"),
	}
	outcome := func(updateID, label string) *protocolpb.Message {
		return &protocolpb.Message{
			ProtocolInstanceId: updateID,
			Body: protocol.MustMarshalAny(&update.Response{
				Meta: &update.Meta{UpdateId: updateID},
				Outcome: &update.Outcome{Value: &update.Outcome_Success{
					Success: &commonpb.Payloads{Payloads: []*commonpb.Payload{payload(label)}},
				}},
			}),
		}
	}
	rejection := &protocolpb.Message{
		ProtocolInstanceId: "nexus-rejected",
		Body: protocol.MustMarshalAny(&update.Rejection{
			RejectedRequest: &update.Request{
				Meta:  &update.Meta{UpdateId: "nexus-rejected"},
				Input: &update.Input{Args: &commonpb.Payloads{Payloads: []*commonpb.Payload{payload("nexus rejected input")}}},
			},
		}),
	}
	request := &workflowservice.RespondWorkflowTaskCompletedRequest{
		Messages: []*protocolpb.Message{
			outcome("nexus-update", "nexus update outcome"),
			rejection,
			outcome("plain-update", "plain update outcome"),
		},
		Commands: []*commandpb.Command{
			{
				UserMetadata:      summary("child summary"),
				EventGroupMarkers: []*sdkpb.EventGroupMarker{eventGroupLabel("child event group label")},
				Attributes: &commandpb.Command_StartChildWorkflowExecutionCommandAttributes{
					StartChildWorkflowExecutionCommandAttributes: &commandpb.StartChildWorkflowExecutionCommandAttributes{
						WorkflowId: "child", WorkflowType: &commonpb.WorkflowType{Name: "ChildType"},
						Input: &commonpb.Payloads{Payloads: []*commonpb.Payload{payload("child input")}},
					},
				},
			},
			{
				UserMetadata: summary("signal summary"),
				Attributes: &commandpb.Command_SignalExternalWorkflowExecutionCommandAttributes{
					SignalExternalWorkflowExecutionCommandAttributes: &commandpb.SignalExternalWorkflowExecutionCommandAttributes{
						Execution: &commonpb.WorkflowExecution{WorkflowId: "signaled"},
						Input:     &commonpb.Payloads{Payloads: []*commonpb.Payload{payload("signal input")}},
					},
				},
			},
			{
				UserMetadata: summary("nexus summary"),
				Attributes: &commandpb.Command_ScheduleNexusOperationCommandAttributes{
					ScheduleNexusOperationCommandAttributes: &commandpb.ScheduleNexusOperationCommandAttributes{
						Endpoint: "endpoint", Service: "service", Operation: "operation",
						Input: payload("nexus input"),
					},
				},
			},
			{
				UserMetadata: summary("system nexus summary"),
				Attributes: &commandpb.Command_ScheduleNexusOperationCommandAttributes{
					ScheduleNexusOperationCommandAttributes: systemNexus,
				},
			},
			{
				UserMetadata: summary("undeclared system nexus summary"),
				Attributes: &commandpb.Command_ScheduleNexusOperationCommandAttributes{
					ScheduleNexusOperationCommandAttributes: &commandpb.ScheduleNexusOperationCommandAttributes{
						Endpoint: systemNexusEndpoint, Service: "system-service", Operation: "undeclared-operation",
						Input: payload("undeclared system nexus input"),
					},
				},
			},
			{
				UserMetadata: summary("continue-as-new summary"),
				Attributes: &commandpb.Command_ContinueAsNewWorkflowExecutionCommandAttributes{
					ContinueAsNewWorkflowExecutionCommandAttributes: &commandpb.ContinueAsNewWorkflowExecutionCommandAttributes{
						Input: &commonpb.Payloads{Payloads: []*commonpb.Payload{payload("continue-as-new input")}},
					},
				},
			},
			{
				UserMetadata: summary("complete summary"),
				Attributes: &commandpb.Command_CompleteWorkflowExecutionCommandAttributes{
					CompleteWorkflowExecutionCommandAttributes: &commandpb.CompleteWorkflowExecutionCommandAttributes{
						Result: &commonpb.Payloads{Payloads: []*commonpb.Payload{payload("complete result")}},
					},
				},
			},
		},
	}
	current := converter.StorageDriverWorkflowInfo{Namespace: "ns", WorkflowID: "wf", RunID: "run", WorkflowType: "WorkflowType"}
	destination := converter.StorageDriverWorkflowInfo{Namespace: "ns", WorkflowID: "destination"}
	recorder := &storageTargetRecordingVisitor{targets: map[string]converter.StorageDriverTargetInfo{}}
	workflowInfo := &WorkflowInfo{
		Namespace:               "ns",
		WorkflowExecution:       WorkflowExecution{ID: "wf", RunID: "run"},
		WorkflowType:            WorkflowType{Name: "WorkflowType"},
		ParentWorkflowExecution: &WorkflowExecution{ID: "parent", RunID: "parent-run"},
	}
	nexusContext := converter.NexusSerializationContext{Endpoint: "endpoint", Service: "service", Operation: "operation"}
	visitor := &commandAwarePayloadVisitor{
		innerVisitor:   recorder,
		workflowInfo:   workflowInfo,
		workflowTarget: current,
		references: &workflowTaskOutboundReferenceContexts{
			workflowInfo:  workflowInfo,
			dataConverter: dc,
			updateContexts: map[string]converter.SerializationContext{
				"nexus-update":   nexusContext,
				"nexus-rejected": nexusContext,
			},
		},
		nexusStorageTargets: map[*commandpb.ScheduleNexusOperationCommandAttributes]converter.StorageDriverWorkflowInfo{
			systemNexus: destination,
		},
	}
	require.NoError(t, visitProtoPayloads(extstore.WithStorageTarget(t.Context(), current), visitor, request, 0))

	require.Equal(t, map[string]converter.StorageDriverTargetInfo{
		"child summary":                   converter.StorageDriverWorkflowInfo{Namespace: "ns", WorkflowID: "child", WorkflowType: "ChildType"},
		"child input":                     converter.StorageDriverWorkflowInfo{Namespace: "ns", WorkflowID: "child", WorkflowType: "ChildType"},
		"child event group label":         current,
		"signal summary":                  current,
		"signal input":                    converter.StorageDriverWorkflowInfo{Namespace: "ns", WorkflowID: "signaled"},
		"nexus summary":                   current,
		"nexus input":                     converter.StorageDriverNexusInfo{Endpoint: "endpoint", Service: "service", Operation: "operation"},
		"system nexus summary":            current,
		"system nexus input":              destination,
		"undeclared system nexus summary": current,
		"undeclared system nexus input":   current,
		"continue-as-new summary":         current,
		"continue-as-new input":           converter.StorageDriverWorkflowInfo{Namespace: "ns", WorkflowID: "wf", WorkflowType: "WorkflowType"},
		"complete summary":                current,
		"complete result":                 converter.StorageDriverWorkflowInfo{Namespace: "ns", WorkflowID: "parent", RunID: "parent-run"},
		"nexus update outcome":            nexusStorageTarget(nexusContext),
		"nexus rejected input":            nexusStorageTarget(nexusContext),
		"plain update outcome":            current,
	}, recorder.targets)
}

func TestCommandStorageTargetClassifiesEveryCommand(t *testing.T) {
	visitor := &commandAwarePayloadVisitor{workflowInfo: &WorkflowInfo{Namespace: "ns"}}
	current := converter.StorageDriverWorkflowInfo{Namespace: "ns", WorkflowID: "wf", RunID: "run"}
	attributes := (&commandpb.Command{}).ProtoReflect().Descriptor().Oneofs().ByName("attributes")
	require.NotNil(t, attributes)
	for i := 0; i < attributes.Fields().Len(); i++ {
		field := attributes.Fields().Get(i)
		command := (&commandpb.Command{}).ProtoReflect()
		command.Set(field, command.NewField(field))
		target := visitor.commandStorageTarget(current, command.Interface().(*commandpb.Command))
		require.NotNil(t, target, "commandStorageTarget does not list %s; decide where its payloads are stored", field.Name())
	}
}

// evictionTestProcessor processes tasks of a workflow that records a side effect and then blocks,
// on a local activity that never runs when heartbeat is set.
func evictionTestProcessor(t *testing.T, service workflowservice.WorkflowServiceClient, heartbeat bool) (*workflowTaskProcessor, *WorkerCache) {
	t.Helper()
	stopCh := make(chan struct{})
	params := workerExecutionParameters{cache: newTestWorkerCache(t), Namespace: "test-namespace"}
	ensureRequiredParams(&params)
	registry := newRegistry()
	registry.RegisterWorkflowWithOptions(func(ctx Context) error {
		if err := SetQueryHandler(ctx, "status", func() (string, error) { return "blocked", nil }); err != nil {
			return err
		}
		var value string
		if err := SideEffect(ctx, func(Context) any { return "value" }).Get(&value); err != nil {
			return err
		}
		if heartbeat {
			ctx = WithLocalActivityOptions(ctx, LocalActivityOptions{ScheduleToCloseTimeout: time.Minute})
			return ExecuteLocalActivity(ctx, func() error { return nil }).Get(ctx, nil)
		}
		return Sleep(ctx, time.Hour)
	}, RegisterWorkflowOptions{Name: "workflow-type"})
	taskHandler := newWorkflowTaskHandler(params, nil, registry)
	taskHandler.(*workflowTaskHandlerImpl).laTunnel = newLocalActivityTunnel(stopCh)
	return newWorkflowTaskProcessor(taskHandler, taskHandler, service, params, ""), params.cache
}

func evictionTestTask() *workflowservice.PollWorkflowTaskQueueResponse {
	taskQueue := &taskqueuepb.TaskQueue{Name: "task-queue"}
	return &workflowservice.PollWorkflowTaskQueueResponse{
		TaskToken:         []byte("token"),
		Attempt:           1,
		StartedEventId:    3,
		WorkflowExecution: &commonpb.WorkflowExecution{WorkflowId: "workflow-id", RunId: "run-id"},
		WorkflowType:      &commonpb.WorkflowType{Name: "workflow-type"},
		History: &historypb.History{Events: []*historypb.HistoryEvent{
			createTestEventWorkflowExecutionStarted(1, &historypb.WorkflowExecutionStartedEventAttributes{
				TaskQueue:           taskQueue,
				WorkflowTaskTimeout: durationpb.New(10 * time.Second),
			}),
			createTestEventWorkflowTaskScheduled(2, &historypb.WorkflowTaskScheduledEventAttributes{TaskQueue: taskQueue}),
			createTestEventWorkflowTaskStarted(3),
		}},
	}
}

func TestReportedWorkflowTaskFailureEvictsWorkflow(t *testing.T) {
	failures := []struct {
		name  string
		cause enumspb.WorkflowTaskFailedCause
		setup func(t *testing.T, processor *workflowTaskProcessor, service *workflowservicemock.MockWorkflowServiceClient)
	}{
		{
			name:  "completion over payload limit",
			cause: enumspb.WORKFLOW_TASK_FAILED_CAUSE_PAYLOADS_TOO_LARGE,
			setup: func(_ *testing.T, _ *workflowTaskProcessor, service *workflowservicemock.MockWorkflowServiceClient) {
				service.EXPECT().RespondWorkflowTaskCompleted(gomock.Any(), gomock.Any()).Return(nil, payloadSizeErrorForTest())
			},
		},
		{
			name:  "completion store failure",
			cause: enumspb.WORKFLOW_TASK_FAILED_CAUSE_EXTERNAL_STORAGE_FAILURE,
			setup: func(t *testing.T, processor *workflowTaskProcessor, _ *workflowservicemock.MockWorkflowServiceClient) {
				processor.outboundPayloadVisitor = extstore.NewExternalStorageVisitor(unavailableStorageParams(t))
			},
		},
		{
			name:  "next task retrieve failure",
			cause: enumspb.WORKFLOW_TASK_FAILED_CAUSE_EXTERNAL_STORAGE_FAILURE,
			setup: func(t *testing.T, processor *workflowTaskProcessor, service *workflowservicemock.MockWorkflowServiceClient) {
				processor.inboundPayloadVisitor = newInboundPayloadVisitor(converter.GetDefaultDataConverter(), unavailableStorageParams(t))
				next := evictionTestTask()
				next.History = &historypb.History{Events: []*historypb.HistoryEvent{{
					EventId:   4,
					EventType: enumspb.EVENT_TYPE_WORKFLOW_EXECUTION_SIGNALED,
					Attributes: &historypb.HistoryEvent_WorkflowExecutionSignaledEventAttributes{
						WorkflowExecutionSignaledEventAttributes: &historypb.WorkflowExecutionSignaledEventAttributes{
							Input: &commonpb.Payloads{Payloads: []*commonpb.Payload{encodedReference(t, passThroughCodec{})}},
						},
					},
				}}}
				service.EXPECT().RespondWorkflowTaskCompleted(gomock.Any(), gomock.Any()).
					Return(&workflowservice.RespondWorkflowTaskCompletedResponse{WorkflowTask: next}, nil)
			},
		},
	}
	for _, failure := range failures {
		for _, heartbeat := range []bool{false, true} {
			name := failure.name + "/final"
			if heartbeat {
				name = failure.name + "/heartbeat"
			}
			t.Run(name, func(t *testing.T) {
				synctest.Test(t, func(t *testing.T) {
					service := workflowservicemock.NewMockWorkflowServiceClient(gomock.NewController(t))
					processor, cache := evictionTestProcessor(t, service, heartbeat)
					failure.setup(t, processor, service)
					var causes []enumspb.WorkflowTaskFailedCause
					service.EXPECT().RespondWorkflowTaskFailed(gomock.Any(), gomock.Any()).DoAndReturn(
						func(_ context.Context, req *workflowservice.RespondWorkflowTaskFailedRequest, _ ...grpc.CallOption) (*workflowservice.RespondWorkflowTaskFailedResponse, error) {
							causes = append(causes, req.Cause)
							return &workflowservice.RespondWorkflowTaskFailedResponse{}, nil
						}).AnyTimes()

					require.NoError(t, processor.processWorkflowTask(&workflowTask{task: evictionTestTask()}))

					// Clean up a run that was wrongly kept, whose goroutines would outlive the test.
					cached := cache.getWorkflowContext("run-id")
					if cached != nil {
						cached.Lock()
						cached.Unlock(errors.New("test cleanup"))
					}
					require.Nil(t, cached)
					require.Equal(t, []enumspb.WorkflowTaskFailedCause{failure.cause}, causes)
				})
			})
		}
	}
}

func TestQueryAnswerStoreFailureKeepsWorkflowCached(t *testing.T) {
	service := workflowservicemock.NewMockWorkflowServiceClient(gomock.NewController(t))
	processor, cache := evictionTestProcessor(t, service, false)
	service.EXPECT().RespondWorkflowTaskCompleted(gomock.Any(), gomock.Any()).
		Return(&workflowservice.RespondWorkflowTaskCompletedResponse{}, nil)
	require.NoError(t, processor.processWorkflowTask(&workflowTask{task: evictionTestTask()}))
	cached := cache.getWorkflowContext("run-id")
	require.NotNil(t, cached)

	processor.outboundPayloadVisitor = extstore.NewExternalStorageVisitor(unavailableStorageParams(t))
	service.EXPECT().RespondQueryTaskCompleted(gomock.Any(), gomock.Any()).DoAndReturn(
		func(_ context.Context, req *workflowservice.RespondQueryTaskCompletedRequest, _ ...grpc.CallOption) (*workflowservice.RespondQueryTaskCompletedResponse, error) {
			require.Equal(t, enumspb.WORKFLOW_TASK_FAILED_CAUSE_EXTERNAL_STORAGE_FAILURE, req.Cause)
			return &workflowservice.RespondQueryTaskCompletedResponse{}, nil
		})
	query := evictionTestTask()
	query.History = &historypb.History{}
	query.StartedEventId = 0
	query.PreviousStartedEventId = 3
	query.Query = &querypb.WorkflowQuery{QueryType: "status"}
	require.NoError(t, processor.processWorkflowTask(&workflowTask{task: query}))
	require.Same(t, cached, cache.getWorkflowContext("run-id"))
}
