package test_test

import (
	"context"
	"slices"
	"sync"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	enumspb "go.temporal.io/api/enums/v1"
	historypb "go.temporal.io/api/history/v1"
	"go.temporal.io/api/workflowservice/v1"
	"google.golang.org/grpc"

	"go.temporal.io/sdk/client"
	ilog "go.temporal.io/sdk/internal/log"
	"go.temporal.io/sdk/temporal"
	"go.temporal.io/sdk/worker"
	"go.temporal.io/sdk/workflow"
)

const priorityUpdateHandlingFlag = uint32(4) // internal.SDKPriorityUpdateHandling

// lateUpdateHandlerWorkflow yields in SetUpdateHandler only when
// SDKPriorityUpdateHandling is in use, so the flag decides whether the timer or
// the memo command comes first.
func lateUpdateHandlerWorkflow(ctx workflow.Context) error {
	if err := workflow.SetQueryHandler(ctx, "ping", func() (string, error) { return "pong", nil }); err != nil {
		return err
	}
	ready := false
	workflow.Go(ctx, func(ctx workflow.Context) {
		_ = workflow.Await(ctx, func() bool { return ready })
		workflow.NewTimer(ctx, time.Hour)
	})
	workflow.GetSignalChannel(ctx, "register").Receive(ctx, nil)
	ready = true
	if err := workflow.SetUpdateHandler(ctx, "late", func(workflow.Context) error { return nil }); err != nil {
		return err
	}
	if err := workflow.UpsertMemo(ctx, map[string]any{"registered": true}); err != nil {
		return err
	}
	workflow.GetSignalChannel(ctx, "continue").Receive(ctx, nil)
	workflow.GetSignalChannel(ctx, "finish").Receive(ctx, nil)
	return nil
}

type recordedCompletion struct {
	flags               []uint32
	resetHistoryEventID int64
}

type completionRecorder struct {
	mu          sync.Mutex
	completions []recordedCompletion
}

func (r *completionRecorder) intercept(ctx context.Context, method string, req, reply any, cc *grpc.ClientConn, invoker grpc.UnaryInvoker, opts ...grpc.CallOption) error {
	err := invoker(ctx, method, req, reply, cc, opts...)
	if req, ok := req.(*workflowservice.RespondWorkflowTaskCompletedRequest); ok && err == nil {
		r.mu.Lock()
		defer r.mu.Unlock()
		r.completions = append(r.completions, recordedCompletion{
			flags:               slices.Sorted(slices.Values(req.GetSdkMetadata().GetLangUsedFlags())),
			resetHistoryEventID: reply.(*workflowservice.RespondWorkflowTaskCompletedResponse).GetResetHistoryEventId(),
		})
	}
	return err
}

func (r *completionRecorder) all() []recordedCompletion {
	r.mu.Lock()
	defer r.mu.Unlock()
	return slices.Clone(r.completions)
}

