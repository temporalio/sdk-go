package opentelemetry

import (
	"context"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/stretchr/testify/suite"
	"go.opentelemetry.io/otel/attribute"
	otellog "go.opentelemetry.io/otel/log"
	"go.opentelemetry.io/otel/log/global"
	sdklog "go.opentelemetry.io/otel/sdk/log"
	sdkmetric "go.opentelemetry.io/otel/sdk/metric"
	sdktrace "go.opentelemetry.io/otel/sdk/trace"
	"go.opentelemetry.io/otel/trace"

	sdkactivity "go.temporal.io/sdk/activity"
	"go.temporal.io/sdk/client"
	ilog "go.temporal.io/sdk/internal/log"
	"go.temporal.io/sdk/workflow"
)

type loggerTestSuite struct {
	otelTestSuite
}

func TestLoggerTestSuite(t *testing.T) {
	suite.Run(t, new(loggerTestSuite))
}

func (s *loggerTestSuite) TestGetLoggerAddsValidSpan() {
	logger := ilog.NewMemoryLogger()
	spanContext := trace.NewSpanContext(trace.SpanContextConfig{
		TraceID: trace.TraceID{1},
		SpanID:  trace.SpanID{2},
	})
	span := &tracerSpan{Span: trace.SpanFromContext(trace.ContextWithSpanContext(context.Background(), spanContext))}

	(&interceptorTracerBase{}).GetLogger(logger, span).Info("message")
	line := logger.Lines()[0]

	s.Require().Contains(line, "TraceID "+spanContext.TraceID().String())
	s.Require().Contains(line, "SpanID "+spanContext.SpanID().String())
}

func (s *loggerTestSuite) TestGetLoggerSkipsInvalidSpan() {
	logger := ilog.NewMemoryLogger()
	span := &tracerSpan{}

	(&interceptorTracerBase{}).GetLogger(logger, span).Info("message")
	line := logger.Lines()[0]

	s.Require().NotContains(line, "TraceID")
	s.Require().NotContains(line, "SpanID")
}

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

func loggerActivity(ctx context.Context) error {
	sdkactivity.GetLogger(ctx).Info("logging activity")
	return nil
}

func loggerWorkflow(ctx workflow.Context) error {
	workflow.GetLogger(ctx).Info("logging workflow")
	actx := workflow.WithActivityOptions(ctx, workflow.ActivityOptions{StartToCloseTimeout: 10 * time.Second})
	return workflow.ExecuteActivity(actx, loggerActivity).Get(actx, nil)
}

func customSpanLoggerWorkflow(ctx workflow.Context) error {
	spanCtx, span := Tracer("app").Start(ctx, "custom")
	defer span.End()

	workflow.GetLogger(spanCtx).Info("logging in custom span")
	return nil
}

func (s *loggerTestSuite) runWorkflow(
	workflowFn any,
	activities ...any,
) ([]sdktrace.ReadOnlySpan, *ilog.MemoryLogger) {
	s.T().Helper()
	logger := ilog.NewMemoryLogger()
	recorder, env := s.newTestWorkflowEnvironment(logger)
	env.RegisterWorkflow(workflowFn)
	for _, activity := range activities {
		env.RegisterActivity(activity)
	}
	env.ExecuteWorkflow(workflowFn)
	s.Require().NoError(env.GetWorkflowError())
	return recorder.Ended(), logger
}

