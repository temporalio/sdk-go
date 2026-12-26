// The MIT License
//
// Copyright (c) 2020 Temporal Technologies Inc.  All rights reserved.
//
// Copyright (c) 2020 Uber Technologies, Inc.
//
// Permission is hereby granted, free of charge, to any person obtaining a copy
// of this software and associated documentation files (the "Software"), to deal
// in the Software without restriction, including without limitation the rights
// to use, copy, modify, merge, publish, distribute, sublicense, and/or sell
// copies of the Software, and to permit persons to whom the Software is
// furnished to do so, subject to the following conditions:
//
// The above copyright notice and this permission notice shall be included in
// all copies or substantial portions of the Software.
//
// THE SOFTWARE IS PROVIDED "AS IS", WITHOUT WARRANTY OF ANY KIND, EXPRESS OR
// IMPLIED, INCLUDING BUT NOT LIMITED TO THE WARRANTIES OF MERCHANTABILITY,
// FITNESS FOR A PARTICULAR PURPOSE AND NONINFRINGEMENT. IN NO EVENT SHALL THE
// AUTHORS OR COPYRIGHT HOLDERS BE LIABLE FOR ANY CLAIM, DAMAGES OR OTHER
// LIABILITY, WHETHER IN AN ACTION OF CONTRACT, TORT OR OTHERWISE, ARISING FROM,
// OUT OF OR IN CONNECTION WITH THE SOFTWARE OR THE USE OR OTHER DEALINGS IN
// THE SOFTWARE.

package converter

import (
	"fmt"
	"testing"

	"github.com/stretchr/testify/require"
	commonpb "go.temporal.io/api/common/v1"
	enumspb "go.temporal.io/api/enums/v1"
	historypb "go.temporal.io/api/history/v1"
	"google.golang.org/protobuf/proto"
)

func TestRawValueCompositeDataConverter(t *testing.T) {
	require := require.New(t)

	defaultConv := GetDefaultDataConverter()
	origPayload, err := defaultConv.ToPayload("test raw value")
	require.NoError(err)
	raw := NewRawValue(origPayload)

	// To/FromPayload
	payload, err := defaultConv.ToPayload(raw)
	require.NoError(err)
	require.True(proto.Equal(raw.Payload(), payload))

	var decodedRV RawValue
	err = defaultConv.FromPayload(payload, &decodedRV)
	require.NoError(err)

	require.True(proto.Equal(origPayload, decodedRV.Payload()))

	// To/FromPayloads
	payloads, err := defaultConv.ToPayloads(raw)
	require.NoError(err)
	require.Len(payloads.Payloads, 1)
	require.True(proto.Equal(origPayload, payloads.Payloads[0]))

	err = defaultConv.FromPayloads(payloads, &decodedRV)
	require.NoError(err)

	// Confirm the payload inside RawValue matches original
	require.True(proto.Equal(origPayload, decodedRV.Payload()))
}

func TestCompositeDataConverter_MixedValues(t *testing.T) {
	require := require.New(t)
	defaultConv := GetDefaultDataConverter()

	s := "test string"
	i := 42
	f := 3.14
	b := []byte("raw bytes")
	origPayload, err := defaultConv.ToPayload("test raw value")
	require.NoError(err)
	raw := NewRawValue(origPayload)

	payloads, err := defaultConv.ToPayloads(s, i, f, b, raw)
	require.NoError(err)
	require.Equal(5, len(payloads.Payloads))

	var outString string
	var outInt int
	var outFloat float64
	var outBytes []byte
	var outRaw RawValue

	err = defaultConv.FromPayloads(payloads, &outString, &outInt, &outFloat, &outBytes, &outRaw)
	require.NoError(err)

	require.Equal(s, outString)
	require.Equal(i, outInt)
	require.Equal(f, outFloat)
	require.Equal(b, outBytes)
	require.True(proto.Equal(origPayload, outRaw.Payload()))
}

type stubPayloadConverter struct {
	enc string
	tag string
}

func (s stubPayloadConverter) ToPayload(value any) (*commonpb.Payload, error) {
	str, ok := value.(string)
	if !ok || str != s.tag {
		return nil, nil
	}
	return newPayload([]byte(s.tag), s), nil
}

