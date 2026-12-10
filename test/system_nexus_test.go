package test_test

import (
	"context"
	"errors"
	"os"
	"sync/atomic"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/stretchr/testify/require"
	"github.com/stretchr/testify/suite"
	"go.opentelemetry.io/otel/sdk/trace"
	"go.opentelemetry.io/otel/sdk/trace/tracetest"
	enumspb "go.temporal.io/api/enums/v1"
	historypb "go.temporal.io/api/history/v1"
	"go.temporal.io/api/serviceerror"
	"go.temporal.io/api/workflowservice/v1"
	"go.temporal.io/sdk/client"
	"go.temporal.io/sdk/contrib/opentelemetry"
	"go.temporal.io/sdk/converter"
	"go.temporal.io/sdk/interceptor"
	"go.temporal.io/sdk/temporal"
	"go.temporal.io/sdk/worker"
	"go.temporal.io/sdk/workflow"
	"google.golang.org/protobuf/proto"
)

// -----------------------------------------------------------------------------
// TEST SUITE AND HELPERS
// -----------------------------------------------------------------------------

type SystemNexusTestSuite struct {
	*require.Assertions
	suite.Suite
	ConfigAndClientSuiteBase
	worker      worker.Worker
	interceptor *systemNexusTestInterceptor
	// workflowIDs is a list of workflow IDs created during the test.
	// We store them so we can terminate the workflows in TearDownTest.
	workflowIDs []string
	// uuid is a unique ID for each test.
	uuid string
}

func TestSystemNexusSuite(t *testing.T) {
	suite.Run(t, new(SystemNexusTestSuite))
}

func (ts *SystemNexusTestSuite) SetupSuite() {
	ts.Assertions = require.New(ts.T())
	skipOnCloud(ts.T(), cloudRequiresProvisioning, "system Nexus signal-with-start is not enabled in Cloud test namespaces")
	if os.Getenv("DISABLE_SYSTEM_NEXUS_TESTS") != "" {
		ts.T().Skip("server does not support system Nexus signal-with-start")
	}
	ts.initConfig()
	ts.NoError(ts.InitClient(func(options *client.Options) {
		options.DataConverter = converter.NewCodecDataConverter(
			converter.GetDefaultDataConverter(), &intTestSigningCodec{},
		)
	}))
	ts.NoError(ts.InitNamespace())
}

func (ts *SystemNexusTestSuite) SetupTest() {
	ts.Assertions = require.New(ts.T())
	ts.workflowIDs = nil
	ts.uuid = uuid.NewString()
	worker.SetStickyWorkflowCacheSize(ts.config.maxWorkflowCacheSize)
	ts.taskQueueName = taskQueuePrefix + "-" + ts.T().Name()
	ts.interceptor = &systemNexusTestInterceptor{}
	ts.worker = worker.New(ts.client, ts.taskQueueName, worker.Options{
		WorkflowPanicPolicy: worker.FailWorkflow,
		Interceptors:        []interceptor.WorkerInterceptor{ts.interceptor},
	})
	ts.worker.RegisterWorkflow(SignalAndStartRepeatedly)
	ts.worker.RegisterWorkflow(SignalAndStartOnce)
	ts.worker.RegisterWorkflow(SignalAndStartWithLotsOfOptions)
	ts.worker.RegisterWorkflow(SignalAndStartWithCron)
	ts.worker.RegisterWorkflow(SignalAndStartWithEncodingFailure)
	ts.worker.RegisterWorkflow(ReceiveSignalRepeatedly)
	ts.NoError(ts.worker.Start())
}

func (ts *SystemNexusTestSuite) workflowID(role string) string {
	id := ts.T().Name() + "-" + role + "-" + ts.uuid
	ts.workflowIDs = append(ts.workflowIDs, id)
	return id
}

