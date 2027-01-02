package opentelemetry_test

import (
	"context"
	"testing"

	"github.com/stretchr/testify/require"
	"go.opentelemetry.io/contrib/propagators/b3"
	"go.opentelemetry.io/otel/baggage"
	"go.opentelemetry.io/otel/propagation"
	sdktrace "go.opentelemetry.io/otel/sdk/trace"
	"go.opentelemetry.io/otel/sdk/trace/tracetest"
	"go.opentelemetry.io/otel/trace"

	"go.temporal.io/sdk/contrib/opentelemetry"
	"go.temporal.io/sdk/interceptor"
)

func TestPropagatorRoundTrip(t *testing.T) {
	for _, tt := range []struct {
		name           string
		propagator     propagation.TextMapPropagator
		header         string
		disableBaggage bool
	}{
		{"B3Single", b3.New(), "b3", false},
		{"B3Multi", b3.New(b3.WithInjectEncoding(b3.B3MultipleHeader)), "x-b3-traceid", true},
	} {
		t.Run(tt.name, func(t *testing.T) {
			recorder := tracetest.NewSpanRecorder()
			provider := sdktrace.NewTracerProvider(sdktrace.WithSampler(sdktrace.AlwaysSample()), sdktrace.WithSpanProcessor(recorder))
			t.Cleanup(func() { require.NoError(t, provider.Shutdown(context.Background())) })
			tracer, err := opentelemetry.NewTracer(opentelemetry.TracerOptions{
				Tracer:            provider.Tracer("test"),
				TextMapPropagator: propagation.NewCompositeTextMapPropagator(tt.propagator, propagation.Baggage{}),
				DisableBaggage:    tt.disableBaggage,
			})
			require.NoError(t, err)
			member, err := baggage.NewMember("key", "value")
			require.NoError(t, err)
			bag, err := baggage.New(member)
			require.NoError(t, err)
			ctx, parent := provider.Tracer("test").Start(baggage.ContextWithBaggage(context.Background(), bag), "parent")
			defer parent.End()
			parentContext := parent.SpanContext()
			require.True(t, parentContext.IsSampled())
			carrier, err := tracer.MarshalSpan(tracer.SpanFromContext(ctx))
			require.NoError(t, err)
			require.Contains(t, carrier, tt.header)
			if tt.disableBaggage {
				require.NotContains(t, carrier, "baggage")
				carrier["baggage"] = "key=value"
			}
			ref, err := tracer.UnmarshalSpan(carrier)
			require.NoError(t, err)
			require.NotNil(t, ref)
			// Use a baggage-enabled child tracer to check extraction independently.
			childTracer, err := opentelemetry.NewTracer(opentelemetry.TracerOptions{Tracer: provider.Tracer("test")})
			require.NoError(t, err)
			child, err := childTracer.StartSpan(&interceptor.TracerStartSpanOptions{Parent: ref})
			require.NoError(t, err)
			childCtx := childTracer.ContextWithSpan(context.Background(), child)
			if tt.disableBaggage {
				require.Empty(t, baggage.FromContext(childCtx).Member("key").Value())
			} else {
				require.Equal(t, "value", baggage.FromContext(childCtx).Member("key").Value())
			}
			child.Finish(&interceptor.TracerFinishSpanOptions{})
			spans := recorder.Ended()
			require.Len(t, spans, 1)
			require.Equal(t, parentContext.TraceID(), spans[0].Parent().TraceID())
			require.Equal(t, parentContext.SpanID(), spans[0].Parent().SpanID())
			require.Equal(t, trace.FlagsSampled, spans[0].Parent().TraceFlags()&trace.FlagsSampled)
		})
	}
}

func TestUnmarshalSpanDefaultMissingAndMalformed(t *testing.T) {
	tracer, err := opentelemetry.NewTracer(opentelemetry.TracerOptions{})
	require.NoError(t, err)
	for _, headers := range []map[string]string{nil, {}, {"baggage": "key=value"}} {
		ref, err := tracer.UnmarshalSpan(headers)
		require.NoError(t, err)
		require.Nil(t, ref)
	}
	for _, value := range []string{"", "invalid"} {
		ref, err := tracer.UnmarshalSpan(map[string]string{"traceparent": value})
		require.Nil(t, ref)
		require.EqualError(t, err, "failed extracting OpenTelemetry span from map")
	}
}
