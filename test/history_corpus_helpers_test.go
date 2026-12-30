package test_test

import (
	"bytes"
	"encoding/json"
	"os"
	"path/filepath"
	"reflect"
	"testing"

	"github.com/stretchr/testify/require"
	commonpb "go.temporal.io/api/common/v1"
	enumspb "go.temporal.io/api/enums/v1"
	historypb "go.temporal.io/api/history/v1"
	"go.temporal.io/api/workflowservice/v1"
	"go.temporal.io/sdk/activity"
	"go.temporal.io/sdk/interceptor"
	"go.temporal.io/sdk/worker"
	"go.temporal.io/sdk/workflow"
	"google.golang.org/protobuf/encoding/protojson"
	"google.golang.org/protobuf/proto"
)

type historyCorpusAliasRegistrations struct {
	worker.Worker
	aliases map[uintptr]string
}

func (*historyCorpusAliasRegistrations) RegisterActivity(interface{}) {}

func (r *historyCorpusAliasRegistrations) RegisterActivityWithOptions(f interface{}, options activity.RegisterOptions) {
	if reflect.TypeOf(f).Kind() == reflect.Func {
		r.aliases[reflect.ValueOf(f).Pointer()] = options.Name
	}
}

type historyCorpusCommandRecorder struct {
	interceptor.WorkflowOutboundInterceptorBase
	activityType string
	args         []interface{}
}

func (r *historyCorpusCommandRecorder) ExecuteLocalActivity(_ workflow.Context, activityType string, args ...interface{}) workflow.Future {
	r.activityType, r.args = activityType, args
	return nil
}

func (r *historyCorpusCommandRecorder) ExecuteActivity(_ workflow.Context, activityType string, args ...interface{}) workflow.Future {
	r.activityType, r.args = activityType, args
	return nil
}

func TestHistoryCorpusActivityAliasMatchesWorkerRegistration(t *testing.T) {
	registrations := &historyCorpusAliasRegistrations{aliases: map[uintptr]string{}}
	a := newActivities()
	a.register(registrations)
	registeredName := registrations.aliases[reflect.ValueOf(a.failNTimes).Pointer()]
	require.Equal(t, "FailNTimes", registeredName)

	next := &historyCorpusCommandRecorder{}
	adapter := &historyCorpusRegistrationAdapter{Aliases: map[string]string{}}
	a.register(adapter)
	out := &historyCorpusAliasOutbound{WorkflowOutboundInterceptorBase: interceptor.WorkflowOutboundInterceptorBase{Next: next}, Aliases: adapter.Aliases}
	input := &struct{ Value int }{42}
	out.ExecuteLocalActivity(nil, "failNTimes", input, 2)
	require.Equal(t, registeredName, next.activityType)
	require.Same(t, input, next.args[0])
	require.Equal(t, 2, next.args[1])

	out.ExecuteLocalActivity(nil, "otherLocalActivity", input)
	require.Equal(t, "otherLocalActivity", next.activityType)
	require.Same(t, input, next.args[0])
	out.ExecuteActivity(nil, "failNTimes", input)
	require.Equal(t, "failNTimes", next.activityType, "normal activities are not changed")
	require.Same(t, input, next.args[0])
	out.RemoteAliases = adapter.Aliases
	out.ExecuteActivity(nil, "failNTimes", input, 2)
	require.Equal(t, registeredName, next.activityType, "audited function-based remote registrations retain their original aliases")
	require.Same(t, input, next.args[0])
	require.Equal(t, 2, next.args[1])
	out.ExecuteActivity(nil, "otherActivity", input)
	require.Equal(t, "otherActivity", next.activityType)
}

func TestHistoryCorpusStarts(t *testing.T) {
	start := &workflowservice.StartWorkflowExecutionRequest{Namespace: "ns", WorkflowId: "wf"}
	response := &workflowservice.StartWorkflowExecutionResponse{RunId: "concrete"}
	require.Equal(t, []historyCorpusExecution{{"ns", "wf", "concrete", ""}}, historyCorpusStarts(start, response))
	require.Empty(t, historyCorpusStarts(start, &workflowservice.StartWorkflowExecutionResponse{}))
	require.Empty(t, historyCorpusStarts("not proto", response))
	require.Equal(t, []historyCorpusExecution{{"ns", "wf", "signal-run", ""}}, historyCorpusStarts(
		&workflowservice.SignalWithStartWorkflowExecutionRequest{Namespace: "ns", WorkflowId: "wf"},
		&workflowservice.SignalWithStartWorkflowExecutionResponse{RunId: "signal-run"}))
	require.Equal(t, []historyCorpusExecution{{"ns", "wf", "reset-run", ""}}, historyCorpusStarts(
		&workflowservice.ResetWorkflowExecutionRequest{Namespace: "ns", WorkflowExecution: &commonpb.WorkflowExecution{WorkflowId: "wf", RunId: "old"}},
		&workflowservice.ResetWorkflowExecutionResponse{RunId: "reset-run"}))
	require.Equal(t, []historyCorpusExecution{{"ns", "wf", "multi-run", ""}}, historyCorpusStarts(
		&workflowservice.ExecuteMultiOperationRequest{Namespace: "ns", Operations: []*workflowservice.ExecuteMultiOperationRequest_Operation{{
			Operation: &workflowservice.ExecuteMultiOperationRequest_Operation_StartWorkflow{StartWorkflow: &workflowservice.StartWorkflowExecutionRequest{WorkflowId: "wf"}},
		}}},
		&workflowservice.ExecuteMultiOperationResponse{Responses: []*workflowservice.ExecuteMultiOperationResponse_Response{{
			Response: &workflowservice.ExecuteMultiOperationResponse_Response_StartWorkflow{StartWorkflow: &workflowservice.StartWorkflowExecutionResponse{RunId: "multi-run"}},
		}}}))
}

