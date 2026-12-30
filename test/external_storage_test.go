package test_test

import (
	"context"
	"errors"
	"fmt"
	"os"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/stretchr/testify/require"
	"github.com/stretchr/testify/suite"
	commonpb "go.temporal.io/api/common/v1"
	enumspb "go.temporal.io/api/enums/v1"
	historypb "go.temporal.io/api/history/v1"
	workflowservice "go.temporal.io/api/workflowservice/v1"
	"google.golang.org/protobuf/proto"

	"go.temporal.io/sdk/activity"
	"go.temporal.io/sdk/client"
	"go.temporal.io/sdk/converter"
	"go.temporal.io/sdk/internal/common/metrics"
	"go.temporal.io/sdk/temporal"
	"go.temporal.io/sdk/worker"
	"go.temporal.io/sdk/workflow"
)

// ---------------------------------------------------------------------------
// memStorageDriver — in-memory StorageDriver for integration tests
// ---------------------------------------------------------------------------

type memStorageDriver struct {
	name          string
	mu            sync.Mutex
	data          map[string]*commonpb.Payload
	storeCount    int
	retrieveCount int
	retrieveErr   error
	storeContexts []converter.StorageDriverStoreContext
}

func newMemDriver(name string) *memStorageDriver {
	return &memStorageDriver{name: name, data: make(map[string]*commonpb.Payload)}
}

func (d *memStorageDriver) Name() string { return d.name }
func (d *memStorageDriver) Type() string { return "mem" }

func (d *memStorageDriver) Store(ctx converter.StorageDriverStoreContext, payloads []*commonpb.Payload) ([]converter.StorageDriverClaim, error) {
	d.mu.Lock()
	defer d.mu.Unlock()
	d.storeCount++
	d.storeContexts = append(d.storeContexts, ctx)
	claims := make([]converter.StorageDriverClaim, len(payloads))
	for i, p := range payloads {
		key := uuid.NewString()
		d.data[key] = proto.Clone(p).(*commonpb.Payload)
		claims[i] = converter.StorageDriverClaim{ClaimData: map[string]string{"key": key}}
	}
	return claims, nil
}

func (d *memStorageDriver) Retrieve(_ converter.StorageDriverRetrieveContext, claims []converter.StorageDriverClaim) ([]*commonpb.Payload, error) {
	d.mu.Lock()
	defer d.mu.Unlock()
	d.retrieveCount++
	if d.retrieveErr != nil {
		return nil, d.retrieveErr
	}
	payloads := make([]*commonpb.Payload, len(claims))
	for i, c := range claims {
		p, ok := d.data[c.ClaimData["key"]]
		if !ok {
			return nil, fmt.Errorf("key not found: %q", c.ClaimData["key"])
		}
		payloads[i] = proto.Clone(p).(*commonpb.Payload)
	}
	return payloads, nil
}

func (d *memStorageDriver) getStoreCounts() (store, retrieve int) {
	d.mu.Lock()
	defer d.mu.Unlock()
	return d.storeCount, d.retrieveCount
}

func (d *memStorageDriver) getStoreContexts() []converter.StorageDriverStoreContext {
	d.mu.Lock()
	defer d.mu.Unlock()
	out := make([]converter.StorageDriverStoreContext, len(d.storeContexts))
	copy(out, d.storeContexts)
	return out
}

func (d *memStorageDriver) setRetrieveErr(err error) {
	d.mu.Lock()
	defer d.mu.Unlock()
	d.retrieveErr = err
}

func (d *memStorageDriver) resetStoreContexts() {
	d.mu.Lock()
	defer d.mu.Unlock()
	d.storeContexts = nil
}

// ---------------------------------------------------------------------------
// panicMemDriver — wraps memStorageDriver and panics on demand
// ---------------------------------------------------------------------------

type panicMemDriver struct {
	*memStorageDriver
	panicOnStore    bool
	panicOnRetrieve bool
}

func (d *panicMemDriver) Type() string { return "panic" }

func (d *panicMemDriver) Store(ctx converter.StorageDriverStoreContext, payloads []*commonpb.Payload) ([]converter.StorageDriverClaim, error) {
	claims, err := d.memStorageDriver.Store(ctx, payloads)
	if err != nil {
		return nil, err
	}
	if d.panicOnStore {
		panic("store panic")
	}
	return claims, nil
}

func (d *panicMemDriver) Retrieve(ctx converter.StorageDriverRetrieveContext, claims []converter.StorageDriverClaim) ([]*commonpb.Payload, error) {
	payloads, err := d.memStorageDriver.Retrieve(ctx, claims)
	if err != nil {
		return nil, err
	}
	if d.panicOnRetrieve {
		panic("retrieve panic")
	}
	return payloads, nil
}

// ---------------------------------------------------------------------------
// ExternalStorageTestSuite
// ---------------------------------------------------------------------------

const extStoreThreshold = 128 // bytes — low enough for small test payloads to trigger storage

type ExternalStorageTestSuite struct {
	*require.Assertions
	suite.Suite
	ConfigAndClientSuiteBase
	driver        *memStorageDriver
	client        client.Client
	worker        worker.Worker
	historyCorpus *historyCorpusSuiteObserver
}

func TestExternalStorageSuite(t *testing.T) {
	suite.Run(t, new(ExternalStorageTestSuite))
}

func (s *ExternalStorageTestSuite) SetupSuite() {
	s.Assertions = require.New(s.T())
	s.NoError(s.InitConfigAndNamespace())
}

func (s *ExternalStorageTestSuite) SetupTest() {
	s.Assertions = require.New(s.T())
	s.taskQueueName = taskQueuePrefix + "-ext-" + s.T().Name()
	s.driver = newMemDriver("test")
	var err error
	s.client, err = s.newIntegrationTestClient(func(options *client.Options) {
		options.ExternalStorage = converter.ExternalStorage{
			Drivers:              []converter.StorageDriver{s.driver},
			PayloadSizeThreshold: extStoreThreshold,
		}
		s.historyCorpus = newHistoryCorpusSuiteObserver(options, s.T, func() client.Client { return s.client })
	})
	s.NoError(err)
	s.historyCorpus.begin(s.T())
	s.worker = worker.New(s.client, s.taskQueueName, worker.Options{
		WorkflowPanicPolicy: worker.FailWorkflow,
	})
}

func (s *ExternalStorageTestSuite) TearDownTest() {
	if s.worker != nil {
		s.worker.Stop()
		s.worker = nil
	}
	s.historyCorpus.finish(s.T())
	if s.client != nil {
		s.client.Close()
		s.client = nil
	}
}

// oversized returns a string that exceeds extStoreThreshold by extra bytes.
func oversized(extra int) string {
	b := make([]byte, extStoreThreshold+extra)
	for i := range b {
		b[i] = 'a'
	}
	return string(b)
}

// startWorkflowOpts returns minimal start options for a test workflow.
func (s *ExternalStorageTestSuite) startOpts(id string) client.StartWorkflowOptions {
	return client.StartWorkflowOptions{
		ID:                       id,
		TaskQueue:                s.taskQueueName,
		WorkflowExecutionTimeout: 30 * time.Second,
		WorkflowTaskTimeout:      5 * time.Second,
	}
}

// ---------------------------------------------------------------------------
// TestWorkflowInput — large workflow input is stored on start, retrieved by worker
// ---------------------------------------------------------------------------

func extStoreEchoWorkflow(ctx workflow.Context, input string) (string, error) {
	return input, nil
}

func (s *ExternalStorageTestSuite) TestWorkflowInput() {
	s.worker.RegisterWorkflow(extStoreEchoWorkflow)
	s.NoError(s.worker.Start())

	large := oversized(72)
	ctx, cancel := context.WithTimeout(context.Background(), ctxTimeout)
	defer cancel()

	run, err := s.client.ExecuteWorkflow(ctx, s.startOpts("ext-input-"+uuid.NewString()), extStoreEchoWorkflow, large)
	s.NoError(err)

	var result string
	s.NoError(run.Get(ctx, &result))
	s.Equal(large, result)

	storeCount, retrieveCount := s.driver.getStoreCounts()
	s.Greater(storeCount, 0, "client should have stored the large input")
	s.Greater(retrieveCount, 0, "worker should have retrieved the stored input")
}

// ---------------------------------------------------------------------------
// TestActivityResult — large activity result is stored by worker, retrieved by client
// ---------------------------------------------------------------------------

func extStoreActivityResultWF(ctx workflow.Context) (string, error) {
	ao := workflow.ActivityOptions{
		StartToCloseTimeout: 10 * time.Second,
		RetryPolicy:         &temporal.RetryPolicy{MaximumAttempts: 1},
	}
	ctx = workflow.WithActivityOptions(ctx, ao)
	var result string
	err := workflow.ExecuteActivity(ctx, extStoreLargeResultActivity).Get(ctx, &result)
	return result, err
}

func extStoreLargeResultActivity(_ context.Context) (string, error) {
	return oversized(72), nil
}

func (s *ExternalStorageTestSuite) TestActivityResult() {
	s.worker.RegisterWorkflow(extStoreActivityResultWF)
	s.worker.RegisterActivity(extStoreLargeResultActivity)
	s.NoError(s.worker.Start())

	ctx, cancel := context.WithTimeout(context.Background(), ctxTimeout)
	defer cancel()

	run, err := s.client.ExecuteWorkflow(ctx, s.startOpts("ext-activity-"+uuid.NewString()), extStoreActivityResultWF)
	s.NoError(err)

	var result string
	s.NoError(run.Get(ctx, &result))
	s.Equal(oversized(72), result)

	storeCount, _ := s.driver.getStoreCounts()
	s.Greater(storeCount, 0, "worker should have stored the large activity result")
}

// ---------------------------------------------------------------------------
// TestSignal — large signal payload is stored by client, retrieved by worker
// ---------------------------------------------------------------------------

var extStoreSignalCh = "ext-store-signal"

func extStoreSignalWorkflow(ctx workflow.Context) (string, error) {
	var received string
	workflow.GetSignalChannel(ctx, extStoreSignalCh).Receive(ctx, &received)
	return received, nil
}

func (s *ExternalStorageTestSuite) TestSignal() {
	s.worker.RegisterWorkflow(extStoreSignalWorkflow)
	s.NoError(s.worker.Start())

	large := oversized(72)
	ctx, cancel := context.WithTimeout(context.Background(), ctxTimeout)
	defer cancel()

	wfID := "ext-signal-" + uuid.NewString()
	run, err := s.client.ExecuteWorkflow(ctx, s.startOpts(wfID), extStoreSignalWorkflow)
	s.NoError(err)

	s.NoError(s.client.SignalWorkflow(ctx, wfID, run.GetRunID(), extStoreSignalCh, large))

	var result string
	s.NoError(run.Get(ctx, &result))
	s.Equal(large, result)

	storeCount, retrieveCount := s.driver.getStoreCounts()
	s.Greater(storeCount, 0, "client should have stored the large signal payload")
	s.Greater(retrieveCount, 0, "worker should have retrieved the stored signal payload")
}

// ---------------------------------------------------------------------------
// TestQuery — large query result stored by worker, retrieved by client
// ---------------------------------------------------------------------------

var extStoreQueryType = "ext-query"
var extStoreQueryDone = "ext-query-done"

func extStoreQueryWorkflow(ctx workflow.Context, queryResult string) error {
	_ = workflow.SetQueryHandler(ctx, extStoreQueryType, func() (string, error) {
		return queryResult, nil
	})
	workflow.GetSignalChannel(ctx, extStoreQueryDone).Receive(ctx, nil)
	return nil
}

func (s *ExternalStorageTestSuite) TestQuery() {
	s.worker.RegisterWorkflow(extStoreQueryWorkflow)
	s.NoError(s.worker.Start())

	large := strings.Repeat("a", 2_000_000+1024)
	ctx, cancel := context.WithTimeout(context.Background(), ctxTimeout)
	defer cancel()

	wfID := "ext-query-" + uuid.NewString()
	run, err := s.client.ExecuteWorkflow(ctx, s.startOpts(wfID), extStoreQueryWorkflow, large)
	s.NoError(err)

	// Poll until the workflow has registered its query handler.
	var queryResp converter.EncodedValue
	s.Eventually(func() bool {
		queryResp, err = s.client.QueryWorkflow(ctx, wfID, run.GetRunID(), extStoreQueryType)
		return err == nil
	}, 10*time.Second, 200*time.Millisecond)

	var result string
	s.NoError(queryResp.Get(&result))
	s.Equal(large, result)

	// Unblock the workflow.
	s.NoError(s.client.SignalWorkflow(ctx, wfID, run.GetRunID(), extStoreQueryDone, nil))
	s.NoError(run.Get(ctx, nil))

	_, retrieveCount := s.driver.getStoreCounts()
	s.Greater(retrieveCount, 0, "client should have retrieved the large query result")
}

// ---------------------------------------------------------------------------
// TestUpdateAndQueryOverErrorLimit — an Update result and a Query result, both
// over the dev server's default 2 MiB blob-size error limit, round-trip through
// external storage instead of being rejected.
// ---------------------------------------------------------------------------

