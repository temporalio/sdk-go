package opentelemetry

import (
	"context"
	"testing"

	"github.com/stretchr/testify/suite"
	"go.opentelemetry.io/otel"
	sdkmetric "go.opentelemetry.io/otel/sdk/metric"
	"go.opentelemetry.io/otel/sdk/metric/metricdata"
	"go.opentelemetry.io/otel/trace"

	"go.temporal.io/sdk/workflow"
)

type meterTestSuite struct {
	otelTestSuite
}

func TestMeterTestSuite(t *testing.T) {
	suite.Run(t, new(meterTestSuite))
}

func workflowMeterWorkflow(ctx workflow.Context) error {
	spanCtx, span := Tracer("app").Start(ctx, "custom")
	defer span.End()

	meter := Meter("app")
	counter, err := meter.Int64Counter("orders")
	if err != nil {
		return err
	}
	counter.Add(spanCtx, 2)

	histogram, err := meter.Float64Histogram("latency")
	if err != nil {
		return err
	}
	histogram.Record(spanCtx, 1.5)
	return nil
}

func (s *meterTestSuite) TestWorkflowMeterRecords() {
	reader := sdkmetric.NewManualReader()
	provider := sdkmetric.NewMeterProvider(sdkmetric.WithReader(reader))
	previousProvider := otel.GetMeterProvider()
	otel.SetMeterProvider(provider)
	s.T().Cleanup(func() {
		otel.SetMeterProvider(previousProvider)
		s.Require().NoError(provider.Shutdown(context.Background()))
	})

	recorder, env := s.newTestWorkflowEnvironment()
	env.RegisterWorkflow(workflowMeterWorkflow)
	env.ExecuteWorkflow(workflowMeterWorkflow)
	s.Require().NoError(env.GetWorkflowError())

	var rm metricdata.ResourceMetrics
	s.Require().NoError(reader.Collect(context.Background(), &rm))
	metrics := map[string]metricdata.Aggregation{}
	for _, scope := range rm.ScopeMetrics {
		for _, m := range scope.Metrics {
			metrics[m.Name] = m.Data
		}
	}

	orders, ok := metrics["orders"].(metricdata.Sum[int64])
	s.Require().True(ok, "orders counter not recorded")
	s.Require().Len(orders.DataPoints, 1)
	s.Require().Equal(int64(2), orders.DataPoints[0].Value)

	latency, ok := metrics["latency"].(metricdata.Histogram[float64])
	s.Require().True(ok, "latency histogram not recorded")
	s.Require().Len(latency.DataPoints, 1)
	s.Require().Equal(uint64(1), latency.DataPoints[0].Count)

	// The default exemplar filter only keeps measurements made in sampled spans.
	span := s.requireSpanNamed(recorder.Ended(), "custom")
	s.Require().Len(orders.DataPoints[0].Exemplars, 1)
	s.Require().Equal(span.SpanContext().TraceID(), trace.TraceID(orders.DataPoints[0].Exemplars[0].TraceID))
}
