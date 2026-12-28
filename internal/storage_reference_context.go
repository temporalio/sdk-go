package internal

import (
	"cmp"
	"context"
	"slices"
	"sync"

	commandpb "go.temporal.io/api/command/v1"
	commonpb "go.temporal.io/api/common/v1"
	enumspb "go.temporal.io/api/enums/v1"
	historypb "go.temporal.io/api/history/v1"
	nexuspb "go.temporal.io/api/nexus/v1"
	protocolpb "go.temporal.io/api/protocol/v1"
	"go.temporal.io/api/proxy"
	"go.temporal.io/api/workflowservice/v1"
	"google.golang.org/protobuf/proto"

	"go.temporal.io/sdk/converter"
	"go.temporal.io/sdk/internal/extstore"
	"go.temporal.io/sdk/internal/protocol"
)

// workflowReferenceContexts is keyed by scheduled event ID. A result event refers
// to a scheduled event that may have arrived in an earlier workflow task, so the
// table lives as long as the cached run. It is only used while the run's workflow
// context is locked, or before the context is shared.
type workflowReferenceContexts struct {
	namespace    string
	workflowID   string
	workflowType string
	taskQueue    string
	// propagatedNexusContext is set when a Nexus operation handler started the run.
	propagatedNexusContext *nexuspb.PropagatedSerializationContext
	byScheduledEventID     map[int64]*scheduledReferenceContext
}

type scheduledReferenceContext struct {
	serializationContext converter.SerializationContext
	// resultEventID is the ID of the operation's result event once it has been
	// seen, or 0.
	resultEventID int64
}

func newWorkflowReferenceContexts(namespace, workflowID, workflowType string) *workflowReferenceContexts {
	return &workflowReferenceContexts{
		namespace:          namespace,
		workflowID:         workflowID,
		workflowType:       workflowType,
		byScheduledEventID: map[int64]*scheduledReferenceContext{},
	}
}

// deleteFinished deletes entries whose result event is at or before
// previousStartedEventID.
func (c *workflowReferenceContexts) deleteFinished(previousStartedEventID int64) {
	for scheduledEventID, entry := range c.byScheduledEventID {
		if entry.resultEventID != 0 && entry.resultEventID <= previousStartedEventID {
			delete(c.byScheduledEventID, scheduledEventID)
		}
	}
}

func (c *workflowReferenceContexts) workflowContext() converter.WorkflowSerializationContext {
	return converter.WorkflowSerializationContext{Namespace: c.namespace, WorkflowID: c.workflowID}
}

func (c *workflowReferenceContexts) otherWorkflowContext(namespace, workflowID string) converter.WorkflowSerializationContext {
	return converter.WorkflowSerializationContext{Namespace: cmp.Or(namespace, c.namespace), WorkflowID: workflowID}
}

func (c *workflowReferenceContexts) recordScheduled(event *historypb.HistoryEvent, sc converter.SerializationContext) converter.SerializationContext {
	c.byScheduledEventID[event.GetEventId()] = &scheduledReferenceContext{serializationContext: sc}
	return sc
}

// scheduledContext is for events of an activity or Nexus operation that come
// before its result event.
func (c *workflowReferenceContexts) scheduledContext(scheduledEventID int64) converter.SerializationContext {
	if entry, ok := c.byScheduledEventID[scheduledEventID]; ok {
		return entry.serializationContext
	}
	return c.workflowContext()
}

func (c *workflowReferenceContexts) resultContext(resultEvent *historypb.HistoryEvent, scheduledEventID int64) converter.SerializationContext {
	entry, ok := c.byScheduledEventID[scheduledEventID]
	if !ok {
		return c.workflowContext()
	}
	entry.resultEventID = resultEvent.GetEventId()
	return entry.serializationContext
}