var extStoreQueryAndUpdateName = "ext-query-and-update-set"
var extStoreQueryAndUpdateQueryType = "ext-query-and-update-query"
var extStoreQueryAndUpdateDone = "ext-query-and-update-done"

// extStoreQueryAndUpdateResult is the oversized value both the update and query
// handlers below return, well above the dev server's default 2 MiB blob-size
// error limit. Shared by the workflow and its test so the two can't drift apart.
var extStoreQueryAndUpdateResult = strings.Repeat("a", 3*1024*1024)

// extStoreQueryAndUpdateWorkflow computes its oversized result internally so the
// workflow start request and the update invocation stay small; only the Update
// and Query *results* are large, isolating the completion path this test targets
// from the (already covered) input-offload path.
func extStoreQueryAndUpdateWorkflow(ctx workflow.Context) error {
	large := extStoreQueryAndUpdateResult
	if err := workflow.SetQueryHandler(ctx, extStoreQueryAndUpdateQueryType, func() (string, error) {
		return large, nil
	}); err != nil {
		return err
	}
	if err := workflow.SetUpdateHandler(ctx, extStoreQueryAndUpdateName, func(_ workflow.Context) (string, error) {
		return large, nil
	}); err != nil {
		return err
	}
	workflow.GetSignalChannel(ctx, extStoreQueryAndUpdateDone).Receive(ctx, nil)
	return nil
}

func (s *ExternalStorageTestSuite) TestUpdateAndQueryOverErrorLimit() {
	s.worker = worker.New(s.client, s.taskQueueName, worker.Options{
		WorkflowPanicPolicy: worker.FailWorkflow,
		// JSON encoding the multi-MiB update result can exceed the default window on slow runners.
		DeadlockDetectionTimeout: 10 * time.Second,
	})
	s.worker.RegisterWorkflow(extStoreQueryAndUpdateWorkflow)
	s.NoError(s.worker.Start())

	expected := extStoreQueryAndUpdateResult
	ctx, cancel := context.WithTimeout(context.Background(), ctxTimeout)
	defer cancel()

	wfID := "ext-query-and-update-" + uuid.NewString()
	run, err := s.client.ExecuteWorkflow(ctx, s.startOpts(wfID), extStoreQueryAndUpdateWorkflow)
	s.NoError(err)

	// Update leg: oversized result is offloaded by external storage.
	handle, err := s.client.UpdateWorkflow(ctx, client.UpdateWorkflowOptions{
		WorkflowID:   wfID,
		RunID:        run.GetRunID(),
		UpdateName:   extStoreQueryAndUpdateName,
		WaitForStage: client.WorkflowUpdateStageCompleted,
	})
	s.NoError(err)
	var updateResult string
	s.NoError(handle.Get(ctx, &updateResult))
	s.Equal(expected, updateResult, "Update result should round-trip through external storage")

	// Query leg: returns over-sized value that external storage should offload
	// before payload limits are validated.
	queryResp, err := s.client.QueryWorkflow(ctx, wfID, run.GetRunID(), extStoreQueryAndUpdateQueryType)
	s.NoError(err)
	var queryResult string
	s.NoError(queryResp.Get(&queryResult))
	s.Equal(expected, queryResult, "Query result should round-trip through external storage")

	// Unblock and finish the workflow.
	s.NoError(s.client.SignalWorkflow(ctx, wfID, run.GetRunID(), extStoreQueryAndUpdateDone, nil))
	s.NoError(run.Get(ctx, nil))

	storeCount, retrieveCount := s.driver.getStoreCounts()
	s.GreaterOrEqual(storeCount, 2, "driver.Store should be called for both the update result and the query result")
	s.Greater(retrieveCount, 0, "client should have retrieved at least one oversized result")
}

// ---------------------------------------------------------------------------
// TestWorkflowValuesOverErrorLimit — values the server limits by map or memo
// size are offloaded before the payload limits are checked
// ---------------------------------------------------------------------------

func extStoreLargeValueActivity(context.Context) (string, error) {
	return extStoreQueryAndUpdateResult, nil
}

func extStoreNoopWorkflow(workflow.Context) error { return nil }

func extStoreValueOverErrorLimitWorkflow(ctx workflow.Context, kind string) (string, error) {
	large := extStoreQueryAndUpdateResult
	memo := map[string]any{"memo": large}
	var result string
	switch kind {
	case "SideEffect":
		err := workflow.SideEffect(ctx, func(workflow.Context) any { return large }).Get(&result)
		return result, err
	case "MutableSideEffect":
		err := workflow.MutableSideEffect(ctx, "id", func(workflow.Context) any { return large },
			func(a, b any) bool { return a == b }).Get(&result)
		return result, err
	case "LocalActivity":
		ctx = workflow.WithLocalActivityOptions(ctx, workflow.LocalActivityOptions{StartToCloseTimeout: 10 * time.Second})
		err := workflow.ExecuteLocalActivity(ctx, extStoreLargeValueActivity).Get(ctx, &result)
		return result, err
	case "UpsertMemo":
		return large, workflow.UpsertMemo(ctx, memo)
	case "ChildWorkflowMemo":
		ctx = workflow.WithChildOptions(ctx, workflow.ChildWorkflowOptions{Memo: memo})
		return large, workflow.ExecuteChildWorkflow(ctx, extStoreNoopWorkflow).Get(ctx, nil)
	case "ContinueAsNewMemo":
		if workflow.GetInfo(ctx).ContinuedExecutionRunID != "" {
			return large, nil
		}
		if err := workflow.UpsertMemo(ctx, memo); err != nil {
			return "", err
		}
		return "", workflow.NewContinueAsNewError(ctx, extStoreValueOverErrorLimitWorkflow, kind)
	}
	return "", fmt.Errorf("unknown kind %q", kind)
}

func (s *ExternalStorageTestSuite) TestWorkflowValuesOverErrorLimit() {
	s.worker = worker.New(s.client, s.taskQueueName, worker.Options{
		WorkflowPanicPolicy: worker.FailWorkflow,
		// JSON encoding the multi-MiB values can exceed the default window on slow runners.
		DeadlockDetectionTimeout: 10 * time.Second,
	})
	s.worker.RegisterWorkflow(extStoreValueOverErrorLimitWorkflow)
	s.worker.RegisterWorkflow(extStoreNoopWorkflow)
	s.worker.RegisterActivity(extStoreLargeValueActivity)
	s.NoError(s.worker.Start())

	for _, kind := range []string{
		"SideEffect", "MutableSideEffect", "LocalActivity", "UpsertMemo", "ChildWorkflowMemo", "ContinueAsNewMemo",
	} {
		s.Run(kind, func() {
			ctx, cancel := context.WithTimeout(context.Background(), ctxTimeout)
			defer cancel()
			storesBefore, _ := s.driver.getStoreCounts()

			run, err := s.client.ExecuteWorkflow(ctx, s.startOpts("ext-over-limit-"+uuid.NewString()),
				extStoreValueOverErrorLimitWorkflow, kind)
			s.NoError(err)
			var result string
			s.NoError(run.Get(ctx, &result))
			s.Equal(extStoreQueryAndUpdateResult, result)

			// The workflow result accounts for one store and the value under test for the other.
			storesAfter, _ := s.driver.getStoreCounts()
			s.GreaterOrEqual(storesAfter-storesBefore, 2)
		})
	}
}

// ---------------------------------------------------------------------------
// TestMixedSizes — only oversized payloads are stored; small ones are inline
// ---------------------------------------------------------------------------

func extStoreMixedWorkflow(_ workflow.Context, small, large string) (string, error) {
	// Return small arg and length of large arg to confirm both were received
	// without producing an oversized result that would trigger an extra store call.
	return fmt.Sprintf("%s|%d", small, len(large)), nil
}

func (s *ExternalStorageTestSuite) TestMixedSizes() {
	s.worker.RegisterWorkflow(extStoreMixedWorkflow)
	s.NoError(s.worker.Start())

	small := "hi"          // well below extStoreThreshold
	large := oversized(72) // above extStoreThreshold

	ctx, cancel := context.WithTimeout(context.Background(), ctxTimeout)
	defer cancel()

	run, err := s.client.ExecuteWorkflow(ctx, s.startOpts("ext-mixed-"+uuid.NewString()), extStoreMixedWorkflow, small, large)
	s.NoError(err)

	var result string
	s.NoError(run.Get(ctx, &result))
	s.Equal(fmt.Sprintf("%s|%d", small, len(large)), result)

	storeCount, _ := s.driver.getStoreCounts()
	// Only the large arg should have been stored (the small arg is inline).
	s.Equal(1, storeCount, "only the oversized arg should be stored")
}

// ---------------------------------------------------------------------------
// TestDriverSelector — selector routes payloads to two drivers by size
// ---------------------------------------------------------------------------

func extStoreSelectorWorkflow(_ workflow.Context, a, b string) (string, error) {
	// Return only the lengths to confirm both args were received without
	// producing an oversized result that would trigger an extra store call.
	return fmt.Sprintf("%d:%d", len(a), len(b)), nil
}

func (s *ExternalStorageTestSuite) TestDriverSelector() {
	d1 := newMemDriver("d1")
	d2 := newMemDriver("d2")

	var selectIdx int
	var selectMu sync.Mutex
	selector := &roundRobinSelector{drivers: []converter.StorageDriver{d1, d2}, mu: &selectMu, idx: &selectIdx}

	var err error
	s.client.Close()
	s.client, err = s.newIntegrationTestClient(func(options *client.Options) {
		options.ExternalStorage = converter.ExternalStorage{
			Drivers:              []converter.StorageDriver{d1, d2},
			DriverSelector:       selector,
			PayloadSizeThreshold: extStoreThreshold,
		}
	})
	s.NoError(err)
	// Re-create worker bound to the new client.
	s.worker.Stop()
	s.worker = worker.New(s.client, s.taskQueueName, worker.Options{WorkflowPanicPolicy: worker.FailWorkflow})
	s.worker.RegisterWorkflow(extStoreSelectorWorkflow)
	s.NoError(s.worker.Start())

	ctx, cancel := context.WithTimeout(context.Background(), ctxTimeout)
	defer cancel()

	a := oversized(72)
	b := oversized(72)
	run, err := s.client.ExecuteWorkflow(ctx, s.startOpts("ext-selector-"+uuid.NewString()), extStoreSelectorWorkflow, a, b)
	s.NoError(err)

	var result string
	s.NoError(run.Get(ctx, &result))
	s.Equal(fmt.Sprintf("%d:%d", len(a), len(b)), result)

	d1Store, _ := d1.getStoreCounts()
	d2Store, _ := d2.getStoreCounts()
	s.Equal(2, d1Store+d2Store, "both oversized args should be stored across the two drivers")
	s.Greater(d1Store, 0, "d1 should have been used")
	s.Greater(d2Store, 0, "d2 should have been used")
}

type roundRobinSelector struct {
	drivers []converter.StorageDriver
	mu      *sync.Mutex
	idx     *int
}

func (r *roundRobinSelector) SelectDriver(_ converter.StorageDriverSelectContext, _ *commonpb.Payload) (converter.StorageDriver, error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	d := r.drivers[*r.idx%len(r.drivers)]
	*r.idx++
	return d, nil
}

// ---------------------------------------------------------------------------
// TestRetrieveFailure — driver fails on retrieve; workflow task repeatedly
// fails until execution timeout is reached.
// ---------------------------------------------------------------------------

func extStoreRetrieveFailWorkflow(ctx workflow.Context, _ string) (string, error) {
	return "should not reach here", nil
}

func (s *ExternalStorageTestSuite) TestRetrieveFailure() {
	// Configure the driver to fail on every Retrieve call.
	s.driver.setRetrieveErr(fmt.Errorf("storage unavailable"))

	s.worker.RegisterWorkflow(extStoreRetrieveFailWorkflow)
	s.NoError(s.worker.Start())

	ctx, cancel := context.WithTimeout(context.Background(), ctxTimeout)
	defer cancel()

	opts := s.startOpts("ext-retrieve-fail-" + uuid.NewString())
	opts.WorkflowExecutionTimeout = 5 * time.Second // fail fast
	opts.WorkflowTaskTimeout = 2 * time.Second

	run, err := s.client.ExecuteWorkflow(ctx, opts, extStoreRetrieveFailWorkflow, oversized(72))
	s.NoError(err)

	err = run.Get(ctx, nil)
	s.Error(err, "workflow should fail because retrieve always errors")

	_, retrieveCount := s.driver.getStoreCounts()
	s.Greater(retrieveCount, 0, "worker should have attempted at least one retrieve")

	storeCount, _ := s.driver.getStoreCounts()
	s.Greater(storeCount, 0, "client should have stored the input")
}

