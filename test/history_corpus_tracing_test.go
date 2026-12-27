package test_test

import (
	"github.com/opentracing/opentracing-go"
	sdktrace "go.opentelemetry.io/otel/sdk/trace"
	"go.opentelemetry.io/otel/sdk/trace/tracetest"
	"go.temporal.io/sdk/contrib/opentelemetry"
	sdkopentracing "go.temporal.io/sdk/contrib/opentracing"
	"go.temporal.io/sdk/worker"
)

const historyCorpusOpenTelemetryFactory = "go.temporal.io/sdk/test:newOpenTelemetryHistoryReplayer"
const historyCorpusOpenTelemetryNoMessagesFactory = "go.temporal.io/sdk/test:newOpenTelemetryNoMessagesHistoryReplayer"
const historyCorpusOpenTelemetryNoBaggageFactory = "go.temporal.io/sdk/test:newOpenTelemetryNoBaggageHistoryReplayer"
const historyCorpusOpenTracingNoopFactory = "go.temporal.io/sdk/test:newOpenTracingNoopHistoryReplayer"

func init() {
	historyCorpusFactories[historyCorpusOpenTelemetryFactory] = newOpenTelemetryHistoryReplayer
	historyCorpusFactories[historyCorpusOpenTelemetryNoMessagesFactory] = newOpenTelemetryNoMessagesHistoryReplayer
	historyCorpusFactories[historyCorpusOpenTelemetryNoBaggageFactory] = newOpenTelemetryNoBaggageHistoryReplayer
	historyCorpusFactories[historyCorpusOpenTracingNoopFactory] = newOpenTracingNoopHistoryReplayer
}

func newOpenTelemetryHistoryReplayer() worker.WorkflowReplayer {
	return newConfiguredOpenTelemetryHistoryReplayer(opentelemetry.TracerOptions{})
}

func newOpenTelemetryNoMessagesHistoryReplayer() worker.WorkflowReplayer {
	return newConfiguredOpenTelemetryHistoryReplayer(opentelemetry.TracerOptions{
		DisableSignalTracing: true, DisableQueryTracing: true, DisableUpdateTracing: true,
	})
}

func newOpenTelemetryNoBaggageHistoryReplayer() worker.WorkflowReplayer {
	return newConfiguredOpenTelemetryHistoryReplayer(opentelemetry.TracerOptions{DisableBaggage: true})
}

func newConfiguredOpenTelemetryHistoryReplayer(options opentelemetry.TracerOptions) worker.WorkflowReplayer {
	options.Tracer = sdktrace.NewTracerProvider(
		sdktrace.WithSpanProcessor(tracetest.NewSpanRecorder())).Tracer("")
	tracing, err := opentelemetry.NewTracingInterceptor(options)
	if err != nil {
		panic(err)
	}
	return newHistoryCorpusTracingReplayer(tracing)
}

func newOpenTracingNoopHistoryReplayer() worker.WorkflowReplayer {
	tracing, err := sdkopentracing.NewInterceptor(sdkopentracing.TracerOptions{Tracer: opentracing.NoopTracer{}})
	if err != nil {
		panic(err)
	}
	return newHistoryCorpusTracingReplayer(tracing)
}
