package gcsdriver

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	commonpb "go.temporal.io/api/common/v1"
	"go.temporal.io/sdk/converter"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"google.golang.org/protobuf/proto"
)

// memClient is an in-memory GCS Storage Client for unit testing.
type memClient struct {
	mu       sync.RWMutex
	data     map[string][]byte // key: "bucket/key"
	putCount atomic.Int64
	describe map[string]string
}

func newMemClient() *memClient {
	return &memClient{
		data:     make(map[string][]byte),
		describe: map[string]string{"client_project_id": "my-project"},
	}
}

func memKey(bucket, key string) string { return bucket + "/" + key }

func (m *memClient) PutObject(_ context.Context, bucket, key string, data []byte) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.putCount.Add(1)
	cp := make([]byte, len(data))
	copy(cp, data)
	m.data[memKey(bucket, key)] = cp
	return nil
}

func (m *memClient) ObjectExists(_ context.Context, bucket, key string) (bool, error) {
	m.mu.RLock()
	defer m.mu.RUnlock()
	_, ok := m.data[memKey(bucket, key)]
	return ok, nil
}

func (m *memClient) GetObject(_ context.Context, bucket, key string) ([]byte, error) {
	m.mu.RLock()
	defer m.mu.RUnlock()
	d, ok := m.data[memKey(bucket, key)]
	if !ok {
		return nil, fmt.Errorf("not found: %s/%s", bucket, key)
	}
	cp := make([]byte, len(d))
	copy(cp, d)
	return cp, nil
}

func (m *memClient) Describe() map[string]string { return m.describe }

func testPayload(data string) *commonpb.Payload {
	return &commonpb.Payload{
		Metadata: map[string][]byte{"encoding": []byte("binary/plain")},
		Data:     []byte(data),
	}
}

func newDriver(t *testing.T, client Client) converter.StorageDriver {
	t.Helper()
	d, err := NewDriver(Options{
		Client: client,
		Bucket: StaticBucket("test-bucket"),
	})
	require.NoError(t, err)
	return d
}

func storeCtx() converter.StorageDriverStoreContext {
	return converter.StorageDriverStoreContext{Context: context.Background()}
}

func storeCtxWithTarget(target converter.StorageDriverTargetInfo) converter.StorageDriverStoreContext {
	return converter.StorageDriverStoreContext{Context: context.Background(), Target: target}
}

func retrieveCtx() converter.StorageDriverRetrieveContext {
	return converter.StorageDriverRetrieveContext{Context: context.Background()}
}

// --- Constructor tests ---

func TestNewGCSStorageDriver_Defaults(t *testing.T) {
	mc := newMemClient()
	d, err := NewDriver(Options{
		Client: mc,
		Bucket: StaticBucket("b"),
	})
	require.NoError(t, err)
	typedDriver, ok := d.(*gcsStorageDriver)
	require.True(t, ok, "expected *gcsStorageDriver, got %T", d)
	assert.Equal(t, "gcp.gcsdriver", typedDriver.Name())
	assert.Equal(t, "gcp.gcsdriver", typedDriver.Type())
	assert.Equal(t, 50*1024*1024, typedDriver.maxPayloadSize)
}

func TestNewGCSStorageDriver_CustomName(t *testing.T) {
	mc := newMemClient()
	d, err := NewDriver(Options{
		Client:     mc,
		Bucket:     StaticBucket("b"),
		DriverName: "custom-name",
	})
	require.NoError(t, err)
	assert.Equal(t, "custom-name", d.Name())
}

func TestNewGCSStorageDriver_NilClient(t *testing.T) {
	_, err := NewDriver(Options{
		Bucket: StaticBucket("b"),
	})
	assert.EqualError(t, err, "client is required")
}

func TestNewGCSStorageDriver_NilBucketFunc(t *testing.T) {
	_, err := NewDriver(Options{
		Client: newMemClient(),
	})
	assert.EqualError(t, err, "bucket is required")
}

func TestNewGCSStorageDriver_NegativeMaxPayloadSize(t *testing.T) {
	_, err := NewDriver(Options{
		Client:         newMemClient(),
		Bucket:         StaticBucket("b"),
		MaxPayloadSize: -1,
	})
	assert.EqualError(t, err, "MaxPayloadSize must be positive, got -1")
}

// --- StaticBucket tests ---

func TestStaticBucket(t *testing.T) {
	fn := StaticBucket("my-bucket")
	assert.Equal(t, "my-bucket", fn(converter.StorageDriverStoreContext{Context: context.Background()}, nil))
	assert.Equal(t, "my-bucket", fn(converter.StorageDriverStoreContext{Context: context.Background()}, testPayload("x")))
}

// --- Store tests ---

