package test_test

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"os"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/nexus-rpc/sdk-go/nexus"
	"github.com/opentracing/opentracing-go/mocktracer"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/mock"
	"github.com/stretchr/testify/require"
	sdktrace "go.opentelemetry.io/otel/sdk/trace"
	"go.opentelemetry.io/otel/sdk/trace/tracetest"
	"go.opentelemetry.io/otel/trace"
	"go.temporal.io/api/common/v1"
	enumspb "go.temporal.io/api/enums/v1"
	historypb "go.temporal.io/api/history/v1"
	nexuspb "go.temporal.io/api/nexus/v1"
	"go.temporal.io/api/operatorservice/v1"
	"go.temporal.io/api/serviceerror"
	sdkactivity "go.temporal.io/sdk/activity"
	"go.temporal.io/sdk/client"
	"go.temporal.io/sdk/contrib/opentelemetry"
	"go.temporal.io/sdk/contrib/opentracing"
	"go.temporal.io/sdk/converter"
	"go.temporal.io/sdk/interceptor"
	"go.temporal.io/sdk/internal"
	"go.temporal.io/sdk/internal/common/metrics"
	"go.temporal.io/sdk/internal/interceptortest"
	ilog "go.temporal.io/sdk/internal/log"
	"go.temporal.io/sdk/log"
	"go.temporal.io/sdk/temporal"
	"go.temporal.io/sdk/temporalnexus"
	"go.temporal.io/sdk/test/nexusclient"
	"go.temporal.io/sdk/testsuite"
	"go.temporal.io/sdk/worker"
	"go.temporal.io/sdk/workflow"
	"google.golang.org/protobuf/proto"
)

const defaultNexusTestTimeout = 10 * time.Second

type testContext struct {
	client                               client.Client
	metricsHandler                       *metrics.CapturingHandler
	logger                               *ilog.MemoryLogger
	testConfig                           Config
	taskQueue, endpoint, endpointBaseURL string
}

type testContextOptions struct {
	clientInterceptors []interceptor.ClientInterceptor
	dataConverter      converter.DataConverter
}

type testContextOption func(opts *testContextOptions)

func withClientInterceptors(interceptors ...interceptor.ClientInterceptor) testContextOption {
	return func(opts *testContextOptions) {
		opts.clientInterceptors = append(opts.clientInterceptors, interceptors...)
	}
}

func withDataConverter(dc converter.DataConverter) testContextOption {
	return func(opts *testContextOptions) {
		opts.dataConverter = dc
	}
}

