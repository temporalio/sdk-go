package test_test

import (
	"context"
	"encoding/json"
	"os/exec"
	"reflect"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/stretchr/testify/require"
	"go.temporal.io/api/workflowservice/v1"
	"go.temporal.io/sdk/client"
	"go.temporal.io/sdk/converter"
	"go.temporal.io/sdk/worker"
	"go.temporal.io/sdk/workflow"
	"google.golang.org/grpc"
)

type historyCorpusWorkflowOptionsRecorder struct {
	worker.WorkflowReplayer
	implementation interface{}
	options        workflow.RegisterOptions
}

func (r *historyCorpusWorkflowOptionsRecorder) RegisterWorkflowWithOptions(f interface{}, options workflow.RegisterOptions) {
	r.implementation, r.options = f, options
}

func TestHistoryCorpusOriginalRegistrationAdapter(t *testing.T) {
	require.NotPanics(t, func() { newHistoryCorpusReplayer() })
	require.NotPanics(t, func() { newWorkerHeartbeatPluginsHistoryReplayer() })
	require.NotPanics(t, func() { newWorkerCommandHistoryReplayer() })
	require.NotPanics(t, func() { newCancellationCauseHistoryReplayer() })
	require.NotPanics(t, func() { newTransferTypesHistoryReplayer() })
	require.NotPanics(t, func() { newDynamicHistoryReplayer() })
	require.NotPanics(t, func() { newBindingsHistoryReplayer() })
	require.NotPanics(t, func() { newLegacyVersioningHistoryReplayer() })
	require.NotPanics(t, func() { newDeploymentBuildIDHistoryReplayer() })
	require.NotPanics(t, func() { newQueryBoundaryHistoryReplayer() })
	require.NotPanics(t, func() { newSerializationContextHistoryReplayer() })
	require.NotPanics(t, func() { newLocalInterceptorHistoryReplayer() })
	require.NotPanics(t, func() { newEventGroupCustomHistoryReplayer() })
	require.NotPanics(t, func() { newEventGroupCodecHistoryReplayer() })
	require.NotPanics(t, func() { newEventGroupInterceptorHistoryReplayer() })
	require.NotPanics(t, func() { newDynamicVersioningHistoryReplayer() })
	require.NotPanics(t, func() { newOpenTelemetryHistoryReplayer() })
	require.NotPanics(t, func() { newOpenTelemetryNoMessagesHistoryReplayer() })
	require.NotPanics(t, func() { newOpenTelemetryNoBaggageHistoryReplayer() })
	require.NotPanics(t, func() { newOpenTracingNoopHistoryReplayer() })
	require.NotPanics(t, func() { newStandaloneNexusHistoryReplayer() })
	recorder := &historyCorpusWorkflowOptionsRecorder{}
	adapter := &historyCorpusRegistrationAdapter{Replayer: recorder, Aliases: map[string]string{}}
	options := workflow.RegisterOptions{Name: "custom-workflow-alias", DisableAlreadyRegisteredCheck: true}
	adapter.RegisterWorkflowWithOptions(workflowWithBlockingActivity, options)
	require.Equal(t, options, recorder.options)
	require.Equal(t, reflect.ValueOf(workflowWithBlockingActivity).Pointer(), reflect.ValueOf(recorder.implementation).Pointer())

	activities := newActivities()
	activities.register(adapter)
	require.Equal(t, "FailNTimes", adapter.Aliases["failNTimes"])
	require.NotEmpty(t, adapter.Activities)
	require.NotContains(t, adapter.Aliases, "ToUpper", "struct prefixes must not be inferred as function aliases")
}

func TestHistoryCorpusSuiteObserverDisabled(t *testing.T) {
	t.Setenv("TEMPORAL_TEST_HISTORY_DIR", "")
	options := client.Options{}
	require.Nil(t, newHistoryCorpusSuiteObserver(&options, func() *testing.T { return t }, nil))
	require.Empty(t, options.ConnectionOptions.DialOptions)
	var observer *historyCorpusSuiteObserver
	observer.begin(t)
	observer.finish(t)
}

