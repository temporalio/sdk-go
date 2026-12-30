package test_test

import (
	"context"
	"fmt"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
	commonpb "go.temporal.io/api/common/v1"
	workflowpb "go.temporal.io/api/workflow/v1"
	"go.temporal.io/api/workflowservice/v1"
	"google.golang.org/protobuf/types/known/timestamppb"
)

func TestHistoryCorpusScheduleBackfillExceedsRecentActions(t *testing.T) {
	start := time.Now().UTC()
	record := historyCorpusSchedule{
		Namespace: "ns", ID: "reused-schedule", RequestID: "this-create-request",
		TestID: "Suite/TestBackfill", RequestedAt: start, CreatedAt: start,
		DeletedAt: start.Add(time.Second), Expected: 60, CountKnown: true,
	}
	for i := 50; i < 60; i++ {
		record.Recent = append(record.Recent, historyCorpusExecution{"ns", fmt.Sprint("workflow-", i), fmt.Sprint("run-", i), record.TestID})
	}
	requests := 0
	list := func(_ context.Context, request *workflowservice.ListWorkflowExecutionsRequest) (*workflowservice.ListWorkflowExecutionsResponse, error) {
		requests++
		require.Equal(t, "ns", request.Namespace)
		require.Contains(t, request.Query, "TemporalScheduledById = 'reused-schedule'")
		require.Contains(t, request.Query, start.Format(time.RFC3339Nano))
		require.Contains(t, request.Query, record.DeletedAt.Format(time.RFC3339Nano))
		first := 0
		if len(request.NextPageToken) > 0 {
			var err error
			first, err = strconv.Atoi(string(request.NextPageToken))
			require.NoError(t, err)
		}
		result := &workflowservice.ListWorkflowExecutionsResponse{}
		for i := first; i < first+20; i++ {
			result.Executions = append(result.Executions, &workflowpb.WorkflowExecutionInfo{
				Execution: &commonpb.WorkflowExecution{WorkflowId: fmt.Sprint("workflow-", i), RunId: fmt.Sprint("run-", i)},
				StartTime: timestamppb.New(start.Add(time.Millisecond)),
			})
		}
		if first < 40 {
			result.NextPageToken = []byte(strconv.Itoa(first + 20))
		}
		return result, nil
	}
	executions, receipt, err := historyCorpusScheduleExecutions(t.Context(), record, list)
	require.NoError(t, err)
	require.Len(t, executions, 60)
	require.Equal(t, 3, requests)
	require.Equal(t, 3, receipt.Pages)
	require.Equal(t, 10, receipt.RecentCount)
}

func TestHistoryCorpusScheduleFailsClosedOnUnknownOrStale(t *testing.T) {
	called := false
	list := func(context.Context, *workflowservice.ListWorkflowExecutionsRequest) (*workflowservice.ListWorkflowExecutionsResponse, error) {
		called = true
		return &workflowservice.ListWorkflowExecutionsResponse{}, nil
	}
	_, _, err := historyCorpusScheduleExecutions(t.Context(), historyCorpusSchedule{Namespace: "ns", ID: "id"}, list)
	require.ErrorContains(t, err, "completeness unknown")
	require.False(t, called)
	start := time.Now()
	record := historyCorpusSchedule{
		Namespace: "ns", ID: "id", RequestID: "invocation", RequestedAt: start, CreatedAt: start,
		DeletedAt: start.Add(time.Second), CountKnown: true, Expected: 1,
	}
	_, _, err = historyCorpusScheduleExecutions(t.Context(), record, func(context.Context, *workflowservice.ListWorkflowExecutionsRequest) (*workflowservice.ListWorkflowExecutionsResponse, error) {
		return &workflowservice.ListWorkflowExecutionsResponse{Executions: []*workflowpb.WorkflowExecutionInfo{{
			Execution: &commonpb.WorkflowExecution{WorkflowId: "stale", RunId: "old"},
			StartTime: timestamppb.New(start.Add(-time.Hour)),
		}}}, nil
	})
	require.ErrorContains(t, err, "outside the concrete invocation fence")
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	_, _, err = historyCorpusScheduleExecutions(ctx, record, list)
	require.True(t, strings.Contains(err.Error(), "incomplete"), err)
}
