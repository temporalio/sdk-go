package test_test

import (
	"context"
	"fmt"
	"net"
	"slices"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
	"github.com/stretchr/testify/suite"
	commonpb "go.temporal.io/api/common/v1"
	enumspb "go.temporal.io/api/enums/v1"
	historypb "go.temporal.io/api/history/v1"
	"go.temporal.io/api/serviceerror"
	workflowservice "go.temporal.io/api/workflowservice/v1"
	"go.temporal.io/sdk/activity"
	"go.temporal.io/sdk/client"
	"go.temporal.io/sdk/converter"
	"go.temporal.io/sdk/internal/common/metrics"
	ilog "go.temporal.io/sdk/internal/log"
	"go.temporal.io/sdk/temporal"
	"go.temporal.io/sdk/testsuite"
	"go.temporal.io/sdk/worker"
	"go.temporal.io/sdk/workflow"
	"google.golang.org/grpc"
	"google.golang.org/protobuf/proto"
)

type PayloadLimitsTestSuite struct {
	*require.Assertions
	suite.Suite
	ConfigAndClientSuiteBase
	server *testsuite.DevServer
	worker worker.Worker
}

func TestPayloadLimitsTestSuite(t *testing.T) {
	skipOnCloud(t, cloudRequiresLocalServer, "the suite starts a private dev server with custom payload-limit dynamic configuration")
	suite.Run(t, new(PayloadLimitsTestSuite))
}

const payloadSizeErrorLimit = 10 * 1024  // 10 KiB
const payloadSizeWarningLimit = 2 * 1024 // 2 KiB

const payloadErrorMessage = "[TMPRL1103] Attempted to upload payloads with size that exceeded the error limit."
const payloadWarningMessage = "[TMPRL1103] Attempted to upload payloads with size that exceeded the warning limit."

func (ts *PayloadLimitsTestSuite) SetupSuite() {
	ts.Assertions = require.New(ts.T())
	ts.config = NewConfig(
		WithNamespace("payload-limits-namespace"),
		WithServiceAddr("127.0.0.1:7234"),
		WithServiceHTTPAddr("127.0.0.1:7244"),
	)

	_, httpPort, err := net.SplitHostPort(ts.config.ServiceHTTPAddr)
	ts.NoError(err)

	// Start dev server with low payload limits
	ts.server, err = testsuite.StartDevServer(context.Background(), testsuite.DevServerOptions{
		ClientOptions: &client.Options{
			HostPort:  ts.config.ServiceAddr,
			Namespace: ts.config.Namespace,
		},
		LogLevel: "warn",
		ExtraArgs: []string{
			"--http-port", httpPort,
			"--dynamic-config-value", fmt.Sprintf("limit.blobSize.error=%d", payloadSizeErrorLimit),
			"--dynamic-config-value", fmt.Sprintf("limit.blobSize.warn=%d", payloadSizeWarningLimit),
			"--dynamic-config-value", "history.enableWorkflowTaskCompletionPagination=true",
		},
	})
	ts.NoError(err)

	ts.NoError(WaitForTCP(time.Minute, ts.config.ServiceAddr))
}

func (ts *PayloadLimitsTestSuite) SetupTest() {
	ts.Assertions = require.New(ts.T())
	ts.taskQueueName = taskQueuePrefix + "-" + ts.T().Name()
	// Only initialize if not already set (tests can call ResetClientAndWorker themselves)
	if ts.client == nil {
		ts.NoError(ts.InitClient())
		ts.worker = worker.New(ts.client, ts.taskQueueName, worker.Options{})
		ts.NoError(ts.worker.Start())
	}
}

func (ts *PayloadLimitsTestSuite) TearDownTest() {
	if ts.worker != nil {
		ts.worker.Stop()
		ts.worker = nil
	}
	if ts.client != nil {
		ts.client.Close()
		ts.client = nil
	}
}

func (ts *PayloadLimitsTestSuite) TearDownSuite() {
	ts.server.Stop()
}

func (ts *PayloadLimitsTestSuite) ResetClientAndWorker(
	clientOpt ConfigureClientOptions,
	workerOpt ConfigureWorkerOptions) {
	if ts.worker != nil {
		ts.worker.Stop()
		ts.worker = nil
	}
	if ts.client != nil {
		ts.client.Close()
		ts.client = nil
	}
	if clientOpt == nil {
		ts.NoError(ts.InitClient())
	} else {
		ts.NoError(ts.InitClient(clientOpt))
	}
	workerOptions := worker.Options{}
	if workerOpt != nil {
		workerOpt(&workerOptions)
	}
	ts.worker = worker.New(ts.client, ts.taskQueueName, workerOptions)
	ts.NoError(ts.worker.Start())
}

// addWFTFailedCapture injects a gRPC interceptor into opts that sends the cause of
// each outbound RespondWorkflowTaskFailed call to ch. Used with assertPayloadLimitWFTFailed.
func addWFTFailedCapture(opts *client.Options, ch chan<- enumspb.WorkflowTaskFailedCause) {
	opts.ConnectionOptions.DialOptions = append(
		opts.ConnectionOptions.DialOptions,
		grpc.WithUnaryInterceptor(func(
			ctx context.Context,
			method string,
			req, reply any,
			cc *grpc.ClientConn,
			invoker grpc.UnaryInvoker,
			callOpts ...grpc.CallOption,
		) error {
			if r, ok := req.(*workflowservice.RespondWorkflowTaskFailedRequest); ok {
				select {
				case ch <- r.Cause:
				default:
				}
			}
			return invoker(ctx, method, req, reply, cc, callOpts...)
		}),
	)
}

