package test_test

import (
	"context"
	"fmt"
	"os"
	"sync"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/nexus-rpc/sdk-go/nexus"
	"github.com/stretchr/testify/require"
	commonpb "go.temporal.io/api/common/v1"
	nexuspb "go.temporal.io/api/nexus/v1"
	"go.temporal.io/api/operatorservice/v1"

	"go.temporal.io/sdk/client"
	"go.temporal.io/sdk/converter"
	"go.temporal.io/sdk/temporal"
	"go.temporal.io/sdk/temporalnexus"
	"go.temporal.io/sdk/worker"
	"go.temporal.io/sdk/workflow"
)

const extStoreNexusServiceName = "test"

// sizeOp returns the length of its input; exercised with a large (offloaded) input.
var extStoreNexusSizeOp = nexus.NewSyncOperation(
	"size-op",
	func(ctx context.Context, input string, _ nexus.StartOperationOptions) (int, error) {
		return len(input), nil
	},
)

// bigResultOp returns a large (offloaded) result.
var extStoreNexusBigResultOp = nexus.NewSyncOperation(
	"big-result-op",
	func(ctx context.Context, _ string, _ nexus.StartOperationOptions) (string, error) {
		return oversized(72), nil
	},
)

func extStoreNexusSizeCaller(ctx workflow.Context, endpoint string) (int, error) {
	c := workflow.NewNexusClient(endpoint, extStoreNexusServiceName)
	var res int
	err := c.ExecuteOperation(ctx, extStoreNexusSizeOp, oversized(72), workflow.NexusOperationOptions{
		ScheduleToCloseTimeout: 20 * time.Second,
	}).Get(ctx, &res)
	return res, err
}

func extStoreNexusBigResultCaller(ctx workflow.Context, endpoint string) (int, error) {
	c := workflow.NewNexusClient(endpoint, extStoreNexusServiceName)
	var res string
	err := c.ExecuteOperation(ctx, extStoreNexusBigResultOp, "small", workflow.NexusOperationOptions{
		ScheduleToCloseTimeout: 20 * time.Second,
	}).Get(ctx, &res)
	// Return only the length so the workflow's own result isn't offloaded; that keeps
	// the store/retrieve counts attributable to the Nexus operation result alone.
	return len(res), err
}

func extStoreNexusSummaryCaller(ctx workflow.Context, endpoint string) (int, error) {
	c := workflow.NewNexusClient(endpoint, extStoreNexusServiceName)
	var res int
	err := c.ExecuteOperation(ctx, extStoreNexusSizeOp, "small", workflow.NexusOperationOptions{
		ScheduleToCloseTimeout: 20 * time.Second,
		Summary:                oversized(1),
	}).Get(ctx, &res)
	return res, err
}

// transientFailDriver fails the first store and/or retrieve call, then delegates to
// the embedded in-memory driver. It simulates a transient storage-driver outage.
type transientFailDriver struct {
	*memStorageDriver
	mu                sync.Mutex
	failFirstStore    bool
	failFirstRetrieve bool
	storeAttempts     int
	retrieveAttempts  int
}

func (d *transientFailDriver) Store(ctx converter.StorageDriverStoreContext, payloads []*commonpb.Payload) ([]converter.StorageDriverClaim, error) {
	d.mu.Lock()
	d.storeAttempts++
	fail := d.failFirstStore && d.storeAttempts == 1
	d.mu.Unlock()
	if fail {
		return nil, fmt.Errorf("transient store failure")
	}
	return d.memStorageDriver.Store(ctx, payloads)
}

func (d *transientFailDriver) Retrieve(ctx converter.StorageDriverRetrieveContext, claims []converter.StorageDriverClaim) ([]*commonpb.Payload, error) {
	d.mu.Lock()
	d.retrieveAttempts++
	fail := d.failFirstRetrieve && d.retrieveAttempts == 1
	d.mu.Unlock()
	if fail {
		return nil, fmt.Errorf("transient retrieve failure")
	}
	return d.memStorageDriver.Retrieve(ctx, claims)
}

