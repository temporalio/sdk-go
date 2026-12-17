package opentelemetry

import (
	"context"
	"fmt"
	"slices"
	"time"

	"go.opentelemetry.io/otel/attribute"
	otellog "go.opentelemetry.io/otel/log"
	"go.opentelemetry.io/otel/log/global"
	"go.opentelemetry.io/otel/trace"

	"go.temporal.io/sdk/log"
)

// LoggerOptions configure the Temporal logger that [PluginOptions.LoggerOptions] installs.
//
// NOTE: Experimental
type LoggerOptions struct {
	// Logger receives the log records. If not set, one is obtained from the
	// global logger provider using the name "temporal-sdk-go".
	Logger otellog.Logger
}

var (
	_ log.Logger     = (*temporalLogger)(nil)
	_ log.WithLogger = (*temporalLogger)(nil)
)

// temporalLogger is a Temporal log.Logger that emits OpenTelemetry log records.
// The SDK wraps workflow loggers in a replay-aware logger, so records are not
// emitted again during replay.
type temporalLogger struct {
	logger  otellog.Logger
	keyvals []any
}

func newTemporalLogger(options LoggerOptions) *temporalLogger {
	if options.Logger == nil {
		options.Logger = global.GetLoggerProvider().Logger("temporal-sdk-go")
	}
	return &temporalLogger{logger: options.Logger}
}

func (l *temporalLogger) Debug(msg string, keyvals ...any) {
	l.emit(otellog.SeverityDebug, msg, keyvals)
}

func (l *temporalLogger) Info(msg string, keyvals ...any) {
	l.emit(otellog.SeverityInfo, msg, keyvals)
}

func (l *temporalLogger) Warn(msg string, keyvals ...any) {
	l.emit(otellog.SeverityWarn, msg, keyvals)
}

func (l *temporalLogger) Error(msg string, keyvals ...any) {
	l.emit(otellog.SeverityError, msg, keyvals)
}

func (l *temporalLogger) With(keyvals ...any) log.Logger {
	return &temporalLogger{
		logger:  l.logger,
		keyvals: append(slices.Clip(l.keyvals), keyvals...),
	}
}

func (l *temporalLogger) emit(severity otellog.Severity, msg string, keyvals []any) {
	var record otellog.Record
	record.SetTimestamp(time.Now())
	record.SetSeverity(severity)
	record.SetSeverityText(severity.String())
	record.SetBody(attribute.StringValue(msg))

	var traceID trace.TraceID
	var spanID trace.SpanID
	all := append(slices.Clip(l.keyvals), keyvals...)
	for i := 0; i < len(all); i += 2 {
		if i+1 == len(all) {
			// Same key slog uses for a value without a key.
			record.AddAttributes(attributeFromAny("!BADKEY", all[i]))
			break
		}
		key := fmt.Sprint(all[i])
		value := all[i+1]

		// The tracing interceptor adds these keyvals in GetLogger. They become the
		// record's trace context instead of plain attributes.
		if id, ok := value.(trace.TraceID); ok && key == "TraceID" {
			traceID = id
			continue
		}
		if id, ok := value.(trace.SpanID); ok && key == "SpanID" {
			spanID = id
			continue
		}
		record.AddAttributes(attributeFromAny(key, value))
	}

	ctx := context.Background()
	if traceID.IsValid() && spanID.IsValid() {
		ctx = trace.ContextWithSpanContext(ctx, trace.NewSpanContext(trace.SpanContextConfig{
			TraceID: traceID,
			SpanID:  spanID,
		}))
	}
	l.logger.Emit(ctx, record)
}

func attributeFromAny(key string, value any) attribute.KeyValue {
	switch v := value.(type) {
	case string:
		return attribute.String(key, v)
	case bool:
		return attribute.Bool(key, v)
	case int:
		return attribute.Int(key, v)
	case int32:
		return attribute.Int64(key, int64(v))
	case int64:
		return attribute.Int64(key, v)
	case float64:
		return attribute.Float64(key, v)
	case []byte:
		return attribute.ByteSlice(key, v)
	default:
		return attribute.String(key, fmt.Sprint(v))
	}
}