// assertPayloadLimitWFTFailed waits for a RespondWorkflowTaskFailed call captured by
// addWFTFailedCapture and asserts its cause is PAYLOADS_TOO_LARGE.
func (ts *PayloadLimitsTestSuite) assertPayloadLimitWFTFailed(ctx context.Context, ch <-chan enumspb.WorkflowTaskFailedCause) {
	select {
	case cause := <-ch:
		ts.Equal(enumspb.WORKFLOW_TASK_FAILED_CAUSE_PAYLOADS_TOO_LARGE, cause)
	case <-ctx.Done():
		ts.Fail("timed out waiting for RespondWorkflowTaskFailed with PAYLOADS_TOO_LARGE cause")
	}
}

// assertLogContains verifies that the logger contains a line with the specified message.
func (ts *PayloadLimitsTestSuite) assertLogContains(logger *ilog.MemoryLogger, message string) {
	ts.True(slices.ContainsFunc(logger.Lines(), func(line string) bool {
		return strings.Contains(line, message)
	}))
}

// paddingCodec makes every payload larger by a fixed amount.
type paddingCodec struct{ padding int }

func (c paddingCodec) Encode(payloads []*commonpb.Payload) ([]*commonpb.Payload, error) {
	result := make([]*commonpb.Payload, len(payloads))
	for i, p := range payloads {
		result[i] = proto.Clone(p).(*commonpb.Payload)
		result[i].Data = append(result[i].Data, make([]byte, c.padding)...)
	}
	return result, nil
}

func (c paddingCodec) Decode(payloads []*commonpb.Payload) ([]*commonpb.Payload, error) {
	result := make([]*commonpb.Payload, len(payloads))
	for i, p := range payloads {
		result[i] = proto.Clone(p).(*commonpb.Payload)
		result[i].Data = result[i].Data[:len(result[i].Data)-c.padding]
	}
	return result, nil
}

// withCodecInterceptors encodes failures and payloads in gRPC interceptors instead of in the data converter.
func (ts *PayloadLimitsTestSuite) withCodecInterceptors(opts *client.Options, codec converter.PayloadCodec) {
	failures, err := converter.NewFailureGRPCClientInterceptor(converter.NewFailureGRPCClientInterceptorOptions{
		EncodeCommonAttributes: true,
	})
	ts.NoError(err)
	payloads, err := converter.NewPayloadCodecGRPCClientInterceptor(converter.PayloadCodecGRPCClientInterceptorOptions{
		Codecs: []converter.PayloadCodec{codec},
	})
	ts.NoError(err)
	opts.ConnectionOptions.DialOptions = append(
		opts.ConnectionOptions.DialOptions, grpc.WithChainUnaryInterceptor(failures, payloads))
}

func (ts *PayloadLimitsTestSuite) TestValuesCompressedByInterceptorUnderErrorLimit() {
	ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
	defer cancel()

	wftFailedCh := make(chan enumspb.WorkflowTaskFailedCause, 10)
	ts.ResetClientAndWorker(func(opts *client.Options) {
		ts.withCodecInterceptors(opts, converter.NewZlibCodec(converter.ZlibCodecOptions{AlwaysEncode: true}))
		addWFTFailedCapture(opts, wftFailedCh)
	}, nil)

	large := strings.Repeat("x", 5*payloadSizeErrorLimit)
	ts.worker.RegisterActivityWithOptions(
		func(ctx context.Context, input string) (string, error) { return input, nil },
		activity.RegisterOptions{Name: "echo"},
	)
	ts.worker.RegisterWorkflowWithOptions(func(ctx workflow.Context) (string, error) {
		if err := workflow.SetQueryHandler(ctx, "large", func() (string, error) { return large, nil }); err != nil {
			return "", err
		}
		ctx = workflow.WithActivityOptions(ctx, workflow.ActivityOptions{StartToCloseTimeout: 5 * time.Second})
		var result string
		err := workflow.ExecuteActivity(ctx, "echo", large).Get(ctx, &result)
		return result, err
	}, workflow.RegisterOptions{Name: "compressed-values"})
	ts.worker.RegisterWorkflowWithOptions(func(ctx workflow.Context) error {
		return temporal.NewApplicationError(large, "large-failure")
	}, workflow.RegisterOptions{Name: "compressed-failure"})

	run, err := ts.client.ExecuteWorkflow(ctx, ts.startWorkflowOptions(ts.T().Name()), "compressed-values")
	ts.NoError(err)
	var result string
	ts.NoError(run.Get(ctx, &result))
	ts.Equal(large, result)

	answer, err := ts.client.QueryWorkflow(ctx, run.GetID(), run.GetRunID(), "large")
	ts.NoError(err)
	ts.NoError(answer.Get(&result))
	ts.Equal(large, result)

	run, err = ts.client.ExecuteWorkflow(ctx, ts.startWorkflowOptions(ts.T().Name()+"-failure"), "compressed-failure")
	ts.NoError(err)
	var appErr *temporal.ApplicationError
	ts.ErrorAs(run.Get(ctx, nil), &appErr)
	ts.Equal("large-failure", appErr.Type())
	ts.Equal(large, appErr.Message())

	ts.Empty(wftFailedCh)
}

func (ts *PayloadLimitsTestSuite) TestValueExpandedByInterceptorOverErrorLimit() {
	ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
	defer cancel()

	wftFailedCh := make(chan enumspb.WorkflowTaskFailedCause, 10)
	ts.ResetClientAndWorker(func(opts *client.Options) {
		ts.withCodecInterceptors(opts, paddingCodec{padding: 6 * 1024})
		addWFTFailedCapture(opts, wftFailedCh)
	}, nil)
	ts.worker.RegisterWorkflowWithOptions(func(ctx workflow.Context) (string, error) {
		return strings.Repeat("x", 6*1024), nil
	}, workflow.RegisterOptions{Name: "expanded-result"})

	run, err := ts.client.ExecuteWorkflow(ctx, ts.startWorkflowOptions(ts.T().Name()), "expanded-result")
	ts.NoError(err)

	ts.assertPayloadLimitWFTFailed(ctx, wftFailedCh)
	ts.NoError(ts.client.CancelWorkflow(ctx, run.GetID(), run.GetRunID()))
}