func (ts *SystemNexusTestSuite) TearDownTest() {
	ctx, cancel := context.WithTimeout(context.WithoutCancel(ts.T().Context()), ctxTimeout)
	defer cancel()
	for _, id := range ts.workflowIDs {
		err := ts.client.TerminateWorkflow(ctx, id, "", "test cleanup")
		var notFound *serviceerror.NotFound
		if err != nil && !errors.As(err, &notFound) {
			ts.T().Errorf("terminate workflow %q during test cleanup: %v", id, err)
		}
	}
	if ts.worker != nil {
		ts.worker.Stop()
		ts.worker = nil
	}
}

func (ts *SystemNexusTestSuite) TearDownSuite() {
	if ts.client != nil {
		ts.client.Close()
		ts.client = nil
	}
}

// signalWithStartRequestFromHistory gets the request from history, assuming
// the caller scheduled exactly one signal-with-start operation.
func (ts *SystemNexusTestSuite) signalWithStartRequestFromHistory(
	ctx context.Context, callerID string,
) *workflowservice.SignalWithStartWorkflowExecutionRequest {
	history := ts.client.GetWorkflowHistory(ctx, callerID, "", false, enumspb.HISTORY_EVENT_FILTER_TYPE_ALL_EVENT)
	var request *workflowservice.SignalWithStartWorkflowExecutionRequest
	for history.HasNext() {
		event, err := history.Next()
		ts.NoError(err)
		if scheduled := event.GetNexusOperationScheduledEventAttributes(); scheduled != nil {
			ts.Nil(request, "caller must schedule only one signal-with-start operation")
			request = &workflowservice.SignalWithStartWorkflowExecutionRequest{}
			ts.NoError(proto.Unmarshal(scheduled.GetInput().GetData(), request))
		}
	}
	ts.NotNil(request, "caller must schedule a signal-with-start operation")
	return request
}

// assertNoScheduledNexusOperation checks that no system nexus operation was
// scheduled in the caller's history.
func (ts *SystemNexusTestSuite) assertNoScheduledNexusOperation(
	ctx context.Context,
	callerID string,
) {
	assertions := ts.Require()
	history := ts.client.GetWorkflowHistory(
		ctx, callerID, "", false, enumspb.HISTORY_EVENT_FILTER_TYPE_ALL_EVENT)
	for history.HasNext() {
		event, err := history.Next()
		assertions.NoError(err)
		assertions.Nil(event.GetNexusOperationScheduledEventAttributes())
	}
}

// systemNexusTestInterceptor records:
// 1. the signal name received by the callee's inbound interceptor and
// 2. the number of Nexus calls made by the callee's outbound interceptor.
// This allows us to verify that system Nexus signal-with-start bypasses the
// ordinary Nexus interceptor.
type systemNexusTestInterceptor struct {
	interceptor.WorkerInterceptorBase
	signalName         atomic.Value
	ordinaryNexusCalls atomic.Int64
	systemNexusCalls   atomic.Int64
}

func (i *systemNexusTestInterceptor) InterceptWorkflow(
	_ workflow.Context, next interceptor.WorkflowInboundInterceptor,
) interceptor.WorkflowInboundInterceptor {
	return &systemNexusTestWorkflowInbound{
		WorkflowInboundInterceptorBase: interceptor.WorkflowInboundInterceptorBase{Next: next},
		recorder:                       i,
	}
}

type systemNexusTestWorkflowInbound struct {
	interceptor.WorkflowInboundInterceptorBase
	recorder *systemNexusTestInterceptor
}

func (i *systemNexusTestWorkflowInbound) Init(
	outbound interceptor.WorkflowOutboundInterceptor,
) error {
	return i.Next.Init(&systemNexusTestWorkflowOutbound{
		WorkflowOutboundInterceptorBase: interceptor.WorkflowOutboundInterceptorBase{Next: outbound},
		recorder:                        i.recorder,
	})
}

func (i *systemNexusTestWorkflowInbound) HandleSignal(
	ctx workflow.Context,
	input *interceptor.HandleSignalInput,
) error {
	i.recorder.signalName.Store(input.SignalName)
	return i.Next.HandleSignal(ctx, input)
}

