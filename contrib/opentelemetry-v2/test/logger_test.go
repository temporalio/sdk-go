package opentelemetry_test

import (
	"context"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/nexus-rpc/sdk-go/nexus"
	"github.com/stretchr/testify/suite"
	"go.opentelemetry.io/otel/log"
	sdklog "go.opentelemetry.io/otel/sdk/log"
	sdktrace "go.opentelemetry.io/otel/sdk/trace"
	nexuspb "go.temporal.io/api/nexus/v1"
	"go.temporal.io/api/operatorservice/v1"

	"go.temporal.io/sdk/client"
	temporalotel "go.temporal.io/sdk/contrib/opentelemetry-v2"
	"go.temporal.io/sdk/interceptor/tracing"
	ilog "go.temporal.io/sdk/internal/log"
	temporalnexus "go.temporal.io/sdk/temporalnexus"
	"go.temporal.io/sdk/testsuite"
	"go.temporal.io/sdk/worker"
	"go.temporal.io/sdk/workflow"
)

const (
	nexusLoggerEndpointName  = "opentelemetry-v2-logger-endpoint"
	nexusLoggerServiceName   = "opentelemetry-v2-logger-service"
	nexusLoggerOperationName = "loggingOperation"
	nexusLoggerTaskQueue     = "opentelemetry-v2-logger"
)

type loggerTestSuite struct{ otelTestSuite }

func TestLoggerTestSuite(t *testing.T) { suite.Run(t, new(loggerTestSuite)) }

func (s *loggerTestSuite) requireLogSpan(
	logger *ilog.MemoryLogger,
	spans []sdktrace.ReadOnlySpan,
	message string,
	spanName string,
) string {
	s.T().Helper()
	for _, line := range logger.Lines() {
		if strings.Contains(line, message) {
			span := s.requireSpanNamed(spans, spanName)
			s.Require().Contains(line, span.SpanContext().TraceID().String())
			s.Require().Contains(line, span.SpanContext().SpanID().String())
			return line
		}
	}
	s.Require().FailNow("log entry not captured", "no entry with message %q", message)
	return ""
}

var nexusLoggerOp = nexus.NewSyncOperation(
	nexusLoggerOperationName,
	func(ctx context.Context, _ nexus.NoValue, _ nexus.StartOperationOptions) (nexus.NoValue, error) {
		temporalnexus.GetLogger(ctx).Info("logging nexus handler")
		return nil, nil
	},
)

func nexusLoggerWorkflow(ctx workflow.Context) error {
	nexusClient := workflow.NewNexusClient(nexusLoggerEndpointName, nexusLoggerServiceName)
	return nexusClient.ExecuteOperation(ctx, nexusLoggerOp, nil, workflow.NexusOperationOptions{
		ScheduleToCloseTimeout: 10 * time.Second,
	}).Get(ctx, nil)
}

func (s *loggerTestSuite) TestNexusHandlerLoggerTraceFields() {
	recorder := s.newSpanRecorder()
	logger := ilog.NewMemoryLogger()

	plugin, err := temporalotel.NewPlugin(temporalotel.PluginOptions{
		TracerOptions: tracing.TracerOptions{AddTemporalSpans: true},
	})
	s.Require().NoError(err)
	c := s.newDevServerClient(client.Options{
		Plugins: []client.Plugin{plugin},
		Logger:  logger,
	}, testsuite.DevServerOptions{})

	_, err = c.OperatorService().CreateNexusEndpoint(context.Background(), &operatorservice.CreateNexusEndpointRequest{
		Spec: &nexuspb.EndpointSpec{
			Name: nexusLoggerEndpointName,
			Target: &nexuspb.EndpointTarget{
				Variant: &nexuspb.EndpointTarget_Worker_{
					Worker: &nexuspb.EndpointTarget_Worker{
						Namespace: "default",
						TaskQueue: nexusLoggerTaskQueue,
					},
				},
			},
		},
	})
	s.Require().NoError(err)

	w := worker.New(c, nexusLoggerTaskQueue, worker.Options{})
	w.RegisterWorkflow(nexusLoggerWorkflow)
	service := nexus.NewService(nexusLoggerServiceName)
	s.Require().NoError(service.Register(nexusLoggerOp))
	w.RegisterNexusService(service)
	s.Require().NoError(w.Start())

	run, err := c.ExecuteWorkflow(context.Background(), client.StartWorkflowOptions{
		ID:        "otel-nexus-logger",
		TaskQueue: nexusLoggerTaskQueue,
	}, nexusLoggerWorkflow)
	s.Require().NoError(err)
	s.Require().NoError(run.Get(context.Background(), nil))
	w.Stop()

	s.requireLogSpan(logger, recorder.Ended(), "logging nexus handler",
		"RunStartNexusOperationHandler:"+nexusLoggerServiceName+"/"+nexusLoggerOperationName)
}