func (c *workflowReferenceContexts) eventContext(event *historypb.HistoryEvent) converter.SerializationContext {
	switch event.GetEventType() {
	case enumspb.EVENT_TYPE_WORKFLOW_EXECUTION_STARTED:
		attrs := event.GetWorkflowExecutionStartedEventAttributes()
		c.taskQueue = attrs.GetTaskQueue().GetName()
		c.propagatedNexusContext = attrs.GetPropagatedNexusSerializationContext()
	case enumspb.EVENT_TYPE_WORKFLOW_EXECUTION_COMPLETED,
		enumspb.EVENT_TYPE_WORKFLOW_EXECUTION_FAILED,
		enumspb.EVENT_TYPE_WORKFLOW_EXECUTION_CANCELED:
		// These go back to the Nexus caller, so the run encoded them with its context
		// (workflowTaskOutboundReferenceContexts.resultContext).
		return serializationContextFor(c.workflowContext(), c.propagatedNexusContext)
	case enumspb.EVENT_TYPE_ACTIVITY_TASK_SCHEDULED:
		attrs := event.GetActivityTaskScheduledEventAttributes()
		sc := converter.ActivitySerializationContext{
			Namespace:    c.namespace,
			WorkflowID:   c.workflowID,
			WorkflowType: c.workflowType,
			ActivityType: attrs.GetActivityType().GetName(),
			TaskQueue:    attrs.GetTaskQueue().GetName(),
		}
		return c.recordScheduled(event, sc)
	case enumspb.EVENT_TYPE_ACTIVITY_TASK_STARTED:
		return c.scheduledContext(event.GetActivityTaskStartedEventAttributes().GetScheduledEventId())
	case enumspb.EVENT_TYPE_ACTIVITY_TASK_COMPLETED:
		return c.resultContext(event, event.GetActivityTaskCompletedEventAttributes().GetScheduledEventId())
	case enumspb.EVENT_TYPE_ACTIVITY_TASK_FAILED:
		return c.resultContext(event, event.GetActivityTaskFailedEventAttributes().GetScheduledEventId())
	case enumspb.EVENT_TYPE_ACTIVITY_TASK_TIMED_OUT:
		return c.resultContext(event, event.GetActivityTaskTimedOutEventAttributes().GetScheduledEventId())
	case enumspb.EVENT_TYPE_ACTIVITY_TASK_CANCELED:
		return c.resultContext(event, event.GetActivityTaskCanceledEventAttributes().GetScheduledEventId())
	case enumspb.EVENT_TYPE_NEXUS_OPERATION_SCHEDULED:
		attrs := event.GetNexusOperationScheduledEventAttributes()
		sc := converter.NexusSerializationContext{
			Endpoint:  attrs.GetEndpoint(),
			Service:   attrs.GetService(),
			Operation: attrs.GetOperation(),
		}
		return c.recordScheduled(event, sc)
	case enumspb.EVENT_TYPE_NEXUS_OPERATION_CANCEL_REQUEST_FAILED:
		return c.scheduledContext(event.GetNexusOperationCancelRequestFailedEventAttributes().GetScheduledEventId())
	case enumspb.EVENT_TYPE_NEXUS_OPERATION_COMPLETED:
		return c.resultContext(event, event.GetNexusOperationCompletedEventAttributes().GetScheduledEventId())
	case enumspb.EVENT_TYPE_NEXUS_OPERATION_FAILED:
		return c.resultContext(event, event.GetNexusOperationFailedEventAttributes().GetScheduledEventId())
	case enumspb.EVENT_TYPE_NEXUS_OPERATION_CANCELED:
		return c.resultContext(event, event.GetNexusOperationCanceledEventAttributes().GetScheduledEventId())
	case enumspb.EVENT_TYPE_NEXUS_OPERATION_TIMED_OUT:
		return c.resultContext(event, event.GetNexusOperationTimedOutEventAttributes().GetScheduledEventId())
	case enumspb.EVENT_TYPE_START_CHILD_WORKFLOW_EXECUTION_INITIATED:
		attrs := event.GetStartChildWorkflowExecutionInitiatedEventAttributes()
		return c.otherWorkflowContext(attrs.GetNamespace(), attrs.GetWorkflowId())
	case enumspb.EVENT_TYPE_CHILD_WORKFLOW_EXECUTION_STARTED:
		// The server copies the header from the initiated event.
		attrs := event.GetChildWorkflowExecutionStartedEventAttributes()
		return c.otherWorkflowContext(attrs.GetNamespace(), attrs.GetWorkflowExecution().GetWorkflowId())
	case enumspb.EVENT_TYPE_CHILD_WORKFLOW_EXECUTION_COMPLETED:
		attrs := event.GetChildWorkflowExecutionCompletedEventAttributes()
		return c.otherWorkflowContext(attrs.GetNamespace(), attrs.GetWorkflowExecution().GetWorkflowId())
	case enumspb.EVENT_TYPE_CHILD_WORKFLOW_EXECUTION_FAILED:
		attrs := event.GetChildWorkflowExecutionFailedEventAttributes()
		return c.otherWorkflowContext(attrs.GetNamespace(), attrs.GetWorkflowExecution().GetWorkflowId())
	case enumspb.EVENT_TYPE_CHILD_WORKFLOW_EXECUTION_CANCELED:
		attrs := event.GetChildWorkflowExecutionCanceledEventAttributes()
		return c.otherWorkflowContext(attrs.GetNamespace(), attrs.GetWorkflowExecution().GetWorkflowId())
	case enumspb.EVENT_TYPE_SIGNAL_EXTERNAL_WORKFLOW_EXECUTION_INITIATED:
		attrs := event.GetSignalExternalWorkflowExecutionInitiatedEventAttributes()
		return c.otherWorkflowContext(attrs.GetNamespace(), attrs.GetWorkflowExecution().GetWorkflowId())
	}
	return c.workflowContext()
}

