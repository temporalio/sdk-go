package test_test

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"os"
	"os/exec"
	"path/filepath"
	"sort"
	"strings"
	"sync"
	"testing"
	"time"

	enumspb "go.temporal.io/api/enums/v1"
	historypb "go.temporal.io/api/history/v1"
	"go.temporal.io/api/workflowservice/v1"
	"go.temporal.io/sdk/client"
	"go.temporal.io/sdk/interceptor"
	ilog "go.temporal.io/sdk/internal/log"
	"go.temporal.io/sdk/temporal"
	"go.temporal.io/sdk/worker"
	"go.temporal.io/sdk/workflow"
	"google.golang.org/grpc"
	"google.golang.org/protobuf/encoding/protojson"
	"google.golang.org/protobuf/proto"
	"google.golang.org/protobuf/reflect/protoreflect"
)

// Explicit opt-ins avoid tests which swap implementations or require live fixture state.
var historyCorpusTests = map[string]bool{
	"TestBasic":                                              true,
	"TestActivityRetryOnError":                               true,
	"TestContinueAsNew":                                      true,
	"TestCancellation":                                       true,
	"TestSignalWorkflow":                                     true,
	"TestChildWFWithMemoAndSearchAttributes":                 true,
	"TestCancelTimer":                                        true,
	"TestCancelTimerAfterActivity":                           true,
	"TestWorkflowWithParallelLocalActivities":                true,
	"TestWorkflowWithLocalActivityRetries":                   true,
	"TestWorkflowWithParallelSideEffects":                    true,
	"TestWorkflowWithParallelMutableSideEffects":             true,
	"TestVersionLoopWorkflow":                                true,
	"TestActivityNotRegisteredRetry":                         true,
	"TestActivityRetryOnTimeoutStableError":                  true,
	"TestActivityRetryOptionsChange":                         true,
	"TestActivityRetryOnHBTimeout":                           true,
	"TestLongRunningActivityWithHB":                          true,
	"TestChildWFWithRetryPolicy_ShortLived":                  true,
	"TestChildWFRetryOnError":                                true,
	"TestChildWFRetryOnTimeout":                              true,
	"TestCancelActivity":                                     true,
	"TestCancelChildWorkflow":                                true,
	"TestCancelActivityImmediately":                          true,
	"TestCancelMultipleCommandsOverMultipleTasks":            true,
	"TestWorkflowWithLocalActivityCtxPropagation":            true,
	"TestContextPropagator":                                  true,
	"TestWorkflowTypedSearchAttributes":                      true,
	"TestSignalWithStartWorkflowTypedSearchAttributes":       true,
	"TestChildWorkflowTypedSearchAttributes":                 true,
	"TestUpdateInfo":                                         true,
	"TestUpdateValidatorRejected":                            true,
	"TestUpdateValidatorRejectedFirstWFT":                    true,
	"TestUpdateWorkflowCancelled":                            true,
	"TestWorkflowWithLocalActivityRetriesDefaultRetryPolicy": true,
	"TestWorkflowWithLocalActivityRetriesPartialPolicy":      true,
	"TestMutableSideEffects":                                 true,
	"TestStartDelay":                                         true,
	"TestStartDelaySignalWithStart":                          true,
	"TestFailurePropagation":                                 true,
	"TestPanicActivityWorkflow":                              true,
	"TestHeartbeatOnActivityFailure":                         true,
	"TestSDKNameAndVersionWritten":                           true,
	"TestContinueAsNewCarryOver":                             true,
	"TestContinueAsNewWithRetryPolicy":                       true,
	"TestContinueAsNewWithWithChildWF":                       true,
	"TestCascadingCancellation":                              true,
	"TestStackTraceQuery":                                    true,
	"TestConsistentQuery":                                    true,
	"TestWorkflowIDReuseRejectDuplicateNoChildWorkflow":      true,
	"TestWorkflowIDReuseRejectDuplicate":                     true,
	"TestWorkflowIDReuseAllowDuplicateFailedOnly1":           true,
	"TestWorkflowIDReuseAllowDuplicateFailedOnly2":           true,
	"TestWorkflowIDReuseAllowDuplicate":                      true,
	"TestWorkflowIDReuseIgnoreDuplicateWhileRunning":         true,
	"TestWorkflowIDConflictPolicy":                           true,
	"TestChildWFWithRetryPolicy_LongRunning":                 true,
	"TestChildWFWithRetryPolicy_LongRunningWithCustomRetry":  true,
	"TestChildWFWithParentClosePolicyTerminate":              true,
	"TestChildWFWithParentClosePolicyAbandon":                true,
	"TestWaitForCancelWithDisconnectedContext":               true,
	"TestBasicSession":                                       true,
	"TestAsyncActivityCompletion":                            true,
	"TestTooFewParams":                                       true,
	"TestActivityOnlyWorker":                                 true,
	"TestReturnCancelError":                                  true,
	"TestUpdateBasic":                                        true,
	"TestLongUpdateWaitOnCompleted":                          true,
	"TestUpdateWithNoHandlerRejected":                        true,
	"TestUpdateWithWrongHandleRejected":                      true,
	"TestWaitOnUpdate":                                       true,
	"TestUpdateHandlerRegisteredLate":                        true,
	"TestUpdateSDKFlag":                                      true,
	"TestUpdateOrdering":                                     true,
	"TestMultipleUpdateOrderingCancel":                       true,
	"TestMultipleUpdateOrdering":                             true,
	"TestUpdateAlwaysHandled":                                true,
	"TestUpdateRejected":                                     true,
	"TestUpdateRejectedDuplicated":                           true,
	"TestSpeculativeUpdate":                                  true,
	"TestUpdateSettingHandlerInGoroutine":                    true,
	"TestUpdateSettingHandlerInHandler":                      true,
	"TestUpdateWithStartWorkflow":                            true,
	"TestResetWorkflowExecution":                             true,
	"TestEventGroups_Commands":                               true,
	"TestEventGroups_LocalActivityBackoff":                   true,
	"TestEventGroups_LocalActivityCancel":                    true,
	"TestEventGroups_CancelInherits":                         true,
	"TestEventGroups_Child":                                  true,
	"TestEventGroups_External":                               true,
	"TestEventGroups_ScopeAndAggregation":                    true,
	"TestEventGroups_UpdateImplicit":                         true,
	"TestEventGroups_ContinueAsNew":                          true,
	"TestEventGroups_LabelPayload":                           true,
	"TestEventGroups_ScopeBaseline":                          true,
	"TestEventGroups_ScopeNesting":                           true,
	"TestEventGroups_ScopeReenter":                           true,
	"TestEventGroups_ScopeConcurrent":                        true,
	"TestEventGroups_Aggregation":                            true,
	"TestEventGroups_LabelIDs":                               true,
	"TestScheduleTrigger":                                    true,
	"TestScheduleBackfillCreate":                             true,
	"TestScheduleBackfill":                                   true,
}

