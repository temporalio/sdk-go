package internal

import (
	"sync"
	"testing"

	"github.com/stretchr/testify/require"
	commandpb "go.temporal.io/api/command/v1"
	commonpb "go.temporal.io/api/common/v1"
	nexuspb "go.temporal.io/api/nexus/v1"
	protocolpb "go.temporal.io/api/protocol/v1"
	"go.temporal.io/api/proxy"
	schedulepb "go.temporal.io/api/schedule/v1"
	sdkpb "go.temporal.io/api/sdk/v1"
	taskqueuepb "go.temporal.io/api/taskqueue/v1"
	updatepb "go.temporal.io/api/update/v1"
	workflowpb "go.temporal.io/api/workflow/v1"
	"go.temporal.io/api/workflowservice/v1"
	"google.golang.org/protobuf/proto"
	"google.golang.org/protobuf/types/known/anypb"

	"go.temporal.io/sdk/converter"
	"go.temporal.io/sdk/internal/extstore"
)

// encodeRecordingCodec wraps payloads and records the serialization context it was
// given for each payload it encodes.
type encodeRecordingCodec struct {
	sc       converter.SerializationContext
	mu       *sync.Mutex
	recorded *[]converter.SerializationContext
}

func newEncodeRecordingCodec() encodeRecordingCodec {
	return encodeRecordingCodec{mu: &sync.Mutex{}, recorded: &[]converter.SerializationContext{}}
}

func (c encodeRecordingCodec) WithSerializationContext(sc converter.SerializationContext) converter.PayloadCodec {
	return encodeRecordingCodec{sc: sc, mu: c.mu, recorded: c.recorded}
}

func (c encodeRecordingCodec) Encode(payloads []*commonpb.Payload) ([]*commonpb.Payload, error) {
	result := make([]*commonpb.Payload, len(payloads))
	for i, p := range payloads {
		c.mu.Lock()
		*c.recorded = append(*c.recorded, c.sc)
		c.mu.Unlock()
		data, err := proto.Marshal(p)
		if err != nil {
			return nil, err
		}
		result[i] = &commonpb.Payload{
			Metadata: map[string][]byte{converter.MetadataEncoding: []byte("binary/recorded")},
			Data:     data,
		}
	}
	return result, nil
}

func (c encodeRecordingCodec) Decode(payloads []*commonpb.Payload) ([]*commonpb.Payload, error) {
	result := make([]*commonpb.Payload, len(payloads))
	for i, p := range payloads {
		result[i] = &commonpb.Payload{}
		if err := proto.Unmarshal(p.Data, result[i]); err != nil {
			return nil, err
		}
	}
	return result, nil
}

// take returns the contexts recorded so far and forgets them.
func (c encodeRecordingCodec) take() []converter.SerializationContext {
	c.mu.Lock()
	defer c.mu.Unlock()
	recorded := *c.recorded
	*c.recorded = nil
	return recorded
}

// storeEverythingParams stores every payload and writes encoded references.
func storeEverythingParams(t *testing.T) extstore.StorageParameters {
	t.Helper()
	params, err := extstore.ExternalStorageToParams(extstore.ExternalStorage{
		Drivers:              []extstore.StorageDriver{newCountingStorageDriver()},
		PayloadSizeThreshold: 1,
	})
	require.NoError(t, err)
	return params
}

func mustPayloads(t *testing.T, dc converter.DataConverter, values ...any) *commonpb.Payloads {
	t.Helper()
	payloads, err := dc.ToPayloads(values...)
	require.NoError(t, err)
	return payloads
}

