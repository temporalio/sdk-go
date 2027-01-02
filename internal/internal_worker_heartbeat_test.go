package internal

import (
	"bytes"
	"context"
	"sync"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	"github.com/golang/mock/gomock"
	"github.com/stretchr/testify/require"
	commonpb "go.temporal.io/api/common/v1"
	enumspb "go.temporal.io/api/enums/v1"
	namespacepb "go.temporal.io/api/namespace/v1"
	nexuspb "go.temporal.io/api/nexus/v1"
	workerservicepb "go.temporal.io/api/nexusservices/workerservice/v1"
	taskqueuepb "go.temporal.io/api/taskqueue/v1"
	workerpb "go.temporal.io/api/worker/v1"
	"go.temporal.io/api/workflowservice/v1"
	"go.temporal.io/api/workflowservicemock/v1"
	"go.temporal.io/sdk/internal/common/metrics"
	ilog "go.temporal.io/sdk/internal/log"
	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
	"google.golang.org/protobuf/proto"
)

// TestStopCancelsInFlightHeartbeatRPC verifies that calling stop() on a
// sharedNamespaceWorker cancels an in-flight heartbeat RPC. Without the fix
// (using context.Background() for the RPC), stop() would hang forever because
// the blocked RPC prevents run() from seeing stopC. With the fix
// (workerCtx), stop() cancels the context first, unblocking the RPC.
func TestStopCancelsInFlightHeartbeatRPC(t *testing.T) {
	t.Parallel()
	synctest.Test(t, func(t *testing.T) {
		ctrl := gomock.NewController(t)
		mockService := workflowservicemock.NewMockWorkflowServiceClient(ctrl)

		mockService.EXPECT().GetSystemInfo(gomock.Any(), gomock.Any(), gomock.Any()).
			Return(&workflowservice.GetSystemInfoResponse{}, nil).AnyTimes()

		// Simulate an RPC that blocks until its context is cancelled.
		heartbeatStarted := false
		mockService.EXPECT().RecordWorkerHeartbeat(gomock.Any(), gomock.Any(), gomock.Any()).
			DoAndReturn(func(ctx context.Context, _ *workflowservice.RecordWorkerHeartbeatRequest, _ ...grpc.CallOption) (*workflowservice.RecordWorkerHeartbeatResponse, error) {
				heartbeatStarted = true
				<-ctx.Done()
				return nil, ctx.Err()
			}).AnyTimes()

		wfClient := NewServiceClient(mockService, nil, ClientOptions{})

		workerCtx, workerCtxCancel := context.WithCancel(t.Context())
		hw := &sharedNamespaceWorker{
			client:          wfClient,
			namespace:       "test-ns",
			interval:        50 * time.Millisecond,
			workerCtx:       workerCtx,
			workerCtxCancel: workerCtxCancel,
			callbacks: map[string]func() *workerpb.WorkerHeartbeat{
				"worker1": func() *workerpb.WorkerHeartbeat { return &workerpb.WorkerHeartbeat{} },
			},
			stopC:    make(chan struct{}),
			stoppedC: make(chan struct{}),
			logger:   ilog.NewDefaultLogger(),
		}
		hw.started.Store(true)
		go hw.run()

		synctest.Wait()
		if !heartbeatStarted {
			t.Fatal("heartbeat RPC did not start")
		}

		// stop() should return because workerCtxCancel() unblocks the in-flight RPC.
		hw.stop()
	})
}

func TestWorkerControlTaskQueueLifecycle(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name              string
		heartbeats        bool
		commands          bool
		heartbeatRejected bool
	}{
		{name: "unsupported"},
		{name: "commands without heartbeats", commands: true},
		{name: "heartbeats only", heartbeats: true},
		{name: "heartbeats and commands", heartbeats: true, commands: true},
		{name: "heartbeat rejected", heartbeats: true, commands: true, heartbeatRejected: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				ctrl := gomock.NewController(t)
				service := workflowservicemock.NewMockWorkflowServiceClient(ctrl)
				service.EXPECT().DescribeNamespace(gomock.Any(), gomock.Any(), gomock.Any()).
					Return(&workflowservice.DescribeNamespaceResponse{
						NamespaceInfo: &namespacepb.NamespaceInfo{Capabilities: &namespacepb.NamespaceInfo_Capabilities{
							WorkerHeartbeats: tc.heartbeats,
							WorkerCommands:   tc.commands,
						}},
					}, nil)
				if tc.heartbeats {
					service.EXPECT().GetSystemInfo(gomock.Any(), gomock.Any(), gomock.Any()).
						Return(&workflowservice.GetSystemInfoResponse{}, nil).AnyTimes()
					var heartbeatErr error
					if tc.heartbeatRejected {
						heartbeatErr = status.Error(codes.Unimplemented, "worker heartbeats not supported")
					}
					service.EXPECT().RecordWorkerHeartbeat(gomock.Any(), gomock.Any(), gomock.Any()).
						Return(&workflowservice.RecordWorkerHeartbeatResponse{}, heartbeatErr).AnyTimes()
				}
				if tc.heartbeats && tc.commands {
					service.EXPECT().PollNexusTaskQueue(gomock.Any(), gomock.Any(), gomock.Any()).
						DoAndReturn(func(ctx context.Context, _ *workflowservice.PollNexusTaskQueueRequest, _ ...grpc.CallOption) (*workflowservice.PollNexusTaskQueueResponse, error) {
							<-ctx.Done()
							return nil, ctx.Err()
						}).AnyTimes()
				}

				client := NewServiceClient(service, nil, ClientOptions{Namespace: "test-ns"})
				worker := NewAggregatedWorker(client, "worker-queue", WorkerOptions{})
				controlTaskQueue := func() string {
					return worker.executionParams.heartbeatManager.controlTaskQueue("test-ns", worker.workerInstanceKey)
				}
				require.Empty(t, controlTaskQueue())
				require.NoError(t, client.heartbeatManager.registerWorker(worker))
				synctest.Wait()
				if tc.heartbeats && tc.commands && !tc.heartbeatRejected {
					require.Equal(t, workerControlTaskQueue("test-ns", client.workerGroupingKey), controlTaskQueue())
				} else {
					require.Empty(t, controlTaskQueue())
				}
				client.heartbeatManager.unregisterWorker(worker)
				require.Empty(t, controlTaskQueue())
			})
		})
	}
}

