# GCS Storage Driver for Temporal Go SDK

> ⚠️ **This package is currently at an experimental release stage.** ⚠️

Package `go.temporal.io/sdk/contrib/gcp/gcsdriver` provides a GCS-backed [`converter.StorageDriver`](https://pkg.go.dev/go.temporal.io/sdk/converter#StorageDriver) for the Temporal Go SDK's [external storage](https://pkg.go.dev/go.temporal.io/sdk/converter#ExternalStorage) system. Large payloads are offloaded to Google Cloud Storage and replaced with a storage reference in the Temporal history event; the reference is resolved back to the original payload before it reaches application code.

## Usage

The `go.temporal.io/sdk/contrib/gcp/gcsdriver` package defines the driver and its configuration. Use the companion package `go.temporal.io/sdk/contrib/gcp/gcsdriver/gcssdk` to wrap a Cloud Storage client.

```go
import (
    "context"

    "cloud.google.com/go/storage"
    "go.temporal.io/sdk/client"
    "go.temporal.io/sdk/contrib/gcp/gcsdriver"
    "go.temporal.io/sdk/contrib/gcp/gcsdriver/gcssdk"
    "go.temporal.io/sdk/converter"
)

gcsClient, err := storage.NewClient(context.Background())
if err != nil {
    // handle error
}

driver, err := gcsdriver.NewDriver(gcsdriver.Options{
    Client: gcssdk.NewClient(gcsClient),
    Bucket: gcsdriver.StaticBucket("my-temporal-payloads"),
})
if err != nil {
    // handle error
}

c, err := client.Dial(client.Options{
    HostPort:  "localhost:7233",
    ExternalStorage: converter.ExternalStorage{
        Drivers: []converter.StorageDriver{driver},
    },
})
```

Credentials are resolved automatically from Application Default Credentials (ADC) — environment variables, `gcloud auth application-default login`, workload identity, and so on.

## Object Name Structure

Payloads are stored under content-addressable object names derived from a SHA-256 hash of the serialized payload bytes, segmented by Namespace and Workflow/Standalone Activity identifiers, or by Nexus Endpoint, Service and Operation, when the target is available:

```
# Workflow payload
v0/ns/<namespace>/wt/<workflow-type>/wi/<workflow-id>/ri/<run-id>/d/sha256/<hash>

# Standalone Activity payload
v0/ns/<namespace>/at/<activity-type>/ai/<activity-id>/ri/<run-id>/d/sha256/<hash>

# Nexus Operation payload
v0/ep/<endpoint>/sv/<service>/op/<operation>/d/sha256/<hash>

# No target, or a Nexus target without an Endpoint: namespace of the client or worker
v0/ns/<namespace>/d/sha256/<hash>
```

Characters outside GCS's safe set are percent-encoded per byte of their UTF-8 representation. GCS forbids carriage-return, line-feed, and the literal segments `.` and `..`, and strongly recommends avoiding `# [ ] * ? : " < > |` and control characters; those characters plus `/` and `%` are encoded, leaving all other Unicode intact. Empty segments are replaced with `null`. See the [GCS object naming documentation](https://cloud.google.com/storage/docs/objects#naming) for details.

A name that would exceed GCS's 1,024-byte limit keeps only its Namespace or Endpoint scope: `v0/ns/<namespace>/d/sha256/<hash>` or `v0/ep/<endpoint>/d/sha256/<hash>`.

## Notes

- Nexus Operation payloads are scoped by Endpoint, not Namespace: the caller and the handler of an Operation can run in different Namespaces, and each reads what the other stores. Grant both access to the `v0/ep/<endpoint>/` prefix. Until both sides run an SDK version with Nexus targets against server 1.30.0 or later, some of an Operation's payloads are written outside `v0/ep/`, scoped by the writing side's Namespace instead: by a handler on an older server or SDK version, and by a caller on an older SDK version. Until then, also grant each side read access to the other side's `v0/ns/<namespace>/` prefix.
- Any driver used to store payloads must also be configured on the component that retrieves them. If the client stores Workflow inputs using this driver, the worker must include it in its `ExternalStorage.Drivers` list to retrieve them.
- The target GCS bucket must already exist.
- Identical serialized bytes within the same Namespace and Workflow (or Standalone Activity) share the same GCS object and the object name is content-addressable within that scope. The same bytes used across different Workflows or Namespaces produce distinct GCS objects because the object name includes the Namespace and Workflow/Standalone Activity identifiers.
- Only payloads at or above `ExternalStorage.PayloadSizeThreshold` (default: 256 KiB) are offloaded; smaller payloads are stored inline. Set `ExternalStorage.PayloadSizeThreshold` to `0` or leave unset to use the default threshold. To store all payloads in external storage, set `ExternalStorage.PayloadSizeThreshold` to `1`.
- `Options.MaxPayloadSize` (default: 50 MiB) sets a hard upper limit on the serialized size of any single payload. An error is returned at store time if a payload exceeds this limit.
- Override `Options.DriverName` only when registering multiple `gcsdriver` instances with distinct configurations under the same `ExternalStorage.Drivers` list.

## Dynamic Bucket Selection

To select the GCS bucket per payload, pass a `BucketFunc` as `Options.Bucket` instead of using `StaticBucket`:

```go
driver, err := gcsdriver.NewDriver(gcsdriver.Options{
    Client: gcssdk.NewClient(gcsClient),
    Bucket: func(ctx converter.StorageDriverStoreContext, payload *commonpb.Payload) string {
        if len(payload.GetData()) > 10*1024*1024 {
            return "large-payloads"
        }
        return "small-payloads"
    },
})
```

The above example stores payloads in the `large-payloads` bucket if their size is greater than 10 MiB; otherwise, the payloads are stored in the `small-payloads` bucket.

## Required IAM Permissions

The Google Cloud credentials used by your Storage client must have the following IAM permissions on the target bucket:

- `storage.objects.create` — required by components that store payloads (typically the Temporal Client and Workers sending Workflow/Activity inputs and results).
- `storage.objects.get` — required by all components. The driver checks for existing objects before uploading (content-addressable deduplication), so storing requires this permission in addition to `create`. Retrieval also uses this permission to download payloads.

The predefined `roles/storage.objectUser` role includes both permissions. Components that only retrieve payloads can use the narrower `roles/storage.objectViewer` role.

## Data Retention

The driver creates objects but never deletes them. Without a cleanup policy the bucket will grow indefinitely and accrue unbounded storage costs. Configure a [GCS Object Lifecycle Management](https://cloud.google.com/storage/docs/lifecycle) rule on the bucket to automatically delete objects older than your maximum workflow run timeout plus your namespace retention period. See [External Storage Lifecycle](https://docs.temporal.io/external-storage#lifecycle) for details on determining the appropriate retention window.

## Custom GCS Driver Client Implementations

To use a GCS-compatible storage service or a different client library, implement the `Client` interface directly. It has no dependency on any Google Cloud package:

```go
type Client interface {
    PutObject(ctx context.Context, bucket, key string, data []byte) error
    ObjectExists(ctx context.Context, bucket, key string) (bool, error)
    GetObject(ctx context.Context, bucket, key string) ([]byte, error)
}
```

Pass your implementation as `Options.Client` when calling `NewDriver`.