func newHistoryCorpusReplayer() worker.WorkflowReplayer {
	r, err := worker.NewWorkflowReplayerWithOptions(worker.WorkflowReplayerOptions{
		Interceptors: []interceptor.WorkerInterceptor{&historyCorpusActivityAliases{}},
		ContextPropagators: []workflow.ContextPropagator{
			NewKeysPropagator([]string{testContextKey1}),
			NewKeysPropagator([]string{testContextKey2}),
		},
	})
	if err != nil {
		panic(err)
	}
	w := &Workflows{}
	for _, f := range []interface{}{
		w.Basic, w.ActivityRetryOnError, w.ContinueAsNew, w.SignalWorkflow,
		w.ChildWorkflowSuccess, w.childForMemoAndSearchAttr,
		w.CancelTimer, w.CancelTimerAfterActivity,
		w.WorkflowWithParallelLocalActivities, w.WorkflowWithLocalActivityRetries,
		w.WorkflowWithParallelSideEffects, w.WorkflowWithParallelMutableSideEffects,
		w.VersionLoopWorkflow,
		w.CallUnregisteredActivityRetry, w.RetryTimeoutStableErrorWorkflow,
		w.ActivityRetryOptionsChange, w.ActivityRetryOnHBTimeout, w.LongRunningActivityWithHB,
		w.ChildWorkflowWithRetryPolicy, w.childWithRetryPolicy, w.ChildWorkflowRetryOnError,
		w.ChildWorkflowRetryOnTimeout, w.child, w.sleep,
		w.CancelActivity, w.CancelChildWorkflow, w.CancelActivityImmediately,
		w.CancelMultipleCommandsOverMultipleTasks, w.WorkflowWithLocalActivityCtxPropagation,
		w.ContextPropagator, w.UpsertTypedSearchAttributesWorkflow,
		w.ChildWorkflowSuccessWithTypedSearchAttributes, w.GetTypedSearchAttributes,
		w.UpdateInfoWorkflow, w.UpdateWithValidatorWorkflow, w.UpdateCancelableWorkflow,
		w.WorkflowWithLocalActivityRetriesAndDefaultRetryPolicy,
		w.WorkflowWithLocalActivityRetriesAndPartialRetryPolicy,
		w.MutableSideEffect, w.WaitSignalReturnParam, w.CronWorkflow,
		w.PanickedActivity, w.ActivityHeartbeatWithRetry,
		w.ContinueAsNewWithOptions, w.ContinueAsNewWithRetryPolicy, w.ContinueAsNewWithChildWF,
		w.CascadingCancellation, w.timer, w.ConsistentQueryWorkflow, w.IDReusePolicy, w.IDConflictPolicy,
		w.ChildWorkflowWithCustomRetryPolicy, w.childWithCustomRetryPolicy,
		w.ChildWorkflowSuccessWithParentClosePolicyTerminate, w.ChildWorkflowSuccessWithParentClosePolicyAbandon,
		w.WaitForCancelWithDisconnectedContextWorkflow, w.BasicSession, w.ActivityCompletionUsingID,
		w.TooFewParams, w.ExecuteRemoteActivityToUpper, w.ReturnCancelError,
		w.UpdateBasicWorkflow, w.WaitOnUpdate, w.UpdateHandlerRegisteredLate, w.UpdateOrdering,
		w.UpdateSetHandlerOnly, w.UpdateRejectedWithOtherGoRoutine, w.WorkflowWithRejectableUpdate,
		w.WorkflowWithUpdate, w.UpdateSettingHandlerInGoroutine, w.UpdateSettingHandlerInHandler,
		w.UpdateEntityWorkflow,
		w.SimplestWorkflow,
		eventGroupsCommandsWorkflow, eventGroupsLocalActivityBackoffWorkflow, eventGroupsLocalActivityCancelWorkflow,
		eventGroupsCancelWorkflow, eventGroupsChildWorkflow, eventGroupChild, eventGroupSleepChild,
		eventGroupsExternalWorkflow, eventGroupsScopeWorkflow, eventGroupsUpdateWorkflow, eventGroupsCANWorkflow,
		eventGroupsLabelWorkflow, eventGroupsScopeBaselineWorkflow, eventGroupNoopChildWorkflow,
		eventGroupsScopeNestingWorkflow, eventGroupsScopeReenterWorkflow, eventGroupsScopeConcurrentWorkflow,
		eventGroupsAggregationWorkflow, eventGroupsLabelIDsWorkflow,
	} {
		r.RegisterWorkflow(f)
	}
	return r
}