type systemNexusTestWorkflowOutbound struct {
	interceptor.WorkflowOutboundInterceptorBase
	recorder *systemNexusTestInterceptor
}

func (i *systemNexusTestWorkflowOutbound) ExecuteNexusOperation(
	ctx workflow.Context, input interceptor.ExecuteNexusOperationInput,
) workflow.NexusOperationFuture {
	i.recorder.ordinaryNexusCalls.Add(1)
	return i.Next.ExecuteNexusOperation(ctx, input)
}

func (i *systemNexusTestWorkflowOutbound) SignalWithStartWorkflow(
	ctx workflow.Context,
	options workflow.SignalWithStartWorkflowOptions,
	id string,
	signal string,
	signalArg any,
	workflowType string,
	args ...any,
) workflow.Future {
	if !workflow.IsReplaying(ctx) {
		i.recorder.systemNexusCalls.Add(1)
	}
	if options.Priority == nil {
		options.Priority = &temporal.Priority{PriorityKey: 2}
	}
	payload, err := converter.GetDefaultDataConverter().ToPayload("from interceptor")
	if err != nil {
		panic(err)
	}
	interceptor.WorkflowHeader(ctx)["interceptor-header"] = payload
	return i.Next.SignalWithStartWorkflow(ctx, options, id, signal, signalArg, workflowType, args...)
}

// -----------------------------------------------------------------------------
// WORKFLOWS
// -----------------------------------------------------------------------------

func SignalAndStartRepeatedly(
	ctx workflow.Context,
	calleeID string,
	count int,
) ([]workflow.Execution, error) {
	var responses []workflow.Execution
	for i := range count {
		var response workflow.Execution
		err := workflow.SignalWithStartWorkflow(ctx, workflow.SignalWithStartWorkflowOptions{
			WorkflowExecutionTimeout: 20 * time.Second,
		}, calleeID, "signal", i, ReceiveSignalRepeatedly, count).Get(ctx, &response)
		if err != nil {
			return nil, err
		}
		responses = append(responses, response)
	}
	return responses, nil
}

func SignalAndStartOnce(ctx workflow.Context, calleeID string) (string, error) {
	var response workflow.Execution
	err := workflow.SignalWithStartWorkflow(ctx, workflow.SignalWithStartWorkflowOptions{
		WorkflowExecutionTimeout: 20 * time.Second,
	}, calleeID, "signal", 0, ReceiveSignalRepeatedly, 1).Get(ctx, &response)
	if err != nil {
		return "", err
	}
	return response.RunID, nil
}

func SignalAndStartWithEncodingFailure(ctx workflow.Context, calleeID, field string) error {
	options := workflow.SignalWithStartWorkflowOptions{
		WorkflowExecutionTimeout: 20 * time.Second,
	}
	var signalArg any = 0
	var workflowArg any = 1
	switch field {
	case "signal":
		signalArg = func() {}
	case "workflow":
		workflowArg = func() {}
	case "memo":
		options.Memo = map[string]any{"memo": func() {}}
	default:
		return errors.New("unknown encoding failure field: " + field)
	}
	return workflow.SignalWithStartWorkflow(
		ctx, options, calleeID, "signal", signalArg, ReceiveSignalRepeatedly, workflowArg,
	).Get(ctx, nil)
}

type LotsOfOptions struct {
	ID                       string
	TaskQueue                string
	WorkflowExecutionTimeout time.Duration
	WorkflowRunTimeout       time.Duration
	WorkflowTaskTimeout      time.Duration
	WorkflowIDReusePolicy    enumspb.WorkflowIdReusePolicy
	WorkflowIDConflictPolicy enumspb.WorkflowIdConflictPolicy
	RetryPolicy              *temporal.RetryPolicy
	Memo                     map[string]any
	KeywordSearchField       string
	KeywordSearchAttribute   string
	Priority                 *temporal.Priority
	// Use a concrete override type so it round-trips through workflow arguments.
	VersioningOverride client.AutoUpgradeVersioningOverride
	StartDelay         time.Duration
	StaticSummary      string
	StaticDetails      string
}