func (s *ExternalStorageTestSuite) TestWorkerWithoutExternalStorageFails() {
	// Build a client and worker with no ExternalStorage. s.client still has the
	// driver, so it can store the oversized input; the worker below cannot retrieve it.
	noStorageClient, err := s.newDefaultClient(func(options *client.Options) {
		options.WorkerHeartbeatInterval = -1
	})
	s.NoError(err)
	defer noStorageClient.Close()

	noStorageWorker := worker.New(noStorageClient, s.taskQueueName, worker.Options{
		WorkflowPanicPolicy: worker.FailWorkflow,
	})
	noStorageWorker.RegisterWorkflow(extStoreEchoWorkflow)
	s.NoError(noStorageWorker.Start())
	defer noStorageWorker.Stop()

	ctx, cancel := context.WithTimeout(context.Background(), ctxTimeout)
	defer cancel()

	wfID := "ext-no-driver-" + uuid.NewString()
	_, err = s.client.ExecuteWorkflow(ctx, s.startOpts(wfID), extStoreEchoWorkflow, oversized(72))
	s.NoError(err)

	storeCount, _ := s.driver.getStoreCounts()
	s.Greater(storeCount, 0, "client should have stored the large input")

	// Poll history until the first WorkflowTaskFailed event appears, then
	// terminate rather than waiting for the execution timeout to expire.
	var failed *historypb.WorkflowTaskFailedEventAttributes
	s.Eventually(func() bool {
		iter := s.client.GetWorkflowHistory(ctx, wfID, "", false, enumspb.HISTORY_EVENT_FILTER_TYPE_ALL_EVENT)
		for iter.HasNext() {
			event, err := iter.Next()
			if err != nil {
				return false
			}
			if event.GetEventType() == enumspb.EVENT_TYPE_WORKFLOW_TASK_FAILED {
				failed = event.GetWorkflowTaskFailedEventAttributes()
				return true
			}
		}
		return false
	}, 10*time.Second, 200*time.Millisecond, "expected a WorkflowTaskFailed event")

	s.Equal(enumspb.WORKFLOW_TASK_FAILED_CAUSE_EXTERNAL_STORAGE_FAILURE, failed.GetCause())
	s.Equal("ExternalStorageError", failed.GetFailure().GetApplicationFailureInfo().GetType())
	s.Contains(failed.GetFailure().GetMessage(), "[TMPRL1105] Externally stored payload encountered but no storage driver is configured")
	s.NoError(s.client.TerminateWorkflow(ctx, wfID, "", "test complete"))
}

// failFirstRetrieveDriver fails only its first retrieve.
type failFirstRetrieveDriver struct {
	*memStorageDriver
	failed atomic.Bool
}

func (d *failFirstRetrieveDriver) Retrieve(ctx converter.StorageDriverRetrieveContext, claims []converter.StorageDriverClaim) ([]*commonpb.Payload, error) {
	if d.failed.CompareAndSwap(false, true) {
		return nil, errors.New("storage unavailable")
	}
	return d.memStorageDriver.Retrieve(ctx, claims)
}

func extStoreActivityInputWorkflow(ctx workflow.Context) error {
	ctx = workflow.WithActivityOptions(ctx, workflow.ActivityOptions{
		StartToCloseTimeout: 10 * time.Second,
		RetryPolicy:         &temporal.RetryPolicy{MaximumAttempts: 1},
	})
	return workflow.ExecuteActivity(ctx, "extStoreActivityInput", oversized(72)).Get(ctx, nil)
}

func (s *ExternalStorageTestSuite) TestActivityRetrieveFailure() {
	metricsHandler := metrics.NewCapturingHandler()
	c, err := s.newDefaultClient(func(options *client.Options) {
		options.WorkerHeartbeatInterval = -1
		options.MetricsHandler = metricsHandler
		options.ExternalStorage = converter.ExternalStorage{
			// The workflow's input is inline, so the first retrieve is the activity's input.
			Drivers:              []converter.StorageDriver{&failFirstRetrieveDriver{memStorageDriver: newMemDriver("test")}},
			PayloadSizeThreshold: extStoreThreshold,
		}
	})
	s.NoError(err)
	defer c.Close()

	w := worker.New(c, s.taskQueueName, worker.Options{})
	w.RegisterWorkflow(extStoreActivityInputWorkflow)
	w.RegisterActivityWithOptions(func(context.Context, string) error { return nil },
		activity.RegisterOptions{Name: "extStoreActivityInput"})
	s.NoError(w.Start())
	defer w.Stop()

	ctx, cancel := context.WithTimeout(context.Background(), ctxTimeout)
	defer cancel()

	run, err := c.ExecuteWorkflow(ctx, s.startOpts("ext-activity-retrieve-fail-"+uuid.NewString()), extStoreActivityInputWorkflow)
	s.NoError(err)
	var activityErr *temporal.ActivityError
	s.ErrorAs(run.Get(ctx, nil), &activityErr)

	var failed *historypb.ActivityTaskFailedEventAttributes
	iter := c.GetWorkflowHistory(ctx, run.GetID(), run.GetRunID(), false, enumspb.HISTORY_EVENT_FILTER_TYPE_ALL_EVENT)
	for iter.HasNext() {
		event, err := iter.Next()
		s.NoError(err)
		if event.GetEventType() == enumspb.EVENT_TYPE_ACTIVITY_TASK_FAILED {
			failed = event.GetActivityTaskFailedEventAttributes()
		}
	}
	s.NotNil(failed)
	s.Equal("ExternalStorageError", failed.GetFailure().GetApplicationFailureInfo().GetType())

	var reasons []string
	for _, counter := range metricsHandler.Counters() {
		if counter.Name == metrics.ActivityExecutionFailedCounter {
			reasons = append(reasons, counter.Tags[metrics.FailureReasonTagName])
		}
	}
	s.Equal([]string{metrics.FailureReasonExternalStorageError}, reasons)
}

// ---------------------------------------------------------------------------
// TestNoStorageWhenBelowThreshold — sanity check that the driver is never
// called when all payloads are below the threshold.
// ---------------------------------------------------------------------------

func extStoreSmallPayloadWorkflow(ctx workflow.Context, input string) (string, error) {
	return input, nil
}

func (s *ExternalStorageTestSuite) TestNoStorageWhenBelowThreshold() {
	s.exportHistory()
	s.worker.RegisterWorkflow(extStoreSmallPayloadWorkflow)
	s.NoError(s.worker.Start())

	small := "tiny" // well below extStoreThreshold
	ctx, cancel := context.WithTimeout(context.Background(), ctxTimeout)
	defer cancel()

	run, err := s.client.ExecuteWorkflow(ctx, s.startOpts("ext-small-"+uuid.NewString()), extStoreSmallPayloadWorkflow, small)
	s.NoError(err)

	var result string
	s.NoError(run.Get(ctx, &result))
	s.Equal(small, result)

	storeCount, retrieveCount := s.driver.getStoreCounts()
	s.Equal(0, storeCount, "small payloads should never be stored")
	s.Equal(0, retrieveCount, "small payloads should never be retrieved")
}

// ---------------------------------------------------------------------------
// TestDriverPanicOnRetrieve — driver panics on retrieve; expect WFT failure
// is submitted explicitly and workflow eventually fails.
// ---------------------------------------------------------------------------

func (s *ExternalStorageTestSuite) TestDriverPanicOnRetrieve() {
	pd := &panicMemDriver{memStorageDriver: newMemDriver("test"), panicOnRetrieve: true}

	c, err := s.newDefaultClient(func(options *client.Options) {
		options.WorkerHeartbeatInterval = -1
		options.ExternalStorage = converter.ExternalStorage{
			Drivers:              []converter.StorageDriver{pd},
			PayloadSizeThreshold: extStoreThreshold,
		}
	})
	s.NoError(err)
	defer c.Close()

	w := worker.New(c, s.taskQueueName, worker.Options{WorkflowPanicPolicy: worker.FailWorkflow})
	w.RegisterWorkflow(extStoreEchoWorkflow)
	s.NoError(w.Start())
	defer w.Stop()

	ctx, cancel := context.WithTimeout(context.Background(), ctxTimeout)
	defer cancel()

	opts := s.startOpts("ext-panic-retrieve-" + uuid.NewString())
	opts.WorkflowExecutionTimeout = 5 * time.Second
	opts.WorkflowTaskTimeout = 2 * time.Second

	run, err := c.ExecuteWorkflow(ctx, opts, extStoreEchoWorkflow, oversized(72))
	s.NoError(err)

	err = run.Get(ctx, nil)
	s.Error(err, "workflow should fail because retrieve panics")

	storeCount, retrieveCount := pd.getStoreCounts()
	s.Greater(storeCount, 0, "client should have stored the large input")
	s.Greater(retrieveCount, 0, "worker should have attempted at least one retrieve")
}

// ---------------------------------------------------------------------------
// TestDriverPanicOnStore — driver panics on store (outbound path); expect
// WFT failure is submitted and workflow eventually fails.
// ---------------------------------------------------------------------------

func extStorePanicOnStoreWorkflow(_ workflow.Context) (string, error) {
	return oversized(72), nil
}

func (s *ExternalStorageTestSuite) TestDriverPanicOnStore() {
	pd := &panicMemDriver{memStorageDriver: newMemDriver("test"), panicOnStore: true}

	c, err := s.newDefaultClient(func(options *client.Options) {
		options.WorkerHeartbeatInterval = -1
		options.ExternalStorage = converter.ExternalStorage{
			Drivers:              []converter.StorageDriver{pd},
			PayloadSizeThreshold: extStoreThreshold,
		}
	})
	s.NoError(err)
	defer c.Close()

	w := worker.New(c, s.taskQueueName, worker.Options{WorkflowPanicPolicy: worker.FailWorkflow})
	w.RegisterWorkflow(extStorePanicOnStoreWorkflow)
	s.NoError(w.Start())
	defer w.Stop()

	ctx, cancel := context.WithTimeout(context.Background(), ctxTimeout)
	defer cancel()

	opts := s.startOpts("ext-panic-store-" + uuid.NewString())
	opts.WorkflowExecutionTimeout = 5 * time.Second
	opts.WorkflowTaskTimeout = 2 * time.Second

	run, err := c.ExecuteWorkflow(ctx, opts, extStorePanicOnStoreWorkflow)
	s.NoError(err)

	err = run.Get(ctx, nil)
	s.Error(err, "workflow should fail because store panics on outbound path")

	storeCount, _ := pd.getStoreCounts()
	s.Greater(storeCount, 0, "worker should have attempted at least one store")
}

// ---------------------------------------------------------------------------
// TestReplayWithExternalStorage — run extStoreEchoWorkflow to completion,
// then replay its history using a WorkflowReplayer configured with the same
// storage driver. Verifies that externally stored payloads are resolved
// before being handed to the workflow code during replay.
// ---------------------------------------------------------------------------

func (s *ExternalStorageTestSuite) TestReplayWithExternalStorage() {
	s.worker.RegisterWorkflow(extStoreEchoWorkflow)
	s.NoError(s.worker.Start())

	large := oversized(72)
	ctx, cancel := context.WithTimeout(context.Background(), ctxTimeout)
	defer cancel()

	wfID := "ext-replay-" + uuid.NewString()
	run, err := s.client.ExecuteWorkflow(ctx, s.startOpts(wfID), extStoreEchoWorkflow, large)
	s.NoError(err)

	var result string
	s.NoError(run.Get(ctx, &result))
	s.Equal(large, result)

	// Replay using the same driver instance so stored payloads can be resolved.
	replayer, err := worker.NewWorkflowReplayerWithOptions(worker.WorkflowReplayerOptions{
		ExternalStorage: converter.ExternalStorage{
			Drivers:              []converter.StorageDriver{s.driver},
			PayloadSizeThreshold: extStoreThreshold,
		},
	})
	s.NoError(err)
	replayer.RegisterWorkflow(extStoreEchoWorkflow)

	s.NoError(replayer.ReplayWorkflowExecution(
		ctx,
		s.client.WorkflowService(),
		nil, // use default logger
		s.config.Namespace,
		workflow.Execution{ID: wfID, RunID: run.GetRunID()},
	))
}

// ---------------------------------------------------------------------------
// TestReplayWithoutExternalStorageFails — history containing external storage
// references cannot be replayed when no storage driver is configured.
// ---------------------------------------------------------------------------

func (s *ExternalStorageTestSuite) TestReplayWithoutExternalStorageFails() {
	s.worker.RegisterWorkflow(extStoreEchoWorkflow)
	s.NoError(s.worker.Start())

	large := oversized(72)
	ctx, cancel := context.WithTimeout(context.Background(), ctxTimeout)
	defer cancel()

	wfID := "ext-replay-no-storage-" + uuid.NewString()
	run, err := s.client.ExecuteWorkflow(ctx, s.startOpts(wfID), extStoreEchoWorkflow, large)
	s.NoError(err)

	var result string
	s.NoError(run.Get(ctx, &result))
	s.Equal(large, result)

	// Replayer with no ExternalStorage configured cannot resolve storage references.
	replayer, err := worker.NewWorkflowReplayerWithOptions(worker.WorkflowReplayerOptions{})
	s.NoError(err)
	replayer.RegisterWorkflow(extStoreEchoWorkflow)

	s.Error(replayer.ReplayWorkflowExecution(
		ctx,
		s.client.WorkflowService(),
		nil,
		s.config.Namespace,
		workflow.Execution{ID: wfID, RunID: run.GetRunID()},
	), "replay should fail when storage references cannot be resolved")
}

// ---------------------------------------------------------------------------
// Target context tests — verify StorageDriverStoreContext.Target is populated
// correctly for every outbound payload visitor call site.
// ---------------------------------------------------------------------------

