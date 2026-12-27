package internal

import (
	"context"
	iconverter "go.temporal.io/sdk/internal/converter"
	"testing"

	"github.com/golang/mock/gomock"
	"github.com/google/uuid"
	"github.com/stretchr/testify/suite"
	commonpb "go.temporal.io/api/common/v1"
	schedulepb "go.temporal.io/api/schedule/v1"
	"go.temporal.io/api/serviceerror"
	taskqueuepb "go.temporal.io/api/taskqueue/v1"
	workflowpb "go.temporal.io/api/workflow/v1"
	"go.temporal.io/api/workflowservice/v1"
	"go.temporal.io/api/workflowservicemock/v1"
	"go.temporal.io/sdk/converter"
)

const (
	scheduleID = "some random schedule ID"
)

// schedule client test suite
type (
	scheduleClientTestSuite struct {
		suite.Suite
		mockCtrl      *gomock.Controller
		service       *workflowservicemock.MockWorkflowServiceClient
		client        Client
		dataConverter converter.DataConverter
	}
)

func TestScheduleClientSuite(t *testing.T) {
	suite.Run(t, new(scheduleClientTestSuite))
}

func (s *scheduleClientTestSuite) SetupTest() {
	s.mockCtrl = gomock.NewController(s.T())
	s.service = workflowservicemock.NewMockWorkflowServiceClient(s.mockCtrl)
	s.service.EXPECT().GetSystemInfo(gomock.Any(), gomock.Any(), gomock.Any()).Return(&workflowservice.GetSystemInfoResponse{}, nil).AnyTimes()
	s.client = NewServiceClient(s.service, nil, ClientOptions{})
	s.dataConverter = converter.GetDefaultDataConverter()
}

func (s *scheduleClientTestSuite) TearDownTest() {
	s.mockCtrl.Finish() // assert mock’s expectations
}

func (s *scheduleClientTestSuite) TestCreateScheduleClient() {
	wf := func(ctx Context) string {
		panic("this is just a stub")
	}
	options := ScheduleOptions{
		ID: scheduleID,
		Spec: ScheduleSpec{
			CronExpressions: []string{"*"},
		},
		Action: &ScheduleWorkflowAction{
			Workflow:                 wf,
			ID:                       workflowID,
			TaskQueue:                taskqueue,
			WorkflowExecutionTimeout: timeoutInSeconds,
			WorkflowTaskTimeout:      timeoutInSeconds,
		},
	}
	createResp := &workflowservice.CreateScheduleResponse{}
	s.service.EXPECT().CreateSchedule(gomock.Any(), gomock.Any(), gomock.Any()).
		Do(func(_ any, req *workflowservice.CreateScheduleRequest, _ ...any) {
			s.Nil(req.Schedule.Policies.CatchupWindow)
		}).
		Return(createResp, nil).
		Times(1)

	scheduleHandle, err := s.client.ScheduleClient().Create(context.Background(), options)
	s.Nil(err)
	s.Equal(scheduleHandle.GetID(), scheduleID)
}

func (s *scheduleClientTestSuite) TestCreateScheduleNoID() {
	wf := func(ctx Context) string {
		panic("this is just a stub")
	}
	options := ScheduleOptions{
		Spec: ScheduleSpec{
			CronExpressions: []string{"*"},
		},
		Action: &ScheduleWorkflowAction{
			Workflow:                 wf,
			ID:                       workflowID,
			TaskQueue:                taskqueue,
			WorkflowExecutionTimeout: timeoutInSeconds,
			WorkflowTaskTimeout:      timeoutInSeconds,
		},
	}

	_, err := s.client.ScheduleClient().Create(context.Background(), options)
	s.NotNil(err)
}

func (s *scheduleClientTestSuite) TestCreateActionReuse() {
	for _, id := range []string{"", workflowID} {
		s.Run("workflow ID="+id, func() {
			action := &ScheduleWorkflowAction{ID: id, Workflow: "test-workflow", TaskQueue: taskqueue}
			options := ScheduleOptions{ID: scheduleID, Action: action}
			var sentIDs []string

			s.service.EXPECT().CreateSchedule(gomock.Any(), gomock.Any(), gomock.Any()).
				Do(func(_ any, req *workflowservice.CreateScheduleRequest, _ ...any) {
					sentID := req.Schedule.Action.GetStartWorkflow().WorkflowId
					if id == "" {
						_, err := uuid.Parse(sentID)
						s.NoError(err)
					} else {
						s.Equal(id, sentID)
					}
					sentIDs = append(sentIDs, sentID)
				}).Return(&workflowservice.CreateScheduleResponse{}, nil).Times(2)

			// Each creation gets its own default without changing the shared action.
			for range 2 {
				_, err := s.client.ScheduleClient().Create(s.T().Context(), options)
				s.NoError(err)
				s.Equal(id, action.ID)
			}
			if id == "" {
				s.NotEqual(sentIDs[0], sentIDs[1])
			}
		})
	}
}