func TestHistoryCorpusSharedClientOptionsPreserveOriginalConfiguration(t *testing.T) {
	base := &ConfigAndClientSuiteBase{config: Config{Namespace: "original-namespace", ServiceAddr: "localhost:7233"}}
	var observer *historyCorpusSuiteObserver
	t.Setenv("TEMPORAL_TEST_HISTORY_DIR", "")
	base.configureHistoryCorpusSuite(func() *testing.T { return t }, &observer)
	require.Nil(t, base.historyCorpusClientOptions)
	require.Nil(t, observer)

	t.Setenv("TEMPORAL_TEST_HISTORY_DIR", t.TempDir())
	base.configureHistoryCorpusSuite(func() *testing.T { return t }, &observer)
	originalConverter := converter.NewCodecDataConverter(converter.GetDefaultDataConverter(), converter.NewZlibCodec(converter.ZlibCodecOptions{}))
	options := base.newDefaultClientOptions(func(options *client.Options) {
		options.Identity = "original-client"
		options.DataConverter = originalConverter
		options.ConnectionOptions.DialOptions = []grpc.DialOption{grpc.WithUserAgent("original-agent")}
	})
	require.NotNil(t, observer)
	require.Equal(t, "original-namespace", observer.options.Namespace)
	require.Equal(t, "original-client", observer.options.Identity)
	require.Same(t, originalConverter, observer.options.DataConverter)
	require.Same(t, originalConverter, options.DataConverter)
	require.Len(t, options.ConnectionOptions.DialOptions, 2, "retain original option and append observation")
	require.Nil(t, observer.owner, "namespace/bootstrap setup must not acquire a test owner")
}

func TestHistoryCorpusSelectionHasNoUnselectedCrossProduct(t *testing.T) {
	root := historyCorpusGit(t, "rev-parse", "--show-toplevel")
	command := exec.Command("go", "run", "./internal/cmd/history-inventory", "-declarations")
	command.Dir = root
	output, err := command.CombinedOutput()
	require.NoError(t, err, "%s", output)
	var declarations []struct{ ID string }
	require.NoError(t, json.Unmarshal(output, &declarations))
	require.NotEmpty(t, declarations)
	methods := map[string]bool{}
	selectedIDs := map[string]bool{}
	for _, declaration := range declarations {
		parts := strings.Split(declaration.ID, "/")
		require.True(t, len(parts) == 1 || len(parts) == 2, "unsupported declared test hierarchy: %s", declaration.ID)
		methods[parts[len(parts)-1]] = true
		selectedIDs[declaration.ID] = true
	}
	for runner, fixture := range map[string]interface{}{
		"TestIntegrationSuite":          &IntegrationTestSuite{},
		"TestWorkerHeartbeatSuite":      &WorkerHeartbeatTestSuite{},
		"TestDynamicWorkflowTestSuite":  &DynamicWorkflowTestSuite{},
		"TestAsyncBindingsTestSuite":    &AsyncBindingsTestSuite{},
		"TestExternalStorageSuite":      &ExternalStorageTestSuite{},
		"TestWorkflowRandomTestSuite":   &WorkflowRandomTestSuite{},
		"TestWorkflowReadOnlyTestSuite": &WorkflowReadOnlyTestSuite{},
		"TestWorkerTunerTestSuite":      &WorkerTunerTestSuite{},
		"TestWorkerVersioningTestSuite": &WorkerVersioningTestSuite{},
		"TestWorkerDeploymentTestSuite": &WorkerDeploymentTestSuite{},
	} {
		typ := reflect.TypeOf(fixture)
		for i := 0; i < typ.NumMethod(); i++ {
			name := typ.Method(i).Name
			if methods[name] {
				require.True(t, selectedIDs[runner+"/"+name], "combined -run expression would also execute unselected %s/%s", runner, name)
			}
		}
	}
}

func TestHistoryCorpusLocalDeclarationDisabled(t *testing.T) {
	t.Setenv("TEMPORAL_TEST_HISTORY_DIR", "")
	fixture := &IntegrationTestSuite{}
	fixture.SetT(t)
	fixture.exportHistory(historyCorpusHeartbeatFactory)
	_, declared := historyCorpusDeclarationFor(t)
	require.False(t, declared)
	options := client.Options{}
	fixture.configureHistoryCorpus(&options)
	require.Empty(t, options.ConnectionOptions.DialOptions)
}