func (d *transientFailDriver) attempts() (store, retrieve int) {
	d.mu.Lock()
	defer d.mu.Unlock()
	return d.storeAttempts, d.retrieveAttempts
}

// newNexusExtStoreClient dials a client with external storage configured and creates a
// Nexus endpoint targeting a fresh task queue, returning the client, task queue, and
// endpoint name.
func newNexusExtStoreClient(t *testing.T, ctx context.Context, driver converter.StorageDriver) (client.Client, string, string) {
	clientBase := ConfigAndClientSuiteBase{}
	clientBase.initConfig()
	config := clientBase.config
	require.NoError(t, WaitForTCP(time.Minute, config.ServiceAddr))
	c, err := clientBase.newDefaultClientContext(ctx, func(options *client.Options) {
		options.ExternalStorage = converter.ExternalStorage{
			Drivers:              []converter.StorageDriver{driver},
			PayloadSizeThreshold: extStoreThreshold,
		}
	})
	require.NoError(t, err)

	taskQueue := "sdk-go-nexus-ext-tq-" + uuid.NewString()
	endpoint := "sdk-go-nexus-ext-ep-" + uuid.NewString()
	_, err = c.OperatorService().CreateNexusEndpoint(ctx, &operatorservice.CreateNexusEndpointRequest{
		Spec: &nexuspb.EndpointSpec{
			Name: endpoint,
			Target: &nexuspb.EndpointTarget{
				Variant: &nexuspb.EndpointTarget_Worker_{
					Worker: &nexuspb.EndpointTarget_Worker{
						Namespace: config.Namespace,
						TaskQueue: taskQueue,
					},
				},
			},
		},
	})
	require.NoError(t, err)
	return c, taskQueue, endpoint
}

func newNexusExtStoreWorker(t *testing.T, c client.Client, taskQueue string, callerWorkflow any) worker.Worker {
	w := worker.New(c, taskQueue, worker.Options{})
	service := nexus.NewService(extStoreNexusServiceName)
	require.NoError(t, service.Register(extStoreNexusSizeOp, extStoreNexusBigResultOp))
	w.RegisterNexusService(service)
	w.RegisterWorkflow(callerWorkflow)
	require.NoError(t, w.Start())
	return w
}

func startNexusExtStoreCaller(t *testing.T, ctx context.Context, c client.Client, taskQueue string, callerWorkflow any, endpoint string) client.WorkflowRun {
	run, err := c.ExecuteWorkflow(ctx, client.StartWorkflowOptions{
		TaskQueue: taskQueue,
		// The endpoint registry may take a bit to propagate; a short workflow task
		// timeout speeds up retries.
		WorkflowTaskTimeout: time.Second,
	}, callerWorkflow, endpoint)
	require.NoError(t, err)
	return run
}

func requireNexusStoreTargets(t *testing.T, driver *memStorageDriver, want converter.StorageDriverNexusInfo) {
	t.Helper()
	ctxs := driver.getStoreContexts()
	require.NotEmpty(t, ctxs)
	for _, ctx := range ctxs {
		require.Equal(t, want, ctx.Target)
	}
}

// TestNexusExternalStorageOperationInput verifies that an operation input offloaded to
// external storage by the caller is retrieved before the handler runs.
func TestNexusExternalStorageOperationInput(t *testing.T) {
	skipOnCloud(t, cloudRequiresProvisioning, "Nexus external-storage tests create namespace endpoints through Operator Service")
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()

	driver := newMemDriver("test")
	c, taskQueue, endpoint := newNexusExtStoreClient(t, ctx, driver)
	defer c.Close()
	w := newNexusExtStoreWorker(t, c, taskQueue, extStoreNexusSizeCaller)
	defer w.Stop()

	run := startNexusExtStoreCaller(t, ctx, c, taskQueue, extStoreNexusSizeCaller, endpoint)
	var res int
	require.NoError(t, run.Get(ctx, &res))
	require.Equal(t, len(oversized(72)), res)

	store, retrieve := driver.getStoreCounts()
	require.Greater(t, store, 0, "caller should have offloaded the large input")
	require.Greater(t, retrieve, 0, "handler should have retrieved the offloaded input")
	requireNexusStoreTargets(t, driver, converter.StorageDriverNexusInfo{
		Endpoint:  endpoint,
		Service:   extStoreNexusServiceName,
		Operation: extStoreNexusSizeOp.Name(),
	})
}