type workflowTaskInboundVisitor struct {
	inner         PayloadVisitor
	dataConverter converter.DataConverter
	contexts      *workflowReferenceContexts
}

func newWorkflowTaskInboundVisitor(
	inner PayloadVisitor,
	dataConverter converter.DataConverter,
	contexts *workflowReferenceContexts,
) PayloadVisitor {
	if inner == nil {
		return nil
	}
	if dataConverter == nil {
		dataConverter = converter.GetDefaultDataConverter()
	}
	return &workflowTaskInboundVisitor{inner: inner, dataConverter: dataConverter, contexts: contexts}
}

func (v *workflowTaskInboundVisitor) Visit(ctx *proxy.VisitPayloadsContext, payloads []*commonpb.Payload) ([]*commonpb.Payload, error) {
	return v.inner.Visit(ctx, payloads)
}

func (v *workflowTaskInboundVisitor) WithMessageLimit(ctx context.Context) context.Context {
	if limited, ok := v.inner.(PayloadVisitorWithMessageLimit); ok {
		return limited.WithMessageLimit(ctx)
	}
	return ctx
}

func (v *workflowTaskInboundVisitor) ContextHook(ctx context.Context, msg proto.Message) (context.Context, error) {
	if event, ok := msg.(*historypb.HistoryEvent); ok {
		sc := v.contexts.eventContext(event)
		if laContext, ok, err := v.localActivityContext(ctx, event); err != nil {
			return nil, err
		} else if ok {
			sc = laContext
		}
		ctx = withReferenceSerializationContext(ctx, sc)
	} else if req, ok := msg.(*workflowservice.SignalWithStartWorkflowExecutionRequest); ok {
		ctx = withReferenceSerializationContext(ctx, SignalWithStartWorkflowSerializationContext(signalWithStartProtoRequest{req}))
	} else if _, ok := ctx.Value(referenceSerializationContextKey{}).(converter.SerializationContext); !ok {
		// Payloads outside history events, such as queries and update requests,
		// are decoded with the workflow context.
		ctx = withReferenceSerializationContext(ctx, v.contexts.workflowContext())
	}
	if hookVisitor, ok := v.inner.(PayloadVisitorWithContextHook); ok {
		return hookVisitor.ContextHook(ctx, msg)
	}
	return ctx, nil
}

// localActivityContext decodes the marker's data payload first because the
// activity type is only recorded there, encoded with the workflow context.
func (v *workflowTaskInboundVisitor) localActivityContext(ctx context.Context, event *historypb.HistoryEvent) (converter.SerializationContext, bool, error) {
	attrs := event.GetMarkerRecordedEventAttributes()
	if attrs.GetMarkerName() != localActivityMarkerName {
		return nil, false, nil
	}
	data := attrs.GetDetails()[localActivityMarkerDataName]
	if len(data.GetPayloads()) == 0 {
		return nil, false, nil
	}
	// Learning the activity type costs a codec call, so only pay it when the
	// marker's result or failure holds a reference to decode.
	if hasReference, err := markerHasReference(ctx, attrs); err != nil || !hasReference {
		return nil, false, err
	}

	workflowContext := v.contexts.workflowContext()
	for i, p := range data.Payloads {
		resolved, err := visitPayload(withReferenceSerializationContext(ctx, workflowContext), v.inner, p)
		if err != nil {
			return nil, false, err
		}
		data.Payloads[i] = resolved
	}
	var markerData localActivityMarkerData
	dc := converter.WithDataConverterSerializationContext(v.dataConverter, workflowContext)
	if err := dc.FromPayloads(data, &markerData); err != nil {
		return nil, false, err
	}
	return converter.ActivitySerializationContext{
		Namespace:    v.contexts.namespace,
		WorkflowID:   v.contexts.workflowID,
		WorkflowType: v.contexts.workflowType,
		ActivityType: markerData.ActivityType,
		TaskQueue:    v.contexts.taskQueue,
		IsLocal:      true,
	}, true, nil
}