// A worker constructed while another worker is running on the same client and
// namespace must receive pushed activity cancellations when it starts after that
// worker stops.
func TestWorkerCommandCancelActivityAfterSharedWorkerRestart(t *testing.T) {
	t.Parallel()
	synctest.Test(t, func(t *testing.T) {
		ctrl := gomock.NewController(t)
		service := workflowservicemock.NewMockWorkflowServiceClient(ctrl)
		service.EXPECT().DescribeNamespace(gomock.Any(), gomock.Any(), gomock.Any()).
			Return(&workflowservice.DescribeNamespaceResponse{
				NamespaceInfo: &namespacepb.NamespaceInfo{Capabilities: &namespacepb.NamespaceInfo_Capabilities{
					WorkerHeartbeats: true,
					WorkerCommands:   true,
				}},
			}, nil).AnyTimes()
		service.EXPECT().GetSystemInfo(gomock.Any(), gomock.Any(), gomock.Any()).
			Return(&workflowservice.GetSystemInfoResponse{}, nil).AnyTimes()
		service.EXPECT().RecordWorkerHeartbeat(gomock.Any(), gomock.Any(), gomock.Any()).
			Return(&workflowservice.RecordWorkerHeartbeatResponse{}, nil).AnyTimes()
		service.EXPECT().RespondNexusTaskCompleted(gomock.Any(), gomock.Any(), gomock.Any()).
			Return(&workflowservice.RespondNexusTaskCompletedResponse{}, nil).AnyTimes()
		commandTasks := make(chan *workflowservice.PollNexusTaskQueueResponse)
		service.EXPECT().PollNexusTaskQueue(gomock.Any(), gomock.Any(), gomock.Any()).
			DoAndReturn(func(ctx context.Context, _ *workflowservice.PollNexusTaskQueueRequest, _ ...grpc.CallOption) (*workflowservice.PollNexusTaskQueueResponse, error) {
				select {
				case task := <-commandTasks:
					return task, nil
				case <-ctx.Done():
					return nil, ctx.Err()
				}
			}).AnyTimes()

		client := NewServiceClient(service, nil, ClientOptions{Namespace: "test-ns"})
		workerA := newHeartbeatTestWorker(t, client)
		workerB := newHeartbeatTestWorker(t, client)

		require.NoError(t, workerA.registerHeartbeatWorker())
		synctest.Wait()
		workerA.unregisterHeartbeatWorker()
		require.NoError(t, workerB.registerHeartbeatWorker())
		defer workerB.unregisterHeartbeatWorker()
		synctest.Wait()
		require.Equal(t,
			workerControlTaskQueue("test-ns", client.workerGroupingKey),
			workerB.executionParams.heartbeatManager.controlTaskQueue("test-ns", workerB.workerInstanceKey))

		activityTaskToken := []byte{1, 2, 3, 4}
		activityCtx, activityCancel := context.WithCancelCause(t.Context())
		defer activityCancel(nil)
		unregisterActivity := workerB.executionParams.activityCancellationCallbacks.register(activityTaskToken, activityCancel)
		defer unregisterActivity()

		execReqBytes, err := proto.Marshal(&workerservicepb.ExecuteCommandsRequest{
			Commands: []*workerpb.WorkerCommand{{
				Type: &workerpb.WorkerCommand_CancelActivity{
					CancelActivity: &workerpb.CancelActivityCommand{TaskToken: activityTaskToken},
				},
			}},
		})
		require.NoError(t, err)
		commandTasks <- &workflowservice.PollNexusTaskQueueResponse{
			TaskToken: []byte{9, 9, 9},
			Request: &nexuspb.Request{Variant: &nexuspb.Request_StartOperation{
				StartOperation: &nexuspb.StartOperationRequest{Payload: &commonpb.Payload{Data: execReqBytes}},
			}},
		}
		synctest.Wait()
		require.True(t, IsCanceledError(context.Cause(activityCtx)), "activity context cause = %v", context.Cause(activityCtx))
	})
}

// A new shared namespace worker polls the same control task queue as the one it
// replaces, so it must not start polling until the old command poller exits.
// Otherwise the old poller can take a command it no longer has a worker for.
//
// This test runs in real time because synctest does not treat goroutines
// waiting on a mutex as durably blocked.
func TestSharedWorkerRestartWaitsForOldCommandPoller(t *testing.T) {
	t.Parallel()
	ctrl := gomock.NewController(t)
	service := workflowservicemock.NewMockWorkflowServiceClient(ctrl)
	service.EXPECT().DescribeNamespace(gomock.Any(), gomock.Any(), gomock.Any()).
		Return(&workflowservice.DescribeNamespaceResponse{
			NamespaceInfo: &namespacepb.NamespaceInfo{Capabilities: &namespacepb.NamespaceInfo_Capabilities{
				WorkerHeartbeats:             true,
				WorkerCommands:               true,
				WorkerPollCompleteOnShutdown: true,
			}},
		}, nil).AnyTimes()
	service.EXPECT().GetSystemInfo(gomock.Any(), gomock.Any(), gomock.Any()).
		Return(&workflowservice.GetSystemInfoResponse{}, nil).AnyTimes()
	service.EXPECT().RecordWorkerHeartbeat(gomock.Any(), gomock.Any(), gomock.Any()).
		Return(&workflowservice.RecordWorkerHeartbeatResponse{}, nil).AnyTimes()

	var activePolls atomic.Int32
	firstPollStarted := make(chan struct{})
	overlapped := make(chan struct{})
	var firstPollOnce, overlapOnce sync.Once
	service.EXPECT().PollNexusTaskQueue(gomock.Any(), gomock.Any(), gomock.Any()).
		DoAndReturn(func(ctx context.Context, _ *workflowservice.PollNexusTaskQueueRequest, _ ...grpc.CallOption) (*workflowservice.PollNexusTaskQueueResponse, error) {
			if activePolls.Add(1) > 1 {
				overlapOnce.Do(func() { close(overlapped) })
			}
			defer activePolls.Add(-1)
			firstPollOnce.Do(func() { close(firstPollStarted) })
			<-ctx.Done()
			return nil, ctx.Err()
		}).AnyTimes()

	shutdownStarted := make(chan struct{})
	releaseShutdown := make(chan struct{})
	release := sync.OnceFunc(func() { close(releaseShutdown) })
	var shutdownOnce sync.Once
	service.EXPECT().ShutdownWorker(gomock.Any(), gomock.Any(), gomock.Any()).
		DoAndReturn(func(context.Context, *workflowservice.ShutdownWorkerRequest, ...grpc.CallOption) (*workflowservice.ShutdownWorkerResponse, error) {
			shutdownOnce.Do(func() { close(shutdownStarted) })
			<-releaseShutdown
			return &workflowservice.ShutdownWorkerResponse{}, nil
		}).AnyTimes()

	client := NewServiceClient(service, nil, ClientOptions{Namespace: "test-ns", RPCTimeout: 100 * time.Millisecond})
	workerA := newHeartbeatTestWorker(t, client)
	workerB := newHeartbeatTestWorker(t, client)

	require.NoError(t, workerA.registerHeartbeatWorker())
	<-firstPollStarted

	unregisteredA := make(chan struct{})
	go func() {
		defer close(unregisteredA)
		workerA.unregisterHeartbeatWorker()
	}()
	<-shutdownStarted

	registeringB := make(chan struct{})
	registeredB := make(chan error, 1)
	go func() {
		close(registeringB)
		registeredB <- workerB.registerHeartbeatWorker()
	}()
	t.Cleanup(func() {
		release()
		<-unregisteredA
		if err := <-registeredB; err == nil {
			workerB.unregisterHeartbeatWorker()
		}
	})
	<-registeringB
	select {
	case <-overlapped:
		t.Fatal("new shared namespace worker polled while the old command poller was still running")
	case <-time.After(100 * time.Millisecond):
	}

	release()
	<-unregisteredA
	require.Eventually(t, func() bool { return activePolls.Load() == 1 }, time.Second, time.Millisecond)
	select {
	case <-overlapped:
		t.Fatal("new shared namespace worker polled while the old command poller was still running")
	default:
	}
}