func TestWorkflowTaskCompletion_ReferencesUseTheirReadersContexts(t *testing.T) {
	codec := newEncodeRecordingCodec()
	dc := converter.NewCodecDataConverter(converter.GetDefaultDataConverter(), codec)
	workflowInfo := &WorkflowInfo{
		Namespace:         "ns",
		WorkflowExecution: WorkflowExecution{ID: "wf"},
		WorkflowType:      WorkflowType{Name: "WorkflowType"},
		TaskQueueName:     "workflow-tq",
		propagatedNexusSerializationContext: &nexuspb.PropagatedSerializationContext{
			Endpoint: "caller-endpoint", Service: "caller-service", Operation: "caller-operation",
		},
	}
	updateResponse, err := anypb.New(&updatepb.Response{
		Outcome: &updatepb.Outcome{Value: &updatepb.Outcome_Success{Success: mustPayloads(t, dc, "update result")}},
	})
	require.NoError(t, err)
	request := &workflowservice.RespondWorkflowTaskCompletedRequest{
		Commands: []*commandpb.Command{
			{Attributes: &commandpb.Command_ScheduleActivityTaskCommandAttributes{
				ScheduleActivityTaskCommandAttributes: &commandpb.ScheduleActivityTaskCommandAttributes{
					ActivityType: &commonpb.ActivityType{Name: "MyActivity"},
					Input:        mustPayloads(t, dc, "activity input"),
				},
			}},
			{Attributes: &commandpb.Command_StartChildWorkflowExecutionCommandAttributes{
				StartChildWorkflowExecutionCommandAttributes: &commandpb.StartChildWorkflowExecutionCommandAttributes{
					WorkflowId: "child",
					Input:      mustPayloads(t, dc, "child input"),
				},
			}},
			{Attributes: &commandpb.Command_SignalExternalWorkflowExecutionCommandAttributes{
				SignalExternalWorkflowExecutionCommandAttributes: &commandpb.SignalExternalWorkflowExecutionCommandAttributes{
					Namespace: "other-ns", //lint:ignore SA1019 deprecated namespace field
					Execution: &commonpb.WorkflowExecution{WorkflowId: "signaled"},
					Input:     mustPayloads(t, dc, "signal input"),
				},
			}},
			{Attributes: &commandpb.Command_ScheduleNexusOperationCommandAttributes{
				ScheduleNexusOperationCommandAttributes: &commandpb.ScheduleNexusOperationCommandAttributes{
					Endpoint:  "endpoint",
					Service:   "service",
					Operation: "operation",
					Input:     mustPayloads(t, dc, "nexus input").Payloads[0],
				},
			}},
			{Attributes: &commandpb.Command_UpsertWorkflowSearchAttributesCommandAttributes{}},
			{Attributes: &commandpb.Command_ModifyWorkflowPropertiesCommandAttributes{
				ModifyWorkflowPropertiesCommandAttributes: &commandpb.ModifyWorkflowPropertiesCommandAttributes{
					UpsertedMemo: &commonpb.Memo{Fields: map[string]*commonpb.Payload{"key": mustPayloads(t, dc, "memo").Payloads[0]}},
				},
			}},
			{Attributes: &commandpb.Command_CompleteWorkflowExecutionCommandAttributes{
				CompleteWorkflowExecutionCommandAttributes: &commandpb.CompleteWorkflowExecutionCommandAttributes{
					Result: mustPayloads(t, dc, "workflow result"),
				},
			}},
		},
		Messages: []*protocolpb.Message{{ProtocolInstanceId: "nexus-update", Body: updateResponse}},
	}
	codec.take()

	visitor := &commandAwarePayloadVisitor{
		innerVisitor: newOutboundStorageVisitor(dc, storeEverythingParams(t)),
		workflowInfo: workflowInfo,
		references: &workflowTaskOutboundReferenceContexts{
			workflowInfo:  workflowInfo,
			dataConverter: dc,
			updateContexts: map[string]converter.SerializationContext{
				"nexus-update": converter.NexusSerializationContext{Endpoint: "update-caller"},
			},
		},
	}
	ctx := withReferenceSerializationContext(t.Context(), converter.WorkflowSerializationContext{Namespace: "ns", WorkflowID: "wf"})
	require.NoError(t, visitProtoPayloads(ctx, visitor, request, 0))

	require.ElementsMatch(t, []converter.SerializationContext{
		converter.ActivitySerializationContext{
			Namespace: "ns", WorkflowID: "wf", WorkflowType: "WorkflowType",
			ActivityType: "MyActivity", TaskQueue: "workflow-tq",
		},
		converter.WorkflowSerializationContext{Namespace: "ns", WorkflowID: "child"},
		converter.WorkflowSerializationContext{Namespace: "other-ns", WorkflowID: "signaled"},
		converter.NexusSerializationContext{Endpoint: "endpoint", Service: "service", Operation: "operation"},
		// The memo has no command-specific context.
		converter.WorkflowSerializationContext{Namespace: "ns", WorkflowID: "wf"},
		// The result goes back to the Nexus caller that started the workflow.
		converter.NexusSerializationContext{Endpoint: "caller-endpoint", Service: "caller-service", Operation: "caller-operation"},
		converter.NexusSerializationContext{Endpoint: "update-caller"},
	}, codec.take())
}