func (s *scheduleClientTestSuite) TestCreateScheduleWithMemoAndSearchAttr() {
	memo := map[string]any{
		"testMemo": "memo value",
	}
	searchAttributes := map[string]any{
		"testAttr": "attr value",
	}

	wf := func(ctx Context) string {
		panic("this is just a stub")
	}

	options := ScheduleOptions{
		ID: scheduleID,
		Spec: ScheduleSpec{
			CronExpressions: []string{"*"},
		},
		Action: &ScheduleWorkflowAction{
			Workflow:                 wf,
			ID:                       "wid",
			TaskQueue:                taskqueue,
			WorkflowExecutionTimeout: timeoutInSeconds,
			WorkflowTaskTimeout:      timeoutInSeconds,
		},
		Memo:             memo,
		SearchAttributes: searchAttributes,
	}
	createResp := &workflowservice.CreateScheduleResponse{}

	s.service.EXPECT().CreateSchedule(gomock.Any(), gomock.Any(), gomock.Any()).Return(createResp, nil).
		Do(func(_ any, req *workflowservice.CreateScheduleRequest, _ ...any) {
			var resultMemo, resultAttr string
			// verify the schedules memo and search attributes
			err := converter.GetDefaultDataConverter().FromPayload(req.Memo.Fields["testMemo"], &resultMemo)
			s.NoError(err)
			s.Equal("memo value", resultMemo)

			err = converter.GetDefaultDataConverter().FromPayload(req.SearchAttributes.IndexedFields["testAttr"], &resultAttr)
			s.NoError(err)
			s.Equal("attr value", resultAttr)
		})
	_, _ = s.client.ScheduleClient().Create(context.Background(), options)
}

func getListSchedulesRequest() *workflowservice.ListSchedulesRequest {
	request := &workflowservice.ListSchedulesRequest{
		Namespace: DefaultNamespace,
	}

	return request
}

// ScheduleIterator

func (s *scheduleClientTestSuite) TestScheduleIterator_NoError() {
	request1 := getListSchedulesRequest()
	response1 := &workflowservice.ListSchedulesResponse{
		Schedules: []*schedulepb.ScheduleListEntry{
			{
				ScheduleId: "",
			},
		},
		NextPageToken: []byte{1, 2, 3, 4, 5, 6, 7, 8, 9, 10},
	}
	request2 := getListSchedulesRequest()
	request2.NextPageToken = response1.NextPageToken
	response2 := &workflowservice.ListSchedulesResponse{
		Schedules: []*schedulepb.ScheduleListEntry{
			{
				ScheduleId: "",
			},
		},
		NextPageToken: []byte{1, 2, 3, 4, 5, 6, 7, 8, 9, 10},
	}

	request3 := getListSchedulesRequest()
	request3.NextPageToken = response2.NextPageToken
	response3 := &workflowservice.ListSchedulesResponse{
		Schedules: []*schedulepb.ScheduleListEntry{
			{
				ScheduleId: "",
			},
		},
		NextPageToken: nil,
	}

	s.service.EXPECT().ListSchedules(gomock.Any(), request1, gomock.Any()).Return(response1, nil).Times(1)
	s.service.EXPECT().ListSchedules(gomock.Any(), request2, gomock.Any()).Return(response2, nil).Times(1)
	s.service.EXPECT().ListSchedules(gomock.Any(), request3, gomock.Any()).Return(response3, nil).Times(1)

	var events []*ScheduleListEntry
	iter, _ := s.client.ScheduleClient().List(context.Background(), ScheduleListOptions{})
	for iter.HasNext() {
		event, err := iter.Next()
		s.Nil(err)
		events = append(events, event)
	}
	s.Equal(3, len(events))
}

func (s *scheduleClientTestSuite) TestIteratorError() {
	request1 := getListSchedulesRequest()
	response1 := &workflowservice.ListSchedulesResponse{
		Schedules: []*schedulepb.ScheduleListEntry{
			{
				ScheduleId: "",
			},
		},
		NextPageToken: []byte{1, 2, 3, 4, 5, 6, 7, 8, 9, 10},
	}
	request2 := getListSchedulesRequest()
	request2.NextPageToken = response1.NextPageToken

	s.service.EXPECT().ListSchedules(gomock.Any(), request1, gomock.Any()).Return(response1, nil).Times(1)

	iter, _ := s.client.ScheduleClient().List(context.Background(), ScheduleListOptions{})

	s.True(iter.HasNext())
	event, err := iter.Next()
	s.NotNil(event)
	s.Nil(err)

	s.service.EXPECT().ListSchedules(gomock.Any(), request2, gomock.Any()).Return(nil, serviceerror.NewNotFound("")).Times(1)

	s.True(iter.HasNext())
	event, err = iter.Next()
	s.Nil(event)
	s.NotNil(err)
}