func (s *loggerTestSuite) TestGetLoggerTraceFields() {
	s.Run("workflow and activity", func() {
		spans, logger := s.runWorkflow(loggerWorkflow, loggerActivity)
		s.requireLogSpan(logger, spans, "logging workflow", "RunWorkflow:loggerWorkflow")
		s.requireLogSpan(logger, spans, "logging activity", "RunActivity:loggerActivity")
	})

	s.Run("custom span", func() {
		spans, logger := s.runWorkflow(customSpanLoggerWorkflow)
		line := s.requireLogSpan(logger, spans, "logging in custom span", "custom")
		sdkSpan := s.requireSpanNamed(spans, "RunWorkflow:customSpanLoggerWorkflow")
		s.Require().NotContains(line, sdkSpan.SpanContext().SpanID().String())
	})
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

func (r *logRecorder) Records() []sdklog.Record {
	r.mu.Lock()
	defer r.mu.Unlock()
	return append([]sdklog.Record(nil), r.records...)
}

func (s *loggerTestSuite) newOTelLogger() (*temporalLogger, *logRecorder) {
	s.T().Helper()
	recorder := &logRecorder{}
	provider := sdklog.NewLoggerProvider(sdklog.WithProcessor(recorder))
	s.T().Cleanup(func() { s.Require().NoError(provider.Shutdown(context.Background())) })
	return &temporalLogger{logger: provider.Logger("test")}, recorder
}

func recordAttributes(record sdklog.Record) map[string]attribute.Value {
	attrs := map[string]attribute.Value{}
	record.WalkAttributes(func(kv attribute.KeyValue) bool {
		attrs[string(kv.Key)] = kv.Value
		return true
	})
	return attrs
}

func (s *loggerTestSuite) TestOTelLoggerEmitsRecords() {
	logger, recorder := s.newOTelLogger()

	logger.With("WorkflowID", "wf-1").Info("hello", "Attempt", 2, "Done", true)
	logger.Debug("debug")
	logger.Warn("warn")
	logger.Error("error")
	logger.Info("odd", "lonely")

	records := recorder.Records()
	s.Require().Len(records, 5)

	s.Require().Equal("hello", records[0].Body().AsString())
	s.Require().Equal(otellog.SeverityInfo, records[0].Severity())
	s.Require().Equal("INFO", records[0].SeverityText())
	s.Require().Equal(map[string]attribute.Value{
		"WorkflowID": attribute.StringValue("wf-1"),
		"Attempt":    attribute.IntValue(2),
		"Done":       attribute.BoolValue(true),
	}, recordAttributes(records[0]))
	s.Require().False(records[0].TraceID().IsValid())

	s.Require().Equal(otellog.SeverityDebug, records[1].Severity())
	s.Require().Equal(otellog.SeverityWarn, records[2].Severity())
	s.Require().Equal(otellog.SeverityError, records[3].Severity())
	s.Require().Equal(map[string]attribute.Value{
		"!BADKEY": attribute.StringValue("lonely"),
	}, recordAttributes(records[4]))
}

func (s *loggerTestSuite) TestOTelLoggerUsesSpanFromGetLogger() {
	logger, recorder := s.newOTelLogger()
	spanContext := trace.NewSpanContext(trace.SpanContextConfig{
		TraceID: trace.TraceID{1},
		SpanID:  trace.SpanID{2},
	})
	span := &tracerSpan{Span: trace.SpanFromContext(trace.ContextWithSpanContext(context.Background(), spanContext))}

	(&interceptorTracerBase{}).GetLogger(logger, span).Info("in span")

	records := recorder.Records()
	s.Require().Len(records, 1)
	s.Require().Equal(spanContext.TraceID(), records[0].TraceID())
	s.Require().Equal(spanContext.SpanID(), records[0].SpanID())
	s.Require().Empty(recordAttributes(records[0]), "trace keyvals should not be duplicated as attributes")
}

func (s *loggerTestSuite) TestPluginReplacesClientLoggerAndMetricsHandler() {
	s.newSpanRecorder()
	logger, _ := s.newOTelLogger()
	meter := sdkmetric.NewMeterProvider().Meter("test")

	s.Run("logger only", func() {
		plugin, err := NewPlugin(PluginOptions{Logger: logger.logger})
		s.Require().NoError(err)
		options := client.Options{Logger: ilog.NewMemoryLogger()}
		s.Require().NoError(plugin.ConfigureClient(context.Background(), client.PluginConfigureClientOptions{ClientOptions: &options}))
		s.Require().IsType(&temporalLogger{}, options.Logger)
		s.Require().Nil(options.MetricsHandler)
	})

	s.Run("meter only", func() {
		plugin, err := NewPlugin(PluginOptions{Meter: meter})
		s.Require().NoError(err)
		previousLogger := ilog.NewMemoryLogger()
		options := client.Options{Logger: previousLogger}
		s.Require().NoError(plugin.ConfigureClient(context.Background(), client.PluginConfigureClientOptions{ClientOptions: &options}))
		s.Require().IsType(metricsHandler{}, options.MetricsHandler)
		s.Require().Same(previousLogger, options.Logger)
	})
}

func workflowLoggerWorkflow(ctx workflow.Context) error {
	spanCtx, span := Tracer("app").Start(ctx, "custom")
	defer span.End()

	var record otellog.Record
	record.SetBody(attribute.StringValue("from workflow"))
	Logger("app").Emit(spanCtx, record)
	return nil
}

func (s *loggerTestSuite) TestWorkflowLoggerAddsSpan() {
	recorder := &logRecorder{}
	provider := sdklog.NewLoggerProvider(sdklog.WithProcessor(recorder))
	previousProvider := global.GetLoggerProvider()
	global.SetLoggerProvider(provider)
	s.T().Cleanup(func() {
		global.SetLoggerProvider(previousProvider)
		s.Require().NoError(provider.Shutdown(context.Background()))
	})

	spans, _ := s.runWorkflow(workflowLoggerWorkflow)

	records := recorder.Records()
	s.Require().Len(records, 1)
	s.Require().Equal("from workflow", records[0].Body().AsString())
	span := s.requireSpanNamed(spans, "custom")
	s.Require().Equal(span.SpanContext().TraceID(), records[0].TraceID())
	s.Require().Equal(span.SpanContext().SpanID(), records[0].SpanID())
	s.Require().True(records[0].TraceFlags().IsSampled())
}
