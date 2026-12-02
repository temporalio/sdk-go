package internal

import (
	"context"

	commonpb "go.temporal.io/api/common/v1"
	"go.temporal.io/api/proxy"
	"google.golang.org/protobuf/proto"

	"go.temporal.io/sdk/converter"
	"go.temporal.io/sdk/internal/extstore"
)

type referenceSerializationContextKey struct{}

// noReferenceSerializationContext marks references encoded and decoded without a
// serialization context, inside a message whose other payloads have one.
type noReferenceSerializationContext struct{}

// withReferenceSerializationContext's sc must be the context used to encode the
// values the visited references replace.
func withReferenceSerializationContext(ctx context.Context, sc converter.SerializationContext) context.Context {
	return context.WithValue(ctx, referenceSerializationContextKey{}, sc)
}

// referenceSerializationContextFunc computes a reference's serialization context when
// learning it costs a codec call, so the cost is only paid when a reference exists.
type referenceSerializationContextFunc func() (converter.SerializationContext, error)

// withLazyReferenceSerializationContext is withReferenceSerializationContext for a
// context that is computed only if a reference is encoded or decoded.
func withLazyReferenceSerializationContext(ctx context.Context, sc referenceSerializationContextFunc) context.Context {
	return context.WithValue(ctx, referenceSerializationContextKey{}, sc)
}

func newReferenceCodecProvider(dc converter.DataConverter) extstore.ReferenceCodecProvider {
	if dc == nil {
		dc = converter.GetDefaultDataConverter()
	}
	return func(ctx context.Context) extstore.ReferenceCodec {
		contextDC := WithContext(ctx, dc)
		switch sc := ctx.Value(referenceSerializationContextKey{}).(type) {
		case converter.SerializationContext:
			contextDC = converter.WithDataConverterSerializationContext(contextDC, sc)
		case referenceSerializationContextFunc:
			return lazyContextReferenceCodec{dataConverter: contextDC, serializationContext: sc}
		case noReferenceSerializationContext:
		}
		return dataConverterReferenceCodec{dataConverter: contextDC}
	}
}

// lazyContextReferenceCodec binds its serialization context on first use.
type lazyContextReferenceCodec struct {
	dataConverter        converter.DataConverter
	serializationContext referenceSerializationContextFunc
}

func (c lazyContextReferenceCodec) bound() (dataConverterReferenceCodec, error) {
	sc, err := c.serializationContext()
	if err != nil {
		return dataConverterReferenceCodec{}, err
	}
	return dataConverterReferenceCodec{
		dataConverter: converter.WithDataConverterSerializationContext(c.dataConverter, sc),
	}, nil
}

func (c lazyContextReferenceCodec) Encode(payloads []*commonpb.Payload) ([]*commonpb.Payload, error) {
	codec, err := c.bound()
	if err != nil {
		return nil, err
	}
	return codec.Encode(payloads)
}

func (c lazyContextReferenceCodec) Decode(payloads []*commonpb.Payload) ([]*commonpb.Payload, error) {
	codec, err := c.bound()
	if err != nil {
		return nil, err
	}
	return codec.Decode(payloads)
}

// dataConverterReferenceCodec runs references through a DataConverter as raw
// values, which skips payload conversion but still applies its codecs.
type dataConverterReferenceCodec struct {
	dataConverter converter.DataConverter
}

func (c dataConverterReferenceCodec) Encode(payloads []*commonpb.Payload) ([]*commonpb.Payload, error) {
	values := make([]any, len(payloads))
	for i, p := range payloads {
		values[i] = converter.NewRawValue(p)
	}
	encoded, err := c.dataConverter.ToPayloads(values...)
	if err != nil {
		return nil, err
	}
	return encoded.GetPayloads(), nil
}

func (c dataConverterReferenceCodec) Decode(payloads []*commonpb.Payload) ([]*commonpb.Payload, error) {
	rawValues := make([]converter.RawValue, len(payloads))
	valuePtrs := make([]any, len(payloads))
	for i := range rawValues {
		valuePtrs[i] = &rawValues[i]
	}
	if err := c.dataConverter.FromPayloads(&commonpb.Payloads{Payloads: payloads}, valuePtrs...); err != nil {
		return nil, err
	}
	decoded := make([]*commonpb.Payload, len(rawValues))
	for i, v := range rawValues {
		decoded[i] = v.Payload()
	}
	return decoded, nil
}

func newInboundPayloadVisitor(dc converter.DataConverter, params extstore.StorageParameters) PayloadVisitor {
	return newCompositePayloadVisitor(
		extstore.NewReferenceDecodingVisitor(params, newReferenceCodecProvider(dc)),
		extstore.NewExternalRetrievalVisitor(params),
	)
}

func newOutboundStorageVisitor(dc converter.DataConverter, params extstore.StorageParameters) PayloadVisitor {
	if !params.WritesEncodedReferences() {
		return extstore.NewExternalStorageVisitor(params)
	}
	return newCompositePayloadVisitor(
		extstore.NewExternalStorageVisitor(params),
		extstore.NewReferenceEncodingVisitor(newReferenceCodecProvider(dc)),
	)
}

// referenceContextVisitor sets the serialization context of the references in
// each message that contextFor recognizes. contextFor returns a nil context for
// messages whose payloads have none. The visitor's data converter must not be
// bound to a serialization context.
type referenceContextVisitor struct {
	inner      PayloadVisitor
	contextFor func(proto.Message) (converter.SerializationContext, bool)
}

var (
	_ PayloadVisitorWithContextHook  = (*referenceContextVisitor)(nil)
	_ PayloadVisitorWithMessageLimit = (*referenceContextVisitor)(nil)
)

// newFixedReferenceContextVisitor encodes every reference inner visits with sc.
func newFixedReferenceContextVisitor(inner PayloadVisitor, sc converter.SerializationContext) PayloadVisitor {
	if inner == nil {
		return nil
	}
	return &referenceContextVisitor{
		inner:      inner,
		contextFor: func(proto.Message) (converter.SerializationContext, bool) { return sc, true },
	}
}

func (v *referenceContextVisitor) Visit(ctx *proxy.VisitPayloadsContext, payloads []*commonpb.Payload) ([]*commonpb.Payload, error) {
	return v.inner.Visit(ctx, payloads)
}

func (v *referenceContextVisitor) WithMessageLimit(ctx context.Context) context.Context {
	if limited, ok := v.inner.(PayloadVisitorWithMessageLimit); ok {
		return limited.WithMessageLimit(ctx)
	}
	return ctx
}

func (v *referenceContextVisitor) ContextHook(ctx context.Context, msg proto.Message) (context.Context, error) {
	if sc, ok := v.contextFor(msg); ok {
		if sc == nil {
			ctx = context.WithValue(ctx, referenceSerializationContextKey{}, noReferenceSerializationContext{})
		} else {
			ctx = withReferenceSerializationContext(ctx, sc)
		}
	}
	if hookVisitor, ok := v.inner.(PayloadVisitorWithContextHook); ok {
		return hookVisitor.ContextHook(ctx, msg)
	}
	return ctx, nil
}