// extStoreTargetWorkflow is a simple workflow that returns its input unchanged.
func extStoreTargetWorkflow(ctx workflow.Context, input string) (string, error) {
	return input, nil
}

// extStoreTargetSignalWorkflow blocks on a signal and returns the received value.
var extStoreTargetSignalCh = "ext-target-signal"

func extStoreTargetSignalWorkflow(ctx workflow.Context) (string, error) {
	var received string
	workflow.GetSignalChannel(ctx, extStoreTargetSignalCh).Receive(ctx, &received)
	return received, nil
}

// extStoreTargetUpdateWorkflow accepts a single update named "set" that stores
// the provided string, then blocks on a signal before returning it.
var extStoreTargetUpdateName = "set"
var extStoreTargetUpdateDone = "ext-target-update-done"

func extStoreTargetUpdateWorkflow(ctx workflow.Context) (string, error) {
	var value string
	if err := workflow.SetUpdateHandler(ctx, extStoreTargetUpdateName, func(_ workflow.Context, v string) error {
		value = v
		return nil
	}); err != nil {
		return "", err
	}
	workflow.GetSignalChannel(ctx, extStoreTargetUpdateDone).Receive(ctx, nil)
	return value, nil
}

// extStoreTargetActivityWorkflow runs an activity and returns its result.
func extStoreTargetActivityWorkflow(ctx workflow.Context) (string, error) {
	ao := workflow.ActivityOptions{
		StartToCloseTimeout: 10 * time.Second,
		RetryPolicy:         &temporal.RetryPolicy{MaximumAttempts: 1},
	}
	var result string
	err := workflow.ExecuteActivity(workflow.WithActivityOptions(ctx, ao), extStoreTargetActivity).Get(ctx, &result)
	return result, err
}

func extStoreTargetActivity(_ context.Context) (string, error) {
	return oversized(72), nil
}

func (s *ExternalStorageTestSuite) TestTargetContext_ExecuteWorkflow() {
	s.worker.RegisterWorkflow(extStoreTargetWorkflow)
	s.NoError(s.worker.Start())

	ctx, cancel := context.WithTimeout(context.Background(), ctxTimeout)
	defer cancel()

	wfID := "ext-target-exec-" + uuid.NewString()
	run, err := s.client.ExecuteWorkflow(ctx, s.startOpts(wfID), extStoreTargetWorkflow, oversized(72))
	s.NoError(err)
	s.NoError(run.Get(ctx, nil))

	ctxs := s.driver.getStoreContexts()
	s.Len(ctxs, 2)

	// [0] client-side: Start workflow arg
	s.Equal(converter.StorageDriverWorkflowInfo{
		Namespace:    s.config.Namespace,
		WorkflowID:   wfID,
		WorkflowType: "extStoreTargetWorkflow",
	}, ctxs[0].Target)

	// [1] WFT #1: CompleteWorkflowExecution result
	s.Equal(converter.StorageDriverWorkflowInfo{
		Namespace:    s.config.Namespace,
		WorkflowID:   wfID,
		WorkflowType: "extStoreTargetWorkflow",
		RunID:        run.GetRunID(),
	}, ctxs[1].Target)
}

func (s *ExternalStorageTestSuite) TestTargetContext_SignalWorkflow() {
	s.worker.RegisterWorkflow(extStoreTargetSignalWorkflow)
	s.NoError(s.worker.Start())

	ctx, cancel := context.WithTimeout(context.Background(), ctxTimeout)
	defer cancel()

	wfID := "ext-target-signal-" + uuid.NewString()
	run, err := s.client.ExecuteWorkflow(ctx, s.startOpts(wfID), extStoreTargetSignalWorkflow)
	s.NoError(err)

	// Isolate: only capture stores triggered by SignalWorkflow.
	s.driver.resetStoreContexts()
	s.NoError(s.client.SignalWorkflow(ctx, wfID, run.GetRunID(), extStoreTargetSignalCh, oversized(72)))

	var result string
	s.NoError(run.Get(ctx, &result))

	ctxs := s.driver.getStoreContexts()
	s.Len(ctxs, 2)

	// [0] client-side: signal workflow arg
	s.Equal(converter.StorageDriverWorkflowInfo{
		Namespace:  s.config.Namespace,
		WorkflowID: wfID,
		RunID:      run.GetRunID(),
	}, ctxs[0].Target)

	// [1] WFT #1: CompleteWorkflowExecution result
	s.Equal(converter.StorageDriverWorkflowInfo{
		Namespace:    s.config.Namespace,
		WorkflowID:   wfID,
		RunID:        run.GetRunID(),
		WorkflowType: "extStoreTargetSignalWorkflow",
	}, ctxs[1].Target)
}

func (s *ExternalStorageTestSuite) TestTargetContext_UpdateWorkflow() {
	s.worker.RegisterWorkflow(extStoreTargetUpdateWorkflow)
	s.NoError(s.worker.Start())

	ctx, cancel := context.WithTimeout(context.Background(), ctxTimeout)
	defer cancel()

	wfID := "ext-target-update-" + uuid.NewString()
	run, err := s.client.ExecuteWorkflow(ctx, s.startOpts(wfID), extStoreTargetUpdateWorkflow)
	s.NoError(err)

	// Isolate: only capture stores triggered by UpdateWorkflow and beyond.
	s.driver.resetStoreContexts()
	handle, err := s.client.UpdateWorkflow(ctx, client.UpdateWorkflowOptions{
		WorkflowID:   wfID,
		RunID:        run.GetRunID(),
		UpdateName:   extStoreTargetUpdateName,
		Args:         []any{oversized(72)},
		WaitForStage: client.WorkflowUpdateStageCompleted,
	})
	s.NoError(err)
	s.NoError(handle.Get(ctx, nil))

	// Unblock the workflow.
	s.NoError(s.client.SignalWorkflow(ctx, wfID, run.GetRunID(), extStoreTargetUpdateDone, nil))
	s.NoError(run.Get(ctx, nil))

	ctxs := s.driver.getStoreContexts()
	s.Len(ctxs, 3)

	// [0] client-side: workflow update
	s.Equal(converter.StorageDriverWorkflowInfo{
		Namespace:  s.config.Namespace,
		WorkflowID: wfID,
		RunID:      run.GetRunID(),
	}, ctxs[0].Target)

	workerTarget := converter.StorageDriverWorkflowInfo{
		Namespace:    s.config.Namespace,
		WorkflowID:   wfID,
		RunID:        run.GetRunID(),
		WorkflowType: "extStoreTargetUpdateWorkflow",
	}

	// [1] WFT #1: Update acceptance arg
	s.Equal(workerTarget, ctxs[1].Target)

	// [2] WFT #2: CompleteWorkflowExecution result
	s.Equal(workerTarget, ctxs[2].Target)
}

func (s *ExternalStorageTestSuite) TestTargetContext_TerminateWorkflow() {
	s.worker.RegisterWorkflow(extStoreTargetSignalWorkflow)
	s.NoError(s.worker.Start())

	ctx, cancel := context.WithTimeout(context.Background(), ctxTimeout)
	defer cancel()

	wfID := "ext-target-terminate-" + uuid.NewString()
	run, err := s.client.ExecuteWorkflow(ctx, s.startOpts(wfID), extStoreTargetSignalWorkflow)
	s.NoError(err)

	// Isolate: only capture stores triggered by TerminateWorkflow.
	s.driver.resetStoreContexts()
	s.NoError(s.client.TerminateWorkflow(ctx, wfID, run.GetRunID(), "test termination", oversized(72)))

	ctxs := s.driver.getStoreContexts()
	s.Len(ctxs, 1)

	// [0] client-side: terminate workflow details
	s.Equal(converter.StorageDriverWorkflowInfo{
		Namespace:  s.config.Namespace,
		WorkflowID: wfID,
		RunID:      run.GetRunID(),
	}, ctxs[0].Target)
}

func (s *ExternalStorageTestSuite) TestTargetContext_ActivityResult() {
	s.worker.RegisterWorkflow(extStoreTargetActivityWorkflow)
	s.worker.RegisterActivity(extStoreTargetActivity)
	s.NoError(s.worker.Start())

	ctx, cancel := context.WithTimeout(context.Background(), ctxTimeout)
	defer cancel()

	wfID := "ext-target-activity-" + uuid.NewString()
	run, err := s.client.ExecuteWorkflow(ctx, s.startOpts(wfID), extStoreTargetActivityWorkflow)
	s.NoError(err)
	s.NoError(run.Get(ctx, nil))

	ctxs := s.driver.getStoreContexts()
	s.Len(ctxs, 2)

	expected := converter.StorageDriverWorkflowInfo{
		Namespace:    s.config.Namespace,
		WorkflowID:   wfID,
		RunID:        run.GetRunID(),
		WorkflowType: "extStoreTargetActivityWorkflow",
	}

	// [0] WFT #1: CompleteActivity command result
	s.Equal(expected, ctxs[0].Target)

	// [1] WFT #2: CompleteWorkflowExecution command result
	s.Equal(expected, ctxs[1].Target)
}

func (s *ExternalStorageTestSuite) TestTargetContext_CreateSchedule() {
	ctx, cancel := context.WithTimeout(context.Background(), ctxTimeout)
	defer cancel()

	workflowID := "ext-target-schedule-wf-" + uuid.NewString()
	scheduleID := "ext-target-schedule-" + uuid.NewString()

	handle, err := s.client.ScheduleClient().Create(ctx, client.ScheduleOptions{
		ID:   scheduleID,
		Spec: client.ScheduleSpec{},
		Action: &client.ScheduleWorkflowAction{
			ID:                  workflowID,
			Workflow:            extStoreTargetWorkflow,
			Args:                []any{oversized(72)},
			TaskQueue:           s.taskQueueName,
			WorkflowTaskTimeout: 5 * time.Second,
		},
	})
	s.NoError(err)
	defer func() { _ = handle.Delete(ctx) }()

	ctxs := s.driver.getStoreContexts()
	s.Len(ctxs, 1)

	// [0] client-side: create schedule action arg
	s.Equal(converter.StorageDriverWorkflowInfo{
		Namespace:    s.config.Namespace,
		WorkflowID:   workflowID,
		WorkflowType: "extStoreTargetWorkflow",
	}, ctxs[0].Target)
}

func (s *ExternalStorageTestSuite) TestTargetContext_UpdateSchedule() {
	ctx, cancel := context.WithTimeout(context.Background(), ctxTimeout)
	defer cancel()

	workflowID := "ext-target-schedule-wf-" + uuid.NewString()
	scheduleID := "ext-target-schedule-" + uuid.NewString()

	handle, err := s.client.ScheduleClient().Create(ctx, client.ScheduleOptions{
		ID:   scheduleID,
		Spec: client.ScheduleSpec{},
		Action: &client.ScheduleWorkflowAction{
			ID:                  workflowID,
			Workflow:            extStoreTargetWorkflow,
			Args:                []any{"small"}, // below threshold; satisfies arg validation
			TaskQueue:           s.taskQueueName,
			WorkflowTaskTimeout: 5 * time.Second,
		},
	})
	s.NoError(err)
	defer func() { _ = handle.Delete(ctx) }()

	// Isolate: only capture stores triggered by Update.
	s.driver.resetStoreContexts()

	s.NoError(handle.Update(ctx, client.ScheduleUpdateOptions{
		DoUpdate: func(input client.ScheduleUpdateInput) (*client.ScheduleUpdate, error) {
			action := input.Description.Schedule.Action.(*client.ScheduleWorkflowAction)
			action.Args = []any{oversized(72)}
			return &client.ScheduleUpdate{Schedule: &input.Description.Schedule}, nil
		},
	}))

	ctxs := s.driver.getStoreContexts()
	s.Len(ctxs, 1)

	// [0] client-side: update schedule action arg
	s.Equal(converter.StorageDriverWorkflowInfo{
		Namespace:    s.config.Namespace,
		WorkflowID:   workflowID,
		WorkflowType: "extStoreTargetWorkflow",
	}, ctxs[0].Target)
}

func (s *ExternalStorageTestSuite) createStoredSchedule(ctx context.Context) client.ScheduleHandle {
	handle, err := s.client.ScheduleClient().Create(ctx, client.ScheduleOptions{
		ID:   "ext-reused-schedule-" + uuid.NewString(),
		Spec: client.ScheduleSpec{},
		Action: &client.ScheduleWorkflowAction{
			ID:                  "ext-reused-schedule-wf-" + uuid.NewString(),
			Workflow:            extStoreTargetWorkflow,
			Args:                []any{oversized(72)},
			Memo:                map[string]any{"memo": oversized(72)},
			TaskQueue:           s.taskQueueName,
			WorkflowTaskTimeout: 5 * time.Second,
			StaticSummary:       oversized(1),
			StaticDetails:       oversized(2),
		},
	})
	s.NoError(err)
	return handle
}

