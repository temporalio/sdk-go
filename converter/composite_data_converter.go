package converter

import (
	"fmt"

	commonpb "go.temporal.io/api/common/v1"
)

type (
	converterEntry struct {
		encoding  string
		converter PayloadConverter
	}

	// CompositeDataConverter applies PayloadConverters in specified order.
	CompositeDataConverter struct {
		payloadConverters map[string]PayloadConverter
		orderedConverters []converterEntry
	}
)

// NewCompositeDataConverter creates a new instance of CompositeDataConverter from an ordered list of PayloadConverters.
// Order is important here because during serialization the DataConverter will try the PayloadConverters in
// that order until a PayloadConverter returns non nil payload.
// The last PayloadConverter should always serialize the value (JSONPayloadConverter is a good candidate for it).
func NewCompositeDataConverter(payloadConverters ...PayloadConverter) DataConverter {
	dc := &CompositeDataConverter{
		payloadConverters: make(map[string]PayloadConverter, len(payloadConverters)),
		orderedConverters: make([]converterEntry, len(payloadConverters)),
	}

	for _, payloadConverter := range payloadConverters {
		dc.payloadConverters[payloadConverter.Encoding()] = payloadConverter
	}
	for i, payloadConverter := range payloadConverters {
		enc := payloadConverter.Encoding()
		dc.orderedConverters[i] = converterEntry{
			encoding:  enc,
			converter: dc.payloadConverters[enc],
		}
	}

	return dc
}

// ToPayloads converts a list of values.
func (dc *CompositeDataConverter) ToPayloads(values ...any) (*commonpb.Payloads, error) {
	if len(values) == 0 {
		return nil, nil
	}

	result := &commonpb.Payloads{Payloads: make([]*commonpb.Payload, len(values))}
	for i, value := range values {
		rawValue, ok := value.(RawValue)
		if ok {
			result.Payloads[i] = rawValue.Payload()
		} else {
			payload, err := dc.ToPayload(value)
			if err != nil {
				return nil, fmt.Errorf("values[%d]: %w", i, err)
			}

			result.Payloads[i] = payload
		}
	}

	return result, nil
}

// FromPayloads converts to a list of values of different types.
func (dc *CompositeDataConverter) FromPayloads(payloads *commonpb.Payloads, valuePtrs ...any) error {
	if payloads == nil {
		return nil
	}

	for i, payload := range payloads.GetPayloads() {
		if i >= len(valuePtrs) {
			break
		}
		rawValue, ok := valuePtrs[i].(*RawValue)
		if ok {
			*rawValue = NewRawValue(payload)
		} else {
			err := dc.FromPayload(payload, valuePtrs[i])
			if err != nil {
				return fmt.Errorf("payload item %d: %w", i, err)
			}
		}
	}

	return nil
}

// ToPayload converts single value to payload.
func (dc *CompositeDataConverter) ToPayload(value any) (*commonpb.Payload, error) {
	rawValue, ok := value.(RawValue)
	if ok {
		return rawValue.Payload(), nil
	}

	for i := range dc.orderedConverters {
		payload, err := dc.orderedConverters[i].converter.ToPayload(value)
		if err != nil {
			return nil, err
		}
		if payload != nil {
			return payload, nil
		}
	}

	return nil, fmt.Errorf("value: %v of type: %T: %w", value, value, ErrUnableToFindConverter)
}

// FromPayload converts single value from payload.
func (dc *CompositeDataConverter) FromPayload(payload *commonpb.Payload, valuePtr any) error {
	if payload == nil {
		return nil
	}

	rawValue, ok := valuePtr.(*RawValue)
	if ok {
		*rawValue = NewRawValue(payload)
		return nil
	}

	payloadConverter, err := dc.payloadConverter(payload)
	if err != nil {
		return err
	}

	return payloadConverter.FromPayload(payload, valuePtr)
}

// ToString converts payload object into human readable string.
func (dc *CompositeDataConverter) ToString(payload *commonpb.Payload) string {
	if payload == nil {
		return ""
	}

	payloadConverter, err := dc.payloadConverter(payload)
	if err != nil {
		return err.Error()
	}

	return payloadConverter.ToString(payload)
}

// ToStrings converts payloads object into human readable strings.
func (dc *CompositeDataConverter) ToStrings(payloads *commonpb.Payloads) []string {
	if payloads == nil {
		return nil
	}

	ps := payloads.GetPayloads()
	if len(ps) == 0 {
		return nil
	}

	result := make([]string, len(ps))
	for i, payload := range ps {
		result[i] = dc.ToString(payload)
	}

	return result
}

func (dc *CompositeDataConverter) payloadConverter(payload *commonpb.Payload) (PayloadConverter, error) {
	metadata := payload.GetMetadata()
	if metadata == nil {
		return nil, ErrMetadataIsNotSet
	}

	e, ok := metadata[MetadataEncoding]
	if !ok {
		return nil, ErrEncodingIsNotSet
	}

	if len(dc.orderedConverters) <= 8 {
		for i := range dc.orderedConverters {
			if string(e) == dc.orderedConverters[i].encoding {
				return dc.orderedConverters[i].converter, nil
			}
		}
		return nil, fmt.Errorf("encoding %s: %w", e, ErrEncodingIsNotSupported)
	}

	payloadConverter, ok := dc.payloadConverters[string(e)]
	if !ok {
		return nil, fmt.Errorf("encoding %s: %w", e, ErrEncodingIsNotSupported)
	}

	return payloadConverter, nil
}