type historyCorpusActivityAliases struct{ interceptor.InterceptorBase }

func (*historyCorpusActivityAliases) InterceptWorkflow(_ workflow.Context, next interceptor.WorkflowInboundInterceptor) interceptor.WorkflowInboundInterceptor {
	return &historyCorpusAliasInbound{interceptor.WorkflowInboundInterceptorBase{Next: next}}
}

type historyCorpusAliasInbound struct {
	interceptor.WorkflowInboundInterceptorBase
}

func (in *historyCorpusAliasInbound) Init(next interceptor.WorkflowOutboundInterceptor) error {
	return in.Next.Init(&historyCorpusAliasOutbound{interceptor.WorkflowOutboundInterceptorBase{Next: next}})
}

type historyCorpusAliasOutbound struct {
	interceptor.WorkflowOutboundInterceptorBase
}

func (out *historyCorpusAliasOutbound) ExecuteLocalActivity(ctx workflow.Context, activityType string, args ...interface{}) workflow.Future {
	// WorkflowReplayer cannot register activity aliases like Activities.register does.
	// Restore the same name resolution without executing or changing the activity/workflow.
	if activityType == "failNTimes" {
		activityType = "FailNTimes"
	}
	return out.Next.ExecuteLocalActivity(ctx, activityType, args...)
}