func (ts *PayloadLimitsTestSuite) TestPaginatedCompletionWithLaterPageOverErrorLimit() {
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()

	wftFailedCh := make(chan enumspb.WorkflowTaskFailedCause, 10)
	var intermediatePages atomic.Int32
	ts.ResetClientAndWorker(func(opts *client.Options) {
		addWFTFailedCapture(opts, wftFailedCh)
		opts.ConnectionOptions.DialOptions = append(opts.ConnectionOptions.DialOptions, grpc.WithChainUnaryInterceptor(
			func(ctx context.Context, method string, req, reply any, cc *grpc.ClientConn, invoker grpc.UnaryInvoker, opts ...grpc.CallOption) error {
				if r, ok := req.(*workflowservice.RespondWorkflowTaskCompletedRequest); ok && r.GetIntermediatePage() {
					intermediatePages.Add(1)
				}
				return invoker(ctx, method, req, reply, cc, opts...)
			}))
	}, nil)
	ts.worker.RegisterWorkflowWithOptions(func(ctx workflow.Context) (string, error) {
		// Fill more than one page with values that are each under the limit.
		small := strings.Repeat("x", 9*1024)
		for range 450 {
			workflow.SideEffect(ctx, func(workflow.Context) any { return small })
		}
		return strings.Repeat("x", 2*payloadSizeErrorLimit), nil
	}, workflow.RegisterOptions{Name: "paginated-completion"})

	run, err := ts.client.ExecuteWorkflow(ctx, ts.startWorkflowOptions(ts.T().Name()), "paginated-completion")
	ts.NoError(err)

	ts.assertPayloadLimitWFTFailed(ctx, wftFailedCh)
	ts.NoError(ts.client.CancelWorkflow(ctx, run.GetID(), run.GetRunID()))
	ts.Positive(intermediatePages.Load())
}

func (ts *PayloadLimitsTestSuite) TestPayloadSizeErrorWorkflowResult() {
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()

	logger := ilog.NewMemoryLogger()
	wftFailedCh := make(chan enumspb.WorkflowTaskFailedCause, 10)
	ts.ResetClientAndWorker(func(opts *client.Options) {
		opts.Logger = logger
		addWFTFailedCapture(opts, wftFailedCh)
	}, nil)

	wfname := "payload-size-error-workflow-result"
	ts.worker.RegisterWorkflowWithOptions(
		func(ctx workflow.Context) (string, error) {
			return strings.Repeat("a", payloadSizeErrorLimit+1000), nil
		},
		workflow.RegisterOptions{Name: wfname},
	)
	run, err := ts.client.ExecuteWorkflow(
		ctx,
		ts.startWorkflowOptions(ts.T().Name()),
		wfname,
	)
	ts.NoError(err)

	ts.assertPayloadLimitWFTFailed(ctx, wftFailedCh)
	ts.NoError(ts.client.CancelWorkflow(ctx, run.GetID(), run.GetRunID()))
	ts.assertLogContains(logger, payloadErrorMessage)
}

func (ts *PayloadLimitsTestSuite) TestPayloadSizeErrorUpdateResult() {
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()

	logger := ilog.NewMemoryLogger()
	wftFailedCh := make(chan enumspb.WorkflowTaskFailedCause, 10)
	ts.ResetClientAndWorker(func(opts *client.Options) {
		opts.Logger = logger
		addWFTFailedCapture(opts, wftFailedCh)
	}, nil)

	wfname := "payload-size-error-update-result"
	updateName := "large-update"
	ts.worker.RegisterWorkflowWithOptions(
		func(ctx workflow.Context) error {
			err := workflow.SetUpdateHandler(ctx, updateName, func(ctx workflow.Context) (string, error) {
				return strings.Repeat("a", payloadSizeErrorLimit+1000), nil
			})
			if err != nil {
				return err
			}
			workflow.GetSignalChannel(ctx, "finish").Receive(ctx, nil)
			return nil
		},
		workflow.RegisterOptions{Name: wfname},
	)

	run, err := ts.client.ExecuteWorkflow(
		ctx,
		ts.startWorkflowOptions(ts.T().Name()),
		wfname,
	)
	ts.NoError(err)

	go func() {
		// UpdateWorkflow blocks until the update is accepted, which never happens
		// because the update handler doesn't complete. Run in a goroutine and wait
		// for the interceptor to signal that RespondWorkflowTaskFailed was sent.
		ts.client.UpdateWorkflow(ctx, client.UpdateWorkflowOptions{
			WorkflowID:   run.GetID(),
			RunID:        run.GetRunID(),
			UpdateName:   updateName,
			WaitForStage: client.WorkflowUpdateStageAccepted,
		})
	}()

	ts.assertPayloadLimitWFTFailed(ctx, wftFailedCh)
	ts.NoError(ts.client.CancelWorkflow(ctx, run.GetID(), run.GetRunID()))
	ts.assertLogContains(logger, payloadErrorMessage)
}