func newTestContext(t *testing.T, ctx context.Context, optionFuncs ...testContextOption) *testContext {
	options := &testContextOptions{}
	for _, opt := range optionFuncs {
		opt(options)
	}

	clientBase := ConfigAndClientSuiteBase{}
	clientBase.initConfig()
	config := clientBase.config
	require.NoError(t, WaitForTCP(time.Minute, config.ServiceAddr))

	metricsHandler := metrics.NewCapturingHandler()
	logger := ilog.NewMemoryLogger()
	var historyClient client.Client
	c, err := clientBase.newDefaultClientContext(ctx, func(clientOptions *client.Options) {
		clientOptions.Logger = logger
		clientOptions.MetricsHandler = metricsHandler
		clientOptions.Interceptors = options.clientInterceptors
		clientOptions.DataConverter = options.dataConverter
		observeNexusHistoryClient(t, clientOptions, func() client.Client { return historyClient })
	})
	require.NoError(t, err)
	historyClient = c

	taskQueue := "sdk-go-nexus-test-tq-" + uuid.NewString()
	endpoint := "sdk-go-nexus-test-ep-" + uuid.NewString()
	res, err := c.OperatorService().CreateNexusEndpoint(ctx, &operatorservice.CreateNexusEndpointRequest{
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

	scheme := "http"
	if config.TLS != nil {
		scheme = "https"
	}
	endpointBaseURL := scheme + "://" + config.ServiceHTTPAddr + res.Endpoint.UrlPrefix

	tc := &testContext{
		client:          c,
		testConfig:      config,
		metricsHandler:  metricsHandler,
		logger:          logger,
		taskQueue:       taskQueue,
		endpoint:        endpoint,
		endpointBaseURL: endpointBaseURL,
	}

	return tc
}

func (tc *testContext) newNexusClient(t *testing.T, service string) *nexusclient.HTTPClient {
	httpClient := http.Client{
		Transport: &http.Transport{
			TLSClientConfig: tc.testConfig.TLS,
		},
	}
	nc, err := nexusclient.NewHTTPClient(nexusclient.HTTPClientOptions{
		BaseURL: tc.endpointBaseURL,
		Service: service,
		HTTPCaller: func(r *http.Request) (*http.Response, error) {
			attempt := 0
			for {
				attempt++
				res, err := httpClient.Do(r)
				// Give the endpoint configuration some time to propagate in the frontend.
				// This should not take more than a few milliseconds.
				// TODO(bergundy): Remove this once the server supports cache read through for unknown endpoints.
				if attempt < 10 && err == nil && res.StatusCode == http.StatusNotFound {
					time.Sleep(time.Millisecond * 100)
					continue
				}
				return res, err
			}
		},
	})
	require.NoError(t, err)
	return nc
}

func (tc *testContext) requireTaskQueueTimer(t *assert.CollectT, metric string) {
	assert.True(t, slices.ContainsFunc(tc.metricsHandler.Timers(), func(ct *metrics.CapturedTimer) bool {
		return ct.Name == metric && ct.Tags[metrics.TaskQueueTagName] == tc.taskQueue
	}))
}

func (tc *testContext) requireTimer(t *assert.CollectT, metric, service, operation string) {
	assert.True(t, slices.ContainsFunc(tc.metricsHandler.Timers(), func(ct *metrics.CapturedTimer) bool {
		return ct.Name == metric &&
			ct.Tags[metrics.TaskQueueTagName] == tc.taskQueue &&
			ct.Tags[metrics.NexusServiceTagName] == service &&
			ct.Tags[metrics.NexusOperationTagName] == operation
	}))
}

func (tc *testContext) requireFailureCounter(t *assert.CollectT, service, operation, failureType string) {
	assert.True(t, slices.ContainsFunc(tc.metricsHandler.Counters(), func(ct *metrics.CapturedCounter) bool {
		return ct.Name == metrics.NexusTaskExecutionFailedCounter &&
			ct.Tags[metrics.NexusServiceTagName] == service &&
			ct.Tags[metrics.NexusOperationTagName] == operation &&
			ct.Tags[metrics.FailureReasonTagName] == failureType
	}))
}

func (tc *testContext) requireLogTags(t *assert.CollectT, message, service, operation string) {
	assert.True(t, slices.ContainsFunc(tc.logger.Lines(), func(line string) bool {
		return strings.Contains(line, message) &&
			strings.Contains(line, "NexusService") &&
			strings.Contains(line, service) &&
			strings.Contains(line, "NexusOperation") &&
			strings.Contains(line, operation)
	}))
}

var syncOp = nexus.NewSyncOperation("sync-op", func(ctx context.Context, s string, o nexus.StartOperationOptions) (string, error) {
	switch s {
	case "ok":
		// Verify options are properly propagated.
		if _, ok := ctx.Deadline(); !ok {
			return "", nexus.HandlerErrorf(nexus.HandlerErrorTypeBadRequest, "expected context deadline to be set")
		}
		if o.RequestID != "test-request-id" {
			return "", nexus.HandlerErrorf(nexus.HandlerErrorTypeBadRequest, "invalid request ID, got: %v", o.RequestID)
		}
		if o.Header.Get("test") != "ok" {
			return "", nexus.HandlerErrorf(nexus.HandlerErrorTypeBadRequest, "invalid test header, got: %v", o.Header.Get("test"))
		}
		if o.CallbackURL != "http://localhost/test" {
			return "", nexus.HandlerErrorf(nexus.HandlerErrorTypeBadRequest, "invalid test callback URL, got: %v", o.CallbackURL)
		}
		if o.CallbackHeader.Get("test") != "ok" {
			return "", nexus.HandlerErrorf(nexus.HandlerErrorTypeBadRequest, "invalid test callback header, got: %v", o.CallbackHeader.Get("test"))
		}
		return s, nil
	case "fail":
		return "", nexus.NewOperationFailedError("fail")
	case "fmt-errorf":
		return "", fmt.Errorf("arbitrary error message")
	case "handlererror":
		return "", &nexus.HandlerError{
			Type:  nexus.HandlerErrorTypeBadRequest,
			Cause: errors.New(s),
		}
	case "already-started":
		return "", serviceerror.NewWorkflowExecutionAlreadyStarted("faking workflow already started", "dont-care", "dont-care")
	case "retryable-application-error":
		return "", temporal.NewApplicationError("fake app error for test", "FakeTestError")
	case "non-retryable-application-error":
		return "", temporal.NewApplicationErrorWithOptions("fake app error for test", "FakeTestError", temporal.ApplicationErrorOptions{
			NonRetryable: true,
		})
	case "timeout":
		<-ctx.Done()
		return "", ctx.Err()
	case "panic":
		panic("panic requested")
	}
	return "", nil
})

func waitForCancelWorkflow(ctx workflow.Context, ownID string) (string, error) {
	return "", workflow.Await(ctx, func() bool { return false })
}

var workflowOp = temporalnexus.NewWorkflowRunOperation(
	"workflow-op",
	waitForCancelWorkflow,
	func(ctx context.Context, id string, soo nexus.StartOperationOptions) (client.StartWorkflowOptions, error) {
		return client.StartWorkflowOptions{ID: id}, nil
	},
)

func TestNexusSyncOperation(t *testing.T) {
	skipOnCloud(t, cloudRequiresLocalServer, "creates Nexus endpoints through Operator Service and uses the local HTTP frontend")
	ctx, cancel := context.WithTimeout(context.Background(), defaultNexusTestTimeout)
	defer cancel()

	tc := newTestContext(t, ctx)

	w := worker.New(tc.client, tc.taskQueue, worker.Options{})
	service := nexus.NewService("test")
	require.NoError(t, service.Register(syncOp))
	w.RegisterNexusService(service)
	require.NoError(t, w.Start())
	t.Cleanup(w.Stop)

	nc := tc.newNexusClient(t, service.Name)

	t.Run("ok", func(t *testing.T) {
		tc.metricsHandler.Clear()
		result, err := nexusclient.ExecuteOperation(ctx, nc, syncOp, "ok", nexus.StartOperationOptions{
			RequestID:      "test-request-id",
			Header:         nexus.Header{"test": "ok"},
			CallbackURL:    "http://localhost/test",
			CallbackHeader: nexus.Header{"test": "ok"},
		})
		require.NoError(t, err)
		require.Equal(t, "ok", result)

		require.EventuallyWithT(t, func(t *assert.CollectT) {
			tc.requireTaskQueueTimer(t, metrics.NexusTaskScheduleToStartLatency)
			tc.requireTimer(t, metrics.NexusTaskEndToEndLatency, service.Name, syncOp.Name())
			tc.requireTimer(t, metrics.NexusTaskExecutionLatency, service.Name, syncOp.Name())
		}, time.Second*3, time.Millisecond*100)
	})

	t.Run("fail", func(t *testing.T) {
		tc.metricsHandler.Clear()
		_, err := nexusclient.ExecuteOperation(ctx, nc, syncOp, "fail", nexus.StartOperationOptions{})
		var opErr *nexus.OperationError
		require.ErrorAs(t, err, &opErr)
		require.Equal(t, nexus.OperationStateFailed, opErr.State)
		require.Equal(t, "fail", opErr.Cause.Error())

		require.EventuallyWithT(t, func(t *assert.CollectT) {
			tc.requireTaskQueueTimer(t, metrics.NexusTaskScheduleToStartLatency)
			tc.requireTimer(t, metrics.NexusTaskEndToEndLatency, service.Name, syncOp.Name())
			tc.requireTimer(t, metrics.NexusTaskExecutionLatency, service.Name, syncOp.Name())
			tc.requireFailureCounter(t, service.Name, syncOp.Name(), "operation_failed")
		}, time.Second*3, time.Millisecond*100)
	})

	t.Run("fmt-errorf", func(t *testing.T) {
		tc.metricsHandler.Clear()
		_, err := nexusclient.ExecuteOperation(ctx, nc, syncOp, "fmt-errorf", nexus.StartOperationOptions{})
		var handlerErr *nexus.HandlerError
		require.ErrorAs(t, err, &handlerErr)
		require.Equal(t, nexus.HandlerErrorTypeInternal, handlerErr.Type)
		require.Contains(t, handlerErr.Cause.Error(), "arbitrary error message")

		require.EventuallyWithT(t, func(t *assert.CollectT) {
			tc.requireTaskQueueTimer(t, metrics.NexusTaskScheduleToStartLatency)
			tc.requireTimer(t, metrics.NexusTaskEndToEndLatency, service.Name, syncOp.Name())
			tc.requireTimer(t, metrics.NexusTaskExecutionLatency, service.Name, syncOp.Name())
			tc.requireFailureCounter(t, service.Name, syncOp.Name(), "handler_error_INTERNAL")
		}, time.Second*3, time.Millisecond*100)
	})

	t.Run("handlererror", func(t *testing.T) {
		_, err := nexusclient.ExecuteOperation(ctx, nc, syncOp, "handlererror", nexus.StartOperationOptions{})
		var handlerErr *nexus.HandlerError
		require.ErrorAs(t, err, &handlerErr)
		require.Equal(t, nexus.HandlerErrorTypeBadRequest, handlerErr.Type)
		require.Contains(t, handlerErr.Cause.Error(), "handlererror")

		require.EventuallyWithT(t, func(t *assert.CollectT) {
			tc.requireTaskQueueTimer(t, metrics.NexusTaskScheduleToStartLatency)
			tc.requireTimer(t, metrics.NexusTaskEndToEndLatency, service.Name, syncOp.Name())
			tc.requireTimer(t, metrics.NexusTaskExecutionLatency, service.Name, syncOp.Name())
			tc.requireFailureCounter(t, service.Name, syncOp.Name(), "handler_error_BAD_REQUEST")
		}, time.Second*3, time.Millisecond*100)
	})

	t.Run("already-started", func(t *testing.T) {
		_, err := nexusclient.ExecuteOperation(ctx, nc, syncOp, "already-started", nexus.StartOperationOptions{})
		var handlerErr *nexus.HandlerError
		require.ErrorAs(t, err, &handlerErr)
		require.Equal(t, nexus.HandlerErrorTypeInternal, handlerErr.Type)
		if os.Getenv("DISABLE_SERVER_1_27_TESTS") == "" {
			require.Equal(t, nexus.HandlerErrorRetryBehaviorNonRetryable, handlerErr.RetryBehavior)
		}
		require.Contains(t, handlerErr.Cause.Error(), "faking workflow already started")

		require.EventuallyWithT(t, func(t *assert.CollectT) {
			tc.requireTaskQueueTimer(t, metrics.NexusTaskScheduleToStartLatency)
			tc.requireTimer(t, metrics.NexusTaskEndToEndLatency, service.Name, syncOp.Name())
			tc.requireTimer(t, metrics.NexusTaskExecutionLatency, service.Name, syncOp.Name())
			tc.requireFailureCounter(t, service.Name, syncOp.Name(), "handler_error_BAD_REQUEST")
		}, time.Second*3, time.Millisecond*100)
	})

	t.Run("retryable-application-error", func(t *testing.T) {
		_, err := nexusclient.ExecuteOperation(ctx, nc, syncOp, "retryable-application-error", nexus.StartOperationOptions{})
		var handlerErr *nexus.HandlerError
		require.ErrorAs(t, err, &handlerErr)
		require.Equal(t, nexus.HandlerErrorTypeInternal, handlerErr.Type)
		require.Contains(t, handlerErr.Cause.Error(), "fake app error for test")

		require.EventuallyWithT(t, func(t *assert.CollectT) {
			tc.requireTaskQueueTimer(t, metrics.NexusTaskScheduleToStartLatency)
			tc.requireTimer(t, metrics.NexusTaskEndToEndLatency, service.Name, syncOp.Name())
			tc.requireTimer(t, metrics.NexusTaskExecutionLatency, service.Name, syncOp.Name())
			tc.requireFailureCounter(t, service.Name, syncOp.Name(), "handler_error_INTERNAL")
		}, time.Second*3, time.Millisecond*100)
	})

	t.Run("non-retryable-application-error", func(t *testing.T) {
		_, err := nexusclient.ExecuteOperation(ctx, nc, syncOp, "non-retryable-application-error", nexus.StartOperationOptions{})
		var handlerErr *nexus.HandlerError
		require.ErrorAs(t, err, &handlerErr)
		require.Equal(t, nexus.HandlerErrorTypeInternal, handlerErr.Type)
		if os.Getenv("DISABLE_SERVER_1_27_TESTS") == "" {
			require.Equal(t, nexus.HandlerErrorRetryBehaviorNonRetryable, handlerErr.RetryBehavior)
		}
		require.Contains(t, handlerErr.Cause.Error(), "fake app error for test")

		require.EventuallyWithT(t, func(t *assert.CollectT) {
			tc.requireTaskQueueTimer(t, metrics.NexusTaskScheduleToStartLatency)
			tc.requireTimer(t, metrics.NexusTaskEndToEndLatency, service.Name, syncOp.Name())
			tc.requireTimer(t, metrics.NexusTaskExecutionLatency, service.Name, syncOp.Name())
			tc.requireFailureCounter(t, service.Name, syncOp.Name(), "handler_error_BAD_REQUEST")
		}, time.Second*3, time.Millisecond*100)
	})

	t.Run("panic", func(t *testing.T) {
		_, err := nexusclient.ExecuteOperation(ctx, nc, syncOp, "panic", nexus.StartOperationOptions{})
		var handlerErr *nexus.HandlerError
		require.ErrorAs(t, err, &handlerErr)
		require.Equal(t, nexus.HandlerErrorTypeInternal, handlerErr.Type)
		require.Contains(t, handlerErr.Cause.Error(), "panic: panic requested")

		require.EventuallyWithT(t, func(t *assert.CollectT) {
			tc.requireTaskQueueTimer(t, metrics.NexusTaskScheduleToStartLatency)
			tc.requireTimer(t, metrics.NexusTaskEndToEndLatency, service.Name, syncOp.Name())
			tc.requireTimer(t, metrics.NexusTaskExecutionLatency, service.Name, syncOp.Name())
			tc.requireFailureCounter(t, service.Name, syncOp.Name(), "handler_error_INTERNAL")
		}, time.Second*3, time.Millisecond*100)
	})

	t.Run("timeout", func(t *testing.T) {
		_, err := nexusclient.ExecuteOperation(ctx, nc, syncOp, "timeout", nexus.StartOperationOptions{
			// Force shorter timeout to speed up the test and get a response back.
			Header: nexus.Header{nexus.HeaderRequestTimeout: "5s"},
		})
		var handlerErr *nexus.HandlerError
		require.ErrorAs(t, err, &handlerErr)
		require.Equal(t, nexus.HandlerErrorTypeUpstreamTimeout, handlerErr.Type)

		require.EventuallyWithT(t, func(t *assert.CollectT) {
			tc.requireTaskQueueTimer(t, metrics.NexusTaskScheduleToStartLatency)
			// NOTE metrics.NexusTaskEndToEndLatency isn't recorded on timeouts.
			tc.requireTimer(t, metrics.NexusTaskExecutionLatency, service.Name, syncOp.Name())
			tc.requireFailureCounter(t, service.Name, syncOp.Name(), "timeout")
		}, time.Second*3, time.Millisecond*100)
	})
}

func TestNexusWorkflowRunOperation(t *testing.T) {
	exportHistory(t, historyCorpusNexusRunFactory)
	skipOnCloud(t, cloudRequiresLocalServer, "creates Nexus endpoints through Operator Service and uses the local HTTP frontend")
	ctx, cancel := context.WithTimeout(context.Background(), defaultNexusTestTimeout)
	defer cancel()
	tc := newTestContext(t, ctx)

	w := worker.New(tc.client, tc.taskQueue, worker.Options{})
	service := nexus.NewService("test")
	require.NoError(t, service.Register(syncOp, workflowOp))
	w.RegisterNexusService(service)
	w.RegisterWorkflow(waitForCancelWorkflow)
	require.NoError(t, w.Start())
	t.Cleanup(w.Stop)

	nc := tc.newNexusClient(t, service.Name)

	link := &common.Link_WorkflowEvent{
		Namespace:  tc.testConfig.Namespace,
		WorkflowId: "caller-wf-id",
		RunId:      "caller-run-id",
		Reference: &common.Link_WorkflowEvent_EventRef{
			EventRef: &common.Link_WorkflowEvent_EventReference{
				EventType: enumspb.EVENT_TYPE_NEXUS_OPERATION_SCHEDULED,
			},
		},
	}

	workflowID := "nexus-handler-workflow-" + uuid.NewString()
	result, err := nexusclient.StartOperation(ctx, nc, workflowOp, workflowID, nexus.StartOperationOptions{
		CallbackURL:    "http://localhost/test",
		CallbackHeader: nexus.Header{"test": "ok"},
		Links:          []nexus.Link{temporalnexus.ConvertLinkWorkflowEventToNexusLink(link)},
	})
	require.NoError(t, err)
	require.NotNil(t, result.Pending)
	handle := result.Pending
	require.NotEmpty(t, handle.Token)
	desc, err := tc.client.DescribeWorkflowExecution(ctx, workflowID, "")
	require.NoError(t, err)

	require.Equal(t, 1, len(desc.Callbacks))
	callback, ok := desc.Callbacks[0].Callback.Variant.(*common.Callback_Nexus_)
	require.True(t, ok)
	require.Equal(t, "http://localhost/test", callback.Nexus.Url)
	require.Subset(t, callback.Nexus.Header, map[string]string{"test": "ok"})

	iter := tc.client.GetWorkflowHistory(ctx, workflowID, "", false, enumspb.HISTORY_EVENT_FILTER_TYPE_ALL_EVENT)
	for iter.HasNext() {
		event, err := iter.Next()
		require.NoError(t, err)
		if event.GetEventType() == enumspb.EVENT_TYPE_WORKFLOW_EXECUTION_STARTED {
			completionCallbacks := event.GetWorkflowExecutionStartedEventAttributes().GetCompletionCallbacks()
			require.Len(t, completionCallbacks, 1)
			require.Len(t, completionCallbacks[0].GetLinks(), 1)
			require.True(t, proto.Equal(link, completionCallbacks[0].GetLinks()[0].GetWorkflowEvent()))
			break
		}
	}

	run := tc.client.GetWorkflow(ctx, workflowID, "")
	require.NoError(t, handle.Cancel(ctx, nexus.CancelOperationOptions{}))
	require.ErrorContains(t, run.Get(ctx, nil), "canceled")
}

func TestOperationSummary(t *testing.T) {
	skipOnCloud(t, cloudRequiresProvisioning, "creates a Nexus endpoint through Operator Service")
	ctx, cancel := context.WithTimeout(context.Background(), defaultNexusTestTimeout)
	defer cancel()
	tc := newTestContext(t, ctx)

	op := nexus.NewSyncOperation("op", func(ctx context.Context, outcome string, o nexus.StartOperationOptions) (string, error) {
		return outcome, nil
	})

	wf := func(ctx workflow.Context, outcome string) error {
		c := workflow.NewNexusClient(tc.endpoint, "test")
		fut := c.ExecuteOperation(ctx, op, outcome, workflow.NexusOperationOptions{
			Summary: "nexus operation summary",
		})
		var res string

		var exec workflow.NexusOperationExecution
		if err := fut.GetNexusOperationExecution().Get(ctx, &exec); err != nil && outcome == "successful" {
			return fmt.Errorf("expected start to succeed: %w", err)
		}
		if exec.OperationToken != "" {
			return fmt.Errorf("expected empty operation ID")
		}
		if err := fut.Get(ctx, &res); err != nil {
			return err
		}
		// If the operation didn't fail the only expected result is "successful".
		if res != "successful" {
			return fmt.Errorf("unexpected result: %v", res)
		}
		return nil
	}

	w := worker.New(tc.client, tc.taskQueue, worker.Options{})
	service := nexus.NewService("test")
	require.NoError(t, service.Register(op))
	w.RegisterNexusService(service)
	w.RegisterWorkflow(wf)
	require.NoError(t, w.Start())
	t.Cleanup(w.Stop)

	run, err := tc.client.ExecuteWorkflow(ctx, client.StartWorkflowOptions{
		TaskQueue: tc.taskQueue,
		// The endpoint registry may take a bit to propagate to the history service, use a shorter workflow task
		// timeout to speed up the attempts.
		WorkflowTaskTimeout: time.Second,
	}, wf, "successful")
	require.NoError(t, err)
	require.NoError(t, run.Get(ctx, nil))

	iter := tc.client.GetWorkflowHistory(ctx, run.GetID(), "", false, enumspb.HISTORY_EVENT_FILTER_TYPE_ALL_EVENT)
	var nexusScheduledWorkflowEvent *historypb.HistoryEvent
	for iter.HasNext() {
		event, err := iter.Next()
		require.NoError(t, err)
		if event.GetNexusOperationScheduledEventAttributes() != nil {
			require.Nil(t, nexusScheduledWorkflowEvent)
			nexusScheduledWorkflowEvent = event
		}
	}

	require.NotNil(t, nexusScheduledWorkflowEvent)
	var str string
	require.NoError(t, converter.GetDefaultDataConverter().FromPayload(
		nexusScheduledWorkflowEvent.UserMetadata.Summary, &str))
	require.Equal(t, "nexus operation summary", str)
}

func TestOperationInfo(t *testing.T) {
	skipOnCloud(t, cloudRequiresProvisioning, "creates a Nexus endpoint through Operator Service")
	ctx, cancel := context.WithTimeout(context.Background(), defaultNexusTestTimeout)
	defer cancel()
	tc := newTestContext(t, ctx)

	op := nexus.NewSyncOperation("op", func(ctx context.Context, outcome string, o nexus.StartOperationOptions) (string, error) {
		info := temporalnexus.GetOperationInfo(ctx)
		return info.Endpoint + ":" + info.Namespace + ":" + info.TaskQueue, nil
	})

	wf := func(ctx workflow.Context, outcome string) (string, error) {
		c := workflow.NewNexusClient(tc.endpoint, "test")
		fut := c.ExecuteOperation(ctx, op, outcome, workflow.NexusOperationOptions{})
		var res string

		var exec workflow.NexusOperationExecution
		if err := fut.GetNexusOperationExecution().Get(ctx, &exec); err != nil && outcome == "successful" {
			return "", fmt.Errorf("expected start to succeed: %w", err)
		}
		if exec.OperationToken != "" {
			return "", fmt.Errorf("expected empty operation ID")
		}
		if err := fut.Get(ctx, &res); err != nil {
			return "", err
		}
		return res, nil
	}

	w := worker.New(tc.client, tc.taskQueue, worker.Options{})
	service := nexus.NewService("test")
	require.NoError(t, service.Register(op))
	w.RegisterNexusService(service)
	w.RegisterWorkflow(wf)
	require.NoError(t, w.Start())
	t.Cleanup(w.Stop)

	run, err := tc.client.ExecuteWorkflow(ctx, client.StartWorkflowOptions{
		TaskQueue: tc.taskQueue,
		// The endpoint registry may take a bit to propagate to the history service, use a shorter workflow task
		// timeout to speed up the attempts.
		WorkflowTaskTimeout: time.Second,
	}, wf, "successful")
	require.NoError(t, err)
	var result string
	require.NoError(t, run.Get(ctx, &result))
	require.Equal(t, tc.endpoint+":"+tc.testConfig.Namespace+":"+tc.taskQueue, result)
}

func TestSyncOperationFromWorkflow(t *testing.T) {
	skipOnCloud(t, cloudRequiresProvisioning, "creates a Nexus endpoint through Operator Service")
	testCases := []struct {
		name                       string
		disableTemporalFailureResp bool
	}{
		{
			name:                       "WithTemporalFailureResponses",
			disableTemporalFailureResp: false,
		},
		{
			name:                       "WithoutTemporalFailureResponses",
			disableTemporalFailureResp: true,
		},
	}

	for _, tc := range testCases {
		t.Run(tc.name, func(t *testing.T) {
			if !tc.disableTemporalFailureResp && os.Getenv("DISABLE_NEW_NEXUS_ERROR_FORMAT_TESTS") != "" {
				t.SkipNow()
			}
			// Set the debug flag for this test case
			internal.SetDebugDisableTemporalFailureResponses(tc.disableTemporalFailureResp)
			defer internal.SetDebugDisableTemporalFailureResponses(false)

			runSyncOperationFromWorkflowTest(t, !tc.disableTemporalFailureResp)
		})
	}
}

// unwrapLegacyOperationError strips the OperationError wrapper that servers since temporalio/temporal#11852 add
// around failures from handlers that don't send Temporal failures. Older servers pass the handler's failure through.
func unwrapLegacyOperationError(err error) error {
	var appErr *temporal.ApplicationError
	if errors.As(err, &appErr) && appErr.Type() == "OperationError" {
		return appErr.Unwrap()
	}
	return err
}

func runSyncOperationFromWorkflowTest(t *testing.T, temporalFailureResp bool) {
	ctx, cancel := context.WithTimeout(context.Background(), defaultNexusTestTimeout)
	defer cancel()
	tc := newTestContext(t, ctx)

	testTimerName := "user-timer"
	op := nexus.NewSyncOperation("op", func(ctx context.Context, outcome string, o nexus.StartOperationOptions) (string, error) {
		require.NotPanicsf(t, func() {
			temporalnexus.GetClient(ctx)
		}, "Failed to get client from operation context.")

		mh := temporalnexus.GetMetricsHandler(ctx)
		mh.Timer(testTimerName).Record(time.Second)

		l := temporalnexus.GetLogger(ctx)
		l.Info(outcome)

		switch outcome {
		case "successful":
			return outcome, nil
		case "operation-plain-error":
			return "", nexus.NewOperationFailedError("failed for test")
		case "operation-app-error":
			return "", &nexus.OperationError{
				State:   nexus.OperationStateFailed,
				Message: "failed with app error",
				Cause:   temporal.NewApplicationError("failed with app error", "TestType", "foo"),
			}
		case "operation-failed-with-message-and-cause":
			return "", &nexus.OperationError{
				Message: "operation failed with additional context",
				Cause:   temporal.NewApplicationError("underlying error", "UnderlyingType", "bar"),
				State:   nexus.OperationStateFailed,
			}
		case "handler-plain-error":
			return "", nexus.HandlerErrorf(nexus.HandlerErrorTypeBadRequest, "bad request")
		case "handler-app-error":
			return "", &nexus.HandlerError{
				Type:  nexus.HandlerErrorTypeBadRequest,
				Cause: temporal.NewApplicationError("failed with app error", "TestType", "foo"),
			}
		case "canceled":
			return "", nexus.NewOperationCanceledError("canceled for test")
		case "canceled-with-message-and-cause":
			return "", &nexus.OperationError{
				Message: "operation canceled with additional context",
				Cause:   temporal.NewApplicationError("underlying error", "UnderlyingType", "baz"),
				State:   nexus.OperationStateCanceled,
			}
		case "operation-error-nil-cause":
			return "", &nexus.OperationError{
				State:   nexus.OperationStateFailed,
				Message: "failed without underlying cause",
				Cause:   nil,
			}
		case "operation-error-only-cause":
			return "", &nexus.OperationError{
				State: nexus.OperationStateFailed,
				Cause: temporal.NewApplicationError("only cause", "CauseType", "detail"),
			}
		case "operation-error-nested-causes":
			innerErr := temporal.NewApplicationError("inner error", "InnerType", "inner-detail")
			middleErr := temporal.NewApplicationErrorWithCause("middle error", "MiddleType", innerErr)
			return "", &nexus.OperationError{
				State:   nexus.OperationStateFailed,
				Message: "outer error",
				Cause:   middleErr,
			}
		case "canceled-with-message-no-cause":
			return "", &nexus.OperationError{
				State:   nexus.OperationStateCanceled,
				Message: "canceled without underlying cause",
				Cause:   nil,
			}
		default:
			panic(fmt.Errorf("unexpected outcome: %s", outcome))
		}
	})

	wf := func(ctx workflow.Context, outcome string) error {
		c := workflow.NewNexusClient(tc.endpoint, "test")
		fut := c.ExecuteOperation(ctx, op, outcome, workflow.NexusOperationOptions{})
		var res string

		var exec workflow.NexusOperationExecution
		if err := fut.GetNexusOperationExecution().Get(ctx, &exec); err != nil && outcome == "successful" {
			return fmt.Errorf("expected start to succeed: %w", err)
		}
		if exec.OperationToken != "" {
			return fmt.Errorf("expected empty operation ID")
		}
		if err := fut.Get(ctx, &res); err != nil {
			return err
		}
		// If the operation didn't fail the only expected result is "successful".
		if res != "successful" {
			return fmt.Errorf("unexpected result: %v", res)
		}
		return nil
	}

	w := worker.New(tc.client, tc.taskQueue, worker.Options{})
	service := nexus.NewService("test")
	require.NoError(t, service.Register(op))
	w.RegisterNexusService(service)
	w.RegisterWorkflow(wf)
	require.NoError(t, w.Start())
	t.Cleanup(w.Stop)

	t.Run("OpSuccessful", func(t *testing.T) {
		tc.metricsHandler.Clear()
		run, err := tc.client.ExecuteWorkflow(ctx, client.StartWorkflowOptions{
			TaskQueue: tc.taskQueue,
			// The endpoint registry may take a bit to propagate to the history service, use a shorter workflow task
			// timeout to speed up the attempts.
			WorkflowTaskTimeout: time.Second,
		}, wf, "successful")
		require.NoError(t, err)
		require.NoError(t, run.Get(ctx, nil))
		require.EventuallyWithT(t, func(t *assert.CollectT) {
			tc.requireTimer(t, testTimerName, service.Name, op.Name())
			tc.requireLogTags(t, "successful", service.Name, op.Name())
		}, time.Second*3, time.Millisecond*100)
	})

	t.Run("OpFailedPlainError", func(t *testing.T) {
		tc.metricsHandler.Clear()
		run, err := tc.client.ExecuteWorkflow(ctx, client.StartWorkflowOptions{
			TaskQueue: tc.taskQueue,
			// The endpoint registry may take a bit to propagate to the history service, use a shorter workflow task
			// timeout to speed up the attempts.
			WorkflowTaskTimeout: time.Second,
		}, wf, "operation-plain-error")
		require.NoError(t, err)
		var execErr *temporal.WorkflowExecutionError
		err = run.Get(ctx, nil)
		require.ErrorAs(t, err, &execErr)
		var opErr *temporal.NexusOperationError
		err = execErr.Unwrap()
		require.ErrorAs(t, err, &opErr)
		require.Equal(t, tc.endpoint, opErr.Endpoint)
		require.Equal(t, "test", opErr.Service)
		require.Equal(t, op.Name(), opErr.Operation)
		require.Equal(t, "", opErr.OperationToken)
		require.Equal(t, "nexus operation completed unsuccessfully", opErr.Message)
		require.Greater(t, opErr.ScheduledEventID, int64(0))
		err = opErr.Unwrap()
		var appErr *temporal.ApplicationError
		require.ErrorAs(t, err, &appErr)
		if temporalFailureResp {
			require.Equal(t, "", appErr.Message())
		}
		require.EventuallyWithT(t, func(t *assert.CollectT) {
			tc.requireTimer(t, testTimerName, service.Name, op.Name())
			tc.requireLogTags(t, "operation-plain-error", service.Name, op.Name())
		}, time.Second*3, time.Millisecond*100)
	})

	t.Run("OpFailedAppError", func(t *testing.T) {
		tc.metricsHandler.Clear()
		run, err := tc.client.ExecuteWorkflow(ctx, client.StartWorkflowOptions{
			TaskQueue: tc.taskQueue,
			// The endpoint registry may take a bit to propagate to the history service, use a shorter workflow task
			// timeout to speed up the attempts.
			WorkflowTaskTimeout: time.Second,
		}, wf, "operation-app-error")
		require.NoError(t, err)
		var execErr *temporal.WorkflowExecutionError
		err = run.Get(ctx, nil)
		require.ErrorAs(t, err, &execErr)
		var opErr *temporal.NexusOperationError
		err = execErr.Unwrap()
		require.ErrorAs(t, err, &opErr)
		require.Equal(t, tc.endpoint, opErr.Endpoint)
		require.Equal(t, "test", opErr.Service)
		require.Equal(t, op.Name(), opErr.Operation)
		require.Equal(t, "", opErr.OperationToken)
		require.Equal(t, "nexus operation completed unsuccessfully", opErr.Message)
		require.Greater(t, opErr.ScheduledEventID, int64(0))
		err = opErr.Unwrap()
		var appErr *temporal.ApplicationError
		if temporalFailureResp {
			require.ErrorAs(t, err, &appErr)
			require.Equal(t, "failed with app error", appErr.Message())
			require.Equal(t, "OperationError", appErr.Type())
			err = appErr.Unwrap()
		} else {
			err = unwrapLegacyOperationError(err)
		}
		require.ErrorAs(t, err, &appErr)
		require.Equal(t, "failed with app error", appErr.Message())
		require.Equal(t, "TestType", appErr.Type())
		var detail string
		require.NoError(t, appErr.Details(&detail))
		require.Equal(t, "foo", detail)
		require.EventuallyWithT(t, func(t *assert.CollectT) {
			tc.requireTimer(t, testTimerName, service.Name, op.Name())
			tc.requireLogTags(t, "operation-app-error", service.Name, op.Name())
		}, time.Second*3, time.Millisecond*100)
	})

	t.Run("OpHandlerPlainError", func(t *testing.T) {
		tc.metricsHandler.Clear()
		run, err := tc.client.ExecuteWorkflow(ctx, client.StartWorkflowOptions{
			TaskQueue: tc.taskQueue,
			// The endpoint registry may take a bit to propagate to the history service, use a shorter workflow task
			// timeout to speed up the attempts.
			WorkflowTaskTimeout: time.Second,
		}, wf, "handler-plain-error")
		require.NoError(t, err)
		var execErr *temporal.WorkflowExecutionError
		err = run.Get(ctx, nil)
		require.ErrorAs(t, err, &execErr)
		var opErr *temporal.NexusOperationError
		err = execErr.Unwrap()
		require.ErrorAs(t, err, &opErr)
		require.Equal(t, tc.endpoint, opErr.Endpoint)
		require.Equal(t, "test", opErr.Service)
		require.Equal(t, op.Name(), opErr.Operation)
		require.Equal(t, "", opErr.OperationToken)
		require.Equal(t, "nexus operation completed unsuccessfully", opErr.Message)
		require.Greater(t, opErr.ScheduledEventID, int64(0))
		err = opErr.Unwrap()
		var handlerErr *nexus.HandlerError
		require.ErrorAs(t, err, &handlerErr)
		require.Equal(t, nexus.HandlerErrorTypeBadRequest, handlerErr.Type)
		var appErr *temporal.ApplicationError
		require.ErrorAs(t, handlerErr.Cause, &appErr)
		require.Equal(t, "bad request", appErr.Message())
		require.EventuallyWithT(t, func(t *assert.CollectT) {
			tc.requireTimer(t, testTimerName, service.Name, op.Name())
			tc.requireLogTags(t, "handler-plain-error", service.Name, op.Name())
		}, time.Second*3, time.Millisecond*100)
	})

	t.Run("OpHandlerAppError", func(t *testing.T) {
		tc.metricsHandler.Clear()
		run, err := tc.client.ExecuteWorkflow(ctx, client.StartWorkflowOptions{
			TaskQueue: tc.taskQueue,
			// The endpoint registry may take a bit to propagate to the history service, use a shorter workflow task
			// timeout to speed up the attempts.
			WorkflowTaskTimeout: time.Second,
		}, wf, "handler-app-error")
		require.NoError(t, err)
		var execErr *temporal.WorkflowExecutionError
		err = run.Get(ctx, nil)
		require.ErrorAs(t, err, &execErr)
		var opErr *temporal.NexusOperationError
		err = execErr.Unwrap()
		require.ErrorAs(t, err, &opErr)
		require.Equal(t, tc.endpoint, opErr.Endpoint)
		require.Equal(t, "test", opErr.Service)
		require.Equal(t, op.Name(), opErr.Operation)
		require.Equal(t, "", opErr.OperationToken)
		require.Equal(t, "nexus operation completed unsuccessfully", opErr.Message)
		require.Greater(t, opErr.ScheduledEventID, int64(0))
		err = opErr.Unwrap()
		var handlerErr *nexus.HandlerError
		require.ErrorAs(t, err, &handlerErr)
		require.Equal(t, nexus.HandlerErrorTypeBadRequest, handlerErr.Type)
		var appErr *temporal.ApplicationError
		require.ErrorAs(t, handlerErr.Cause, &appErr)
		require.Equal(t, "failed with app error", appErr.Message())
		require.Equal(t, "TestType", appErr.Type())
		var detail string
		require.NoError(t, appErr.Details(&detail))
		require.Equal(t, "foo", detail)
		require.EventuallyWithT(t, func(t *assert.CollectT) {
			tc.requireTimer(t, testTimerName, service.Name, op.Name())
			tc.requireLogTags(t, "handler-app-error", service.Name, op.Name())
		}, time.Second*3, time.Millisecond*100)
	})

	t.Run("OpCanceled", func(t *testing.T) {
		tc.metricsHandler.Clear()
		run, err := tc.client.ExecuteWorkflow(ctx, client.StartWorkflowOptions{
			TaskQueue: tc.taskQueue,
			// The endpoint registry may take a bit to propagate to the history service, use a shorter workflow task
			// timeout to speed up the attempts.
			WorkflowTaskTimeout: time.Second,
		}, wf, "canceled")
		require.NoError(t, err)
		var execErr *temporal.WorkflowExecutionError
		err = run.Get(ctx, nil)
		require.ErrorAs(t, err, &execErr)
		// The Go SDK unwraps workflow errors to check for cancelation even if the workflow was never canceled, losing
		// the error chain, Nexus operation errors are treated the same as other workflow errors for consistency.
		var canceledErr *temporal.CanceledError
		err = execErr.Unwrap()
		require.ErrorAs(t, err, &canceledErr)
		require.EventuallyWithT(t, func(t *assert.CollectT) {
			tc.requireTimer(t, testTimerName, service.Name, op.Name())
			tc.requireLogTags(t, "canceled", service.Name, op.Name())
		}, time.Second*3, time.Millisecond*100)
	})

	t.Run("OpFailedWithMessageAndCause", func(t *testing.T) {
		tc.metricsHandler.Clear()
		run, err := tc.client.ExecuteWorkflow(ctx, client.StartWorkflowOptions{
			TaskQueue: tc.taskQueue,
			// The endpoint registry may take a bit to propagate to the history service, use a shorter workflow task
			// timeout to speed up the attempts.
			WorkflowTaskTimeout: time.Second,
		}, wf, "operation-failed-with-message-and-cause")
		require.NoError(t, err)
		var execErr *temporal.WorkflowExecutionError
		err = run.Get(ctx, nil)
		require.ErrorAs(t, err, &execErr)
		var opErr *temporal.NexusOperationError
		err = execErr.Unwrap()
		require.ErrorAs(t, err, &opErr)
		require.Equal(t, tc.endpoint, opErr.Endpoint)
		require.Equal(t, "test", opErr.Service)
		require.Equal(t, op.Name(), opErr.Operation)
		require.Equal(t, "", opErr.OperationToken)
		require.Equal(t, "nexus operation completed unsuccessfully", opErr.Message)
		require.Greater(t, opErr.ScheduledEventID, int64(0))
		err = opErr.Unwrap()
		var appErr *temporal.ApplicationError
		if temporalFailureResp {
			// The OperationError is converted to an ApplicationError with type "OperationError"
			require.ErrorAs(t, err, &appErr)
			require.Equal(t, "operation failed with additional context", appErr.Message())
			require.Equal(t, "OperationError", appErr.Type())
			err = appErr.Unwrap()
		} else {
			err = unwrapLegacyOperationError(err)
		}
		// The cause should be the underlying ApplicationError
		require.ErrorAs(t, err, &appErr)
		require.Equal(t, "underlying error", appErr.Message())
		require.Equal(t, "UnderlyingType", appErr.Type())
		var detail string
		require.NoError(t, appErr.Details(&detail))
		require.Equal(t, "bar", detail)
		require.EventuallyWithT(t, func(t *assert.CollectT) {
			tc.requireTimer(t, testTimerName, service.Name, op.Name())
			tc.requireLogTags(t, "operation-failed-with-message-and-cause", service.Name, op.Name())
		}, time.Second*3, time.Millisecond*100)
	})

	t.Run("OpCanceledWithMessageAndCause", func(t *testing.T) {
		tc.metricsHandler.Clear()
		run, err := tc.client.ExecuteWorkflow(ctx, client.StartWorkflowOptions{
			TaskQueue: tc.taskQueue,
			// The endpoint registry may take a bit to propagate to the history service, use a shorter workflow task
			// timeout to speed up the attempts.
			WorkflowTaskTimeout: time.Second,
		}, wf, "canceled-with-message-and-cause")
		require.NoError(t, err)
		var execErr *temporal.WorkflowExecutionError
		err = run.Get(ctx, nil)
		require.ErrorAs(t, err, &execErr)
		var canceledErr *temporal.CanceledError
		err = execErr.Unwrap()
		require.ErrorAs(t, err, &canceledErr)
		// The Go SDK doesn't preserve the error chain for canceled errors, so we can't check the message or cause,
		// but we can check that it's a canceled error.
		//
		// TODO: uncomment once issue is resolved: https://github.com/temporalio/sdk-go/issues/1496
		//
		// require.Equal(t, "canceled", canceledErr.Error())
		// err = canceledErr.Unwrap()
		// var appErr *temporal.ApplicationError
		// require.ErrorAs(t, err, &appErr)
		// require.Equal(t, "underlying error", appErr.Message())
		// require.Equal(t, "UnderlyingType", appErr.Type())
		// var detail string
		// require.NoError(t, appErr.Details(&detail))
		// require.Equal(t, "baz", detail)
		require.EventuallyWithT(t, func(t *assert.CollectT) {
			tc.requireTimer(t, testTimerName, service.Name, op.Name())
			tc.requireLogTags(t, "canceled-with-message-and-cause", service.Name, op.Name())
		}, time.Second*3, time.Millisecond*100)
	})

	t.Run("OpErrorNilCause", func(t *testing.T) {
		tc.metricsHandler.Clear()
		run, err := tc.client.ExecuteWorkflow(ctx, client.StartWorkflowOptions{
			TaskQueue: tc.taskQueue,
			// The endpoint registry may take a bit to propagate to the history service, use a shorter workflow task
			// timeout to speed up the attempts.
			WorkflowTaskTimeout: time.Second,
		}, wf, "operation-error-nil-cause")
		require.NoError(t, err)
		var execErr *temporal.WorkflowExecutionError
		err = run.Get(ctx, nil)
		require.ErrorAs(t, err, &execErr)
		var opErr *temporal.NexusOperationError
		err = execErr.Unwrap()
		require.ErrorAs(t, err, &opErr)
		require.Equal(t, tc.endpoint, opErr.Endpoint)
		require.Equal(t, "test", opErr.Service)
		require.Equal(t, op.Name(), opErr.Operation)
		require.Equal(t, "", opErr.OperationToken)
		require.Equal(t, "nexus operation completed unsuccessfully", opErr.Message)
		require.Greater(t, opErr.ScheduledEventID, int64(0))
		err = opErr.Unwrap()
		// With nil cause, we should get an ApplicationError with type "OperationError" and the message
		var appErr *temporal.ApplicationError
		if temporalFailureResp {
			require.ErrorAs(t, err, &appErr)
			require.Equal(t, "failed without underlying cause", appErr.Message())
			require.Equal(t, "OperationError", appErr.Type())
			err = appErr.Unwrap()
			// Verify that unwrapping doesn't cause issues with nil cause
			require.Nil(t, err)
		} else {
			require.NotNil(t, err)
		}

		require.EventuallyWithT(t, func(t *assert.CollectT) {
			tc.requireTimer(t, testTimerName, service.Name, op.Name())
			tc.requireLogTags(t, "operation-error-nil-cause", service.Name, op.Name())
		}, time.Second*3, time.Millisecond*100)
	})

	t.Run("OpErrorOnlyCause", func(t *testing.T) {
		tc.metricsHandler.Clear()
		run, err := tc.client.ExecuteWorkflow(ctx, client.StartWorkflowOptions{
			TaskQueue: tc.taskQueue,
			// The endpoint registry may take a bit to propagate to the history service, use a shorter workflow task
			// timeout to speed up the attempts.
			WorkflowTaskTimeout: time.Second,
		}, wf, "operation-error-only-cause")
		require.NoError(t, err)
		var execErr *temporal.WorkflowExecutionError
		err = run.Get(ctx, nil)
		require.ErrorAs(t, err, &execErr)
		var opErr *temporal.NexusOperationError
		err = execErr.Unwrap()
		require.ErrorAs(t, err, &opErr)
		require.Equal(t, tc.endpoint, opErr.Endpoint)
		require.Equal(t, "test", opErr.Service)
		require.Equal(t, op.Name(), opErr.Operation)
		require.Equal(t, "", opErr.OperationToken)
		require.Equal(t, "nexus operation completed unsuccessfully", opErr.Message)
		require.Greater(t, opErr.ScheduledEventID, int64(0))
		err = opErr.Unwrap()
		// With only cause and no message, the cause should be wrapped
		var appErr *temporal.ApplicationError
		if temporalFailureResp {
			require.ErrorAs(t, err, &appErr)
			err = appErr.Unwrap()
		} else {
			err = unwrapLegacyOperationError(err)
		}
		require.ErrorAs(t, err, &appErr)
		// The outer error should be the cause directly or wrapped
		require.Equal(t, "only cause", appErr.Message())
		require.Equal(t, "CauseType", appErr.Type())
		var detail string
		require.NoError(t, appErr.Details(&detail))
		require.Equal(t, "detail", detail)
		require.EventuallyWithT(t, func(t *assert.CollectT) {
			tc.requireTimer(t, testTimerName, service.Name, op.Name())
			tc.requireLogTags(t, "operation-error-only-cause", service.Name, op.Name())
		}, time.Second*3, time.Millisecond*100)
	})

	t.Run("OpErrorNestedCauses", func(t *testing.T) {
		tc.metricsHandler.Clear()
		run, err := tc.client.ExecuteWorkflow(ctx, client.StartWorkflowOptions{
			TaskQueue: tc.taskQueue,
			// The endpoint registry may take a bit to propagate to the history service, use a shorter workflow task
			// timeout to speed up the attempts.
			WorkflowTaskTimeout: time.Second,
		}, wf, "operation-error-nested-causes")
		require.NoError(t, err)
		var execErr *temporal.WorkflowExecutionError
		err = run.Get(ctx, nil)
		require.ErrorAs(t, err, &execErr)
		var opErr *temporal.NexusOperationError
		err = execErr.Unwrap()
		require.ErrorAs(t, err, &opErr)
		require.Equal(t, tc.endpoint, opErr.Endpoint)
		require.Equal(t, "test", opErr.Service)
		require.Equal(t, op.Name(), opErr.Operation)
		require.Equal(t, "", opErr.OperationToken)
		require.Equal(t, "nexus operation completed unsuccessfully", opErr.Message)
		require.Greater(t, opErr.ScheduledEventID, int64(0))
		err = opErr.Unwrap()
		// Verify the OperationError wrapper
		var appErr *temporal.ApplicationError
		if temporalFailureResp {
			require.ErrorAs(t, err, &appErr)
			require.Equal(t, "outer error", appErr.Message())
			require.Equal(t, "OperationError", appErr.Type())
			err = appErr.Unwrap()
		} else {
			err = unwrapLegacyOperationError(err)
		}
		// Unwrap to the middle error
		require.ErrorAs(t, err, &appErr)
		require.Equal(t, "middle error", appErr.Message())
		require.Equal(t, "MiddleType", appErr.Type())
		// Unwrap to the inner error
		err = appErr.Unwrap()
		require.ErrorAs(t, err, &appErr)
		require.Equal(t, "inner error", appErr.Message())
		require.Equal(t, "InnerType", appErr.Type())
		var detail string
		require.NoError(t, appErr.Details(&detail))
		require.Equal(t, "inner-detail", detail)
		require.EventuallyWithT(t, func(t *assert.CollectT) {
			tc.requireTimer(t, testTimerName, service.Name, op.Name())
			tc.requireLogTags(t, "operation-error-nested-causes", service.Name, op.Name())
		}, time.Second*3, time.Millisecond*100)
	})

	t.Run("CanceledWithMessageNoCause", func(t *testing.T) {
		tc.metricsHandler.Clear()
		run, err := tc.client.ExecuteWorkflow(ctx, client.StartWorkflowOptions{
			TaskQueue: tc.taskQueue,
			// The endpoint registry may take a bit to propagate to the history service, use a shorter workflow task
			// timeout to speed up the attempts.
			WorkflowTaskTimeout: time.Second,
		}, wf, "canceled-with-message-no-cause")
		require.NoError(t, err)
		var execErr *temporal.WorkflowExecutionError
		err = run.Get(ctx, nil)
		require.ErrorAs(t, err, &execErr)
		var canceledErr *temporal.CanceledError
		err = execErr.Unwrap()
		require.ErrorAs(t, err, &canceledErr)
		// With nil cause, just the canceled error with message should be present
		// Verify unwrapping doesn't cause issues
		err = canceledErr.Unwrap()
		require.Nil(t, err)
		require.EventuallyWithT(t, func(t *assert.CollectT) {
			tc.requireTimer(t, testTimerName, service.Name, op.Name())
			tc.requireLogTags(t, "canceled-with-message-no-cause", service.Name, op.Name())
		}, time.Second*3, time.Millisecond*100)
	})
}

func TestInvalidOperationInput(t *testing.T) {
	skipOnCloud(t, cloudRequiresProvisioning, "creates a Nexus endpoint through Operator Service")
	ctx, cancel := context.WithTimeout(context.Background(), defaultNexusTestTimeout)
	defer cancel()
	tc := newTestContext(t, ctx)

	wf := func(ctx workflow.Context) error {
		c := workflow.NewNexusClient(tc.endpoint, "test")
		fut := c.ExecuteOperation(ctx, workflowOp, 3456, workflow.NexusOperationOptions{})
		return fut.Get(ctx, nil)
	}
	w := worker.New(tc.client, tc.taskQueue, worker.Options{})
	w.RegisterWorkflow(wf)
	w.Start()
	t.Cleanup(w.Stop)
	run, err := tc.client.ExecuteWorkflow(ctx, client.StartWorkflowOptions{TaskQueue: tc.taskQueue}, wf)
	require.NoError(t, err)
	require.ErrorContains(t, run.Get(ctx, nil), `cannot assign argument of type "int" to type "string" for operation "workflow-op"`)
}

// inputDeserializationErrorDataConverter fails FromPayload with an error selected by the operation input, to exercise
// the handling of data converter errors when deserializing Nexus operation input. Any other input is converted
// normally.
type inputDeserializationErrorDataConverter struct {
	converter.DataConverter
}

func (dc inputDeserializationErrorDataConverter) FromPayload(payload *common.Payload, valuePtr any) error {
	var input string
	if err := dc.DataConverter.FromPayload(payload, &input); err == nil {
		switch input {
		case "application-error":
			return temporal.NewApplicationErrorWithOptions(
				"deserialization application error",
				"FakeDeserializationError",
				temporal.ApplicationErrorOptions{NonRetryable: true},
			)
		case "payload-validation-error":
			return temporal.NewPayloadValidationError([]map[string]string{
				{"path": "operationInput", "reason": "must be valid"},
			})
		case "retryable-payload-validation-error":
			return temporal.NewApplicationErrorWithOptions(
				"deserialization retryable payload validation error",
				"PayloadValidationError",
				temporal.ApplicationErrorOptions{},
			)
		case "handler-error":
			// Not using NOT_FOUND, it is retried while the endpoint propagates.
			return &nexus.HandlerError{
				Type:  nexus.HandlerErrorTypeNotImplemented,
				Cause: errors.New("deserialization handler error"),
			}
		case "plain-error":
			return errors.New("deserialization plain error")
		}
	}
	return dc.DataConverter.FromPayload(payload, valuePtr)
}

// inputDeserializationCallerInput selects the operation input and how long the caller waits for the operation, so a
// retryable failure can be observed as a timeout instead of hanging for the whole test.
type inputDeserializationCallerInput struct {
	Mode                   string
	ScheduleToCloseTimeout time.Duration
}

func TestNexusOperationInputDeserializationError(t *testing.T) {
	skipOnCloud(t, cloudRequiresProvisioning, "creates a Nexus endpoint through Operator Service")
	ctx, cancel := context.WithTimeout(context.Background(), defaultNexusTestTimeout)
	defer cancel()
	tc := newTestContext(t, ctx, withDataConverter(inputDeserializationErrorDataConverter{
		DataConverter: converter.GetDefaultDataConverter(),
	}))

	// The caller is a workflow rather than a Nexus client so that the handler error and its cause go through
	// Temporal's failure conversion, which is what the caller of a Nexus operation actually observes.
	callerWF := func(ctx workflow.Context, in inputDeserializationCallerInput) (string, error) {
		c := workflow.NewNexusClient(tc.endpoint, "test")
		fut := c.ExecuteOperation(ctx, syncOp, in.Mode, workflow.NexusOperationOptions{
			ScheduleToCloseTimeout: in.ScheduleToCloseTimeout,
		})
		var res string
		err := fut.Get(ctx, &res)
		return res, err
	}

	w := worker.New(tc.client, tc.taskQueue, worker.Options{})
	service := nexus.NewService("test")
	require.NoError(t, service.Register(syncOp))
	w.RegisterNexusService(service)
	w.RegisterWorkflow(callerWF)
	require.NoError(t, w.Start())
	t.Cleanup(w.Stop)

	execute := func(t *testing.T, mode string, scheduleToCloseTimeout time.Duration) (string, error) {
		run, err := tc.client.ExecuteWorkflow(ctx, client.StartWorkflowOptions{
			TaskQueue: tc.taskQueue,
			// The endpoint registry may take a bit to propagate to the history service, use a shorter workflow task
			// timeout to speed up the attempts.
			WorkflowTaskTimeout: time.Second,
		}, callerWF, inputDeserializationCallerInput{
			Mode:                   mode,
			ScheduleToCloseTimeout: scheduleToCloseTimeout,
		})
		require.NoError(t, err)
		var res string
		return res, run.Get(ctx, &res)
	}

	// requireHandlerError unwraps the chain a Nexus operation caller sees down to the handler error.
	requireHandlerError := func(t *testing.T, err error) *nexus.HandlerError {
		var execErr *temporal.WorkflowExecutionError
		require.ErrorAs(t, err, &execErr)
		var opErr *temporal.NexusOperationError
		require.ErrorAs(t, execErr.Unwrap(), &opErr)
		var handlerErr *nexus.HandlerError
		require.ErrorAs(t, opErr.Unwrap(), &handlerErr)
		return handlerErr
	}

	t.Run("application-error", func(t *testing.T) {
		_, err := execute(t, "application-error", 20*time.Second)
		handlerErr := requireHandlerError(t, err)
		// Application errors are passed through and get the same treatment as when returned from a handler.
		require.Equal(t, nexus.HandlerErrorTypeInternal, handlerErr.Type)
		var appErr *temporal.ApplicationError
		require.ErrorAs(t, handlerErr.Cause, &appErr)
		require.Equal(t, "FakeDeserializationError", appErr.Type())
		require.ErrorContains(t, appErr, "deserialization application error")
	})

	t.Run("payload-validation-error", func(t *testing.T) {
		_, err := execute(t, "payload-validation-error", 20*time.Second)
		handlerErr := requireHandlerError(t, err)
		// Non-retryable payload validation errors indicate invalid input.
		require.Equal(t, nexus.HandlerErrorTypeBadRequest, handlerErr.Type)
		require.Equal(t, "invalid operation input", handlerErr.Message)
		var appErr *temporal.ApplicationError
		require.ErrorAs(t, handlerErr.Cause, &appErr)
		require.Equal(t, "PayloadValidationError", appErr.Type())
		require.True(t, appErr.NonRetryable())
		require.Equal(t, "Payload validation failed", appErr.Message())
		var violations []map[string]string
		require.NoError(t, appErr.Details(&violations))
		require.Equal(t, []map[string]string{{"path": "operationInput", "reason": "must be valid"}}, violations)
	})

	t.Run("retryable-payload-validation-error", func(t *testing.T) {
		// Only non-retryable payload validation errors are translated to bad requests, a retryable one keeps the
		// retryable INTERNAL handling and is retried until the operation times out.
		_, err := execute(t, "retryable-payload-validation-error", 3*time.Second)
		var execErr *temporal.WorkflowExecutionError
		require.ErrorAs(t, err, &execErr)
		var opErr *temporal.NexusOperationError
		require.ErrorAs(t, execErr.Unwrap(), &opErr)
		var timeoutErr *temporal.TimeoutError
		require.ErrorAs(t, opErr.Unwrap(), &timeoutErr)
	})

	t.Run("handler-error", func(t *testing.T) {
		_, err := execute(t, "handler-error", 20*time.Second)
		handlerErr := requireHandlerError(t, err)
		// Handler errors are passed through with the type chosen by the data converter.
		require.Equal(t, nexus.HandlerErrorTypeNotImplemented, handlerErr.Type)
		require.ErrorContains(t, handlerErr.Cause, "deserialization handler error")
	})

	t.Run("plain-error", func(t *testing.T) {
		_, err := execute(t, "plain-error", 20*time.Second)
		handlerErr := requireHandlerError(t, err)
		require.Equal(t, nexus.HandlerErrorTypeBadRequest, handlerErr.Type)
		require.ErrorContains(t, handlerErr.Cause, "deserialization plain error")
	})

	t.Run("ok", func(t *testing.T) {
		// Any input the converter does not reject deserializes normally and reaches the operation handler.
		res, err := execute(t, "success", 20*time.Second)
		require.NoError(t, err)
		require.Equal(t, "", res)
	})
}

func TestAsyncOperationFromWorkflow(t *testing.T) {
	skipOnCloud(t, cloudRequiresProvisioning, "creates a Nexus endpoint through Operator Service")
	ctx, cancel := context.WithTimeout(context.Background(), defaultNexusTestTimeout)
	defer cancel()
	tc := newTestContext(t, ctx)

	handlerWorkflow := func(ctx workflow.Context, action string) (string, error) {
		switch action {
		case "succeed":
			return action, nil
		case "fail":
			return "", fmt.Errorf("handler workflow failed in test")
		case "fail-app-error":
			return "", temporal.NewApplicationError("failed with app error", "TestType", "foo")
		case "wait-for-cancel":
			return "", workflow.Await(ctx, func() bool { return false })
		default:
			panic(fmt.Errorf("unexpected outcome: %s", action))
		}
	}
	handlerWfID := ""
	op := temporalnexus.NewWorkflowRunOperation(
		"op",
		handlerWorkflow,
		func(ctx context.Context, action string, soo nexus.StartOperationOptions) (client.StartWorkflowOptions, error) {
			require.NotPanicsf(t, func() {
				temporalnexus.GetMetricsHandler(ctx)
				temporalnexus.GetLogger(ctx)
			}, "Failed to get metrics handler or logger from operation context.")

			handlerWfID = ""
			if action == "fail-to-start" {
				return client.StartWorkflowOptions{}, nexus.HandlerErrorf(nexus.HandlerErrorTypeInternal, "fake internal error")
			}
			handlerWfID = soo.RequestID
			return client.StartWorkflowOptions{
				ID: soo.RequestID,
			}, nil
		},
	)
	callerWorkflow := func(ctx workflow.Context, action string) error {
		c := workflow.NewNexusClient(tc.endpoint, "test")
		ctx, cancel := workflow.WithCancel(ctx)
		defer cancel()
		fut := c.ExecuteOperation(ctx, op, action, workflow.NexusOperationOptions{})
		var res string
		ch := workflow.GetSignalChannel(ctx, "cancel-op")
		workflow.Go(ctx, func(ctx workflow.Context) {
			var action string
			ch.Receive(ctx, &action)
			switch action {
			case "wait-for-started":
				fut.GetNexusOperationExecution().Get(ctx, nil)
			}
			cancel()
		})
		var exec workflow.NexusOperationExecution
		if err := fut.GetNexusOperationExecution().Get(ctx, &exec); err != nil && action != "fail-to-start" {
			return fmt.Errorf("expected start to succeed: %w", err)
		}
		if exec.OperationToken == "" && action != "fail-to-start" {
			return fmt.Errorf("expected non empty operation ID")
		}
		if err := fut.Get(ctx, &res); err != nil {
			return err
		}
		// If the operation didn't fail the only expected result is "successful".
		if res != "succeed" {
			return fmt.Errorf("unexpected result: %v", res)
		}
		return nil
	}

	w := worker.New(tc.client, tc.taskQueue, worker.Options{})
	service := nexus.NewService("test")
	require.NoError(t, service.Register(op))
	w.RegisterNexusService(service)
	w.RegisterWorkflowWithOptions(handlerWorkflow, workflow.RegisterOptions{Name: "foo"})
	w.RegisterWorkflow(callerWorkflow)
	require.NoError(t, w.Start())
	t.Cleanup(w.Stop)

	t.Run("OpSuccessful", func(t *testing.T) {
		run, err := tc.client.ExecuteWorkflow(ctx, client.StartWorkflowOptions{
			TaskQueue: tc.taskQueue,
			// The endpoint registry may take a bit to propagate to the history service, use a shorter workflow task
			// timeout to speed up the attempts.
			WorkflowTaskTimeout: time.Second,
		}, callerWorkflow, "succeed")
		require.NoError(t, err)
		require.NoError(t, run.Get(ctx, nil))

		// Check the link is added in the caller workflow.
		iter := tc.client.GetWorkflowHistory(
			ctx,
			run.GetID(),
			run.GetRunID(),
			false,
			enumspb.HISTORY_EVENT_FILTER_TYPE_ALL_EVENT,
		)
		var nexusOperationScheduleEventID int64
		var targetEvent *historypb.HistoryEvent
		for iter.HasNext() {
			event, err := iter.Next()
			require.NoError(t, err)
			if event.GetEventType() == enumspb.EVENT_TYPE_NEXUS_OPERATION_SCHEDULED {
				nexusOperationScheduleEventID = event.GetEventId()
			} else if event.GetEventType() == enumspb.EVENT_TYPE_NEXUS_OPERATION_STARTED {
				targetEvent = event
				break
			}
		}
		require.NotNil(t, targetEvent)
		require.Len(t, targetEvent.GetLinks(), 1)
		link := targetEvent.GetLinks()[0]
		require.Equal(t, tc.testConfig.Namespace, link.GetWorkflowEvent().GetNamespace())
		require.Equal(t, handlerWfID, link.GetWorkflowEvent().GetWorkflowId())
		require.NotEmpty(t, link.GetWorkflowEvent().GetRunId())
		require.Equal(t, enumspb.EVENT_TYPE_WORKFLOW_EXECUTION_STARTED, link.GetWorkflowEvent().GetEventRef().GetEventType())
		handlerRunID := link.GetWorkflowEvent().GetRunId()

		// Check the link is added in the handler workflow.
		iter = tc.client.GetWorkflowHistory(
			ctx,
			handlerWfID,
			handlerRunID,
			false,
			enumspb.HISTORY_EVENT_FILTER_TYPE_ALL_EVENT,
		)
		targetEvent = nil
		for iter.HasNext() {
			event, err := iter.Next()
			require.NoError(t, err)
			if event.GetEventType() == enumspb.EVENT_TYPE_WORKFLOW_EXECUTION_STARTED {
				targetEvent = event
				break
			}
		}
		require.NotNil(t, targetEvent)
		// Verify that calling by name works.
		require.Equal(t, "foo", targetEvent.GetWorkflowExecutionStartedEventAttributes().WorkflowType.Name)
		// Verify that links are properly attached.
		completionCallbacks := targetEvent.GetWorkflowExecutionStartedEventAttributes().GetCompletionCallbacks()
		require.Len(t, completionCallbacks, 1)
		expectedLink := &common.Link_WorkflowEvent{
			Namespace:  tc.testConfig.Namespace,
			WorkflowId: run.GetID(),
			RunId:      run.GetRunID(),
			Reference: &common.Link_WorkflowEvent_EventRef{
				EventRef: &common.Link_WorkflowEvent_EventReference{
					EventId:   nexusOperationScheduleEventID,
					EventType: enumspb.EVENT_TYPE_NEXUS_OPERATION_SCHEDULED,
				},
			},
		}
		require.Len(t, completionCallbacks[0].GetLinks(), 1)
		require.True(t, proto.Equal(expectedLink, completionCallbacks[0].GetLinks()[0].GetWorkflowEvent()))
	})

	t.Run("OpFailed", func(t *testing.T) {
		run, err := tc.client.ExecuteWorkflow(ctx, client.StartWorkflowOptions{
			TaskQueue: tc.taskQueue,
			// The endpoint registry may take a bit to propagate to the history service, use a shorter workflow task
			// timeout to speed up the attempts.
			WorkflowTaskTimeout: time.Second,
		}, callerWorkflow, "fail")
		require.NoError(t, err)
		var execErr *temporal.WorkflowExecutionError
		err = run.Get(ctx, nil)
		require.ErrorAs(t, err, &execErr)
		var opErr *temporal.NexusOperationError
		err = execErr.Unwrap()
		require.ErrorAs(t, err, &opErr)
		require.Equal(t, tc.endpoint, opErr.Endpoint)
		require.Equal(t, "test", opErr.Service)
		require.Equal(t, op.Name(), opErr.Operation)
		require.NotEmpty(t, opErr.OperationToken)
		require.Equal(t, "nexus operation completed unsuccessfully", opErr.Message)
		require.Greater(t, opErr.ScheduledEventID, int64(0))
		err = opErr.Unwrap()
		var appErr *temporal.ApplicationError
		require.ErrorAs(t, err, &appErr)
		require.Equal(t, "handler workflow failed in test", appErr.Message())
	})

	t.Run("OpFailedAppError", func(t *testing.T) {
		run, err := tc.client.ExecuteWorkflow(ctx, client.StartWorkflowOptions{
			TaskQueue: tc.taskQueue,
			// The endpoint registry may take a bit to propagate to the history service, use a shorter workflow task
			// timeout to speed up the attempts.
			WorkflowTaskTimeout: time.Second,
		}, callerWorkflow, "fail-app-error")
		require.NoError(t, err)
		var execErr *temporal.WorkflowExecutionError
		err = run.Get(ctx, nil)
		require.ErrorAs(t, err, &execErr)
		var opErr *temporal.NexusOperationError
		err = execErr.Unwrap()
		require.ErrorAs(t, err, &opErr)
		require.Equal(t, tc.endpoint, opErr.Endpoint)
		require.Equal(t, "test", opErr.Service)
		require.Equal(t, op.Name(), opErr.Operation)
		require.NotEmpty(t, opErr.OperationToken)
		require.Equal(t, "nexus operation completed unsuccessfully", opErr.Message)
		require.Greater(t, opErr.ScheduledEventID, int64(0))
		err = opErr.Unwrap()
		var appErr *temporal.ApplicationError
		require.ErrorAs(t, err, &appErr)
		require.Equal(t, "failed with app error", appErr.Message())
		require.Equal(t, "TestType", appErr.Type())
		var details string
		require.NoError(t, appErr.Details(&details))
		require.Equal(t, "foo", details)
	})

	t.Run("OpCanceledBeforeSent", func(t *testing.T) {
		run, err := tc.client.SignalWithStartWorkflow(ctx, uuid.NewString(), "cancel-op", "no-wait", client.StartWorkflowOptions{
			TaskQueue: tc.taskQueue,
		}, callerWorkflow, "wait-for-cancel")
		require.NoError(t, err)
		var execErr *temporal.WorkflowExecutionError
		err = run.Get(ctx, nil)
		require.ErrorAs(t, err, &execErr)
		// The Go SDK unwraps workflow errors to check for cancelation even if the workflow was never canceled, losing
		// the error chain, Nexus operation errors are treated the same as other workflow errors for consistency.
		var canceledErr *temporal.CanceledError
		err = execErr.Unwrap()
		require.ErrorAs(t, err, &canceledErr)

		// Verify that the operation was never scheduled.
		history := tc.client.GetWorkflowHistory(ctx, run.GetID(), run.GetRunID(), false, enumspb.HISTORY_EVENT_FILTER_TYPE_ALL_EVENT)
		for history.HasNext() {
			event, err := history.Next()
			require.NoError(t, err)
			require.NotEqual(t, enumspb.EVENT_TYPE_NEXUS_OPERATION_SCHEDULED, event.EventType)
		}
	})

	t.Run("OpCanceledAfterStarted", func(t *testing.T) {
		run, err := tc.client.SignalWithStartWorkflow(ctx, uuid.NewString(), "cancel-op", "wait-for-started", client.StartWorkflowOptions{
			TaskQueue: tc.taskQueue,
		}, callerWorkflow, "wait-for-cancel")
		require.NoError(t, err)
		var execErr *temporal.WorkflowExecutionError
		err = run.Get(ctx, nil)
		require.ErrorAs(t, err, &execErr)
		// The Go SDK unwraps workflow errors to check for cancelation even if the workflow was never canceled, losing
		// the error chain, Nexus operation errors are treated the same as other workflow errors for consistency.
		var canceledErr *temporal.CanceledError
		err = execErr.Unwrap()
		require.ErrorAs(t, err, &canceledErr)
	})
}

// cancelTypeOp is a wrapper for a workflow run operation that delays responding to the cancel request so that time
// based assertions aren't flakey.
type cancelTypeOp struct {
	nexus.UnimplementedOperation[string, string]
	workflowRunOp   nexus.Operation[string, string]
	unblockCancelCh chan struct{}
}

func (o *cancelTypeOp) Name() string {
	return o.workflowRunOp.Name()
}

func (o *cancelTypeOp) Start(ctx context.Context, input string, options nexus.StartOperationOptions) (nexus.HandlerStartOperationResult[string], error) {
	return o.workflowRunOp.Start(ctx, input, options)
}

func (o *cancelTypeOp) Cancel(ctx context.Context, token string, options nexus.CancelOperationOptions) error {
	if o.unblockCancelCh != nil {
		// Should only be non-nil in the TRY_CANCEL case.
		<-o.unblockCancelCh
	}
	return o.workflowRunOp.Cancel(ctx, token, options)
}

func runCancellationTypeTest(ctx context.Context, tc *testContext, cancellationType workflow.NexusOperationCancellationType, unblockCancelCh chan struct{}, t *testing.T) (client.WorkflowRun, string, time.Time) {
	handlerWf := func(ctx workflow.Context, ownID string) (string, error) {
		err := workflow.Await(ctx, func() bool { return false })
		// Delay completion after receiving cancellation so that assertions on end time aren't flakey.
		disconCtx, _ := workflow.NewDisconnectedContext(ctx)
		workflow.GetSignalChannel(disconCtx, "unblock").Receive(disconCtx, nil)
		return "", err
	}

	handlerID := uuid.NewString()
	op := &cancelTypeOp{
		unblockCancelCh: unblockCancelCh,
		workflowRunOp: temporalnexus.NewWorkflowRunOperation(
			"workflow-op",
			handlerWf,
			func(ctx context.Context, _ string, soo nexus.StartOperationOptions) (client.StartWorkflowOptions, error) {
				return client.StartWorkflowOptions{ID: handlerID}, nil
			},
		),
	}

	var unblockedTime time.Time
	callerWf := func(ctx workflow.Context, cancellation workflow.NexusOperationCancellationType) error {
		operationStarted := false
		if err := workflow.SetQueryHandler(ctx, "operation-started", func() (bool, error) {
			return operationStarted, nil
		}); err != nil {
			return err
		}

		c := workflow.NewNexusClient(tc.endpoint, "test")
		fut := c.ExecuteOperation(ctx, op, "", workflow.NexusOperationOptions{
			CancellationType: cancellation,
		})

		if err := fut.GetNexusOperationExecution().Get(ctx, nil); err != nil {
			return err
		}
		operationStarted = true

		disconCtx, _ := workflow.NewDisconnectedContext(ctx) // Use disconnected ctx so it is not auto canceled.
		if cancellation == workflow.NexusOperationCancellationTypeTryCancel || cancellation == workflow.NexusOperationCancellationTypeWaitRequested {
			workflow.Go(disconCtx, func(ctx workflow.Context) {
				// Wake up the caller so it is not waiting for the operation to complete to get the next WFT.
				_ = workflow.Sleep(ctx, time.Millisecond)
			})
		}
		if cancellation == workflow.NexusOperationCancellationTypeWaitCompleted {
			_ = workflow.SignalExternalWorkflow(disconCtx, handlerID, "", "unblock", nil).Get(disconCtx, nil)
		}

		_ = fut.Get(ctx, nil)
		unblockedTime = workflow.Now(ctx).UTC()
		return workflow.Await(ctx, func() bool { return false })
	}

	w := worker.New(tc.client, tc.taskQueue, worker.Options{})
	service := nexus.NewService("test")
	require.NoError(t, service.Register(op))
	w.RegisterNexusService(service)
	w.RegisterWorkflow(handlerWf)
	w.RegisterWorkflow(callerWf)
	require.NoError(t, w.Start())
	t.Cleanup(w.Stop)

	run, err := tc.client.ExecuteWorkflow(ctx, client.StartWorkflowOptions{
		TaskQueue:           tc.taskQueue,
		WorkflowTaskTimeout: time.Second,
	}, callerWf, cancellationType)
	require.NoError(t, err)
	require.Eventuallyf(t, func() bool {
		_, descErr := tc.client.DescribeWorkflow(ctx, handlerID, "")
		return descErr == nil
	}, 2*time.Second, 20*time.Millisecond, "timed out waiting for handler wf to start")
	require.Eventuallyf(t, func() bool {
		value, queryErr := tc.client.QueryWorkflow(ctx, run.GetID(), run.GetRunID(), "operation-started")
		if queryErr != nil {
			return false
		}
		var operationStarted bool
		return value.Get(&operationStarted) == nil && operationStarted
	}, 5*time.Second, 100*time.Millisecond, "timed out waiting for caller to observe operation start")
	require.NoError(t, tc.client.CancelWorkflow(ctx, run.GetID(), run.GetRunID()))

	err = run.Get(ctx, nil)
	var execErr *temporal.WorkflowExecutionError
	require.ErrorAs(t, err, &execErr)
	err = execErr.Unwrap()
	var canceledErr *temporal.CanceledError
	require.ErrorAs(t, err, &canceledErr)

	if unblockCancelCh != nil {
		// Should only be non-nil in the TRY_CANCEL case.
		close(unblockCancelCh)
	}
	if cancellationType != workflow.NexusOperationCancellationTypeWaitCompleted {
		require.NoError(t, tc.client.SignalWorkflow(ctx, handlerID, "", "unblock", nil))
	}

	return run, handlerID, unblockedTime
}

func TestAsyncOperationFromWorkflow_CancellationTypes(t *testing.T) {
	skipOnCloud(t, cloudRequiresProvisioning, "creates a Nexus endpoint through Operator Service")
	if os.Getenv("DISABLE_SERVER_1_27_TESTS") == "1" {
		t.Skip()
	}

	t.Run("Abandon", func(t *testing.T) {
		ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
		defer cancel()
		tc := newTestContext(t, ctx)

		callerRun, handlerID, unblockedTime := runCancellationTypeTest(ctx, tc, workflow.NexusOperationCancellationTypeAbandon, nil, t)
		require.NotZero(t, unblockedTime)

		// Verify that caller never sent a cancellation request.
		history := tc.client.GetWorkflowHistory(ctx, callerRun.GetID(), callerRun.GetRunID(), false, enumspb.HISTORY_EVENT_FILTER_TYPE_ALL_EVENT)
		for history.HasNext() {
			event, err := history.Next()
			require.NoError(t, err)
			require.NotEqual(t, enumspb.EVENT_TYPE_NEXUS_OPERATION_CANCEL_REQUESTED, event.EventType)
			require.NotEqual(t, enumspb.EVENT_TYPE_NEXUS_OPERATION_CANCEL_REQUEST_COMPLETED, event.EventType)
			require.NotEqual(t, enumspb.EVENT_TYPE_NEXUS_OPERATION_CANCEL_REQUEST_FAILED, event.EventType)
		}

		handlerDesc, err := tc.client.DescribeWorkflowExecution(ctx, handlerID, "")
		require.NoError(t, err)
		require.Equal(t, enumspb.WORKFLOW_EXECUTION_STATUS_RUNNING, handlerDesc.WorkflowExecutionInfo.Status)

		require.NoError(t, tc.client.TerminateWorkflow(ctx, handlerID, "", "test"))
	})

	t.Run("TryCancel", func(t *testing.T) {
		ctx, cancel := context.WithTimeout(context.Background(), defaultNexusTestTimeout)
		defer cancel()
		tc := newTestContext(t, ctx)
		unblockCancelCh := make(chan struct{})
		callerRun, handlerID, unblockedTime := runCancellationTypeTest(ctx, tc, workflow.NexusOperationCancellationTypeTryCancel, unblockCancelCh, t)

		// Verify operation future was unblocked after cancel command was recorded.
		callerHist := tc.client.GetWorkflowHistory(ctx, callerRun.GetID(), callerRun.GetRunID(), false, enumspb.HISTORY_EVENT_FILTER_TYPE_ALL_EVENT)
		var callerCloseEvent *historypb.HistoryEvent
		foundRequestedEvent := false
		for callerHist.HasNext() {
			event, err := callerHist.Next()
			require.NoError(t, err)
			if event.EventType == enumspb.EVENT_TYPE_NEXUS_OPERATION_CANCEL_REQUESTED {
				foundRequestedEvent = true
				require.GreaterOrEqual(t, unblockedTime, event.EventTime.AsTime().UTC())
			}
			require.NotEqual(t, enumspb.EVENT_TYPE_NEXUS_OPERATION_CANCEL_REQUEST_COMPLETED, event.EventType)
			require.NotEqual(t, enumspb.EVENT_TYPE_NEXUS_OPERATION_CANCEL_REQUEST_FAILED, event.EventType)
			callerCloseEvent = event
		}
		require.True(t, foundRequestedEvent)

		// Verify that caller completed before the handler.
		var err error
		var handlerCloseEvent *historypb.HistoryEvent
		require.Eventuallyf(t, func() bool {
			handlerHist := tc.client.GetWorkflowHistory(ctx, handlerID, "", false, enumspb.HISTORY_EVENT_FILTER_TYPE_CLOSE_EVENT)
			handlerCloseEvent, err = handlerHist.Next()
			return handlerCloseEvent != nil && err == nil
		}, 5*time.Second, 200*time.Millisecond, "timed out waiting for handler wf close event")
		require.Greater(t, handlerCloseEvent.EventTime.AsTime().UTC(), callerCloseEvent.EventTime.AsTime().UTC())
	})

	t.Run("WaitRequested", func(t *testing.T) {
		ctx, cancel := context.WithTimeout(context.Background(), defaultNexusTestTimeout)
		defer cancel()
		tc := newTestContext(t, ctx)
		callerRun, handlerID, unblockedTime := runCancellationTypeTest(ctx, tc, workflow.NexusOperationCancellationTypeWaitRequested, nil, t)

		// Verify operation future was unblocked after cancel request was delivered.
		callerHist := tc.client.GetWorkflowHistory(ctx, callerRun.GetID(), callerRun.GetRunID(), false, enumspb.HISTORY_EVENT_FILTER_TYPE_ALL_EVENT)
		var callerCloseEvent *historypb.HistoryEvent
		foundRequestCompleted := false
		for callerHist.HasNext() {
			event, err := callerHist.Next()
			require.NoError(t, err)
			if event.EventType == enumspb.EVENT_TYPE_NEXUS_OPERATION_CANCEL_REQUEST_COMPLETED {
				foundRequestCompleted = true
				require.GreaterOrEqual(t, unblockedTime, event.EventTime.AsTime().UTC())
			}
			callerCloseEvent = event
		}
		require.True(t, foundRequestCompleted)

		// Verify that caller completed before the handler.
		var err error
		var handlerCloseEvent *historypb.HistoryEvent
		require.Eventuallyf(t, func() bool {
			handlerHist := tc.client.GetWorkflowHistory(ctx, handlerID, "", false, enumspb.HISTORY_EVENT_FILTER_TYPE_CLOSE_EVENT)
			handlerCloseEvent, err = handlerHist.Next()
			return handlerCloseEvent != nil && err == nil
		}, 5*time.Second, 200*time.Millisecond, "timed out waiting for handler wf close event")
		require.Greater(t, handlerCloseEvent.EventTime.AsTime().UTC(), callerCloseEvent.EventTime.AsTime().UTC())
	})

	t.Run("WaitCompleted", func(t *testing.T) {
		ctx, cancel := context.WithTimeout(context.Background(), defaultNexusTestTimeout)
		defer cancel()
		tc := newTestContext(t, ctx)
		callerRun, handlerID, unblockedTime := runCancellationTypeTest(ctx, tc, workflow.NexusOperationCancellationTypeWaitCompleted, nil, t)

		// Verify operation future was unblocked after operation was cancelled.
		callerHist := tc.client.GetWorkflowHistory(ctx, callerRun.GetID(), callerRun.GetRunID(), false, enumspb.HISTORY_EVENT_FILTER_TYPE_ALL_EVENT)
		var callerCloseEvent *historypb.HistoryEvent
		foundCancelledEvent := false
		for callerHist.HasNext() {
			event, err := callerHist.Next()
			require.NoError(t, err)
			if event.EventType == enumspb.EVENT_TYPE_NEXUS_OPERATION_CANCELED {
				foundCancelledEvent = true
				require.GreaterOrEqual(t, unblockedTime, event.EventTime.AsTime().UTC())
			}
			callerCloseEvent = event
		}
		require.True(t, foundCancelledEvent)

		// Verify that caller completed after the handler.
		var err error
		var handlerCloseEvent *historypb.HistoryEvent
		require.Eventuallyf(t, func() bool {
			handlerHist := tc.client.GetWorkflowHistory(ctx, handlerID, "", false, enumspb.HISTORY_EVENT_FILTER_TYPE_CLOSE_EVENT)
			handlerCloseEvent, err = handlerHist.Next()
			return handlerCloseEvent != nil && err == nil
		}, 500*time.Millisecond, 50*time.Millisecond, "timed out waiting for handler wf close event")
		require.Greater(t, callerCloseEvent.EventTime.AsTime(), handlerCloseEvent.EventTime.AsTime())
	})
}

func TestAsyncOperationFromWorkflow_MultipleCallers(t *testing.T) {
	skipOnCloud(t, cloudRequiresProvisioning, "creates a Nexus endpoint through Operator Service")
	if os.Getenv("DISABLE_SERVER_1_27_TESTS") == "1" {
		t.Skip()
	}
	ctx, cancel := context.WithTimeout(context.Background(), defaultNexusTestTimeout)
	defer cancel()
	tctx := newTestContext(t, ctx)

	handlerWfIDSuffix := uuid.NewString()
	getHandlerWfID := func(tcName string) string {
		return tcName + "-" + handlerWfIDSuffix
	}
	handlerWf := func(ctx workflow.Context, input string) (string, error) {
		workflow.GetSignalChannel(ctx, "terminate").Receive(ctx, nil)
		return "hello " + input, nil
	}

	op := temporalnexus.NewWorkflowRunOperation(
		"op",
		handlerWf,
		func(ctx context.Context, tcName string, opts nexus.StartOperationOptions) (client.StartWorkflowOptions, error) {
			var conflictPolicy enumspb.WorkflowIdConflictPolicy
			if tcName == "conflict-policy-use-existing" {
				conflictPolicy = enumspb.WORKFLOW_ID_CONFLICT_POLICY_USE_EXISTING
			}
			return client.StartWorkflowOptions{
				ID:                       getHandlerWfID(tcName),
				WorkflowIDConflictPolicy: conflictPolicy,
			}, nil
		},
	)

	type CallerWfOutput struct {
		CntOk  int
		CntErr int
	}

	callerWf := func(ctx workflow.Context, tcName string, numCalls int) (CallerWfOutput, error) {
		output := CallerWfOutput{}
		var retError error

		wg := workflow.NewWaitGroup(ctx)
		execOpCh := workflow.NewChannel(ctx)
		client := workflow.NewNexusClient(tctx.endpoint, "test")

		for range numCalls {
			wg.Add(1)
			workflow.Go(ctx, func(ctx workflow.Context) {
				defer wg.Done()
				fut := client.ExecuteOperation(ctx, op, tcName, workflow.NexusOperationOptions{})
				var exec workflow.NexusOperationExecution
				err := fut.GetNexusOperationExecution().Get(ctx, &exec)
				if err != nil {
					output.CntErr++
					var handlerErr *nexus.HandlerError
					var appErr *temporal.ApplicationError
					if !errors.As(err, &handlerErr) {
						retError = err
					} else if !errors.As(handlerErr, &appErr) {
						retError = err
					} else if appErr.Type() != "WorkflowExecutionAlreadyStarted" {
						retError = err
					}
				} else {
					output.CntOk++
				}
				execOpCh.Send(ctx, nil)
				if err != nil {
					return
				}
				var res string
				err = fut.Get(ctx, &res)
				if err != nil {
					retError = err
				} else if res != "hello "+tcName {
					retError = fmt.Errorf("unexpected result from handler workflow: %q", res)
				}
			})
		}

		for range numCalls {
			execOpCh.Receive(ctx, nil)
		}

		if output.CntOk > 0 {
			// signal handler workflow so it will complete
			workflow.SignalExternalWorkflow(ctx, getHandlerWfID(tcName), "", "terminate", nil).Get(ctx, nil)
		}
		wg.Wait(ctx)
		return output, retError
	}

	w := worker.New(tctx.client, tctx.taskQueue, worker.Options{})
	service := nexus.NewService("test")
	require.NoError(t, service.Register(op))
	w.RegisterNexusService(service)
	w.RegisterWorkflow(handlerWf)
	w.RegisterWorkflow(callerWf)
	require.NoError(t, w.Start())
	t.Cleanup(w.Stop)

	// number of concurrent Nexus operation calls
	numCalls := 5

	testCases := []struct {
		name        string
		expectedOk  int
		expectedErr int
	}{
		{
			name:        "conflict-policy-fail",
			expectedOk:  1,
			expectedErr: numCalls - 1,
		},
		{
			name:        "conflict-policy-use-existing",
			expectedOk:  numCalls,
			expectedErr: 0,
		},
	}

	for _, tc := range testCases {
		t.Run(tc.name, func(t *testing.T) {
			callerWfID := uuid.NewString()
			run, err := tctx.client.ExecuteWorkflow(
				ctx,
				client.StartWorkflowOptions{
					ID:        callerWfID,
					TaskQueue: tctx.taskQueue,
					// The endpoint registry may take a bit to propagate to the history service, use a shorter
					// workflow task timeout to speed up the attempts.
					WorkflowTaskTimeout: time.Second,
				},
				callerWf,
				tc.name,
				numCalls,
			)
			require.NoError(t, err)
			var res CallerWfOutput
			err = run.Get(ctx, &res)
			require.NoError(t, err)
			require.Equal(t, tc.expectedOk, res.CntOk)
			require.Equal(t, tc.expectedErr, res.CntErr)

			cntEventRefLinks := 0
			cntRequestIDRefLinks := 0
			iter := tctx.client.GetWorkflowHistory(
				context.Background(),
				callerWfID,
				"",
				false,
				enumspb.HISTORY_EVENT_FILTER_TYPE_ALL_EVENT,
			)
			for iter.HasNext() {
				event, err := iter.Next()
				require.NoError(t, err)
				if event.GetEventType() != enumspb.EVENT_TYPE_NEXUS_OPERATION_STARTED {
					continue
				}
				require.Len(t, event.GetLinks(), 1)
				link := event.GetLinks()[0].GetWorkflowEvent()
				require.NotNil(t, link)
				require.Equal(t, tctx.testConfig.Namespace, link.GetNamespace())
				require.Equal(t, getHandlerWfID(tc.name), link.GetWorkflowId())
				switch link.Reference.(type) {
				case *common.Link_WorkflowEvent_EventRef:
					cntEventRefLinks++
					require.Equal(t, int64(1), link.GetEventRef().GetEventId())
					require.Equal(t, enumspb.EVENT_TYPE_WORKFLOW_EXECUTION_STARTED, link.GetEventRef().GetEventType())
				case *common.Link_WorkflowEvent_RequestIdRef:
					cntRequestIDRefLinks++
					require.NotEmpty(t, link.GetRequestIdRef().GetRequestId())
					require.Equal(t, enumspb.EVENT_TYPE_WORKFLOW_EXECUTION_OPTIONS_UPDATED, link.GetRequestIdRef().GetEventType())
				default:
					require.Fail(t, fmt.Sprintf("Unexpected link reference type: %T", link.Reference))
				}
			}
			require.Equal(t, 1, cntEventRefLinks)
			require.Equal(t, tc.expectedOk-1, cntRequestIDRefLinks)
		})
	}
}

type manualAsyncOp struct {
	nexus.UnimplementedOperation[nexus.NoValue, nexus.NoValue]
	// HTTP callback URL used when the server hands out the internal temporal://system callback URL, which newer
	// servers always do for worker endpoints and which can't be posted to over HTTP.
	httpCallbackURL string
}

func (*manualAsyncOp) Name() string {
	return "op"
}

// Not relevant for this test.
func (o *manualAsyncOp) FailureToError(nexus.Failure) error {
	panic("not implemented")
}

func (o *manualAsyncOp) ErrorToFailure(err error) nexus.Failure {
	return nexus.Failure{
		Message: err.Error(),
		Metadata: map[string]string{
			"type": "custom",
		},
		Details: []byte(`"details"`),
	}
}

func (o *manualAsyncOp) Start(ctx context.Context, input nexus.NoValue, options nexus.StartOperationOptions) (nexus.HandlerStartOperationResult[nexus.NoValue], error) {
	// Complete before start.
	completion, err := nexusclient.NewOperationCompletionUnsuccessful(nexus.NewOperationFailedError("async failure"), nexusclient.OperationCompletionUnsuccessfulOptions{
		FailureConverter: o,
	})
	if err != nil {
		return nil, err
	}
	callbackURL := options.CallbackURL
	if callbackURL == "temporal://system" {
		callbackURL = o.httpCallbackURL
	}
	req, err := nexusclient.NewCompletionHTTPRequest(ctx, callbackURL, completion)
	if err != nil {
		return nil, err
	}
	for k, v := range options.CallbackHeader {
		req.Header.Set(k, v)
	}
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		return nil, err
	}
	if resp.StatusCode != http.StatusOK {
		return nil, nexus.OperationFailedErrorf("failed to post completion, got status: %v", resp.Status)
	}
	// This result will be ignored.
	return &nexus.HandlerStartOperationResultAsync{OperationToken: "dont-care"}, nil
}

// TestAsyncOperationCompletionCustomFailureConverter tests the completion path when a failure is generated with a
// custom failure converter.
func TestAsyncOperationCompletionCustomFailureConverter(t *testing.T) {
	skipOnCloud(t, cloudRequiresProvisioning, "creates a Nexus endpoint through Operator Service")
	ctx, cancel := context.WithTimeout(context.Background(), defaultNexusTestTimeout)
	defer cancel()
	tc := newTestContext(t, ctx)

	op := &manualAsyncOp{
		httpCallbackURL: "http://" + tc.testConfig.ServiceHTTPAddr + "/namespaces/" + tc.testConfig.Namespace + "/nexus/callback",
	}

	callerWorkflow := func(ctx workflow.Context) error {
		c := workflow.NewNexusClient(tc.endpoint, "test")
		ctx, cancel := workflow.WithCancel(ctx)
		defer cancel()
		fut := c.ExecuteOperation(ctx, op, nil, workflow.NexusOperationOptions{})
		return fut.Get(ctx, nil)
	}

	w := worker.New(tc.client, tc.taskQueue, worker.Options{})
	service := nexus.NewService("test")
	require.NoError(t, service.Register(op))
	w.RegisterNexusService(service)
	w.RegisterWorkflow(callerWorkflow)
	require.NoError(t, w.Start())
	t.Cleanup(w.Stop)

	run, err := tc.client.ExecuteWorkflow(ctx, client.StartWorkflowOptions{
		TaskQueue: tc.taskQueue,
		// The endpoint registry may take a bit to propagate to the history service, use a shorter workflow task
		// timeout to speed up the attempts.
		WorkflowTaskTimeout: time.Second,
	}, callerWorkflow)
	require.NoError(t, err)
	var execErr *temporal.WorkflowExecutionError
	err = run.Get(ctx, nil)
	require.ErrorAs(t, err, &execErr)
	var opErr *temporal.NexusOperationError
	err = execErr.Unwrap()
	require.ErrorAs(t, err, &opErr)
	require.Equal(t, tc.endpoint, opErr.Endpoint)
	require.Equal(t, "test", opErr.Service)
	require.Equal(t, op.Name(), opErr.Operation)
	require.Equal(t, "nexus operation completed unsuccessfully", opErr.Message)
	require.Greater(t, opErr.ScheduledEventID, int64(0))
	err = opErr.Unwrap()
	var appErr *temporal.ApplicationError
	require.ErrorAs(t, err, &appErr)
	require.Equal(t, "async failure", appErr.Message())
	require.Equal(t, "NexusFailure", appErr.Type())
	var details nexus.Failure
	require.NoError(t, appErr.Details(&details))
	require.Equal(t, "custom", details.Metadata["type"])
	var nexusDetails string
	require.NoError(t, json.Unmarshal(details.Details, &nexusDetails))
	require.Equal(t, "details", nexusDetails)
}

func TestNewNexusClientValidation(t *testing.T) {
	skipOnCloud(t, cloudNeedsAdaptation, "uses endpoint-creating test setup even though the endpoint is not used")
	ctx, cancel := context.WithTimeout(context.Background(), defaultNexusTestTimeout)
	defer cancel()
	tc := newTestContext(t, ctx)

	callerWorkflow := func(ctx workflow.Context, endpoint, service string) (err error) {
		defer func() {
			panicMessage := recover()
			err = fmt.Errorf("recovered: %s", panicMessage)
		}()
		_ = workflow.NewNexusClient(endpoint, service)
		return
	}

	w := worker.New(tc.client, tc.taskQueue, worker.Options{})
	w.RegisterWorkflow(callerWorkflow)
	require.NoError(t, w.Start())
	t.Cleanup(w.Stop)

	opts := client.StartWorkflowOptions{
		TaskQueue: tc.taskQueue,
	}

	run, err := tc.client.ExecuteWorkflow(ctx, opts, callerWorkflow, "", "service")
	require.NoError(t, err)
	require.ErrorContains(t, run.Get(ctx, nil), "recovered: endpoint must not be empty")

	run, err = tc.client.ExecuteWorkflow(ctx, opts, callerWorkflow, "endpoint", "")
	require.NoError(t, err)
	require.ErrorContains(t, run.Get(ctx, nil), "recovered: service must not be empty")
}

func TestReplay(t *testing.T) {
	skipOnCloud(t, cloudNeedsAdaptation, "uses a live endpoint to generate history instead of a captured fixture")
	ctx, cancel := context.WithTimeout(context.Background(), defaultNexusTestTimeout)
	defer cancel()
	tc := newTestContext(t, ctx)

	op := nexus.NewSyncOperation("op", func(ctx context.Context, nv nexus.NoValue, soo nexus.StartOperationOptions) (nexus.NoValue, error) {
		return nil, nil
	})

	endpointForTest := tc.endpoint
	serviceForTest := "test"
	opForTest := op.Name()

	callerWorkflow := func(ctx workflow.Context) error {
		c := workflow.NewNexusClient(endpointForTest, serviceForTest)
		ctx, cancel := workflow.WithCancel(ctx)
		defer cancel()
		fut := c.ExecuteOperation(ctx, opForTest, nil, workflow.NexusOperationOptions{})
		if err := fut.Get(ctx, nil); err != nil {
			return err
		}
		return nil
	}

	w := worker.New(tc.client, tc.taskQueue, worker.Options{})
	service := nexus.NewService("test")
	require.NoError(t, service.Register(op))
	w.RegisterNexusService(service)
	w.RegisterWorkflow(callerWorkflow)
	require.NoError(t, w.Start())
	t.Cleanup(w.Stop)

	run, err := tc.client.ExecuteWorkflow(ctx, client.StartWorkflowOptions{
		TaskQueue: tc.taskQueue,
		// The endpoint registry may take a bit to propagate to the history service, use a shorter workflow task
		// timeout to speed up the attempts.
		WorkflowTaskTimeout: time.Second,
	}, callerWorkflow)
	require.NoError(t, err)
	require.NoError(t, run.Get(ctx, nil))

	events := make([]*historypb.HistoryEvent, 0)
	hist := tc.client.GetWorkflowHistory(ctx, run.GetID(), run.GetRunID(), false, enumspb.HISTORY_EVENT_FILTER_TYPE_ALL_EVENT)
	for hist.HasNext() {
		e, err := hist.Next()
		require.NoError(t, err)
		events = append(events, e)
	}

	t.Run("OK", func(t *testing.T) {
		// endpointForTest, serviceForTest = tc.endpoint, "test"
		rw := worker.NewWorkflowReplayer()
		rw.RegisterWorkflow(callerWorkflow)
		err = rw.ReplayWorkflowHistory(ilog.NewDefaultLogger(), &historypb.History{Events: events})
		require.NoError(t, err)
	})

	t.Run("EndpointMismatchOK", func(t *testing.T) {
		endpointForTest = "endpoint-changed" // It's okay to change the endpoint as it is environment specific.
		// endpointForTest, serviceForTest = tc.endpoint, "test"
		rw := worker.NewWorkflowReplayer()
		rw.RegisterWorkflow(callerWorkflow)
		err = rw.ReplayWorkflowHistory(ilog.NewDefaultLogger(), &historypb.History{Events: events})
		require.NoError(t, err)
	})

	t.Run("ServiceMismatchNDE", func(t *testing.T) {
		serviceForTest = "service-changed"
		// endpointForTest, serviceForTest = tc.endpoint, "test"
		rw := worker.NewWorkflowReplayer()
		rw.RegisterWorkflow(callerWorkflow)
		err = rw.ReplayWorkflowHistory(ilog.NewDefaultLogger(), &historypb.History{Events: events})
		require.ErrorContains(t, err, "[TMPRL1100]")
	})

	t.Run("OperationMismatchNDE", func(t *testing.T) {
		serviceForTest = "test" // Restore
		opForTest = "op-changed"
		rw := worker.NewWorkflowReplayer()
		rw.RegisterWorkflow(callerWorkflow)
		err = rw.ReplayWorkflowHistory(ilog.NewDefaultLogger(), &historypb.History{Events: events})
		require.ErrorContains(t, err, "[TMPRL1100]")
	})
}

func TestWorkflowTestSuite_NexusSyncOperation(t *testing.T) {
	op := nexus.NewSyncOperation("op", func(ctx context.Context, outcome string, opts nexus.StartOperationOptions) (string, error) {
		dealine, ok := ctx.Deadline()
		require.True(t, ok)
		timeout := time.Until(dealine)
		require.GreaterOrEqual(t, 10*time.Second, timeout)
		require.NotPanicsf(t, func() {
			temporalnexus.GetMetricsHandler(ctx)
			temporalnexus.GetLogger(ctx)
		}, "Failed to get metrics handler or logger from operation context.")

		switch outcome {
		case "ok":
			return outcome, nil
		case "operation-failed":
			return "", nexus.NewOperationFailedErrorf("test operation failed")
		case "operation-failed-cause":
			return "", &nexus.OperationError{
				Message: "test operation failed with cause",
				Cause:   temporal.NewApplicationError("test application error", "AppError"),
				State:   nexus.OperationStateFailed,
			}
		case "operation-canceled":
			return "", nexus.NewOperationCanceledErrorf("test operation canceled")
		case "operation-canceled-cause":
			return "", &nexus.OperationError{
				Message: "test operation canceled with cause",
				Cause:   temporal.NewApplicationError("test application error", "AppError"),
				State:   nexus.OperationStateCanceled,
			}
		case "handler-error":
			return "", nexus.NewHandlerErrorf(nexus.HandlerErrorTypeBadRequest, "test operation failed")
		}
		panic(fmt.Errorf("invalid outcome: %q", outcome))
	})
	wf := func(ctx workflow.Context, outcome string) error {
		client := workflow.NewNexusClient("endpoint", "test")
		fut := client.ExecuteOperation(ctx, op, outcome, workflow.NexusOperationOptions{})
		var exec workflow.NexusOperationExecution
		if err := fut.GetNexusOperationExecution().Get(ctx, &exec); err != nil {
			return err
		}
		var res string
		if err := fut.Get(ctx, &res); err != nil {
			return err
		}
		if res != "ok" {
			return fmt.Errorf("unexpected result: %v", res)
		}
		return nil
	}

	service := nexus.NewService("test")
	service.Register(op)

	cases := []struct {
		outcome    string
		checkError func(t *testing.T, err error)
	}{
		{
			outcome: "ok",
			checkError: func(t *testing.T, err error) {
				require.NoError(t, err)

			},
		},
		{
			outcome: "operation-failed",
			checkError: func(t *testing.T, err error) {
				var execErr *temporal.WorkflowExecutionError
				require.ErrorAs(t, err, &execErr)
				var opErr *temporal.NexusOperationError
				err = execErr.Unwrap()
				require.ErrorAs(t, err, &opErr)
				require.Equal(t, "endpoint", opErr.Endpoint)
				require.Equal(t, "test", opErr.Service)
				require.Equal(t, op.Name(), opErr.Operation)
				require.Empty(t, opErr.OperationToken)
				require.Equal(t, "nexus operation completed unsuccessfully", opErr.Message)
				err = opErr.Unwrap()
				var appErr *temporal.ApplicationError
				require.ErrorAs(t, err, &appErr)
				require.Equal(t, "test operation failed", appErr.Message())
			},
		},
		{
			outcome: "operation-failed-cause",
			checkError: func(t *testing.T, err error) {
				var execErr *temporal.WorkflowExecutionError
				require.ErrorAs(t, err, &execErr)
				var opErr *temporal.NexusOperationError
				err = execErr.Unwrap()
				require.ErrorAs(t, err, &opErr)
				require.Equal(t, "endpoint", opErr.Endpoint)
				require.Equal(t, "test", opErr.Service)
				require.Equal(t, op.Name(), opErr.Operation)
				require.Empty(t, opErr.OperationToken)
				require.Equal(t, "nexus operation completed unsuccessfully", opErr.Message)
				err = opErr.Unwrap()
				var appErr *temporal.ApplicationError
				require.ErrorAs(t, err, &appErr)
				require.Equal(t, "test operation failed with cause", appErr.Message())
				require.Equal(t, "OperationError", appErr.Type())
				err = appErr.Unwrap()
				require.ErrorAs(t, err, &appErr)
				require.Equal(t, "test application error", appErr.Message())
				require.Equal(t, "AppError", appErr.Type())
			},
		},
		{
			outcome: "operation-canceled",
			checkError: func(t *testing.T, err error) {
				var execErr *temporal.WorkflowExecutionError
				require.ErrorAs(t, err, &execErr)
				var opErr *temporal.NexusOperationError
				err = execErr.Unwrap()
				require.ErrorAs(t, err, &opErr)
				require.Equal(t, "endpoint", opErr.Endpoint)
				require.Equal(t, "test", opErr.Service)
				require.Equal(t, op.Name(), opErr.Operation)
				require.Empty(t, opErr.OperationToken)
				require.Equal(t, "nexus operation completed unsuccessfully", opErr.Message)
				err = opErr.Unwrap()
				var cancErr *temporal.CanceledError
				require.ErrorAs(t, err, &cancErr)
				require.Equal(t, "test operation canceled", cancErr.Error())
			},
		},
		{
			outcome: "operation-canceled-cause",
			checkError: func(t *testing.T, err error) {
				var execErr *temporal.WorkflowExecutionError
				require.ErrorAs(t, err, &execErr)
				var opErr *temporal.NexusOperationError
				err = execErr.Unwrap()
				require.ErrorAs(t, err, &opErr)
				require.Equal(t, "endpoint", opErr.Endpoint)
				require.Equal(t, "test", opErr.Service)
				require.Equal(t, op.Name(), opErr.Operation)
				require.Empty(t, opErr.OperationToken)
				require.Equal(t, "nexus operation completed unsuccessfully", opErr.Message)
				err = opErr.Unwrap()
				var cancErr *temporal.CanceledError
				require.ErrorAs(t, err, &cancErr)
				require.Equal(t, "test operation canceled with cause", cancErr.Error())
				err = cancErr.Unwrap()
				var appErr *temporal.ApplicationError
				require.ErrorAs(t, err, &appErr)
				require.Equal(t, "test application error", appErr.Message())
				require.Equal(t, "AppError", appErr.Type())
			},
		},
		{
			outcome: "handler-error",
			checkError: func(t *testing.T, err error) {
				var execErr *temporal.WorkflowExecutionError
				require.ErrorAs(t, err, &execErr)
				var opErr *temporal.NexusOperationError
				err = execErr.Unwrap()
				require.ErrorAs(t, err, &opErr)
				require.Equal(t, "endpoint", opErr.Endpoint)
				require.Equal(t, "test", opErr.Service)
				require.Equal(t, op.Name(), opErr.Operation)
				require.Empty(t, opErr.OperationToken)
				require.Equal(t, "nexus operation completed unsuccessfully", opErr.Message)
				err = opErr.Unwrap()
				var handlerErr *nexus.HandlerError
				require.ErrorAs(t, err, &handlerErr)
				require.Equal(t, nexus.HandlerErrorTypeBadRequest, handlerErr.Type)
				require.Equal(t, "test operation failed", handlerErr.Message)
			},
		},
	}

	for _, tc := range cases {
		t.Run(tc.outcome, func(t *testing.T) {
			suite := testsuite.WorkflowTestSuite{}
			env := suite.NewTestWorkflowEnvironment()
			env.RegisterNexusService(service)
			env.ExecuteWorkflow(wf, tc.outcome)
			require.True(t, env.IsWorkflowCompleted())
			tc.checkError(t, env.GetWorkflowError())
		})
	}
}

func TestWorkflowTestSuite_WorkflowRunOperation(t *testing.T) {
	handlerWF := func(ctx workflow.Context, outcome string) (string, error) {
		if outcome == "ok" {
			return "ok", nil
		}
		return "", fmt.Errorf("expected failure")
	}

	op := temporalnexus.NewWorkflowRunOperation(
		"op",
		handlerWF,
		func(ctx context.Context, id string, opts nexus.StartOperationOptions) (client.StartWorkflowOptions, error) {
			require.NotPanicsf(t, func() {
				temporalnexus.GetMetricsHandler(ctx)
				temporalnexus.GetLogger(ctx)
			}, "Failed to get metrics handler or logger from operation context.")

			return client.StartWorkflowOptions{ID: opts.RequestID}, nil
		})

	callerWF := func(ctx workflow.Context, outcome string) error {
		client := workflow.NewNexusClient("endpoint", "test")
		fut := client.ExecuteOperation(ctx, op, outcome, workflow.NexusOperationOptions{})
		var exec workflow.NexusOperationExecution
		if err := fut.GetNexusOperationExecution().Get(ctx, &exec); err != nil {
			return err
		}
		if exec.OperationToken == "" {
			return errors.New("got empty operation ID")
		}

		var result string
		if err := fut.Get(ctx, &result); err != nil {
			return err
		}
		if result != "ok" {
			return fmt.Errorf("expected result to be 'ok', got: %s", result)
		}
		return nil
	}

	service := nexus.NewService("test")
	service.Register(op)

	t.Run("ok", func(t *testing.T) {
		suite := testsuite.WorkflowTestSuite{}
		env := suite.NewTestWorkflowEnvironment()
		env.RegisterWorkflow(handlerWF)
		env.RegisterNexusService(service)

		env.ExecuteWorkflow(callerWF, "ok")
		require.True(t, env.IsWorkflowCompleted())
		require.NoError(t, env.GetWorkflowError())
	})

	t.Run("fail", func(t *testing.T) {
		suite := testsuite.WorkflowTestSuite{}
		env := suite.NewTestWorkflowEnvironment()
		env.RegisterWorkflow(handlerWF)
		env.RegisterNexusService(service)

		env.ExecuteWorkflow(callerWF, "fail")
		require.True(t, env.IsWorkflowCompleted())

		var execErr *temporal.WorkflowExecutionError
		err := env.GetWorkflowError()
		require.ErrorAs(t, err, &execErr)
		var opErr *temporal.NexusOperationError
		err = execErr.Unwrap()
		require.ErrorAs(t, err, &opErr)
		require.Equal(t, "endpoint", opErr.Endpoint)
		require.Equal(t, "test", opErr.Service)
		require.Equal(t, op.Name(), opErr.Operation)
		require.Equal(t, "nexus operation completed unsuccessfully", opErr.Message)
		err = opErr.Unwrap()
		var appErr *temporal.ApplicationError
		require.ErrorAs(t, err, &appErr)
		require.Equal(t, "expected failure", appErr.Message())
	})
}

func TestWorkflowTestSuite_ActivityBackedNexusOperation(t *testing.T) {
	echoActivity := func(ctx context.Context, in string) (string, error) {
		return "echo:" + in, nil
	}

	op := temporalnexus.MustNewTemporalOperation(temporalnexus.TemporalOperationOptions[string, string]{
		Name: "act-op",
		Start: func(ctx context.Context, nc temporalnexus.NexusClient, input string, _ temporalnexus.StartTemporalOperationOptions) (temporalnexus.TemporalOperationResult[string], error) {
			return temporalnexus.StartActivity(ctx, nc, client.StartActivityOptions{
				ID:                  "act-" + input,
				StartToCloseTimeout: 10 * time.Second,
			}, echoActivity, input)
		},
	})

	callerWF := func(ctx workflow.Context, input string) (string, error) {
		nc := workflow.NewNexusClient("endpoint", "test")
		fut := nc.ExecuteOperation(ctx, op, input, workflow.NexusOperationOptions{})
		var exec workflow.NexusOperationExecution
		if err := fut.GetNexusOperationExecution().Get(ctx, &exec); err != nil {
			return "", err
		}
		if exec.OperationToken == "" {
			return "", errors.New("got empty operation token")
		}
		var result string
		if err := fut.Get(ctx, &result); err != nil {
			return "", err
		}
		return result, nil
	}

	service := nexus.NewService("test")
	service.Register(op)

	suite := testsuite.WorkflowTestSuite{}
	env := suite.NewTestWorkflowEnvironment()
	env.RegisterActivity(echoActivity)
	env.RegisterNexusService(service)

	env.ExecuteWorkflow(callerWF, "hello")
	require.True(t, env.IsWorkflowCompleted())
	require.NoError(t, env.GetWorkflowError())
	var got string
	require.NoError(t, env.GetWorkflowResult(&got))
	require.Equal(t, "echo:hello", got)
}

func TestWorkflowTestSuite_ActivityBackedNexusOperationValidation(t *testing.T) {
	const taskQueue = "activity-validation-task-queue"

	type validationInput struct {
		Mode       string
		ActivityID string
	}
	type validationResult struct {
		ValidationError     string
		HandlerErrorType    string
		ValidActivityResult string
	}

	validationActivity := func(_ context.Context, result validationResult) (validationResult, error) {
		result.ValidActivityResult = "completed"
		return result, nil
	}
	op := temporalnexus.MustNewTemporalOperation(temporalnexus.TemporalOperationOptions[validationInput, validationResult]{
		Name: "activity-validation-op",
		Start: func(ctx context.Context, nc temporalnexus.NexusClient, input validationInput, _ temporalnexus.StartTemporalOperationOptions) (temporalnexus.TemporalOperationResult[validationResult], error) {
			var validationErr error
			switch input.Mode {
			case "missing-id":
				_, validationErr = temporalnexus.StartUntypedActivity[validationResult](ctx, nc, client.StartActivityOptions{
					StartToCloseTimeout: time.Minute,
				}, validationActivity, validationResult{})
			case "missing-timeouts":
				_, validationErr = temporalnexus.StartUntypedActivity[validationResult](ctx, nc, client.StartActivityOptions{
					ID: input.ActivityID + "-invalid",
				}, validationActivity, validationResult{})
			case "invalid-args":
				_, validationErr = temporalnexus.StartUntypedActivity[validationResult](ctx, nc, client.StartActivityOptions{
					ID:                  input.ActivityID + "-invalid",
					StartToCloseTimeout: time.Minute,
				}, validationActivity)
			default:
				return temporalnexus.TemporalOperationResult[validationResult]{}, fmt.Errorf("unknown validation mode %q", input.Mode)
			}
			if validationErr == nil {
				return temporalnexus.TemporalOperationResult[validationResult]{}, fmt.Errorf("expected %s validation to fail", input.Mode)
			}

			result := validationResult{ValidationError: validationErr.Error()}
			var handlerErr *nexus.HandlerError
			if errors.As(validationErr, &handlerErr) {
				result.HandlerErrorType = string(handlerErr.Type)
			}
			return temporalnexus.StartActivity(ctx, nc, client.StartActivityOptions{
				ID:                  input.ActivityID + "-valid",
				StartToCloseTimeout: time.Minute,
			}, validationActivity, result)
		},
	})
	callerWorkflow := func(ctx workflow.Context, input validationInput) (validationResult, error) {
		c := workflow.NewNexusClient("endpoint", "test")
		var result validationResult
		err := c.ExecuteOperation(ctx, op, input, workflow.NexusOperationOptions{}).Get(ctx, &result)
		return result, err
	}

	service := nexus.NewService("test")
	require.NoError(t, service.Register(op))

	for _, tc := range []struct {
		name                 string
		mode                 string
		expectedError        string
		expectedHandlerError string
	}{
		{
			name:          "missing activity ID",
			mode:          "missing-id",
			expectedError: "activity ID is required",
		},
		{
			name:                 "missing close timeouts",
			mode:                 "missing-timeouts",
			expectedError:        "at least one of StartToCloseTimeout or ScheduleToCloseTimeout is required",
			expectedHandlerError: string(nexus.HandlerErrorTypeInternal),
		},
		{
			name:          "invalid untyped activity arguments",
			mode:          "invalid-args",
			expectedError: "expected 1 args for function",
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			suite := testsuite.WorkflowTestSuite{}
			env := suite.NewTestWorkflowEnvironment()
			env.SetStartWorkflowOptions(client.StartWorkflowOptions{TaskQueue: taskQueue})
			env.RegisterActivity(validationActivity)
			env.RegisterNexusService(service)

			startedActivities := 0
			startedTaskQueue := ""
			env.SetOnActivityStartedListener(func(info *sdkactivity.Info, _ context.Context, _ converter.EncodedValues) {
				startedActivities++
				startedTaskQueue = info.TaskQueue
			})

			env.ExecuteWorkflow(callerWorkflow, validationInput{
				Mode:       tc.mode,
				ActivityID: "validation-" + tc.mode,
			})
			require.True(t, env.IsWorkflowCompleted())
			require.NoError(t, env.GetWorkflowError())
			var result validationResult
			require.NoError(t, env.GetWorkflowResult(&result))
			require.Contains(t, result.ValidationError, tc.expectedError)
			require.Equal(t, tc.expectedHandlerError, result.HandlerErrorType)
			require.Equal(t, "completed", result.ValidActivityResult)
			require.Equal(t, 1, startedActivities, "only the valid retry should start an activity")
			require.Equal(t, taskQueue, startedTaskQueue, "empty activity task queue should default to the Nexus worker task queue")
		})
	}
}

