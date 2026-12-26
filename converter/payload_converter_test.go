package converter

import (
	"errors"
	"strings"
	"sync"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	commonpb "go.temporal.io/api/common/v1"
	enumspb "go.temporal.io/api/enums/v1"
	historypb "go.temporal.io/api/history/v1"
	"google.golang.org/protobuf/proto"
	"google.golang.org/protobuf/reflect/protoreflect"
)

type testStruct struct {
	Name string
	Age  int
}

func TestProtoJsonPayloadConverter_Google(t *testing.T) {
	pc := NewProtoJSONPayloadConverter()

	wt := &historypb.HistoryEvent{
		EventId:   1978,
		EventType: enumspb.EVENT_TYPE_WORKFLOW_TASK_TIMED_OUT,
		Attributes: &historypb.HistoryEvent_WorkflowTaskTimedOutEventAttributes{WorkflowTaskTimedOutEventAttributes: &historypb.WorkflowTaskTimedOutEventAttributes{
			ScheduledEventId: 2,
			TimeoutType:      enumspb.TIMEOUT_TYPE_SCHEDULE_TO_START,
		}}}
	payload, err := pc.ToPayload(wt)
	require.NoError(t, err)
	wt2 := &historypb.HistoryEvent{}
	err = pc.FromPayload(payload, &wt2)
	require.NoError(t, err)
	assert.Equal(t, int64(1978), wt2.EventId)

	var wt3 *historypb.HistoryEvent
	err = pc.FromPayload(payload, &wt3)
	require.NoError(t, err)
	assert.Equal(t, int64(1978), wt3.EventId)

	var wt4 historypb.HistoryEvent
	err = pc.FromPayload(payload, &wt4)
	require.NoError(t, err)
	assert.Equal(t, int64(1978), wt3.EventId)

	s := pc.ToString(payload)
	assert.JSONEq(t, `{"eventId":"1978","eventType":"EVENT_TYPE_WORKFLOW_TASK_TIMED_OUT","workflowTaskTimedOutEventAttributes":{"scheduledEventId":"2","timeoutType":"TIMEOUT_TYPE_SCHEDULE_TO_START"}}`, s)

	// Add additional field to payload data
	payload.Data = []byte(`{"eventId":"1978","eventType":"EVENT_TYPE_WORKFLOW_TASK_TIMED_OUT","workflowTaskTimedOutEventAttributes":{"scheduledEventId":"2","timeoutType":"TIMEOUT_TYPE_SCHEDULE_TO_START"},"newField":"newValue"}`)
	// Should fail, unknown field
	wt5 := &Gogo{}
	err = pc.FromPayload(payload, &wt5)
	require.Error(t, err)

	// Shouldn't fail, unknown fields are allowed
	pc = NewProtoJSONPayloadConverterWithOptions(ProtoJSONPayloadConverterOptions{
		AllowUnknownFields: true,
	})
	wt6 := &Gogo{}
	err = pc.FromPayload(payload, &wt6)
	require.NoError(t, err)
}

func TestProtoJsonPayloadConverter_Gogo(t *testing.T) {
	pc := NewProtoJSONPayloadConverter()

	wt := &Gogo{
		Name:     "qwe",
		Birthday: 12,
		Type:     Typegogo_TYPEGOGO_R,
		Values:   &Gogo_ValueS{ValueS: "asd"},
	}
	payload, err := pc.ToPayload(wt)
	require.NoError(t, err)
	wt2 := &Gogo{}
	err = pc.FromPayload(payload, &wt2)
	require.NoError(t, err)
	assert.Equal(t, "qwe", wt2.Name)
	assert.Equal(t, int64(12), wt2.Birthday)

	var wt3 *Gogo
	err = pc.FromPayload(payload, &wt3)
	require.NoError(t, err)
	assert.Equal(t, "qwe", wt3.Name)
	assert.Equal(t, int64(12), wt3.Birthday)

	var wt4 Gogo
	err = pc.FromPayload(payload, &wt4)
	require.NoError(t, err)
	assert.Equal(t, "qwe", wt4.Name)
	assert.Equal(t, int64(12), wt4.Birthday)

	s := pc.ToString(payload)
	assert.Equal(t, `{"name":"qwe","birthday":"12","type":"TYPEGOGO_R","valueS":"asd"}`, strings.Replace(s, " ", "", -1))

	// Add additional field to payload data
	payload.Data = []byte(`{"name":"qwe","birthday":"12","type":"TYPEGOGO_R","valueS":"asd","newField":"newValue"}`)
	// Should fail, unknown field
	wt5 := &Gogo{}
	err = pc.FromPayload(payload, &wt5)
	require.Error(t, err)

	// Shouldn't fail, unknown fields are allowed
	pc = NewProtoJSONPayloadConverterWithOptions(ProtoJSONPayloadConverterOptions{
		AllowUnknownFields: true,
	})
	wt6 := &Gogo{}
	err = pc.FromPayload(payload, &wt6)
	require.NoError(t, err)
}

