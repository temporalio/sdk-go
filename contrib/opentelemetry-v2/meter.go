package opentelemetry

import (
	"context"

	"go.opentelemetry.io/otel"
	"go.opentelemetry.io/otel/metric"

	"go.temporal.io/sdk/workflow"
)

// WorkflowMeter creates OpenTelemetry instruments for workflow code.
// Measurements carry the workflow's current span, for exemplars. Measurements
// made while the workflow is replaying are dropped, because they were recorded
// when the code first ran. Read-only code, such as query handlers, is never
// replayed, so its measurements are always recorded.
//
// Observable instruments are not offered: their callbacks run on the metric
// reader, not in workflow code, so create them with an ordinary meter.
//
// NOTE: Experimental
type WorkflowMeter interface {
	Int64Counter(name string, options ...metric.Int64CounterOption) (WorkflowCounter[int64], error)
	Float64Counter(name string, options ...metric.Float64CounterOption) (WorkflowCounter[float64], error)
	Int64UpDownCounter(name string, options ...metric.Int64UpDownCounterOption) (WorkflowCounter[int64], error)
	Float64UpDownCounter(name string, options ...metric.Float64UpDownCounterOption) (WorkflowCounter[float64], error)
	Int64Histogram(name string, options ...metric.Int64HistogramOption) (WorkflowRecorder[int64], error)
	Float64Histogram(name string, options ...metric.Float64HistogramOption) (WorkflowRecorder[float64], error)
	Int64Gauge(name string, options ...metric.Int64GaugeOption) (WorkflowRecorder[int64], error)
	Float64Gauge(name string, options ...metric.Float64GaugeOption) (WorkflowRecorder[float64], error)
}

// WorkflowCounter adds to a counter or up-down counter from workflow code.
//
// NOTE: Experimental
type WorkflowCounter[N int64 | float64] interface {
	Add(ctx workflow.Context, incr N, options ...metric.AddOption)
}

// WorkflowRecorder records histogram or gauge values from workflow code.
//
// NOTE: Experimental
type WorkflowRecorder[N int64 | float64] interface {
	Record(ctx workflow.Context, value N, options ...metric.RecordOption)
}

type workflowMeter struct {
	meter         metric.Meter
	contextBridge *contextBridge
}

// Meter returns a WorkflowMeter for the given instrumentation name, like
// otel.Meter. The meter resolves from the global meter provider when this is
// called.
//
// NOTE: Experimental
func Meter(name string) WorkflowMeter {
	return &workflowMeter{
		meter:         otel.GetMeterProvider().Meter(name),
		contextBridge: &contextBridge{options: newOptions(PluginOptions{})},
	}
}

type workflowCounter[N int64 | float64] struct {
	add           func(context.Context, N, ...metric.AddOption)
	contextBridge *contextBridge
}

func (c *workflowCounter[N]) Add(ctx workflow.Context, incr N, options ...metric.AddOption) {
	if shouldSuppress(ctx) {
		return
	}
	c.add(c.contextBridge.fromWorkflow(ctx), incr, options...)
}

type workflowRecorder[N int64 | float64] struct {
	record        func(context.Context, N, ...metric.RecordOption)
	contextBridge *contextBridge
}

func (r *workflowRecorder[N]) Record(ctx workflow.Context, value N, options ...metric.RecordOption) {
	if shouldSuppress(ctx) {
		return
	}
	r.record(r.contextBridge.fromWorkflow(ctx), value, options...)
}

func (m *workflowMeter) Int64Counter(name string, options ...metric.Int64CounterOption) (WorkflowCounter[int64], error) {
	instrument, err := m.meter.Int64Counter(name, options...)
	if err != nil {
		return nil, err
	}
	return &workflowCounter[int64]{add: instrument.Add, contextBridge: m.contextBridge}, nil
}

func (m *workflowMeter) Float64Counter(name string, options ...metric.Float64CounterOption) (WorkflowCounter[float64], error) {
	instrument, err := m.meter.Float64Counter(name, options...)
	if err != nil {
		return nil, err
	}
	return &workflowCounter[float64]{add: instrument.Add, contextBridge: m.contextBridge}, nil
}

func (m *workflowMeter) Int64UpDownCounter(name string, options ...metric.Int64UpDownCounterOption) (WorkflowCounter[int64], error) {
	instrument, err := m.meter.Int64UpDownCounter(name, options...)
	if err != nil {
		return nil, err
	}
	return &workflowCounter[int64]{add: instrument.Add, contextBridge: m.contextBridge}, nil
}

func (m *workflowMeter) Float64UpDownCounter(name string, options ...metric.Float64UpDownCounterOption) (WorkflowCounter[float64], error) {
	instrument, err := m.meter.Float64UpDownCounter(name, options...)
	if err != nil {
		return nil, err
	}
	return &workflowCounter[float64]{add: instrument.Add, contextBridge: m.contextBridge}, nil
}

func (m *workflowMeter) Int64Histogram(name string, options ...metric.Int64HistogramOption) (WorkflowRecorder[int64], error) {
	instrument, err := m.meter.Int64Histogram(name, options...)
	if err != nil {
		return nil, err
	}
	return &workflowRecorder[int64]{record: instrument.Record, contextBridge: m.contextBridge}, nil
}

func (m *workflowMeter) Float64Histogram(name string, options ...metric.Float64HistogramOption) (WorkflowRecorder[float64], error) {
	instrument, err := m.meter.Float64Histogram(name, options...)
	if err != nil {
		return nil, err
	}
	return &workflowRecorder[float64]{record: instrument.Record, contextBridge: m.contextBridge}, nil
}

func (m *workflowMeter) Int64Gauge(name string, options ...metric.Int64GaugeOption) (WorkflowRecorder[int64], error) {
	instrument, err := m.meter.Int64Gauge(name, options...)
	if err != nil {
		return nil, err
	}
	return &workflowRecorder[int64]{record: instrument.Record, contextBridge: m.contextBridge}, nil
}

func (m *workflowMeter) Float64Gauge(name string, options ...metric.Float64GaugeOption) (WorkflowRecorder[float64], error) {
	instrument, err := m.meter.Float64Gauge(name, options...)
	if err != nil {
		return nil, err
	}
	return &workflowRecorder[float64]{record: instrument.Record, contextBridge: m.contextBridge}, nil
}