// A worker must not advertise the control task queue until the shared namespace
// worker can deliver its commands.
func TestControlTaskQueueAdvertisedOnlyAfterRegistration(t *testing.T) {
	t.Parallel()
	synctest.Test(t, func(t *testing.T) {
		ctrl := gomock.NewController(t)
		service := workflowservicemock.NewMockWorkflowServiceClient(ctrl)
		service.EXPECT().DescribeNamespace(gomock.Any(), gomock.Any(), gomock.Any()).
			Return(&workflowservice.DescribeNamespaceResponse{
				NamespaceInfo: &namespacepb.NamespaceInfo{Capabilities: &namespacepb.NamespaceInfo_Capabilities{
					WorkerHeartbeats: true,
					WorkerCommands:   true,
				}},
			}, nil).AnyTimes()
		service.EXPECT().GetSystemInfo(gomock.Any(), gomock.Any(), gomock.Any()).
			Return(&workflowservice.GetSystemInfoResponse{}, nil).AnyTimes()
		service.EXPECT().RecordWorkerHeartbeat(gomock.Any(), gomock.Any(), gomock.Any()).
			Return(&workflowservice.RecordWorkerHeartbeatResponse{}, nil).AnyTimes()
		service.EXPECT().PollNexusTaskQueue(gomock.Any(), gomock.Any(), gomock.Any()).
			DoAndReturn(func(ctx context.Context, _ *workflowservice.PollNexusTaskQueueRequest, _ ...grpc.CallOption) (*workflowservice.PollNexusTaskQueueResponse, error) {
				<-ctx.Done()
				return nil, ctx.Err()
			}).AnyTimes()
		var advertisedQueue string
		service.EXPECT().PollActivityTaskQueue(gomock.Any(), gomock.Any(), gomock.Any()).
			DoAndReturn(func(_ context.Context, req *workflowservice.PollActivityTaskQueueRequest, _ ...grpc.CallOption) (*workflowservice.PollActivityTaskQueueResponse, error) {
				advertisedQueue = req.GetWorkerControlTaskQueue()
				return &workflowservice.PollActivityTaskQueueResponse{}, nil
			}).AnyTimes()

		client := NewServiceClient(service, nil, ClientOptions{Namespace: "test-ns"})
		workerA := newHeartbeatTestWorker(t, client)
		workerB := newHeartbeatTestWorker(t, client)
		require.NoError(t, workerA.registerHeartbeatWorker())
		defer workerA.unregisterHeartbeatWorker()
		synctest.Wait()

		pollerB := newActivityTaskPoller(nil, service, workerB.executionParams, nil)
		_, err := pollerB.poll(t.Context(), pollerGroupLease{})
		require.NoError(t, err)
		require.Empty(t, advertisedQueue)

		require.NoError(t, workerB.registerHeartbeatWorker())
		_, err = pollerB.poll(t.Context(), pollerGroupLease{})
		require.NoError(t, err)
		require.Equal(t, workerControlTaskQueue("test-ns", client.workerGroupingKey), advertisedQueue)

		workerB.unregisterHeartbeatWorker()
		_, err = pollerB.poll(t.Context(), pollerGroupLease{})
		require.NoError(t, err)
		require.Empty(t, advertisedQueue)
	})
}

// Worker.Start launches task pollers before it registers the worker's heartbeat.
// The server keeps the control task queue from the poll for the whole activity
// attempt, so a worker's first activity polls must advertise it when a shared
// namespace worker is already running.
func TestWorkerStartAdvertisesControlTaskQueueOnFirstActivityPoll(t *testing.T) {
	t.Parallel()
	ctrl := gomock.NewController(t)
	service := workflowservicemock.NewMockWorkflowServiceClient(ctrl)
	service.EXPECT().DescribeNamespace(gomock.Any(), gomock.Any(), gomock.Any()).
		Return(&workflowservice.DescribeNamespaceResponse{
			NamespaceInfo: &namespacepb.NamespaceInfo{Capabilities: &namespacepb.NamespaceInfo_Capabilities{
				WorkerHeartbeats: true,
				WorkerCommands:   true,
			}},
		}, nil).AnyTimes()
	service.EXPECT().GetSystemInfo(gomock.Any(), gomock.Any(), gomock.Any()).
		Return(&workflowservice.GetSystemInfoResponse{}, nil).AnyTimes()
	service.EXPECT().RecordWorkerHeartbeat(gomock.Any(), gomock.Any(), gomock.Any()).
		Return(&workflowservice.RecordWorkerHeartbeatResponse{}, nil).AnyTimes()
	service.EXPECT().ShutdownWorker(gomock.Any(), gomock.Any(), gomock.Any()).
		Return(&workflowservice.ShutdownWorkerResponse{}, nil).AnyTimes()
	service.EXPECT().PollNexusTaskQueue(gomock.Any(), gomock.Any(), gomock.Any()).
		DoAndReturn(func(ctx context.Context, _ *workflowservice.PollNexusTaskQueueRequest, _ ...grpc.CallOption) (*workflowservice.PollNexusTaskQueueResponse, error) {
			<-ctx.Done()
			return nil, ctx.Err()
		}).AnyTimes()
	firstActivityPoll := make(chan string, 1)
	service.EXPECT().PollActivityTaskQueue(gomock.Any(), gomock.Any(), gomock.Any()).
		DoAndReturn(func(ctx context.Context, req *workflowservice.PollActivityTaskQueueRequest, _ ...grpc.CallOption) (*workflowservice.PollActivityTaskQueueResponse, error) {
			select {
			case firstActivityPoll <- req.GetWorkerControlTaskQueue():
			default:
			}
			<-ctx.Done()
			return nil, ctx.Err()
		}).AnyTimes()

	client := NewServiceClient(service, nil, ClientOptions{Namespace: "test-ns"})
	workerA := newHeartbeatTestWorker(t, client)
	require.NoError(t, workerA.registerHeartbeatWorker())
	defer workerA.unregisterHeartbeatWorker()
	controlTaskQueue := workerControlTaskQueue("test-ns", client.workerGroupingKey)
	require.Eventually(t, func() bool {
		return client.heartbeatManager.controlTaskQueue("test-ns", workerA.workerInstanceKey) == controlTaskQueue
	}, time.Second, time.Millisecond)

	workerB := NewAggregatedWorker(client, "worker-b-queue", WorkerOptions{DisableWorkflowWorker: true})
	workerB.RegisterActivity(testActivityNoResult)
	// Hold heartbeat registration so worker B's first activity poll happens before it.
	client.heartbeatManager.workersMutex.Lock()
	started := make(chan error, 1)
	go func() {
		started <- workerB.Start()
	}()
	advertised := <-firstActivityPoll
	client.heartbeatManager.workersMutex.Unlock()
	require.NoError(t, <-started)
	defer workerB.Stop()

	require.Equal(t, controlTaskQueue, advertised)
}

func TestWorkerCommandPollShutdown(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name               string
		graceful           bool
		serverFinishesPoll bool
	}{
		{name: "server finishes poll", graceful: true, serverFinishesPoll: true},
		{name: "server leaves poll open", graceful: true},
		{name: "legacy namespace"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				service := workflowservicemock.NewMockWorkflowServiceClient(gomock.NewController(t))
				service.EXPECT().DescribeNamespace(gomock.Any(), gomock.Any(), gomock.Any()).
					Return(&workflowservice.DescribeNamespaceResponse{
						NamespaceInfo: &namespacepb.NamespaceInfo{Capabilities: &namespacepb.NamespaceInfo_Capabilities{
							WorkerHeartbeats: true, WorkerCommands: true, WorkerPollCompleteOnShutdown: tc.graceful,
						}},
					}, nil)
				service.EXPECT().GetSystemInfo(gomock.Any(), gomock.Any(), gomock.Any()).
					Return(&workflowservice.GetSystemInfoResponse{}, nil).AnyTimes()
				service.EXPECT().RecordWorkerHeartbeat(gomock.Any(), gomock.Any(), gomock.Any()).
					Return(&workflowservice.RecordWorkerHeartbeatResponse{}, nil).AnyTimes()

				finishPoll := make(chan struct{})
				pollResult := make(chan error, 1)
				var pollCtx context.Context
				var pollReq *workflowservice.PollNexusTaskQueueRequest
				service.EXPECT().PollNexusTaskQueue(gomock.Any(), gomock.Any(), gomock.Any()).
					DoAndReturn(func(ctx context.Context, req *workflowservice.PollNexusTaskQueueRequest, _ ...grpc.CallOption) (*workflowservice.PollNexusTaskQueueResponse, error) {
						pollCtx, pollReq = ctx, req
						select {
						case <-finishPoll:
							pollResult <- ctx.Err()
							return &workflowservice.PollNexusTaskQueueResponse{}, ctx.Err()
						case <-ctx.Done():
							pollResult <- ctx.Err()
							return nil, ctx.Err()
						}
					})

				var shutdownReq *workflowservice.ShutdownWorkerRequest
				if tc.graceful {
					service.EXPECT().ShutdownWorker(gomock.Any(), gomock.Any(), gomock.Any()).
						DoAndReturn(func(_ context.Context, req *workflowservice.ShutdownWorkerRequest, _ ...grpc.CallOption) (*workflowservice.ShutdownWorkerResponse, error) {
							shutdownReq = req
							return &workflowservice.ShutdownWorkerResponse{}, nil
						})
				}

				client := NewServiceClient(service, nil, ClientOptions{Namespace: "test-ns", RPCTimeout: time.Second})
				worker := NewAggregatedWorker(client, "worker-queue", WorkerOptions{})
				otherWorker := NewAggregatedWorker(client, "other-worker-queue", WorkerOptions{})
				require.NoError(t, client.heartbeatManager.registerWorker(worker))
				require.NoError(t, client.heartbeatManager.registerWorker(otherWorker))
				synctest.Wait()
				require.NotNil(t, pollReq)

				client.heartbeatManager.unregisterWorker(otherWorker)
				require.NoError(t, pollCtx.Err())

				stopped := make(chan struct{})
				go func() {
					client.heartbeatManager.unregisterWorker(worker)
					close(stopped)
				}()
				if tc.graceful {
					synctest.Wait()
					require.NotNil(t, shutdownReq)
					require.Equal(t, pollReq.GetNamespace(), shutdownReq.GetNamespace())
					require.Equal(t, pollReq.GetTaskQueue().GetName(), shutdownReq.GetTaskQueue())
					require.Equal(t, pollReq.GetWorkerInstanceKey(), shutdownReq.GetWorkerInstanceKey())
					require.Equal(t, []enumspb.TaskQueueType{enumspb.TASK_QUEUE_TYPE_NEXUS}, shutdownReq.GetTaskQueueTypes())
					require.NoError(t, pollCtx.Err())
				}
				if tc.serverFinishesPoll {
					close(finishPoll)
					require.NoError(t, <-pollResult)
				} else {
					require.ErrorIs(t, <-pollResult, context.Canceled)
				}
				<-stopped
			})
		})
	}
}