func TestProtoPayloadConverter_Google(t *testing.T) {
	pc := NewProtoPayloadConverter()

	wt := &historypb.HistoryEvent{
		EventId:   1978,
		EventType: enumspb.EVENT_TYPE_WORKFLOW_TASK_TIMED_OUT,
		Attributes: &historypb.HistoryEvent_WorkflowTaskTimedOutEventAttributes{WorkflowTaskTimedOutEventAttributes: &historypb.WorkflowTaskTimedOutEventAttributes{
			ScheduledEventId: 2,
			TimeoutType:      enumspb.TIMEOUT_TYPE_SCHEDULE_TO_START,
		}}}
	payload, err := pc.ToPayload(wt)
	require.NoError(t, err)
	wt2 := &historypb.HistoryEvent{}
	err = pc.FromPayload(payload, &wt2)
	require.NoError(t, err)
	assert.Equal(t, int64(1978), wt2.EventId)

	var wt3 *historypb.HistoryEvent
	err = pc.FromPayload(payload, &wt3)
	require.NoError(t, err)
	assert.Equal(t, int64(1978), wt3.EventId)

	var wt4 historypb.HistoryEvent
	err = pc.FromPayload(payload, &wt4)
	require.NoError(t, err)
	assert.Equal(t, int64(1978), wt4.EventId)

	s := pc.ToString(payload)
	assert.Equal(t, "CLoPGAhqBAgCGAI", s)
	assert.Equal(t, "temporal.api.history.v1.HistoryEvent", string(payload.Metadata[MetadataMessageType]))
}

func TestProtoPayloadConverter_Gogo(t *testing.T) {
	pc := NewProtoPayloadConverter()

	wt := &Gogo{
		Name:     "qwe",
		Birthday: 12,
		Type:     Typegogo_TYPEGOGO_R,
		Values:   &Gogo_ValueS{ValueS: "asd"},
	}
	payload, err := pc.ToPayload(wt)
	require.NoError(t, err)
	wt2 := &Gogo{}
	err = pc.FromPayload(payload, &wt2)
	require.NoError(t, err)
	assert.Equal(t, "qwe", wt2.Name)

	var wt3 *Gogo
	err = pc.FromPayload(payload, &wt3)
	require.NoError(t, err)
	assert.Equal(t, "qwe", wt3.Name)

	var wt4 Gogo
	err = pc.FromPayload(payload, &wt4)
	require.NoError(t, err)
	assert.Equal(t, "qwe", wt4.Name)

	s := pc.ToString(payload)
	assert.Equal(t, "CgNxd2UQDDgBQgNhc2Q", s)
	assert.Equal(t, "temporal.sdk.converter.Gogo", string(payload.Metadata[MetadataMessageType]))
}

func TestJsonPayloadConverter(t *testing.T) {
	pc := NewJSONPayloadConverter()

	wt := testStruct{Name: "qwe"}
	payload, err := pc.ToPayload(wt)
	require.NoError(t, err)
	wt2 := testStruct{}
	err = pc.FromPayload(payload, &wt2)
	require.NoError(t, err)
	assert.Equal(t, "qwe", wt2.Name)

	var wt3 *testStruct
	err = pc.FromPayload(payload, &wt3)
	require.NoError(t, err)
	assert.Equal(t, "qwe", wt3.Name)

	var wt4 testStruct
	err = pc.FromPayload(payload, &wt4)
	require.NoError(t, err)
	assert.Equal(t, "qwe", wt4.Name)

	s := pc.ToString(payload)
	assert.Equal(t, `{"Name":"qwe","Age":0}`, s)
}

