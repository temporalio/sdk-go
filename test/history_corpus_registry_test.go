package test_test

import (
	"context"
	"os"
	"reflect"
	"runtime"
	"strings"
	"sync"
	"testing"

	"github.com/nexus-rpc/sdk-go/nexus"
	"go.temporal.io/sdk/activity"
	"go.temporal.io/sdk/client"
	"go.temporal.io/sdk/interceptor"
	"go.temporal.io/sdk/temporal"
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
	Replayer      worker.WorkflowReplayer
	Activities    []historyCorpusActivityRegistration
	Aliases       map[string]string
	NexusServices []*nexus.Service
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

func (r *historyCorpusRegistrationAdapter) RegisterNexusService(service *nexus.Service) {
	r.NexusServices = append(r.NexusServices, service)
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
const historyCorpusHeartbeatPluginsFactory = "go.temporal.io/sdk/test:newWorkerHeartbeatPluginsHistoryReplayer"
const historyCorpusWorkerCommandFactory = "go.temporal.io/sdk/test:newWorkerCommandHistoryReplayer"
const historyCorpusCancellationCauseFactory = "go.temporal.io/sdk/test:newCancellationCauseHistoryReplayer"
const historyCorpusTransferTypesFactory = "go.temporal.io/sdk/test:newTransferTypesHistoryReplayer"
const historyCorpusDynamicFactory = "go.temporal.io/sdk/test:newDynamicHistoryReplayer"
const historyCorpusBindingsFactory = "go.temporal.io/sdk/test:newBindingsHistoryReplayer"
const historyCorpusNexusRunFactory = "go.temporal.io/sdk/test:newNexusRunHistoryReplayer"
const historyCorpusStorageInlineFactory = "go.temporal.io/sdk/test:newStorageInlineHistoryReplayer"
const historyCorpusOriginalDeterminismFactory = "go.temporal.io/sdk/test:newOriginalDeterminismHistoryReplayer"
const historyCorpusLocalInterceptorFactory = "go.temporal.io/sdk/test:newLocalInterceptorHistoryReplayer"

var historyCorpusFactories = map[string]func() worker.WorkflowReplayer{
	historyCorpusIntegrationFactory:         newHistoryCorpusReplayer,
	historyCorpusHeartbeatFactory:           newWorkerHeartbeatHistoryReplayer,
	historyCorpusHeartbeatPluginsFactory:    newWorkerHeartbeatPluginsHistoryReplayer,
	historyCorpusWorkerCommandFactory:       newWorkerCommandHistoryReplayer,
	historyCorpusCancellationCauseFactory:   newCancellationCauseHistoryReplayer,
	historyCorpusTransferTypesFactory:       newTransferTypesHistoryReplayer,
	historyCorpusDynamicFactory:             newDynamicHistoryReplayer,
	historyCorpusBindingsFactory:            newBindingsHistoryReplayer,
	historyCorpusNexusRunFactory:            newNexusRunHistoryReplayer,
	historyCorpusStorageInlineFactory:       newStorageInlineHistoryReplayer,
	historyCorpusOriginalDeterminismFactory: newOriginalDeterminismHistoryReplayer,
	historyCorpusLocalInterceptorFactory:    newLocalInterceptorHistoryReplayer,
}

func newLocalInterceptorHistoryReplayer() worker.WorkflowReplayer {
	r, err := worker.NewWorkflowReplayerWithOptions(worker.WorkflowReplayerOptions{
		Interceptors: []interceptor.WorkerInterceptor{&localActivityInterceptor{}},
	})
	if err != nil {
		panic(err)
	}
	r.RegisterWorkflow((&Workflows{}).Basic)
	return r
}

func newOriginalDeterminismHistoryReplayer() worker.WorkflowReplayer {
	// Match the original generation tests' initial state, not their injected later query fault.
	forcedNonDeterminismCounter = 0
	shouldEmitCommand = true
	return newHistoryCorpusReplayer()
}

func newStorageInlineHistoryReplayer() worker.WorkflowReplayer {
	r := worker.NewWorkflowReplayer()
	r.RegisterWorkflow(extStoreSmallPayloadWorkflow)
	return r
}

func newNexusRunHistoryReplayer() worker.WorkflowReplayer {
	r := worker.NewWorkflowReplayer()
	r.RegisterWorkflow(waitForCancelWorkflow)
	return r
}

func observeNexusHistoryClient(t *testing.T, options *client.Options, getClient func() client.Client) {
	if os.Getenv("TEMPORAL_TEST_HISTORY_DIR") == "" {
		return
	}
	if _, declared := historyCorpusDeclarationFor(t); !declared {
		return
	}
	observer := newHistoryCorpusSuiteObserver(options, func() *testing.T { return t }, getClient)
	observer.begin(t)
	observer.activate(t)
	t.Cleanup(func() { observer.finish(t) })
}

func historyCorpusFactory(name string) (worker.WorkflowReplayer, bool) {
	if factory, ok := historyCorpusFactories[name]; ok {
		return factory(), true
	}
	return nil, false
}

func newWorkerHeartbeatPluginsHistoryReplayer() worker.WorkflowReplayer {
	var plugins []worker.Plugin
	for _, options := range []temporal.SimplePluginOptions{
		{Name: "test-client-plugin", Version: "1.0.0"},
		{Name: "test-worker-plugin", Version: "2.0.0"},
		{Name: "test-client-plugin"},
	} {
		plugin, err := temporal.NewSimplePlugin(options)
		if err != nil {
			panic(err)
		}
		plugins = append(plugins, plugin)
	}
	r, err := worker.NewWorkflowReplayerWithOptions(worker.WorkflowReplayerOptions{Plugins: plugins})
	if err != nil {
		panic(err)
	}
	r.RegisterWorkflow(simpleWorkflow)
	return r
}

func newWorkerCommandHistoryReplayer() worker.WorkflowReplayer {
	r := worker.NewWorkflowReplayer()
	r.RegisterWorkflow(workerCommandCancelActivityWorkflow)
	return r
}

func newCancellationCauseHistoryReplayer() worker.WorkflowReplayer {
	r := worker.NewWorkflowReplayer()
	r.RegisterWorkflow(cancellationCauseWorkflow)
	r.RegisterWorkflow(requestCancellationCauseWorkflow)
	r.RegisterWorkflow(forwardCancellationCauseWorkflow)
	r.RegisterWorkflow(cancellationCauseParentWorkflow)
	return r
}

func newTransferTypesHistoryReplayer() worker.WorkflowReplayer {
	r := worker.NewWorkflowReplayer()
	r.RegisterWorkflow(intTestTransferWorkflow)
	r.RegisterWorkflow(intTestTransferActivityWorkflow)
	return r
}

func newDynamicHistoryReplayer() worker.WorkflowReplayer {
	r := worker.NewWorkflowReplayer()
	r.RegisterDynamicWorkflow(DynamicWorkflow, workflow.DynamicRegisterOptions{})
	return r
}

func newBindingsHistoryReplayer() worker.WorkflowReplayer {
	r := worker.NewWorkflowReplayer()
	r.RegisterWorkflowWithOptions(&EmptyWorkflowDefinitionFactory{}, workflow.RegisterOptions{Name: "empty"})
	r.RegisterWorkflowWithOptions(&SingleActivityWorkflowDefinitionFactory{}, workflow.RegisterOptions{Name: "singleActivity"})
	r.RegisterWorkflow(ChildWorkflow)
	return r
}

func (ts *IntegrationTestSuite) observeHistoryClient(options *client.Options) {
	if os.Getenv("TEMPORAL_TEST_HISTORY_DIR") == "" {
		return
	}
	if _, declared := historyCorpusDeclarationFor(ts.T()); !declared {
		return
	}
	if ts.historyCorpus == nil {
		ts.T().Fatal("construct the owning declared integration client before attaching an alternate history client")
	}
	ts.historyCorpus.attach(ts.T(), options)
}

func (ts *WorkerHeartbeatTestSuite) observeHistoryClient(options *client.Options) {
	if os.Getenv("TEMPORAL_TEST_HISTORY_DIR") == "" {
		return
	}
	if _, declared := historyCorpusDeclarationFor(ts.T()); !declared {
		return
	}
	if ts.historyCorpus == nil {
		ts.T().Fatal("declare history export on the owning heartbeat fixture before constructing an alternate client")
	}
	ts.historyCorpus.attach(ts.T(), options)
}

func (o *historyCorpusSuiteObserver) attach(t *testing.T, options *client.Options) {
	if options.Namespace != o.options.Namespace || options.HostPort != o.options.HostPort {
		t.Fatal("history capture cannot attribute an alternate client across namespaces or server addresses")
	}
	o.mu.RLock()
	defer o.mu.RUnlock()
	if o.owner != t || o.active == nil {
		t.Fatal("alternate history client requires an active declared test owner")
	}
	options.ConnectionOptions.DialOptions = append(options.ConnectionOptions.DialOptions, grpc.WithChainUnaryInterceptor(o.intercept))
}

func newWorkerHeartbeatHistoryReplayer() worker.WorkflowReplayer {
	r := worker.NewWorkflowReplayer()
	r.RegisterWorkflow(workflowWithBlockingActivity)
	r.RegisterWorkflow(simpleWorkflow)
	r.RegisterWorkflow(workflowWithFailingActivity)
	r.RegisterWorkflow(failingWorkflow)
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
}

func (o *historyCorpusSuiteObserver) activate(t *testing.T) {
	o.mu.Lock()
	defer o.mu.Unlock()
	declaration, ok := historyCorpusDeclarationFor(t)
	if !ok {
		return
	}
	if o.owner != declaration.owner {
		t.Fatal("exportHistory must declare the owning suite test before starting workflows")
	}
	if o.active == nil {
		o.active = newHistoryCorpusBatch(o.owner, o.currentTest, o.getClient, &o.options, declaration.recipe)
		declaration.capturing.Store(true)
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
