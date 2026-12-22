package opentelemetry

import (
	"context"

	otellog "go.opentelemetry.io/otel/log"
	"go.opentelemetry.io/otel/metric"
	"go.opentelemetry.io/otel/propagation"
	"go.temporal.io/sdk/client"
	"go.temporal.io/sdk/interceptor"
	"go.temporal.io/sdk/interceptor/tracing"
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

	// TextMapPropagator serializes spans and baggage across Temporal
	// boundaries. It defaults to DefaultTextMapPropagator, not the OpenTelemetry
	// global. Leave out a baggage propagator to keep baggage from crossing them.
	// Implementations must be thread-safe.
	TextMapPropagator propagation.TextMapPropagator

	// Meter, when set, replaces the client's metrics handler with one that
	// records SDK metrics on this meter. Attach attributes common to all
	// metrics through the meter's resource or instrumentation scope.
	Meter metric.Meter

	// Logger, when set, replaces the client's logger with one that emits
	// OpenTelemetry log records to this logger. Workflow log records are not
	// emitted during replay, and records logged within a span carry its trace
	// and span IDs.
	Logger otellog.Logger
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

	if options.Meter != nil || options.Logger != nil {
		simpleOptions.ConfigureClient = func(ctx context.Context, opts client.PluginConfigureClientOptions) error {
			if options.Meter != nil {
				opts.ClientOptions.MetricsHandler = metricsHandler{Meter: options.Meter}
			}
			if options.Logger != nil {
				opts.ClientOptions.Logger = &temporalLogger{logger: options.Logger}
			}
			return nil
		}
	}

	return temporal.NewSimplePlugin(simpleOptions)
}