func (s *ExternalStorageTestSuite) TestScheduleUpdate_ReusedPayloadsNotStoredAgain() {
	ctx, cancel := context.WithTimeout(context.Background(), ctxTimeout)
	defer cancel()

	handle := s.createStoredSchedule(ctx)
	defer func() { _ = handle.Delete(ctx) }()
	before, err := handle.Describe(ctx)
	s.NoError(err)
	beforeAction := before.Schedule.Action.(*client.ScheduleWorkflowAction)
	storesBefore, _ := s.driver.getStoreCounts()

	for range 2 {
		s.NoError(handle.Update(ctx, client.ScheduleUpdateOptions{
			DoUpdate: func(input client.ScheduleUpdateInput) (*client.ScheduleUpdate, error) {
				input.Description.Schedule.State.Note = "changed"
				return &client.ScheduleUpdate{Schedule: &input.Description.Schedule}, nil
			},
		}))
	}

	storesAfter, _ := s.driver.getStoreCounts()
	s.Equal(storesBefore, storesAfter)
	after, err := handle.Describe(ctx)
	s.NoError(err)
	afterAction := after.Schedule.Action.(*client.ScheduleWorkflowAction)
	s.True(proto.Equal(beforeAction.Args[0].(*commonpb.Payload), afterAction.Args[0].(*commonpb.Payload)))
	s.True(proto.Equal(beforeAction.Memo["memo"].(*commonpb.Payload), afterAction.Memo["memo"].(*commonpb.Payload)))
	s.Equal(oversized(1), afterAction.StaticSummary)
	s.Equal(oversized(2), afterAction.StaticDetails)
}

func (s *ExternalStorageTestSuite) TestScheduleUpdate_ChangedSummaryStored() {
	ctx, cancel := context.WithTimeout(context.Background(), ctxTimeout)
	defer cancel()

	handle := s.createStoredSchedule(ctx)
	defer func() { _ = handle.Delete(ctx) }()
	storesBefore, _ := s.driver.getStoreCounts()

	s.NoError(handle.Update(ctx, client.ScheduleUpdateOptions{
		DoUpdate: func(input client.ScheduleUpdateInput) (*client.ScheduleUpdate, error) {
			input.Description.Schedule.Action.(*client.ScheduleWorkflowAction).StaticSummary = oversized(3)
			return &client.ScheduleUpdate{Schedule: &input.Description.Schedule}, nil
		},
	}))

	storesAfter, _ := s.driver.getStoreCounts()
	s.Equal(storesBefore+1, storesAfter)
	after, err := handle.Describe(ctx)
	s.NoError(err)
	afterAction := after.Schedule.Action.(*client.ScheduleWorkflowAction)
	s.Equal(oversized(3), afterAction.StaticSummary)
	s.Equal(oversized(2), afterAction.StaticDetails)
}

func (s *ExternalStorageTestSuite) TestScheduleUpdate_ChangedArgsAndMemoStoredInPlace() {
	ctx, cancel := context.WithTimeout(context.Background(), ctxTimeout)
	defer cancel()

	handle, err := s.client.ScheduleClient().Create(ctx, client.ScheduleOptions{
		ID:   "ext-reused-schedule-" + uuid.NewString(),
		Spec: client.ScheduleSpec{},
		Action: &client.ScheduleWorkflowAction{
			ID:                  "ext-reused-schedule-wf-" + uuid.NewString(),
			Workflow:            "extStoreTargetWorkflow",
			Args:                []any{oversized(72), "small"},
			Memo:                map[string]any{"kept": oversized(72)},
			TaskQueue:           s.taskQueueName,
			WorkflowTaskTimeout: 5 * time.Second,
		},
	})
	s.NoError(err)
	defer func() { _ = handle.Delete(ctx) }()
	before, err := handle.Describe(ctx)
	s.NoError(err)
	beforeAction := before.Schedule.Action.(*client.ScheduleWorkflowAction)
	s.driver.resetStoreContexts()

	s.NoError(handle.Update(ctx, client.ScheduleUpdateOptions{
		DoUpdate: func(input client.ScheduleUpdateInput) (*client.ScheduleUpdate, error) {
			action := input.Description.Schedule.Action.(*client.ScheduleWorkflowAction)
			action.Args[1] = oversized(73)
			action.Memo["added"] = oversized(74)
			return &client.ScheduleUpdate{Schedule: &input.Description.Schedule}, nil
		},
	}))

	// One store call for the changed argument and one for the added memo entry.
	s.Len(s.driver.getStoreContexts(), 2)
	after, err := handle.Describe(ctx)
	s.NoError(err)
	afterAction := after.Schedule.Action.(*client.ScheduleWorkflowAction)
	s.Len(afterAction.Args, 2)
	s.True(proto.Equal(beforeAction.Args[0].(*commonpb.Payload), afterAction.Args[0].(*commonpb.Payload)))
	s.True(proto.Equal(beforeAction.Memo["kept"].(*commonpb.Payload), afterAction.Memo["kept"].(*commonpb.Payload)))
	for _, p := range []*commonpb.Payload{afterAction.Args[1].(*commonpb.Payload), afterAction.Memo["added"].(*commonpb.Payload)} {
		s.Equal("temporal.api.sdk.v1.ExternalStorageReference", string(p.GetMetadata()["messageType"]))
	}
}

func (s *ExternalStorageTestSuite) TestScheduleUpdate_EncodedArgsAndMemoStored() {
	ctx, cancel := context.WithTimeout(context.Background(), ctxTimeout)
	defer cancel()

	handle := s.createStoredSchedule(ctx)
	defer func() { _ = handle.Delete(ctx) }()
	encodedArg, err := converter.GetDefaultDataConverter().ToPayload(oversized(73))
	s.NoError(err)
	encodedMemo, err := converter.GetDefaultDataConverter().ToPayload(oversized(74))
	s.NoError(err)
	s.driver.resetStoreContexts()

	s.NoError(handle.Update(ctx, client.ScheduleUpdateOptions{
		DoUpdate: func(input client.ScheduleUpdateInput) (*client.ScheduleUpdate, error) {
			action := input.Description.Schedule.Action.(*client.ScheduleWorkflowAction)
			action.Args = append(action.Args, encodedArg)
			action.Memo["encoded"] = encodedMemo
			return &client.ScheduleUpdate{Schedule: &input.Description.Schedule}, nil
		},
	}))

	s.Len(s.driver.getStoreContexts(), 2)
	after, err := handle.Describe(ctx)
	s.NoError(err)
	afterAction := after.Schedule.Action.(*client.ScheduleWorkflowAction)
	for _, p := range []*commonpb.Payload{afterAction.Args[1].(*commonpb.Payload), afterAction.Memo["encoded"].(*commonpb.Payload)} {
		s.Equal("temporal.api.sdk.v1.ExternalStorageReference", string(p.GetMetadata()["messageType"]))
	}
}

func (s *ExternalStorageTestSuite) TestScheduleUpdate_StoredArgsWithoutStorage() {
	ctx, cancel := context.WithTimeout(context.Background(), ctxTimeout)
	defer cancel()

	handle, err := s.client.ScheduleClient().Create(ctx, client.ScheduleOptions{
		ID:   "ext-reused-schedule-" + uuid.NewString(),
		Spec: client.ScheduleSpec{},
		Action: &client.ScheduleWorkflowAction{
			ID:                  "ext-reused-schedule-wf-" + uuid.NewString(),
			Workflow:            extStoreTargetWorkflow,
			Args:                []any{oversized(72)},
			TaskQueue:           s.taskQueueName,
			WorkflowTaskTimeout: 5 * time.Second,
		},
	})
	s.NoError(err)
	defer func() { _ = handle.Delete(ctx) }()
	before, err := handle.Describe(ctx)
	s.NoError(err)

	noStorageClient, err := s.newDefaultClient()
	s.NoError(err)
	defer noStorageClient.Close()
	s.NoError(noStorageClient.ScheduleClient().GetHandle(ctx, handle.GetID()).Update(ctx, client.ScheduleUpdateOptions{
		DoUpdate: func(input client.ScheduleUpdateInput) (*client.ScheduleUpdate, error) {
			input.Description.Schedule.State.Note = "changed"
			return &client.ScheduleUpdate{Schedule: &input.Description.Schedule}, nil
		},
	}))

	after, err := handle.Describe(ctx)
	s.NoError(err)
	s.Equal("changed", after.Schedule.State.Note)
	s.True(proto.Equal(
		before.Schedule.Action.(*client.ScheduleWorkflowAction).Args[0].(*commonpb.Payload),
		after.Schedule.Action.(*client.ScheduleWorkflowAction).Args[0].(*commonpb.Payload)))
}

func (s *ExternalStorageTestSuite) TestScheduleUpdate_InlinePayloadsStored() {
	ctx, cancel := context.WithTimeout(context.Background(), ctxTimeout)
	defer cancel()

	noStorageClient, err := s.newDefaultClient()
	s.NoError(err)
	defer noStorageClient.Close()
	handle, err := noStorageClient.ScheduleClient().Create(ctx, client.ScheduleOptions{
		ID:   "ext-reused-schedule-" + uuid.NewString(),
		Spec: client.ScheduleSpec{},
		Action: &client.ScheduleWorkflowAction{
			ID:                  "ext-reused-schedule-wf-" + uuid.NewString(),
			Workflow:            extStoreTargetWorkflow,
			Args:                []any{oversized(72)},
			Memo:                map[string]any{"memo": oversized(72)},
			TaskQueue:           s.taskQueueName,
			WorkflowTaskTimeout: 5 * time.Second,
			StaticSummary:       oversized(1),
			StaticDetails:       oversized(2),
		},
	})
	s.NoError(err)
	defer func() { _ = handle.Delete(ctx) }()

	s.NoError(s.client.ScheduleClient().GetHandle(ctx, handle.GetID()).Update(ctx, client.ScheduleUpdateOptions{
		DoUpdate: func(input client.ScheduleUpdateInput) (*client.ScheduleUpdate, error) {
			input.Description.Schedule.State.Note = "changed"
			return &client.ScheduleUpdate{Schedule: &input.Description.Schedule}, nil
		},
	}))

	resp, err := s.client.WorkflowService().DescribeSchedule(ctx, &workflowservice.DescribeScheduleRequest{
		Namespace:  s.config.Namespace,
		ScheduleId: handle.GetID(),
	})
	s.NoError(err)
	workflow := resp.GetSchedule().GetAction().GetStartWorkflow()
	for _, p := range []*commonpb.Payload{
		workflow.GetInput().GetPayloads()[0],
		workflow.GetMemo().GetFields()["memo"],
		workflow.GetUserMetadata().GetSummary(),
		workflow.GetUserMetadata().GetDetails(),
	} {
		s.Equal("temporal.api.sdk.v1.ExternalStorageReference", string(p.GetMetadata()["messageType"]))
	}
}

func extStoreTargetStandaloneActivity(_ context.Context, _ string) (string, error) {
	return oversized(72), nil
}

func (s *ExternalStorageTestSuite) TestTargetContext_ExecuteStandaloneActivity() {
	if os.Getenv("DISABLE_STANDALONE_ACTIVITY_TESTS") != "" {
		s.T().SkipNow()
	}

	s.worker.RegisterActivity(extStoreTargetStandaloneActivity)
	s.NoError(s.worker.Start())

	ctx, cancel := context.WithTimeout(context.Background(), ctxTimeout)
	defer cancel()

	activityID := "ext-target-standalone-" + uuid.NewString()
	handle, err := s.client.ExecuteActivity(ctx, client.StartActivityOptions{
		ID:                  activityID,
		TaskQueue:           s.taskQueueName,
		StartToCloseTimeout: 10 * time.Second,
	}, extStoreTargetStandaloneActivity, oversized(72))
	s.NoError(err)
	s.NoError(handle.Get(ctx, nil))

	ctxs := s.driver.getStoreContexts()
	s.Len(ctxs, 2)

	// [0] client-side: start activity arg
	s.Equal(converter.StorageDriverActivityInfo{
		Namespace:    s.config.Namespace,
		ActivityID:   activityID,
		ActivityType: "extStoreTargetStandaloneActivity",
	}, ctxs[0].Target)

	// [1] WFT #1: CompleteActivity command result
	s.Equal(converter.StorageDriverActivityInfo{
		Namespace:    s.config.Namespace,
		ActivityID:   activityID,
		RunID:        handle.GetRunID(),
		ActivityType: "extStoreTargetStandaloneActivity",
	}, ctxs[1].Target)
}

func extStoreAsyncActivityWorkflow(ctx workflow.Context) error {
	ao := workflow.ActivityOptions{
		ActivityID:          "async-act",
		StartToCloseTimeout: 15 * time.Second,
		RetryPolicy:         &temporal.RetryPolicy{MaximumAttempts: 1},
	}
	var result string
	_ = workflow.ExecuteActivity(workflow.WithActivityOptions(ctx, ao), "extStoreAsyncActivity").Get(ctx, &result)
	return nil
}

var extStoreTargetQueryName = "ext-target-query"
var extStoreTargetQueryDoneCh = "ext-target-query-done"

func extStoreTargetQueryWorkflow(ctx workflow.Context) error {
	_ = workflow.SetQueryHandler(ctx, extStoreTargetQueryName, func(_ string) (string, error) {
		return "ok", nil
	})
	workflow.GetSignalChannel(ctx, extStoreTargetQueryDoneCh).Receive(ctx, nil)
	return nil
}

