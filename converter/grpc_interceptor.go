package converter

import (
	"fmt"
	"slices"

	"google.golang.org/grpc"
	"google.golang.org/protobuf/proto"

	commonpb "go.temporal.io/api/common/v1"
	failurepb "go.temporal.io/api/failure/v1"
	"go.temporal.io/api/proxy"
	"go.temporal.io/sdk/internal/extstore"
)

// PayloadCodecGRPCClientInterceptorOptions holds interceptor options.
// Currently this is just the list of codecs to use.
type PayloadCodecGRPCClientInterceptorOptions struct {
	Codecs []PayloadCodec
}

// NewPayloadCodecGRPCClientInterceptor returns a GRPC Client Interceptor that will mimic the encoding
// that the SDK system would perform when configured with a matching EncodingDataConverter.
// When combining this with NewFailureGRPCClientInterceptor you should ensure that NewFailureGRPCClientInterceptor is
// before NewPayloadCodecGRPCClientInterceptor in the chain.
//
// If the codecs return one payload for each payload, the interceptor keeps the reference
// marker and the sizes in Payload.ExternalPayloads on each external storage reference. The SDK
// does the same when it encodes a reference. Clients, workers, and codec servers decode each
// reference as a single payload. For this reason, the codecs must encode each payload without
// data from the other payloads in the batch.
//
// If the codecs encode all of the payloads into one payload, the interceptor adds the
// Payload.ExternalPayloads of each external storage reference to that payload. It does not add
// the reference marker, because that payload does not decode to a single reference.
//
// Note: This approach does not support use cases that rely on the ContextAware DataConverter interface as
// workflow context is not available at the GRPC level.
func NewPayloadCodecGRPCClientInterceptor(options PayloadCodecGRPCClientInterceptorOptions) (grpc.UnaryClientInterceptor, error) {
	codecs := codecChain(options.Codecs)
	return proxy.NewPayloadVisitorInterceptor(proxy.PayloadVisitorInterceptorOptions{
		Outbound: &proxy.VisitPayloadsOptions{
			Visitor: func(vpc *proxy.VisitPayloadsContext, payloads []*commonpb.Payload) ([]*commonpb.Payload, error) {
				return encodeKeepingReferenceDetails(codecs, payloads)
			},
			SkipSearchAttributes: true,
		},
		Inbound: &proxy.VisitPayloadsOptions{
			Visitor: func(vpc *proxy.VisitPayloadsContext, payloads []*commonpb.Payload) ([]*commonpb.Payload, error) {
				return decodeKeepingReferenceDetails(codecs, payloads)
			},
			SkipSearchAttributes: true,
		},
	})
}

// encodeKeepingReferenceDetails encodes all of the payloads as one batch. If the
// codecs return one payload for each payload, WithReferenceDetails gives the
// reference marker and ExternalPayloads to the result of each storage reference.
// If the codecs return one payload for all of the payloads, that payload gets
// the ExternalPayloads of all of the storage references. The server adds the
// ExternalPayloads of all of the payloads in an event, so its totals stay
// correct. For other numbers of payloads, the result does not change.
//
// A codec can return the slice and the payloads that it got. A codec can also
// keep the slice and the payloads that it returns, for example in a cache.
// Other requests can use them at the same time. For this reason,
// encodeKeepingReferenceDetails and decodeKeepingReferenceDetails change only
// copies.
func encodeKeepingReferenceDetails(codecs codecChain, payloads []*commonpb.Payload) ([]*commonpb.Payload, error) {
	references := storageReferenceIndexes(payloads)
	result, err := codecs.Encode(payloads)
	if err != nil || len(references) == 0 {
		return result, err
	}
	switch len(result) {
	case len(payloads):
		result = slices.Clone(result)
		for _, i := range references {
			result[i] = extstore.WithReferenceDetails(result[i], payloads[i])
		}
	case 1:
		var sizes []*commonpb.Payload_ExternalPayloadDetails
		for _, i := range references {
			sizes = append(sizes, payloads[i].ExternalPayloads...)
		}
		if len(sizes) > 0 && len(result[0].ExternalPayloads) == 0 {
			packed := proto.Clone(result[0]).(*commonpb.Payload)
			packed.ExternalPayloads = sizes
			result = []*commonpb.Payload{packed}
		}
	}
	return result, nil
}