func TestProtoJsonPayloadConverter_Nil(t *testing.T) {
	pc := NewProtoJSONPayloadConverter()

	var wt1 *Gogo
	payload, err := pc.ToPayload(wt1)
	require.NoError(t, err)
	assert.Equal(t, "null", string(payload.Data))

	wt1 = &Gogo{Name: "qwe"}
	err = pc.FromPayload(payload, &wt1)
	require.NoError(t, err)
	assert.Nil(t, wt1)

	var wt2 *commonpb.WorkflowType
	payload, err = pc.ToPayload(wt2)
	require.NoError(t, err)
	assert.Equal(t, "null", string(payload.Data))

	wt2 = &commonpb.WorkflowType{Name: "qwe"}
	err = pc.FromPayload(payload, &wt2)
	require.NoError(t, err)
	assert.Nil(t, wt2)

	var wt3 any
	payload, err = pc.ToPayload(wt3)
	require.NoError(t, err)
	assert.Equal(t, "null", string(payload.Data))

	wt3 = 123
	err = pc.FromPayload(payload, &wt3)
	require.NoError(t, err)
	assert.Nil(t, wt3)

	var wt4 *any
	payload, err = pc.ToPayload(wt4)
	require.NoError(t, err)
	assert.Equal(t, "null", string(payload.Data))

	i := any(123)
	wt4 = &i
	err = pc.FromPayload(payload, &wt4)
	require.NoError(t, err)
	assert.Nil(t, wt4)
}

func TestJsonPayloadConverter_Nil(t *testing.T) {
	pc := NewJSONPayloadConverter()

	var wt1 *testStruct
	payload, err := pc.ToPayload(wt1)
	require.NoError(t, err)
	assert.Equal(t, "null", string(payload.Data))

	wt1 = &testStruct{Name: "qwe"}
	err = pc.FromPayload(payload, &wt1)
	require.NoError(t, err)
	assert.Nil(t, wt1)

	var wt3 any
	payload, err = pc.ToPayload(wt3)
	require.NoError(t, err)
	assert.Equal(t, "null", string(payload.Data))

	wt3 = 123
	err = pc.FromPayload(payload, &wt3)
	require.NoError(t, err)
	assert.Nil(t, wt3)

	var wt4 *any
	payload, err = pc.ToPayload(wt4)
	require.NoError(t, err)
	assert.Equal(t, "null", string(payload.Data))

	i := any(123)
	wt4 = &i
	err = pc.FromPayload(payload, &wt4)
	require.NoError(t, err)
	assert.Nil(t, wt4)
}

func TestNilPayloadConverter(t *testing.T) {
	pc := NewNilPayloadConverter()

	var wt1 *testStruct
	payload, err := pc.ToPayload(wt1)
	require.NoError(t, err)
	assert.Nil(t, payload.Data)

	wt1 = &testStruct{Name: "qwe"}
	err = pc.FromPayload(payload, &wt1)
	require.NoError(t, err)
	assert.Nil(t, wt1)

	var wt3 any
	payload, err = pc.ToPayload(wt3)
	require.NoError(t, err)
	assert.Nil(t, payload.Data)

	wt3 = 123
	err = pc.FromPayload(payload, &wt3)
	require.NoError(t, err)
	assert.Nil(t, wt3)

	var wt4 *any
	payload, err = pc.ToPayload(wt4)
	require.NoError(t, err)
	assert.Nil(t, payload.Data)

	i := any(123)
	wt4 = &i
	err = pc.FromPayload(payload, &wt4)
	require.NoError(t, err)
	assert.Nil(t, wt4)
}

func TestProtoPayloadConverter_WithOptions(t *testing.T) {
	pc := NewProtoPayloadConverterWithOptions(ProtoPayloadConverterOptions{ExcludeProtobufMessageTypes: true})

	wt := commonpb.WorkflowType{Name: "qwe"}
	payload, err := pc.ToPayload(&wt)
	require.NoError(t, err)

	_, ok := payload.Metadata[MetadataMessageType]
	assert.False(t, ok)
}

func TestProtoJSONPayloadConverter_WithOptions(t *testing.T) {
	pc := NewProtoJSONPayloadConverterWithOptions(ProtoJSONPayloadConverterOptions{ExcludeProtobufMessageTypes: true})

	wt := commonpb.WorkflowType{Name: "qwe"}
	payload, err := pc.ToPayload(&wt)
	require.NoError(t, err)

	_, ok := payload.Metadata[MetadataMessageType]
	assert.False(t, ok)
}