type historyCorpusManifest struct {
	SchemaVersion         int                           `json:"schema_version"`
	SDKVersion            string                        `json:"sdk_version"`
	SourceRevision        string                        `json:"source_revision"`
	ReplayFactoryRevision string                        `json:"replay_factory_revision"`
	TestID                string                        `json:"test_id"`
	ReplayFactory         string                        `json:"replay_factory"`
	Environment           string                        `json:"workflow_environment"`
	Namespace             string                        `json:"namespace"`
	WorkflowType          string                        `json:"workflow_type"`
	WorkflowID            string                        `json:"workflow_id"`
	RunID                 string                        `json:"run_id"`
	Closed                bool                          `json:"closed"`
	HistorySHA256         string                        `json:"history_sha256"`
	Schedule              *historyCorpusScheduleReceipt `json:"schedule,omitempty"`
}

type historyCorpusExecution struct {
	Namespace  string
	WorkflowID string
	RunID      string
	TestID     string
}

type historyCorpusCase struct {
	manifest historyCorpusManifest
	history  []byte
}

func historyCorpusGit(t *testing.T, args ...string) string {
	t.Helper()
	b, err := exec.Command("git", args...).CombinedOutput()
	if err != nil {
		t.Fatalf("history corpus git %v: %v: %s", args, err, b)
	}
	return strings.TrimSpace(string(b))
}