func TestWorkerCommandPollUsesWorkerCommandsQueue(t *testing.T) {
	t.Parallel()

	ctrl := gomock.NewController(t)
	mockService := workflowservicemock.NewMockWorkflowServiceClient(ctrl)

	const (
		namespace    = "test-ns"
		controlQueue = "temporal-sys/worker-commands/test-ns/grouping-key"
		workerKey    = "worker-command-worker"
		workerIdent  = "worker-identity"
	)

	mockService.EXPECT().PollNexusTaskQueue(gomock.Any(), gomock.Any(), gomock.Any()).
		DoAndReturn(func(_ context.Context, req *workflowservice.PollNexusTaskQueueRequest, _ ...grpc.CallOption) (*workflowservice.PollNexusTaskQueueResponse, error) {
			if req.Namespace != namespace {
				t.Fatalf("namespace = %q, want %q", req.Namespace, namespace)
			}
			if req.Identity != workerIdent {
				t.Fatalf("identity = %q, want %q", req.Identity, workerIdent)
			}
			if req.WorkerInstanceKey != workerKey {
				t.Fatalf("worker instance key = %q, want %q", req.WorkerInstanceKey, workerKey)
			}
			if req.TaskQueue.GetName() != controlQueue {
				t.Fatalf("task queue = %q, want %q", req.TaskQueue.GetName(), controlQueue)
			}
			if req.TaskQueue.GetKind() != enumspb.TASK_QUEUE_KIND_WORKER_COMMANDS {
				t.Fatalf("task queue kind = %v, want worker commands", req.TaskQueue.GetKind())
			}
			if req.DeploymentOptions.GetBuildId() != "1.0" {
				t.Fatalf("build ID = %q, want %q", req.DeploymentOptions.GetBuildId(), "1.0")
			}
			if req.DeploymentOptions.GetWorkerVersioningMode() != enumspb.WORKER_VERSIONING_MODE_UNVERSIONED {
				t.Fatalf("worker versioning mode = %v, want unversioned", req.DeploymentOptions.GetWorkerVersioningMode())
			}
			return &workflowservice.PollNexusTaskQueueResponse{}, nil
		})

	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	hw := &sharedNamespaceWorker{
		client: &WorkflowClient{
			workflowService: mockService,
			identity:        workerIdent,
		},
		namespace:              namespace,
		workerCtx:              ctx,
		workerControlTaskQueue: controlQueue,
		workerInstanceKey:      workerKey,
		metricsHandler:         metrics.NopHandler,
	}

	if _, err := hw.pollWorkerCommandTask(ctx, ""); err != nil {
		t.Fatal(err)
	}
}

func TestWorkerCommandFailureDiagnostics(t *testing.T) {
	t.Run("disabled", func(t *testing.T) {
		t.Setenv("TEMPORAL_ENABLE_WORKER_COMMAND_METRICS", "")
		checkWorkerCommandFailureDiagnostics(t, false)
	})
	t.Run("enabled", func(t *testing.T) {
		t.Setenv("TEMPORAL_ENABLE_WORKER_COMMAND_METRICS", "true")
		checkWorkerCommandFailureDiagnostics(t, true)
	})
}