func TestWorkflowTestSuite_WorkflowRunOperation_ScheduleToCloseTimeout(t *testing.T) {
	handlerSleepDuration := 500 * time.Millisecond
	handlerWF := func(ctx workflow.Context, _ nexus.NoValue) (nexus.NoValue, error) {
		return nil, workflow.Sleep(ctx, handlerSleepDuration)
	}

	opSleepDuration := 250 * time.Millisecond
	op := temporalnexus.NewWorkflowRunOperation(
		"op",
		handlerWF,
		func(ctx context.Context, _ nexus.NoValue, opts nexus.StartOperationOptions) (client.StartWorkflowOptions, error) {
			if opts.Header.Get(nexus.HeaderOperationTimeout) == "" {
				return client.StartWorkflowOptions{}, nexus.HandlerErrorf(nexus.HandlerErrorTypeBadRequest, "expected non empty operation timeout header")
			}
			time.Sleep(opSleepDuration)
			return client.StartWorkflowOptions{ID: opts.RequestID}, nil
		})

	callerWF := func(ctx workflow.Context, scheduleToCloseTimeout time.Duration) error {
		client := workflow.NewNexusClient("endpoint", "test")
		fut := client.ExecuteOperation(ctx, op, nil, workflow.NexusOperationOptions{
			ScheduleToCloseTimeout: scheduleToCloseTimeout,
		})
		var exec workflow.NexusOperationExecution
		if err := fut.GetNexusOperationExecution().Get(ctx, &exec); err != nil {
			return err
		}
		if exec.OperationToken == "" {
			return errors.New("got empty operation ID")
		}
		return fut.Get(ctx, nil)
	}

	service := nexus.NewService("test")
	service.Register(op)

	testCases := []struct {
		name                   string
		scheduleToCloseTimeout time.Duration
	}{
		{
			name:                   "success",
			scheduleToCloseTimeout: opSleepDuration + handlerSleepDuration + 100*time.Millisecond,
		},
		{
			name:                   "timeout before operation start",
			scheduleToCloseTimeout: opSleepDuration - 100*time.Millisecond,
		},
		{
			name:                   "timeout after operation start",
			scheduleToCloseTimeout: opSleepDuration + 100*time.Millisecond,
		},
	}

	for _, tc := range testCases {
		t.Run(tc.name, func(t *testing.T) {
			suite := testsuite.WorkflowTestSuite{}
			env := suite.NewTestWorkflowEnvironment()
			env.RegisterWorkflow(handlerWF)
			env.RegisterNexusService(service)
			env.ExecuteWorkflow(callerWF, tc.scheduleToCloseTimeout)
			require.True(t, env.IsWorkflowCompleted())
			if tc.scheduleToCloseTimeout >= opSleepDuration+handlerSleepDuration {
				require.NoError(t, env.GetWorkflowError())
			} else {
				var execErr *temporal.WorkflowExecutionError
				err := env.GetWorkflowError()
				require.ErrorAs(t, err, &execErr)
				var opErr *temporal.NexusOperationError
				err = execErr.Unwrap()
				require.ErrorAs(t, err, &opErr)
				require.Equal(t, "endpoint", opErr.Endpoint)
				require.Equal(t, "test", opErr.Service)
				require.Equal(t, op.Name(), opErr.Operation)
				if tc.scheduleToCloseTimeout < opSleepDuration {
					require.Empty(t, opErr.OperationToken)
				} else {
					require.NotEmpty(t, opErr.OperationToken)
				}
				require.Equal(t, "nexus operation completed unsuccessfully", opErr.Message)
				err = opErr.Unwrap()
				var timeoutErr *temporal.TimeoutError
				require.ErrorAs(t, err, &timeoutErr)
				require.Equal(t, "operation timed out", timeoutErr.Message())
			}
		})
	}
}

