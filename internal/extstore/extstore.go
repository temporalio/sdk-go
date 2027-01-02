// Package extstore provides external payload storage types and implementations
// for the Temporal Go SDK. It is a sub-package of internal/ so that both
// converter/ and internal/ can import it without creating a circular dependency.
package extstore

import (
	"context"

	commonpb "go.temporal.io/api/common/v1"
	"go.temporal.io/api/proxy"
)

// StorageDriverTargetInfo identifies the workflow, activity or Nexus operation
// on whose behalf a payload is being stored. Use a type switch on
// [StorageDriverWorkflowInfo], [StorageDriverActivityInfo] and
// [StorageDriverNexusInfo] to access the concrete values. More kinds may be
// added, so a type switch should handle unknown kinds.
//
// NOTE: Experimental
//
// Exposed as: [go.temporal.io/sdk/converter.StorageDriverTargetInfo]
type StorageDriverTargetInfo interface {
	isStorageDriverTargetInfo()
}

// StorageDriverWorkflowInfo carries workflow identity for a storage operation.
//
// NOTE: Experimental
//
// Exposed as: [go.temporal.io/sdk/converter.StorageDriverWorkflowInfo]
type StorageDriverWorkflowInfo struct {
	// Namespace is the Temporal namespace of the workflow execution.
	Namespace string
	// WorkflowType is the type name of the workflow.
	WorkflowType string
	// WorkflowID is the ID of the workflow execution.
	WorkflowID string
	// RunID is the run ID of the workflow execution.
	RunID string
}

func (StorageDriverWorkflowInfo) isStorageDriverTargetInfo() {}

var _ StorageDriverTargetInfo = StorageDriverWorkflowInfo{}

// StorageDriverActivityInfo carries activity identity for a storage operation.
// This is only used for standalone (non-workflow-bound) activities; activities
// started by a workflow use [StorageDriverWorkflowInfo] as the target.
//
// NOTE: Experimental
type StorageDriverActivityInfo struct {
	// Namespace is the Temporal namespace of the activity execution.
	Namespace string
	// ActivityType is the type name of the activity.
	ActivityType string
	// ActivityID is the ID of the activity execution.
	ActivityID string
	// RunID is the run ID of the activity execution.
	RunID string
}

func (StorageDriverActivityInfo) isStorageDriverTargetInfo() {}

var _ StorageDriverTargetInfo = StorageDriverActivityInfo{}

// StorageDriverNexusInfo carries Nexus operation identity for a storage
// operation.
//
// NOTE: Experimental
type StorageDriverNexusInfo struct {
	// Endpoint is the Nexus endpoint name.
	Endpoint string
	// Service is the Nexus service name.
	Service string
	// Operation is the resolved Nexus operation name.
	Operation string
}

func (StorageDriverNexusInfo) isStorageDriverTargetInfo() {}

var _ StorageDriverTargetInfo = StorageDriverNexusInfo{}

// StorageDriverLimiter limits the concurrent external storage operations a
// driver performs. Drivers must wrap each operation in Permit. Operations
// performed outside a permit are not limited. Do not take a permit inside
// another permit.
//
// NOTE: Experimental
type StorageDriverLimiter[T any] interface {
	// Permit runs fn once a permit is available, or returns ctx.Err() if ctx is
	// cancelled while waiting. item is the payload being stored or the claim
	// being retrieved.
	Permit(ctx context.Context, item T, fn func() error) error
}

// noopLimiter grants every permit immediately.
type noopLimiter[T any] struct{}

func (noopLimiter[T]) Permit(ctx context.Context, item T, fn func() error) error { return fn() }

// NoopStorageDriverLimiter returns a limiter that never blocks.
//
// NOTE: Experimental
func NoopStorageDriverLimiter[T any]() StorageDriverLimiter[T] { return noopLimiter[T]{} }