func (ts *IntegrationTestSuite) configureHistoryCorpus(options *client.Options) {
	dir := os.Getenv("TEMPORAL_TEST_HISTORY_DIR")
	if dir == "" || !historyCorpusTests[strings.TrimPrefix(ts.T().Name(), "TestIntegrationSuite/")] {
		return
	}
	t := ts.T()
	var source, factoryRevision, version string
	// Archive sampling has no Git checkout. Its driver supplies verified provenance.
	if value := os.Getenv("TEMPORAL_HISTORY_SOURCE_REVISION"); value != "" {
		source = value
		factoryRevision = os.Getenv("TEMPORAL_HISTORY_FACTORY_REVISION")
		version = os.Getenv("TEMPORAL_HISTORY_SDK_VERSION")
		if factoryRevision == "" || version == "" {
			t.Fatal("archive capture requires source, factory revision, and SDK version")
		}
		if strings.TrimPrefix(version, "v") != temporal.SDKVersion {
			t.Fatalf("producing SDK version mismatch: requested %s, compiled %s", version, temporal.SDKVersion)
		}
	} else {
		source = historyCorpusGit(t, "rev-parse", "HEAD")
		factoryRevision = source
		version = temporal.SDKVersion
		if status := historyCorpusGit(t, "status", "--porcelain", "--untracked-files=normal", "--", "."); status != "" {
			t.Fatalf("commit test sources and factories before history capture:\n%s", status)
		}
	}
	if options.HostPort != "" && !strings.HasPrefix(options.HostPort, "localhost:") && !strings.HasPrefix(options.HostPort, "127.0.0.1:") {
		t.Fatalf("history capture requires a local real Temporal server, got %q", options.HostPort)
	}
	var mu sync.Mutex
	var starts []historyCorpusExecution
	schedules := map[string]*historyCorpusSchedule{}
	options.ConnectionOptions.DialOptions = append(options.ConnectionOptions.DialOptions,
		grpc.WithChainUnaryInterceptor(func(ctx context.Context, method string, req, reply interface{}, cc *grpc.ClientConn, invoke grpc.UnaryInvoker, opts ...grpc.CallOption) error {
			testID := ts.T().Name()
			requested := time.Now()
			err := invoke(ctx, method, req, reply, cc, opts...)
			if err == nil {
				executions := historyCorpusStarts(req, reply)
				mu.Lock()
				for _, execution := range executions {
					execution.TestID = testID
					starts = append(starts, execution)
				}
				historyCorpusObserveSchedule(schedules, req, reply, testID, requested)
				mu.Unlock()
			}
			return err
		}))

	var staged []historyCorpusCase
	// Registered before client cleanups so failures there suppress publication too.
	t.Cleanup(func() {
		if t.Failed() || t.Skipped() {
			return
		}
		for _, c := range staged {
			if err := historyCorpusWrite(dir, c); err != nil {
				t.Errorf("publish history %s/%s: %v", c.manifest.WorkflowID, c.manifest.RunID, err)
			}
		}
		t.Logf("history corpus: retained %d histories for %s", len(staged), t.Name())
	})
	historyCorpusStages.Store(t, func() {
		if t.Failed() || t.Skipped() {
			return
		}
		mu.Lock()
		pending := append([]historyCorpusExecution(nil), starts...)
		mu.Unlock()
		seen := map[historyCorpusExecution]bool{}
		ctx, cancel := context.WithTimeout(context.Background(), 60*time.Second)
		defer cancel()
		mu.Lock()
		var scheduleCopies []historyCorpusSchedule
		for _, record := range schedules {
			copy := *record
			copy.Recent = append([]historyCorpusExecution(nil), record.Recent...)
			scheduleCopies = append(scheduleCopies, copy)
		}
		mu.Unlock()
		scheduleReceipts := map[historyCorpusExecution]*historyCorpusScheduleReceipt{}
		for _, record := range scheduleCopies {
			executions, receipt, err := historyCorpusScheduleExecutions(ctx, record, func(ctx context.Context, request *workflowservice.ListWorkflowExecutionsRequest) (*workflowservice.ListWorkflowExecutionsResponse, error) {
				return ts.client.WorkflowService().ListWorkflowExecutions(ctx, request)
			})
			if err != nil {
				t.Errorf("capture schedule for %s: %v", record.TestID, err)
				return
			}
			t.Logf("history corpus schedule %s: reconciled %d actions across %d pages (RecentActions %d)", record.ID, receipt.VisibilityCount, receipt.Pages, receipt.RecentCount)
			for _, execution := range executions {
				pending = append(pending, execution)
				scheduleReceipts[execution] = &receipt
			}
		}
		for len(pending) != 0 {
			e := pending[0]
			pending = pending[1:]
			if seen[e] {
				continue
			}
			seen[e] = true
			h := &historypb.History{}
			iter := ts.client.GetWorkflowHistory(ctx, e.WorkflowID, e.RunID, false, enumspb.HISTORY_EVENT_FILTER_TYPE_ALL_EVENT)
			for iter.HasNext() {
				event, err := iter.Next()
				if err != nil {
					t.Errorf("fetch history %s/%s: %v", e.WorkflowID, e.RunID, err)
					return
				}
				h.Events = append(h.Events, event)
			}
			refs, completed, closed := historyCorpusLinks(e, h)
			pending = append(pending, refs...)
			if !completed {
				t.Logf("history corpus: omit %s/%s: no completed workflow task", e.WorkflowID, e.RunID)
				continue
			}
			data, err := protojson.Marshal(h)
			if err != nil {
				t.Errorf("serialize history %s/%s: %v", e.WorkflowID, e.RunID, err)
				return
			}
			sum := sha256.Sum256(data)
			m := historyCorpusManifest{
				SchemaVersion: 1, SDKVersion: version, SourceRevision: source, ReplayFactoryRevision: factoryRevision,
				TestID: e.TestID, ReplayFactory: "go.temporal.io/sdk/test:newHistoryCorpusReplayer",
				Environment: "local", Namespace: e.Namespace, WorkflowID: e.WorkflowID, RunID: e.RunID,
				Closed: closed, WorkflowType: h.Events[0].GetWorkflowExecutionStartedEventAttributes().GetWorkflowType().GetName(),
				HistorySHA256: hex.EncodeToString(sum[:]),
				Schedule:      scheduleReceipts[e],
			}
			staged = append(staged, historyCorpusCase{m, data})
		}
	})
}

var historyCorpusStages sync.Map

func (ts *IntegrationTestSuite) stageHistoryCorpus() {
	if stage, ok := historyCorpusStages.LoadAndDelete(ts.T()); ok {
		stage.(func())()
	}
}