func (s *scheduleClientTestSuite) TestIteratorEmptyPages() {
	request1 := getListSchedulesRequest()
	response1 := &workflowservice.ListSchedulesResponse{
		Schedules:     nil,
		NextPageToken: []byte{1},
	}
	request2 := getListSchedulesRequest()
	request2.NextPageToken = response1.NextPageToken
	response2 := &workflowservice.ListSchedulesResponse{
		Schedules: []*schedulepb.ScheduleListEntry{
			{ScheduleId: "sched-1"},
		},
		NextPageToken: []byte{2},
	}
	request3 := getListSchedulesRequest()
	request3.NextPageToken = response2.NextPageToken
	response3 := &workflowservice.ListSchedulesResponse{
		Schedules:     nil,
		NextPageToken: []byte{3},
	}
	request4 := getListSchedulesRequest()
	request4.NextPageToken = response3.NextPageToken
	response4 := &workflowservice.ListSchedulesResponse{
		Schedules: []*schedulepb.ScheduleListEntry{
			{ScheduleId: "sched-2"},
		},
		NextPageToken: nil,
	}

	s.service.EXPECT().ListSchedules(gomock.Any(), request1, gomock.Any()).Return(response1, nil).Times(1)
	s.service.EXPECT().ListSchedules(gomock.Any(), request2, gomock.Any()).Return(response2, nil).Times(1)
	s.service.EXPECT().ListSchedules(gomock.Any(), request3, gomock.Any()).Return(response3, nil).Times(1)
	s.service.EXPECT().ListSchedules(gomock.Any(), request4, gomock.Any()).Return(response4, nil).Times(1)

	var entries []*ScheduleListEntry
	iter, err := s.client.ScheduleClient().List(context.Background(), ScheduleListOptions{})
	s.NoError(err)
	for iter.HasNext() {
		entry, err := iter.Next()
		s.NoError(err)
		entries = append(entries, entry)
	}
	s.Equal(2, len(entries))
	s.Equal("sched-1", entries[0].ID)
	s.Equal("sched-2", entries[1].ID)
}

func (s *scheduleClientTestSuite) TestCreateScheduleWorkflowMemoDataConverter() {
	testFn := func() {
		dc := iconverter.NewTestDataConverter()
		s.client = NewServiceClient(s.service, nil, ClientOptions{DataConverter: dc})

		memo := map[string]any{
			"testMemo": "memo value",
		}
		wf := func(ctx Context) string { panic("this is just a stub") }

		options := ScheduleOptions{
			ID: scheduleID,
			Spec: ScheduleSpec{
				CronExpressions: []string{"*"},
			},
			Action: &ScheduleWorkflowAction{
				Workflow:                 wf,
				ID:                       workflowID,
				TaskQueue:                taskqueue,
				WorkflowExecutionTimeout: timeoutInSeconds,
				WorkflowTaskTimeout:      timeoutInSeconds,
				Memo:                     memo,
			},
		}
		createResp := &workflowservice.CreateScheduleResponse{}
		s.service.EXPECT().CreateSchedule(gomock.Any(), gomock.Any(), gomock.Any()).Return(createResp, nil).
			Do(func(_ any, req *workflowservice.CreateScheduleRequest, _ ...any) {
				startWorkflow := req.Schedule.Action.GetStartWorkflow()
				encoding := string(startWorkflow.Memo.Fields["testMemo"].Metadata[converter.MetadataEncoding])
				if sdkFlagsAllowed[SDKFlagMemoUserDCEncode] {
					s.Equal("binary/gob", encoding)
				} else {
					s.Equal("json/plain", encoding)
				}
			})

		_, err := s.client.ScheduleClient().Create(context.Background(), options)
		s.NoError(err)
	}
	s.T().Run("old behavior", func(t *testing.T) {
		orig := sdkFlagsAllowed[SDKFlagMemoUserDCEncode]
		sdkFlagsAllowed[SDKFlagMemoUserDCEncode] = false
		defer func() { sdkFlagsAllowed[SDKFlagMemoUserDCEncode] = orig }()
		testFn()
	})
	s.T().Run("default behavior", func(t *testing.T) {
		s.True(sdkFlagsAllowed[SDKFlagMemoUserDCEncode])
		testFn()
	})
}