func (s stubPayloadConverter) FromPayload(payload *commonpb.Payload, valuePtr any) error {
	ptr, ok := valuePtr.(*string)
	if !ok {
		return ErrUnableToDecode
	}
	*ptr = s.tag + ":" + string(payload.GetData())
	return nil
}

func (s stubPayloadConverter) ToString(payload *commonpb.Payload) string {
	return s.tag + ":" + string(payload.GetData())
}

func (s stubPayloadConverter) Encoding() string {
	return s.enc
}

func TestCompositeDataConverter_EdgeCases(t *testing.T) {
	t.Parallel()

	// Zero-value CompositeDataConverter.
	emptyDC := &CompositeDataConverter{}
	_, err := emptyDC.ToPayload("x")
	require.ErrorIs(t, err, ErrUnableToFindConverter)

	var out string
	err = emptyDC.FromPayload(&commonpb.Payload{Metadata: map[string][]byte{MetadataEncoding: []byte("custom")}}, &out)
	require.ErrorIs(t, err, ErrEncodingIsNotSupported)

	// Missing metadata, missing encoding, and empty ToStrings.
	defaultDC := GetDefaultDataConverter()
	require.ErrorIs(t, defaultDC.FromPayload(&commonpb.Payload{}, &out), ErrMetadataIsNotSet)
	require.ErrorIs(t, defaultDC.FromPayload(&commonpb.Payload{Metadata: map[string][]byte{}}, &out), ErrEncodingIsNotSet)
	require.Contains(t, defaultDC.ToString(&commonpb.Payload{}), ErrMetadataIsNotSet.Error())
	require.Nil(t, defaultDC.ToStrings(nil))
	require.Nil(t, defaultDC.ToStrings(&commonpb.Payloads{}))

	// Duplicate encodings preserve last-registered converter semantics.
	dupDC := NewCompositeDataConverter(
		stubPayloadConverter{enc: "dup", tag: "first"},
		stubPayloadConverter{enc: "dup", tag: "second"},
	)
	p, err := dupDC.ToPayload("second")
	require.NoError(t, err)
	require.NoError(t, dupDC.FromPayload(p, &out))
	require.Equal(t, "second:second", out)

	// More than 8 converters uses the map lookup path.
	converters := make([]PayloadConverter, 10)
	for i := range converters {
		converters[i] = stubPayloadConverter{
			enc: fmt.Sprintf("custom/%d", i),
			tag: fmt.Sprintf("tag-%d", i),
		}
	}
	largeDC := NewCompositeDataConverter(converters...)
	pLast, err := largeDC.ToPayload("tag-9")
	require.NoError(t, err)
	require.NoError(t, largeDC.FromPayload(pLast, &out))
	require.Equal(t, "tag-9:tag-9", out)
	require.Equal(t, "tag-9:tag-9", largeDC.ToString(pLast))

	err = largeDC.FromPayload(&commonpb.Payload{Metadata: map[string][]byte{MetadataEncoding: []byte("unknown")}}, &out)
	require.ErrorIs(t, err, ErrEncodingIsNotSupported)
}

func BenchmarkProtoConvertersNonProtoMiss(b *testing.B) {
	protoPC := NewProtoPayloadConverter()
	protoJSONPC := NewProtoJSONPayloadConverter()

	var (
		strAny   any = "hello world"
		smallAny any = testStruct{Name: "order-123", Age: 42}
		largeAny any = largeTestStruct{}
	)

	cases := []struct {
		name string
		pc   PayloadConverter
		val  any
	}{
		{name: "ProtoJSON/string", pc: protoJSONPC, val: strAny},
		{name: "ProtoJSON/small_struct", pc: protoJSONPC, val: smallAny},
		{name: "ProtoJSON/large_struct", pc: protoJSONPC, val: largeAny},
		{name: "Proto/small_struct", pc: protoPC, val: smallAny},
		{name: "Proto/large_struct", pc: protoPC, val: largeAny},
	}

	for _, tc := range cases {
		b.Run(tc.name, func(b *testing.B) {
			b.ReportAllocs()
			for b.Loop() {
				p, err := tc.pc.ToPayload(tc.val)
				if err != nil || p != nil {
					b.Fatalf("unexpected result: p=%v err=%v", p, err)
				}
			}
		})
	}
}