func historyCorpusString(m protoreflect.Message, name protoreflect.Name) string {
	f := m.Descriptor().Fields().ByName(name)
	if f != nil && f.Kind() == protoreflect.StringKind {
		return m.Get(f).String()
	}
	return ""
}

func historyCorpusStarts(req, reply interface{}) []historyCorpusExecution {
	request, ok := req.(proto.Message)
	if !ok {
		return nil
	}
	response, ok := reply.(proto.Message)
	if !ok {
		return nil
	}
	name := string(request.ProtoReflect().Descriptor().Name())
	switch name {
	case "ExecuteMultiOperationRequest":
		m, r := request.ProtoReflect(), response.ProtoReflect()
		operations := m.Descriptor().Fields().ByName("operations")
		responses := r.Descriptor().Fields().ByName("responses")
		if operations == nil || responses == nil {
			return nil
		}
		var starts []historyCorpusExecution
		for i := 0; i < m.Get(operations).List().Len() && i < r.Get(responses).List().Len(); i++ {
			op, result := m.Get(operations).List().Get(i).Message(), r.Get(responses).List().Get(i).Message()
			start, reply := op.Descriptor().Fields().ByName("start_workflow"), result.Descriptor().Fields().ByName("start_workflow")
			if start != nil && reply != nil && op.Has(start) && result.Has(reply) {
				for _, execution := range historyCorpusStarts(op.Get(start).Message().Interface(), result.Get(reply).Message().Interface()) {
					if execution.Namespace == "" {
						execution.Namespace = historyCorpusString(m, "namespace")
					}
					starts = append(starts, execution)
				}
			}
		}
		return starts
	case "StartWorkflowExecutionRequest", "SignalWithStartWorkflowExecutionRequest", "ResetWorkflowExecutionRequest":
		m := request.ProtoReflect()
		id := historyCorpusString(m, "workflow_id")
		if name == "ResetWorkflowExecutionRequest" {
			id = historyCorpusString(m.Get(m.Descriptor().Fields().ByName("workflow_execution")).Message(), "workflow_id")
		}
		run := historyCorpusString(response.ProtoReflect(), "run_id")
		if id != "" && run != "" {
			return []historyCorpusExecution{{historyCorpusString(m, "namespace"), id, run, ""}}
		}
	}
	return nil
}

func historyCorpusLinks(e historyCorpusExecution, h *historypb.History) (refs []historyCorpusExecution, completed, closed bool) {
	for _, event := range h.Events {
		if event.GetEventType() == enumspb.EVENT_TYPE_WORKFLOW_TASK_COMPLETED {
			completed = true
		}
		if child := event.GetChildWorkflowExecutionStartedEventAttributes(); child != nil {
			refs = append(refs, historyCorpusExecution{e.Namespace, child.WorkflowExecution.WorkflowId, child.WorkflowExecution.RunId, e.TestID})
		}
		if a := event.GetWorkflowExecutionCompletedEventAttributes(); a != nil {
			closed = true
			if a.NewExecutionRunId != "" {
				refs = append(refs, historyCorpusExecution{e.Namespace, e.WorkflowID, a.NewExecutionRunId, e.TestID})
			}
		}
		if a := event.GetWorkflowExecutionFailedEventAttributes(); a != nil {
			closed = true
			if a.NewExecutionRunId != "" {
				refs = append(refs, historyCorpusExecution{e.Namespace, e.WorkflowID, a.NewExecutionRunId, e.TestID})
			}
		}
		if a := event.GetWorkflowExecutionTimedOutEventAttributes(); a != nil {
			closed = true
			if a.NewExecutionRunId != "" {
				refs = append(refs, historyCorpusExecution{e.Namespace, e.WorkflowID, a.NewExecutionRunId, e.TestID})
			}
		}
		if a := event.GetWorkflowExecutionContinuedAsNewEventAttributes(); a != nil {
			closed = true
			refs = append(refs, historyCorpusExecution{e.Namespace, e.WorkflowID, a.NewExecutionRunId, e.TestID})
		}
		if event.GetWorkflowExecutionCanceledEventAttributes() != nil || event.GetWorkflowExecutionTerminatedEventAttributes() != nil {
			closed = true
		}
	}
	return
}