func (s *ExternalStorageTestSuite) TestTargetContext_QueryWorkflow() {
	s.worker.RegisterWorkflow(extStoreTargetQueryWorkflow)
	s.NoError(s.worker.Start())

	ctx, cancel := context.WithTimeout(context.Background(), ctxTimeout)
	defer cancel()

	wfID := "ext-target-query-" + uuid.NewString()
	run, err := s.client.ExecuteWorkflow(ctx, s.startOpts(wfID), extStoreTargetQueryWorkflow)
	s.NoError(err)

	// Wait for the query handler to be registered using a small arg.
	s.Eventually(func() bool {
		_, err = s.client.QueryWorkflow(ctx, wfID, run.GetRunID(), extStoreTargetQueryName, "ping")
		return err == nil
	}, 10*time.Second, 200*time.Millisecond)

	// Isolate: only capture stores triggered by QueryWorkflow with an oversized arg.
	s.driver.resetStoreContexts()

	_, err = s.client.QueryWorkflow(ctx, wfID, run.GetRunID(), extStoreTargetQueryName, oversized(72))
	s.NoError(err)

	// Unblock the workflow.
	s.NoError(s.client.SignalWorkflow(ctx, wfID, run.GetRunID(), extStoreTargetQueryDoneCh, nil))
	s.NoError(run.Get(ctx, nil))

	ctxs := s.driver.getStoreContexts()
	s.Len(ctxs, 1)

	// [0] client-side: query arg
	s.Equal(converter.StorageDriverWorkflowInfo{
		Namespace:  s.config.Namespace,
		WorkflowID: wfID,
		RunID:      run.GetRunID(),
	}, ctxs[0].Target)
}

func (s *ExternalStorageTestSuite) TestTargetContext_SignalWithStartWorkflow() {
	s.worker.RegisterWorkflow(extStoreTargetSignalWorkflow)
	s.NoError(s.worker.Start())

	ctx, cancel := context.WithTimeout(context.Background(), ctxTimeout)
	defer cancel()

	wfID := "ext-target-signal-start-" + uuid.NewString()
	run, err := s.client.SignalWithStartWorkflow(ctx, wfID, extStoreTargetSignalCh, oversized(72),
		s.startOpts(wfID), extStoreTargetSignalWorkflow)
	s.NoError(err)
	s.NoError(run.Get(ctx, nil))

	ctxs := s.driver.getStoreContexts()
	s.Len(ctxs, 2)

	// [0] client-side: signal-with-start signal arg
	s.Equal(converter.StorageDriverWorkflowInfo{
		Namespace:    s.config.Namespace,
		WorkflowID:   wfID,
		WorkflowType: "extStoreTargetSignalWorkflow",
	}, ctxs[0].Target)

	// [1] WFT #1: CompleteWorkflowExecution result
	s.Equal(converter.StorageDriverWorkflowInfo{
		Namespace:    s.config.Namespace,
		WorkflowID:   wfID,
		RunID:        run.GetRunID(),
		WorkflowType: "extStoreTargetSignalWorkflow",
	}, ctxs[1].Target)
}

func (s *ExternalStorageTestSuite) TestTargetContext_UpdateWithStartWorkflow() {
	s.worker.RegisterWorkflow(extStoreTargetUpdateWorkflow)
	s.NoError(s.worker.Start())

	ctx, cancel := context.WithTimeout(context.Background(), ctxTimeout)
	defer cancel()

	wfID := "ext-target-update-start-" + uuid.NewString()
	opts := s.startOpts(wfID)
	opts.WorkflowIDConflictPolicy = enumspb.WORKFLOW_ID_CONFLICT_POLICY_FAIL

	startOp := s.client.NewWithStartWorkflowOperation(opts, extStoreTargetUpdateWorkflow)
	handle, err := s.client.UpdateWithStartWorkflow(ctx, client.UpdateWithStartWorkflowOptions{
		StartWorkflowOperation: startOp,
		UpdateOptions: client.UpdateWorkflowOptions{
			UpdateName:   extStoreTargetUpdateName,
			Args:         []any{oversized(72)},
			WaitForStage: client.WorkflowUpdateStageCompleted,
		},
	})
	s.NoError(err)
	s.NoError(handle.Get(ctx, nil))

	run, err := startOp.Get(ctx)
	s.NoError(err)

	// Unblock the workflow.
	s.NoError(s.client.SignalWorkflow(ctx, wfID, run.GetRunID(), extStoreTargetUpdateDone, nil))
	s.NoError(run.Get(ctx, nil))

	ctxs := s.driver.getStoreContexts()
	s.Len(ctxs, 3)

	// [0] client-side: update-with-start update arg
	s.Equal(converter.StorageDriverWorkflowInfo{
		Namespace:    s.config.Namespace,
		WorkflowID:   wfID,
		WorkflowType: "extStoreTargetUpdateWorkflow",
	}, ctxs[0].Target)

	workerTarget := converter.StorageDriverWorkflowInfo{
		Namespace:    s.config.Namespace,
		WorkflowID:   wfID,
		RunID:        run.GetRunID(),
		WorkflowType: "extStoreTargetUpdateWorkflow",
	}

	// [1] WFT #1: update acceptance arg
	s.Equal(workerTarget, ctxs[1].Target)

	// [2] WFT #2: CompleteWorkflowExecution result
	s.Equal(workerTarget, ctxs[2].Target)
}
func (s *ExternalStorageTestSuite) TestTargetContext_CompleteActivity() {
	taskTokenCh := make(chan []byte, 1)
	s.worker.RegisterActivityWithOptions(func(ctx context.Context) error {
		taskTokenCh <- activity.GetInfo(ctx).TaskToken
		return activity.ErrResultPending
	}, activity.RegisterOptions{Name: "extStoreAsyncActivity"})
	s.worker.RegisterWorkflow(extStoreAsyncActivityWorkflow)
	s.NoError(s.worker.Start())

	ctx, cancel := context.WithTimeout(context.Background(), ctxTimeout)
	defer cancel()

	wfID := "ext-target-complete-act-" + uuid.NewString()
	run, err := s.client.ExecuteWorkflow(ctx, s.startOpts(wfID), extStoreAsyncActivityWorkflow)
	s.NoError(err)

	var taskToken []byte
	select {
	case taskToken = <-taskTokenCh:
	case <-ctx.Done():
		s.Fail("timed out waiting for activity task token")
	}

	// Isolate: only capture stores triggered by CompleteActivity.
	s.driver.resetStoreContexts()
	s.NoError(s.client.CompleteActivityWithOptions(ctx, client.CompleteActivityOptions{
		TaskToken:    taskToken,
		WorkflowID:   wfID,
		WorkflowType: "extStoreAsyncActivityWorkflow",
		Result:       oversized(72),
	}))
	s.NoError(run.Get(ctx, nil))

	ctxs := s.driver.getStoreContexts()
	s.Len(ctxs, 1)

	// [0] client-side: complete activity input result
	s.Equal(converter.StorageDriverWorkflowInfo{
		Namespace:    s.config.Namespace,
		WorkflowID:   wfID,
		WorkflowType: "extStoreAsyncActivityWorkflow",
	}, ctxs[0].Target)
}

func (s *ExternalStorageTestSuite) TestTargetContext_CompleteActivityByID() {
	taskTokenCh := make(chan []byte, 1)
	s.worker.RegisterActivityWithOptions(func(ctx context.Context) error {
		taskTokenCh <- activity.GetInfo(ctx).TaskToken
		return activity.ErrResultPending
	}, activity.RegisterOptions{Name: "extStoreAsyncActivity"})
	s.worker.RegisterWorkflow(extStoreAsyncActivityWorkflow)
	s.NoError(s.worker.Start())

	ctx, cancel := context.WithTimeout(context.Background(), ctxTimeout)
	defer cancel()

	wfID := "ext-target-complete-byid-" + uuid.NewString()
	run, err := s.client.ExecuteWorkflow(ctx, s.startOpts(wfID), extStoreAsyncActivityWorkflow)
	s.NoError(err)

	select {
	case <-taskTokenCh:
	case <-ctx.Done():
		s.Fail("timed out waiting for activity to start")
	}

	// Isolate: only capture stores triggered by CompleteActivityByID.
	s.driver.resetStoreContexts()
	s.NoError(s.client.CompleteActivityByIDWithOptions(ctx, client.CompleteActivityByIDOptions{
		Namespace:    s.config.Namespace,
		WorkflowID:   wfID,
		RunID:        run.GetRunID(),
		ActivityID:   "async-act",
		WorkflowType: "extStoreAsyncActivityWorkflow",
		Result:       oversized(72),
	}))
	s.NoError(run.Get(ctx, nil))

	ctxs := s.driver.getStoreContexts()
	s.Len(ctxs, 1)

	// [0] client-side: complete activity input result
	s.Equal(converter.StorageDriverWorkflowInfo{
		Namespace:    s.config.Namespace,
		WorkflowID:   wfID,
		RunID:        run.GetRunID(),
		WorkflowType: "extStoreAsyncActivityWorkflow",
	}, ctxs[0].Target)
}

func (s *ExternalStorageTestSuite) TestTargetContext_CompleteActivityByActivityID() {
	if os.Getenv("DISABLE_STANDALONE_ACTIVITY_TESTS") != "" {
		s.T().SkipNow()
	}

	taskTokenCh := make(chan []byte, 1)
	s.worker.RegisterActivityWithOptions(func(ctx context.Context) error {
		taskTokenCh <- activity.GetInfo(ctx).TaskToken
		return activity.ErrResultPending
	}, activity.RegisterOptions{Name: "extStoreAsyncStandaloneActivity"})
	s.NoError(s.worker.Start())

	ctx, cancel := context.WithTimeout(context.Background(), ctxTimeout)
	defer cancel()

	activityID := "ext-target-complete-standalone-" + uuid.NewString()
	handle, err := s.client.ExecuteActivity(ctx, client.StartActivityOptions{
		ID:                  activityID,
		TaskQueue:           s.taskQueueName,
		StartToCloseTimeout: 15 * time.Second,
	}, "extStoreAsyncStandaloneActivity")
	s.NoError(err)

	select {
	case <-taskTokenCh:
	case <-ctx.Done():
		s.Fail("timed out waiting for standalone activity to start")
	}

	// Isolate: only capture stores triggered by CompleteActivityByActivityID.
	s.driver.resetStoreContexts()
	s.NoError(s.client.CompleteActivityByActivityIDWithOptions(ctx, client.CompleteActivityByActivityIDOptions{
		Namespace:     s.config.Namespace,
		ActivityID:    activityID,
		ActivityRunID: handle.GetRunID(),
		ActivityType:  "extStoreAsyncStandaloneActivity",
		Result:        oversized(72),
	}))
	s.NoError(handle.Get(ctx, nil))

	ctxs := s.driver.getStoreContexts()
	s.Len(ctxs, 1)

	// [0] client-side: complete activity input result
	s.Equal(converter.StorageDriverActivityInfo{
		Namespace:    s.config.Namespace,
		ActivityID:   activityID,
		RunID:        handle.GetRunID(),
		ActivityType: "extStoreAsyncStandaloneActivity",
	}, ctxs[0].Target)
}

// startPendingStandaloneActivity starts a standalone activity that waits for async completion and
// returns its task token and handle.
func (s *ExternalStorageTestSuite) startPendingStandaloneActivity(ctx context.Context, name string) ([]byte, client.ActivityHandle) {
	taskTokenCh := make(chan []byte, 1)
	s.worker.RegisterActivityWithOptions(func(ctx context.Context) error {
		taskTokenCh <- activity.GetInfo(ctx).TaskToken
		return activity.ErrResultPending
	}, activity.RegisterOptions{Name: name})
	s.NoError(s.worker.Start())

	handle, err := s.client.ExecuteActivity(ctx, client.StartActivityOptions{
		ID:                  "ext-target-" + name + "-" + uuid.NewString(),
		TaskQueue:           s.taskQueueName,
		StartToCloseTimeout: 15 * time.Second,
	}, name)
	s.NoError(err)

	select {
	case taskToken := <-taskTokenCh:
		return taskToken, handle
	case <-ctx.Done():
		s.FailNow("timed out waiting for standalone activity to start")
		return nil, nil
	}
}

var extStoreNexusCompletionContext = converter.NexusSerializationContext{
	Endpoint:  "ext-endpoint",
	Service:   "ext-service",
	Operation: "ext-operation",
}