func TestStore_SinglePayload(t *testing.T) {
	mc := newMemClient()
	d := newDriver(t, mc)
	p := testPayload("hello")

	claims, err := d.Store(storeCtx(), []*commonpb.Payload{p})
	require.NoError(t, err)
	require.Len(t, claims, 1)

	assert.Equal(t, "test-bucket", claims[0].ClaimData["bucket"])
	assert.Equal(t, "sha256", claims[0].ClaimData["hash_algorithm"])
	assert.NotEmpty(t, claims[0].ClaimData["object_name"])
	assert.NotEmpty(t, claims[0].ClaimData["hash_value"])

	// Verify object name format.
	data, _ := proto.Marshal(p)
	h := sha256.Sum256(data)
	expectedDigest := hex.EncodeToString(h[:])
	assert.Equal(t, "v0/ns/null/d/sha256/"+expectedDigest, claims[0].ClaimData["object_name"])
	assert.Equal(t, expectedDigest, claims[0].ClaimData["hash_value"])
}

// Claims must stay readable by v0.1.0, which looks for the object name under
// "key".
func TestStore_WritesLegacyObjectNameClaim(t *testing.T) {
	d := newDriver(t, newMemClient())

	claims, err := d.Store(storeCtx(), []*commonpb.Payload{testPayload("hello")})
	require.NoError(t, err)
	require.Len(t, claims, 1)

	assert.Equal(t, claims[0].ClaimData[claimKeyObjectName], claims[0].ClaimData[claimKeyObjectNameLegacy])
}

func TestStore_EmptyPayloads(t *testing.T) {
	mc := newMemClient()
	d := newDriver(t, mc)

	claims, err := d.Store(storeCtx(), []*commonpb.Payload{})
	require.NoError(t, err)
	assert.Empty(t, claims)
}

func TestStore_Deduplication(t *testing.T) {
	mc := newMemClient()
	d := newDriver(t, mc)
	p := testPayload("duplicate-me")

	_, err := d.Store(storeCtx(), []*commonpb.Payload{p})
	require.NoError(t, err)
	assert.Equal(t, int64(1), mc.putCount.Load())

	// Store same payload again — should skip the upload.
	_, err = d.Store(storeCtx(), []*commonpb.Payload{p})
	require.NoError(t, err)
	assert.Equal(t, int64(1), mc.putCount.Load())
}

func TestStore_MultiplePayloads(t *testing.T) {
	mc := newMemClient()
	d := newDriver(t, mc)

	payloads := []*commonpb.Payload{
		testPayload("a"),
		testPayload("b"),
		testPayload("c"),
	}

	claims, err := d.Store(storeCtx(), payloads)
	require.NoError(t, err)
	require.Len(t, claims, 3)

	// Each should have unique object names.
	names := map[string]bool{}
	for _, c := range claims {
		names[c.ClaimData[claimKeyObjectName]] = true
	}
	assert.Len(t, names, 3)
}

func TestStore_MaxPayloadSizeExceeded(t *testing.T) {
	mc := newMemClient()
	d, err := NewDriver(Options{
		Client:         mc,
		Bucket:         StaticBucket("b"),
		MaxPayloadSize: 10, // very small
	})
	require.NoError(t, err)

	p := testPayload("this payload is definitely larger than 10 bytes when serialized")
	_, err = d.Store(storeCtx(), []*commonpb.Payload{p})
	assert.ErrorContains(t, err, "payload size ")
	assert.ErrorContains(t, err, " exceeds maximum 10")
}

func TestStore_DynamicBucket(t *testing.T) {
	mc := newMemClient()
	d, err := NewDriver(Options{
		Client: mc,
		Bucket: func(_ converter.StorageDriverStoreContext, p *commonpb.Payload) string {
			if string(p.Data) == "a" {
				return "bucket-a"
			}
			return "bucket-b"
		},
	})
	require.NoError(t, err)

	claims, err := d.Store(storeCtx(), []*commonpb.Payload{
		testPayload("a"),
		testPayload("b"),
	})
	require.NoError(t, err)
	require.Len(t, claims, 2)

	buckets := map[string]bool{}
	for _, c := range claims {
		buckets[c.ClaimData["bucket"]] = true
	}
	assert.True(t, buckets["bucket-a"])
	assert.True(t, buckets["bucket-b"])
}

// errClient wraps a memClient and injects errors.
type errClient struct {
	*memClient
	putErr    error
	getErr    error
	existsErr error
}

func (e *errClient) PutObject(ctx context.Context, bucket, key string, data []byte) error {
	if e.putErr != nil {
		return e.putErr
	}
	return e.memClient.PutObject(ctx, bucket, key, data)
}

func (e *errClient) ObjectExists(ctx context.Context, bucket, key string) (bool, error) {
	if e.existsErr != nil {
		return false, e.existsErr
	}
	return e.memClient.ObjectExists(ctx, bucket, key)
}