func BenchmarkDefaultDataConverterToPayload(b *testing.B) {
	dc := GetDefaultDataConverter()
	small := testStruct{Name: "order-123", Age: 42}
	large := largeTestStruct{}
	large.Header[0] = "alpha"
	large.Meta[0] = small

	var (
		smallAny any = small
		largeAny any = large
	)
	batchSmall := []any{small, small, small, small, small, small, small, small}
	batchLarge := []any{large, large, large, large}

	b.Run("small_struct", func(b *testing.B) {
		b.ReportAllocs()
		for b.Loop() {
			if _, err := dc.ToPayload(smallAny); err != nil {
				b.Fatal(err)
			}
		}
	})
	b.Run("large_struct", func(b *testing.B) {
		b.ReportAllocs()
		for b.Loop() {
			if _, err := dc.ToPayload(largeAny); err != nil {
				b.Fatal(err)
			}
		}
	})
	b.Run("batch_8x_small_struct", func(b *testing.B) {
		b.ReportAllocs()
		for b.Loop() {
			if _, err := dc.ToPayloads(batchSmall...); err != nil {
				b.Fatal(err)
			}
		}
	})
	b.Run("batch_4x_large_struct", func(b *testing.B) {
		b.ReportAllocs()
		for b.Loop() {
			if _, err := dc.ToPayloads(batchLarge...); err != nil {
				b.Fatal(err)
			}
		}
	})
}

func BenchmarkDefaultDataConverterFromPayload(b *testing.B) {
	dc := GetDefaultDataConverter()
	protoPC := NewProtoPayloadConverter()

	rawBytes := []byte("hello temporal binary payload")
	wt := &commonpb.WorkflowType{Name: "OrderWorkflow"}
	histEvent := &historypb.HistoryEvent{
		EventId:   1978,
		EventType: enumspb.EVENT_TYPE_WORKFLOW_TASK_TIMED_OUT,
		Attributes: &historypb.HistoryEvent_WorkflowTaskTimedOutEventAttributes{
			WorkflowTaskTimedOutEventAttributes: &historypb.WorkflowTaskTimedOutEventAttributes{
				ScheduledEventId: 2,
				TimeoutType:      enumspb.TIMEOUT_TYPE_SCHEDULE_TO_START,
			},
		},
	}

	pBytes, err := dc.ToPayload(rawBytes)
	if err != nil {
		b.Fatal(err)
	}
	pNil, err := dc.ToPayload(nil)
	if err != nil {
		b.Fatal(err)
	}
	pWtBin, err := protoPC.ToPayload(wt)
	if err != nil {
		b.Fatal(err)
	}
	pHistBin, err := protoPC.ToPayload(histEvent)
	if err != nil {
		b.Fatal(err)
	}
	pBatchBytes, err := dc.ToPayloads(rawBytes, rawBytes, rawBytes, rawBytes, rawBytes, rawBytes, rawBytes, rawBytes)
	if err != nil {
		b.Fatal(err)
	}

	b.Run("bytes", func(b *testing.B) {
		var out []byte
		b.ReportAllocs()
		for b.Loop() {
			if err := dc.FromPayload(pBytes, &out); err != nil {
				b.Fatal(err)
			}
		}
	})
	b.Run("batch_8x_bytes", func(b *testing.B) {
		var b0, b1, b2, b3, b4, b5, b6, b7 []byte
		ptrs := []any{&b0, &b1, &b2, &b3, &b4, &b5, &b6, &b7}
		b.ReportAllocs()
		for b.Loop() {
			if err := dc.FromPayloads(pBatchBytes, ptrs...); err != nil {
				b.Fatal(err)
			}
		}
	})
	b.Run("nil_into_large_struct", func(b *testing.B) {
		var out largeTestStruct
		b.ReportAllocs()
		for b.Loop() {
			if err := dc.FromPayload(pNil, &out); err != nil {
				b.Fatal(err)
			}
		}
	})
	b.Run("proto_bin_workflow_type", func(b *testing.B) {
		var out commonpb.WorkflowType
		b.ReportAllocs()
		for b.Loop() {
			if err := dc.FromPayload(pWtBin, &out); err != nil {
				b.Fatal(err)
			}
		}
	})
	b.Run("proto_bin_history_event", func(b *testing.B) {
		var out historypb.HistoryEvent
		b.ReportAllocs()
		for b.Loop() {
			if err := dc.FromPayload(pHistBin, &out); err != nil {
				b.Fatal(err)
			}
		}
	})
}