func (ts *PayloadLimitsTestSuite) TestPayloadSizeErrorQueryResult() {
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()

	logger := ilog.NewMemoryLogger()
	wftFailedCh := make(chan enumspb.WorkflowTaskFailedCause, 10)
	ts.ResetClientAndWorker(func(opts *client.Options) {
		opts.Logger = logger
		addWFTFailedCapture(opts, wftFailedCh)
	}, nil)

	wfname := "payload-size-error-query-result"
	queryName := "large-query"

	ts.worker.RegisterWorkflowWithOptions(
		func(ctx workflow.Context) error {
			err := workflow.SetQueryHandler(ctx, queryName, func() (string, error) {
				return strings.Repeat("a", payloadSizeErrorLimit+1000), nil
			})
			if err != nil {
				return err
			}

			workflow.GetSignalChannel(ctx, "finish").Receive(ctx, nil)
			return nil
		},
		workflow.RegisterOptions{Name: wfname},
	)

	run, err := ts.client.ExecuteWorkflow(
		ctx,
		ts.startWorkflowOptions(ts.T().Name()),
		wfname,
	)
	ts.NoError(err)

	value, err := ts.client.QueryWorkflow(ctx, run.GetID(), run.GetRunID(), queryName)

	ts.NoError(ts.client.CancelWorkflow(ctx, run.GetID(), run.GetRunID()))

	ts.Error(err)
	var queryFailed *serviceerror.QueryFailed
	ts.ErrorAs(err, &queryFailed)
	ts.Contains(queryFailed.Message, payloadErrorMessage)
	ts.Nil(value)
}

func (ts *PayloadLimitsTestSuite) TestPayloadSizeErrorChildWorkflowInput() {
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()

	logger := ilog.NewMemoryLogger()
	wftFailedCh := make(chan enumspb.WorkflowTaskFailedCause, 10)
	ts.ResetClientAndWorker(func(opts *client.Options) {
		opts.Logger = logger
		addWFTFailedCapture(opts, wftFailedCh)
	}, nil)

	childWfName := "child-workflow"
	parentWfName := "payload-size-error-child-workflow-input"

	ts.worker.RegisterWorkflowWithOptions(
		func(ctx workflow.Context, input string) (string, error) {
			return input, nil
		},
		workflow.RegisterOptions{Name: childWfName},
	)
	ts.worker.RegisterWorkflowWithOptions(
		func(ctx workflow.Context) error {
			childCtx := workflow.WithChildOptions(ctx, workflow.ChildWorkflowOptions{
				WorkflowExecutionTimeout: 10 * time.Second,
			})
			// Try to start child workflow with input that exceeds payload limit
			largeInput := strings.Repeat("a", payloadSizeErrorLimit+1000)
			return workflow.ExecuteChildWorkflow(childCtx, childWfName, largeInput).Get(ctx, nil)
		},
		workflow.RegisterOptions{Name: parentWfName},
	)

	run, err := ts.client.ExecuteWorkflow(
		ctx,
		ts.startWorkflowOptions(ts.T().Name()),
		parentWfName,
	)
	ts.NoError(err)

	ts.assertPayloadLimitWFTFailed(ctx, wftFailedCh)
	ts.NoError(ts.client.CancelWorkflow(ctx, run.GetID(), run.GetRunID()))
	ts.assertLogContains(logger, payloadErrorMessage)
}

func (ts *PayloadLimitsTestSuite) TestPayloadSizeErrorActivityInput() {
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()

	logger := ilog.NewMemoryLogger()
	wftFailedCh := make(chan enumspb.WorkflowTaskFailedCause, 10)
	ts.ResetClientAndWorker(func(opts *client.Options) {
		opts.Logger = logger
		addWFTFailedCapture(opts, wftFailedCh)
	}, nil)

	wfName := "payload-size-error-activity-input"
	actName := "large-input-activity"
	ts.worker.RegisterWorkflowWithOptions(
		func(ctx workflow.Context) (s string, err error) {
			err = workflow.ExecuteActivity(
				workflow.WithActivityOptions(
					ctx,
					workflow.ActivityOptions{ScheduleToCloseTimeout: 5 * time.Second},
				),
				actName,
				strings.Repeat("a", payloadSizeErrorLimit+1000),
			).Get(ctx, &s)
			return
		},
		workflow.RegisterOptions{Name: wfName},
	)
	ts.worker.RegisterActivityWithOptions(
		func(ctx context.Context, input string) (string, error) { return input, nil },
		activity.RegisterOptions{Name: actName},
	)
	run, err := ts.client.ExecuteWorkflow(
		ctx,
		ts.startWorkflowOptions(ts.T().Name()),
		wfName,
	)
	ts.NoError(err)

	ts.assertPayloadLimitWFTFailed(ctx, wftFailedCh)
	ts.NoError(ts.client.CancelWorkflow(ctx, run.GetID(), run.GetRunID()))
	ts.assertLogContains(logger, payloadErrorMessage)
}

