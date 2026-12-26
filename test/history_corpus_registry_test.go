package test_test

import (
	"context"
	"os"
	"reflect"
	"runtime"
	"strings"
	"sync"
	"testing"

	"go.temporal.io/sdk/activity"
	"go.temporal.io/sdk/client"
	"go.temporal.io/sdk/worker"
	"go.temporal.io/sdk/workflow"
	"google.golang.org/grpc"
	"google.golang.org/protobuf/proto"
)

type historyCorpusActivityRegistration struct {
	Implementation interface{}
	Options        activity.RegisterOptions
}

// Embedding leaves unsupported operations fail-closed. Only registration methods
// used by the original fixture are represented, never worker execution.
type historyCorpusRegistrationAdapter struct {
	worker.Worker
	Replayer   worker.WorkflowReplayer
	Activities []historyCorpusActivityRegistration
	Aliases    map[string]string
}

func (r *historyCorpusRegistrationAdapter) RegisterWorkflow(f interface{}) {
	r.Replayer.RegisterWorkflow(f)
}

func (r *historyCorpusRegistrationAdapter) RegisterWorkflowWithOptions(f interface{}, options workflow.RegisterOptions) {
	r.Replayer.RegisterWorkflowWithOptions(f, options)
}

func (r *historyCorpusRegistrationAdapter) RegisterDynamicWorkflow(f interface{}, options workflow.DynamicRegisterOptions) {
	r.Replayer.RegisterDynamicWorkflow(f, options)
}

func (r *historyCorpusRegistrationAdapter) RegisterActivity(f interface{}) {
	r.RegisterActivityWithOptions(f, activity.RegisterOptions{})
}

func (r *historyCorpusRegistrationAdapter) RegisterActivityWithOptions(f interface{}, options activity.RegisterOptions) {
	r.Activities = append(r.Activities, historyCorpusActivityRegistration{f, options})
	if reflect.TypeOf(f).Kind() == reflect.Func && options.Name != "" {
		fullName := runtime.FuncForPC(reflect.ValueOf(f).Pointer()).Name()
		shortName := strings.TrimSuffix(fullName[strings.LastIndexByte(fullName, '.')+1:], "-fm")
		r.Aliases[shortName] = options.Name
	}
	// Struct Name is a registration prefix, not a function alias in the SDK.
	// The exact object/options remain recorded above; activities never execute.
}

const historyCorpusIntegrationFactory = "go.temporal.io/sdk/test:newHistoryCorpusReplayer"
const historyCorpusHeartbeatFactory = "go.temporal.io/sdk/test:newWorkerHeartbeatHistoryReplayer"

var historyCorpusSuiteTests = map[string]string{
	"TestWorkerHeartbeatSuite/TestWorkerHeartbeatBasic":                 historyCorpusHeartbeatFactory,
	"TestWorkerHeartbeatSuite/TestWorkerHeartbeatWithActivityInFlight":  historyCorpusHeartbeatFactory,
	"TestWorkerHeartbeatSuite/TestWorkerHeartbeatMultipleWorkers":       historyCorpusHeartbeatFactory,
	"TestWorkerHeartbeatSuite/TestWorkerHeartbeatFailureMetrics":        historyCorpusHeartbeatFactory,
	"TestWorkerHeartbeatSuite/TestWorkerHeartbeatWorkflowTaskProcessed": historyCorpusHeartbeatFactory,
}

func historyCorpusFactoryForTest(testID string) (string, bool) {
	parts := strings.Split(testID, "/")
	if len(parts) < 2 {
		return "", false
	}
	if parts[0] == "TestIntegrationSuite" && historyCorpusTests[parts[1]] {
		return historyCorpusIntegrationFactory, true
	}
	factory, ok := historyCorpusSuiteTests[strings.Join(parts[:2], "/")]
	return factory, ok
}

func historyCorpusFactory(name string) (worker.WorkflowReplayer, bool) {
	switch name {
	case historyCorpusIntegrationFactory:
		return newHistoryCorpusReplayer(), true
	case historyCorpusHeartbeatFactory:
		return newWorkerHeartbeatHistoryReplayer(), true
	}
	return nil, false
}

func newWorkerHeartbeatHistoryReplayer() worker.WorkflowReplayer {
	r := worker.NewWorkflowReplayer()
	r.RegisterWorkflow(workflowWithBlockingActivity)
	r.RegisterWorkflow(simpleWorkflow)
	r.RegisterWorkflow(workflowWithFailingActivity)
	return r
}

func historyCorpusObservedRequest(request interface{}) bool {
	message, ok := request.(proto.Message)
	if !ok {
		return false
	}
	switch string(message.ProtoReflect().Descriptor().Name()) {
	case "StartWorkflowExecutionRequest", "SignalWithStartWorkflowExecutionRequest",
		"ResetWorkflowExecutionRequest", "ExecuteMultiOperationRequest",
		"CreateScheduleRequest", "DescribeScheduleRequest", "DeleteScheduleRequest":
		return true
	}
	return false
}

type historyCorpusSuiteObserver struct {
	mu          sync.RWMutex
	options     client.Options
	currentTest func() *testing.T
	getClient   func() client.Client
	active      grpc.UnaryClientInterceptor
	owner       *testing.T
}

// Registration requires serial test scopes and all producing goroutines joined
// by their owner. testify's current T cannot identify detached/parallel producers.
func newHistoryCorpusSuiteObserver(options *client.Options, currentTest func() *testing.T, getClient func() client.Client) *historyCorpusSuiteObserver {
	if os.Getenv("TEMPORAL_TEST_HISTORY_DIR") == "" {
		return nil
	}
	o := &historyCorpusSuiteObserver{options: *options, currentTest: currentTest, getClient: getClient}
	options.ConnectionOptions.DialOptions = append(options.ConnectionOptions.DialOptions, grpc.WithChainUnaryInterceptor(o.intercept))
	return o
}

func (o *historyCorpusSuiteObserver) begin(t *testing.T) {
	if o == nil {
		return
	}
	o.mu.Lock()
	defer o.mu.Unlock()
	if o.owner != nil {
		t.Fatal("history observer still owns a previous test; overlapping suite execution is unsupported")
	}
	o.owner = t
	if factory, ok := historyCorpusFactoryForTest(t.Name()); ok {
		o.active = newHistoryCorpusBatch(t, o.currentTest, o.getClient, &o.options, factory)
	}
}

func (o *historyCorpusSuiteObserver) finish(t *testing.T) {
	if o == nil {
		return
	}
	o.mu.Lock()
	defer o.mu.Unlock()
	if o.owner != nil && o.owner != t {
		t.Fatal("history observer test ownership changed before staging")
	}
	stageHistoryCorpus(t)
	o.active, o.owner = nil, nil
}

func (o *historyCorpusSuiteObserver) intercept(ctx context.Context, method string, request, reply interface{}, connection *grpc.ClientConn, invoke grpc.UnaryInvoker, options ...grpc.CallOption) error {
	if !historyCorpusObservedRequest(request) {
		return invoke(ctx, method, request, reply, connection, options...)
	}
	o.mu.RLock()
	defer o.mu.RUnlock()
	active := o.active
	if active == nil {
		return invoke(ctx, method, request, reply, connection, options...)
	}
	return active(ctx, method, request, reply, connection, invoke, options...)
}