func SignalAndStartWithLotsOfOptions(ctx workflow.Context, options LotsOfOptions) (string, error) {
	var response workflow.Execution
	err := workflow.SignalWithStartWorkflow(ctx, workflow.SignalWithStartWorkflowOptions{
		TaskQueue:                options.TaskQueue,
		WorkflowExecutionTimeout: options.WorkflowExecutionTimeout,
		WorkflowRunTimeout:       options.WorkflowRunTimeout,
		WorkflowTaskTimeout:      options.WorkflowTaskTimeout,
		WorkflowIDReusePolicy:    options.WorkflowIDReusePolicy,
		WorkflowIDConflictPolicy: options.WorkflowIDConflictPolicy,
		RetryPolicy:              options.RetryPolicy,
		Memo:                     options.Memo,
		TypedSearchAttributes: temporal.NewSearchAttributes(
			temporal.NewSearchAttributeKeyKeyword(options.KeywordSearchField).
				ValueSet(options.KeywordSearchAttribute),
		),
		Priority:           options.Priority,
		VersioningOverride: &options.VersioningOverride,
		StartDelay:         options.StartDelay,
		StaticSummary:      options.StaticSummary,
		StaticDetails:      options.StaticDetails,
	}, options.ID, "signal", 0, ReceiveSignalRepeatedly, 1).Get(ctx, &response)
	if err != nil {
		return "", err
	}
	return response.RunID, nil
}

func SignalAndStartWithCron(
	ctx workflow.Context, calleeID string,
) (string, error) {
	var response workflow.Execution
	err := workflow.SignalWithStartWorkflow(ctx, workflow.SignalWithStartWorkflowOptions{
		WorkflowExecutionTimeout: 20 * time.Second,
		CronSchedule:             "@every 1s",
	}, calleeID, "signal", 0, ReceiveSignalRepeatedly, 1).Get(ctx, &response)
	if err != nil {
		return "", err
	}
	return response.RunID, nil
}

func ReceiveSignalRepeatedly(ctx workflow.Context, count int) ([]int, error) {
	var signals []int
	ch := workflow.GetSignalChannel(ctx, "signal")
	for range count {
		var signal int
		if !ch.Receive(ctx, &signal) {
			return nil, ctx.Err()
		}
		signals = append(signals, signal)
	}
	return signals, nil
}

// -----------------------------------------------------------------------------
// TESTS
// -----------------------------------------------------------------------------

// TestWorkflowSignalWithStart executes [SignalAndStartRepeatedly], which uses
// signal-with-start to signal [ReceiveSignalRepeatedly] several times.
// We expect the signalled workflow to start automatically and return
// the signals back to us.
func (ts *SystemNexusTestSuite) TestWorkflowSignalWithStart() {
	ctx, cancel := context.WithTimeout(ts.T().Context(), 30*time.Second)
	defer cancel()

	callerID := ts.workflowID("caller")
	calleeID := ts.workflowID("callee")
	numCalls := 5

	// The responses from each call are written into the responses array.
	var responses []workflow.Execution
	ts.NoError(ts.executeWorkflowWithOptions(executeWorkflowOptions{
		ID:       callerID,
		Workflow: SignalAndStartRepeatedly,
		Args:     []any{calleeID, numCalls},
		Result:   &responses,
	}))

	ts.Len(responses, numCalls)
	ts.NotEmpty(responses[0].RunID)
	for _, response := range responses {
		ts.Equal(calleeID, response.ID)
		ts.Equal(responses[0].RunID, response.RunID)
	}

	// The callee returns an array with all its signals.
	var wantSignals, gotSignals []int
	ts.NoError(ts.client.GetWorkflow(ctx, calleeID, responses[0].RunID).Get(ctx, &gotSignals))
	for i := range responses {
		wantSignals = append(wantSignals, i)
	}
	ts.Equal(wantSignals, gotSignals)

	var history historypb.History
	iter := ts.client.GetWorkflowHistory(ctx, callerID, "", false, enumspb.HISTORY_EVENT_FILTER_TYPE_ALL_EVENT)
	for iter.HasNext() {
		event, err := iter.Next()
		ts.NoError(err)
		history.Events = append(history.Events, event)
	}
	replayer, err := worker.NewWorkflowReplayerWithOptions(worker.WorkflowReplayerOptions{
		DataConverter: converter.NewCodecDataConverter(converter.GetDefaultDataConverter(), &intTestSigningCodec{}),
		Interceptors:  []interceptor.WorkerInterceptor{&systemNexusTestInterceptor{}},
	})
	ts.NoError(err)
	replayer.RegisterWorkflow(SignalAndStartRepeatedly)
	ts.NoError(replayer.ReplayWorkflowHistoryWithOptions(nil, &history, worker.ReplayWorkflowHistoryOptions{
		OriginalExecution: workflow.Execution{ID: callerID},
	}))
}

