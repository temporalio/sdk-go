package converter

import "go.temporal.io/sdk/internal/extstore"

// StorageDriverTargetInfo identifies the workflow, activity or Nexus operation
// on whose behalf a payload is being stored. Use a type switch on
// [StorageDriverWorkflowInfo], [StorageDriverActivityInfo] and
// [StorageDriverNexusInfo] to access the concrete values. More kinds may be
// added, so a type switch should handle unknown kinds.
//
// NOTE: Experimental
type StorageDriverTargetInfo = extstore.StorageDriverTargetInfo

// StorageDriverWorkflowInfo carries workflow identity for a storage operation.
//
// NOTE: Experimental
type StorageDriverWorkflowInfo = extstore.StorageDriverWorkflowInfo

// StorageDriverActivityInfo carries activity identity for a storage operation.
// This is only used for standalone (non-workflow-bound) activities; activities
// started by a workflow use [StorageDriverWorkflowInfo] as the target.
//
// NOTE: Experimental
type StorageDriverActivityInfo = extstore.StorageDriverActivityInfo

// StorageDriverNexusInfo carries Nexus operation identity for a storage
// operation.
//
// NOTE: Experimental
type StorageDriverNexusInfo = extstore.StorageDriverNexusInfo

// StorageDriverStoreContext carries context passed to StorageDriver.Store
// operations.
//
// NOTE: Experimental
type StorageDriverStoreContext = extstore.StorageDriverStoreContext

// StorageDriverSelectContext carries context passed to
// StorageDriverSelector.SelectDriver operations.
//
// NOTE: Experimental
type StorageDriverSelectContext = extstore.StorageDriverSelectContext

// StorageDriverRetrieveContext carries context passed to StorageDriver.Retrieve
// operations.
//
// NOTE: Experimental
type StorageDriverRetrieveContext = extstore.StorageDriverRetrieveContext

// StorageDriverClaim is an opaque token returned by StorageDriver.Store that
// identifies where a payload was stored. The SDK serializes it alongside the
// payload metadata so that StorageDriver.Retrieve can locate the data later.
// Drivers encode their own addressing information (e.g. a bucket name and
// object key) into the ClaimData map.
//
// NOTE: Experimental
type StorageDriverClaim = extstore.StorageDriverClaim

// StorageDriverLimiter limits the concurrent operations a driver performs.
//
// NOTE: Experimental
type StorageDriverLimiter[T any] = extstore.StorageDriverLimiter[T]

// ExternalStorageConcurrency holds limits on the external storage operations
// drivers perform.
//
// NOTE: Experimental
type ExternalStorageConcurrency = extstore.ExternalStorageConcurrency

// StorageDriver is the interface that must be implemented to back external
// payload storage. When a payload exceeds the configured size threshold the SDK
// calls Store instead of embedding it in the Temporal history event. On the
// read path the SDK calls Retrieve using the claim that was persisted with the
// event, transparently restoring the original payload before it is decoded by
// the data converter.
//
// NOTE: Experimental
type StorageDriver = extstore.StorageDriver

// StorageDriverSelector chooses which StorageDriver should store a given
// payload, or returns nil to leave the payload inline (not stored externally).
// Use this when different payloads should be routed to different backends. For
// example, routing large binary blobs to object storage while keeping small
// JSON payloads inline. If no selector is set, the first driver in
// ExternalStorage.Drivers is used for every payload that exceeds the size
// threshold.
//
// NOTE: Experimental
type StorageDriverSelector = extstore.StorageDriverSelector

// ExternalStorage configures external payload storage for a Temporal client or
// worker. When set, the SDK intercepts payloads on the way to and from the
// Temporal server: payloads that exceed PayloadSizeThreshold are offloaded to
// an external store by the configured driver(s), and storage references are
// substituted in the history event. The references are resolved back to the
// original payloads before they reach the data converter or application code.
//
// Those references are encoded with the payload codecs, like any other payload.
// A custom DataConverter must implement [PayloadCodecProvider] for its codecs to
// apply to references.
//
// NOTE: Experimental
type ExternalStorage = extstore.ExternalStorage