// StorageDriverStoreContext carries context passed to StorageDriver.Store
// operations.
//
// NOTE: Experimental
type StorageDriverStoreContext struct {
	// Context is the context of the operation that triggered the driver call.
	// Drivers should use it to respect cancellation and to propagate deadlines
	// and trace information to downstream calls (e.g. cloud storage SDKs).
	Context context.Context
	// Target identifies the workflow, activity or Nexus operation on whose
	// behalf payloads are being stored. See [StorageDriverTargetInfo].
	Target StorageDriverTargetInfo
	// Namespace is the namespace of the client or worker performing the
	// operation. It is set whether or not Target is, so drivers that partition
	// by namespace have a key when there is no target. When Target carries a
	// namespace, drivers should prefer it. Empty when unknown.
	Namespace string
	// Limiter limits the concurrent operations this driver performs.
	Limiter StorageDriverLimiter[*commonpb.Payload]
}

// GetLimiter returns Limiter, or a limiter that never blocks when Limiter is unset.
//
// NOTE: Experimental
func (c StorageDriverStoreContext) GetLimiter() StorageDriverLimiter[*commonpb.Payload] {
	if c.Limiter == nil {
		return NoopStorageDriverLimiter[*commonpb.Payload]()
	}
	return c.Limiter
}

// StorageDriverSelectContext carries context passed to
// StorageDriverSelector.SelectDriver operations.
//
// NOTE: Experimental
//
// Exposed as: [go.temporal.io/sdk/converter.StorageDriverSelectContext]
type StorageDriverSelectContext struct {
	// Context is the context of the operation that triggered the selector call.
	// Drivers should use it to respect cancellation and to propagate deadlines
	// and trace information to downstream calls (e.g. cloud storage SDKs).
	Context context.Context
	// Target identifies the workflow, activity or Nexus operation on whose
	// behalf payloads are being stored. See [StorageDriverTargetInfo].
	Target StorageDriverTargetInfo
	// Namespace is the namespace of the client or worker performing the
	// operation. It is set whether or not Target is, so selectors that choose
	// by namespace have a key when there is no target. When Target carries a
	// namespace, selectors should prefer it. Empty when unknown.
	Namespace string
}

// StorageDriverRetrieveContext carries context passed to StorageDriver.Retrieve
// operations.
//
// NOTE: Experimental
//
// Exposed as: [go.temporal.io/sdk/converter.StorageDriverRetrieveContext]
type StorageDriverRetrieveContext struct {
	// Context carries the cancellation and deadline of the operation that
	// triggered the driver call, but none of its values, so a retrieve depends
	// only on the claim. Drivers should use it to respect cancellation and to
	// propagate deadlines to downstream calls (e.g. cloud storage SDKs).
	Context context.Context
	// Limiter limits the concurrent operations this driver performs.
	Limiter StorageDriverLimiter[StorageDriverClaim]
}

// GetLimiter returns Limiter, or a limiter that never blocks when Limiter is unset.
//
// NOTE: Experimental
func (c StorageDriverRetrieveContext) GetLimiter() StorageDriverLimiter[StorageDriverClaim] {
	if c.Limiter == nil {
		return NoopStorageDriverLimiter[StorageDriverClaim]()
	}
	return c.Limiter
}

// StorageDriverClaim is an opaque token returned by StorageDriver.Store that
// identifies where a payload was stored. The SDK serializes it alongside the
// payload metadata so that StorageDriver.Retrieve can locate the data later.
// Drivers encode their own addressing information (e.g. a bucket name and
// object key) into the Data map.
//
// NOTE: Experimental
//
// Exposed as: [go.temporal.io/sdk/converter.StorageDriverClaim]
type StorageDriverClaim struct {
	// ClaimData contains driver-specific addressing information for the stored payload.
	ClaimData map[string]string `json:"claim_data"`
}

// StorageDriver is the interface that must be implemented to back external
// payload storage. When a payload exceeds the configured size threshold the SDK
// calls Store instead of embedding it in the Temporal history event. On the
// read path the SDK calls Retrieve using the claim that was persisted with the
// event, transparently restoring the original payload before it is decoded by
// the data converter.
//
// NOTE: Experimental
//
// Exposed as: [go.temporal.io/sdk/converter.StorageDriver]
type StorageDriver interface {
	// Name returns a stable, unique identifier for this driver instance. The
	// name is stored in the Temporal history alongside each claim so that the
	// correct driver is selected on the retrieval path. Multiple instances of
	// the same driver type can be registered simultaneously under different
	// names, allowing a DriverSelector to route payloads to different backends
	// of the same kind. Changing the name of a deployed driver will cause
	// retrieval to fail for any payloads that were stored under the old name.
	Name() string

	// Type identifies the driver implementation. Unlike Name, Type must be
	// identical across all instances of the same driver type regardless of how
	// they are configured or named.
	Type() string

	// Store persists the given payloads and returns one StorageDriverClaim per
	// payload in the same order. The returned claims are serialized into the
	// Temporal event and must contain enough information for Retrieve to locate
	// the data. Store must not modify the input payloads.
	Store(ctx StorageDriverStoreContext, payloads []*commonpb.Payload) ([]StorageDriverClaim, error)

	// Retrieve fetches the payloads identified by the given claims, returning
	// one payload per claim in the same order. It must not modify the input
	// claims.
	Retrieve(ctx StorageDriverRetrieveContext, claims []StorageDriverClaim) ([]*commonpb.Payload, error)
}