func checkWorkerCommandFailureDiagnostics(t *testing.T, workerMetricsEnabled bool) {
	t.Helper()
	synctest.Test(t, func(t *testing.T) {
		const queue = "temporal-sys/worker-commands/test-ns/grouping-key"
		ctx, cancel := context.WithCancel(t.Context())
		defer cancel()
		handler := metrics.NewCapturingHandler()
		logger := ilog.NewMemoryLogger()
		mockService := workflowservicemock.NewMockWorkflowServiceClient(gomock.NewController(t))
		interceptors := requiredInterceptors(&ClientOptions{}, &atomic.Bool{})
		runRPC := func(ctx context.Context, method string, req any, attempt func() error) error {
			invoke := func(context.Context, string, any, any, *grpc.ClientConn, ...grpc.CallOption) error {
				return attempt()
			}
			for i := len(interceptors) - 1; i >= 0; i-- {
				interceptor, next := interceptors[i], invoke
				invoke = func(ctx context.Context, method string, req, reply any, cc *grpc.ClientConn, opts ...grpc.CallOption) error {
					return interceptor(ctx, method, req, reply, cc, next, opts...)
				}
			}
			return invoke(ctx, workflowservice.WorkflowService_ServiceDesc.ServiceName+"/"+method, req, nil, nil)
		}

		var pollAttempts int
		var replyAttempts atomic.Int32
		var retryableReplyFailed atomic.Bool
		mockService.EXPECT().PollNexusTaskQueue(gomock.Any(), gomock.Any(), gomock.Any()).
			DoAndReturn(func(ctx context.Context, req *workflowservice.PollNexusTaskQueueRequest, _ ...grpc.CallOption) (*workflowservice.PollNexusTaskQueueResponse, error) {
				require.Equal(t, queue, req.GetTaskQueue().GetName())
				err := runRPC(ctx, "PollNexusTaskQueue", req, func() error {
					pollAttempts++
					switch pollAttempts {
					case 1:
						return status.Error(codes.PermissionDenied, "terminal poll failure")
					case 2:
						return status.Error(codes.Unavailable, "retryable poll failure")
					}
					return nil
				})
				if err != nil {
					return nil, err
				}
				if pollAttempts == 5 {
					cancel()
					return nil, nil
				}
				return &workflowservice.PollNexusTaskQueueResponse{
					TaskToken: []byte{byte(pollAttempts)},
					Request: &nexuspb.Request{Variant: &nexuspb.Request_StartOperation{
						StartOperation: &nexuspb.StartOperationRequest{},
					}},
				}, nil
			}).AnyTimes()
		mockService.EXPECT().RespondNexusTaskCompleted(gomock.Any(), gomock.Any(), gomock.Any()).
			DoAndReturn(func(ctx context.Context, req *workflowservice.RespondNexusTaskCompletedRequest, _ ...grpc.CallOption) (*workflowservice.RespondNexusTaskCompletedResponse, error) {
				err := runRPC(ctx, "RespondNexusTaskCompleted", req, func() error {
					replyAttempts.Add(1)
					if bytes.Equal(req.GetTaskToken(), []byte{4}) {
						return status.Error(codes.PermissionDenied, "terminal reply failure")
					}
					if !retryableReplyFailed.Swap(true) {
						return status.Error(codes.Unavailable, "retryable reply failure")
					}
					return nil
				})
				return &workflowservice.RespondNexusTaskCompletedResponse{}, err
			}).Times(2)
		hw := &sharedNamespaceWorker{
			client:                 &WorkflowClient{workflowService: mockService},
			namespace:              "test-ns",
			workerCtx:              ctx,
			workerControlTaskQueue: queue,
			metricsHandler:         handler.WithTags(metrics.RootTags("test-ns")),
			pollerGroups:           newTestPollerGroupManager(),
			logger:                 logger,
		}
		hw.runWorkerCommands(ctx)

		require.Equal(t, 5, pollAttempts)
		require.EqualValues(t, 3, replyAttempts.Load())
		lines := logger.Lines()
		require.Len(t, lines, 2)
		require.Regexp(t, "^WARN +Failed polling worker command task TaskQueue "+queue, lines[0])
		require.Regexp(t, "^WARN +Failed handling worker command task TaskQueue "+queue, lines[1])

		counts := map[string]int64{}
		workerCounts := map[string]int64{}
		for _, counter := range handler.Counters() {
			if counter.Tags[metrics.TaskQueueTagName] == queue {
				require.Empty(t, counter.Tags[metrics.WorkerCommandsTagName])
				workerCounts[counter.Name] += counter.Value()
				continue
			}
			require.Equal(t, "true", counter.Tags[metrics.WorkerCommandsTagName])
			require.Equal(t, metrics.NoneTagValue, counter.Tags[metrics.TaskQueueTagName])
			counts[counter.Name] += counter.Value()
		}
		require.EqualValues(t, 4, counts[metrics.TemporalLongRequest])
		require.EqualValues(t, 2, counts[metrics.TemporalRequest])
		require.EqualValues(t, 1, counts[metrics.TemporalLongRequestFailure])
		require.EqualValues(t, 1, counts[metrics.TemporalRequestFailure])
		require.EqualValues(t, 2, counts[metrics.TemporalLongRequestFailure+attemptSuffix])
		require.EqualValues(t, 2, counts[metrics.TemporalRequestFailure+attemptSuffix])

		timerNames := map[string]bool{}
		var taskTimings int64
		for _, timer := range handler.Timers() {
			if timer.Name == metrics.NexusTaskExecutionLatency {
				require.Equal(t, queue, timer.Tags[metrics.TaskQueueTagName])
				require.Empty(t, timer.Tags[metrics.WorkerCommandsTagName])
				taskTimings += timer.Count()
				continue
			}
			require.Equal(t, "true", timer.Tags[metrics.WorkerCommandsTagName])
			require.Equal(t, metrics.NoneTagValue, timer.Tags[metrics.TaskQueueTagName])
			timerNames[timer.Name] = true
		}
		require.True(t, timerNames[metrics.TemporalLongRequestLatency])
		require.True(t, timerNames[metrics.TemporalRequestLatency])

		if workerMetricsEnabled {
			require.Equal(t, map[string]int64{
				metrics.WorkerStartCounter: 1,
				metrics.PollerStartCounter: 1,
			}, workerCounts)
			require.EqualValues(t, 2, taskTimings)
			require.Len(t, handler.Gauges(), 1)
			pollers := handler.Gauges()[0]
			require.Equal(t, metrics.NumPoller, pollers.Name)
			require.Equal(t, queue, pollers.Tags[metrics.TaskQueueTagName])
			require.Empty(t, pollers.Tags[metrics.WorkerCommandsTagName])
		} else {
			require.Empty(t, workerCounts)
			require.Zero(t, taskTimings)
			require.Empty(t, handler.Gauges())
		}
	})
}

func TestWorkerCommandFirstPollUsesDescribeNamespacePollerGroups(t *testing.T) {
	t.Parallel()

	ctrl := gomock.NewController(t)
	mockService := workflowservicemock.NewMockWorkflowServiceClient(ctrl)
	const (
		namespace = "test-ns"
		groupID   = "described-poller-group"
	)

	mockService.EXPECT().DescribeNamespace(gomock.Any(), gomock.Any(), gomock.Any()).
		Return(&workflowservice.DescribeNamespaceResponse{
			NamespaceInfo: &namespacepb.NamespaceInfo{Capabilities: &namespacepb.NamespaceInfo_Capabilities{
				WorkerHeartbeats: true,
			}},
			PollerGroupsInfo: testPollerGroupsInfo(1, []*taskqueuepb.PollerGroupInfo{{Id: groupID, Weight: 1}}),
		}, nil)
	mockService.EXPECT().PollNexusTaskQueue(gomock.Any(), gomock.Any(), gomock.Any()).
		DoAndReturn(func(_ context.Context, req *workflowservice.PollNexusTaskQueueRequest, _ ...grpc.CallOption) (*workflowservice.PollNexusTaskQueueResponse, error) {
			require.Equal(t, groupID, req.GetPollerGroupId())
			return &workflowservice.PollNexusTaskQueueResponse{}, nil
		})

	client := NewServiceClient(mockService, nil, ClientOptions{Namespace: namespace})
	hw := client.heartbeatManager.sharedNamespaceWorkerForLocked(namespace)
	defer hw.workerCtxCancel()
	hw.started.Store(true)
	worker := NewAggregatedWorker(client, "worker-queue", WorkerOptions{})
	require.NoError(t, client.heartbeatManager.registerWorker(worker))

	lease := hw.pollerGroups.reserve()
	defer lease.release()
	_, err := hw.pollWorkerCommand(hw.workerCtx, lease)
	require.NoError(t, err)
}

func TestWorkerCommandPollUsesPollerGroups(t *testing.T) {
	t.Parallel()

	ctrl := gomock.NewController(t)
	mockService := workflowservicemock.NewMockWorkflowServiceClient(ctrl)
	const groupID = "poller-group"

	gomock.InOrder(
		mockService.EXPECT().PollNexusTaskQueue(gomock.Any(), gomock.Any(), gomock.Any()).
			DoAndReturn(func(_ context.Context, req *workflowservice.PollNexusTaskQueueRequest, _ ...grpc.CallOption) (*workflowservice.PollNexusTaskQueueResponse, error) {
				if req.GetPollerGroupId() != "" {
					t.Fatalf("first poller group = %q, want empty", req.GetPollerGroupId())
				}
				return &workflowservice.PollNexusTaskQueueResponse{
					PollerGroupsInfo: testPollerGroupsInfo(1, []*taskqueuepb.PollerGroupInfo{{Id: groupID, Weight: 1}}),
				}, nil
			}),
		mockService.EXPECT().PollNexusTaskQueue(gomock.Any(), gomock.Any(), gomock.Any()).
			DoAndReturn(func(_ context.Context, req *workflowservice.PollNexusTaskQueueRequest, _ ...grpc.CallOption) (*workflowservice.PollNexusTaskQueueResponse, error) {
				if req.GetPollerGroupId() != groupID {
					t.Fatalf("second poller group = %q, want %q", req.GetPollerGroupId(), groupID)
				}
				return &workflowservice.PollNexusTaskQueueResponse{}, nil
			}),
	)

	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	hw := &sharedNamespaceWorker{
		client: &WorkflowClient{
			workflowService: mockService,
		},
		workerCtx:              ctx,
		workerControlTaskQueue: "worker-commands",
		metricsHandler:         metrics.NopHandler,
		pollerGroups:           newTestPollerGroupManager(),
	}

	poll := func() {
		lease := hw.pollerGroups.reserve()
		defer lease.release()
		_, err := hw.pollWorkerCommand(ctx, lease)
		require.NoError(t, err)
	}
	poll()
	poll()
}

