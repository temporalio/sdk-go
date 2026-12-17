package opentelemetry

import (
	"context"

	"go.opentelemetry.io/otel/propagation"
	"go.temporal.io/sdk/client"
	"go.temporal.io/sdk/interceptor"
	"go.temporal.io/sdk/interceptor/tracing"
	"go.temporal.io/sdk/log"
	"go.temporal.io/sdk/temporal"
)

// PluginName is the name registered for the OpenTelemetry plugin.
const PluginName = "opentelemetry"

// PluginOptions are options for NewPlugin.
//
// NOTE: Experimental
type PluginOptions struct {
	// TracerOptions configure generic Temporal tracing behavior.
	TracerOptions tracing.TracerOptions

	// DisableBaggage disables baggage propagation.
	DisableBaggage bool

	// TextMapPropagator serializes spans. It defaults to
	// DefaultTextMapPropagator, not the OpenTelemetry global. Implementations
	// must be thread-safe.
	TextMapPropagator propagation.TextMapPropagator

	// MetricsHandlerOptions replaces the client's metrics handler when set.
	MetricsHandlerOptions *MetricsHandlerOptions

	// LoggerOptions replaces the client's logger with one that emits
	// OpenTelemetry log records when set. Workflow log records are not emitted
	// during replay, and records logged within a span carry its trace and span
	// IDs.
	LoggerOptions *LoggerOptions
}

// NewPlugin configures OpenTelemetry tracing for a client and workers.
//
// NewPlugin requires the global tracer provider to be created by [NewReplaySafeTracerProvider].
//
// NOTE: Experimental
func NewPlugin(options PluginOptions) (*temporal.SimplePlugin, error) {
	clientInterceptor, workerInterceptor := newTracingInterceptors(options)

	simpleOptions := temporal.SimplePluginOptions{
		Name:               PluginName,
		ClientInterceptors: []interceptor.ClientInterceptor{clientInterceptor},
		WorkerInterceptors: []interceptor.WorkerInterceptor{workerInterceptor},
	}

	if options.MetricsHandlerOptions != nil || options.LoggerOptions != nil {
		var handler client.MetricsHandler
		if options.MetricsHandlerOptions != nil {
			handler = NewMetricsHandler(*options.MetricsHandlerOptions)
		}
		var logger log.Logger
		if options.LoggerOptions != nil {
			logger = newTemporalLogger(*options.LoggerOptions)
		}
		simpleOptions.ConfigureClient = func(ctx context.Context, configureOptions client.PluginConfigureClientOptions) error {
			if handler != nil {
				configureOptions.ClientOptions.MetricsHandler = handler
			}
			if logger != nil {
				configureOptions.ClientOptions.Logger = logger
			}
			return nil
		}
	}

	return temporal.NewSimplePlugin(simpleOptions)
}
