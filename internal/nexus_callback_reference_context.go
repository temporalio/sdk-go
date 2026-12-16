package internal

import (
	"context"

	commonpb "go.temporal.io/api/common/v1"
	"go.temporal.io/api/notificationservice/v1"
	"go.temporal.io/api/proxy"
	"go.temporal.io/sdk/converter"
	"google.golang.org/protobuf/proto"
)

const (
	callbackSourceOperationContext    = "source-operation"
	callbackReceivingOperationContext = "receiving-operation"
)

type callbackReferenceContextKey struct{}

type callbackReferenceContexts map[proto.Message]converter.NexusSerializationContext

// nexusCallbackReferenceVisitor applies the generated field roles before the
// reference decoder fetches the payloads that NexGen will deserialize.
type nexusCallbackReferenceVisitor struct {
	*compositePayloadVisitor
	receiving converter.NexusSerializationContext
}

func (v *nexusCallbackReferenceVisitor) ContextHook(ctx context.Context, msg proto.Message) (context.Context, error) {
	if notification, ok := msg.(*notificationservice.OnCompleteRequest); ok {
		source, err := callbackSourceSerializationContext(notification)
		if err != nil {
			return nil, err
		}
		fields := make(callbackReferenceContexts)
		systemnexus_onCompleteRequestVisitDecodeContextFields(notification, func(role string, field proto.Message) {
			switch role {
			case callbackSourceOperationContext:
				fields[field] = source
			case callbackReceivingOperationContext:
				fields[field] = v.receiving
			}
		})
		ctx = context.WithValue(ctx, callbackReferenceContextKey{}, fields)
	}
	// A failure can contain payloads several messages deep. They inherit the
	// context of the failure field.
	ctx = callbackReferenceContext(ctx, msg)
	return v.compositePayloadVisitor.ContextHook(ctx, msg)
}

func (v *nexusCallbackReferenceVisitor) Visit(ctx *proxy.VisitPayloadsContext, payloads []*commonpb.Payload) ([]*commonpb.Payload, error) {
	// Direct Payload fields go straight to Visit without a ContextHook.
	if ctx.SinglePayloadRequired && len(payloads) == 1 {
		withContext := *ctx
		withContext.Context = callbackReferenceContext(ctx.Context, payloads[0])
		ctx = &withContext
	}
	return v.compositePayloadVisitor.Visit(ctx, payloads)
}

func callbackReferenceContext(ctx context.Context, field proto.Message) context.Context {
	fields, _ := ctx.Value(callbackReferenceContextKey{}).(callbackReferenceContexts)
	if sc, ok := fields[field]; ok {
		return withReferenceSerializationContext(ctx, sc)
	}
	return ctx
}