func TestWorkerCommandsMaintainPollerGroupCoverage(t *testing.T) {
	t.Parallel()

	ctrl := gomock.NewController(t)
	mockService := workflowservicemock.NewMockWorkflowServiceClient(ctrl)
	groups := []*taskqueuepb.PollerGroupInfo{
		{Id: "group-a", Weight: 1},
		{Id: "group-b", Weight: 1},
	}
	started := make(chan string, len(groups))
	var pollCount atomic.Int32

	mockService.EXPECT().PollNexusTaskQueue(gomock.Any(), gomock.Any(), gomock.Any()).
		DoAndReturn(func(ctx context.Context, req *workflowservice.PollNexusTaskQueueRequest, _ ...grpc.CallOption) (*workflowservice.PollNexusTaskQueueResponse, error) {
			if pollCount.Add(1) == 1 {
				if req.GetPollerGroupId() != groups[0].GetId() {
					t.Errorf("initial poller group = %q, want %q", req.GetPollerGroupId(), groups[0].GetId())
				}
				return &workflowservice.PollNexusTaskQueueResponse{
					PollerGroupsInfo: testPollerGroupsInfo(2, groups),
				}, nil
			}
			select {
			case started <- req.GetPollerGroupId():
			default:
			}
			<-ctx.Done()
			return nil, ctx.Err()
		}).AnyTimes()

	ctx, cancel := context.WithCancel(t.Context())
	pollerGroups := newTestPollerGroupManager()
	pollerGroups.updateGroups(testPollerGroupsInfo(1, groups[:1]))
	hw := &sharedNamespaceWorker{
		client: &WorkflowClient{
			workflowService: mockService,
		},
		workerCtx:              ctx,
		workerControlTaskQueue: "worker-commands",
		metricsHandler:         metrics.NopHandler,
		logger:                 ilog.NewNopLogger(),
		pollerGroups:           pollerGroups,
	}
	done := make(chan struct{})
	go func() {
		hw.runWorkerCommands(ctx)
		close(done)
	}()

	seen := make(map[string]struct{}, len(groups))
	for len(seen) < len(groups) {
		select {
		case groupID := <-started:
			seen[groupID] = struct{}{}
		case <-time.After(5 * time.Second):
			cancel()
			<-done
			t.Fatalf("timed out waiting for group coverage; saw %v", seen)
		}
	}
	for _, group := range groups {
		if _, ok := seen[group.GetId()]; !ok {
			cancel()
			<-done
			t.Fatalf("missing pending poll for group %q; saw %v", group.GetId(), seen)
		}
	}

	cancel()
	select {
	case <-done:
	case <-time.After(5 * time.Second):
		t.Fatal("timed out stopping worker command pollers")
	}

	pollerGroups.mu.Lock()
	defer pollerGroups.mu.Unlock()
	for _, group := range pollerGroups.groups {
		require.Zero(t, group.pendingPollCount)
	}
}

func TestWorkerCommandPollErrorBackoff(t *testing.T) {
	t.Parallel()
	synctest.Test(t, func(t *testing.T) {
		ctrl := gomock.NewController(t)
		mockService := workflowservicemock.NewMockWorkflowServiceClient(ctrl)
		ctx, cancel := context.WithCancel(t.Context())
		defer cancel()

		pollTimes := make(chan time.Time, 2)
		var pollCount atomic.Int32
		mockService.EXPECT().PollNexusTaskQueue(gomock.Any(), gomock.Any(), gomock.Any()).
			DoAndReturn(func(context.Context, *workflowservice.PollNexusTaskQueueRequest, ...grpc.CallOption) (*workflowservice.PollNexusTaskQueueResponse, error) {
				pollTimes <- time.Now()
				if pollCount.Add(1) == 2 {
					cancel()
				}
				return nil, status.Error(codes.Unavailable, "unavailable")
			}).AnyTimes()

		hw := &sharedNamespaceWorker{
			client: &WorkflowClient{
				workflowService: mockService,
			},
			workerCtx:              ctx,
			workerControlTaskQueue: "worker-commands",
			metricsHandler:         metrics.NopHandler,
			logger:                 ilog.NewNopLogger(),
			pollerGroups:           newTestPollerGroupManager(),
		}
		done := make(chan struct{})
		go func() {
			hw.runWorkerCommands(ctx)
			close(done)
		}()

		synctest.Wait()
		<-done
		firstPoll := <-pollTimes
		secondPoll := <-pollTimes
		require.GreaterOrEqual(t, secondPoll.Sub(firstPoll), time.Second)
	})
}

func TestCanceledCommandNoPoll(t *testing.T) {
	t.Parallel()
	synctest.Test(t, func(t *testing.T) {
		ctrl := gomock.NewController(t)
		mockService := workflowservicemock.NewMockWorkflowServiceClient(ctrl)
		ctx, cancel := context.WithCancel(t.Context())
		cancel()

		pollRelease := make(chan struct{})
		defer close(pollRelease)
		var pollCount atomic.Int32
		mockService.EXPECT().PollNexusTaskQueue(gomock.Any(), gomock.Any(), gomock.Any()).
			DoAndReturn(func(context.Context, *workflowservice.PollNexusTaskQueueRequest, ...grpc.CallOption) (*workflowservice.PollNexusTaskQueueResponse, error) {
				pollCount.Add(1)
				<-pollRelease
				return nil, context.Canceled
			}).AnyTimes()

		hw := &sharedNamespaceWorker{
			client: &WorkflowClient{
				workflowService: mockService,
			},
			workerCtx:              ctx,
			workerControlTaskQueue: "worker-commands",
			metricsHandler:         metrics.NopHandler,
			logger:                 ilog.NewNopLogger(),
			pollerGroups:           newTestPollerGroupManager(),
		}
		done := make(chan struct{})
		go func() {
			hw.runWorkerCommands(ctx)
			close(done)
		}()

		synctest.Wait()

		// Cancellation before startup must prevent the first poll.
		require.Zero(t, pollCount.Load())
		<-done
	})
}

func TestWorkerCommandSlots(t *testing.T) {
	t.Parallel()
	synctest.Test(t, func(t *testing.T) {
		ctrl := gomock.NewController(t)
		mockService := workflowservicemock.NewMockWorkflowServiceClient(ctrl)
		ctx, cancel := context.WithCancel(t.Context())
		defer cancel()

		commandPayload, err := proto.Marshal(&workerservicepb.ExecuteCommandsRequest{})
		require.NoError(t, err)
		commandRequest := &nexuspb.Request{
			Variant: &nexuspb.Request_StartOperation{
				StartOperation: &nexuspb.StartOperationRequest{
					Payload: &commonpb.Payload{Data: commandPayload},
				},
			},
		}

		completionRelease := make(chan struct{})
		defer close(completionRelease)
		var completionCount atomic.Int32
		mockService.EXPECT().RespondNexusTaskCompleted(gomock.Any(), gomock.Any(), gomock.Any()).
			DoAndReturn(func(context.Context, *workflowservice.RespondNexusTaskCompletedRequest, ...grpc.CallOption) (*workflowservice.RespondNexusTaskCompletedResponse, error) {
				completionCount.Add(1)
				<-completionRelease
				return &workflowservice.RespondNexusTaskCompletedResponse{}, nil
			}).AnyTimes()

		firstPollRelease := make(chan struct{})
		var pollCount atomic.Int32
		mockService.EXPECT().PollNexusTaskQueue(gomock.Any(), gomock.Any(), gomock.Any()).
			DoAndReturn(func(ctx context.Context, _ *workflowservice.PollNexusTaskQueueRequest, _ ...grpc.CallOption) (*workflowservice.PollNexusTaskQueueResponse, error) {
				poll := pollCount.Add(1)
				if poll == 1 {
					select {
					case <-firstPollRelease:
					case <-ctx.Done():
						return nil, ctx.Err()
					}
				}
				if poll <= 5 {
					return &workflowservice.PollNexusTaskQueueResponse{
						TaskToken: []byte{byte(poll)},
						Request:   commandRequest,
					}, nil
				}
				<-ctx.Done()
				return nil, ctx.Err()
			}).AnyTimes()

		hw := &sharedNamespaceWorker{
			client: &WorkflowClient{
				workflowService: mockService,
			},
			workerCtx:              ctx,
			workerControlTaskQueue: "worker-commands",
			metricsHandler:         metrics.NopHandler,
			logger:                 ilog.NewNopLogger(),
			pollerGroups:           newTestPollerGroupManager(),
		}
		done := make(chan struct{})
		go func() {
			hw.runWorkerCommands(ctx)
			close(done)
		}()

		synctest.Wait()
		require.EqualValues(t, 1, pollCount.Load(), "only one poll should be in flight")
		close(firstPollRelease)

		synctest.Wait()
		require.EqualValues(t, 5, completionCount.Load(), "five commands can be awaiting acknowledgment")
		require.EqualValues(t, 5, pollCount.Load(), "all slots are occupied until a command is acknowledged")

		completionRelease <- struct{}{}
		synctest.Wait()
		require.EqualValues(t, 6, pollCount.Load(), "polling resumes when a slot becomes available")

		cancel()
		for range 4 {
			completionRelease <- struct{}{}
		}
		<-done
	})
}