func TestWorkflowTestSuite_WorkflowRunOperation_WithCancel(t *testing.T) {
	wf := func(ctx workflow.Context, cancelBeforeStarted bool) error {
		childCtx, cancel := workflow.WithCancel(ctx)
		defer cancel()

		client := workflow.NewNexusClient("endpoint", "test")
		fut := client.ExecuteOperation(childCtx, workflowOp, "workflow-id", workflow.NexusOperationOptions{})
		if cancelBeforeStarted {
			cancel()
		}
		var exec workflow.NexusOperationExecution
		if err := fut.GetNexusOperationExecution().Get(ctx, &exec); err != nil {
			return err
		}
		if exec.OperationToken == "" {
			return errors.New("unexpected non empty operation token")
		}

		if !cancelBeforeStarted {
			cancel()
		}
		err := fut.Get(ctx, nil)
		return err
	}

	service := nexus.NewService("test")
	service.Register(workflowOp)

	cases := []struct {
		cancelBeforeStarted bool
		name                string
	}{
		{false, "AfterStarted"},
		{true, "BeforeStarted"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			suite := testsuite.WorkflowTestSuite{}
			env := suite.NewTestWorkflowEnvironment()
			env.RegisterWorkflow(waitForCancelWorkflow)
			env.RegisterNexusService(service)
			env.ExecuteWorkflow(wf, tc.cancelBeforeStarted)
			require.True(t, env.IsWorkflowCompleted())
			// Error wrapping is different in the test environment than the server (same as for child workflows).
			var execErr *temporal.WorkflowExecutionError
			err := env.GetWorkflowError()
			require.ErrorAs(t, err, &execErr)
			var opErr *temporal.NexusOperationError
			err = execErr.Unwrap()
			require.ErrorAs(t, err, &opErr)
			require.Equal(t, "endpoint", opErr.Endpoint)
			require.Equal(t, "test", opErr.Service)
			require.Equal(t, workflowOp.Name(), opErr.Operation)
			require.NotEmpty(t, opErr.OperationToken)
			require.Equal(t, "nexus operation completed unsuccessfully", opErr.Message)
			err = opErr.Unwrap()
			var canceledError *temporal.CanceledError
			require.ErrorAs(t, err, &canceledError)
		})
	}
}