func (e *errClient) GetObject(ctx context.Context, bucket, key string) ([]byte, error) {
	if e.getErr != nil {
		return nil, e.getErr
	}
	return e.memClient.GetObject(ctx, bucket, key)
}

func TestStore_PutObjectError(t *testing.T) {
	ec := &errClient{
		memClient: newMemClient(),
		putErr:    errors.New("access denied"),
	}
	d := newDriver(t, ec)

	_, err := d.Store(storeCtx(), []*commonpb.Payload{testPayload("x")})
	assert.ErrorContains(t, err, "upload failed [bucket=test-bucket, object_name=")
	assert.ErrorContains(t, err, ", client_project_id=my-project]: access denied")
}

func TestStore_ObjectExistsError(t *testing.T) {
	ec := &errClient{
		memClient: newMemClient(),
		existsErr: errors.New("network timeout"),
	}
	d := newDriver(t, ec)

	_, err := d.Store(storeCtx(), []*commonpb.Payload{testPayload("x")})
	assert.ErrorContains(t, err, "existence check failed [bucket=test-bucket, object_name=")
	assert.ErrorContains(t, err, ", client_project_id=my-project]: network timeout")
}

// --- Retrieve tests ---

func TestRetrieve_RoundTrip(t *testing.T) {
	mc := newMemClient()
	d := newDriver(t, mc)

	original := testPayload("round-trip data")
	claims, err := d.Store(storeCtx(), []*commonpb.Payload{original})
	require.NoError(t, err)

	restored, err := d.Retrieve(retrieveCtx(), claims)
	require.NoError(t, err)
	require.Len(t, restored, 1)

	assert.True(t, proto.Equal(original, restored[0]),
		"restored payload should equal original")
}

func TestRetrieve_MultiplePayloads(t *testing.T) {
	mc := newMemClient()
	d := newDriver(t, mc)

	originals := []*commonpb.Payload{
		testPayload("x"),
		testPayload("y"),
		testPayload("z"),
	}
	claims, err := d.Store(storeCtx(), originals)
	require.NoError(t, err)

	restored, err := d.Retrieve(retrieveCtx(), claims)
	require.NoError(t, err)
	require.Len(t, restored, 3)
	for i, orig := range originals {
		assert.True(t, proto.Equal(orig, restored[i]))
	}
}

func TestRetrieve_HashVerificationFailure(t *testing.T) {
	mc := newMemClient()
	d := newDriver(t, mc)

	claims, err := d.Store(storeCtx(), []*commonpb.Payload{testPayload("legit")})
	require.NoError(t, err)

	// Tamper with the stored data.
	for k := range mc.data {
		mc.data[k] = []byte("corrupted")
	}

	_, err = d.Retrieve(retrieveCtx(), claims)
	require.ErrorContains(t, err, "integrity check failed [bucket=test-bucket, object_name=")
	assert.NotContains(t, err.Error(), sha256Hex([]byte("corrupted")))
}

func TestRetrieve_UnsupportedHashAlgorithm(t *testing.T) {
	mc := newMemClient()
	d := newDriver(t, mc)

	claims, err := d.Store(storeCtx(), []*commonpb.Payload{testPayload("data")})
	require.NoError(t, err)

	// Override hash algorithm.
	claims[0].ClaimData["hash_algorithm"] = "md5"

	_, err = d.Retrieve(retrieveCtx(), claims)
	assert.EqualError(t, err, `unsupported hash algorithm "md5"`)
}

func TestRetrieve_ObjectNotFound(t *testing.T) {
	mc := newMemClient()
	d := newDriver(t, mc)

	claims := []converter.StorageDriverClaim{{
		ClaimData: map[string]string{
			"bucket":         "test-bucket",
			"object_name":    "v0/d/sha256/nonexistent",
			"hash_algorithm": "sha256",
			"hash_value":     "abc",
		},
	}}

	_, err := d.Retrieve(retrieveCtx(), claims)
	assert.EqualError(t, err, "download failed [bucket=test-bucket, object_name=v0/d/sha256/nonexistent, client_project_id=my-project]: not found: test-bucket/v0/d/sha256/nonexistent")
}

func TestRetrieve_ClaimMissingBucket(t *testing.T) {
	d := newDriver(t, newMemClient())
	claims := []converter.StorageDriverClaim{{
		ClaimData: map[string]string{claimKeyObjectName: "v0/d/sha256/abc"},
	}}
	_, err := d.Retrieve(retrieveCtx(), claims)
	assert.EqualError(t, err, `claim missing field "bucket"`)
}