// TestWorkflowSignalWithStartEncodingFailure puts a non-serializable value
// in various places, expecting to find an encoding failure.
func (ts *SystemNexusTestSuite) TestWorkflowSignalWithStartEncodingFailure() {
	for _, field := range []string{"signal", "workflow", "memo"} {
		ts.Run(field, func() {
			ctx, cancel := context.WithTimeout(ts.T().Context(), 30*time.Second)
			defer cancel()

			callerID := ts.workflowID("caller")
			calleeID := ts.workflowID("callee")
			err := ts.executeWorkflowWithOptions(executeWorkflowOptions{
				ID:       callerID,
				Workflow: SignalAndStartWithEncodingFailure,
				Args:     []any{calleeID, field},
			})
			ts.Require().ErrorContains(err, "unsupported type")
			ts.assertNoScheduledNexusOperation(ctx, callerID)
		})
	}
}

// TestWorkflowSignalWithStartInterceptors checks that signal-with-start
// bypasses the ordinary Nexus interceptor and that the callee's inbound
// interceptor sees the signal name.
func (ts *SystemNexusTestSuite) TestWorkflowSignalWithStartInterceptors() {
	ctx, cancel := context.WithTimeout(ts.T().Context(), 30*time.Second)
	defer cancel()

	callerID := ts.workflowID("caller")
	calleeID := ts.workflowID("callee")
	var calleeRunID string
	ts.NoError(ts.executeWorkflowWithOptions(executeWorkflowOptions{
		ID:       callerID,
		Workflow: SignalAndStartOnce,
		Args:     []any{calleeID},
		Result:   &calleeRunID,
	}))
	ts.NoError(ts.client.GetWorkflow(ctx, calleeID, calleeRunID).Get(ctx, nil))

	ts.Equal("signal", ts.interceptor.signalName.Load(),
		"recording interceptor must be installed")
	ts.Zero(ts.interceptor.ordinaryNexusCalls.Load(),
		"system Nexus must not use the ordinary Nexus interceptor")
	ts.Equal(int64(1), ts.interceptor.systemNexusCalls.Load(),
		"system Nexus must run the operation-specific interceptor once")
	request := ts.signalWithStartRequestFromHistory(ctx, callerID)
	ts.Equal(int32(2), request.GetPriority().GetPriorityKey(),
		"system Nexus must use the options changed by the operation-specific interceptor")
}