func (s *ExternalStorageTestSuite) TestTargetContext_CompleteActivityByActivityIDWithNexusContext() {
	if os.Getenv("DISABLE_STANDALONE_ACTIVITY_TESTS") != "" {
		s.T().SkipNow()
	}
	ctx, cancel := context.WithTimeout(context.Background(), ctxTimeout)
	defer cancel()
	_, handle := s.startPendingStandaloneActivity(ctx, "extStoreAsyncNexusByIDActivity")

	s.driver.resetStoreContexts()
	nexusContext := extStoreNexusCompletionContext
	s.NoError(s.client.CompleteActivityByActivityIDWithOptions(ctx, client.CompleteActivityByActivityIDOptions{
		Namespace:                 s.config.Namespace,
		ActivityID:                handle.GetID(),
		ActivityRunID:             handle.GetRunID(),
		ActivityType:              "extStoreAsyncNexusByIDActivity",
		NexusSerializationContext: &nexusContext,
		Result:                    oversized(72),
	}))
	s.NoError(handle.Get(ctx, nil))

	ctxs := s.driver.getStoreContexts()
	s.Len(ctxs, 1)
	s.Equal(converter.StorageDriverNexusInfo{
		Endpoint:  nexusContext.Endpoint,
		Service:   nexusContext.Service,
		Operation: nexusContext.Operation,
	}, ctxs[0].Target)
}

func (s *ExternalStorageTestSuite) TestTargetContext_CompleteActivityWithNexusContext() {
	if os.Getenv("DISABLE_STANDALONE_ACTIVITY_TESTS") != "" {
		s.T().SkipNow()
	}
	ctx, cancel := context.WithTimeout(context.Background(), ctxTimeout)
	defer cancel()
	taskToken, handle := s.startPendingStandaloneActivity(ctx, "extStoreAsyncNexusTokenActivity")

	s.driver.resetStoreContexts()
	nexusContext := extStoreNexusCompletionContext
	s.NoError(s.client.CompleteActivityWithOptions(ctx, client.CompleteActivityOptions{
		TaskToken:                 taskToken,
		NexusSerializationContext: &nexusContext,
		Result:                    oversized(72),
	}))
	s.NoError(handle.Get(ctx, nil))

	ctxs := s.driver.getStoreContexts()
	s.Len(ctxs, 1)
	s.Equal(converter.StorageDriverNexusInfo{
		Endpoint:  nexusContext.Endpoint,
		Service:   nexusContext.Service,
		Operation: nexusContext.Operation,
	}, ctxs[0].Target)
}

func extStoreHeartbeatActivity(ctx context.Context) error {
	activity.RecordHeartbeat(ctx, oversized(72))
	return nil
}

func extStoreHeartbeatWorkflow(ctx workflow.Context) error {
	ao := workflow.ActivityOptions{
		StartToCloseTimeout: 10 * time.Second,
		RetryPolicy:         &temporal.RetryPolicy{MaximumAttempts: 1},
	}
	return workflow.ExecuteActivity(workflow.WithActivityOptions(ctx, ao), extStoreHeartbeatActivity).Get(ctx, nil)
}

func (s *ExternalStorageTestSuite) TestTargetContext_ActivityHeartbeat() {
	s.worker.RegisterWorkflow(extStoreHeartbeatWorkflow)
	s.worker.RegisterActivity(extStoreHeartbeatActivity)
	s.NoError(s.worker.Start())

	ctx, cancel := context.WithTimeout(context.Background(), ctxTimeout)
	defer cancel()

	wfID := "ext-target-heartbeat-" + uuid.NewString()
	run, err := s.client.ExecuteWorkflow(ctx, s.startOpts(wfID), extStoreHeartbeatWorkflow)
	s.NoError(err)
	s.NoError(run.Get(ctx, nil))

	ctxs := s.driver.getStoreContexts()
	s.Len(ctxs, 1)

	// [0] worker-side: activity heartbeat details
	s.Equal(converter.StorageDriverWorkflowInfo{
		Namespace:    s.config.Namespace,
		WorkflowID:   wfID,
		RunID:        run.GetRunID(),
		WorkflowType: "extStoreHeartbeatWorkflow",
	}, ctxs[0].Target)
}

func (s *ExternalStorageTestSuite) TestTargetContext_StandaloneActivityHeartbeat() {
	if os.Getenv("DISABLE_STANDALONE_ACTIVITY_TESTS") != "" {
		s.T().SkipNow()
	}

	s.worker.RegisterActivity(extStoreHeartbeatActivity)
	s.NoError(s.worker.Start())

	ctx, cancel := context.WithTimeout(context.Background(), ctxTimeout)
	defer cancel()

	activityID := "ext-target-standalone-heartbeat-" + uuid.NewString()
	handle, err := s.client.ExecuteActivity(ctx, client.StartActivityOptions{
		ID:                  activityID,
		TaskQueue:           s.taskQueueName,
		StartToCloseTimeout: 10 * time.Second,
	}, extStoreHeartbeatActivity)
	s.NoError(err)
	s.NoError(handle.Get(ctx, nil))

	ctxs := s.driver.getStoreContexts()
	s.Len(ctxs, 1)

	// [0] worker-side: activity heartbeat details
	s.Equal(converter.StorageDriverActivityInfo{
		Namespace:    s.config.Namespace,
		ActivityID:   activityID,
		RunID:        handle.GetRunID(),
		ActivityType: "extStoreHeartbeatActivity",
	}, ctxs[0].Target)
}

func (s *ExternalStorageTestSuite) TestTargetContext_RecordActivityHeartbeat() {
	taskTokenCh := make(chan []byte, 1)
	s.worker.RegisterActivityWithOptions(func(ctx context.Context) error {
		taskTokenCh <- activity.GetInfo(ctx).TaskToken
		return activity.ErrResultPending
	}, activity.RegisterOptions{Name: "extStoreAsyncActivity"})
	s.worker.RegisterWorkflow(extStoreAsyncActivityWorkflow)
	s.NoError(s.worker.Start())

	ctx, cancel := context.WithTimeout(context.Background(), ctxTimeout)
	defer cancel()

	wfID := "ext-target-record-heartbeat-" + uuid.NewString()
	run, err := s.client.ExecuteWorkflow(ctx, s.startOpts(wfID), extStoreAsyncActivityWorkflow)
	s.NoError(err)

	var taskToken []byte
	select {
	case taskToken = <-taskTokenCh:
	case <-ctx.Done():
		s.Fail("timed out waiting for activity task token")
	}

	s.driver.resetStoreContexts()
	s.NoError(s.client.RecordActivityHeartbeatWithOptions(ctx, client.RecordActivityHeartbeatOptions{
		TaskToken:    taskToken,
		WorkflowID:   wfID,
		WorkflowType: "extStoreAsyncActivityWorkflow",
		Details:      []any{oversized(72)},
	}))
	ctxs := s.driver.getStoreContexts()
	s.NoError(s.client.CompleteActivity(ctx, taskToken, nil, nil))
	s.NoError(run.Get(ctx, nil))

	s.Len(ctxs, 1)

	// [0] client-side: heartbeat details
	s.Equal(converter.StorageDriverWorkflowInfo{
		Namespace:    s.config.Namespace,
		WorkflowID:   wfID,
		WorkflowType: "extStoreAsyncActivityWorkflow",
	}, ctxs[0].Target)
}

func (s *ExternalStorageTestSuite) TestTargetContext_RecordActivityHeartbeatByID() {
	taskTokenCh := make(chan []byte, 1)
	s.worker.RegisterActivityWithOptions(func(ctx context.Context) error {
		taskTokenCh <- activity.GetInfo(ctx).TaskToken
		return activity.ErrResultPending
	}, activity.RegisterOptions{Name: "extStoreAsyncActivity"})
	s.worker.RegisterWorkflow(extStoreAsyncActivityWorkflow)
	s.NoError(s.worker.Start())

	ctx, cancel := context.WithTimeout(context.Background(), ctxTimeout)
	defer cancel()

	wfID := "ext-target-record-heartbeat-byid-" + uuid.NewString()
	run, err := s.client.ExecuteWorkflow(ctx, s.startOpts(wfID), extStoreAsyncActivityWorkflow)
	s.NoError(err)

	var taskToken []byte
	select {
	case taskToken = <-taskTokenCh:
	case <-ctx.Done():
		s.Fail("timed out waiting for activity to start")
	}

	s.driver.resetStoreContexts()
	s.NoError(s.client.RecordActivityHeartbeatByIDWithOptions(ctx, client.RecordActivityHeartbeatByIDOptions{
		Namespace:    s.config.Namespace,
		WorkflowID:   wfID,
		RunID:        run.GetRunID(),
		ActivityID:   "async-act",
		WorkflowType: "extStoreAsyncActivityWorkflow",
		Details:      []any{oversized(72)},
	}))
	ctxs := s.driver.getStoreContexts()
	s.NoError(s.client.CompleteActivity(ctx, taskToken, nil, nil))
	s.NoError(run.Get(ctx, nil))

	s.Len(ctxs, 1)

	// [0] client-side: heartbeat details
	s.Equal(converter.StorageDriverWorkflowInfo{
		Namespace:    s.config.Namespace,
		WorkflowID:   wfID,
		RunID:        run.GetRunID(),
		WorkflowType: "extStoreAsyncActivityWorkflow",
	}, ctxs[0].Target)
}

func (s *ExternalStorageTestSuite) TestTargetContext_RecordStandaloneActivityHeartbeatByID() {
	if os.Getenv("DISABLE_STANDALONE_ACTIVITY_TESTS") != "" {
		s.T().SkipNow()
	}

	taskTokenCh := make(chan []byte, 1)
	s.worker.RegisterActivityWithOptions(func(ctx context.Context) error {
		taskTokenCh <- activity.GetInfo(ctx).TaskToken
		return activity.ErrResultPending
	}, activity.RegisterOptions{Name: "extStoreAsyncStandaloneActivity"})
	s.NoError(s.worker.Start())

	ctx, cancel := context.WithTimeout(context.Background(), ctxTimeout)
	defer cancel()

	activityID := "ext-target-record-standalone-heartbeat-" + uuid.NewString()
	handle, err := s.client.ExecuteActivity(ctx, client.StartActivityOptions{
		ID:                  activityID,
		TaskQueue:           s.taskQueueName,
		StartToCloseTimeout: 15 * time.Second,
	}, "extStoreAsyncStandaloneActivity")
	s.NoError(err)

	var taskToken []byte
	select {
	case taskToken = <-taskTokenCh:
	case <-ctx.Done():
		s.Fail("timed out waiting for standalone activity to start")
	}

	s.driver.resetStoreContexts()
	s.NoError(s.client.RecordActivityHeartbeatByIDWithOptions(ctx, client.RecordActivityHeartbeatByIDOptions{
		Namespace:    s.config.Namespace,
		RunID:        handle.GetRunID(),
		ActivityID:   activityID,
		ActivityType: "extStoreAsyncStandaloneActivity",
		Details:      []any{oversized(72)},
	}))
	ctxs := s.driver.getStoreContexts()
	s.NoError(s.client.CompleteActivity(ctx, taskToken, nil, nil))
	s.NoError(handle.Get(ctx, nil))

	s.Len(ctxs, 1)

	// [0] client-side: heartbeat details
	s.Equal(converter.StorageDriverActivityInfo{
		Namespace:    s.config.Namespace,
		ActivityID:   activityID,
		RunID:        handle.GetRunID(),
		ActivityType: "extStoreAsyncStandaloneActivity",
	}, ctxs[0].Target)
}

// extStoreCaNWorkflow continues-as-new on its first run (empty input), passing
// an oversized payload to the next run, which simply returns that value.
func extStoreCaNWorkflow(ctx workflow.Context, input string) (string, error) {
	if input == "" {
		return "", workflow.NewContinueAsNewError(ctx, extStoreCaNWorkflow, oversized(72))
	}
	return input, nil
}

func (s *ExternalStorageTestSuite) TestTargetContext_ContinueAsNew() {
	s.worker.RegisterWorkflow(extStoreCaNWorkflow)
	s.NoError(s.worker.Start())

	ctx, cancel := context.WithTimeout(context.Background(), ctxTimeout)
	defer cancel()

	wfID := "ext-target-can-" + uuid.NewString()
	firstRun, err := s.client.ExecuteWorkflow(ctx, s.startOpts(wfID), extStoreCaNWorkflow, "")
	s.NoError(err)
	firstRunID := firstRun.GetRunID() // capture before Get() follows the CAN chain
	s.NoError(firstRun.Get(ctx, nil))
	lastRunID := firstRun.GetRunID()

	s.NotEqual(firstRunID, lastRunID)

	ctxs := s.driver.getStoreContexts()
	s.Len(ctxs, 2)

	// [0] First run WFT #1: ContinueAsNewWorkflowExecution arg
	s.Equal(converter.StorageDriverWorkflowInfo{
		Namespace:    s.config.Namespace,
		WorkflowID:   wfID,
		WorkflowType: "extStoreCaNWorkflow",
	}, ctxs[0].Target)

	// [1] Second run WFT #1: CompleteWorkflowExecution result
	s.Equal(converter.StorageDriverWorkflowInfo{
		Namespace:    s.config.Namespace,
		WorkflowID:   wfID,
		RunID:        lastRunID,
		WorkflowType: "extStoreCaNWorkflow",
	}, ctxs[1].Target)
}

// extStoreCaNChildWorkflow always continues-as-new on its first run (regardless
// of input), then returns the input unchanged on the second run.
func extStoreCaNChildWorkflow(ctx workflow.Context, input string) (string, error) {
	if workflow.GetInfo(ctx).ContinuedExecutionRunID == "" {
		return "", workflow.NewContinueAsNewError(ctx, extStoreCaNChildWorkflow, input)
	}
	return input, nil
}