func (ts *PayloadLimitsTestSuite) TestPayloadSizeErrorActivityResult() {
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()

	logger := ilog.NewMemoryLogger()
	metricsHandler := metrics.NewCapturingHandler()
	ts.ResetClientAndWorker(func(opts *client.Options) {
		opts.Logger = logger
		opts.MetricsHandler = metricsHandler
	}, nil)

	wfName := "payload-size-error-activity-result"
	actName := "large-payload-activity"
	ts.worker.RegisterWorkflowWithOptions(
		func(ctx workflow.Context) (s string, err error) {
			err = workflow.ExecuteActivity(
				workflow.WithActivityOptions(
					ctx,
					workflow.ActivityOptions{ScheduleToCloseTimeout: 5 * time.Second},
				),
				actName,
			).Get(ctx, &s)
			return
		},
		workflow.RegisterOptions{Name: wfName},
	)
	ts.worker.RegisterActivityWithOptions(
		func(context.Context) (string, error) { return strings.Repeat("a", payloadSizeErrorLimit+1000), nil },
		activity.RegisterOptions{Name: actName},
	)
	run, err := ts.client.ExecuteWorkflow(
		ctx,
		ts.startWorkflowOptions(ts.T().Name()),
		wfName,
	)
	ts.NoError(err)

	// Activity task failed events are not in history unless the workflow is closed.
	// Wait for the activity to timeout and the workflow to close before examining
	// the result and history.
	var res string
	err = run.Get(ctx, &res)
	var workflowExecutionErr *temporal.WorkflowExecutionError
	ts.ErrorAs(err, &workflowExecutionErr)
	var activityErr *temporal.ActivityError
	ts.ErrorAs(workflowExecutionErr.Unwrap(), &activityErr)
	var applicationErr *temporal.ApplicationError
	ts.ErrorAs(activityErr.Unwrap(), &applicationErr)

	eventIterator := ts.client.GetWorkflowHistory(ctx, run.GetID(), run.GetRunID(), false, enumspb.HISTORY_EVENT_FILTER_TYPE_ALL_EVENT)
	var lastActivityTaskFailedEvent *historypb.HistoryEvent
	for eventIterator.HasNext() {
		event, err := eventIterator.Next()
		ts.NoError(err)
		if event.EventType == enumspb.EVENT_TYPE_ACTIVITY_TASK_FAILED {
			lastActivityTaskFailedEvent = event
		}
	}
	ts.NotNil(lastActivityTaskFailedEvent)
	attributes := lastActivityTaskFailedEvent.GetActivityTaskFailedEventAttributes()
	ts.NotNil(attributes)
	ts.NotNil(attributes.Failure)
	ts.Equal(payloadErrorMessage, attributes.Failure.Message)

	// Verify failure is logged
	ts.assertLogContains(logger, payloadErrorMessage)

	// The worker turns the oversized result into an activity task failure, so it must be counted
	// under its own reason rather than the generic activity one.
	var reasons []string
	for _, counter := range metricsHandler.Counters() {
		if counter.Name == metrics.ActivityExecutionFailedCounter {
			reasons = append(reasons, counter.Tags[metrics.FailureReasonTagName])
		}
	}
	ts.Contains(reasons, metrics.FailureReasonPayloadsTooLarge)
}

func (ts *PayloadLimitsTestSuite) TestPayloadSizeErrorDisabledWorkflowResult() {
	ctx, cancel := context.WithTimeout(context.Background(), 90*time.Second)
	defer cancel()

	logger := ilog.NewMemoryLogger()
	ts.ResetClientAndWorker(
		func(opts *client.Options) {
			opts.Logger = logger
		},
		func(opts *worker.Options) {
			opts.DisablePayloadErrorLimit = true
		})

	wfname := "payload-size-error-workflow-result"
	ts.worker.RegisterWorkflowWithOptions(
		func(ctx workflow.Context) (string, error) {
			return strings.Repeat("a", payloadSizeErrorLimit+1000), nil
		},
		workflow.RegisterOptions{Name: wfname},
	)
	workflowOptions := ts.startWorkflowOptions(ts.T().Name())
	workflowOptions.WorkflowExecutionTimeout = time.Minute
	run, err := ts.client.ExecuteWorkflow(
		ctx,
		workflowOptions,
		wfname,
	)
	ts.NoError(err)

	var res string
	var workflowExecutionErr *temporal.WorkflowExecutionError
	ts.ErrorAs(run.Get(ctx, &res), &workflowExecutionErr)
	var terminatedErr *temporal.TerminatedError
	ts.ErrorAs(workflowExecutionErr.Unwrap(), &terminatedErr)

	eventIterator := ts.client.GetWorkflowHistory(ctx, run.GetID(), run.GetRunID(), false, enumspb.HISTORY_EVENT_FILTER_TYPE_ALL_EVENT)
	var workflowExecutionTerminatedEvent *historypb.HistoryEvent
	for eventIterator.HasNext() {
		event, err := eventIterator.Next()
		ts.NoError(err)
		if event.EventType == enumspb.EVENT_TYPE_WORKFLOW_EXECUTION_TERMINATED {
			workflowExecutionTerminatedEvent = event
		}
	}
	ts.NotNil(workflowExecutionTerminatedEvent)
	attributes := workflowExecutionTerminatedEvent.GetWorkflowExecutionTerminatedEventAttributes()
	ts.NotNil(attributes)
	ts.Contains(attributes.Reason, "BadScheduleActivityAttributes: CompleteWorkflowExecutionCommandAttributes.Result exceeds size limit.")
}

// assertActivityTaskFailed checks that an ActivityTaskFailed event (not a timeout) is in history.
func (ts *PayloadLimitsTestSuite) assertActivityTaskFailed(ctx context.Context, run client.WorkflowRun) {
	err := run.Get(ctx, nil)
	var workflowExecutionErr *temporal.WorkflowExecutionError
	ts.ErrorAs(err, &workflowExecutionErr)
	var activityErr *temporal.ActivityError
	ts.ErrorAs(workflowExecutionErr.Unwrap(), &activityErr)

	eventIterator := ts.client.GetWorkflowHistory(ctx, run.GetID(), run.GetRunID(), false, enumspb.HISTORY_EVENT_FILTER_TYPE_ALL_EVENT)
	var actTaskFailedEvent *historypb.HistoryEvent
	for eventIterator.HasNext() {
		event, err := eventIterator.Next()
		ts.NoError(err)
		if event.EventType == enumspb.EVENT_TYPE_ACTIVITY_TASK_FAILED {
			actTaskFailedEvent = event
		}
	}
	ts.NotNil(actTaskFailedEvent, "expected ActivityTaskFailed event in history, not a timeout")
}

