package internal

import (
	"fmt"

	"google.golang.org/protobuf/proto"
	"google.golang.org/protobuf/reflect/protoreflect"

	"go.temporal.io/sdk/converter"
)

var (
	systemNexusRegistry = make(map[SystemNexusRegistryKey]SystemNexusRegistryEntry)
	// systemNexusRegistryByProtoRequest indexes the registry by the full name of each
	// entry's ProtoRequest.
	systemNexusRegistryByProtoRequest = make(map[protoreflect.FullName]SystemNexusRegistryEntry)
)

type SystemNexusRegistryKey struct {
	// Service is the fully-qualified name of the temporal service that the
	// operation belongs to, e.g. "temporal.api.workflowservice.v1.WorkflowService".
	Service string
	// Operation is the name of an RPC op, e.g. "SignalWithStartWorkflowExecution".
	Operation string
}

type SystemNexusRegistryEntry struct {
	// SerializationContext computes a serialization context for the given
	// system nexus request. The SDK uses that context to encode payloads
	// inside the request.
	SerializationContext func(request any) converter.SerializationContext
	// ProtoRequest is a nil value of the request's protobuf type. It is set
	// when ProtoSerializationContext is.
	ProtoRequest proto.Message
	// ProtoSerializationContext is SerializationContext for the request's
	// protobuf form.
	ProtoSerializationContext func(request proto.Message) converter.SerializationContext
	// StorageTarget identifies the execution receiving the request's embedded
	// payloads.
	StorageTarget func(request any) converter.StorageDriverWorkflowInfo
}

// UpdateSystemNexusRegistry merges newEntries into the system nexus registry,
// panicking if any of its keys are already in the registry. The function is
// exported so other packages in the SDK can register System Nexus operations.
// But it shouldn't be accessible outside the SDK.
func UpdateSystemNexusRegistry(newEntries map[SystemNexusRegistryKey]SystemNexusRegistryEntry) {
	for key, entry := range newEntries {
		if _, ok := systemNexusRegistry[key]; ok {
			panic(fmt.Sprintf("Nexus operation registry already contains service %q operation %q", key.Service, key.Operation))
		}
		systemNexusRegistry[key] = entry
		if entry.ProtoRequest == nil {
			continue
		}
		name := proto.MessageName(entry.ProtoRequest)
		if _, ok := systemNexusRegistryByProtoRequest[name]; ok {
			panic(fmt.Sprintf("Nexus operation registry already contains protobuf request %q", name))
		}
		systemNexusRegistryByProtoRequest[name] = entry
	}
}

// systemNexusProtoSerializationContext returns the serialization context for the
// payloads inside request, if request is the protobuf form of a System Nexus request.
func systemNexusProtoSerializationContext(request proto.Message) (converter.SerializationContext, bool) {
	entry, ok := systemNexusRegistryByProtoRequest[proto.MessageName(request)]
	if !ok {
		return nil, false
	}
	return entry.ProtoSerializationContext(request), true
}