func TestWorkflowTestSuite_WorkflowRunOperation_MultipleCallers(t *testing.T) {
	handlerWorkflowID := uuid.NewString()
	handlerWf := func(ctx workflow.Context, input string) (string, error) {
		workflow.GetSignalChannel(ctx, "terminate").Receive(ctx, nil)
		return "hello " + input, nil
	}

	op := temporalnexus.NewWorkflowRunOperation(
		"op",
		handlerWf,
		func(ctx context.Context, input string, opts nexus.StartOperationOptions) (client.StartWorkflowOptions, error) {
			var conflictPolicy enumspb.WorkflowIdConflictPolicy
			if input == "conflict-policy-use-existing" {
				conflictPolicy = enumspb.WORKFLOW_ID_CONFLICT_POLICY_USE_EXISTING
			}
			return client.StartWorkflowOptions{
				ID:                       handlerWorkflowID,
				WorkflowIDConflictPolicy: conflictPolicy,
			}, nil
		},
	)

	type CallerWfOutput struct {
		CntOk  int
		CntErr int
	}

	callerWf := func(ctx workflow.Context, input string, numCalls int) (CallerWfOutput, error) {
		output := CallerWfOutput{}
		var retError error

		wg := workflow.NewWaitGroup(ctx)
		execOpCh := workflow.NewChannel(ctx)
		client := workflow.NewNexusClient("endpoint", "test")

		for range numCalls {
			wg.Add(1)
			workflow.Go(ctx, func(ctx workflow.Context) {
				defer wg.Done()
				fut := client.ExecuteOperation(ctx, op, input, workflow.NexusOperationOptions{})
				var exec workflow.NexusOperationExecution
				err := fut.GetNexusOperationExecution().Get(ctx, &exec)
				if err != nil {
					output.CntErr++
					var handlerErr *nexus.HandlerError
					var appErr *temporal.ApplicationError
					if !errors.As(err, &handlerErr) {
						retError = err
					} else if !errors.As(handlerErr, &appErr) {
						retError = err
					} else if appErr.Type() != "WorkflowExecutionAlreadyStarted" {
						retError = err
					}
				} else {
					output.CntOk++
				}
				execOpCh.Send(ctx, nil)
				if err != nil {
					return
				}
				var res string
				err = fut.Get(ctx, &res)
				if err != nil {
					retError = err
				} else if res != "hello "+input {
					retError = fmt.Errorf("unexpected result from handler workflow: %q", res)
				}
			})
		}

		for range numCalls {
			execOpCh.Receive(ctx, nil)
		}

		if output.CntOk > 0 {
			// signal handler workflow so it will complete
			workflow.SignalExternalWorkflow(ctx, handlerWorkflowID, "", "terminate", nil).Get(ctx, nil)
		}
		wg.Wait(ctx)
		return output, retError
	}

	service := nexus.NewService("test")
	service.MustRegister(op)

	testCases := []struct {
		input       string
		checkOutput func(t *testing.T, numCalls int, res CallerWfOutput, err error)
	}{
		{
			input: "conflict-policy-fail",
			checkOutput: func(t *testing.T, numCalls int, res CallerWfOutput, err error) {
				require.NoError(t, err)
				require.EqualValues(t, 1, res.CntOk)
				require.EqualValues(t, numCalls-1, res.CntErr)
			},
		},
		{
			input: "conflict-policy-use-existing",
			checkOutput: func(t *testing.T, numCalls int, res CallerWfOutput, err error) {
				require.NoError(t, err)
				require.EqualValues(t, numCalls, res.CntOk)
				require.EqualValues(t, 0, res.CntErr)
			},
		},
	}

	// number of concurrent Nexus operation calls
	numCalls := 5
	for _, tc := range testCases {
		t.Run(tc.input, func(t *testing.T) {
			suite := testsuite.WorkflowTestSuite{}
			env := suite.NewTestWorkflowEnvironment()
			env.RegisterWorkflow(handlerWf)
			env.RegisterNexusService(service)

			env.ExecuteWorkflow(callerWf, tc.input, numCalls)
			require.True(t, env.IsWorkflowCompleted())
			var res CallerWfOutput
			err := env.GetWorkflowResult(&res)
			tc.checkOutput(t, numCalls, res, err)
		})
	}
}