func TestRetrieve_ClaimMissingObjectName(t *testing.T) {
	d := newDriver(t, newMemClient())
	claims := []converter.StorageDriverClaim{{
		ClaimData: map[string]string{claimKeyBucket: "test-bucket"},
	}}
	_, err := d.Retrieve(retrieveCtx(), claims)
	assert.EqualError(t, err, `claim missing field "object_name"`)
}

// Claims written by v0.1.0 carry the object name under "key".
func TestRetrieve_LegacyObjectNameClaim(t *testing.T) {
	mc := newMemClient()
	d := newDriver(t, mc)
	original := testPayload("stored by v0.1.0")

	claims, err := d.Store(storeCtx(), []*commonpb.Payload{original})
	require.NoError(t, err)
	require.Len(t, claims, 1)

	legacy := converter.StorageDriverClaim{ClaimData: map[string]string{
		claimKeyBucket:           claims[0].ClaimData[claimKeyBucket],
		claimKeyObjectNameLegacy: claims[0].ClaimData[claimKeyObjectName],
		claimKeyHashAlgorithm:    claims[0].ClaimData[claimKeyHashAlgorithm],
		claimKeyHashValue:        claims[0].ClaimData[claimKeyHashValue],
	}}

	restored, err := d.Retrieve(retrieveCtx(), []converter.StorageDriverClaim{legacy})
	require.NoError(t, err)
	require.Len(t, restored, 1)
	assert.True(t, proto.Equal(original, restored[0]))
}

func TestRetrieve_NilClaimData(t *testing.T) {
	d := newDriver(t, newMemClient())
	_, err := d.Retrieve(retrieveCtx(), []converter.StorageDriverClaim{{}})
	assert.EqualError(t, err, `claim missing field "bucket"`)
}

func TestRetrieve_GetObjectError(t *testing.T) {
	mc := newMemClient()
	ec := &errClient{memClient: mc, getErr: errors.New("throttled")}
	d := newDriver(t, ec)

	// Store with real client, then retrieve with error client.
	realDriver := newDriver(t, mc)
	claims, err := realDriver.Store(storeCtx(), []*commonpb.Payload{testPayload("data")})
	require.NoError(t, err)

	_, err = d.Retrieve(retrieveCtx(), claims)
	assert.ErrorContains(t, err, "download failed [bucket=test-bucket, object_name=")
	assert.ErrorContains(t, err, ", client_project_id=my-project]: throttled")
}

func TestRetrieve_ClaimMissingHashAlgorithm(t *testing.T) {
	mc := newMemClient()
	d := newDriver(t, mc)

	claims, err := d.Store(storeCtx(), []*commonpb.Payload{testPayload("x")})
	require.NoError(t, err)
	delete(claims[0].ClaimData, claimKeyHashAlgorithm)

	_, err = d.Retrieve(retrieveCtx(), claims)
	assert.EqualError(t, err, `claim missing field "hash_algorithm"`)
}

func TestRetrieve_ClaimMissingHashValue(t *testing.T) {
	mc := newMemClient()
	d := newDriver(t, mc)

	claims, err := d.Store(storeCtx(), []*commonpb.Payload{testPayload("x")})
	require.NoError(t, err)
	delete(claims[0].ClaimData, claimKeyHashValue)

	_, err = d.Retrieve(retrieveCtx(), claims)
	assert.EqualError(t, err, `claim missing field "hash_value"`)
}

// --- Object name generation tests ---

func TestObjectName_NoTarget(t *testing.T) {
	assert.Equal(t, "v0/ns/null/d/sha256/abc123", objectName(nil, "", "abc123"))
}

func TestObjectName_NoTargetWithNamespace(t *testing.T) {
	assert.Equal(t, "v0/ns/my%2Fns/d/sha256/abc123", objectName(nil, "my/ns", "abc123"))
}

func TestObjectName_NexusInfo(t *testing.T) {
	target := converter.StorageDriverNexusInfo{Endpoint: "my/endpoint", Service: "my-service", Operation: "my-op"}
	assert.Equal(t,
		"v0/ep/my%2Fendpoint/sv/my-service/op/my-op/d/sha256/abc123",
		objectName(target, "ambient-ns", "abc123"),
	)
}

func TestObjectName_NexusInfo_EmptyFields(t *testing.T) {
	target := converter.StorageDriverNexusInfo{Endpoint: "my-endpoint"}
	assert.Equal(t, "v0/ep/my-endpoint/sv/null/op/null/d/sha256/abc123", objectName(target, "ambient-ns", "abc123"))
}

func TestObjectName_NexusInfoWithoutEndpointUsesAmbientNamespace(t *testing.T) {
	target := converter.StorageDriverNexusInfo{Service: "my-service", Operation: "my-op"}
	assert.Equal(t, "v0/ns/my%2Fns/d/sha256/abc123", objectName(target, "my/ns", "abc123"))
}