// TestNexusExternalStorageOperationSummary verifies that the caller stores an
// operation's summary against the calling workflow, which is the only execution
// that keeps it.
func TestNexusExternalStorageOperationSummary(t *testing.T) {
	skipOnCloud(t, cloudRequiresProvisioning, "Nexus external-storage tests create namespace endpoints through Operator Service")
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()

	driver := newMemDriver("test")
	c, taskQueue, endpoint := newNexusExtStoreClient(t, ctx, driver)
	defer c.Close()
	w := newNexusExtStoreWorker(t, c, taskQueue, extStoreNexusSummaryCaller)
	defer w.Stop()

	run := startNexusExtStoreCaller(t, ctx, c, taskQueue, extStoreNexusSummaryCaller, endpoint)
	require.NoError(t, run.Get(ctx, nil))

	ctxs := driver.getStoreContexts()
	require.NotEmpty(t, ctxs)
	for _, storeCtx := range ctxs {
		target, ok := storeCtx.Target.(converter.StorageDriverWorkflowInfo)
		require.True(t, ok, "summary target should be the calling workflow, got %#v", storeCtx.Target)
		require.Equal(t, run.GetID(), target.WorkflowID)
		require.Equal(t, run.GetRunID(), target.RunID)
		require.Equal(t, "extStoreNexusSummaryCaller", target.WorkflowType)
	}
}

// TestNexusExternalStorageStandaloneOperation verifies that a standalone Nexus
// client stores the operation's input and summary against the operation.
func TestNexusExternalStorageStandaloneOperation(t *testing.T) {
	skipOnCloud(t, cloudRequiresProvisioning, "Nexus external-storage tests create namespace endpoints through Operator Service")
	if os.Getenv("DISABLE_STANDALONE_NEXUS_TESTS") != "" {
		t.SkipNow()
	}
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()

	driver := newMemDriver("test")
	c, taskQueue, endpoint := newNexusExtStoreClient(t, ctx, driver)
	defer c.Close()
	w := newNexusExtStoreWorker(t, c, taskQueue, extStoreNexusSizeCaller)
	defer w.Stop()

	nexusClient, err := c.NewNexusClient(client.NexusClientOptions{
		Endpoint: endpoint,
		Service:  extStoreNexusServiceName,
	})
	require.NoError(t, err)
	// Standalone starts fail while the endpoint registry propagates.
	var handle client.NexusOperationHandle
	require.Eventually(t, func() bool {
		var executeErr error
		handle, executeErr = nexusClient.ExecuteOperation(ctx, extStoreNexusSizeOp, oversized(72), client.StartNexusOperationOptions{
			ID:                     "nexus-ext-standalone-" + uuid.NewString(),
			ScheduleToCloseTimeout: 20 * time.Second,
			Summary:                oversized(1),
		})
		return executeErr == nil
	}, 10*time.Second, 100*time.Millisecond, "timed out waiting for endpoint to propagate")
	var res int
	require.NoError(t, handle.Get(ctx, &res))
	require.Equal(t, len(oversized(72)), res)

	requireNexusStoreTargets(t, driver, converter.StorageDriverNexusInfo{
		Endpoint:  endpoint,
		Service:   extStoreNexusServiceName,
		Operation: extStoreNexusSizeOp.Name(),
	})
}