func markerHasReference(ctx context.Context, attrs *historypb.MarkerRecordedEventAttributes) (bool, error) {
	for name, payloads := range attrs.GetDetails() {
		if name != localActivityMarkerDataName && slices.ContainsFunc(payloads.GetPayloads(), extstore.HasReferenceMarker) {
			return true, nil
		}
	}
	if attrs.GetFailure() == nil {
		return false, nil
	}
	found := false
	err := proxy.VisitPayloads(ctx, attrs.GetFailure(), proxy.VisitPayloadsOptions{
		Visitor: func(_ *proxy.VisitPayloadsContext, payloads []*commonpb.Payload) ([]*commonpb.Payload, error) {
			found = found || slices.ContainsFunc(payloads, extstore.HasReferenceMarker)
			return payloads, nil
		},
	})
	return found, err
}

// signalWithStartProtoRequest lets SignalWithStartWorkflowSerializationContext, which the
// system Nexus registry uses for the request's payloads, read the protobuf request that
// payload visitors see. The registry's own entries only accept the SDK's request model.
type signalWithStartProtoRequest struct {
	*workflowservice.SignalWithStartWorkflowExecutionRequest
}

func (r signalWithStartProtoRequest) GetID() string {
	return r.GetWorkflowId()
}

func (r signalWithStartProtoRequest) GetWorkflow() string {
	return r.GetWorkflowType().GetName()
}

// workflowTaskOutboundReferenceContexts gives each reference in a workflow task
// completion the serialization context that its reader decodes it with, mirroring
// workflowReferenceContexts.eventContext for the events the commands become.
type workflowTaskOutboundReferenceContexts struct {
	workflowInfo  *WorkflowInfo
	dataConverter converter.DataConverter
	// updateContexts holds, by protocol instance ID, the context of each update
	// whose outcome is not encoded with the workflow's context.
	updateContexts map[string]converter.SerializationContext
}

// localActivityMarkerDataKey is the context key for the marker data payload of the
// local activity marker being visited.
type localActivityMarkerDataKey struct{}

func (c *workflowTaskOutboundReferenceContexts) workflowContext() converter.WorkflowSerializationContext {
	return converter.WorkflowSerializationContext{
		Namespace:  c.workflowInfo.Namespace,
		WorkflowID: c.workflowInfo.WorkflowExecution.ID,
	}
}

func (c *workflowTaskOutboundReferenceContexts) otherWorkflowContext(namespace, workflowID string) converter.WorkflowSerializationContext {
	return converter.WorkflowSerializationContext{Namespace: cmp.Or(namespace, c.workflowInfo.Namespace), WorkflowID: workflowID}
}

// resultContext is the context of the workflow's result, which goes back to the Nexus
// caller when a Nexus handler started the workflow.
func (c *workflowTaskOutboundReferenceContexts) resultContext() converter.SerializationContext {
	return serializationContextFor(c.workflowContext(), c.workflowInfo.propagatedNexusSerializationContext)
}