func TestObjectName_TargetNamespaceOverridesAmbient(t *testing.T) {
	workflowTarget := converter.StorageDriverWorkflowInfo{
		Namespace:    "target-ns",
		WorkflowType: "MyWorkflow",
		WorkflowID:   "wf-123",
		RunID:        "run-456",
	}
	assert.Equal(t,
		"v0/ns/target-ns/wt/MyWorkflow/wi/wf-123/ri/run-456/d/sha256/abc123",
		objectName(workflowTarget, "ambient-ns", "abc123"),
	)
	activityTarget := converter.StorageDriverActivityInfo{
		Namespace:    "target-ns",
		ActivityType: "MyActivity",
		ActivityID:   "act-789",
		RunID:        "run-abc",
	}
	assert.Equal(t,
		"v0/ns/target-ns/at/MyActivity/ai/act-789/ri/run-abc/d/sha256/abc123",
		objectName(activityTarget, "ambient-ns", "abc123"),
	)
	assert.Equal(t,
		"v0/ns/null/wt/null/wi/null/ri/null/d/sha256/abc123",
		objectName(converter.StorageDriverWorkflowInfo{}, "ambient-ns", "abc123"),
	)
}

func TestObjectName_WorkflowInfo(t *testing.T) {
	target := converter.StorageDriverWorkflowInfo{
		Namespace:    "default",
		WorkflowType: "MyWorkflow",
		WorkflowID:   "wf-123",
		RunID:        "run-456",
	}
	assert.Equal(t,
		"v0/ns/default/wt/MyWorkflow/wi/wf-123/ri/run-456/d/sha256/abc123",
		objectName(target, "", "abc123"),
	)
}

func TestObjectName_ActivityInfo(t *testing.T) {
	target := converter.StorageDriverActivityInfo{
		Namespace:    "default",
		ActivityType: "MyActivity",
		ActivityID:   "act-789",
		RunID:        "run-abc",
	}
	assert.Equal(t,
		"v0/ns/default/at/MyActivity/ai/act-789/ri/run-abc/d/sha256/abc123",
		objectName(target, "", "abc123"),
	)
}

func TestObjectName_WorkflowInfo_EmptyFields(t *testing.T) {
	// Empty strings should fall back to "null" in each segment.
	target := converter.StorageDriverWorkflowInfo{
		Namespace: "my-ns",
		// WorkflowType, WorkflowID, RunID intentionally empty
	}
	assert.Equal(t,
		"v0/ns/my-ns/wt/null/wi/null/ri/null/d/sha256/abc123",
		objectName(target, "", "abc123"),
	)
}

func TestObjectName_ActivityInfo_EmptyFields(t *testing.T) {
	target := converter.StorageDriverActivityInfo{
		Namespace: "my-ns",
		// ActivityType, ActivityID, RunID intentionally empty
	}
	assert.Equal(t,
		"v0/ns/my-ns/at/null/ai/null/ri/null/d/sha256/abc123",
		objectName(target, "", "abc123"),
	)
}

func TestObjectName_WorkflowInfo_SpecialChars(t *testing.T) {
	// GCS encoding: / and % are encoded, but spaces, +, = are left intact.
	target := converter.StorageDriverWorkflowInfo{
		Namespace:    "my namespace",
		WorkflowType: "my/workflow",
		WorkflowID:   "wf id+1",
		RunID:        "run=abc",
	}
	name := objectName(target, "", "abc123")
	assert.Equal(t,
		"v0/ns/my namespace/wt/my%2Fworkflow/wi/wf id+1/ri/run=abc/d/sha256/abc123",
		name,
	)
}

func TestObjectName_LongNameFallback(t *testing.T) {
	// When the generated object name exceeds 1024 bytes, objectName falls back
	// to the generic digest-only path.
	longID := strings.Repeat("x", 300)
	target := converter.StorageDriverWorkflowInfo{
		Namespace:    longID,
		WorkflowType: longID,
		WorkflowID:   longID,
		RunID:        longID,
	}
	name := objectName(target, "", "abc123")
	assert.Equal(t, "v0/ns/"+longID+"/d/sha256/abc123", name)
	assert.Equal(t, name, objectName(target, "ambient-ns", "abc123"))

	activityTarget := converter.StorageDriverActivityInfo{
		Namespace:    longID,
		ActivityType: longID,
		ActivityID:   longID,
		RunID:        longID,
	}
	assert.Equal(t, name, objectName(activityTarget, "ambient-ns", "abc123"))
}

func TestObjectName_NexusInfoLongNameFallback(t *testing.T) {
	longName := strings.Repeat("x", 600)
	target := converter.StorageDriverNexusInfo{Endpoint: "my-endpoint", Service: longName, Operation: longName}
	assert.Equal(t, "v0/ep/my-endpoint/d/sha256/abc123", objectName(target, "ambient-ns", "abc123"))
}