func (s *scheduleClientTestSuite) TestCreateScheduleWorkflowMemoUserAndDefaultConverterFail() {
	testFn := func() {
		dc := failingMemoDataConverter{
			delegate: converter.GetDefaultDataConverter(),
		}
		s.client = NewServiceClient(s.service, nil, ClientOptions{DataConverter: dc})

		memo := map[string]any{
			"testMemo": make(chan int),
		}
		wf := func(ctx Context) string { panic("this is just a stub") }

		options := ScheduleOptions{
			ID: scheduleID,
			Spec: ScheduleSpec{
				CronExpressions: []string{"*"},
			},
			Action: &ScheduleWorkflowAction{
				Workflow:                 wf,
				ID:                       workflowID,
				TaskQueue:                taskqueue,
				WorkflowExecutionTimeout: timeoutInSeconds,
				WorkflowTaskTimeout:      timeoutInSeconds,
				Memo:                     memo,
			},
		}

		s.service.EXPECT().CreateSchedule(gomock.Any(), gomock.Any(), gomock.Any()).Times(0)

		_, err := s.client.ScheduleClient().Create(context.Background(), options)
		s.Error(err)
		if sdkFlagsAllowed[SDKFlagMemoUserDCEncode] {
			s.ErrorContains(err, "failingMemoDataConverter memo encoding failed")
		} else {
			s.ErrorContains(err, "unsupported type: chan int")
		}
	}

	s.T().Run("old behavior", func(t *testing.T) {
		orig := sdkFlagsAllowed[SDKFlagMemoUserDCEncode]
		sdkFlagsAllowed[SDKFlagMemoUserDCEncode] = false
		defer func() { sdkFlagsAllowed[SDKFlagMemoUserDCEncode] = orig }()
		testFn()
	})
	s.T().Run("default behavior", func(t *testing.T) {
		s.True(sdkFlagsAllowed[SDKFlagMemoUserDCEncode])
		testFn()
	})
}

func (s *scheduleClientTestSuite) TestDescribeSchedulePopulatesPriority() {
	describeResponse := &workflowservice.DescribeScheduleResponse{
		Schedule: &schedulepb.Schedule{
			Action: &schedulepb.ScheduleAction{
				Action: &schedulepb.ScheduleAction_StartWorkflow{
					StartWorkflow: &workflowpb.NewWorkflowExecutionInfo{
						WorkflowId:   workflowID,
						WorkflowType: &commonpb.WorkflowType{Name: "wf-type"},
						TaskQueue:    &taskqueuepb.TaskQueue{Name: taskqueue},
						Priority: &commonpb.Priority{
							PriorityKey:    3,
							FairnessKey:    "fairness-key",
							FairnessWeight: 2.5,
						},
					},
				},
			},
		},
		Info: &schedulepb.ScheduleInfo{},
	}
	s.service.EXPECT().DescribeSchedule(gomock.Any(), gomock.Any(), gomock.Any()).Return(describeResponse, nil).Times(1)

	description, err := s.client.ScheduleClient().GetHandle(context.Background(), scheduleID).Describe(context.Background())
	s.NoError(err)

	action, ok := description.Schedule.Action.(*ScheduleWorkflowAction)
	s.True(ok)
	s.Equal(3, action.Priority.PriorityKey)
	s.Equal("fairness-key", action.Priority.FairnessKey)
	s.Equal(float32(2.5), action.Priority.FairnessWeight)
}

func (s *scheduleClientTestSuite) TestUpdateScheduleWithoutPolicyOrState() {
	s.service.EXPECT().DescribeSchedule(gomock.Any(), gomock.Any(), gomock.Any()).Return(
		&workflowservice.DescribeScheduleResponse{
			Schedule: &schedulepb.Schedule{
				Action: &schedulepb.ScheduleAction{
					Action: &schedulepb.ScheduleAction_StartWorkflow{
						StartWorkflow: &workflowpb.NewWorkflowExecutionInfo{
							WorkflowId:   workflowID,
							WorkflowType: &commonpb.WorkflowType{Name: "wf-type"},
							TaskQueue:    &taskqueuepb.TaskQueue{Name: taskqueue},
						},
					},
				},
			},
			Info: &schedulepb.ScheduleInfo{},
		}, nil)
	s.service.EXPECT().UpdateSchedule(gomock.Any(), gomock.Any(), gomock.Any()).
		Do(func(_ any, req *workflowservice.UpdateScheduleRequest, _ ...any) {
			s.Nil(req.Schedule.Policies)
			s.Nil(req.Schedule.State)
		}).
		Return(&workflowservice.UpdateScheduleResponse{}, nil)

	handle := s.client.ScheduleClient().GetHandle(context.Background(), scheduleID)
	s.NotPanics(func() {
		s.NoError(handle.Update(context.Background(), ScheduleUpdateOptions{
			DoUpdate: func(input ScheduleUpdateInput) (*ScheduleUpdate, error) {
				return &ScheduleUpdate{Schedule: &Schedule{Action: input.Description.Schedule.Action}}, nil
			},
		}))
	})
}