// TestPayloadSizeErrorActivityHeartbeat verifies that oversized heartbeat details proactively
// produce an ActivityTaskFailed event regardless of whether the activity observes the cancellation.
func (ts *PayloadLimitsTestSuite) TestPayloadSizeErrorActivityHeartbeat() {
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()

	logger := ilog.NewMemoryLogger()
	ts.ResetClientAndWorker(func(opts *client.Options) {
		opts.Logger = logger
	}, nil)

	wfName := "payload-size-error-activity-heartbeat"
	actName := "heartbeat-large-payload-activity"
	ts.worker.RegisterWorkflowWithOptions(
		func(ctx workflow.Context) error {
			return workflow.ExecuteActivity(
				workflow.WithActivityOptions(ctx, workflow.ActivityOptions{
					ScheduleToCloseTimeout: 20 * time.Second,
					HeartbeatTimeout:       15 * time.Second,
					RetryPolicy:            &temporal.RetryPolicy{MaximumAttempts: 1},
				}),
				actName,
			).Get(ctx, nil)
		},
		workflow.RegisterOptions{Name: wfName},
	)
	ts.worker.RegisterActivityWithOptions(
		func(ctx context.Context) error {
			activity.RecordHeartbeat(ctx, strings.Repeat("h", payloadSizeErrorLimit+1000))
			return nil // ignores ctx.Done()
		},
		activity.RegisterOptions{Name: actName},
	)

	run, err := ts.client.ExecuteWorkflow(ctx, ts.startWorkflowOptions(ts.T().Name()), wfName)
	ts.NoError(err)

	ts.assertActivityTaskFailed(ctx, run)
	ts.assertLogContains(logger, payloadErrorMessage)
}

func (ts *PayloadLimitsTestSuite) TestPayloadSizeWarningClientCustom() {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	logger := ilog.NewMemoryLogger()
	ts.ResetClientAndWorker(func(opts *client.Options) {
		opts.Logger = logger
		opts.PayloadLimits = client.PayloadLimitOptions{
			PayloadSizeWarning: 512,
		}
	}, nil)

	wfname := "payload-size-warning-workflow-result"
	ts.worker.RegisterWorkflowWithOptions(
		func(ctx workflow.Context, input string) (int, error) { return len(input), nil },
		workflow.RegisterOptions{Name: wfname},
	)

	input := strings.Repeat("i", 1024)
	run, err := ts.client.ExecuteWorkflow(
		ctx,
		ts.startWorkflowOptions(ts.T().Name()),
		wfname,
		input,
	)
	ts.NoError(err)

	var res int
	ts.NoError(run.Get(ctx, &res))
	ts.assertLogContains(logger, payloadWarningMessage)
}

func (ts *PayloadLimitsTestSuite) TestPayloadSizeWarningWorkflowCustom() {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	logger := ilog.NewMemoryLogger()
	ts.ResetClientAndWorker(func(opts *client.Options) {
		opts.Logger = logger
		opts.PayloadLimits = client.PayloadLimitOptions{
			PayloadSizeWarning: 512,
		}
	}, nil)

	wfName := "payload-size-warning-activity-result"
	actName := "large-payload-activity"
	ts.worker.RegisterWorkflowWithOptions(
		func(ctx workflow.Context) (s string, err error) {
			err = workflow.ExecuteActivity(
				workflow.WithActivityOptions(
					ctx,
					workflow.ActivityOptions{ScheduleToCloseTimeout: 10 * time.Second},
				),
				actName,
			).Get(ctx, &s)
			return
		},
		workflow.RegisterOptions{Name: wfName},
	)
	ts.worker.RegisterActivityWithOptions(
		func(context.Context) (string, error) { return strings.Repeat("a", 1024), nil },
		activity.RegisterOptions{Name: actName},
	)

	run, err := ts.client.ExecuteWorkflow(
		ctx,
		ts.startWorkflowOptions(ts.T().Name()),
		wfName,
	)
	ts.NoError(err)

	var res string
	ts.NoError(run.Get(ctx, &res))
	ts.assertLogContains(logger, payloadWarningMessage)
}

func (ts *PayloadLimitsTestSuite) TestPayloadSizeWarningActivityInput() {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	logger := ilog.NewMemoryLogger()
	ts.ResetClientAndWorker(func(opts *client.Options) {
		opts.Logger = logger
		opts.PayloadLimits = client.PayloadLimitOptions{
			PayloadSizeWarning: 512,
		}
	}, nil)

	wfName := "payload-size-warning-activity-input"
	actName := "warning-input-activity"
	ts.worker.RegisterWorkflowWithOptions(
		func(ctx workflow.Context) (s string, err error) {
			err = workflow.ExecuteActivity(
				workflow.WithActivityOptions(
					ctx,
					workflow.ActivityOptions{ScheduleToCloseTimeout: 10 * time.Second},
				),
				actName,
				strings.Repeat("a", 1024),
			).Get(ctx, &s)
			return
		},
		workflow.RegisterOptions{Name: wfName},
	)
	ts.worker.RegisterActivityWithOptions(
		func(ctx context.Context, input string) (string, error) { return input, nil },
		activity.RegisterOptions{Name: actName},
	)

	run, err := ts.client.ExecuteWorkflow(
		ctx,
		ts.startWorkflowOptions(ts.T().Name()),
		wfName,
	)
	ts.NoError(err)

	var res string
	ts.NoError(run.Get(ctx, &res))
	ts.assertLogContains(logger, payloadWarningMessage)
}