func TestProtoJsonPayloadConverter_FromPayload_Errors(t *testing.T) {
	pc := NewProtoJSONPayloadConverter()

	wt := commonpb.WorkflowType{Name: "qwe"}
	payload, err := pc.ToPayload(&wt)
	require.NoError(t, err)

	var wt2 *int
	err = pc.FromPayload(payload, &wt2)
	require.Error(t, err)
	assert.Equal(t, "type: *int: type doesn't implement proto.Message", err.Error())
	assert.True(t, errors.Is(err, ErrTypeNotImplementProtoMessage))

	var wt3 *commonpb.WorkflowType
	err = pc.FromPayload(payload, wt3)
	require.Error(t, err)
	assert.Equal(t, "type: *common.WorkflowType: unable to set value", err.Error())
	assert.True(t, errors.Is(err, ErrUnableToSetValue))

	// But 31, 32, and 33 work
	var wt31 commonpb.WorkflowType
	err = pc.FromPayload(payload, &wt31)
	require.NoError(t, err)
	assert.Equal(t, "qwe", wt31.Name)

	wt32 := &commonpb.WorkflowType{}
	err = pc.FromPayload(payload, wt32)
	require.NoError(t, err)
	assert.Equal(t, "qwe", wt32.Name)

	var wt33 *commonpb.WorkflowType //lint:ignore S1021 as it indicates exactly this case
	wt33 = &commonpb.WorkflowType{}
	err = pc.FromPayload(payload, wt33)
	require.NoError(t, err)
	assert.Equal(t, "qwe", wt33.Name)

	var wt5 any
	err = pc.FromPayload(payload, wt5)
	require.Error(t, err)
	assert.Equal(t, "type: <nil>: not a pointer type", err.Error())
	assert.True(t, errors.Is(err, ErrValuePtrIsNotPointer))

	var wt6 *any
	err = pc.FromPayload(payload, wt6)
	require.Error(t, err)
	assert.Equal(t, "type: *interface {}: unable to set value", err.Error())
	assert.True(t, errors.Is(err, ErrUnableToSetValue))

	// supported by JSON serializer but not by ProtoJson
	var wt7 any
	err = pc.FromPayload(payload, &wt7)
	require.Error(t, err)
	assert.Equal(t, "value type: interface {}: must be a concrete type, not interface", err.Error())
	assert.True(t, errors.Is(err, ErrValuePtrMustConcreteType))

	var wt8 proto.Message
	err = pc.FromPayload(payload, &wt8)
	require.Error(t, err)
	assert.Equal(t, "value type: protoreflect.ProtoMessage: must be a concrete type, not interface", err.Error())
	assert.True(t, errors.Is(err, ErrValuePtrMustConcreteType))

	var wt9 string
	err = pc.FromPayload(payload, &wt9)
	require.Error(t, err)
	assert.Equal(t, "type: *string: type doesn't implement proto.Message", err.Error())
	assert.True(t, errors.Is(err, ErrTypeNotImplementProtoMessage))
}

func TestProtoPayloadConverter_FromPayload_Errors(t *testing.T) {
	pc := NewProtoPayloadConverter()

	wt := commonpb.WorkflowType{Name: "qwe"}
	payload, err := pc.ToPayload(&wt)
	require.NoError(t, err)

	var wt2 *int
	err = pc.FromPayload(payload, &wt2)
	require.Error(t, err)
	assert.Equal(t, "type: *int: type doesn't implement proto.Message", err.Error())
	assert.True(t, errors.Is(err, ErrTypeNotImplementProtoMessage))

	var wt3 *commonpb.WorkflowType
	err = pc.FromPayload(payload, wt3)
	require.Error(t, err)
	assert.Equal(t, "type: *common.WorkflowType: unable to set value", err.Error())
	assert.True(t, errors.Is(err, ErrUnableToSetValue))

	// But 31, 32, and 33 work
	var wt31 commonpb.WorkflowType
	err = pc.FromPayload(payload, &wt31)
	require.NoError(t, err)
	assert.Equal(t, "qwe", wt31.Name)

	wt32 := &commonpb.WorkflowType{}
	err = pc.FromPayload(payload, wt32)
	require.NoError(t, err)
	assert.Equal(t, "qwe", wt32.Name)

	var wt33 *commonpb.WorkflowType //lint:ignore S1021 as it indicates exactly this case
	wt33 = &commonpb.WorkflowType{}
	err = pc.FromPayload(payload, wt33)
	require.NoError(t, err)
	assert.Equal(t, "qwe", wt33.Name)

	var wt5 any
	err = pc.FromPayload(payload, wt5)
	require.Error(t, err)
	assert.Equal(t, "type: <nil>: not a pointer type", err.Error())
	assert.True(t, errors.Is(err, ErrValuePtrIsNotPointer))

	var wt6 *any
	err = pc.FromPayload(payload, wt6)
	require.Error(t, err)
	assert.Equal(t, "type: *interface {}: unable to set value", err.Error())
	assert.True(t, errors.Is(err, ErrUnableToSetValue))

	// supported by JSON serializer but not by ProtoJson
	var wt7 any
	err = pc.FromPayload(payload, &wt7)
	require.Error(t, err)
	assert.Equal(t, "value type: interface {}: must be a concrete type, not interface", err.Error())
	assert.True(t, errors.Is(err, ErrValuePtrMustConcreteType))

	var wt8 proto.Message
	err = pc.FromPayload(payload, &wt8)
	require.Error(t, err)
	assert.Equal(t, "value type: protoreflect.ProtoMessage: must be a concrete type, not interface", err.Error())
	assert.True(t, errors.Is(err, ErrValuePtrMustConcreteType))

	var wt9 string
	err = pc.FromPayload(payload, &wt9)
	require.Error(t, err)
	assert.Equal(t, "type: *string: type doesn't implement proto.Message", err.Error())
	assert.True(t, errors.Is(err, ErrTypeNotImplementProtoMessage))
}

