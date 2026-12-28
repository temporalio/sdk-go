package tally_test

import (
	"context"
	"os"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/stretchr/testify/require"
	"github.com/uber-go/tally/v4"
	"go.temporal.io/sdk/client"
	contribtally "go.temporal.io/sdk/contrib/tally"
	"go.temporal.io/sdk/testsuite"
	"go.temporal.io/sdk/worker"
	"go.temporal.io/sdk/workflow"
)

func TestTallyScopeAccess(t *testing.T) {
	r := require.New(t)
	scope := tally.NewTestScope("", nil)
	server, err := testsuite.StartDevServer(t.Context(), testsuite.DevServerOptions{
		ClientOptions: &client.Options{MetricsHandler: contribtally.NewMetricsHandler(scope)},
	})
	r.NoError(err)
	t.Cleanup(func() { _ = server.Stop() })
	c := server.Client()
	t.Cleanup(c.Close)

	if os.Getenv("WORKFLOW_CACHE_SIZE") == "0" {
		worker.SetStickyWorkflowCacheSize(0)
	}
	queue := uuid.NewString()
	w := worker.New(c, queue, worker.Options{WorkflowPanicPolicy: worker.FailWorkflow})
	tallyScopeAccessWorkflow := func(ctx workflow.Context) error {
		hist := contribtally.ScopeFromHandler(workflow.GetMetricsHandler(ctx)).Histogram("some_histogram", nil)
		// This records even during replay.
		hist.RecordDuration(5 * time.Second)
		return workflow.SetQueryHandler(ctx, "some-query", func() (string, error) { return "ok", nil })
	}
	w.RegisterWorkflow(tallyScopeAccessWorkflow)
	r.NoError(w.Start())
	t.Cleanup(w.Stop)

	ctx, cancel := context.WithTimeout(t.Context(), 30*time.Second)
	defer cancel()
	run, err := c.ExecuteWorkflow(ctx, client.StartWorkflowOptions{
		ID:                       "tally-scope-access-" + uuid.NewString(),
		TaskQueue:                queue,
		WorkflowExecutionTimeout: 15 * time.Second,
		WorkflowTaskTimeout:      time.Second,
		EnableEagerStart:         true,
	}, tallyScopeAccessWorkflow)
	r.NoError(err)
	r.NoError(run.Get(ctx, nil))

	assertHistDuration := func(name string, d time.Duration, expected int64) {
		t.Helper()
		for _, hist := range scope.Snapshot().Histograms() {
			if hist.Name() == name {
				r.Equal(expected, hist.Durations()[d])
				return
			}
		}
		t.Fatalf("histogram %q not found", name)
	}
	assertHistDuration("some_histogram", 5*time.Second, 1)

	// Query the workflow and confirm the histogram recorded another sample during replay.
	_, err = c.QueryWorkflow(ctx, run.GetID(), run.GetRunID(), "some-query")
	r.NoError(err)
	assertHistDuration("some_histogram", 5*time.Second, 2)
}