func TestWorkerCommandCancelActivity(t *testing.T) {
	t.Parallel()

	ctrl := gomock.NewController(t)
	mockService := workflowservicemock.NewMockWorkflowServiceClient(ctrl)

	activityTaskToken := []byte{1, 2, 3, 4}
	execReqBytes, err := proto.Marshal(&workerservicepb.ExecuteCommandsRequest{
		Commands: []*workerpb.WorkerCommand{
			{
				Type: &workerpb.WorkerCommand_CancelActivity{
					CancelActivity: &workerpb.CancelActivityCommand{TaskToken: activityTaskToken},
				},
			},
		},
	})
	if err != nil {
		t.Fatal(err)
	}

	mockService.EXPECT().RespondNexusTaskCompleted(gomock.Any(), gomock.Any(), gomock.Any()).
		DoAndReturn(func(_ context.Context, req *workflowservice.RespondNexusTaskCompletedRequest, _ ...grpc.CallOption) (*workflowservice.RespondNexusTaskCompletedResponse, error) {
			if req.Namespace != "test-ns" {
				t.Fatalf("namespace = %q, want test-ns", req.Namespace)
			}
			if !bytes.Equal(req.TaskToken, []byte{9, 9, 9}) {
				t.Fatalf("task token = %v, want [9 9 9]", req.TaskToken)
			}
			if req.PollerGroupId != "poller-group" {
				t.Fatalf("poller group = %q, want poller-group", req.PollerGroupId)
			}
			var execResp workerservicepb.ExecuteCommandsResponse
			if err := proto.Unmarshal(req.GetResponse().GetStartOperation().GetSyncSuccess().GetPayload().GetData(), &execResp); err != nil {
				t.Fatal(err)
			}
			if len(execResp.GetResults()) != 1 || execResp.GetResults()[0].GetCancelActivity() == nil {
				t.Fatalf("unexpected worker command results: %v", execResp.GetResults())
			}
			return &workflowservice.RespondNexusTaskCompletedResponse{}, nil
		})

	cancellations := newActivityCancellationCallbacks()
	activityCtx, activityCancel := context.WithCancelCause(t.Context())
	defer activityCancel(nil)
	unregisterActivity := cancellations.register(activityTaskToken, activityCancel)
	defer unregisterActivity()
	hw := &sharedNamespaceWorker{
		client: &WorkflowClient{
			workflowService: mockService,
			identity:        "worker-identity",
		},
		namespace:      "test-ns",
		metricsHandler: metrics.NopHandler,
		activityCancellationCallbacks: map[string]*activityCancellationCallbacks{
			"worker1": cancellations,
		},
	}

	err = hw.handleWorkerCommandTask(&workflowservice.PollNexusTaskQueueResponse{
		TaskToken:     []byte{9, 9, 9},
		PollerGroupId: "poller-group",
		Request: &nexuspb.Request{
			Variant: &nexuspb.Request_StartOperation{
				StartOperation: &nexuspb.StartOperationRequest{
					Payload: &commonpb.Payload{Data: execReqBytes},
				},
			},
		},
	}, metrics.NopHandler)
	if err != nil {
		t.Fatal(err)
	}
	if !IsCanceledError(context.Cause(activityCtx)) {
		t.Fatalf("activity context cause = %v, want canceled error", context.Cause(activityCtx))
	}
}

func TestWorkerCommandsDisabledDoesNotPoll(t *testing.T) {
	t.Parallel()
	synctest.Test(t, func(t *testing.T) {
		ctrl := gomock.NewController(t)
		mockService := workflowservicemock.NewMockWorkflowServiceClient(ctrl)
		mockService.EXPECT().GetSystemInfo(gomock.Any(), gomock.Any(), gomock.Any()).
			Return(&workflowservice.GetSystemInfoResponse{}, nil).AnyTimes()
		mockService.EXPECT().RecordWorkerHeartbeat(gomock.Any(), gomock.Any(), gomock.Any()).
			Return(&workflowservice.RecordWorkerHeartbeatResponse{}, nil).AnyTimes()
		wfClient := NewServiceClient(mockService, nil, ClientOptions{
			Namespace: "test-ns",
			Identity:  "worker-identity",
		})

		workerCtx, workerCtxCancel := context.WithCancel(t.Context())
		hw := &sharedNamespaceWorker{
			client:                  wfClient,
			namespace:               "test-ns",
			interval:                10 * time.Millisecond,
			workerCtx:               workerCtx,
			workerCtxCancel:         workerCtxCancel,
			callbacks:               map[string]func() *workerpb.WorkerHeartbeat{"worker1": func() *workerpb.WorkerHeartbeat { return &workerpb.WorkerHeartbeat{} }},
			workerCommandsSupported: false,
			workerControlTaskQueue:  "temporal-sys/worker-commands/test-ns/grouping-key",
			workerInstanceKey:       "worker-command-worker",
			metricsHandler:          metrics.NopHandler,
			stopC:                   make(chan struct{}),
			stoppedC:                make(chan struct{}),
			logger:                  ilog.NewDefaultLogger(),
		}
		hw.started.Store(true)
		go hw.run()
		time.Sleep(25 * time.Millisecond)
		hw.stop()
	})
}

func TestWorkerHeartbeatSendsImmediatelyWithIdentity(t *testing.T) {
	t.Parallel()
	synctest.Test(t, func(t *testing.T) {
		ctrl := gomock.NewController(t)
		mockService := workflowservicemock.NewMockWorkflowServiceClient(ctrl)

		mockService.EXPECT().GetSystemInfo(gomock.Any(), gomock.Any(), gomock.Any()).
			Return(&workflowservice.GetSystemInfoResponse{}, nil).AnyTimes()

		var request *workflowservice.RecordWorkerHeartbeatRequest
		mockService.EXPECT().RecordWorkerHeartbeat(gomock.Any(), gomock.Any(), gomock.Any()).
			DoAndReturn(func(_ context.Context, req *workflowservice.RecordWorkerHeartbeatRequest, _ ...grpc.CallOption) (*workflowservice.RecordWorkerHeartbeatResponse, error) {
				request = req
				return &workflowservice.RecordWorkerHeartbeatResponse{}, nil
			}).AnyTimes()

		wfClient := NewServiceClient(mockService, nil, ClientOptions{
			Namespace:               "test-ns",
			Identity:                "test-client-identity",
			WorkerHeartbeatInterval: time.Minute,
		})
		wfClient.namespaceData = &namespaceData{
			capabilities: &namespacepb.NamespaceInfo_Capabilities{WorkerHeartbeats: true},
		}
		worker := newHeartbeatTestWorker(t, wfClient)
		if err := worker.registerHeartbeatWorker(); err != nil {
			t.Fatal(err)
		}
		defer worker.unregisterHeartbeatWorker()

		synctest.Wait()
		if request == nil {
			t.Fatal("initial worker heartbeat was not sent")
		}
		if request.GetNamespace() != "test-ns" {
			t.Fatalf("namespace = %q, want test-ns", request.GetNamespace())
		}
		if request.GetIdentity() != "test-client-identity" {
			t.Fatalf("identity = %q, want test-client-identity", request.GetIdentity())
		}
		if len(request.GetWorkerHeartbeat()) != 1 {
			t.Fatalf("worker heartbeat count = %d, want 1", len(request.GetWorkerHeartbeat()))
		}
	})
}