func TestHistoryCorpusLocalDeclarationIdentityAndRecipe(t *testing.T) {
	t.Setenv("TEMPORAL_TEST_HISTORY_DIR", t.TempDir())
	fixture := &IntegrationTestSuite{}
	fixture.SetT(t)
	fixture.exportHistory(historyCorpusHeartbeatFactory)
	declaration, declared := historyCorpusDeclarationFor(t)
	require.True(t, declared)
	require.Same(t, t, declaration.owner)
	require.Equal(t, historyCorpusHeartbeatFactory, declaration.recipe)
	t.Run("nested-instance", func(child *testing.T) {
		inherited, ok := historyCorpusDeclarationFor(child)
		require.True(child, ok)
		require.Same(child, t, inherited.owner)
		require.Equal(child, historyCorpusHeartbeatFactory, inherited.recipe)
	})
}

func TestHistoryCorpusUndeclaredFixtureHasNoActiveCapture(t *testing.T) {
	t.Setenv("TEMPORAL_TEST_HISTORY_DIR", t.TempDir())
	fixture := &IntegrationTestSuite{}
	fixture.SetT(t)
	options := client.Options{}
	fixture.configureHistoryCorpus(&options)
	require.NotEmpty(t, options.ConnectionOptions.DialOptions, "fixture must install the dormant observer before a late declaration")
	require.Nil(t, fixture.historyCorpus.active, "undeclared test must not capture starts")
	fixture.stageHistoryCorpus()
}

func TestHistoryCorpusAlternateClientKeepsOriginalConfiguration(t *testing.T) {
	dataConverter := converter.GetDefaultDataConverter()
	options := client.Options{Namespace: "same-ns", HostPort: "localhost:7233", DataConverter: dataConverter}
	options.ConnectionOptions.DialOptions = []grpc.DialOption{grpc.WithAuthority("original-authority")}
	observer := &historyCorpusSuiteObserver{
		options: options, owner: t,
		active: func(context.Context, string, interface{}, interface{}, *grpc.ClientConn, grpc.UnaryInvoker, ...grpc.CallOption) error {
			return nil
		},
	}
	observer.attach(t, &options)
	require.Len(t, options.ConnectionOptions.DialOptions, 2, "append, never replace the original RPC observation options")
	require.Same(t, dataConverter, options.DataConverter)
	require.Equal(t, "same-ns", options.Namespace)
	require.Equal(t, "localhost:7233", options.HostPort)

	t.Setenv("TEMPORAL_TEST_HISTORY_DIR", "")
	fixture := &WorkerHeartbeatTestSuite{}
	fixture.SetT(t)
	fixture.observeHistoryClient(&options)
	require.Len(t, options.ConnectionOptions.DialOptions, 2, "disabled capture must not install an alternate-client observer")
	integration := &IntegrationTestSuite{}
	integration.SetT(t)
	integration.observeHistoryClient(&options)
	require.Len(t, options.ConnectionOptions.DialOptions, 2, "disabled integration capture must preserve alternate-client options")
}

func TestHistoryCorpusSuiteObserverDrainsBeforeStaging(t *testing.T) {
	entered, release, finished := make(chan struct{}), make(chan struct{}), make(chan struct{})
	var invoked atomic.Bool
	observer := &historyCorpusSuiteObserver{
		owner: t,
		active: func(ctx context.Context, method string, request, response interface{}, connection *grpc.ClientConn, invoke grpc.UnaryInvoker, options ...grpc.CallOption) error {
			close(entered)
			<-release
			invoked.Store(true)
			return nil
		},
	}
	historyCorpusStages.Store(t, func() { require.True(t, invoked.Load(), "in-flight start must finish before the batch is staged") })
	go func() {
		_ = observer.intercept(context.Background(), "", &workflowservice.StartWorkflowExecutionRequest{}, nil, nil, nil)
		close(finished)
	}()
	<-entered
	staged := make(chan struct{})
	go func() {
		observer.finish(t)
		close(staged)
	}()
	close(release)
	<-finished
	<-staged
	require.Nil(t, observer.active)
	require.Nil(t, observer.owner)
}