// TestSDKFlagsSurviveDiscardedSpeculativeTasks verifies that flags sent on a
// completion the server discards still reach history, so that the workflow can be
// replayed after leaving the cache.
func TestSDKFlagsSurviveDiscardedSpeculativeTasks(t *testing.T) {
	for _, tc := range []struct {
		name       string
		discards   int
		firstTask  bool // discard the first workflow task, before any durable completion
		evict      bool
		query      bool
		startDelay time.Duration
	}{
		{name: "NoDiscard"},
		{name: "OneDiscard", discards: 1},
		{name: "ThreeDiscards", discards: 3},
		{name: "DiscardThenQuery", discards: 1, query: true},
		{name: "DiscardThenEviction", discards: 1, evict: true},
		{name: "FirstTaskDiscard", discards: 1, firstTask: true, startDelay: time.Hour},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
			defer cancel()
			clientBase := ConfigAndClientSuiteBase{}
			clientBase.initConfig()
			require.NoError(t, WaitForTCP(time.Minute, clientBase.config.ServiceAddr))
			worker.SetStickyWorkflowCacheSize(clientBase.config.maxWorkflowCacheSize)
			recorder := &completionRecorder{}
			c, err := clientBase.newDefaultClientContext(ctx, func(options *client.Options) {
				options.ConnectionOptions.DialOptions = append(options.ConnectionOptions.DialOptions,
					grpc.WithChainUnaryInterceptor(recorder.intercept))
			})
			require.NoError(t, err)
			defer c.Close()

			taskQueue := "speculative-sdk-flags-" + uuid.NewString()
			var w worker.Worker
			startWorker := func() {
				w = worker.New(c, taskQueue, worker.Options{WorkflowPanicPolicy: worker.FailWorkflow})
				w.RegisterWorkflow(lateUpdateHandlerWorkflow)
				require.NoError(t, w.Start())
			}
			restartWorker := func() {
				w.Stop()
				worker.PurgeStickyWorkflowCache()
				startWorker()
			}
			startWorker()
			defer func() { w.Stop() }()

			run, err := c.ExecuteWorkflow(ctx, client.StartWorkflowOptions{
				TaskQueue: taskQueue, StartDelay: tc.startDelay,
			}, lateUpdateHandlerWorkflow)
			require.NoError(t, err)
			defer func() { _ = c.TerminateWorkflow(context.Background(), run.GetID(), run.GetRunID(), "test done") }()

			history := func() *historypb.History {
				h := &historypb.History{}
				iter := c.GetWorkflowHistory(ctx, run.GetID(), run.GetRunID(), false, enumspb.HISTORY_EVENT_FILTER_TYPE_ALL_EVENT)
				for iter.HasNext() {
					event, err := iter.Next()
					require.NoError(t, err)
					h.Events = append(h.Events, event)
				}
				return h
			}
			// recordedFlags returns the flags of each durable workflow task completion.
			recordedFlags := func(h *historypb.History) (flags [][]uint32) {
				for _, event := range h.Events {
					if attrs := event.GetWorkflowTaskCompletedEventAttributes(); attrs != nil {
						flags = append(flags, slices.Sorted(slices.Values(attrs.GetSdkMetadata().GetLangUsedFlags())))
					}
				}
				return flags
			}
			waitCompletions := func(n int) {
				require.Eventually(t, func() bool { return len(recordedFlags(history())) >= n },
					10*time.Second, 20*time.Millisecond, "waiting for %d durable workflow task completions", n)
			}
			signal := func(name string) {
				require.NoError(t, c.SignalWorkflow(ctx, run.GetID(), run.GetRunID(), name, nil))
			}
			update := func() error {
				handle, err := c.UpdateWorkflow(ctx, client.UpdateWorkflowOptions{
					WorkflowID: run.GetID(), RunID: run.GetRunID(), UpdateName: "late",
					WaitForStage: client.WorkflowUpdateStageCompleted,
				})
				require.NoError(t, err)
				return handle.Get(ctx, nil)
			}

			durable := 0
			if !tc.firstTask {
				durable++
				waitCompletions(durable)
				require.NotContains(t, slices.Concat(recordedFlags(history())...), priorityUpdateHandlingFlag)
			}

			for i := range tc.discards {
				sent, events := len(recorder.all()), len(history().Events)
				// The handler isn't registered yet, so the worker rejects the update.
				var appErr *temporal.ApplicationError
				require.ErrorAs(t, update(), &appErr)
				require.Eventually(t, func() bool { return len(recorder.all()) > sent }, 10*time.Second, 5*time.Millisecond)
				completion := recorder.all()[sent]
				t.Logf("discarded completion: %+v", completion)
				if i == 0 {
					require.Contains(t, completion.flags, priorityUpdateHandlingFlag, "speculative task did not use the flag")
				}
				require.Equal(t, tc.firstTask, completion.resetHistoryEventID == 0)
				require.Len(t, history().Events, events, "server did not discard the completion")
			}
			if tc.query {
				value, err := c.QueryWorkflow(ctx, run.GetID(), run.GetRunID(), "ping")
				require.NoError(t, err)
				var pong string
				require.NoError(t, value.Get(&pong))
				require.Equal(t, "pong", pong)
			}
			if tc.evict {
				restartWorker()
			}

			signal("register")
			if tc.firstTask {
				// A signal doesn't end the start delay, but an accepted update does.
				require.NoError(t, update())
			}
			durable++
			waitCompletions(durable)
			signal("continue")
			durable++
			waitCompletions(durable)

			h := history()
			flags := recordedFlags(h)
			t.Logf("flags in history: %v", flags)
			count := 0
			for _, flag := range slices.Concat(flags...) {
				if flag == priorityUpdateHandlingFlag {
					count++
				}
			}
			assert.Equal(t, 1, count, "a used flag must be recorded in history exactly once")

			replayer := worker.NewWorkflowReplayer()
			replayer.RegisterWorkflow(lateUpdateHandlerWorkflow)
			assert.NoError(t, replayer.ReplayWorkflowHistory(ilog.NewDefaultLogger(), h), "cold replay")

			restartWorker()
			signal("finish")
			assert.NoError(t, run.Get(ctx, nil), "takeover by a restarted worker")
		})
	}
}