func TestWorkerHeartbeatElapsedSinceLastHeartbeatUnsetOnInitialHeartbeat(t *testing.T) {
	t.Parallel()

	ctrl := gomock.NewController(t)
	mockService := workflowservicemock.NewMockWorkflowServiceClient(ctrl)
	wfClient := NewServiceClient(mockService, nil, ClientOptions{
		Identity:                "test-client-identity",
		WorkerHeartbeatInterval: time.Second,
	})

	worker := newHeartbeatTestWorker(t, wfClient)
	if worker.heartbeatCallback == nil {
		t.Fatal("heartbeat callback is nil")
	}

	firstHeartbeat := worker.heartbeatCallback()
	if firstHeartbeat.GetElapsedSinceLastHeartbeat() != nil {
		t.Fatalf("initial elapsed since last heartbeat = %v, want nil", firstHeartbeat.GetElapsedSinceLastHeartbeat())
	}

	secondHeartbeat := worker.heartbeatCallback()
	if secondHeartbeat.GetElapsedSinceLastHeartbeat() == nil {
		t.Fatal("second elapsed since last heartbeat is nil, want set")
	}
}

func TestWorkerHeartbeatEnvironmentSentUntilAccepted(t *testing.T) {
	t.Parallel()
	synctest.Test(t, func(t *testing.T) {
		ctrl := gomock.NewController(t)
		mockService := workflowservicemock.NewMockWorkflowServiceClient(ctrl)

		mockService.EXPECT().GetSystemInfo(gomock.Any(), gomock.Any(), gomock.Any()).
			Return(&workflowservice.GetSystemInfoResponse{}, nil).AnyTimes()

		var requestsMu sync.Mutex
		var requests []*workflowservice.RecordWorkerHeartbeatRequest
		requestCount := func() int {
			requestsMu.Lock()
			defer requestsMu.Unlock()
			return len(requests)
		}
		mockService.EXPECT().RecordWorkerHeartbeat(gomock.Any(), gomock.Any(), gomock.Any()).
			DoAndReturn(func(_ context.Context, req *workflowservice.RecordWorkerHeartbeatRequest, _ ...grpc.CallOption) (*workflowservice.RecordWorkerHeartbeatResponse, error) {
				requestsMu.Lock()
				defer requestsMu.Unlock()
				requests = append(requests, req)
				// Fail the first delivery so the environment must be retried.
				if len(requests) == 1 {
					return nil, status.Error(codes.Unavailable, "heartbeat retry")
				}
				return &workflowservice.RecordWorkerHeartbeatResponse{}, nil
			}).AnyTimes()

		wfClient := NewServiceClient(mockService, nil, ClientOptions{
			Namespace:               "test-ns",
			Identity:                "test-client-identity",
			WorkerHeartbeatInterval: time.Second,
		})
		wfClient.namespaceData = &namespaceData{
			capabilities: &namespacepb.NamespaceInfo_Capabilities{WorkerHeartbeats: true},
		}
		worker := newHeartbeatTestWorker(t, wfClient)
		if err := worker.registerHeartbeatWorker(); err != nil {
			t.Fatal(err)
		}
		defer worker.unregisterHeartbeatWorker()

		for requestCount() < 3 {
			synctest.Wait()
			time.Sleep(time.Second)
		}

		requestsMu.Lock()
		defer requestsMu.Unlock()
		for i, want := range []bool{true, true, false} {
			hb := requests[i].GetWorkerHeartbeat()[0]
			if got := hb.GetEnvironment() != nil; got != want {
				t.Fatalf("heartbeat %d environment present = %v, want %v", i, got, want)
			}
		}
		env := requests[0].GetWorkerHeartbeat()[0].GetEnvironment()
		if len(env.GetRuntimes()) != 1 || env.GetRuntimes()[0].GetType() != workerpb.EnvironmentInfo_Runtime_RUNTIME_TYPE_GO {
			t.Fatalf("environment runtimes = %v, want a single GO runtime", env.GetRuntimes())
		}
	})
}

func TestWorkerHeartbeatEnvironmentDisabled(t *testing.T) {
	t.Parallel()
	synctest.Test(t, func(t *testing.T) {
		ctrl := gomock.NewController(t)
		mockService := workflowservicemock.NewMockWorkflowServiceClient(ctrl)

		mockService.EXPECT().GetSystemInfo(gomock.Any(), gomock.Any(), gomock.Any()).
			Return(&workflowservice.GetSystemInfoResponse{}, nil).AnyTimes()

		var request *workflowservice.RecordWorkerHeartbeatRequest
		mockService.EXPECT().RecordWorkerHeartbeat(gomock.Any(), gomock.Any(), gomock.Any()).
			DoAndReturn(func(_ context.Context, req *workflowservice.RecordWorkerHeartbeatRequest, _ ...grpc.CallOption) (*workflowservice.RecordWorkerHeartbeatResponse, error) {
				request = req
				return &workflowservice.RecordWorkerHeartbeatResponse{}, nil
			}).AnyTimes()

		wfClient := NewServiceClient(mockService, nil, ClientOptions{
			Namespace:                    "test-ns",
			WorkerHeartbeatInterval:      time.Minute,
			DisableWorkerEnvironmentInfo: true,
		})
		wfClient.namespaceData = &namespaceData{
			capabilities: &namespacepb.NamespaceInfo_Capabilities{WorkerHeartbeats: true},
		}
		worker := newHeartbeatTestWorker(t, wfClient)
		if err := worker.registerHeartbeatWorker(); err != nil {
			t.Fatal(err)
		}
		defer worker.unregisterHeartbeatWorker()

		synctest.Wait()
		if request == nil {
			t.Fatal("initial worker heartbeat was not sent")
		}
		if env := request.GetWorkerHeartbeat()[0].GetEnvironment(); env != nil {
			t.Fatalf("environment = %v, want nil when disabled", env)
		}
	})
}

func TestWorkerHeartbeatEnvironmentIncludedInShutdownHeartbeat(t *testing.T) {
	t.Parallel()
	ctrl := gomock.NewController(t)
	mockService := workflowservicemock.NewMockWorkflowServiceClient(ctrl)
	mockService.EXPECT().GetSystemInfo(gomock.Any(), gomock.Any(), gomock.Any()).
		Return(&workflowservice.GetSystemInfoResponse{}, nil).AnyTimes()

	wfClient := NewServiceClient(mockService, nil, ClientOptions{
		Namespace:               "test-ns",
		WorkerHeartbeatInterval: time.Minute,
	})
	worker := newHeartbeatTestWorker(t, wfClient)

	// Without any accepted periodic heartbeat, the heartbeat built for ShutdownWorker must
	// still carry the environment.
	if worker.heartbeatCallback().GetEnvironment() == nil {
		t.Fatal("heartbeat before any success has no environment, want environment")
	}
	worker.heartbeatSuccess()
	if env := worker.heartbeatCallback().GetEnvironment(); env != nil {
		t.Fatalf("heartbeat after success has environment %v, want nil", env)
	}
}

func newHeartbeatTestWorker(t *testing.T, client *WorkflowClient) *AggregatedWorker {
	t.Helper()

	worker := NewAggregatedWorker(client, "test-task-queue", WorkerOptions{})
	// Heartbeat tests bypass the worker lifecycle.
	t.Cleanup(worker.cacheLease.release)

	return worker
}