func TestWorkflowTestSuite_NexusSyncOperation_ScheduleToCloseTimeout(t *testing.T) {
	sleepDuration := 500 * time.Millisecond
	op := nexus.NewSyncOperation(
		"sync-op",
		func(
			ctx context.Context,
			_ nexus.NoValue,
			opts nexus.StartOperationOptions,
		) (nexus.NoValue, error) {
			time.Sleep(sleepDuration)
			return nil, nil
		},
	)
	wf := func(ctx workflow.Context, scheduleToCloseTimeout time.Duration) error {
		client := workflow.NewNexusClient("endpoint", "test")
		fut := client.ExecuteOperation(ctx, op, nil, workflow.NexusOperationOptions{
			ScheduleToCloseTimeout: scheduleToCloseTimeout,
		})
		return fut.Get(ctx, nil)
	}

	service := nexus.NewService("test")
	service.Register(op)

	testCases := []struct {
		name                   string
		scheduleToCloseTimeout time.Duration
	}{
		{
			name:                   "success",
			scheduleToCloseTimeout: sleepDuration * 2,
		},
		{
			name:                   "timeout",
			scheduleToCloseTimeout: sleepDuration / 2,
		},
	}

	for _, tc := range testCases {
		t.Run(tc.name, func(t *testing.T) {
			suite := testsuite.WorkflowTestSuite{}
			env := suite.NewTestWorkflowEnvironment()
			env.RegisterWorkflow(waitForCancelWorkflow)
			env.RegisterNexusService(service)
			env.ExecuteWorkflow(wf, tc.scheduleToCloseTimeout)
			require.True(t, env.IsWorkflowCompleted())
			if tc.scheduleToCloseTimeout >= sleepDuration {
				require.NoError(t, env.GetWorkflowError())
			} else {
				var execErr *temporal.WorkflowExecutionError
				err := env.GetWorkflowError()
				require.ErrorAs(t, err, &execErr)
				var opErr *temporal.NexusOperationError
				err = execErr.Unwrap()
				require.ErrorAs(t, err, &opErr)
				require.Equal(t, "endpoint", opErr.Endpoint)
				require.Equal(t, "test", opErr.Service)
				require.Equal(t, op.Name(), opErr.Operation)
				require.Empty(t, opErr.OperationToken)
				require.Equal(t, "nexus operation completed unsuccessfully", opErr.Message)
				err = opErr.Unwrap()
				var timeoutErr *temporal.TimeoutError
				require.ErrorAs(t, err, &timeoutErr)
				require.Equal(t, "operation timed out", timeoutErr.Message())
			}
		})
	}
}

func TestWorkflowTestSuite_NexusSyncOperation_ClientMethods_Panic(t *testing.T) {
	var panicReason any
	op := nexus.NewSyncOperation("signal-op", func(ctx context.Context, _ nexus.NoValue, opts nexus.StartOperationOptions) (nexus.NoValue, error) {
		func() {
			defer func() {
				panicReason = recover()
			}()
			temporalnexus.GetClient(ctx).ExecuteWorkflow(ctx, client.StartWorkflowOptions{}, "test", "", "get-secret")
		}()
		return nil, nil
	})
	wf := func(ctx workflow.Context) error {
		client := workflow.NewNexusClient("endpoint", "test")
		fut := client.ExecuteOperation(ctx, op, nil, workflow.NexusOperationOptions{})
		return fut.Get(ctx, nil)
	}

	service := nexus.NewService("test")
	service.Register(op)

	suite := testsuite.WorkflowTestSuite{}
	env := suite.NewTestWorkflowEnvironment()
	env.RegisterWorkflow(waitForCancelWorkflow)
	env.RegisterNexusService(service)
	env.ExecuteWorkflow(wf)
	require.True(t, env.IsWorkflowCompleted())
	require.NoError(t, env.GetWorkflowError())
	require.Equal(t, "not implemented in the test environment", panicReason)
}