// TestNexusExternalStorageOperationResult verifies that a large synchronous result is
// offloaded when completing the task and retrieved by the caller.
func TestNexusExternalStorageOperationResult(t *testing.T) {
	skipOnCloud(t, cloudRequiresProvisioning, "Nexus external-storage tests create namespace endpoints through Operator Service")
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()

	driver := newMemDriver("test")
	c, taskQueue, endpoint := newNexusExtStoreClient(t, ctx, driver)
	defer c.Close()
	w := newNexusExtStoreWorker(t, c, taskQueue, extStoreNexusBigResultCaller)
	defer w.Stop()

	run := startNexusExtStoreCaller(t, ctx, c, taskQueue, extStoreNexusBigResultCaller, endpoint)
	var res int
	require.NoError(t, run.Get(ctx, &res))
	require.Equal(t, len(oversized(72)), res)

	store, retrieve := driver.getStoreCounts()
	require.Greater(t, store, 0, "handler should have offloaded the large result")
	require.Greater(t, retrieve, 0, "caller should have retrieved the offloaded result")
	requireNexusStoreTargets(t, driver, converter.StorageDriverNexusInfo{
		Endpoint:  endpoint,
		Service:   extStoreNexusServiceName,
		Operation: extStoreNexusBigResultOp.Name(),
	})
}

// TestNexusExternalStorageTransientStoreFailureRecovers verifies that a transient
// storage failure while offloading the result fails the task retryably and then
// recovers on redelivery.
func TestNexusExternalStorageTransientStoreFailureRecovers(t *testing.T) {
	skipOnCloud(t, cloudRequiresProvisioning, "Nexus external-storage tests create namespace endpoints through Operator Service")
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()

	driver := &transientFailDriver{memStorageDriver: newMemDriver("test"), failFirstStore: true}
	c, taskQueue, endpoint := newNexusExtStoreClient(t, ctx, driver)
	defer c.Close()
	w := newNexusExtStoreWorker(t, c, taskQueue, extStoreNexusBigResultCaller)
	defer w.Stop()

	run := startNexusExtStoreCaller(t, ctx, c, taskQueue, extStoreNexusBigResultCaller, endpoint)
	var res int
	require.NoError(t, run.Get(ctx, &res))
	require.Equal(t, len(oversized(72)), res)

	store, _ := driver.attempts()
	require.GreaterOrEqual(t, store, 2, "store should have been retried after the transient failure")
}

// The executions below back a Nexus operation and return a large result or failure to its caller.

func extStoreNexusBigResultWorkflow(_ workflow.Context, _ string) (string, error) {
	return oversized(72), nil
}

func extStoreNexusBigFailureWorkflow(_ workflow.Context, _ string) (string, error) {
	return "", temporal.NewNonRetryableApplicationError("backing workflow failed", "BigDetails", nil, oversized(72))
}

func extStoreNexusBigResultActivity(_ context.Context, _ string) (string, error) {
	return oversized(72), nil
}

const extStoreNexusBigUpdate = "big-update"

func extStoreNexusUpdateTargetWorkflow(ctx workflow.Context) error {
	if err := workflow.SetUpdateHandler(ctx, extStoreNexusBigUpdate, func(workflow.Context, string) (string, error) {
		return oversized(72), nil
	}); err != nil {
		return err
	}
	return workflow.Await(ctx, func() bool { return false })
}

// extStoreNexusOpCaller runs operation and returns the length of its result, or -1 if it failed.
// It swallows the failure so that the caller doesn't store it again under its own target.
func extStoreNexusOpCaller(ctx workflow.Context, endpoint, operation, input string) (int, error) {
	c := workflow.NewNexusClient(endpoint, extStoreNexusServiceName)
	var res string
	if err := c.ExecuteOperation(ctx, operation, input, workflow.NexusOperationOptions{
		ScheduleToCloseTimeout: 20 * time.Second,
	}).Get(ctx, &res); err != nil {
		return -1, nil
	}
	return len(res), nil
}

