package opentelemetry

import (
	"context"
	"time"

	"go.opentelemetry.io/otel"
	"go.opentelemetry.io/otel/attribute"
	"go.opentelemetry.io/otel/metric"

	"go.temporal.io/sdk/client"
	"go.temporal.io/sdk/internal/common/metrics"
)

var _ metrics.Handler = metricsHandler{}

// metricsHandler records the SDK's metrics on an OpenTelemetry meter.
// Instrument errors go to otel.Handle.
type metricsHandler struct {
	metric.Meter
	attrs attribute.Set
}

func (m metricsHandler) WithTags(tags map[string]string) client.MetricsHandler {
	attrs := m.attrs.ToSlice()
	for k, v := range tags {
		attrs = append(attrs, attribute.String(k, v))
	}
	return metricsHandler{Meter: m.Meter, attrs: attribute.NewSet(attrs...)}
}

// Counter uses a monotonic counter because the SDK documents its counters as
// ever-increasing.
func (m metricsHandler) Counter(name string) client.MetricsCounter {
	c, err := m.Int64Counter(name)
	if err != nil {
		otel.Handle(err)
		return client.MetricsNopHandler.Counter(name)
	}
	return metrics.CounterFunc(func(d int64) {
		c.Add(context.Background(), d, metric.WithAttributeSet(m.attrs))
	})
}

func (m metricsHandler) Gauge(name string) client.MetricsGauge {
	g, err := m.Float64Gauge(name)
	if err != nil {
		otel.Handle(err)
		return client.MetricsNopHandler.Gauge(name)
	}
	return metrics.GaugeFunc(func(f float64) {
		g.Record(context.Background(), f, metric.WithAttributeSet(m.attrs))
	})
}

func (m metricsHandler) Timer(name string) client.MetricsTimer {
	h, err := m.Float64Histogram(name, metric.WithUnit("s"))
	if err != nil {
		otel.Handle(err)
		return client.MetricsNopHandler.Timer(name)
	}
	return metrics.TimerFunc(func(t time.Duration) {
		h.Record(context.Background(), t.Seconds(), metric.WithAttributeSet(m.attrs))
	})
}