func (c *workflowTaskOutboundReferenceContexts) contextHook(ctx context.Context, msg proto.Message) context.Context {
	switch attrs := msg.(type) {
	case *commandpb.ScheduleActivityTaskCommandAttributes:
		return withReferenceSerializationContext(ctx, converter.ActivitySerializationContext{
			Namespace:    c.workflowInfo.Namespace,
			WorkflowID:   c.workflowInfo.WorkflowExecution.ID,
			WorkflowType: c.workflowInfo.WorkflowType.Name,
			ActivityType: attrs.GetActivityType().GetName(),
			// The server schedules the activity on the workflow's task queue when the command has none.
			TaskQueue: cmp.Or(attrs.GetTaskQueue().GetName(), c.workflowInfo.TaskQueueName),
		})
	case *commandpb.ScheduleNexusOperationCommandAttributes:
		return withReferenceSerializationContext(ctx, converter.NexusSerializationContext{
			Endpoint:  attrs.GetEndpoint(),
			Service:   attrs.GetService(),
			Operation: attrs.GetOperation(),
		})
	case *workflowservice.SignalWithStartWorkflowExecutionRequest:
		// The input of a system Nexus operation
		return withReferenceSerializationContext(ctx, SignalWithStartWorkflowSerializationContext(signalWithStartProtoRequest{attrs}))
	case *commandpb.StartChildWorkflowExecutionCommandAttributes:
		//lint:ignore SA1019 the payloads are encoded with this namespace when it is set
		return withReferenceSerializationContext(ctx, c.otherWorkflowContext(attrs.GetNamespace(), attrs.GetWorkflowId()))
	case *commandpb.SignalExternalWorkflowExecutionCommandAttributes:
		//lint:ignore SA1019 the payloads are encoded with this namespace when it is set
		return withReferenceSerializationContext(ctx, c.otherWorkflowContext(attrs.GetNamespace(), attrs.GetExecution().GetWorkflowId()))
	case *commandpb.CompleteWorkflowExecutionCommandAttributes,
		*commandpb.FailWorkflowExecutionCommandAttributes,
		*commandpb.CancelWorkflowExecutionCommandAttributes:
		return withReferenceSerializationContext(ctx, c.resultContext())
	case *commandpb.RecordMarkerCommandAttributes:
		data := attrs.GetDetails()[localActivityMarkerDataName]
		if attrs.GetMarkerName() != localActivityMarkerName || len(data.GetPayloads()) == 0 {
			return ctx
		}
		ctx = context.WithValue(ctx, localActivityMarkerDataKey{}, data.GetPayloads()[0])
		// Cloned because visiting the marker may replace its data payload with a reference.
		return withLazyReferenceSerializationContext(ctx, c.localActivityContext(proto.Clone(data).(*commonpb.Payloads)))
	case *protocolpb.Message:
		if sc, ok := c.updateContexts[attrs.GetProtocolInstanceId()]; ok {
			return withReferenceSerializationContext(ctx, sc)
		}
	}
	return ctx
}

// visitContext gives a local activity marker's data payload the workflow's context,
// which its reader decodes it with, unlike the marker's result and failure.
func (c *workflowTaskOutboundReferenceContexts) visitContext(ctx *proxy.VisitPayloadsContext, payloads []*commonpb.Payload) *proxy.VisitPayloadsContext {
	data, ok := ctx.Context.Value(localActivityMarkerDataKey{}).(*commonpb.Payload)
	if !ok || len(payloads) == 0 || payloads[0] != data {
		return ctx
	}
	dataCtx := *ctx
	dataCtx.Context = withReferenceSerializationContext(ctx.Context, c.workflowContext())
	return &dataCtx
}

// localActivityContext decodes the marker's data payload only if a reference is
// encoded, because the activity type is only recorded there.
func (c *workflowTaskOutboundReferenceContexts) localActivityContext(data *commonpb.Payloads) referenceSerializationContextFunc {
	return sync.OnceValues(func() (converter.SerializationContext, error) {
		var markerData localActivityMarkerData
		dc := converter.WithDataConverterSerializationContext(c.dataConverter, c.workflowContext())
		if err := dc.FromPayloads(data, &markerData); err != nil {
			return nil, err
		}
		return converter.ActivitySerializationContext{
			Namespace:    c.workflowInfo.Namespace,
			WorkflowID:   c.workflowInfo.WorkflowExecution.ID,
			WorkflowType: c.workflowInfo.WorkflowType.Name,
			ActivityType: markerData.ActivityType,
			TaskQueue:    c.workflowInfo.TaskQueueName,
			IsLocal:      true,
		}, nil
	})
}

// updateReferenceContexts returns, by protocol instance ID, the context of each update
// sent by a Nexus handler, whose outcome is encoded with the propagated Nexus context.
func updateReferenceContexts(protocols *protocol.Registry) map[string]converter.SerializationContext {
	var contexts map[string]converter.SerializationContext
	protocols.Each(func(instID string, inst protocol.Instance) {
		up, ok := inst.(*updateProtocol)
		if !ok {
			return
		}
		if up.nexusContext != nil {
			if contexts == nil {
				contexts = map[string]converter.SerializationContext{}
			}
			contexts[instID] = *up.nexusContext
		}
	})
	return contexts
}