func (ts *PayloadLimitsTestSuite) TestPayloadSizeWarningSignalInput() {
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()

	logger := ilog.NewMemoryLogger()
	ts.ResetClientAndWorker(func(opts *client.Options) {
		opts.Logger = logger
		opts.PayloadLimits = client.PayloadLimitOptions{
			PayloadSizeWarning: 512,
		}
	}, nil)

	wfName := "payload-size-warning-signal-input"
	signalName := "large-signal"
	ts.worker.RegisterWorkflowWithOptions(
		func(ctx workflow.Context) (string, error) {
			var result string
			workflow.GetSignalChannel(ctx, signalName).Receive(ctx, &result)
			return result, nil
		},
		workflow.RegisterOptions{Name: wfName},
	)

	run, err := ts.client.ExecuteWorkflow(
		ctx,
		ts.startWorkflowOptions(ts.T().Name()),
		wfName,
	)
	ts.NoError(err)

	// Send a signal with payload exceeding the warning threshold
	signalPayload := strings.Repeat("s", 1024)
	ts.NoError(ts.client.SignalWorkflow(ctx, run.GetID(), run.GetRunID(), signalName, signalPayload))

	// Verify the workflow completes successfully despite the warning
	var res string
	ts.NoError(run.Get(ctx, &res))
	ts.Equal(signalPayload, res)

	ts.assertLogContains(logger, payloadWarningMessage)
}

func (ts *PayloadLimitsTestSuite) TestPayloadSizeWarningUpdateInput() {
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()

	payloadLimits := client.PayloadLimitOptions{
		PayloadSizeWarning: 512,
	}
	workerLogger := ilog.NewMemoryLogger()
	ts.ResetClientAndWorker(func(opts *client.Options) {
		opts.Logger = workerLogger
		opts.PayloadLimits = payloadLimits
	}, nil)

	// The worker warns about the args too, so the caller needs its own client and logger.
	callerLogger := ilog.NewMemoryLogger()
	caller, err := client.Dial(client.Options{
		HostPort:      ts.config.ServiceAddr,
		Namespace:     ts.config.Namespace,
		Logger:        callerLogger,
		PayloadLimits: payloadLimits,
	})
	ts.NoError(err)
	defer caller.Close()

	wfName := "payload-size-warning-update-input"
	updateName := "large-update-input"
	ts.worker.RegisterWorkflowWithOptions(
		func(ctx workflow.Context) (string, error) {
			var result string
			err := workflow.SetUpdateHandler(ctx, updateName, func(ctx workflow.Context, input string) (string, error) {
				return input, nil
			})
			if err != nil {
				return "", err
			}
			workflow.GetSignalChannel(ctx, "finish").Receive(ctx, nil)
			return result, nil
		},
		workflow.RegisterOptions{Name: wfName},
	)

	run, err := ts.client.ExecuteWorkflow(
		ctx,
		ts.startWorkflowOptions(ts.T().Name()),
		wfName,
	)
	ts.NoError(err)

	// Send an update with input exceeding the warning threshold
	updatePayload := strings.Repeat("u", 1024)
	handle, err := caller.UpdateWorkflow(ctx, client.UpdateWorkflowOptions{
		WorkflowID:   run.GetID(),
		RunID:        run.GetRunID(),
		UpdateName:   updateName,
		Args:         []any{updatePayload},
		WaitForStage: client.WorkflowUpdateStageCompleted,
	})
	ts.NoError(err)

	var updateResult string
	ts.NoError(handle.Get(ctx, &updateResult))
	ts.Equal(updatePayload, updateResult)

	ts.NoError(ts.client.SignalWorkflow(ctx, run.GetID(), run.GetRunID(), "finish", nil))

	ts.assertLogContains(callerLogger, payloadWarningMessage)
	ts.assertLogContains(workerLogger, payloadWarningMessage)
}

func (ts *PayloadLimitsTestSuite) TestPayloadSizeWarningSignalWithStartInput() {
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()

	logger := ilog.NewMemoryLogger()
	ts.ResetClientAndWorker(func(opts *client.Options) {
		opts.Logger = logger
		opts.PayloadLimits = client.PayloadLimitOptions{
			PayloadSizeWarning: 512,
		}
	}, nil)

	wfName := "payload-size-warning-signal-with-start"
	signalName := "large-signal"
	ts.worker.RegisterWorkflowWithOptions(
		func(ctx workflow.Context) (string, error) {
			var result string
			workflow.GetSignalChannel(ctx, signalName).Receive(ctx, &result)
			return result, nil
		},
		workflow.RegisterOptions{Name: wfName},
	)

	signalPayload := strings.Repeat("s", 1024)
	run, err := ts.client.SignalWithStartWorkflow(
		ctx,
		ts.T().Name(),
		signalName,
		signalPayload,
		ts.startWorkflowOptions(ts.T().Name()),
		wfName,
	)
	ts.NoError(err)

	var res string
	ts.NoError(run.Get(ctx, &res))
	ts.Equal(signalPayload, res)

	ts.assertLogContains(logger, payloadWarningMessage)
}

func (ts *PayloadLimitsTestSuite) TestPayloadSizeWarningQueryInput() {
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()

	logger := ilog.NewMemoryLogger()
	ts.ResetClientAndWorker(func(opts *client.Options) {
		opts.Logger = logger
		opts.PayloadLimits = client.PayloadLimitOptions{
			PayloadSizeWarning: 512,
		}
	}, nil)

	wfName := "payload-size-warning-query-input"
	queryName := "echo-query"
	ts.worker.RegisterWorkflowWithOptions(
		func(ctx workflow.Context) error {
			err := workflow.SetQueryHandler(ctx, queryName, func(input string) (string, error) {
				return input, nil
			})
			if err != nil {
				return err
			}
			workflow.GetSignalChannel(ctx, "finish").Receive(ctx, nil)
			return nil
		},
		workflow.RegisterOptions{Name: wfName},
	)

	run, err := ts.client.ExecuteWorkflow(
		ctx,
		ts.startWorkflowOptions(ts.T().Name()),
		wfName,
	)
	ts.NoError(err)

	queryPayload := strings.Repeat("q", 1024)
	result, err := ts.client.QueryWorkflow(ctx, run.GetID(), run.GetRunID(), queryName, queryPayload)
	ts.NoError(err)

	var res string
	ts.NoError(result.Get(&res))
	ts.Equal(queryPayload, res)

	ts.NoError(ts.client.SignalWorkflow(ctx, run.GetID(), run.GetRunID(), "finish", nil))

	ts.assertLogContains(logger, payloadWarningMessage)
}