func TestJsonPayloadConverter_FromPayload_Errors(t *testing.T) {
	pc := NewJSONPayloadConverter()

	wt := testStruct{Name: "qwe"}
	payload, err := pc.ToPayload(wt)
	require.NoError(t, err)

	var wt2 *int
	err = pc.FromPayload(payload, &wt2)
	require.Error(t, err)
	assert.Equal(t, "unable to decode: json: cannot unmarshal object into Go value of type int", err.Error())

	var wt3 *testStruct
	err = pc.FromPayload(payload, wt3)
	require.Error(t, err)
	assert.Equal(t, "unable to decode: json: Unmarshal(nil *converter.testStruct)", err.Error())

	// But 31, 32, and 33 work
	var wt31 testStruct
	err = pc.FromPayload(payload, &wt31)
	require.NoError(t, err)
	assert.Equal(t, "qwe", wt31.Name)

	wt32 := &testStruct{}
	err = pc.FromPayload(payload, wt32)
	require.NoError(t, err)
	assert.Equal(t, "qwe", wt32.Name)

	var wt33 *testStruct //lint:ignore S1021 as it indicates exactly this case
	wt33 = &testStruct{}
	err = pc.FromPayload(payload, wt33)
	require.NoError(t, err)
	assert.Equal(t, "qwe", wt33.Name)

	var wt4 testStruct
	err = pc.FromPayload(payload, wt4)
	require.Error(t, err)
	assert.Equal(t, "unable to decode: json: Unmarshal(non-pointer converter.testStruct)", err.Error())

	var wt5 any
	err = pc.FromPayload(payload, wt5)
	require.Error(t, err)
	assert.Equal(t, "unable to decode: json: Unmarshal(nil)", err.Error())

	var wt6 *any
	err = pc.FromPayload(payload, wt6)
	require.Error(t, err)
	assert.Equal(t, "unable to decode: json: Unmarshal(nil *interface {})", err.Error())

	// supported by JSON serializer (wt7 will be map[string]interface{})
	var wt7 any
	err = pc.FromPayload(payload, &wt7)
	require.NoError(t, err)
	assert.Equal(t, "qwe", wt7.(map[string]any)["Name"])
}

type largeTestStruct struct {
	Header [32]string
	Matrix [256]int64
	Meta   [16]testStruct
}

type valueProtoMsg struct {
	inner *commonpb.WorkflowType
}

func (m *valueProtoMsg) ProtoReflect() protoreflect.Message {
	if m.inner == nil {
		m.inner = &commonpb.WorkflowType{}
	}
	return m.inner.ProtoReflect()
}

type directValueProtoMsg struct {
	*commonpb.WorkflowType
}

type directValueGogoMsg struct {
	*Gogo
}

type nonProtoWithMethod struct {
	Name string
}

func (n *nonProtoWithMethod) Label() string {
	return n.Name
}

type namedNonProtoInt int

func (n *namedNonProtoInt) Label() string {
	return "named"
}

type namedByteSlice []byte

