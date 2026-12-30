package test_test

import (
	"context"
	"fmt"
	"strings"
	"time"

	schedulepb "go.temporal.io/api/schedule/v1"
	"go.temporal.io/api/workflowservice/v1"
)

type historyCorpusSchedule struct {
	Namespace   string
	ID          string
	RequestID   string
	TestID      string
	RequestedAt time.Time
	CreatedAt   time.Time
	DeletedAt   time.Time
	Expected    int64
	CountKnown  bool
	Recent      []historyCorpusExecution
	Ambiguous   bool
}

type historyCorpusScheduleReceipt struct {
	Namespace       string `json:"namespace"`
	ScheduleID      string `json:"schedule_id"`
	CreateRequestID string `json:"create_request_id"`
	CreateTime      string `json:"create_time"`
	DeleteTime      string `json:"delete_time"`
	ActionCount     int64  `json:"action_count"`
	VisibilityCount int    `json:"visibility_count"`
	RecentCount     int    `json:"recent_actions_count"`
	Pages           int    `json:"visibility_pages"`
}

func historyCorpusObserveSchedule(records map[string]*historyCorpusSchedule, req, reply interface{}, testID string, requested time.Time) {
	key := func(namespace, id string) string { return namespace + "\x00" + id }
	switch request := req.(type) {
	case *workflowservice.CreateScheduleRequest:
		if old := records[key(request.Namespace, request.ScheduleId)]; old != nil {
			old.Ambiguous = true
			return
		}
		records[key(request.Namespace, request.ScheduleId)] = &historyCorpusSchedule{
			Namespace: request.Namespace, ID: request.ScheduleId, RequestID: request.RequestId,
			TestID: testID, RequestedAt: requested,
		}
	case *workflowservice.DescribeScheduleRequest:
		if record := records[key(request.Namespace, request.ScheduleId)]; record != nil {
			response, ok := reply.(*workflowservice.DescribeScheduleResponse)
			if !ok || response.Info == nil {
				return
			}
			historyCorpusScheduleInfo(record, response.Info)
		}
	case *workflowservice.DeleteScheduleRequest:
		if record := records[key(request.Namespace, request.ScheduleId)]; record != nil {
			record.DeletedAt = requested
		}
	}
}

func historyCorpusScheduleInfo(record *historyCorpusSchedule, info *schedulepb.ScheduleInfo) {
	if info.CreateTime != nil {
		record.CreatedAt = info.CreateTime.AsTime()
	}
	record.Expected, record.CountKnown = info.ActionCount, true
	record.Recent = nil
	for _, action := range info.RecentActions {
		if execution := action.GetStartWorkflowResult(); execution != nil {
			record.Recent = append(record.Recent, historyCorpusExecution{
				Namespace: record.Namespace, WorkflowID: execution.WorkflowId,
				RunID: execution.RunId, TestID: record.TestID,
			})
		}
	}
}

type historyCorpusVisibility func(context.Context, *workflowservice.ListWorkflowExecutionsRequest) (*workflowservice.ListWorkflowExecutionsResponse, error)

// A schedule's bounded RecentActions window cannot establish backfill completeness.
// Successful creation, the server's creation timestamp, deletion and the observed
// action count bound attribution to this test invocation on the local server.
func historyCorpusScheduleExecutions(ctx context.Context, record historyCorpusSchedule, list historyCorpusVisibility) ([]historyCorpusExecution, historyCorpusScheduleReceipt, error) {
	receipt := historyCorpusScheduleReceipt{
		Namespace: record.Namespace, ScheduleID: record.ID, CreateRequestID: record.RequestID,
		ActionCount: record.Expected, RecentCount: len(record.Recent),
	}
	if record.Ambiguous || record.RequestID == "" || record.CreatedAt.IsZero() || record.DeletedAt.IsZero() || !record.CountKnown {
		return nil, receipt, fmt.Errorf("schedule %s/%s completeness unknown: creation request ID, server creation time, observed action count and successful deletion are required", record.Namespace, record.ID)
	}
	if record.CreatedAt.Before(record.RequestedAt.Add(-time.Second)) || record.DeletedAt.Before(record.CreatedAt) {
		return nil, receipt, fmt.Errorf("schedule %s/%s creation/deletion timestamps do not match this local invocation", record.Namespace, record.ID)
	}
	receipt.CreateTime = record.CreatedAt.UTC().Format(time.RFC3339Nano)
	receipt.DeleteTime = record.DeletedAt.UTC().Format(time.RFC3339Nano)
	quote := func(value string) string { return "'" + strings.ReplaceAll(value, "'", "''") + "'" }
	query := "TemporalScheduledById = " + quote(record.ID) +
		" AND StartTime >= " + quote(receipt.CreateTime) +
		" AND StartTime <= " + quote(receipt.DeleteTime)
	for {
		found := map[historyCorpusExecution]bool{}
		var token []byte
		seenTokens := map[string]bool{}
		receipt.Pages = 0
		for {
			response, err := list(ctx, &workflowservice.ListWorkflowExecutionsRequest{
				Namespace: record.Namespace, Query: query, PageSize: 20, NextPageToken: token,
			})
			if err != nil {
				return nil, receipt, fmt.Errorf("list schedule %s/%s executions: %w", record.Namespace, record.ID, err)
			}
			receipt.Pages++
			for _, info := range response.Executions {
				execution := info.GetExecution()
				if execution.GetWorkflowId() == "" || execution.GetRunId() == "" ||
					info.GetStartTime() == nil || info.StartTime.AsTime().Before(record.CreatedAt) ||
					info.StartTime.AsTime().After(record.DeletedAt) {
					return nil, receipt, fmt.Errorf("schedule %s/%s visibility returned an execution outside the concrete invocation fence", record.Namespace, record.ID)
				}
				found[historyCorpusExecution{record.Namespace, execution.WorkflowId, execution.RunId, record.TestID}] = true
			}
			token = response.NextPageToken
			if len(token) == 0 {
				break
			}
			if seenTokens[string(token)] {
				return nil, receipt, fmt.Errorf("schedule %s/%s visibility repeated a page token", record.Namespace, record.ID)
			}
			seenTokens[string(token)] = true
		}
		receipt.VisibilityCount = len(found)
		if int64(len(found)) > record.Expected {
			return nil, receipt, fmt.Errorf("schedule %s/%s visibility has %d current-invocation executions, more than observed action count %d", record.Namespace, record.ID, len(found), record.Expected)
		}
		if int64(len(found)) == record.Expected {
			for _, recent := range record.Recent {
				if !found[recent] {
					return nil, receipt, fmt.Errorf("schedule %s/%s current RecentActions execution %s/%s missing from reconciled visibility", record.Namespace, record.ID, recent.WorkflowID, recent.RunID)
				}
			}
			var executions []historyCorpusExecution
			for execution := range found {
				executions = append(executions, execution)
			}
			return executions, receipt, nil
		}
		timer := time.NewTimer(200 * time.Millisecond)
		select {
		case <-ctx.Done():
			timer.Stop()
			return nil, receipt, fmt.Errorf("schedule %s/%s incomplete after bounded visibility reconciliation: got %d, expected %d: %w", record.Namespace, record.ID, len(found), record.Expected, ctx.Err())
		case <-timer.C:
		}
	}
}