func TestWorkflowTaskCompletion_LocalActivityMarkerReferences(t *testing.T) {
	codec := newEncodeRecordingCodec()
	dc := converter.NewCodecDataConverter(converter.GetDefaultDataConverter(), codec)
	workflowInfo := &WorkflowInfo{
		Namespace:         "ns",
		WorkflowExecution: WorkflowExecution{ID: "wf"},
		WorkflowType:      WorkflowType{Name: "WorkflowType"},
		TaskQueueName:     "workflow-tq",
	}
	request := &workflowservice.RespondWorkflowTaskCompletedRequest{
		Commands: []*commandpb.Command{{Attributes: &commandpb.Command_RecordMarkerCommandAttributes{
			RecordMarkerCommandAttributes: &commandpb.RecordMarkerCommandAttributes{
				MarkerName: localActivityMarkerName,
				Details: map[string]*commonpb.Payloads{
					localActivityMarkerDataName: mustPayloads(t, dc, localActivityMarkerData{ActivityID: "1", ActivityType: "MyLocalActivity"}),
					localActivityResultName:     mustPayloads(t, dc, "result"),
				},
			},
		}}},
	}
	codec.take()

	visitor := &commandAwarePayloadVisitor{
		innerVisitor: newOutboundStorageVisitor(dc, storeEverythingParams(t)),
		workflowInfo: workflowInfo,
		references:   &workflowTaskOutboundReferenceContexts{workflowInfo: workflowInfo, dataConverter: dc},
	}
	ctx := withReferenceSerializationContext(t.Context(), converter.WorkflowSerializationContext{Namespace: "ns", WorkflowID: "wf"})
	require.NoError(t, visitProtoPayloads(ctx, visitor, request, 0))

	// As TestWorkflowTaskInboundVisitor_LocalActivityResult reads them: the marker
	// data with the workflow context, the result with the local activity's.
	require.ElementsMatch(t, []converter.SerializationContext{
		converter.WorkflowSerializationContext{Namespace: "ns", WorkflowID: "wf"},
		converter.ActivitySerializationContext{
			Namespace: "ns", WorkflowID: "wf", WorkflowType: "WorkflowType",
			ActivityType: "MyLocalActivity", TaskQueue: "workflow-tq", IsLocal: true,
		},
	}, codec.take())
}

func TestWorkflowTaskCompletion_LocalActivityMarkerWithoutReferenceSkipsCodec(t *testing.T) {
	codec := newEncodeRecordingCodec()
	var decoded []converter.SerializationContext
	decodeCodec := contextRecordingCodec{decoded: &decoded}
	dc := converter.NewCodecDataConverter(converter.GetDefaultDataConverter(), decodeCodec)
	workflowInfo := &WorkflowInfo{Namespace: "ns", WorkflowExecution: WorkflowExecution{ID: "wf"}}
	request := &workflowservice.RespondWorkflowTaskCompletedRequest{
		Commands: []*commandpb.Command{{Attributes: &commandpb.Command_RecordMarkerCommandAttributes{
			RecordMarkerCommandAttributes: &commandpb.RecordMarkerCommandAttributes{
				MarkerName: localActivityMarkerName,
				Details: map[string]*commonpb.Payloads{
					localActivityMarkerDataName: mustPayloads(t, dc, localActivityMarkerData{ActivityID: "1", ActivityType: "MyLocalActivity"}),
					localActivityResultName:     mustPayloads(t, dc, "result"),
				},
			},
		}}},
	}

	// Nothing is stored, so no reference needs the activity type from the marker data.
	params, err := extstore.ExternalStorageToParams(extstore.ExternalStorage{
		Drivers: []extstore.StorageDriver{newCountingStorageDriver()},
	})
	require.NoError(t, err)
	visitor := &commandAwarePayloadVisitor{
		innerVisitor: newOutboundStorageVisitor(dc, params),
		workflowInfo: workflowInfo,
		references:   &workflowTaskOutboundReferenceContexts{workflowInfo: workflowInfo, dataConverter: dc},
	}
	require.NoError(t, visitProtoPayloads(t.Context(), visitor, request, 0))
	require.Empty(t, decoded)
	require.Empty(t, codec.take())
}