func TestProtoPayloadConverters_EdgeCaseParity(t *testing.T) {
	t.Parallel()

	protoPC := NewProtoPayloadConverter()
	protoJSONPC := NewProtoJSONPayloadConverter()
	protoJSONCompatPC := NewProtoJSONPayloadConverterWithOptions(ProtoJSONPayloadConverterOptions{
		LegacyTemporalProtoCompat: true,
	})

	// Value-type wrappers whose pointer receiver implements proto.Message (named and unnamed structs).
	valMsg := valueProtoMsg{inner: &commonpb.WorkflowType{Name: "from-value"}}
	anonValMsg := struct{ valueProtoMsg }{valueProtoMsg: valueProtoMsg{inner: &commonpb.WorkflowType{Name: "from-anon"}}}
	gogoVal := Gogo{Name: "gogo-val", Birthday: 99, Type: Typegogo_TYPEGOGO_S, Values: &Gogo_ValueI{ValueI: 7}}

	for _, tc := range []struct {
		name string
		pc   PayloadConverter
	}{
		{name: "proto", pc: protoPC},
		{name: "protojson", pc: protoJSONPC},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()

			// Non-proto values of every category return nil, nil.
			nonProtoValues := []any{
				"plain string",
				42,
				true,
				[]string{"a", "b"},
				map[string]int{"k": 1},
				testStruct{Name: "dto", Age: 3},
				&testStruct{Name: "dto-ptr", Age: 4},
				nonProtoWithMethod{Name: "has-method"},
				&nonProtoWithMethod{Name: "has-method-ptr"},
				namedNonProtoInt(7),
				largeTestStruct{},
			}
			for _, v := range nonProtoValues {
				p, err := tc.pc.ToPayload(v)
				require.NoError(t, err)
				require.Nil(t, p)
			}

			// Named value-type proto.Message.
			p, err := tc.pc.ToPayload(valMsg)
			require.NoError(t, err)
			require.NotNil(t, p)
			var outWT commonpb.WorkflowType
			require.NoError(t, tc.pc.FromPayload(p, &outWT))
			require.Equal(t, "from-value", outWT.Name)

			// Unnamed struct embedding value-type proto.Message.
			pAnon, err := tc.pc.ToPayload(anonValMsg)
			require.NoError(t, err)
			require.NotNil(t, pAnon)
			outWT = commonpb.WorkflowType{Name: "stale"}
			require.NoError(t, tc.pc.FromPayload(pAnon, &outWT))
			require.Equal(t, "from-anon", outWT.Name)

			// Value-type gogoproto.Message.
			pGogo, err := tc.pc.ToPayload(gogoVal)
			require.NoError(t, err)
			require.NotNil(t, pGogo)

			outGogo := Gogo{Name: "stale", Phone: "555-0100"}
			require.NoError(t, tc.pc.FromPayload(pGogo, &outGogo))
			require.Equal(t, "gogo-val", outGogo.Name)
			require.Equal(t, int64(99), outGogo.Birthday)

			var nilGogoPtr *Gogo
			require.NoError(t, tc.pc.FromPayload(pGogo, &nilGogoPtr))
			require.NotNil(t, nilGogoPtr)
			require.Equal(t, "gogo-val", nilGogoPtr.Name)

			// Direct value-receiver proto / gogo passed without pointer -> ErrValuePtrIsNotPointer.
			err = tc.pc.FromPayload(p, directValueProtoMsg{WorkflowType: &commonpb.WorkflowType{}})
			require.ErrorIs(t, err, ErrValuePtrIsNotPointer)

			err = tc.pc.FromPayload(pGogo, directValueGogoMsg{Gogo: &Gogo{}})
			require.ErrorIs(t, err, ErrValuePtrIsNotPointer)

			// Typed nil gogo pointer -> ErrUnableToSetValue.
			var typedNilGogo *Gogo
			err = tc.pc.FromPayload(pGogo, typedNilGogo)
			require.ErrorIs(t, err, ErrUnableToSetValue)

			// Triple pointer -> ErrTypeNotImplementProtoMessage with **T type formatting.
			var p1 *commonpb.WorkflowType
			p2 := &p1
			err = tc.pc.FromPayload(p, &p2)
			require.ErrorIs(t, err, ErrTypeNotImplementProtoMessage)
			require.Equal(t, "type: **common.WorkflowType: type doesn't implement proto.Message", err.Error())

			// Corrupt payload -> ErrUnableToDecode for both *T and **T.
			badPayload := &commonpb.Payload{Data: []byte("{not-valid-proto\xff\xff")}
			err = tc.pc.FromPayload(badPayload, &outWT)
			require.ErrorIs(t, err, ErrUnableToDecode)

			var badPtr *commonpb.WorkflowType
			err = tc.pc.FromPayload(badPayload, &badPtr)
			require.ErrorIs(t, err, ErrUnableToDecode)

			err = tc.pc.FromPayload(badPayload, &outGogo)
			require.ErrorIs(t, err, ErrUnableToDecode)
		})
	}

	// ProtoJSON null payload validation and zeroing parity.
	nullPayload, err := protoJSONPC.ToPayload((*testStruct)(nil))
	require.NoError(t, err)
	require.Equal(t, "null", string(nullPayload.Data))

	err = protoJSONPC.FromPayload(nullPayload, 123)
	require.ErrorIs(t, err, ErrValuePtrIsNotPointer)

	var nilWT *commonpb.WorkflowType
	err = protoJSONPC.FromPayload(nullPayload, nilWT)
	require.ErrorIs(t, err, ErrUnableToSetValue)

	populatedWT := commonpb.WorkflowType{Name: "populated"}
	require.NoError(t, protoJSONPC.FromPayload(nullPayload, &populatedWT))
	require.Empty(t, populatedWT.Name)

	// LegacyTemporalProtoCompat decode path.
	pCompat, err := protoJSONCompatPC.ToPayload(&historypb.HistoryEvent{
		EventId:   77,
		EventType: enumspb.EVENT_TYPE_WORKFLOW_TASK_TIMED_OUT,
	})
	require.NoError(t, err)
	var compatOut historypb.HistoryEvent
	require.NoError(t, protoJSONCompatPC.FromPayload(pCompat, &compatOut))
	require.Equal(t, int64(77), compatOut.EventId)

	// NilPayloadConverter zeroing & error parity.
	nilPC := NewNilPayloadConverter()
	pNil, err := nilPC.ToPayload(nil)
	require.NoError(t, err)
	require.NotNil(t, pNil)

	err = nilPC.FromPayload(pNil, "not-a-pointer")
	require.ErrorIs(t, err, ErrValuePtrIsNotPointer)
	err = nilPC.FromPayload(pNil, (*testStruct)(nil))
	require.ErrorIs(t, err, ErrUnableToSetValue)

	populatedLarge := largeTestStruct{}
	populatedLarge.Header[0] = "dirty"
	populatedLarge.Matrix[0] = 99
	require.NoError(t, nilPC.FromPayload(pNil, &populatedLarge))
	require.Empty(t, populatedLarge.Header[0])
	require.Zero(t, populatedLarge.Matrix[0])

	// ByteSlicePayloadConverter typed nil pointer & named byte slice parity.
	bytePC := NewByteSlicePayloadConverter()
	pBytes, err := bytePC.ToPayload([]byte("temporal"))
	require.NoError(t, err)

	var nilBytesPtr *[]byte
	require.ErrorIs(t, bytePC.FromPayload(pBytes, nilBytesPtr), ErrValuePtrIsNotPointer)

	var nilAnyPtr *any
	require.ErrorIs(t, bytePC.FromPayload(pBytes, nilAnyPtr), ErrValuePtrIsNotPointer)

	var customBytes namedByteSlice
	require.NoError(t, bytePC.FromPayload(pBytes, &customBytes))
	require.Equal(t, namedByteSlice("temporal"), customBytes)

	type emptyIface interface{}
	var customIface emptyIface
	require.NoError(t, bytePC.FromPayload(pBytes, &customIface))
	require.Equal(t, []byte("temporal"), customIface)
}

