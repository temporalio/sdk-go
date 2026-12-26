package converter

import (
	"fmt"
	"reflect"

	gogoproto "github.com/gogo/protobuf/proto"
	"google.golang.org/protobuf/proto"
)

var (
	protoMessageType     = reflect.TypeFor[proto.Message]()
	gogoProtoMessageType = reflect.TypeFor[gogoproto.Message]()
	byteSliceType        = reflect.TypeFor[[]byte]()
)

func pointerTo(val any) reflect.Value {
	valPtr := reflect.New(reflect.TypeOf(val))
	valPtr.Elem().Set(reflect.ValueOf(val))
	return valPtr
}

func newOfSameType(val reflect.Value) reflect.Value {
	valType := val.Type().Elem()     // is value type (i.e. commonpb.WorkflowType)
	newValue := reflect.New(valType) // is of pointer type (i.e. *commonpb.WorkflowType)
	val.Set(newValue)                // set newly created value back to passed value
	return newValue
}

func isInterfaceNil(i any) bool {
	if i == nil {
		return true
	}
	switch i.(type) {
	case string, int, int64, int32, uint, uint64, uint32, float64, float32, bool,
		[]byte, []string, []int, []any, map[string]any, map[string]string:
		return false
	}
	v := reflect.ValueOf(i)
	return v.Kind() == reflect.Pointer && v.IsNil()
}

// asProtoMessage returns value (or a newly allocated pointer to value when *T
// implements proto.Message or gogoproto.Message) as a protobuf message. When
// checkNil is true, nil interfaces and typed nil pointers report isNil=true
// without returning a message. Type metadata is checked before allocating a
// pointer so non-proto values incur zero heap allocations. proto.Message is
// checked before gogoproto.Message because APIv2 messages also implement
// gogoproto.Message.
func asProtoMessage(value any, checkNil bool) (proto.Message, gogoproto.Message, bool) {
	if value == nil {
		return nil, nil, checkNil
	}
	switch value.(type) {
	case string, int, int64, int32, uint, uint64, uint32, float64, float32, bool,
		[]byte, []string, []int, []any, map[string]any, map[string]string:
		return nil, nil, false
	}
	if msg, ok := value.(proto.Message); ok {
		if checkNil {
			if rv := reflect.ValueOf(value); rv.Kind() == reflect.Pointer && rv.IsNil() {
				return nil, nil, true
			}
		}
		return msg, nil, false
	}
	if msg, ok := value.(gogoproto.Message); ok {
		if checkNil {
			if rv := reflect.ValueOf(value); rv.Kind() == reflect.Pointer && rv.IsNil() {
				return nil, nil, true
			}
		}
		return nil, msg, false
	}

	var t reflect.Type
	if checkNil {
		rv := reflect.ValueOf(value)
		if rv.Kind() == reflect.Pointer {
			return nil, nil, rv.IsNil()
		}
		t = rv.Type()
	} else {
		t = reflect.TypeOf(value)
		if t.Kind() == reflect.Pointer {
			return nil, nil, false
		}
	}

	// Unnamed non-struct types (slices, maps, arrays, funcs, channels, etc.)
	// cannot have methods in Go, so *T cannot implement proto.Message or
	// gogoproto.Message.
	if t.PkgPath() == "" && t.Kind() != reflect.Struct {
		return nil, nil, false
	}
	pt := reflect.PointerTo(t)
	if pt.NumMethod() == 0 {
		return nil, nil, false
	}
	if pt.Implements(protoMessageType) {
		return pointerTo(value).Interface().(proto.Message), nil, false
	}
	if pt.Implements(gogoProtoMessageType) {
		return nil, pointerTo(value).Interface().(gogoproto.Message), false
	}
	return nil, nil, false
}

// resolveProtoTarget validates valuePtr and returns the protobuf message to
// unmarshal into. When valuePtr already points directly to a proto struct
// (*MyProto), it returns valuePtr without copying or allocating a temporary
// struct; when valuePtr points to a nil proto pointer (**MyProto), it allocates
// and assigns a new instance.
func resolveProtoTarget(valuePtr any) (proto.Message, gogoproto.Message, error) {
	if msg, ok := valuePtr.(proto.Message); ok {
		rv := reflect.ValueOf(valuePtr)
		if rv.Kind() != reflect.Pointer {
			return nil, nil, fmt.Errorf("type: %T: %w", valuePtr, ErrValuePtrIsNotPointer)
		}
		if rv.IsNil() {
			return nil, nil, fmt.Errorf("type: %T: %w", valuePtr, ErrUnableToSetValue)
		}
		return msg, nil, nil
	}
	if msg, ok := valuePtr.(gogoproto.Message); ok {
		rv := reflect.ValueOf(valuePtr)
		if rv.Kind() != reflect.Pointer {
			return nil, nil, fmt.Errorf("type: %T: %w", valuePtr, ErrValuePtrIsNotPointer)
		}
		if rv.IsNil() {
			return nil, nil, fmt.Errorf("type: %T: %w", valuePtr, ErrUnableToSetValue)
		}
		return nil, msg, nil
	}

	originalValue := reflect.ValueOf(valuePtr)
	if originalValue.Kind() != reflect.Pointer {
		return nil, nil, fmt.Errorf("type: %T: %w", valuePtr, ErrValuePtrIsNotPointer)
	}

	originalValue = originalValue.Elem()
	if !originalValue.CanSet() {
		return nil, nil, fmt.Errorf("type: %T: %w", valuePtr, ErrUnableToSetValue)
	}

	if originalValue.Kind() == reflect.Interface {
		return nil, nil, fmt.Errorf("value type: %s: %w", originalValue.Type().String(), ErrValuePtrMustConcreteType)
	}

	if originalValue.Kind() != reflect.Pointer {
		// valuePtr is already a non-nil pointer to a concrete non-pointer value (*T),
		// and the direct interface assertions above already checked *T.
		return nil, nil, fmt.Errorf("type: %T: %w", valuePtr, ErrTypeNotImplementProtoMessage)
	}

	protoValue := originalValue.Interface()
	if protoMessage, ok := protoValue.(proto.Message); ok {
		if originalValue.IsNil() {
			protoMessage = newOfSameType(originalValue).Interface().(proto.Message)
		}
		return protoMessage, nil, nil
	}
	if gogoProtoMessage, ok := protoValue.(gogoproto.Message); ok {
		if originalValue.IsNil() {
			gogoProtoMessage = newOfSameType(originalValue).Interface().(gogoproto.Message)
		}
		return nil, gogoProtoMessage, nil
	}

	return nil, nil, fmt.Errorf("type: %T: %w", protoValue, ErrTypeNotImplementProtoMessage)
}
