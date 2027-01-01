# OpenTelemetry v2 integration for the Temporal Go SDK

Package `go.temporal.io/sdk/contrib/opentelemetry-v2` provides OpenTelemetry
tracing and metrics for Temporal. Experimental: APIs may change between releases.

## Usage

```bash
go get go.temporal.io/sdk/contrib/opentelemetry-v2@latest
```

Create the providers, install them as the OpenTelemetry globals, and register
the plugin on the client (examples import this module as `temporalotel`):

```go
import (
	"context"

	"go.opentelemetry.io/otel"
	"go.opentelemetry.io/otel/exporters/stdout/stdouttrace"
	"go.opentelemetry.io/otel/log/global"
	sdklog "go.opentelemetry.io/otel/sdk/log"
	sdkmetric "go.opentelemetry.io/otel/sdk/metric"
	sdktrace "go.opentelemetry.io/otel/sdk/trace"
	"go.temporal.io/sdk/client"
	temporalotel "go.temporal.io/sdk/contrib/opentelemetry-v2"
	"go.temporal.io/sdk/worker"
)

ctx := context.Background()
exporter, err := stdouttrace.New(stdouttrace.WithPrettyPrint())
if err != nil {
	return err
}

// Create a replay-safe tracer provider and set it as the OpenTelemetry global
provider := temporalotel.NewReplaySafeTracerProvider(sdktrace.WithBatcher(exporter))
otel.SetTracerProvider(provider)
defer provider.Shutdown(ctx)

// Workflow metrics and logs from Meter and Logger read these globals. Without
// them, they go to the no-op providers.
meterProvider := sdkmetric.NewMeterProvider( /* readers and exporters */ )
otel.SetMeterProvider(meterProvider)
defer meterProvider.Shutdown(ctx)
loggerProvider := sdklog.NewLoggerProvider( /* processors and exporters */ )
global.SetLoggerProvider(loggerProvider)
defer loggerProvider.Shutdown(ctx)

// Register the plugin on the client
plugin, err := temporalotel.NewPlugin(temporalotel.PluginOptions{})
if err != nil {
	return err
}
c, err := client.Dial(client.Options{Plugins: []client.Plugin{plugin}})
if err != nil {
	return err
}

// Workers created from this client automatically get the plugin
w := worker.New(c, "my-task-queue", worker.Options{})
```

## Temporal spans

By default the plugin creates no spans of its own. It propagates trace context
through Temporal headers, so spans your own code creates stay connected across
clients, workflows, activities, and Nexus operations.

Set `PluginOptions.TracerOptions.AddTemporalSpans` to also emit a span per
Temporal operation, such as `StartWorkflow`, `RunWorkflow`, `RunActivity`, and
`ContinueAsNew`.

## User spans in workflow code

Construct a tracer with `Tracer` and pass the `workflow.Context` to `Start`:

```go
func MyWorkflow(ctx workflow.Context) error {
	tracer := temporalotel.Tracer("my-workflows")
	sctx, span := tracer.Start(ctx, "my-span")
	defer span.End()
	return workflow.ExecuteActivity(sctx, MyActivity).Get(sctx, nil)
}
```

In client and activity code, use `otel.Tracer(...)` directly.

## Stable span IDs and accurate timing

`NewReplaySafeTracerProvider` keeps sequenced workflow span IDs stable and their
start times accurate across retries and replays.

## Temporal metrics

Set `PluginOptions.Meter` to have the plugin record the SDK's metrics on that
meter. Attach attributes shared by all metrics through the meter provider's
resource or the meter's instrumentation scope.

```go
plugin, err := temporalotel.NewPlugin(temporalotel.PluginOptions{
	Meter: otel.Meter("temporal-sdk-go"),
})
```

## User metrics in workflow code

`Meter` works like `Tracer`: its instruments take the `workflow.Context`, attach
the current span, and drop measurements while the workflow is replaying.
Read-only code, such as query handlers, is never replayed, so it always records.
`Meter` resolves from the global meter provider.

```go
func MyWorkflow(ctx workflow.Context) error {
	counter, err := temporalotel.Meter("my-workflows").Int64Counter("orders")
	if err != nil {
		return err
	}
	counter.Add(ctx, 1)
	return nil
}
```

`Meter` offers synchronous instruments only. Observable instrument callbacks run
outside workflow code, so create them with `otel.Meter(...)`. In client and
activity code, use `otel.Meter(...)` directly.

## Temporal logs

Set `PluginOptions.Logger` to have the plugin replace the client's logger with
one that emits OpenTelemetry log records. Logs from `workflow.GetLogger` are not
emitted again during replay. Records logged within a span carry its trace and
span IDs.

```go
plugin, err := temporalotel.NewPlugin(temporalotel.PluginOptions{
	Logger: global.Logger("temporal-sdk-go"),
})
```

## User logs in workflow code

`Logger` works like `Tracer`: `Emit` takes the `workflow.Context`, attaches the
current span, and drops records while the workflow is replaying, except in
read-only code. `Logger` resolves from the global logger provider.

```go
func MyWorkflow(ctx workflow.Context) error {
	var record log.Record
	record.SetBody(attribute.StringValue("order received"))
	temporalotel.Logger("my-workflows").Emit(ctx, record)
	return nil
}
```

In client and activity code, use the global logger provider directly.

## Tests

Unit tests live in this module. Server-backed integration tests live in the
separate `test/` module and start their own Temporal dev servers. Run them through
the repository build tool:

```sh
cd internal/cmd/build
go run . unit-test
go run . integration-test -dev-server
```

The unit-test command excludes integration test modules. The integration-test
command runs all integration test modules by default. Use `-module` to run only
this module:

```sh
go run . integration-test -module contrib/opentelemetry-v2/test
```
