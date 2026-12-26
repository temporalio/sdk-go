package test_test

import (
	"context"
	"reflect"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/stretchr/testify/require"
	"go.temporal.io/api/workflowservice/v1"
	"go.temporal.io/sdk/client"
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

func TestHistoryCorpusSelectionHasNoUnselectedCrossProduct(t *testing.T) {
	methods := map[string]bool{}
	for name, selected := range historyCorpusTests {
		if selected {
			methods[name] = true
		}
	}
	for path := range historyCorpusSuiteTests {
		parts := strings.Split(path, "/")
		methods[parts[1]] = true
	}
	for runner, fixture := range map[string]interface{}{
		"TestIntegrationSuite":     &IntegrationTestSuite{},
		"TestWorkerHeartbeatSuite": &WorkerHeartbeatTestSuite{},
	} {
		typ := reflect.TypeOf(fixture)
		for i := 0; i < typ.NumMethod(); i++ {
			name := typ.Method(i).Name
			if methods[name] {
				_, selected := historyCorpusFactoryForTest(runner + "/" + name)
				require.True(t, selected, "combined -run expression would also execute unselected %s/%s", runner, name)
			}
		}
	}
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