func TestObjectName_NameAtLimitIsKept(t *testing.T) {
	digest := strings.Repeat("a", 64)
	prefix := "v0/ns/my-ns/wt/MyWorkflow/wi/"
	suffix := "/ri/run-456/d/sha256/" + digest
	target := converter.StorageDriverWorkflowInfo{
		Namespace:    "my-ns",
		WorkflowType: "MyWorkflow",
		WorkflowID:   strings.Repeat("x", maxGCSObjectNameBytes-len(prefix)-len(suffix)),
		RunID:        "run-456",
	}
	name := objectName(target, "", digest)
	assert.Equal(t, prefix+target.WorkflowID+suffix, name)
	assert.Len(t, name, maxGCSObjectNameBytes)

	target.WorkflowID += "x"
	assert.Equal(t, "v0/ns/my-ns/d/sha256/"+digest, objectName(target, "", digest))
}

func TestObjectName_LongNamespaceIsKept(t *testing.T) {
	// The fallback keeps the namespace even when it alone is over the limit.
	longNamespace := strings.Repeat("x", maxGCSObjectNameBytes)
	assert.Equal(t, "v0/ns/"+longNamespace+"/d/sha256/abc123", objectName(nil, longNamespace, "abc123"))
	target := converter.StorageDriverWorkflowInfo{Namespace: longNamespace, WorkflowType: "MyWorkflow"}
	assert.Equal(t, "v0/ns/"+longNamespace+"/d/sha256/abc123", objectName(target, "", "abc123"))
}

func TestEncodeObjectNameSegment_Empty(t *testing.T) {
	assert.Equal(t, "null", encodeObjectNameSegment(""))
}

func TestEncodeObjectNameSegment_Plain(t *testing.T) {
	assert.Equal(t, "hello-world_v2.0", encodeObjectNameSegment("hello-world_v2.0"))
}

func TestEncodeObjectNameSegment_Slash(t *testing.T) {
	assert.Equal(t, "a%2Fb", encodeObjectNameSegment("a/b"))
}

func TestEncodeObjectNameSegment_Percent(t *testing.T) {
	assert.Equal(t, "100%25done", encodeObjectNameSegment("100%done"))
}

func TestEncodeObjectNameSegment_UnsafeChars(t *testing.T) {
	// All GCS-unsafe ASCII chars: # [ ] * ? : " < > |
	assert.Equal(t, "a%23b", encodeObjectNameSegment("a#b"))
	assert.Equal(t, "a%5Bb%5D", encodeObjectNameSegment("a[b]"))
	assert.Equal(t, "a%2Ab", encodeObjectNameSegment("a*b"))
	assert.Equal(t, "a%3Fb", encodeObjectNameSegment("a?b"))
	assert.Equal(t, "a%3Ab", encodeObjectNameSegment("a:b"))
	assert.Equal(t, "a%22b", encodeObjectNameSegment("a\"b"))
	assert.Equal(t, "a%3Cb%3E", encodeObjectNameSegment("a<b>"))
	assert.Equal(t, "a%7Cb", encodeObjectNameSegment("a|b"))
}

func TestEncodeObjectNameSegment_ControlChars(t *testing.T) {
	assert.Equal(t, "a%00b", encodeObjectNameSegment("a\x00b"))
	assert.Equal(t, "a%0Ab", encodeObjectNameSegment("a\nb"))
	assert.Equal(t, "a%0Db", encodeObjectNameSegment("a\rb"))
	assert.Equal(t, "a%7Fb", encodeObjectNameSegment("a\x7fb"))
}

func TestEncodeObjectNameSegment_Dot(t *testing.T) {
	assert.Equal(t, "%2E", encodeObjectNameSegment("."))
	assert.Equal(t, "%2E%2E", encodeObjectNameSegment(".."))
	// "..." is fine, not a forbidden segment.
	assert.Equal(t, "...", encodeObjectNameSegment("..."))
}

func TestEncodeObjectNameSegment_Unicode(t *testing.T) {
	// Unicode should be left intact (not percent-encoded).
	assert.Equal(t, "日本語", encodeObjectNameSegment("日本語"))
	assert.Equal(t, "café", encodeObjectNameSegment("café"))
}

func TestEncodeObjectNameSegment_SpacesAndSymbols(t *testing.T) {
	// Spaces, +, =, @, etc. are safe for GCS and should not be encoded.
	assert.Equal(t, "hello world", encodeObjectNameSegment("hello world"))
	assert.Equal(t, "a+b=c@d", encodeObjectNameSegment("a+b=c@d"))
}

func TestSha256Hex(t *testing.T) {
	data := []byte("test")
	h := sha256.Sum256(data)
	expected := hex.EncodeToString(h[:])
	assert.Equal(t, expected, sha256Hex(data))
}

