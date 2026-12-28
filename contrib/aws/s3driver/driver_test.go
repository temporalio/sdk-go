package s3driver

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

	commonpb "go.temporal.io/api/common/v1"
	"go.temporal.io/sdk/converter"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"google.golang.org/protobuf/proto"
)

// memClient is an in-memory S3StorageClient for unit testing.
type memClient struct {
	mu       sync.RWMutex
	data     map[string][]byte // key: "bucket/key"
	putCount atomic.Int64
	describe map[string]string
}

func newMemClient() *memClient {
	return &memClient{
		data:     make(map[string][]byte),
		describe: map[string]string{"client_region": "ap-southeast-2"},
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

func TestNewS3StorageDriver_Defaults(t *testing.T) {
	mc := newMemClient()
	d, err := NewDriver(Options{
		Client: mc,
		Bucket: StaticBucket("b"),
	})
	require.NoError(t, err)
	typedDriver, ok := d.(*s3StorageDriver)
	require.True(t, ok, "expected *s3Driver, got %T", d)
	assert.Equal(t, "aws.s3driver", typedDriver.Name())
	assert.Equal(t, "aws.s3driver", typedDriver.Type())
	assert.Equal(t, 50*1024*1024, typedDriver.maxPayloadSize)
}

func TestNewS3StorageDriver_CustomName(t *testing.T) {
	mc := newMemClient()
	d, err := NewDriver(Options{
		Client:     mc,
		Bucket:     StaticBucket("b"),
		DriverName: "custom-name",
	})
	require.NoError(t, err)
	assert.Equal(t, "custom-name", d.Name())
}

func TestNewS3StorageDriver_NilClient(t *testing.T) {
	_, err := NewDriver(Options{
		Bucket: StaticBucket("b"),
	})
	assert.EqualError(t, err, "client is required")
}

func TestNewS3StorageDriver_NilBucketFunc(t *testing.T) {
	_, err := NewDriver(Options{
		Client: newMemClient(),
	})
	assert.EqualError(t, err, "bucket is required")
}

func TestNewS3StorageDriver_NegativeMaxPayloadSize(t *testing.T) {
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
	assert.NotEmpty(t, claims[0].ClaimData["key"])
	assert.NotEmpty(t, claims[0].ClaimData["hash_value"])

	// Verify key format.
	data, _ := proto.Marshal(p)
	h := sha256.Sum256(data)
	expectedDigest := hex.EncodeToString(h[:])
	assert.Equal(t, "v0/ns/null/d/sha256/"+expectedDigest, claims[0].ClaimData["key"])
	assert.Equal(t, expectedDigest, claims[0].ClaimData["hash_value"])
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

	// Each should have unique keys.
	keys := map[string]bool{}
	for _, c := range claims {
		keys[c.ClaimData["key"]] = true
	}
	assert.Len(t, keys, 3)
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
	assert.ErrorContains(t, err, "upload failed [bucket=test-bucket, key=")
	assert.ErrorContains(t, err, ", client_region=ap-southeast-2]: access denied")
}

func TestStore_ObjectExistsError(t *testing.T) {
	ec := &errClient{
		memClient: newMemClient(),
		existsErr: errors.New("network timeout"),
	}
	d := newDriver(t, ec)

	_, err := d.Store(storeCtx(), []*commonpb.Payload{testPayload("x")})
	assert.ErrorContains(t, err, "existence check failed [bucket=test-bucket, key=")
	assert.ErrorContains(t, err, ", client_region=ap-southeast-2]: network timeout")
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
	require.ErrorContains(t, err, "integrity check failed [bucket=test-bucket, key=")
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

func TestRetrieve_MissingKey(t *testing.T) {
	mc := newMemClient()
	d := newDriver(t, mc)

	claims := []converter.StorageDriverClaim{{
		ClaimData: map[string]string{
			"bucket":         "test-bucket",
			"key":            "v0/d/sha256/nonexistent",
			"hash_algorithm": "sha256",
			"hash_value":     "abc",
		},
	}}

	_, err := d.Retrieve(retrieveCtx(), claims)
	assert.EqualError(t, err, "download failed [bucket=test-bucket, key=v0/d/sha256/nonexistent, client_region=ap-southeast-2]: not found: test-bucket/v0/d/sha256/nonexistent")
}

func TestRetrieve_ClaimMissingBucket(t *testing.T) {
	d := newDriver(t, newMemClient())
	claims := []converter.StorageDriverClaim{{
		ClaimData: map[string]string{claimKeyKey: "v0/d/sha256/abc"},
	}}
	_, err := d.Retrieve(retrieveCtx(), claims)
	assert.EqualError(t, err, `claim missing field "bucket"`)
}

func TestRetrieve_ClaimMissingKey(t *testing.T) {
	d := newDriver(t, newMemClient())
	claims := []converter.StorageDriverClaim{{
		ClaimData: map[string]string{claimKeyBucket: "test-bucket"},
	}}
	_, err := d.Retrieve(retrieveCtx(), claims)
	assert.EqualError(t, err, `claim missing field "key"`)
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
	assert.ErrorContains(t, err, "download failed [bucket=test-bucket, key=")
	assert.ErrorContains(t, err, ", client_region=ap-southeast-2]: throttled")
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

// --- Key generation tests ---

func TestObjectKey_NoTarget(t *testing.T) {
	assert.Equal(t, "v0/ns/null/d/sha256/abc123", objectKey(nil, "", "abc123"))
}

func TestObjectKey_NoTargetWithNamespace(t *testing.T) {
	assert.Equal(t, "v0/ns/my%2Fns/d/sha256/abc123", objectKey(nil, "my/ns", "abc123"))
}

func TestObjectKey_NexusInfo(t *testing.T) {
	target := converter.StorageDriverNexusInfo{Endpoint: "my/endpoint", Service: "my-service", Operation: "my-op"}
	assert.Equal(t,
		"v0/ep/my%2Fendpoint/sv/my-service/op/my-op/d/sha256/abc123",
		objectKey(target, "ambient-ns", "abc123"),
	)
}

func TestObjectKey_NexusInfo_EmptyFields(t *testing.T) {
	target := converter.StorageDriverNexusInfo{Endpoint: "my-endpoint"}
	assert.Equal(t, "v0/ep/my-endpoint/sv/null/op/null/d/sha256/abc123", objectKey(target, "ambient-ns", "abc123"))
}

func TestObjectKey_NexusInfoWithoutEndpointUsesAmbientNamespace(t *testing.T) {
	target := converter.StorageDriverNexusInfo{Service: "my-service", Operation: "my-op"}
	assert.Equal(t, "v0/ns/my%2Fns/d/sha256/abc123", objectKey(target, "my/ns", "abc123"))
}

func TestObjectKey_TargetNamespaceOverridesAmbient(t *testing.T) {
	workflowTarget := converter.StorageDriverWorkflowInfo{
		Namespace:    "target-ns",
		WorkflowType: "MyWorkflow",
		WorkflowID:   "wf-123",
		RunID:        "run-456",
	}
	assert.Equal(t,
		"v0/ns/target-ns/wt/MyWorkflow/wi/wf-123/ri/run-456/d/sha256/abc123",
		objectKey(workflowTarget, "ambient-ns", "abc123"),
	)
	activityTarget := converter.StorageDriverActivityInfo{
		Namespace:    "target-ns",
		ActivityType: "MyActivity",
		ActivityID:   "act-789",
		RunID:        "run-abc",
	}
	assert.Equal(t,
		"v0/ns/target-ns/at/MyActivity/ai/act-789/ri/run-abc/d/sha256/abc123",
		objectKey(activityTarget, "ambient-ns", "abc123"),
	)
	assert.Equal(t,
		"v0/ns/null/wt/null/wi/null/ri/null/d/sha256/abc123",
		objectKey(converter.StorageDriverWorkflowInfo{}, "ambient-ns", "abc123"),
	)
}

func TestObjectKey_WorkflowInfo(t *testing.T) {
	target := converter.StorageDriverWorkflowInfo{
		Namespace:    "default",
		WorkflowType: "MyWorkflow",
		WorkflowID:   "wf-123",
		RunID:        "run-456",
	}
	assert.Equal(t,
		"v0/ns/default/wt/MyWorkflow/wi/wf-123/ri/run-456/d/sha256/abc123",
		objectKey(target, "", "abc123"),
	)
}

func TestObjectKey_ActivityInfo(t *testing.T) {
	target := converter.StorageDriverActivityInfo{
		Namespace:    "default",
		ActivityType: "MyActivity",
		ActivityID:   "act-789",
		RunID:        "run-abc",
	}
	assert.Equal(t,
		"v0/ns/default/at/MyActivity/ai/act-789/ri/run-abc/d/sha256/abc123",
		objectKey(target, "", "abc123"),
	)
}

func TestObjectKey_WorkflowInfo_EmptyFields(t *testing.T) {
	// Empty strings should fall back to "null" in each segment.
	target := converter.StorageDriverWorkflowInfo{
		Namespace: "my-ns",
		// WorkflowType, WorkflowID, RunID intentionally empty
	}
	assert.Equal(t,
		"v0/ns/my-ns/wt/null/wi/null/ri/null/d/sha256/abc123",
		objectKey(target, "", "abc123"),
	)
}

func TestObjectKey_ActivityInfo_EmptyFields(t *testing.T) {
	target := converter.StorageDriverActivityInfo{
		Namespace: "my-ns",
		// ActivityType, ActivityID, RunID intentionally empty
	}
	assert.Equal(t,
		"v0/ns/my-ns/at/null/ai/null/ri/null/d/sha256/abc123",
		objectKey(target, "", "abc123"),
	)
}

func TestObjectKey_WorkflowInfo_SpecialChars(t *testing.T) {
	// Slashes, spaces, and other special characters must be percent-encoded.
	target := converter.StorageDriverWorkflowInfo{
		Namespace:    "my namespace",
		WorkflowType: "my/workflow",
		WorkflowID:   "wf id+1",
		RunID:        "run=abc",
	}
	key := objectKey(target, "", "abc123")
	assert.Equal(t,
		"v0/ns/my%20namespace/wt/my%2Fworkflow/wi/wf%20id%2B1/ri/run%3Dabc/d/sha256/abc123",
		key,
	)
}

func TestObjectKey_PreservesS3SafeSpecialChars(t *testing.T) {
	target := converter.StorageDriverWorkflowInfo{
		Namespace:  "ns1",
		WorkflowID: "!-_.*'()",
	}
	assert.Equal(t,
		"v0/ns/ns1/wt/null/wi/!-_.*'()/ri/null/d/sha256/abc123",
		objectKey(target, "", "abc123"),
	)
}

func TestObjectKey_EscapesTilde(t *testing.T) {
	target := converter.StorageDriverWorkflowInfo{
		Namespace:  "ns1",
		WorkflowID: "wf~1",
	}
	assert.Equal(t,
		"v0/ns/ns1/wt/null/wi/wf%7E1/ri/null/d/sha256/abc123",
		objectKey(target, "", "abc123"),
	)
}

func TestObjectKey_EscapesNonASCIIAsUTF8Bytes(t *testing.T) {
	target := converter.StorageDriverWorkflowInfo{
		Namespace:  "ns1",
		WorkflowID: "café",
	}
	assert.Equal(t,
		"v0/ns/ns1/wt/null/wi/caf%C3%A9/ri/null/d/sha256/abc123",
		objectKey(target, "", "abc123"),
	)
}

func TestObjectKey_WorkflowSpecExample(t *testing.T) {
	target := converter.StorageDriverWorkflowInfo{
		Namespace:    "payments prod",
		WorkflowType: "ChargeWorkflow",
		WorkflowID:   "order+123=abc",
		RunID:        "3f1d6c7a-8b2e-4f7a-9d0a-87a6f95e4d31",
	}
	assert.Equal(t,
		"v0/ns/payments%20prod/wt/ChargeWorkflow/wi/order%2B123%3Dabc/ri/3f1d6c7a-8b2e-4f7a-9d0a-87a6f95e4d31/d/sha256/abc123",
		objectKey(target, "", "abc123"),
	)
}

func TestObjectKey_ActivitySpecExample(t *testing.T) {
	target := converter.StorageDriverActivityInfo{
		Namespace:    "payments prod",
		ActivityType: "Capture/Charge",
		ActivityID:   "activity id+42",
		RunID:        "9e1d1fd9-2f8a-4c40-93e2-731f31b9268b",
	}
	assert.Equal(t,
		"v0/ns/payments%20prod/at/Capture%2FCharge/ai/activity%20id%2B42/ri/9e1d1fd9-2f8a-4c40-93e2-731f31b9268b/d/sha256/abc123",
		objectKey(target, "", "abc123"),
	)
}

func TestObjectKey_KeyAtLimitIsKept(t *testing.T) {
	digest := strings.Repeat("a", 64)
	prefix := "v0/ns/my-ns/wt/MyWorkflow/wi/"
	suffix := "/ri/run-456/d/sha256/" + digest
	target := converter.StorageDriverWorkflowInfo{
		Namespace:    "my-ns",
		WorkflowType: "MyWorkflow",
		WorkflowID:   strings.Repeat("x", maxKeyBytes-len(prefix)-len(suffix)),
		RunID:        "run-456",
	}
	key := objectKey(target, "", digest)
	assert.Equal(t, prefix+target.WorkflowID+suffix, key)
	assert.Len(t, key, maxKeyBytes)

	target.WorkflowID += "x"
	assert.Equal(t, "v0/ns/my-ns/d/sha256/"+digest, objectKey(target, "", digest))
}

func TestObjectKey_LongKeyFallback(t *testing.T) {
	longID := strings.Repeat("x", 300)
	workflowTarget := converter.StorageDriverWorkflowInfo{
		Namespace:    longID,
		WorkflowType: longID,
		WorkflowID:   longID,
		RunID:        longID,
	}
	key := objectKey(workflowTarget, "", "abc123")
	assert.Equal(t, "v0/ns/"+longID+"/d/sha256/abc123", key)
	assert.Equal(t, key, objectKey(workflowTarget, "ambient-ns", "abc123"))

	activityTarget := converter.StorageDriverActivityInfo{
		Namespace:    longID,
		ActivityType: longID,
		ActivityID:   longID,
		RunID:        longID,
	}
	assert.Equal(t, key, objectKey(activityTarget, "ambient-ns", "abc123"))
}

func TestObjectKey_NexusInfoLongKeyFallback(t *testing.T) {
	longName := strings.Repeat("x", 600)
	target := converter.StorageDriverNexusInfo{Endpoint: "my-endpoint", Service: longName, Operation: longName}
	assert.Equal(t, "v0/ep/my-endpoint/d/sha256/abc123", objectKey(target, "ambient-ns", "abc123"))
}

func TestObjectKey_LongNamespaceIsKept(t *testing.T) {
	// The fallback keeps the namespace even when it alone is over the limit.
	longNamespace := strings.Repeat("x", maxKeyBytes)
	assert.Equal(t, "v0/ns/"+longNamespace+"/d/sha256/abc123", objectKey(nil, longNamespace, "abc123"))
	target := converter.StorageDriverWorkflowInfo{Namespace: longNamespace, WorkflowType: "MyWorkflow"}
	assert.Equal(t, "v0/ns/"+longNamespace+"/d/sha256/abc123", objectKey(target, "", "abc123"))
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

	key := claims[0].ClaimData["key"]
	assert.Contains(t, key, "v0/ns/default/wt/MyWorkflow/wi/wf-123/ri/run-456/d/sha256/")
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

	key := claims[0].ClaimData["key"]
	assert.Contains(t, key, "v0/ns/default/at/MyActivity/ai/act-789/ri/run-abc/d/sha256/")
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

func TestStore_DifferentTargets_SamePayload_DifferentKeys(t *testing.T) {
	// The same payload stored under different targets produces different keys.
	mc := newMemClient()
	d := newDriver(t, mc)
	p := testPayload("shared payload")

	wfTarget := converter.StorageDriverWorkflowInfo{Namespace: "ns", WorkflowID: "wf-1", RunID: "run-1"}
	actTarget := converter.StorageDriverActivityInfo{Namespace: "ns", ActivityID: "act-1", RunID: "run-1"}

	wfClaims, err := d.Store(storeCtxWithTarget(wfTarget), []*commonpb.Payload{p})
	require.NoError(t, err)

	actClaims, err := d.Store(storeCtxWithTarget(actTarget), []*commonpb.Payload{p})
	require.NoError(t, err)

	assert.NotEqual(t, wfClaims[0].ClaimData["key"], actClaims[0].ClaimData["key"])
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
	mc.describe = map[string]string{"client_region": "us-west-2"}
	assert.Equal(t, ", client_region=us-west-2", describeClient(mc))
}

func TestDescribeClient_MultipleEntries(t *testing.T) {
	mc := newMemClient()
	mc.describe = map[string]string{"client_region": "us-west-2", "foo": "bar"}
	out := describeClient(mc)
	assert.Contains(t, out, ", client_region=us-west-2")
	assert.Contains(t, out, ", foo=bar")
}