func (ts *PayloadLimitsTestSuite) TestPayloadSizeErrorDisabledActivityResult() {
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()

	logger := ilog.NewMemoryLogger()
	ts.ResetClientAndWorker(
		func(opts *client.Options) {
			opts.Logger = logger
		},
		func(opts *worker.Options) {
			opts.DisablePayloadErrorLimit = true
		})

	wfName := "payload-size-error-disabled-activity-result"
	actName := "large-result-activity-disabled"
	ts.worker.RegisterWorkflowWithOptions(
		func(ctx workflow.Context) (s string, err error) {
			err = workflow.ExecuteActivity(
				workflow.WithActivityOptions(
					ctx,
					workflow.ActivityOptions{ScheduleToCloseTimeout: 5 * time.Second},
				),
				actName,
			).Get(ctx, &s)
			return
		},
		workflow.RegisterOptions{Name: wfName},
	)
	ts.worker.RegisterActivityWithOptions(
		func(context.Context) (string, error) {
			return strings.Repeat("a", payloadSizeErrorLimit+1000), nil
		},
		activity.RegisterOptions{Name: actName},
	)
	run, err := ts.client.ExecuteWorkflow(
		ctx,
		ts.startWorkflowOptions(ts.T().Name()),
		wfName,
	)
	ts.NoError(err)

	// With error limits disabled, the activity result is sent to server.
	// The server rejects it and the activity fails with a server-side error.
	var res string
	err = run.Get(ctx, &res)
	var workflowExecutionErr *temporal.WorkflowExecutionError
	ts.ErrorAs(err, &workflowExecutionErr)
	var activityErr *temporal.ActivityError
	ts.ErrorAs(workflowExecutionErr.Unwrap(), &activityErr)
}

func (ts *PayloadLimitsTestSuite) TestPayloadSizeErrorInboundBypass() {
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()

	logger := ilog.NewMemoryLogger()
	ts.ResetClientAndWorker(func(opts *client.Options) {
		opts.Logger = logger
		opts.PayloadLimits = client.PayloadLimitOptions{
			PayloadSizeWarning: 128,
		}
	}, nil)

	wfName := "payload-size-inbound-bypass"
	signalName := "large-inbound-signal"
	ts.worker.RegisterWorkflowWithOptions(
		func(ctx workflow.Context) (string, error) {
			var result string
			workflow.GetSignalChannel(ctx, signalName).Receive(ctx, &result)
			return result, nil
		},
		workflow.RegisterOptions{Name: wfName},
	)

	signalPayload := strings.Repeat("x", 1024)
	run, err := ts.client.ExecuteWorkflow(
		ctx,
		ts.startWorkflowOptions(ts.T().Name()),
		wfName,
	)
	ts.NoError(err)

	ts.NoError(ts.client.SignalWorkflow(ctx, run.GetID(), run.GetRunID(), signalName, signalPayload))

	var res string
	ts.NoError(run.Get(ctx, &res))
	ts.Equal(signalPayload, res)

	// Verify that only the client-side outbound warning appeared, not an error.
	ts.assertLogContains(logger, payloadWarningMessage)
	ts.False(slices.ContainsFunc(logger.Lines(), func(line string) bool {
		return strings.Contains(line, payloadErrorMessage)
	}))
}

func (ts *PayloadLimitsTestSuite) TestPayloadSizeErrorMultipleArguments() {
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()

	logger := ilog.NewMemoryLogger()
	wftFailedCh := make(chan enumspb.WorkflowTaskFailedCause, 10)
	ts.ResetClientAndWorker(func(opts *client.Options) {
		opts.Logger = logger
		addWFTFailedCapture(opts, wftFailedCh)
	}, nil)

	wfName := "payload-size-error-multi-arg"
	actName := "multi-arg-activity"
	ts.worker.RegisterWorkflowWithOptions(
		func(ctx workflow.Context) (s string, err error) {
			// Each arg is individually under the error limit, but their
			// aggregate size in the ScheduleActivityTask command's Input
			// field exceeds it. The worker outbound visitor catches this
			// and submits a WFT failure.
			arg := strings.Repeat("a", (payloadSizeErrorLimit/2)+1000)
			err = workflow.ExecuteActivity(
				workflow.WithActivityOptions(
					ctx,
					workflow.ActivityOptions{ScheduleToCloseTimeout: 5 * time.Second},
				),
				actName,
				arg, arg,
			).Get(ctx, &s)
			return
		},
		workflow.RegisterOptions{Name: wfName},
	)
	ts.worker.RegisterActivityWithOptions(
		func(ctx context.Context, a string, b string) (string, error) { return a + b, nil },
		activity.RegisterOptions{Name: actName},
	)

	run, err := ts.client.ExecuteWorkflow(
		ctx,
		ts.startWorkflowOptions(ts.T().Name()),
		wfName,
	)
	ts.NoError(err)

	ts.assertPayloadLimitWFTFailed(ctx, wftFailedCh)
	ts.NoError(ts.client.CancelWorkflow(ctx, run.GetID(), run.GetRunID()))
	ts.assertLogContains(logger, payloadErrorMessage)
}