// runNexusBackedOperation registers operation with a worker on taskQueue, runs it from a caller
// workflow with input, and returns the caller's result.
func runNexusBackedOperation(
	t *testing.T,
	ctx context.Context,
	c client.Client,
	taskQueue, endpoint string,
	operation nexus.RegisterableOperation,
	input string,
	register func(worker.Worker),
) int {
	t.Helper()
	w := worker.New(c, taskQueue, worker.Options{})
	service := nexus.NewService(extStoreNexusServiceName)
	require.NoError(t, service.Register(operation))
	w.RegisterNexusService(service)
	w.RegisterWorkflow(extStoreNexusOpCaller)
	register(w)
	require.NoError(t, w.Start())
	defer w.Stop()

	run, err := c.ExecuteWorkflow(ctx, client.StartWorkflowOptions{
		TaskQueue:           taskQueue,
		WorkflowTaskTimeout: time.Second,
	}, extStoreNexusOpCaller, endpoint, operation.Name(), input)
	require.NoError(t, err)
	var res int
	require.NoError(t, run.Get(ctx, &res))
	return res
}

// TestNexusExternalStorageWorkflowBackedResult verifies that a workflow started by a Nexus handler
// stores its result, which goes back to the Nexus caller, against the operation.
func TestNexusExternalStorageWorkflowBackedResult(t *testing.T) {
	skipOnCloud(t, cloudRequiresProvisioning, "Nexus external-storage tests create namespace endpoints through Operator Service")
	if os.Getenv("DISABLE_NEXUS_SERIALIZATION_CONTEXT_TESTS") != "" {
		t.Skip("server does not support propagated Nexus serialization context")
	}
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()

	driver := newMemDriver("test")
	c, taskQueue, endpoint := newNexusExtStoreClient(t, ctx, driver)
	defer c.Close()

	op := temporalnexus.NewWorkflowRunOperation("workflow-result-op", extStoreNexusBigResultWorkflow,
		func(_ context.Context, _ string, opts nexus.StartOperationOptions) (client.StartWorkflowOptions, error) {
			return client.StartWorkflowOptions{ID: "ext-nexus-backing-" + opts.RequestID}, nil
		})
	res := runNexusBackedOperation(t, ctx, c, taskQueue, endpoint, op, "small", func(w worker.Worker) {
		w.RegisterWorkflow(extStoreNexusBigResultWorkflow)
	})
	require.Equal(t, len(oversized(72)), res)

	requireNexusStoreTargets(t, driver, converter.StorageDriverNexusInfo{
		Endpoint:  endpoint,
		Service:   extStoreNexusServiceName,
		Operation: op.Name(),
	})
}

// TestNexusExternalStorageWorkflowBackedFailure verifies that a workflow started by a Nexus handler
// stores its failure against the operation.
func TestNexusExternalStorageWorkflowBackedFailure(t *testing.T) {
	skipOnCloud(t, cloudRequiresProvisioning, "Nexus external-storage tests create namespace endpoints through Operator Service")
	if os.Getenv("DISABLE_NEXUS_SERIALIZATION_CONTEXT_TESTS") != "" {
		t.Skip("server does not support propagated Nexus serialization context")
	}
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()

	driver := newMemDriver("test")
	c, taskQueue, endpoint := newNexusExtStoreClient(t, ctx, driver)
	defer c.Close()

	op := temporalnexus.NewWorkflowRunOperation("workflow-failure-op", extStoreNexusBigFailureWorkflow,
		func(_ context.Context, _ string, opts nexus.StartOperationOptions) (client.StartWorkflowOptions, error) {
			return client.StartWorkflowOptions{ID: "ext-nexus-backing-" + opts.RequestID}, nil
		})
	res := runNexusBackedOperation(t, ctx, c, taskQueue, endpoint, op, "small", func(w worker.Worker) {
		w.RegisterWorkflow(extStoreNexusBigFailureWorkflow)
	})
	require.Equal(t, -1, res, "the operation should have failed")

	requireNexusStoreTargets(t, driver, converter.StorageDriverNexusInfo{
		Endpoint:  endpoint,
		Service:   extStoreNexusServiceName,
		Operation: op.Name(),
	})
}