func historyCorpusWrite(dir string, c historyCorpusCase) error {
	manifest, err := json.MarshalIndent(c.manifest, "", "  ")
	if err != nil {
		return err
	}
	key := sha256.Sum256(append(manifest, c.history...))
	parent := filepath.Join(dir, c.manifest.SDKVersion)
	if err := os.MkdirAll(parent, 0755); err != nil {
		return err
	}
	temp, err := os.MkdirTemp(parent, ".staging-")
	if err != nil {
		return err
	}
	defer func() { _ = os.RemoveAll(temp) }()
	if err := os.WriteFile(filepath.Join(temp, "manifest.json"), manifest, 0644); err != nil {
		return err
	}
	if err := os.WriteFile(filepath.Join(temp, "history.json"), c.history, 0644); err != nil {
		return err
	}
	dest := filepath.Join(parent, hex.EncodeToString(key[:]))
	if existing, err := os.ReadFile(filepath.Join(dest, "manifest.json")); err == nil && string(existing) == string(manifest) {
		return nil
	}
	return os.Rename(temp, dest)
}

func TestHistoryCorpusReplay(t *testing.T) {
	dir := os.Getenv("TEMPORAL_REPLAY_HISTORY_DIR")
	if dir == "" {
		t.Skip("set TEMPORAL_REPLAY_HISTORY_DIR to replay staged histories")
	}
	t.Logf("replay SDK version: %s", temporal.SDKVersion)
	if expected := os.Getenv("TEMPORAL_HISTORY_REPLAY_SDK_VERSION"); expected != "" && strings.TrimPrefix(expected, "v") != temporal.SDKVersion {
		t.Fatalf("replay SDK mismatch: requested %s, compiled %s", expected, temporal.SDKVersion)
	}
	var manifests []string
	err := filepath.WalkDir(dir, func(path string, entry os.DirEntry, err error) error {
		if err == nil && entry.Name() == "manifest.json" {
			manifests = append(manifests, path)
		}
		return err
	})
	if err != nil {
		t.Fatal(err)
	}
	sort.Strings(manifests)
	if len(manifests) == 0 {
		t.Fatal("no corpus manifests found")
	}
	for _, path := range manifests {
		t.Run(filepath.Base(filepath.Dir(path)), func(t *testing.T) {
			b, err := os.ReadFile(path)
			if err != nil {
				t.Fatal(err)
			}
			var m historyCorpusManifest
			if err := json.Unmarshal(b, &m); err != nil {
				t.Fatal(err)
			}
			source := os.Getenv("TEMPORAL_HISTORY_SOURCE_REVISION")
			if source == "" {
				source = historyCorpusGit(t, "rev-parse", "HEAD")
			}
			factory := os.Getenv("TEMPORAL_HISTORY_FACTORY_REVISION")
			if factory == "" {
				factory = source
			}
			if m.SchemaVersion != 1 || m.Environment != "local" || m.ReplayFactory != "go.temporal.io/sdk/test:newHistoryCorpusReplayer" || m.SourceRevision != source || m.ReplayFactoryRevision != factory {
				t.Fatalf("unsupported case or wrong committed sources: %+v; compiled source revision %s", m, source)
			}
			data, err := os.ReadFile(filepath.Join(filepath.Dir(path), "history.json"))
			if err != nil {
				t.Fatal(err)
			}
			sum := sha256.Sum256(data)
			if hex.EncodeToString(sum[:]) != m.HistorySHA256 {
				t.Fatal("history checksum mismatch")
			}
			h := &historypb.History{}
			if err := protojson.Unmarshal(data, h); err != nil {
				t.Fatal(err)
			}
			_, completed, _ := historyCorpusLinks(historyCorpusExecution{}, h)
			if !completed {
				t.Skip("no completed workflow task")
			}
			if err := newHistoryCorpusReplayer().ReplayWorkflowHistoryWithOptions(ilog.NewDefaultLogger(), h, worker.ReplayWorkflowHistoryOptions{
				OriginalExecution: workflow.Execution{ID: m.WorkflowID, RunID: m.RunID},
			}); err != nil {
				t.Fatalf("%s %s/%s: %v", m.TestID, m.WorkflowID, m.RunID, err)
			}
		})
	}
}