func TestWorkflowTestSuite_MockNexusOperation(t *testing.T) {
	serviceName := "test"
	dummyOpName := "dummy-operation"
	dummyOp := nexus.NewSyncOperation(
		dummyOpName,
		func(ctx context.Context, name string, opts nexus.StartOperationOptions) (string, error) {
			return "Hello " + name, nil
		},
	)

	wf := func(ctx workflow.Context, name string) (string, error) {
		client := workflow.NewNexusClient("endpoint", serviceName)
		fut := client.ExecuteOperation(
			ctx,
			dummyOp,
			name,
			workflow.NexusOperationOptions{
				ScheduleToCloseTimeout: 2 * time.Second,
			},
		)
		var exec workflow.NexusOperationExecution
		if err := fut.GetNexusOperationExecution().Get(ctx, &exec); err != nil {
			return "", err
		}
		var res string
		if err := fut.Get(ctx, &res); err != nil {
			return "", err
		}
		return res, nil
	}

	service := nexus.NewService(serviceName)
	service.Register(dummyOp)

	t.Run("mock result sync", func(t *testing.T) {
		suite := testsuite.WorkflowTestSuite{}
		env := suite.NewTestWorkflowEnvironment()
		env.RegisterNexusService(service)
		env.OnNexusOperation(
			service,
			dummyOp,
			"Temporal",
			workflow.NexusOperationOptions{
				ScheduleToCloseTimeout: 2 * time.Second,
				CancellationType:       workflow.NexusOperationCancellationTypeWaitCompleted,
			},
		).Return(
			&nexus.HandlerStartOperationResultSync[string]{
				Value: "fake result",
			},
			nil,
		)

		env.ExecuteWorkflow(wf, "Temporal")
		require.True(t, env.IsWorkflowCompleted())
		require.NoError(t, env.GetWorkflowError())
		var res string
		require.NoError(t, env.GetWorkflowResult(&res))
		require.Equal(t, "fake result", res)

		env.AssertExpectations(t)
		env.AssertNexusOperationNumberOfCalls(t, service.Name, 1)
		env.AssertNexusOperationCalled(t, service.Name, dummyOp.Name(), "Temporal", mock.Anything)
		env.AssertNexusOperationNotCalled(t, service.Name, dummyOp.Name(), "random", mock.Anything)
	})

	t.Run("mock result async", func(t *testing.T) {
		suite := testsuite.WorkflowTestSuite{}
		env := suite.NewTestWorkflowEnvironment()
		env.RegisterNexusService(service)
		env.OnNexusOperation(service, dummyOp, "Temporal", mock.Anything).Return(
			&nexus.HandlerStartOperationResultAsync{
				OperationToken: "operation-token",
			},
			nil,
		)
		require.NoError(t, env.RegisterNexusAsyncOperationCompletion(
			service.Name,
			dummyOp.Name(),
			"operation-token",
			"fake result",
			nil,
			0,
		))

		env.ExecuteWorkflow(wf, "Temporal")
		require.True(t, env.IsWorkflowCompleted())
		require.NoError(t, env.GetWorkflowError())
		var res string
		require.NoError(t, env.GetWorkflowResult(&res))
		require.Equal(t, "fake result", res)
	})

	t.Run("mock operation reference", func(t *testing.T) {
		suite := testsuite.WorkflowTestSuite{}
		env := suite.NewTestWorkflowEnvironment()
		env.OnNexusOperation(
			serviceName,
			nexus.NewOperationReference[string, string](dummyOpName),
			"Temporal",
			mock.Anything,
		).Return(
			&nexus.HandlerStartOperationResultSync[string]{
				Value: "fake result",
			},
			nil,
		)
		env.ExecuteWorkflow(wf, "Temporal")
		require.True(t, env.IsWorkflowCompleted())
		require.NoError(t, env.GetWorkflowError())
		var res string
		require.NoError(t, env.GetWorkflowResult(&res))
		require.Equal(t, "fake result", res)
	})

	t.Run("mock operation reference existing service", func(t *testing.T) {
		suite := testsuite.WorkflowTestSuite{}
		env := suite.NewTestWorkflowEnvironment()
		env.RegisterNexusService(service)
		env.OnNexusOperation(
			serviceName,
			nexus.NewOperationReference[string, string](dummyOpName),
			"Temporal",
			mock.Anything,
		).Return(
			&nexus.HandlerStartOperationResultSync[string]{
				Value: "fake result",
			},
			nil,
		)
		env.ExecuteWorkflow(wf, "Temporal")
		require.True(t, env.IsWorkflowCompleted())
		require.NoError(t, env.GetWorkflowError())
		var res string
		require.NoError(t, env.GetWorkflowResult(&res))
		require.Equal(t, "fake result", res)
	})

	t.Run("mock error operation", func(t *testing.T) {
		suite := testsuite.WorkflowTestSuite{}
		env := suite.NewTestWorkflowEnvironment()
		env.RegisterNexusService(service)
		env.OnNexusOperation(service, dummyOp, "Temporal", mock.Anything).Return(
			nil,
			errors.New("workflow operation failed"),
		)

		env.ExecuteWorkflow(wf, "Temporal")
		require.True(t, env.IsWorkflowCompleted())
		require.ErrorContains(t, env.GetWorkflowError(), "internal handler error")
	})

	t.Run("mock error handler", func(t *testing.T) {
		suite := testsuite.WorkflowTestSuite{}
		env := suite.NewTestWorkflowEnvironment()
		env.RegisterNexusService(service)
		env.OnNexusOperation(service, dummyOp, "Temporal", mock.Anything).Return(
			&nexus.HandlerStartOperationResultAsync{
				OperationToken: "operation-token",
			},
			nil,
		)
		require.NoError(t, env.RegisterNexusAsyncOperationCompletion(
			serviceName,
			dummyOpName,
			"operation-token",
			"",
			errors.New("workflow handler failed"),
			1*time.Second,
		))

		env.ExecuteWorkflow(wf, "Temporal")
		require.True(t, env.IsWorkflowCompleted())
		var execErr *temporal.WorkflowExecutionError
		err := env.GetWorkflowError()
		require.ErrorAs(t, err, &execErr)
		var opErr *temporal.NexusOperationError
		err = execErr.Unwrap()
		require.ErrorAs(t, err, &opErr)
		require.ErrorContains(t, opErr, "workflow handler failed")
	})

	t.Run("mock after ok", func(t *testing.T) {
		suite := testsuite.WorkflowTestSuite{}
		env := suite.NewTestWorkflowEnvironment()
		env.RegisterNexusService(service)
		env.OnNexusOperation(
			service,
			dummyOp,
			"Temporal",
			workflow.NexusOperationOptions{
				ScheduleToCloseTimeout: 2 * time.Second,
				CancellationType:       workflow.NexusOperationCancellationTypeWaitCompleted,
			},
		).After(1*time.Second).Return(
			&nexus.HandlerStartOperationResultSync[string]{
				Value: "fake result",
			},
			nil,
		)

		env.ExecuteWorkflow(wf, "Temporal")
		require.True(t, env.IsWorkflowCompleted())
		require.NoError(t, env.GetWorkflowError())
		var res string
		require.NoError(t, env.GetWorkflowResult(&res))
		require.Equal(t, "fake result", res)
	})

	t.Run("mock after timeout", func(t *testing.T) {
		suite := testsuite.WorkflowTestSuite{}
		env := suite.NewTestWorkflowEnvironment()
		env.RegisterNexusService(service)
		env.OnNexusOperation(
			service,
			dummyOp,
			"Temporal",
			workflow.NexusOperationOptions{
				ScheduleToCloseTimeout: 2 * time.Second,
				CancellationType:       workflow.NexusOperationCancellationTypeWaitCompleted,
			},
		).After(3*time.Second).Return(
			&nexus.HandlerStartOperationResultSync[string]{
				Value: "fake result",
			},
			nil,
		)

		env.ExecuteWorkflow(wf, "Temporal")
		require.True(t, env.IsWorkflowCompleted())
		var execErr *temporal.WorkflowExecutionError
		err := env.GetWorkflowError()
		require.ErrorAs(t, err, &execErr)
		var opErr *temporal.NexusOperationError
		err = execErr.Unwrap()
		require.ErrorAs(t, err, &opErr)
		require.Equal(t, "nexus operation completed unsuccessfully", opErr.Message)
		err = opErr.Unwrap()
		var timeoutErr *temporal.TimeoutError
		require.ErrorAs(t, err, &timeoutErr)
		require.Equal(t, "operation timed out", timeoutErr.Message())
	})
}

func TestWorkflowTestSuite_NexusListeners(t *testing.T) {
	startedListenerCalled := false
	completedListenerCalled := false
	handlerWf := func(ctx workflow.Context, _ nexus.NoValue) (nexus.NoValue, error) {
		require.True(t, startedListenerCalled)
		require.False(t, completedListenerCalled)
		return nil, nil
	}
	op := temporalnexus.NewWorkflowRunOperation(
		"op",
		handlerWf,
		func(
			ctx context.Context,
			_ nexus.NoValue,
			opts nexus.StartOperationOptions,
		) (client.StartWorkflowOptions, error) {
			return client.StartWorkflowOptions{ID: opts.RequestID}, nil
		},
	)

	callerWf := func(ctx workflow.Context) error {
		client := workflow.NewNexusClient("endpoint", "test")
		fut := client.ExecuteOperation(ctx, op, nil, workflow.NexusOperationOptions{})
		var exec workflow.NexusOperationExecution
		if err := fut.GetNexusOperationExecution().Get(ctx, &exec); err != nil {
			return err
		}
		err := fut.Get(ctx, nil)
		require.True(t, completedListenerCalled)
		return err
	}

	service := nexus.NewService("test")
	service.Register(op)

	suite := testsuite.WorkflowTestSuite{}
	env := suite.NewTestWorkflowEnvironment()
	env.RegisterWorkflow(handlerWf)
	env.RegisterWorkflow(callerWf)
	env.RegisterNexusService(service)

	env.SetOnNexusOperationStartedListener(
		func(service, operation string, input converter.EncodedValue) {
			startedListenerCalled = true
		},
	)
	env.SetOnNexusOperationCompletedListener(
		func(service, operation string, result converter.EncodedValue, err error) {
			completedListenerCalled = true
		},
	)

	env.ExecuteWorkflow(callerWf)
	require.True(t, env.IsWorkflowCompleted())
	require.NoError(t, env.GetWorkflowError())
	require.True(t, startedListenerCalled)
	require.True(t, completedListenerCalled)
}

type workerInterceptor struct {
	interceptor.WorkerInterceptorBase
	logs []string // Store logs from the nexus interceptor when it pretends to be a logger.
}

type workflowInterceptor struct {
	interceptor.WorkflowInboundInterceptorBase
	interceptor.WorkflowOutboundInterceptorBase
}

type nexusInterceptor struct {
	interceptor.NexusOperationInboundInterceptorBase
	interceptor.NexusOperationOutboundInterceptorBase
	log.Logger // Also pretend to be a logger, we'll only implement Info to verify outbound interception.
	parent     *workerInterceptor
}

func (i *workerInterceptor) InterceptWorkflow(
	ctx workflow.Context,
	next interceptor.WorkflowInboundInterceptor,
) interceptor.WorkflowInboundInterceptor {
	return &workflowInterceptor{
		WorkflowInboundInterceptorBase: interceptor.WorkflowInboundInterceptorBase{
			Next: next,
		},
	}
}

func (i *workerInterceptor) InterceptNexusOperation(
	ctx context.Context,
	next interceptor.NexusOperationInboundInterceptor,
) interceptor.NexusOperationInboundInterceptor {
	return &nexusInterceptor{
		NexusOperationInboundInterceptorBase: interceptor.NexusOperationInboundInterceptorBase{
			Next: next,
		},
		parent: i,
	}
}

func (i *workflowInterceptor) Init(outbound interceptor.WorkflowOutboundInterceptor) error {
	i.WorkflowOutboundInterceptorBase.Next = outbound
	return i.WorkflowInboundInterceptorBase.Next.Init(i)
}

func (i *workflowInterceptor) ExecuteNexusOperation(
	ctx workflow.Context,
	input interceptor.ExecuteNexusOperationInput,
) workflow.NexusOperationFuture {
	input.NexusHeader["test"] = "present"
	return i.WorkflowOutboundInterceptorBase.Next.ExecuteNexusOperation(ctx, input)
}

func (i *nexusInterceptor) Init(ctx context.Context, outbound interceptor.NexusOperationOutboundInterceptor) error {
	i.NexusOperationOutboundInterceptorBase.Next = outbound
	info := nexus.ExtractHandlerInfo(ctx)
	if h := info.Header.Get("test"); h != "present" {
		return nexus.HandlerErrorf(nexus.HandlerErrorTypeBadRequest, `expected "test" header to be "present", got: %q`, h)
	}
	// Set for verification by the StartOperation interceptor method.
	info.Header.Set("init", "done")
	return i.NexusOperationInboundInterceptorBase.Next.Init(ctx, i)
}

func (i *nexusInterceptor) StartOperation(ctx context.Context, input interceptor.NexusStartOperationInput) (nexus.HandlerStartOperationResult[any], error) {
	if h := input.Options.Header.Get("init"); h != "done" {
		return nil, nexus.HandlerErrorf(nexus.HandlerErrorTypeBadRequest, `expected "init" header to be "done", got: %q`, h)
	}
	if in, ok := input.Input.(string); !ok || in != "input" {
		return nil, nexus.HandlerErrorf(nexus.HandlerErrorTypeBadRequest, `expected input to be a string with value "input", got: string? (%v) %q`, ok, in)
	}
	// Set for verification by the StartOperation handler method.
	input.Options.Header.Set("start", "done")
	return i.NexusOperationInboundInterceptorBase.Next.StartOperation(ctx, input)
}

func (i *nexusInterceptor) GetLogger(ctx context.Context) log.Logger {
	return i
}

// Info implements log.Logger.
func (i *nexusInterceptor) Info(msg string, keyvals ...any) {
	i.parent.logs = append(i.parent.logs, msg)
}

func TestInterceptors(t *testing.T) {
	skipOnCloud(t, cloudNeedsAdaptation, "combines a real-server endpoint test with an in-memory test environment")
	ctx, cancel := context.WithTimeout(context.Background(), time.Second*30)
	defer cancel()
	tc := newTestContext(t, ctx)

	op := nexus.NewSyncOperation("op", func(ctx context.Context, input string, opts nexus.StartOperationOptions) (string, error) {
		if h := opts.Header.Get("start"); h != "done" {
			return "", nexus.HandlerErrorf(nexus.HandlerErrorTypeBadRequest, `expected "start" header to be "done", got: %q`, h)
		}
		temporalnexus.GetLogger(ctx).Info("logged")
		return input, nil
	})

	wf := func(ctx workflow.Context) error {
		c := workflow.NewNexusClient(tc.endpoint, "test")
		fut := c.ExecuteOperation(ctx, op, "input", workflow.NexusOperationOptions{})
		var res string

		var exec workflow.NexusOperationExecution
		if err := fut.GetNexusOperationExecution().Get(ctx, &exec); err != nil {
			return fmt.Errorf("expected start to succeed: %w", err)
		}
		if exec.OperationToken != "" {
			return fmt.Errorf("expected empty operation token")
		}
		if err := fut.Get(ctx, &res); err != nil {
			return err
		}
		// If the operation didn't fail, the interceptors injected and verified the headers, the result should be an echo of the input provided.
		if res != "input" {
			return fmt.Errorf("unexpected result: %v", res)
		}
		return nil
	}

	service := nexus.NewService("test")
	service.MustRegister(op)

	t.Run("RealServer", func(t *testing.T) {
		i := &workerInterceptor{}
		w := worker.New(tc.client, tc.taskQueue, worker.Options{
			Interceptors: []interceptor.WorkerInterceptor{i},
		})
		w.RegisterNexusService(service)
		w.RegisterWorkflow(wf)
		require.NoError(t, w.Start())
		t.Cleanup(w.Stop)

		run, err := tc.client.ExecuteWorkflow(ctx, client.StartWorkflowOptions{
			TaskQueue: tc.taskQueue,
			// The endpoint registry may take a bit to propagate to the history service, use a shorter workflow task
			// timeout to speed up the attempts.
			WorkflowTaskTimeout: time.Second,
		}, wf)
		require.NoError(t, err)
		require.NoError(t, run.Get(ctx, nil))
		require.Equal(t, []string{"logged"}, i.logs)
	})

	t.Run("TestEnv", func(t *testing.T) {
		suite := testsuite.WorkflowTestSuite{}
		env := suite.NewTestWorkflowEnvironment()
		env.SetWorkerOptions(worker.Options{
			Interceptors: []interceptor.WorkerInterceptor{
				&workerInterceptor{},
			},
		})
		env.RegisterNexusService(service)
		env.RegisterWorkflow(wf)

		env.ExecuteWorkflow(wf)
		require.True(t, env.IsWorkflowCompleted())
		require.NoError(t, env.GetWorkflowError())
	})
}

type opentracingTracer struct {
	interceptor.Tracer
	mock *mocktracer.MockTracer
}

const (
	traceWorkflowIDTag = "temporalWorkflowID"
	traceRunIDTag      = "temporalRunID"
)

type replaySpanKey struct {
	name       string
	workflowID string
	runID      string
}

func (t *opentracingTracer) FinishedSpans() []*interceptortest.SpanInfo {
	return t.spanChildren(t.mock.FinishedSpans(), 0)
}

func newReplaySpanKey(name, workflowID, runID string) *replaySpanKey {
	if !strings.HasPrefix(name, "RunWorkflow:") || workflowID == "" || runID == "" {
		return nil
	}

	return &replaySpanKey{name: name, workflowID: workflowID, runID: runID}
}

func appendReplaySpan(
	spans []*interceptortest.SpanInfo,
	span *interceptortest.SpanInfo,
	key *replaySpanKey,
	replays map[replaySpanKey]*interceptortest.SpanInfo,
) []*interceptortest.SpanInfo {
	if key == nil {
		return append(spans, span)
	}

	// Replay emits another RunWorkflow span for the same execution.
	if existing := replays[*key]; existing != nil {
		existing.Children = append(existing.Children, span.Children...)
		return spans
	}

	replays[*key] = span
	return append(spans, span)
}

func (t *opentracingTracer) spanChildren(spans []*mocktracer.MockSpan, parentID int) (ret []*interceptortest.SpanInfo) {
	replays := make(map[replaySpanKey]*interceptortest.SpanInfo)
	for _, s := range spans {
		if s.ParentID == parentID {
			workflowID, _ := s.Tag(traceWorkflowIDTag).(string)
			runID, _ := s.Tag(traceRunIDTag).(string)
			ret = appendReplaySpan(
				ret,
				interceptortest.Span(s.OperationName, t.spanChildren(spans, s.SpanContext.SpanID)...),
				newReplaySpanKey(s.OperationName, workflowID, runID),
				replays,
			)
		}
	}
	return
}

type otelTracer struct {
	interceptor.Tracer
	rec *tracetest.SpanRecorder
}

func (t *otelTracer) FinishedSpans() []*interceptortest.SpanInfo {
	return t.spanChildren(t.rec.Ended(), trace.SpanID{})
}

func (t *otelTracer) spanChildren(spans []sdktrace.ReadOnlySpan, parentID trace.SpanID) (ret []*interceptortest.SpanInfo) {
	replays := make(map[replaySpanKey]*interceptortest.SpanInfo)
	for _, s := range spans {
		if s.Parent().SpanID() == parentID {
			var workflowID, runID string
			for _, attr := range s.Attributes() {
				switch string(attr.Key) {
				case traceWorkflowIDTag:
					workflowID = attr.Value.AsString()
				case traceRunIDTag:
					runID = attr.Value.AsString()
				}
			}
			ret = appendReplaySpan(
				ret,
				interceptortest.Span(s.Name(), t.spanChildren(spans, s.SpanContext().SpanID())...),
				newReplaySpanKey(s.Name(), workflowID, runID),
				replays,
			)
		}
	}
	return
}

func TestNexusTracingInterceptor(t *testing.T) {
	skipOnCloud(t, cloudRequiresProvisioning, "creates a Nexus endpoint through Operator Service")
	cases := []struct {
		name   string
		tracer func(t *testing.T) interceptortest.TestTracer
	}{
		{
			name: "OTel",
			tracer: func(t *testing.T) interceptortest.TestTracer {
				rec := tracetest.NewSpanRecorder()
				tracer, err := opentelemetry.NewTracer(opentelemetry.TracerOptions{
					Tracer: sdktrace.NewTracerProvider(sdktrace.WithSpanProcessor(rec)).Tracer(""),
				})
				require.NoError(t, err)
				return &otelTracer{tracer, rec}
			},
		},
		{
			name: "OpenTracing",
			tracer: func(t *testing.T) interceptortest.TestTracer {
				mock := mocktracer.New()
				tracer, err := opentracing.NewTracer(opentracing.TracerOptions{Tracer: mock})
				require.NoError(t, err)

				return &opentracingTracer{Tracer: tracer, mock: mock}
			},
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			ctx, cancel := context.WithTimeout(context.Background(), time.Second*30)
			defer cancel()
			tracer := tc.tracer(t)
			tc := newTestContext(t, ctx, withClientInterceptors(interceptor.NewTracingInterceptor(tracer)))
			workflowID := "nexus-handler-workflow-" + uuid.NewString()

			wf := func(ctx workflow.Context) error {
				c := workflow.NewNexusClient(tc.endpoint, "test")
				opCtx, cancel := workflow.WithCancel(ctx)
				defer cancel()
				fut := c.ExecuteOperation(opCtx, workflowOp, workflowID, workflow.NexusOperationOptions{})
				if err := fut.GetNexusOperationExecution().Get(ctx, nil); err != nil {
					return fmt.Errorf("failed starting nexus operation: %w", err)
				}
				cancel()
				if err := fut.Get(ctx, nil); err == nil || !errors.As(err, new(*temporal.CanceledError)) {
					return fmt.Errorf("expected nexus operation to fail with a canceled error, got: %w", err)
				}
				return nil
			}

			w := worker.New(tc.client, tc.taskQueue, worker.Options{})
			service := nexus.NewService("test")
			service.MustRegister(workflowOp)
			w.RegisterNexusService(service)
			w.RegisterWorkflowWithOptions(wf, workflow.RegisterOptions{Name: "caller"})
			w.RegisterWorkflow(waitForCancelWorkflow)
			require.NoError(t, w.Start())
			t.Cleanup(w.Stop)

			run, err := tc.client.ExecuteWorkflow(ctx, client.StartWorkflowOptions{
				TaskQueue: tc.taskQueue,
				// The endpoint registry may take a bit to propagate to the history service, use a shorter workflow task
				// timeout to speed up the attempts.
				WorkflowTaskTimeout: time.Second,
			}, "caller")
			require.NoError(t, err)
			require.NoError(t, run.Get(ctx, nil))

			require.Equal(t, []*interceptortest.SpanInfo{
				interceptortest.Span("StartWorkflow:caller",
					interceptortest.Span("RunWorkflow:caller",
						interceptortest.Span("StartNexusOperation:test/workflow-op",
							interceptortest.Span("RunStartNexusOperationHandler:test/workflow-op",
								interceptortest.Span("StartWorkflow:waitForCancelWorkflow",
									interceptortest.Span("RunWorkflow:waitForCancelWorkflow"))),
							interceptortest.Span("RunCancelNexusOperationHandler:test/workflow-op")))),
			}, tracer.FinishedSpans())
		})
	}
}

func TestWorkflowTestSuite_WorkflowRunOperation_ScheduleToStartTimeout(t *testing.T) {
	handlerWF := func(ctx workflow.Context, _ nexus.NoValue) (nexus.NoValue, error) {
		return nil, nil
	}

	opStartDelay := 250 * time.Millisecond
	op := temporalnexus.NewWorkflowRunOperation(
		"op",
		handlerWF,
		func(ctx context.Context, _ nexus.NoValue, opts nexus.StartOperationOptions) (client.StartWorkflowOptions, error) {
			time.Sleep(opStartDelay)
			return client.StartWorkflowOptions{ID: opts.RequestID}, nil
		})

	callerWF := func(ctx workflow.Context) error {
		client := workflow.NewNexusClient("endpoint", "test")
		fut := client.ExecuteOperation(ctx, op, nil, workflow.NexusOperationOptions{
			ScheduleToStartTimeout: opStartDelay - 100*time.Millisecond,
			ScheduleToCloseTimeout: 10 * time.Second, // Long enough to not interfere
		})
		return fut.Get(ctx, nil)
	}

	service := nexus.NewService("test")
	service.Register(op)

	suite := testsuite.WorkflowTestSuite{}
	env := suite.NewTestWorkflowEnvironment()
	env.RegisterWorkflow(handlerWF)
	env.RegisterNexusService(service)
	env.ExecuteWorkflow(callerWF)
	require.True(t, env.IsWorkflowCompleted())

	var execErr *temporal.WorkflowExecutionError
	err := env.GetWorkflowError()
	require.ErrorAs(t, err, &execErr)
	var opErr *temporal.NexusOperationError
	err = execErr.Unwrap()
	require.ErrorAs(t, err, &opErr)
	require.Equal(t, "endpoint", opErr.Endpoint)
	require.Equal(t, "test", opErr.Service)
	require.Equal(t, op.Name(), opErr.Operation)
	require.Empty(t, opErr.OperationToken)
	require.Equal(t, "nexus operation completed unsuccessfully", opErr.Message)
	err = opErr.Unwrap()
	var timeoutErr *temporal.TimeoutError
	require.ErrorAs(t, err, &timeoutErr)
	require.Equal(t, enumspb.TIMEOUT_TYPE_SCHEDULE_TO_START, timeoutErr.TimeoutType())
	require.Contains(t, timeoutErr.Message(), "operation timed out")
}