func TestWorkflowTaskCompletion_SystemNexusSignalWithStartUsesTargetWorkflowContext(t *testing.T) {
	codec := newEncodeRecordingCodec()
	dc := converter.NewCodecDataConverter(converter.GetDefaultDataConverter(), codec)
	workflowInfo := &WorkflowInfo{Namespace: "ns", WorkflowExecution: WorkflowExecution{ID: "wf"}}
	signalWithStart := &workflowservice.SignalWithStartWorkflowExecutionRequest{
		Namespace:   "ns",
		WorkflowId:  "target",
		Input:       mustPayloads(t, dc, "input"),
		SignalInput: mustPayloads(t, dc, "signal input"),
	}
	data, err := proto.Marshal(signalWithStart)
	require.NoError(t, err)
	request := &workflowservice.RespondWorkflowTaskCompletedRequest{
		Commands: []*commandpb.Command{{Attributes: &commandpb.Command_ScheduleNexusOperationCommandAttributes{
			ScheduleNexusOperationCommandAttributes: &commandpb.ScheduleNexusOperationCommandAttributes{
				Endpoint:  systemNexusEndpoint,
				Service:   "temporal.api.workflowservice.v1.WorkflowService",
				Operation: "SignalWithStartWorkflowExecution",
				Input: &commonpb.Payload{
					Metadata: map[string][]byte{
						proxy.SystemPayloadMetadataKey: []byte("true"),
						converter.MetadataEncoding:     []byte("binary/protobuf"),
						converter.MetadataMessageType:  []byte(proto.MessageName(signalWithStart)),
					},
					Data: data,
				},
			},
		}}},
	}
	codec.take()

	visitor := &commandAwarePayloadVisitor{
		innerVisitor: newOutboundStorageVisitor(dc, storeEverythingParams(t)),
		workflowInfo: workflowInfo,
		references:   &workflowTaskOutboundReferenceContexts{workflowInfo: workflowInfo, dataConverter: dc},
	}
	require.NoError(t, visitProtoPayloads(t.Context(), visitor, request, 0))

	targetContext := converter.WorkflowSerializationContext{Namespace: "ns", WorkflowID: "target"}
	require.Equal(t, []converter.SerializationContext{targetContext, targetContext}, codec.take())
}

func TestReferenceContextVisitor_MessagesWithoutContext(t *testing.T) {
	codec := newEncodeRecordingCodec()
	dc := converter.NewCodecDataConverter(converter.GetDefaultDataConverter(), codec)
	nexusContext := converter.NexusSerializationContext{Endpoint: "endpoint", Service: "service", Operation: "operation"}
	request := &workflowservice.StartNexusOperationExecutionRequest{
		Input:        mustPayloads(t, dc, "input").Payloads[0],
		UserMetadata: &sdkpb.UserMetadata{Summary: mustPayloads(t, dc, "summary").Payloads[0]},
	}
	codec.take()

	visitor := &referenceContextVisitor{
		inner: newOutboundStorageVisitor(dc, storeEverythingParams(t)),
		contextFor: func(msg proto.Message) (converter.SerializationContext, bool) {
			switch msg.(type) {
			case *workflowservice.StartNexusOperationExecutionRequest:
				return nexusContext, true
			case *sdkpb.UserMetadata:
				return nil, true
			}
			return nil, false
		},
	}
	require.NoError(t, visitProtoPayloads(t.Context(), visitor, request, 0))
	require.ElementsMatch(t, []converter.SerializationContext{nexusContext, nil}, codec.take())
}

func TestScheduledWorkflowReferenceContext(t *testing.T) {
	codec := newEncodeRecordingCodec()
	dc := converter.NewCodecDataConverter(converter.GetDefaultDataConverter(), codec)
	request := &workflowservice.CreateScheduleRequest{
		Schedule: &schedulepb.Schedule{Action: &schedulepb.ScheduleAction{Action: &schedulepb.ScheduleAction_StartWorkflow{
			StartWorkflow: &workflowpb.NewWorkflowExecutionInfo{
				WorkflowId: "scheduled",
				TaskQueue:  &taskqueuepb.TaskQueue{Name: "tq"},
				Input:      mustPayloads(t, dc, "input"),
			},
		}}},
		Memo: &commonpb.Memo{Fields: map[string]*commonpb.Payload{"key": mustPayloads(t, dc, "memo").Payloads[0]}},
	}
	codec.take()

	visitor := &referenceContextVisitor{
		inner:      newOutboundStorageVisitor(dc, storeEverythingParams(t)),
		contextFor: scheduledWorkflowReferenceContext("ns"),
	}
	require.NoError(t, visitProtoPayloads(t.Context(), visitor, request, 0))
	// The schedule's memo has no context, the scheduled workflow's input its workflow's.
	require.ElementsMatch(t, []converter.SerializationContext{
		nil,
		converter.WorkflowSerializationContext{Namespace: "ns", WorkflowID: "scheduled"},
	}, codec.take())
}