// TestNexusExternalStorageActivityBackedResult verifies that a standalone activity started by a
// Nexus handler stores its result against the operation.
func TestNexusExternalStorageActivityBackedResult(t *testing.T) {
	skipOnCloud(t, cloudRequiresProvisioning, "Nexus external-storage tests create namespace endpoints through Operator Service")
	if os.Getenv("DISABLE_NEXUS_SERIALIZATION_CONTEXT_TESTS") != "" {
		t.Skip("server does not support propagated Nexus serialization context")
	}
	if os.Getenv("DISABLE_STANDALONE_ACTIVITY_TESTS") != "" {
		t.SkipNow()
	}
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()

	driver := newMemDriver("test")
	c, taskQueue, endpoint := newNexusExtStoreClient(t, ctx, driver)
	defer c.Close()

	op := temporalnexus.MustNewTemporalOperation(temporalnexus.TemporalOperationOptions[string, string]{
		Name: "activity-result-op",
		Start: func(ctx context.Context, nc temporalnexus.NexusClient, input string, _ temporalnexus.StartTemporalOperationOptions) (temporalnexus.TemporalOperationResult[string], error) {
			return temporalnexus.StartActivity(ctx, nc, client.StartActivityOptions{
				ID:                  "ext-nexus-activity-" + uuid.NewString(),
				TaskQueue:           taskQueue,
				StartToCloseTimeout: 10 * time.Second,
			}, extStoreNexusBigResultActivity, input)
		},
	})
	res := runNexusBackedOperation(t, ctx, c, taskQueue, endpoint, op, "small", func(w worker.Worker) {
		w.RegisterActivity(extStoreNexusBigResultActivity)
	})
	require.Equal(t, len(oversized(72)), res)

	requireNexusStoreTargets(t, driver, converter.StorageDriverNexusInfo{
		Endpoint:  endpoint,
		Service:   extStoreNexusServiceName,
		Operation: op.Name(),
	})
}

// TestNexusExternalStorageUpdateBackedResult verifies that the outcome of an update a Nexus handler
// sent is stored against the operation, not the updated workflow.
func TestNexusExternalStorageUpdateBackedResult(t *testing.T) {
	skipOnCloud(t, cloudRequiresProvisioning, "Nexus external-storage tests create namespace endpoints through Operator Service")
	if os.Getenv("DISABLE_NEXUS_SERIALIZATION_CONTEXT_TESTS") != "" {
		t.Skip("server does not support propagated Nexus serialization context")
	}
	if os.Getenv("DISABLE_STANDALONE_NEXUS_TESTS") != "" {
		t.SkipNow()
	}
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()

	driver := newMemDriver("test")
	c, taskQueue, endpoint := newNexusExtStoreClient(t, ctx, driver)
	defer c.Close()

	targetID := "ext-nexus-update-target-" + uuid.NewString()
	op := temporalnexus.MustNewTemporalOperation(temporalnexus.TemporalOperationOptions[string, string]{
		Name: "update-result-op",
		Start: func(ctx context.Context, nc temporalnexus.NexusClient, input string, _ temporalnexus.StartTemporalOperationOptions) (temporalnexus.TemporalOperationResult[string], error) {
			return temporalnexus.StartUpdateWorkflow[string](ctx, nc, client.UpdateWorkflowOptions{
				WorkflowID:   targetID,
				UpdateName:   extStoreNexusBigUpdate,
				Args:         []any{input},
				WaitForStage: client.WorkflowUpdateStageAccepted,
			})
		},
	})
	res := runNexusBackedOperation(t, ctx, c, taskQueue, endpoint, op, "small", func(w worker.Worker) {
		w.RegisterWorkflow(extStoreNexusUpdateTargetWorkflow)
		_, err := c.ExecuteWorkflow(ctx, client.StartWorkflowOptions{ID: targetID, TaskQueue: taskQueue}, extStoreNexusUpdateTargetWorkflow)
		require.NoError(t, err)
	})
	require.Equal(t, len(oversized(72)), res)
	require.NoError(t, c.TerminateWorkflow(ctx, targetID, "", "test done"))

	requireNexusStoreTargets(t, driver, converter.StorageDriverNexusInfo{
		Endpoint:  endpoint,
		Service:   extStoreNexusServiceName,
		Operation: op.Name(),
	})
}