func TestHistoryCorpusLinks(t *testing.T) {
	e := historyCorpusExecution{"ns", "parent", "first", "TestIntegrationSuite/TestParent/subtest"}
	h := &historypb.History{Events: []*historypb.HistoryEvent{
		{EventType: enumspb.EVENT_TYPE_WORKFLOW_EXECUTION_STARTED},
		{EventType: enumspb.EVENT_TYPE_CHILD_WORKFLOW_EXECUTION_STARTED, Attributes: &historypb.HistoryEvent_ChildWorkflowExecutionStartedEventAttributes{
			ChildWorkflowExecutionStartedEventAttributes: &historypb.ChildWorkflowExecutionStartedEventAttributes{
				WorkflowExecution: &commonpb.WorkflowExecution{WorkflowId: "child", RunId: "child-run"},
			},
		}},
		{EventType: enumspb.EVENT_TYPE_WORKFLOW_EXECUTION_CONTINUED_AS_NEW, Attributes: &historypb.HistoryEvent_WorkflowExecutionContinuedAsNewEventAttributes{
			WorkflowExecutionContinuedAsNewEventAttributes: &historypb.WorkflowExecutionContinuedAsNewEventAttributes{NewExecutionRunId: "next"},
		}},
	}}
	refs, completed, closed := historyCorpusLinks(e, h)
	require.Equal(t, []historyCorpusExecution{
		{"ns", "child", "child-run", e.TestID},
		{"ns", "parent", "next", e.TestID},
	}, refs)
	require.False(t, completed)
	require.True(t, closed)
	h.Events = append(h.Events, &historypb.HistoryEvent{EventType: enumspb.EVENT_TYPE_WORKFLOW_TASK_COMPLETED})
	_, completed, _ = historyCorpusLinks(e, h)
	require.True(t, completed)
}

func TestHistoryCorpusWritePreservesPayloads(t *testing.T) {
	payload := &commonpb.Payload{Metadata: map[string][]byte{"encoding": []byte("binary/plain")}, Data: []byte{0, 255, 1, 128}}
	h := &historypb.History{Events: []*historypb.HistoryEvent{{
		EventType: enumspb.EVENT_TYPE_WORKFLOW_EXECUTION_STARTED,
		Attributes: &historypb.HistoryEvent_WorkflowExecutionStartedEventAttributes{
			WorkflowExecutionStartedEventAttributes: &historypb.WorkflowExecutionStartedEventAttributes{
				Input: &commonpb.Payloads{Payloads: []*commonpb.Payload{payload}},
			},
		},
	}}}
	data, err := protojson.Marshal(h)
	require.NoError(t, err)
	dir := t.TempDir()
	c := historyCorpusCase{manifest: historyCorpusManifest{SDKVersion: "test", RunID: "one"}, history: data}
	require.NoError(t, historyCorpusWrite(dir, c))
	require.NoError(t, historyCorpusWrite(dir, c))
	paths, err := filepath.Glob(filepath.Join(dir, "test", "*", "history.json"))
	require.NoError(t, err)
	require.Len(t, paths, 1)
	got, err := os.ReadFile(paths[0])
	require.NoError(t, err)
	require.True(t, bytes.Equal(data, got))
	var decoded historypb.History
	require.NoError(t, protojson.Unmarshal(got, &decoded))
	require.True(t, proto.Equal(payload, decoded.Events[0].GetWorkflowExecutionStartedEventAttributes().Input.Payloads[0]))
	c.manifest.RunID = "two"
	require.NoError(t, historyCorpusWrite(dir, c))
	paths, err = filepath.Glob(filepath.Join(dir, "test", "*", "manifest.json"))
	require.NoError(t, err)
	require.Len(t, paths, 2, "fresh executions must not collapse before replay validation")
	b, err := os.ReadFile(paths[0])
	require.NoError(t, err)
	var manifest historyCorpusManifest
	require.NoError(t, json.Unmarshal(b, &manifest))
}
