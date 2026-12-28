package extstore

import (
	"context"
	"fmt"
	"slices"

	commonpb "go.temporal.io/api/common/v1"
	"go.temporal.io/api/proxy"
	"google.golang.org/protobuf/proto"
)

// ReferenceCodec encodes and decodes storage reference payloads.
type ReferenceCodec interface {
	Encode(payloads []*commonpb.Payload) ([]*commonpb.Payload, error)
	Decode(payloads []*commonpb.Payload) ([]*commonpb.Payload, error)
}

// ReferenceCodecProvider returns the codec for the payloads being visited. The
// codec may depend on values carried in ctx, such as a serialization context.
type ReferenceCodecProvider func(ctx context.Context) ReferenceCodec

// HasReferenceMarker reports whether p carries the storage reference marker.
func HasReferenceMarker(p *commonpb.Payload) bool {
	return string(p.GetMetadata()[metadataReferenceMarker]) == "true"
}

type referenceEncodingVisitor struct {
	codecFor ReferenceCodecProvider
}

// NewReferenceEncodingVisitor returns a visitor that encodes storage reference
// payloads with the provided codec. It must run after the storage visitor.
func NewReferenceEncodingVisitor(codecFor ReferenceCodecProvider) PayloadVisitor {
	return &referenceEncodingVisitor{codecFor: codecFor}
}

// Visit returns codec failures as they are, because a codec failing on a
// reference fails like a codec failing on any other payload.
func (v *referenceEncodingVisitor) Visit(ctx *proxy.VisitPayloadsContext, payloads []*commonpb.Payload) ([]*commonpb.Payload, error) {
	var indices []int
	var references []*commonpb.Payload
	for i, p := range payloads {
		if IsStorageReference(p) {
			indices = append(indices, i)
			references = append(references, p)
		}
	}
	if len(references) == 0 {
		return payloads, nil
	}

	encoded, err := applyToEach(references, v.codecFor(ctx.Context).Encode)
	if err != nil {
		return nil, err
	}

	result := slices.Clone(payloads)
	for j, i := range indices {
		result[i] = WithReferenceDetails(encoded[j], references[j])
	}
	return result, nil
}

// WithReferenceDetails returns encoded, the payload that a codec made from the
// storage reference reference, with the reference marker. If encoded does not
// have ExternalPayloads, the result gets the ExternalPayloads of reference. A
// codec usually makes a new payload without the marker and without
// ExternalPayloads. The server reads the sizes of the stored payloads from
// ExternalPayloads.
//
// If encoded already has these details, WithReferenceDetails returns encoded.
// If not, it changes a copy and does not change encoded, because a codec can
// return the payload that it got. Other requests can use that payload at the
// same time.
func WithReferenceDetails(encoded, reference *commonpb.Payload) *commonpb.Payload {
	if HasReferenceMarker(encoded) && (len(encoded.ExternalPayloads) > 0 || len(reference.ExternalPayloads) == 0) {
		return encoded
	}
	encoded = proto.Clone(encoded).(*commonpb.Payload)
	if encoded.Metadata == nil {
		encoded.Metadata = map[string][]byte{}
	}
	encoded.Metadata[metadataReferenceMarker] = []byte("true")
	if len(encoded.ExternalPayloads) == 0 {
		encoded.ExternalPayloads = reference.ExternalPayloads
	}
	return encoded
}

type referenceDecodingVisitor struct {
	codecFor           ReferenceCodecProvider
	failWithoutStorage bool
}

// NewReferenceDecodingVisitor returns a visitor that decodes marked storage
// reference payloads with the provided codec. It must run before the retrieval
// visitor.
func NewReferenceDecodingVisitor(params StorageParameters, codecFor ReferenceCodecProvider) PayloadVisitor {
	return &referenceDecodingVisitor{codecFor: codecFor, failWithoutStorage: len(params.driverMap) == 0}
}

// NewReferenceOnlyDecodingVisitor returns a visitor that decodes marked storage
// reference payloads without requiring storage to be configured, for callers
// that return the references instead of retrieving them.
func NewReferenceOnlyDecodingVisitor(codecFor ReferenceCodecProvider) PayloadVisitor {
	return &referenceDecodingVisitor{codecFor: codecFor}
}

// Visit returns codec failures as they are, like the encoding visitor. Finding no
// storage configured, or a marked payload that does not decode to a reference, is
// a storage error.
func (v *referenceDecodingVisitor) Visit(ctx *proxy.VisitPayloadsContext, payloads []*commonpb.Payload) ([]*commonpb.Payload, error) {
	var indices []int
	var encoded []*commonpb.Payload
	for i, p := range payloads {
		if HasReferenceMarker(p) {
			indices = append(indices, i)
			encoded = append(encoded, p)
		}
	}
	if len(encoded) == 0 {
		return payloads, nil
	}
	if v.failWithoutStorage {
		return nil, &ExternalStorageError{err: errStorageNotConfigured}
	}

	// The marker and ExternalPayloads stay on the payload the codec decodes. A
	// codec must tolerate them, because codec servers receive payloads exactly as
	// they appear in history.
	decoded, err := applyToEach(encoded, v.codecFor(ctx.Context).Decode)
	if err != nil {
		return nil, err
	}

	result := slices.Clone(payloads)
	for j, i := range indices {
		d := decoded[j]
		if !IsStorageReference(d) {
			return nil, &ExternalStorageError{err: errReferenceNotDecoded}
		}
		if len(d.ExternalPayloads) == 0 {
			d.ExternalPayloads = payloads[i].ExternalPayloads
		}
		result[i] = d
	}
	return result, nil
}

// applyToEach runs apply on each payload separately, one at a time. A codec may
// return fewer payloads than it is given, so results from a batch could not be
// matched to the payloads that produced them.
func applyToEach(payloads []*commonpb.Payload, apply func([]*commonpb.Payload) ([]*commonpb.Payload, error)) ([]*commonpb.Payload, error) {
	results := make([]*commonpb.Payload, len(payloads))
	for i, p := range payloads {
		out, err := apply([]*commonpb.Payload{p})
		if err != nil {
			return nil, err
		}
		if len(out) != 1 {
			return nil, fmt.Errorf("received %d payloads from codec, expected 1", len(out))
		}
		results[i] = out[0]
	}
	return results, nil
}