// --- Store with target context tests ---

func TestStore_WithWorkflowTarget(t *testing.T) {
	mc := newMemClient()
	d := newDriver(t, mc)
	p := testPayload("workflow payload")

	target := converter.StorageDriverWorkflowInfo{
		Namespace:    "default",
		WorkflowType: "MyWorkflow",
		WorkflowID:   "wf-123",
		RunID:        "run-456",
	}
	claims, err := d.Store(storeCtxWithTarget(target), []*commonpb.Payload{p})
	require.NoError(t, err)
	require.Len(t, claims, 1)

	name := claims[0].ClaimData[claimKeyObjectName]
	assert.Contains(t, name, "v0/ns/default/wt/MyWorkflow/wi/wf-123/ri/run-456/d/sha256/")
}

func TestStore_WithActivityTarget(t *testing.T) {
	mc := newMemClient()
	d := newDriver(t, mc)
	p := testPayload("activity payload")

	target := converter.StorageDriverActivityInfo{
		Namespace:    "default",
		ActivityType: "MyActivity",
		ActivityID:   "act-789",
		RunID:        "run-abc",
	}
	claims, err := d.Store(storeCtxWithTarget(target), []*commonpb.Payload{p})
	require.NoError(t, err)
	require.Len(t, claims, 1)

	name := claims[0].ClaimData[claimKeyObjectName]
	assert.Contains(t, name, "v0/ns/default/at/MyActivity/ai/act-789/ri/run-abc/d/sha256/")
}

func TestStore_RoundTrip_WithWorkflowTarget(t *testing.T) {
	mc := newMemClient()
	d := newDriver(t, mc)
	original := testPayload("round-trip with target")

	target := converter.StorageDriverWorkflowInfo{
		Namespace:    "default",
		WorkflowType: "MyWorkflow",
		WorkflowID:   "wf-123",
		RunID:        "run-456",
	}
	claims, err := d.Store(storeCtxWithTarget(target), []*commonpb.Payload{original})
	require.NoError(t, err)

	restored, err := d.Retrieve(retrieveCtx(), claims)
	require.NoError(t, err)
	require.Len(t, restored, 1)
	assert.True(t, proto.Equal(original, restored[0]))
}

func TestStore_DifferentTargets_SamePayload_DifferentObjectNames(t *testing.T) {
	// The same payload stored under different targets produces different object
	// names.
	mc := newMemClient()
	d := newDriver(t, mc)
	p := testPayload("shared payload")

	wfTarget := converter.StorageDriverWorkflowInfo{Namespace: "ns", WorkflowID: "wf-1", RunID: "run-1"}
	actTarget := converter.StorageDriverActivityInfo{Namespace: "ns", ActivityID: "act-1", RunID: "run-1"}

	wfClaims, err := d.Store(storeCtxWithTarget(wfTarget), []*commonpb.Payload{p})
	require.NoError(t, err)

	actClaims, err := d.Store(storeCtxWithTarget(actTarget), []*commonpb.Payload{p})
	require.NoError(t, err)

	assert.NotEqual(t, wfClaims[0].ClaimData[claimKeyObjectName], actClaims[0].ClaimData[claimKeyObjectName])
}

func TestDescribeClient_EmptyDescribe(t *testing.T) {
	mc := newMemClient()
	mc.describe = map[string]string{}
	assert.Equal(t, "", describeClient(mc))
}

func TestDescribeClient_NilDescribe(t *testing.T) {
	mc := newMemClient()
	mc.describe = nil
	assert.Nil(t, mc.Describe())
	assert.Equal(t, "", describeClient(mc))
}

func TestDescribeClient_SingleEntry(t *testing.T) {
	mc := newMemClient()
	mc.describe = map[string]string{"client_project_id": "my-project"}
	assert.Equal(t, ", client_project_id=my-project", describeClient(mc))
}

func TestDescribeClient_MultipleEntries(t *testing.T) {
	mc := newMemClient()
	mc.describe = map[string]string{"client_project_id": "my-project", "foo": "bar"}
	// Keys are sorted for deterministic output.
	assert.Equal(t, ", client_project_id=my-project, foo=bar", describeClient(mc))
}

// --- Concurrency tests ---

// blockingClient is a Client whose PutObject and GetObject block until
// explicitly released. It tracks the peak number of concurrent in-flight
// operations.
type blockingClient struct {
	memClient
	gate          chan struct{} // close to release all blocked goroutines
	inflight      atomic.Int64
	peakInflight  atomic.Int64
	putErr        error
	getErr        error
	existsReturns bool
}

func newBlockingClient(existsReturns bool) *blockingClient {
	return &blockingClient{
		memClient:     *newMemClient(),
		gate:          make(chan struct{}),
		existsReturns: existsReturns,
	}
}