// TestWorkflowSignalWithStartWithLotsOfOptions invokes [SignalAndStartWithLotsOfOptions],
// which exercises all the options except cron, which is incompatible with start delay.
func (ts *SystemNexusTestSuite) TestWorkflowSignalWithStartWithLotsOfOptions() {
	ctx, cancel := context.WithTimeout(ts.T().Context(), 30*time.Second)
	defer cancel()

	callerID := ts.workflowID("caller")
	calleeID := ts.workflowID("callee")
	options := LotsOfOptions{
		ID:                       calleeID,
		TaskQueue:                ts.taskQueueName + "-callee",
		WorkflowExecutionTimeout: 20 * time.Second,
		WorkflowRunTimeout:       15 * time.Second,
		WorkflowTaskTimeout:      5 * time.Second,
		WorkflowIDReusePolicy:    enumspb.WORKFLOW_ID_REUSE_POLICY_ALLOW_DUPLICATE_FAILED_ONLY,
		WorkflowIDConflictPolicy: enumspb.WORKFLOW_ID_CONFLICT_POLICY_USE_EXISTING,
		RetryPolicy: &temporal.RetryPolicy{
			InitialInterval:        time.Second,
			BackoffCoefficient:     3,
			MaximumInterval:        5 * time.Second,
			MaximumAttempts:        2,
			NonRetryableErrorTypes: []string{"NonRetryableError"},
		},
		Memo:                   map[string]any{"memo": "memo value"},
		KeywordSearchField:     "CustomKeywordField",
		KeywordSearchAttribute: "keyword",
		Priority:               &temporal.Priority{PriorityKey: 2, FairnessKey: "tenant", FairnessWeight: 2},
		VersioningOverride:     client.AutoUpgradeVersioningOverride{},
		StartDelay:             time.Second,
		StaticSummary:          "summary",
		StaticDetails:          "details",
	}

	ts.NoError(ts.executeWorkflowWithOptions(executeWorkflowOptions{
		ID:       callerID,
		Workflow: SignalAndStartWithLotsOfOptions,
		Args:     []any{options},
	}))

	request := ts.signalWithStartRequestFromHistory(ctx, callerID)
	ts.Equal(options.ID, request.GetWorkflowId())
	ts.Equal(options.TaskQueue, request.GetTaskQueue().GetName())
	ts.Equal(options.WorkflowIDReusePolicy, request.GetWorkflowIdReusePolicy())
	ts.Equal(options.WorkflowIDConflictPolicy, request.GetWorkflowIdConflictPolicy())
	ts.Equal(options.WorkflowExecutionTimeout, request.GetWorkflowExecutionTimeout().AsDuration())
	ts.Equal(options.WorkflowRunTimeout, request.GetWorkflowRunTimeout().AsDuration())
	ts.Equal(options.WorkflowTaskTimeout, request.GetWorkflowTaskTimeout().AsDuration())
	ts.Equal(options.StartDelay, request.GetWorkflowStartDelay().AsDuration())
	ts.Equal(options.RetryPolicy.InitialInterval, request.GetRetryPolicy().GetInitialInterval().AsDuration())
	ts.Equal(options.RetryPolicy.BackoffCoefficient, request.GetRetryPolicy().GetBackoffCoefficient())
	ts.Equal(options.RetryPolicy.MaximumInterval, request.GetRetryPolicy().GetMaximumInterval().AsDuration())
	ts.Equal(options.RetryPolicy.MaximumAttempts, request.GetRetryPolicy().GetMaximumAttempts())
	ts.Equal(options.RetryPolicy.NonRetryableErrorTypes, request.GetRetryPolicy().GetNonRetryableErrorTypes())
	ts.Equal(int32(options.Priority.PriorityKey), request.GetPriority().GetPriorityKey())
	ts.Equal(options.Priority.FairnessKey, request.GetPriority().GetFairnessKey())
	ts.Equal(options.Priority.FairnessWeight, request.GetPriority().GetFairnessWeight())
	ts.NotNil(request.GetVersioningOverride().GetAutoUpgrade())

	dc := converter.WithDataConverterSerializationContext(
		converter.NewCodecDataConverter(converter.GetDefaultDataConverter(), &intTestSigningCodec{}),
		converter.WorkflowSerializationContext{Namespace: ts.config.Namespace, WorkflowID: calleeID},
	)
	var memo, keyword, summary, details string
	ts.NoError(dc.FromPayload(request.GetMemo().GetFields()["memo"], &memo))
	ts.Equal(options.Memo["memo"], memo)
	ts.NoError(converter.GetDefaultDataConverter().FromPayload(
		request.GetSearchAttributes().GetIndexedFields()[options.KeywordSearchField], &keyword,
	))
	ts.Equal(options.KeywordSearchAttribute, keyword)
	ts.NoError(dc.FromPayload(request.GetUserMetadata().GetSummary(), &summary))
	ts.Equal(options.StaticSummary, summary)
	ts.NoError(dc.FromPayload(request.GetUserMetadata().GetDetails(), &details))
	ts.Equal(options.StaticDetails, details)
}