func TestWorkflowTestSuite_WorkflowRunOperation_StartToCloseTimeout(t *testing.T) {
	handlerSleepDuration := 500 * time.Millisecond
	handlerWF := func(ctx workflow.Context, _ nexus.NoValue) (nexus.NoValue, error) {
		return nil, workflow.Sleep(ctx, handlerSleepDuration)
	}

	op := temporalnexus.NewWorkflowRunOperation(
		"op",
		handlerWF,
		func(ctx context.Context, _ nexus.NoValue, opts nexus.StartOperationOptions) (client.StartWorkflowOptions, error) {
			// Start quickly, no delay
			return client.StartWorkflowOptions{ID: opts.RequestID}, nil
		})

	callerWF := func(ctx workflow.Context) error {
		client := workflow.NewNexusClient("endpoint", "test")
		fut := client.ExecuteOperation(ctx, op, nil, workflow.NexusOperationOptions{
			StartToCloseTimeout:    handlerSleepDuration - 300*time.Millisecond,
			ScheduleToCloseTimeout: 10 * time.Second, // Long enough to not interfere
		})
		var exec workflow.NexusOperationExecution
		if err := fut.GetNexusOperationExecution().Get(ctx, &exec); err != nil {
			return err
		}
		if exec.OperationToken == "" {
			return errors.New("got empty operation ID")
		}
		return fut.Get(ctx, nil)
	}

	service := nexus.NewService("test")
	service.Register(op)

	suite := testsuite.WorkflowTestSuite{}
	env := suite.NewTestWorkflowEnvironment()
	env.RegisterWorkflow(handlerWF)
	env.RegisterNexusService(service)
	env.ExecuteWorkflow(callerWF)
	require.True(t, env.IsWorkflowCompleted())

	var execErr *temporal.WorkflowExecutionError
	err := env.GetWorkflowError()
	require.ErrorAs(t, err, &execErr)
	var opErr *temporal.NexusOperationError
	err = execErr.Unwrap()
	require.ErrorAs(t, err, &opErr)
	require.Equal(t, "endpoint", opErr.Endpoint)
	require.Equal(t, "test", opErr.Service)
	require.Equal(t, op.Name(), opErr.Operation)
	require.NotEmpty(t, opErr.OperationToken)
	require.Equal(t, "nexus operation completed unsuccessfully", opErr.Message)
	err = opErr.Unwrap()
	var timeoutErr *temporal.TimeoutError
	require.ErrorAs(t, err, &timeoutErr)
	require.Equal(t, enumspb.TIMEOUT_TYPE_START_TO_CLOSE, timeoutErr.TimeoutType())
	require.Contains(t, timeoutErr.Message(), "operation timed out")
}

func TestNexusTimeoutInteraction(t *testing.T) {
	skipOnCloud(t, cloudRequiresProvisioning, "creates a Nexus endpoint through Operator Service")
	if os.Getenv("DISABLE_NEXUS_CALLER_TIMEOUT_TESTS") == "1" {
		t.Skip()
	}
	// Test that when multiple timeouts are configured, the first one to expire fires
	handlerWF := func(ctx workflow.Context, _ nexus.NoValue) (nexus.NoValue, error) {
		// Sleep long enough that timeouts will fire
		return nil, workflow.Sleep(ctx, 10*time.Second)
	}

	testCases := []struct {
		name                   string
		scheduleToCloseTimeout time.Duration
		scheduleToStartTimeout time.Duration
		startToCloseTimeout    time.Duration
		opStartDelay           time.Duration
		expectedTimeoutType    enumspb.TimeoutType
		expectOperationToken   bool
	}{
		{
			name:                   "schedule-to-start fires first",
			scheduleToCloseTimeout: 10 * time.Second,
			scheduleToStartTimeout: 3 * time.Second,
			startToCloseTimeout:    5 * time.Second,
			opStartDelay:           4 * time.Second,
			expectedTimeoutType:    enumspb.TIMEOUT_TYPE_SCHEDULE_TO_START,
			expectOperationToken:   false,
		},
		{
			name:                   "start-to-close fires first",
			scheduleToCloseTimeout: 10 * time.Second,
			scheduleToStartTimeout: 5 * time.Second,
			startToCloseTimeout:    3 * time.Second,
			opStartDelay:           0,
			expectedTimeoutType:    enumspb.TIMEOUT_TYPE_START_TO_CLOSE,
			expectOperationToken:   true,
		},
		{
			name:                   "schedule-to-close fires first",
			scheduleToCloseTimeout: 3 * time.Second,
			scheduleToStartTimeout: 5 * time.Second,
			startToCloseTimeout:    5 * time.Second,
			opStartDelay:           0,
			expectedTimeoutType:    enumspb.TIMEOUT_TYPE_SCHEDULE_TO_CLOSE,
			expectOperationToken:   true,
		},
	}

	for _, tc := range testCases {
		t.Run(tc.name, func(t *testing.T) {
			ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
			defer cancel()
			tctx := newTestContext(t, ctx)

			op := temporalnexus.NewWorkflowRunOperation(
				"op",
				handlerWF,
				func(ctx context.Context, _ nexus.NoValue, opts nexus.StartOperationOptions) (client.StartWorkflowOptions, error) {
					if tc.opStartDelay > 0 {
						time.Sleep(tc.opStartDelay)
					}
					return client.StartWorkflowOptions{ID: opts.RequestID}, nil
				})

			callerWF := func(ctx workflow.Context) error {
				client := workflow.NewNexusClient(tctx.endpoint, "test")
				fut := client.ExecuteOperation(ctx, op, nil, workflow.NexusOperationOptions{
					ScheduleToCloseTimeout: tc.scheduleToCloseTimeout,
					ScheduleToStartTimeout: tc.scheduleToStartTimeout,
					StartToCloseTimeout:    tc.startToCloseTimeout,
				})
				return fut.Get(ctx, nil)
			}

			service := nexus.NewService("test")
			service.MustRegister(op)

			w := worker.New(tctx.client, tctx.taskQueue, worker.Options{})
			w.RegisterWorkflow(handlerWF)
			w.RegisterWorkflow(callerWF)
			w.RegisterNexusService(service)
			w.Start()
			defer w.Stop()
			run, err := tctx.client.ExecuteWorkflow(ctx, client.StartWorkflowOptions{
				ID:        t.Name(),
				TaskQueue: tctx.taskQueue,
			}, callerWF)
			require.NoError(t, err)
			err = run.Get(ctx, nil)
			var execErr *temporal.WorkflowExecutionError
			require.ErrorAs(t, err, &execErr)
			var opErr *temporal.NexusOperationError
			err = execErr.Unwrap()
			require.ErrorAs(t, err, &opErr)
			require.Equal(t, tctx.endpoint, opErr.Endpoint)
			require.Equal(t, "test", opErr.Service)
			require.Equal(t, op.Name(), opErr.Operation)
			if tc.expectOperationToken {
				require.NotEmpty(t, opErr.OperationToken)
			} else {
				require.Empty(t, opErr.OperationToken)
			}
			require.Equal(t, "nexus operation completed unsuccessfully", opErr.Message)
			err = opErr.Unwrap()
			var timeoutErr *temporal.TimeoutError
			require.ErrorAs(t, err, &timeoutErr)
			require.Equal(t, tc.expectedTimeoutType, timeoutErr.TimeoutType())
			require.Contains(t, timeoutErr.Message(), "operation timed out")
		})
	}
}

// callee is a workflow that completes once it receives a single signal. Used as the
// callee of a signal issued by a Nexus operation handler.
func callee(ctx workflow.Context) (string, error) {
	var received string
	workflow.GetSignalChannel(ctx, "test-signal").Receive(ctx, &received)
	return received, nil
}

// TestNexusSignalOperationLinks verifies bidirectional link propagation when a Nexus operation
// handler signals a workflow via signalWithStart: the inbound Nexus task links are forwarded onto
// the SignalWithStartWorkflowExecution request (forward), and the server's response link lands on the
// caller's NexusOperationCompleted history event (backward).
//
// Requires a real server with history.enableCHASMSignalBacklinks=true; the response link path is not
// implemented by the in-memory test server. Gated behind ENABLE_SIGNAL_RESPONSE_LINK_TESTS so it is
// skipped by default.
func TestNexusSignalOperationLinks(t *testing.T) {
	skipOnCloud(t, cloudRequiresProvisioning, "creates a Nexus endpoint through Operator Service")
	if os.Getenv("ENABLE_SIGNAL_RESPONSE_LINK_TESTS") != "1" {
		t.Skip("set ENABLE_SIGNAL_RESPONSE_LINK_TESTS=1 and run against a server with history.enableCHASMSignalBacklinks=true")
	}
	ctx, cancel := context.WithTimeout(context.Background(), defaultNexusTestTimeout)
	defer cancel()
	tc := newTestContext(t, ctx)

	calleeID := "callee-" + uuid.NewString()

	// Sync operation handler that signalWithStarts the callee workflow, then returns.
	signalOp := nexus.NewSyncOperation("signal-op", func(ctx context.Context, _ nexus.NoValue, _ nexus.StartOperationOptions) (nexus.NoValue, error) {
		_, err := temporalnexus.GetClient(ctx).SignalWithStartWorkflow(ctx, calleeID, "test-signal", "from-nexus",
			client.StartWorkflowOptions{TaskQueue: tc.taskQueue}, callee)
		return nil, err
	})

	caller := func(ctx workflow.Context) error {
		c := workflow.NewNexusClient(tc.endpoint, "test")
		fut := c.ExecuteOperation(ctx, signalOp, nil, workflow.NexusOperationOptions{})
		return fut.Get(ctx, nil)
	}

	w := worker.New(tc.client, tc.taskQueue, worker.Options{})
	service := nexus.NewService("test")
	require.NoError(t, service.Register(signalOp))
	w.RegisterNexusService(service)
	w.RegisterWorkflow(caller)
	w.RegisterWorkflow(callee)
	require.NoError(t, w.Start())
	t.Cleanup(w.Stop)

	run, err := tc.client.ExecuteWorkflow(ctx, client.StartWorkflowOptions{
		ID:                  "caller-" + uuid.NewString(),
		TaskQueue:           tc.taskQueue,
		WorkflowTaskTimeout: time.Second,
	}, caller)
	require.NoError(t, err)
	require.NoError(t, run.Get(ctx, nil))

	// The callee should have completed with the forwarded signal value.
	var calleeResult string
	require.NoError(t, tc.client.GetWorkflow(ctx, calleeID, "").Get(ctx, &calleeResult))
	require.Equal(t, "from-nexus", calleeResult)

	// The response link should land on the caller's NexusOperationCompleted event, pointing at the
	// callee's WorkflowExecutionSignaled event.
	iter := tc.client.GetWorkflowHistory(ctx, run.GetID(), run.GetRunID(), false, enumspb.HISTORY_EVENT_FILTER_TYPE_ALL_EVENT)
	var completedEvent *historypb.HistoryEvent
	for iter.HasNext() {
		event, err := iter.Next()
		require.NoError(t, err)
		if event.GetEventType() == enumspb.EVENT_TYPE_NEXUS_OPERATION_COMPLETED {
			completedEvent = event
			break
		}
	}
	require.NotNil(t, completedEvent, "expected a NexusOperationCompleted event")
	require.Len(t, completedEvent.GetLinks(), 1, "expected one response link on the completed event")
	we := completedEvent.GetLinks()[0].GetWorkflowEvent()
	require.Equal(t, calleeID, we.GetWorkflowId())
	// Server PR temporalio/temporal#9897 keys these response links via RequestIdReference rather than
	// EventReference, so accept either oneof variant (matches the Java SignalOperationLinkingTest).
	var responseLinkEventType enumspb.EventType
	if we.GetRequestIdRef() != nil {
		responseLinkEventType = we.GetRequestIdRef().GetEventType()
	} else {
		responseLinkEventType = we.GetEventRef().GetEventType()
	}
	require.Equal(t, enumspb.EVENT_TYPE_WORKFLOW_EXECUTION_SIGNALED, responseLinkEventType)
}

// TestNexusMultiSignalOperationLinks verifies that a single Nexus operation handler signalling
// multiple workflows accumulates one response link per callee onto the caller's NexusOperationCompleted
// history event. This is the integration-level counterpart to the unit tests
// TestMultipleSignalsAccumulateAllResponseLinks and TestMixedSignalAndSignalWithStartAccumulateAllResponseLinks,
// and mirrors the Java SignalOperationLinkingTest.testMultiSignalOperationLinks scenario.
//
// Requires a real server with history.enableCHASMSignalBacklinks=true; gated behind
// ENABLE_SIGNAL_RESPONSE_LINK_TESTS so it is skipped by default.
func TestNexusMultiSignalOperationLinks(t *testing.T) {
	skipOnCloud(t, cloudRequiresProvisioning, "creates a Nexus endpoint through Operator Service")
	if os.Getenv("ENABLE_SIGNAL_RESPONSE_LINK_TESTS") != "1" {
		t.Skip("set ENABLE_SIGNAL_RESPONSE_LINK_TESTS=1 and run against a server with history.enableCHASMSignalBacklinks=true")
	}
	ctx, cancel := context.WithTimeout(context.Background(), defaultNexusTestTimeout)
	defer cancel()
	tc := newTestContext(t, ctx)

	calleeIDs := []string{
		"multicallee-a-" + uuid.NewString(),
		"multicallee-b-" + uuid.NewString(),
		"multicallee-c-" + uuid.NewString(),
	}

	// Sync operation handler that signalWithStarts every callee workflow, then returns.
	signalOp := nexus.NewSyncOperation("signal-op", func(ctx context.Context, _ nexus.NoValue, _ nexus.StartOperationOptions) (nexus.NoValue, error) {
		for _, calleeID := range calleeIDs {
			_, err := temporalnexus.GetClient(ctx).SignalWithStartWorkflow(ctx, calleeID, "test-signal", "from-nexus",
				client.StartWorkflowOptions{TaskQueue: tc.taskQueue}, callee)
			if err != nil {
				return nil, err
			}
		}
		return nil, nil
	})

	caller := func(ctx workflow.Context) error {
		c := workflow.NewNexusClient(tc.endpoint, "test")
		fut := c.ExecuteOperation(ctx, signalOp, nil, workflow.NexusOperationOptions{})
		return fut.Get(ctx, nil)
	}

	w := worker.New(tc.client, tc.taskQueue, worker.Options{})
	service := nexus.NewService("test")
	require.NoError(t, service.Register(signalOp))
	w.RegisterNexusService(service)
	w.RegisterWorkflow(caller)
	w.RegisterWorkflow(callee)
	require.NoError(t, w.Start())
	t.Cleanup(w.Stop)

	run, err := tc.client.ExecuteWorkflow(ctx, client.StartWorkflowOptions{
		ID:                  "multicaller-" + uuid.NewString(),
		TaskQueue:           tc.taskQueue,
		WorkflowTaskTimeout: time.Second,
	}, caller)
	require.NoError(t, err)
	require.NoError(t, run.Get(ctx, nil))

	// Every callee should have completed with the forwarded signal value.
	for _, calleeID := range calleeIDs {
		var calleeResult string
		require.NoError(t, tc.client.GetWorkflow(ctx, calleeID, "").Get(ctx, &calleeResult))
		require.Equal(t, "from-nexus", calleeResult)
	}

	// One response link per callee should land on the caller's NexusOperationCompleted event, each
	// pointing at the corresponding callee's WorkflowExecutionSignaled event.
	iter := tc.client.GetWorkflowHistory(ctx, run.GetID(), run.GetRunID(), false, enumspb.HISTORY_EVENT_FILTER_TYPE_ALL_EVENT)
	var completedEvent *historypb.HistoryEvent
	for iter.HasNext() {
		event, err := iter.Next()
		require.NoError(t, err)
		if event.GetEventType() == enumspb.EVENT_TYPE_NEXUS_OPERATION_COMPLETED {
			completedEvent = event
			break
		}
	}
	require.NotNil(t, completedEvent, "expected a NexusOperationCompleted event")
	require.Len(t, completedEvent.GetLinks(), len(calleeIDs), "expected one response link per callee on the completed event")

	linkedWorkflowIDs := make(map[string]struct{})
	for _, link := range completedEvent.GetLinks() {
		we := link.GetWorkflowEvent()
		linkedWorkflowIDs[we.GetWorkflowId()] = struct{}{}
		// Server PR temporalio/temporal#9897 keys these response links via RequestIdReference rather
		// than EventReference, so accept either oneof variant (matches the Java
		// SignalOperationLinkingTest).
		var responseLinkEventType enumspb.EventType
		if we.GetRequestIdRef() != nil {
			responseLinkEventType = we.GetRequestIdRef().GetEventType()
		} else {
			responseLinkEventType = we.GetEventRef().GetEventType()
		}
		require.Equal(t, enumspb.EVENT_TYPE_WORKFLOW_EXECUTION_SIGNALED, responseLinkEventType)
	}
	for _, calleeID := range calleeIDs {
		require.Contains(t, linkedWorkflowIDs, calleeID, "expected a response link pointing at callee %s", calleeID)
	}
}

// asyncHandler is the workflow backing the async Nexus operation in
// TestNexusAsyncSignalOperationLinks. It exists only so the operation can return an async result;
// the signal-to-callee (and thus the response link) happens in the operation's start handler, not here.
func asyncHandler(ctx workflow.Context, _ nexus.NoValue) (string, error) {
	return "async-done", nil
}

// TestNexusAsyncSignalOperationLinks verifies response link propagation for an async Nexus operation:
// the handler signals a callee workflow while starting the operation, and the server's response link
// lands on the caller's NexusOperationStarted history event (the async counterpart to the sync
// NexusOperationCompleted path covered by TestNexusSignalOperationLinks). This mirrors the unit
// test TestAsyncResponseIncludesSignalResponseLinks at the integration level.
//
// Requires a real server with history.enableCHASMSignalBacklinks=true; the response link path is not
// implemented by the in-memory test server. Gated behind ENABLE_SIGNAL_RESPONSE_LINK_TESTS so it is
// skipped by default.
func TestNexusAsyncSignalOperationLinks(t *testing.T) {
	skipOnCloud(t, cloudRequiresProvisioning, "creates a Nexus endpoint through Operator Service")
	if os.Getenv("ENABLE_SIGNAL_RESPONSE_LINK_TESTS") != "1" {
		t.Skip("set ENABLE_SIGNAL_RESPONSE_LINK_TESTS=1 and run against a server with history.enableCHASMSignalBacklinks=true")
	}
	ctx, cancel := context.WithTimeout(context.Background(), defaultNexusTestTimeout)
	defer cancel()
	tc := newTestContext(t, ctx)

	calleeID := "async-callee-" + uuid.NewString()

	// Async operation: the start handler signalWithStarts the callee (accumulating the response link),
	// then starts the backing handler workflow, yielding an async result.
	signalOp := temporalnexus.NewWorkflowRunOperation(
		"async-signal-op",
		asyncHandler,
		func(ctx context.Context, _ nexus.NoValue, soo nexus.StartOperationOptions) (client.StartWorkflowOptions, error) {
			_, err := temporalnexus.GetClient(ctx).SignalWithStartWorkflow(ctx, calleeID, "test-signal", "from-nexus",
				client.StartWorkflowOptions{TaskQueue: tc.taskQueue}, callee)
			if err != nil {
				return client.StartWorkflowOptions{}, err
			}
			return client.StartWorkflowOptions{ID: soo.RequestID}, nil
		},
	)

	caller := func(ctx workflow.Context) error {
		c := workflow.NewNexusClient(tc.endpoint, "test")
		fut := c.ExecuteOperation(ctx, signalOp, nil, workflow.NexusOperationOptions{})
		// Wait for the operation to start (and thus the NexusOperationStarted event to be written),
		// then for it to complete.
		if err := fut.GetNexusOperationExecution().Get(ctx, nil); err != nil {
			return err
		}
		return fut.Get(ctx, nil)
	}

	w := worker.New(tc.client, tc.taskQueue, worker.Options{})
	service := nexus.NewService("test")
	require.NoError(t, service.Register(signalOp))
	w.RegisterNexusService(service)
	w.RegisterWorkflow(caller)
	w.RegisterWorkflow(callee)
	w.RegisterWorkflow(asyncHandler)
	require.NoError(t, w.Start())
	t.Cleanup(w.Stop)

	run, err := tc.client.ExecuteWorkflow(ctx, client.StartWorkflowOptions{
		ID:                  "async-caller-" + uuid.NewString(),
		TaskQueue:           tc.taskQueue,
		WorkflowTaskTimeout: time.Second,
	}, caller)
	require.NoError(t, err)
	require.NoError(t, run.Get(ctx, nil))

	// The callee should have completed with the forwarded signal value.
	var calleeResult string
	require.NoError(t, tc.client.GetWorkflow(ctx, calleeID, "").Get(ctx, &calleeResult))
	require.Equal(t, "from-nexus", calleeResult)

	// The response link should land on the caller's NexusOperationStarted event, pointing at the callee's
	// WorkflowExecutionSignaled event.
	iter := tc.client.GetWorkflowHistory(ctx, run.GetID(), run.GetRunID(), false, enumspb.HISTORY_EVENT_FILTER_TYPE_ALL_EVENT)
	var startedEvent *historypb.HistoryEvent
	for iter.HasNext() {
		event, err := iter.Next()
		require.NoError(t, err)
		if event.GetEventType() == enumspb.EVENT_TYPE_NEXUS_OPERATION_STARTED {
			startedEvent = event
			break
		}
	}
	require.NotNil(t, startedEvent, "expected a NexusOperationStarted event")

	// Find the response link that points at the callee workflow (the started event may also carry an
	// operation-start link to the handler workflow).
	var calleeLink *common.Link_WorkflowEvent
	for _, link := range startedEvent.GetLinks() {
		if we := link.GetWorkflowEvent(); we.GetWorkflowId() == calleeID {
			calleeLink = we
			break
		}
	}
	require.NotNil(t, calleeLink, "expected a response link pointing at callee %s on the started event", calleeID)
	// Server PR temporalio/temporal#9897 keys these response links via RequestIdReference rather than
	// EventReference, so accept either oneof variant (matches the Java SignalOperationLinkingTest).
	var responseLinkEventType enumspb.EventType
	if calleeLink.GetRequestIdRef() != nil {
		responseLinkEventType = calleeLink.GetRequestIdRef().GetEventType()
	} else {
		responseLinkEventType = calleeLink.GetEventRef().GetEventType()
	}
	require.Equal(t, enumspb.EVENT_TYPE_WORKFLOW_EXECUTION_SIGNALED, responseLinkEventType)
}