func TestProtoPayloadConverter_ToPayload_NilReturnsNil(t *testing.T) {
	t.Parallel()
	pc := NewProtoPayloadConverter()
	p, err := pc.ToPayload(nil)
	require.NoError(t, err)
	require.Nil(t, p)
}

func TestDefaultDataConverter_ConcurrentRoundTrip(t *testing.T) {
	t.Parallel()

	dc := GetDefaultDataConverter()
	const workers = 16
	const iters = 50
	var wg sync.WaitGroup
	wg.Add(workers)
	for g := range workers {
		go func(id int) {
			defer wg.Done()
			for i := range iters {
				in := testStruct{Name: "worker", Age: id*100 + i}
				p, err := dc.ToPayload(in)
				require.NoError(t, err)
				var out testStruct
				require.NoError(t, dc.FromPayload(p, &out))
				require.Equal(t, in, out)

				wtIn := &commonpb.WorkflowType{Name: "wf"}
				pw, err := dc.ToPayload(wtIn)
				require.NoError(t, err)
				var wtOut commonpb.WorkflowType
				require.NoError(t, dc.FromPayload(pw, &wtOut))
				require.Equal(t, "wf", wtOut.Name)
			}
		}(g)
	}
	wg.Wait()
}

func TestProtoConverters_NonProtoToPayloadZeroAllocs(t *testing.T) {
	// Not parallel: testing.AllocsPerRun requires sequential execution.
	protoPC := NewProtoPayloadConverter()
	protoJSONPC := NewProtoJSONPayloadConverter()

	cases := []struct {
		name string
		val  any
	}{
		{name: "string", val: "hello"},
		{name: "int", val: 42},
		{name: "struct", val: testStruct{Name: "alice", Age: 30}},
		{name: "struct_ptr", val: &testStruct{Name: "bob", Age: 31}},
		{name: "struct_with_method", val: nonProtoWithMethod{Name: "m"}},
		{name: "large_struct", val: largeTestStruct{}},
	}

	for _, tc := range cases {
		// Warm reflect pointer type metadata once before counting allocations.
		p, err := protoPC.ToPayload(tc.val)
		require.NoError(t, err)
		require.Nil(t, p)

		p, err = protoJSONPC.ToPayload(tc.val)
		require.NoError(t, err)
		require.Nil(t, p)

		protoAllocs := testing.AllocsPerRun(50, func() {
			_, _ = protoPC.ToPayload(tc.val)
		})
		require.Zero(t, protoAllocs, "ProtoPayloadConverter.ToPayload(%s) allocated %.0f times", tc.name, protoAllocs)

		protoJSONAllocs := testing.AllocsPerRun(50, func() {
			_, _ = protoJSONPC.ToPayload(tc.val)
		})
		require.Zero(t, protoJSONAllocs, "ProtoJSONPayloadConverter.ToPayload(%s) allocated %.0f times", tc.name, protoJSONAllocs)
	}
}