func (b *blockingClient) ObjectExists(_ context.Context, _, _ string) (bool, error) {
	return b.existsReturns, nil
}

func (b *blockingClient) PutObject(ctx context.Context, bucket, key string, data []byte) error {
	cur := b.inflight.Add(1)
	// Update peak using CAS loop.
	for {
		peak := b.peakInflight.Load()
		if cur <= peak || b.peakInflight.CompareAndSwap(peak, cur) {
			break
		}
	}
	defer b.inflight.Add(-1)

	select {
	case <-b.gate:
		if b.putErr != nil {
			return b.putErr
		}
		return b.memClient.PutObject(ctx, bucket, key, data)
	case <-ctx.Done():
		return ctx.Err()
	}
}

func (b *blockingClient) GetObject(ctx context.Context, bucket, key string) ([]byte, error) {
	cur := b.inflight.Add(1)
	for {
		peak := b.peakInflight.Load()
		if cur <= peak || b.peakInflight.CompareAndSwap(peak, cur) {
			break
		}
	}
	defer b.inflight.Add(-1)

	select {
	case <-b.gate:
		if b.getErr != nil {
			return nil, b.getErr
		}
		return b.memClient.GetObject(ctx, bucket, key)
	case <-ctx.Done():
		return nil, ctx.Err()
	}
}

// The configured limiter decides concurrency. A no-op limiter runs every
// request at once.
func TestStore_ConcurrencyGovernedByLimiter(t *testing.T) {
	bc := newBlockingClient(false)
	d, err := NewDriver(Options{
		Client: bc,
		Bucket: StaticBucket("test-bucket"),
	})
	require.NoError(t, err)

	payloads := make([]*commonpb.Payload, 20)
	for i := range payloads {
		payloads[i] = testPayload(fmt.Sprintf("payload-%d", i))
	}

	done := make(chan error, 1)
	go func() {
		_, err := d.Store(storeCtx(), payloads)
		done <- err
	}()

	deadline := time.Now().Add(5 * time.Second)
	for time.Now().Before(deadline) {
		if bc.peakInflight.Load() >= 20 {
			break
		}
		time.Sleep(time.Millisecond)
	}
	require.Equal(t, int64(20), bc.peakInflight.Load(),
		"a no-op limiter must not bound the driver")

	close(bc.gate)
	require.NoError(t, <-done)
}

func TestStore_ContextCancellation(t *testing.T) {
	bc := newBlockingClient(false)
	d, err := NewDriver(Options{
		Client: bc,
		Bucket: StaticBucket("test-bucket"),
	})
	require.NoError(t, err)

	payloads := []*commonpb.Payload{testPayload("cancel-me")}

	ctx, cancel := context.WithCancel(context.Background())
	storeContext := converter.StorageDriverStoreContext{Context: ctx}

	done := make(chan error, 1)
	go func() {
		_, err := d.Store(storeContext, payloads)
		done <- err
	}()

	// Wait for the goroutine to be in-flight.
	deadline := time.Now().Add(5 * time.Second)
	for time.Now().Before(deadline) {
		if bc.inflight.Load() > 0 {
			break
		}
		time.Sleep(time.Millisecond)
	}

	cancel()
	err = <-done
	require.Error(t, err)
	assert.ErrorIs(t, err, context.Canceled)
}

func TestRetrieve_ContextCancellation(t *testing.T) {
	// First, store a payload using a normal client so we have a valid claim.
	mc := newMemClient()
	d, err := NewDriver(Options{
		Client: mc,
		Bucket: StaticBucket("test-bucket"),
	})
	require.NoError(t, err)

	payloads := []*commonpb.Payload{testPayload("retrieve-cancel-me")}
	claims, err := d.Store(storeCtx(), payloads)
	require.NoError(t, err)

	// Now create a blocking client with the stored data for retrieval.
	bc := newBlockingClient(false)
	mc.mu.RLock()
	for k, v := range mc.data {
		bc.memClient.data[k] = v
	}
	mc.mu.RUnlock()
	d2, err := NewDriver(Options{
		Client: bc,
		Bucket: StaticBucket("test-bucket"),
	})
	require.NoError(t, err)

	ctx, cancel := context.WithCancel(context.Background())
	retrieveContext := converter.StorageDriverRetrieveContext{Context: ctx}

	done := make(chan error, 1)
	go func() {
		_, err := d2.Retrieve(retrieveContext, claims)
		done <- err
	}()

	// Wait for the goroutine to be in-flight.
	deadline := time.Now().Add(5 * time.Second)
	for time.Now().Before(deadline) {
		if bc.inflight.Load() > 0 {
			break
		}
		time.Sleep(time.Millisecond)
	}

	cancel()
	err = <-done
	require.Error(t, err)
	assert.ErrorIs(t, err, context.Canceled)
}