// decodeKeepingReferenceDetails decodes all of the payloads as one batch. If the
// codecs return one payload for each payload, withExternalPayloads gives the
// ExternalPayloads of each storage reference to the result at the same
// position. For other numbers of payloads, the result does not change.
func decodeKeepingReferenceDetails(codecs codecChain, payloads []*commonpb.Payload) ([]*commonpb.Payload, error) {
	references := storageReferenceIndexes(payloads)
	result, err := codecs.Decode(payloads)
	if err != nil || len(references) == 0 || len(result) != len(payloads) {
		return result, err
	}
	result = slices.Clone(result)
	for _, i := range references {
		result[i] = withExternalPayloads(result[i], payloads[i])
	}
	return result, nil
}

// storageReferenceIndexes returns the positions of the storage references in
// payloads.
func storageReferenceIndexes(payloads []*commonpb.Payload) []int {
	var references []int
	for i, p := range payloads {
		if extstore.HasReferenceMarker(p) || extstore.IsStorageReference(p) {
			references = append(references, i)
		}
	}
	return references
}

// withExternalPayloads returns a copy of decoded with the ExternalPayloads of
// encoded if decoded is a storage reference without ExternalPayloads. If not,
// it returns decoded. A codec can return the stored payload in place of the
// reference. A codec server with external storage does this. That payload must
// not get the ExternalPayloads of the reference.
func withExternalPayloads(decoded, encoded *commonpb.Payload) *commonpb.Payload {
	if len(decoded.ExternalPayloads) > 0 || len(encoded.ExternalPayloads) == 0 ||
		!(extstore.HasReferenceMarker(decoded) || extstore.IsStorageReference(decoded)) {
		return decoded
	}
	decoded = proto.Clone(decoded).(*commonpb.Payload)
	decoded.ExternalPayloads = encoded.ExternalPayloads
	return decoded
}

// NewFailureGRPCClientInterceptorOptions holds interceptor options.
type NewFailureGRPCClientInterceptorOptions struct {
	// DataConverter is optional. If not set the SDK's dataconverter will be used.
	DataConverter DataConverter
	// Whether to Encode attributes. The current implementation requires this be true.
	EncodeCommonAttributes bool
}

// NewFailureGRPCClientInterceptor returns a GRPC Client Interceptor that will mimic the encoding
// that the SDK system would perform when configured with a FailureConverter with the EncodeCommonAttributes option set.
// When combining this with NewPayloadCodecGRPCClientInterceptor you should ensure that NewFailureGRPCClientInterceptor is
// before NewPayloadCodecGRPCClientInterceptor in the chain.
func NewFailureGRPCClientInterceptor(options NewFailureGRPCClientInterceptorOptions) (grpc.UnaryClientInterceptor, error) {
	if !options.EncodeCommonAttributes {
		return nil, fmt.Errorf("EncodeCommonAttributes must be set for this interceptor to function")
	}

	dc := options.DataConverter
	if dc == nil {
		dc = GetDefaultDataConverter()
	}

	return proxy.NewFailureVisitorInterceptor(proxy.FailureVisitorInterceptorOptions{
		Outbound: &proxy.VisitFailuresOptions{
			Visitor: func(vpc *proxy.VisitFailuresContext, failure *failurepb.Failure) error {
				return EncodeCommonFailureAttributes(dc, failure)
			},
		},
		Inbound: &proxy.VisitFailuresOptions{
			Visitor: func(vpc *proxy.VisitFailuresContext, failure *failurepb.Failure) error {
				DecodeCommonFailureAttributes(dc, failure)

				return nil
			},
		},
	})
}