func TestConverters_FromPayloadZeroAllocs(t *testing.T) {
	// Not parallel: testing.AllocsPerRun requires sequential execution.
	dc := GetDefaultDataConverter()
	protoPC := NewProtoPayloadConverter()

	emptyProtoPayload, err := protoPC.ToPayload(&commonpb.WorkflowType{})
	require.NoError(t, err)

	bytePayload, err := dc.ToPayload([]byte("raw bytes"))
	require.NoError(t, err)

	nilPayload, err := dc.ToPayload(nil)
	require.NoError(t, err)

	var outWT commonpb.WorkflowType
	protoAllocs := testing.AllocsPerRun(50, func() {
		if err := protoPC.FromPayload(emptyProtoPayload, &outWT); err != nil {
			t.Fatal(err)
		}
	})
	require.Zero(t, protoAllocs, "ProtoPayloadConverter.FromPayload(&WorkflowType) allocated %.0f times", protoAllocs)

	dcProtoAllocs := testing.AllocsPerRun(50, func() {
		if err := dc.FromPayload(emptyProtoPayload, &outWT); err != nil {
			t.Fatal(err)
		}
	})
	require.Zero(t, dcProtoAllocs, "DefaultDataConverter.FromPayload(proto, &WorkflowType) allocated %.0f times", dcProtoAllocs)

	var outBytes []byte
	dcByteAllocs := testing.AllocsPerRun(50, func() {
		if err := dc.FromPayload(bytePayload, &outBytes); err != nil {
			t.Fatal(err)
		}
	})
	require.Zero(t, dcByteAllocs, "DefaultDataConverter.FromPayload([]byte) allocated %.0f times", dcByteAllocs)
	require.Equal(t, []byte("raw bytes"), outBytes)

	var outLarge largeTestStruct
	dcNilAllocs := testing.AllocsPerRun(50, func() {
		if err := dc.FromPayload(nilPayload, &outLarge); err != nil {
			t.Fatal(err)
		}
	})
	require.Zero(t, dcNilAllocs, "DefaultDataConverter.FromPayload(nil, &largeTestStruct) allocated %.0f times", dcNilAllocs)
}