// extStoreCaNParentWorkflow starts extStoreCaNChildWorkflow as a child and
// returns its result.
func extStoreCaNParentWorkflow(ctx workflow.Context) (string, error) {
	info := workflow.GetInfo(ctx)
	childOpts := workflow.ChildWorkflowOptions{WorkflowID: info.WorkflowExecution.ID + "/child"}
	var result string
	err := workflow.ExecuteChildWorkflow(
		workflow.WithChildOptions(ctx, childOpts),
		extStoreCaNChildWorkflow,
		oversized(72),
	).Get(ctx, &result)
	return result, err
}

func (s *ExternalStorageTestSuite) TestTargetContext_ChildWorkflowContinuedAsNew() {
	s.worker.RegisterWorkflow(extStoreCaNParentWorkflow)
	s.worker.RegisterWorkflow(extStoreCaNChildWorkflow)
	s.NoError(s.worker.Start())

	ctx, cancel := context.WithTimeout(context.Background(), ctxTimeout)
	defer cancel()

	parentWFID := "ext-target-can-child-" + uuid.NewString()
	childWFID := parentWFID + "/child"

	run, err := s.client.ExecuteWorkflow(ctx, s.startOpts(parentWFID), extStoreCaNParentWorkflow)
	s.NoError(err)
	s.NoError(run.Get(ctx, nil))

	ctxs := s.driver.getStoreContexts()
	s.Len(ctxs, 4)

	childTarget := converter.StorageDriverWorkflowInfo{
		Namespace:    s.config.Namespace,
		WorkflowID:   childWFID,
		WorkflowType: "extStoreCaNChildWorkflow",
	}

	// [0] Parent WFT #1: StartChildWorkflowExecution arg
	s.Equal(childTarget, ctxs[0].Target)

	// [1] Child run 1 WFT #1: ContinueAsNewWorkflowExecution input
	s.Equal(childTarget, ctxs[1].Target)

	// [2] Child run 2 WFT #1: CompleteWorkflowExecution result
	childRun2Info, ok := ctxs[2].Target.(converter.StorageDriverWorkflowInfo)
	s.Require().True(ok)
	s.Equal(s.config.Namespace, childRun2Info.Namespace)
	s.Equal(childWFID, childRun2Info.WorkflowID)
	s.Equal("extStoreCaNChildWorkflow", childRun2Info.WorkflowType)
	s.NotEmpty(childRun2Info.RunID)

	// [3] Parent WFT #2: CompleteWorkflowExecution result
	s.Equal(converter.StorageDriverWorkflowInfo{
		Namespace:    s.config.Namespace,
		WorkflowID:   parentWFID,
		WorkflowType: "extStoreCaNParentWorkflow",
		RunID:        run.GetRunID(),
	}, ctxs[3].Target)
}

// extStoreTargetParentWorkflow starts a child workflow with a deterministic
// ID (parentID+"/child") passing its input through, then returns the child's result.
func extStoreTargetParentWorkflow(ctx workflow.Context, input string) (string, error) {
	info := workflow.GetInfo(ctx)
	childOpts := workflow.ChildWorkflowOptions{WorkflowID: info.WorkflowExecution.ID + "/child"}
	var result string
	err := workflow.ExecuteChildWorkflow(
		workflow.WithChildOptions(ctx, childOpts),
		extStoreTargetWorkflow,
		input,
	).Get(ctx, &result)
	return result, err
}

func (s *ExternalStorageTestSuite) TestTargetContext_StartChildWorkflow() {
	s.worker.RegisterWorkflow(extStoreTargetParentWorkflow)
	s.worker.RegisterWorkflow(extStoreTargetWorkflow)
	s.NoError(s.worker.Start())

	ctx, cancel := context.WithTimeout(context.Background(), ctxTimeout)
	defer cancel()

	parentWFID := "ext-target-child-" + uuid.NewString()
	childWFID := parentWFID + "/child"

	run, err := s.client.ExecuteWorkflow(ctx, s.startOpts(parentWFID), extStoreTargetParentWorkflow, oversized(72))
	s.NoError(err)
	s.NoError(run.Get(ctx, nil))

	ctxs := s.driver.getStoreContexts()
	s.Len(ctxs, 4)

	// [0] client-side: start workflow arg
	s.Equal(converter.StorageDriverWorkflowInfo{
		Namespace:    s.config.Namespace,
		WorkflowID:   parentWFID,
		WorkflowType: "extStoreTargetParentWorkflow",
	}, ctxs[0].Target)

	// [1] parent WFT #1: StartChildWorkflowExecution arg
	s.Equal(converter.StorageDriverWorkflowInfo{
		Namespace:    s.config.Namespace,
		WorkflowID:   childWFID,
		WorkflowType: "extStoreTargetWorkflow",
	}, ctxs[1].Target)

	// [2] child WFT #1: CompleteWorkflowExecution result
	s.Equal(converter.StorageDriverWorkflowInfo{
		Namespace:  s.config.Namespace,
		WorkflowID: parentWFID,
		RunID:      run.GetRunID(),
	}, ctxs[2].Target)

	// [3] parent WFT #2: CompleteWorkflowExecution result
	s.Equal(converter.StorageDriverWorkflowInfo{
		Namespace:    s.config.Namespace,
		WorkflowID:   parentWFID,
		WorkflowType: "extStoreTargetParentWorkflow",
		RunID:        run.GetRunID(),
	}, ctxs[3].Target)
}

// extStoreTargetSummaryParentWorkflow starts a child workflow with a large
// summary and a small input.
func extStoreTargetSummaryParentWorkflow(ctx workflow.Context) error {
	info := workflow.GetInfo(ctx)
	childOpts := workflow.ChildWorkflowOptions{
		WorkflowID:    info.WorkflowExecution.ID + "/child",
		StaticSummary: oversized(1),
	}
	return workflow.ExecuteChildWorkflow(workflow.WithChildOptions(ctx, childOpts), extStoreTargetWorkflow, "small").Get(ctx, nil)
}

func (s *ExternalStorageTestSuite) TestTargetContext_StartChildWorkflowSummary() {
	s.worker.RegisterWorkflow(extStoreTargetSummaryParentWorkflow)
	s.worker.RegisterWorkflow(extStoreTargetWorkflow)
	s.NoError(s.worker.Start())

	ctx, cancel := context.WithTimeout(context.Background(), ctxTimeout)
	defer cancel()

	parentWFID := "ext-target-child-summary-" + uuid.NewString()
	run, err := s.client.ExecuteWorkflow(ctx, s.startOpts(parentWFID), extStoreTargetSummaryParentWorkflow)
	s.NoError(err)
	s.NoError(run.Get(ctx, nil))

	// The summary is the only large payload, and it is stored for the child.
	ctxs := s.driver.getStoreContexts()
	s.Len(ctxs, 1)
	s.Equal(converter.StorageDriverWorkflowInfo{
		Namespace:    s.config.Namespace,
		WorkflowID:   parentWFID + "/child",
		WorkflowType: "extStoreTargetWorkflow",
	}, ctxs[0].Target)
}

// extStoreTargetEventGroupParentWorkflow starts a child workflow in an event
// group with a large label and a small input.
func extStoreTargetEventGroupParentWorkflow(ctx workflow.Context) error {
	ctx = workflow.WithEventGroups(ctx, workflow.NewEventGroupWithOptions("child-start", workflow.EventGroupOptions{Label: oversized(1)}))
	childOpts := workflow.ChildWorkflowOptions{WorkflowID: workflow.GetInfo(ctx).WorkflowExecution.ID + "/child"}
	return workflow.ExecuteChildWorkflow(workflow.WithChildOptions(ctx, childOpts), extStoreTargetWorkflow, "small").Get(ctx, nil)
}

func (s *ExternalStorageTestSuite) TestTargetContext_StartChildWorkflowEventGroupLabel() {
	s.worker.RegisterWorkflow(extStoreTargetEventGroupParentWorkflow)
	s.worker.RegisterWorkflow(extStoreTargetWorkflow)
	s.NoError(s.worker.Start())

	ctx, cancel := context.WithTimeout(context.Background(), ctxTimeout)
	defer cancel()

	parentWFID := "ext-target-child-event-group-" + uuid.NewString()
	run, err := s.client.ExecuteWorkflow(ctx, s.startOpts(parentWFID), extStoreTargetEventGroupParentWorkflow)
	s.NoError(err)
	s.NoError(run.Get(ctx, nil))

	// The label is the only large payload, and it stays with the parent.
	ctxs := s.driver.getStoreContexts()
	s.Len(ctxs, 1)
	s.Equal(converter.StorageDriverWorkflowInfo{
		Namespace:    s.config.Namespace,
		WorkflowID:   parentWFID,
		RunID:        run.GetRunID(),
		WorkflowType: "extStoreTargetEventGroupParentWorkflow",
	}, ctxs[0].Target)
}

type recordingSelector struct {
	driver converter.StorageDriver
	mu     sync.Mutex
	ctxs   []converter.StorageDriverSelectContext
}

func (r *recordingSelector) SelectDriver(ctx converter.StorageDriverSelectContext, _ *commonpb.Payload) (converter.StorageDriver, error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.ctxs = append(r.ctxs, ctx)
	return r.driver, nil
}

func (r *recordingSelector) getAndReset() []converter.StorageDriverSelectContext {
	r.mu.Lock()
	defer r.mu.Unlock()
	out := r.ctxs
	r.ctxs = nil
	return out
}

func (s *ExternalStorageTestSuite) TestAmbientNamespace() {
	selector := &recordingSelector{driver: s.driver}
	var err error
	s.client.Close()
	s.client, err = s.newDefaultClient(func(options *client.Options) {
		options.WorkerHeartbeatInterval = -1
		options.ExternalStorage = converter.ExternalStorage{
			Drivers:              []converter.StorageDriver{s.driver},
			DriverSelector:       selector,
			PayloadSizeThreshold: extStoreThreshold,
		}
	})
	s.NoError(err)
	s.worker.Stop()
	s.worker = worker.New(s.client, s.taskQueueName, worker.Options{WorkflowPanicPolicy: worker.FailWorkflow})

	taskTokenCh := make(chan []byte, 1)
	s.worker.RegisterActivityWithOptions(func(ctx context.Context) error {
		taskTokenCh <- activity.GetInfo(ctx).TaskToken
		return activity.ErrResultPending
	}, activity.RegisterOptions{Name: "extStoreAsyncActivity"})
	s.worker.RegisterWorkflow(extStoreAsyncActivityWorkflow)
	s.worker.RegisterWorkflow(extStoreTargetWorkflow)
	s.NoError(s.worker.Start())

	ctx, cancel := context.WithTimeout(context.Background(), ctxTimeout)
	defer cancel()

	// [0] client start arg, [1] worker workflow result; both carry a target.
	run, err := s.client.ExecuteWorkflow(ctx, s.startOpts("ext-ambient-ns-"+uuid.NewString()), extStoreTargetWorkflow, oversized(72))
	s.NoError(err)
	s.NoError(run.Get(ctx, nil))
	storeCtxs := s.driver.getStoreContexts()
	selectCtxs := selector.getAndReset()
	s.Len(storeCtxs, 2)
	s.Len(selectCtxs, 2)
	for i := range storeCtxs {
		s.NotNil(storeCtxs[i].Target)
		s.Equal(s.config.Namespace, storeCtxs[i].Namespace)
		s.Equal(s.config.Namespace, selectCtxs[i].Namespace)
	}

	run, err = s.client.ExecuteWorkflow(ctx, s.startOpts("ext-ambient-ns-async-"+uuid.NewString()), extStoreAsyncActivityWorkflow)
	s.NoError(err)
	var taskToken []byte
	select {
	case taskToken = <-taskTokenCh:
	case <-ctx.Done():
		s.Fail("timed out waiting for activity task token")
	}

	// A heartbeat addressed only by task token has no target.
	s.driver.resetStoreContexts()
	selector.getAndReset()
	s.NoError(s.client.RecordActivityHeartbeat(ctx, taskToken, oversized(72)))
	storeCtxs = s.driver.getStoreContexts()
	selectCtxs = selector.getAndReset()
	s.Len(storeCtxs, 1)
	s.Len(selectCtxs, 1)
	s.Nil(storeCtxs[0].Target)
	s.Nil(selectCtxs[0].Target)
	s.Equal(s.config.Namespace, storeCtxs[0].Namespace)
	s.Equal(s.config.Namespace, selectCtxs[0].Namespace)

	// Neither does a completion addressed only by task token.
	s.driver.resetStoreContexts()
	s.NoError(s.client.CompleteActivity(ctx, taskToken, oversized(72), nil))
	storeCtxs = s.driver.getStoreContexts()
	selectCtxs = selector.getAndReset()
	s.Len(storeCtxs, 1)
	s.Len(selectCtxs, 1)
	s.Nil(storeCtxs[0].Target)
	s.Nil(selectCtxs[0].Target)
	s.Equal(s.config.Namespace, storeCtxs[0].Namespace)
	s.Equal(s.config.Namespace, selectCtxs[0].Namespace)
	s.NoError(run.Get(ctx, nil))
}