// StorageDriverSelector chooses which StorageDriver should store a given
// payload, or returns nil to leave the payload inline (not stored externally).
// Use this when different payloads should be routed to different backends. For
// example, routing large binary blobs to object storage while keeping small
// JSON payloads inline. If no selector is set, the first driver in
// ExternalStorage.Drivers is used for every payload that exceeds the size
// threshold.
//
// NOTE: Experimental
//
// Exposed as: [go.temporal.io/sdk/converter.StorageDriverSelector]
type StorageDriverSelector interface {
	SelectDriver(ctx StorageDriverSelectContext, payload *commonpb.Payload) (StorageDriver, error)
}

// ExternalStorageConcurrency configures concurrency limits for external storage
// operations.
//
// NOTE: Experimental
//
// Exposed as: [go.temporal.io/sdk/converter.ExternalStorageConcurrency]
type ExternalStorageConcurrency struct {
	// MaxDriverOperations is the maximum number of concurrent external storage
	// operations that drivers can execute for a single client or worker. Each
	// client and each worker gets its own limit of this size.
	//
	// 0 uses the default of 64.
	MaxDriverOperations int

	// MaxOperationsPerMessage is the maximum number of concurrent external storage
	// operations that drivers can execute for a single message (a message is input
	// or output such as a workflow activation, completion, or client request). This
	// prevents one message from monopolizing resources.
	//
	// 0 uses the default of 8.
	MaxOperationsPerMessage int
}

// ExternalStorage configures external payload storage for a Temporal client or
// worker. When set, the SDK intercepts payloads on the way to and from the
// Temporal server: payloads that exceed PayloadSizeThreshold are offloaded to
// an external store by the configured driver(s), and storage references are
// substituted in the history event. The references are resolved back to the
// original payloads before they reach the data converter or application code.
//
// Those references are encoded with the payload codecs, like any other payload.
// A custom DataConverter must implement converter.PayloadCodecProvider for its codecs to
// apply to references.
//
// NOTE: Experimental
//
// Exposed as: [go.temporal.io/sdk/converter.ExternalStorage]
type ExternalStorage struct {
	// Drivers is the list of available storage drivers. At least one driver
	// must be provided. If no DriverSelector is set, the first driver is used
	// for all payloads that exceed the size threshold. All drivers listed here
	// must have unique names; duplicates are rejected at client/worker
	// construction time.
	Drivers []StorageDriver

	// DriverSelector routes each payload to a specific driver, or returns nil
	// to leave the payload inline. When DriverSelector itself is nil, Drivers[0]
	// is used for every oversized payload. The selector is invoked after the
	// payload has been serialized by the data converter, so it can inspect
	// encoding metadata and raw size to make routing decisions.
	DriverSelector StorageDriverSelector

	// PayloadSizeThreshold is the minimum serialized payload size in bytes that
	// triggers external storage. Payloads smaller than this value are left
	// inline in the Temporal history event. A value of zero uses the default
	// threshold of 256 KiB. Negative values are rejected at client/worker
	// construction time.
	PayloadSizeThreshold int
	// Concurrency configures concurrency limits for external storage operations.
	//
	// NOTE: Experimental
	Concurrency ExternalStorageConcurrency
}

// PayloadVisitor is implemented by types that can transform a slice of payloads
// in the context of a proxy.VisitPayloads traversal.
type PayloadVisitor interface {
	Visit(ctx *proxy.VisitPayloadsContext, payloads []*commonpb.Payload) ([]*commonpb.Payload, error)
}