// TestWorkflowSignalWithStartWithCron invokes [SignalAndStartWithCron].
// It has a special test because cron and start delay are incompatible.
func (ts *SystemNexusTestSuite) TestWorkflowSignalWithStartWithCron() {
	ctx, cancel := context.WithTimeout(ts.T().Context(), 30*time.Second)
	defer cancel()

	callerID := ts.workflowID("caller")
	calleeID := ts.workflowID("callee")

	ts.NoError(ts.executeWorkflowWithOptions(executeWorkflowOptions{
		ID:       callerID,
		Workflow: SignalAndStartWithCron,
		Args:     []any{calleeID},
	}))

	request := ts.signalWithStartRequestFromHistory(ctx, callerID)
	ts.Equal("@every 1s", request.GetCronSchedule())
	ts.Nil(request.GetWorkflowStartDelay())
}

// TestWorkflowSignalWithStartTracing checks that signal-with-start creates
// an outbound span and propagates it as the callee workflow's parent.
func (ts *SystemNexusTestSuite) TestWorkflowSignalWithStartTracing() {
	ctx, cancel := context.WithTimeout(ts.T().Context(), 30*time.Second)
	defer cancel()

	recorder := tracetest.NewSpanRecorder()
	provider := trace.NewTracerProvider(trace.WithSpanProcessor(recorder))
	defer func() { ts.NoError(provider.Shutdown(ctx)) }()
	tracingInterceptor, err := opentelemetry.NewTracingInterceptor(opentelemetry.TracerOptions{
		Tracer: provider.Tracer("system-nexus"),
	})
	ts.NoError(err)
	c, err := ts.newIntegrationTestClient(func(options *client.Options) {
		options.Interceptors = []interceptor.ClientInterceptor{tracingInterceptor}
	})
	ts.NoError(err)
	defer c.Close()
	queue := ts.taskQueueName + "-tracing"
	w := worker.New(c, queue, worker.Options{})
	w.RegisterWorkflow(SignalAndStartOnce)
	w.RegisterWorkflow(ReceiveSignalRepeatedly)
	ts.NoError(w.Start())
	defer w.Stop()

	calleeID := ts.workflowID("callee")
	run, err := c.ExecuteWorkflow(ctx, client.StartWorkflowOptions{
		ID: ts.workflowID("caller"), TaskQueue: queue,
	}, SignalAndStartOnce, calleeID)
	ts.NoError(err)
	var calleeRunID string
	ts.NoError(run.Get(ctx, &calleeRunID))
	ts.NoError(c.GetWorkflow(ctx, calleeID, calleeRunID).Get(ctx, nil))

	var outboundSpan, calleeSpan trace.ReadOnlySpan
	for _, span := range recorder.Ended() {
		switch span.Name() {
		case "SignalWithStartWorkflow:ReceiveSignalRepeatedly":
			outboundSpan = span
		case "RunWorkflow:ReceiveSignalRepeatedly":
			calleeSpan = span
		}
	}
	ts.NotNil(outboundSpan)
	ts.NotNil(calleeSpan)
	ts.Equal(outboundSpan.SpanContext().TraceID(), calleeSpan.SpanContext().TraceID())
	ts.Equal(outboundSpan.SpanContext().SpanID(), calleeSpan.Parent().SpanID())
}