type logRecorder struct {
	mu      sync.Mutex
	records []sdklog.Record
}

func (r *logRecorder) Enabled(context.Context, sdklog.EnabledParameters) bool { return true }

func (r *logRecorder) OnEmit(_ context.Context, record *sdklog.Record) error {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.records = append(r.records, record.Clone())
	return nil
}

func (r *logRecorder) Shutdown(context.Context) error   { return nil }
func (r *logRecorder) ForceFlush(context.Context) error { return nil }

func (r *logRecorder) withBody(body string) []sdklog.Record {
	r.mu.Lock()
	defer r.mu.Unlock()
	return slices.DeleteFunc(slices.Clone(r.records), func(record sdklog.Record) bool {
		return record.Body().AsString() != body
	})
}

func replayLoggerWorkflow(ctx workflow.Context) error {
	workflow.GetLogger(ctx).Info("before signal")
	workflow.GetSignalChannel(ctx, "proceed").Receive(ctx, nil)
	workflow.GetLogger(ctx).Info("after signal")
	return nil
}

func (s *loggerTestSuite) TestPluginLoggerSkipsReplayAndAddsTraceContext() {
	spanRecorder := s.newSpanRecorder()
	logRecorder := &logRecorder{}
	provider := sdklog.NewLoggerProvider(sdklog.WithProcessor(logRecorder))
	s.T().Cleanup(func() { s.Require().NoError(provider.Shutdown(context.Background())) })

	plugin, err := temporalotel.NewPlugin(temporalotel.PluginOptions{
		TracerOptions: tracing.TracerOptions{AddTemporalSpans: true},
		LoggerOptions: &temporalotel.LoggerOptions{Logger: provider.Logger("test")},
	})
	s.Require().NoError(err)
	c := s.newDevServerClient(client.Options{Plugins: []client.Plugin{plugin}}, testsuite.DevServerOptions{})

	taskQueue := "opentelemetry-v2-replay-logger"
	w := worker.New(c, taskQueue, worker.Options{})
	w.RegisterWorkflow(replayLoggerWorkflow)
	s.Require().NoError(w.Start())
	defer w.Stop()

	ctx := context.Background()
	run, err := c.ExecuteWorkflow(ctx, client.StartWorkflowOptions{
		ID:        "otel-replay-logger",
		TaskQueue: taskQueue,
	}, replayLoggerWorkflow)
	s.Require().NoError(err)

	// The suite disables the sticky cache, so the task that handles the signal
	// replays the workflow from the start and runs the first log call again.
	s.Require().Eventually(func() bool {
		return len(logRecorder.withBody("before signal")) > 0
	}, 10*time.Second, 50*time.Millisecond)
	s.Require().NoError(c.SignalWorkflow(ctx, run.GetID(), run.GetRunID(), "proceed", nil))
	s.Require().NoError(run.Get(ctx, nil))

	s.Require().Len(logRecorder.withBody("before signal"), 1)
	s.Require().Len(logRecorder.withBody("after signal"), 1)

	record := logRecorder.withBody("before signal")[0]
	s.Require().Equal(log.SeverityInfo, record.Severity())
	span := s.requireSpanNamed(spanRecorder.Ended(), "RunWorkflow:replayLoggerWorkflow")
	s.Require().Equal(span.SpanContext().TraceID(), record.TraceID())
	s.Require().Equal(span.SpanContext().SpanID(), record.SpanID())
}
