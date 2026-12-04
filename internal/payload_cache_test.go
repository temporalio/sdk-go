package internal

import (
	"context"
	"sync"
	"testing"

	"github.com/stretchr/testify/require"
	commonpb "go.temporal.io/api/common/v1"
	"go.temporal.io/api/proxy"
	"go.temporal.io/sdk/converter"
	"go.temporal.io/sdk/internal/common/metrics"
	"google.golang.org/protobuf/proto"
)

type mapPayloadCache struct {
	mu      sync.Mutex
	entries map[string]*commonpb.Payload
}

func (c *mapPayloadCache) Get(_ context.Context, key string) (*commonpb.Payload, bool, error) {
	c.mu.Lock()
	defer c.mu.Unlock()
	payload, ok := c.entries[key]
	return payload, ok, nil
}

func (c *mapPayloadCache) Set(_ context.Context, key string, payload *commonpb.Payload) (bool, error) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.entries[key] = payload
	return true, nil
}

func TestResolvePayloadCache(t *testing.T) {
	cache := &mapPayloadCache{entries: map[string]*commonpb.Payload{}}
	require.Nil(t, resolvePayloadCache(nil, false), "unset is off")
	require.Nil(t, resolvePayloadCache(nil, true), "disabled is off")
	require.Same(t, cache, resolvePayloadCache(cache, false))
}

func TestNewClient_RejectsPayloadCacheAndDisablePayloadCache(t *testing.T) {
	options := ClientOptions{
		HostPort:            "localhost:7233",
		PayloadCache:        &mapPayloadCache{entries: map[string]*commonpb.Payload{}},
		DisablePayloadCache: true,
	}

	_, err := NewLazyClient(options)
	require.ErrorContains(t, err, "cannot set both PayloadCache and DisablePayloadCache")
	_, err = DialClient(t.Context(), options)
	require.ErrorContains(t, err, "cannot set both PayloadCache and DisablePayloadCache")
}

// payloadCacheSettingPlugin sets both payload cache options from its NewClient hook.
type payloadCacheSettingPlugin struct {
	ClientPluginBase
}

func (payloadCacheSettingPlugin) Name() string { return "payload-cache-setting" }

func (payloadCacheSettingPlugin) NewClient(
	ctx context.Context,
	options ClientPluginNewClientOptions,
	next func(context.Context, ClientPluginNewClientOptions) error,
) error {
	options.ClientOptions.PayloadCache = &mapPayloadCache{entries: map[string]*commonpb.Payload{}}
	options.ClientOptions.DisablePayloadCache = true
	return next(ctx, options)
}

func TestNewClient_RejectsPayloadCacheAndDisablePayloadCacheSetByPlugin(t *testing.T) {
	_, err := NewLazyClient(ClientOptions{
		HostPort: "localhost:7233",
		Plugins:  []ClientPlugin{payloadCacheSettingPlugin{}},
	})
	require.ErrorContains(t, err, "cannot set both PayloadCache and DisablePayloadCache")
}

func TestNewClientFromExisting_RejectsPayloadCacheAndDisablePayloadCache(t *testing.T) {
	existing, err := NewLazyClient(ClientOptions{HostPort: "localhost:7233"})
	require.NoError(t, err)
	defer existing.Close()

	_, err = NewClientFromExisting(t.Context(), existing, ClientOptions{
		PayloadCache:        &mapPayloadCache{entries: map[string]*commonpb.Payload{}},
		DisablePayloadCache: true,
	})
	require.ErrorContains(t, err, "cannot set both PayloadCache and DisablePayloadCache")
}

func newPayloadCacheTestClient(t *testing.T, cache converter.PayloadCache, driver converter.StorageDriver, handler metrics.Handler) *WorkflowClient {
	t.Helper()
	client, err := NewLazyClient(ClientOptions{
		HostPort:                "localhost:7233",
		MetricsHandler:          handler,
		WorkerHeartbeatInterval: -1,
		ExternalStorage: converter.ExternalStorage{
			Drivers:              []converter.StorageDriver{driver},
			PayloadSizeThreshold: 10,
		},
		PayloadCache: cache,
	})
	require.NoError(t, err)
	t.Cleanup(client.Close)
	return client.(*WorkflowClient)
}

func payloadCacheHits(handler *metrics.CapturingHandler, taskQueue string) int64 {
	var hits int64
	for _, counter := range handler.Counters() {
		if counter.Name == metrics.PayloadCacheLookupHit && counter.Tags[metrics.TaskQueueTagName] == taskQueue {
			hits += counter.Value()
		}
	}
	return hits
}

func TestClientReportsPayloadCacheMetrics(t *testing.T) {
	cache := &mapPayloadCache{entries: map[string]*commonpb.Payload{}}
	driver := newCountingStorageDriver()
	handler := metrics.NewCapturingHandler()
	client := newPayloadCacheTestClient(t, cache, driver, handler)
	interceptor := client.interceptor.(*workflowClientInterceptor)
	payload := &commonpb.Payload{Data: []byte("a payload above the size threshold")}

	stored, err := interceptor.outboundPayloadVisitor.Visit(&proxy.VisitPayloadsContext{Context: t.Context()}, []*commonpb.Payload{payload})
	require.NoError(t, err)
	retrieved, err := interceptor.inboundPayloadVisitor.Visit(&proxy.VisitPayloadsContext{Context: t.Context()}, stored)
	require.NoError(t, err)

	require.True(t, proto.Equal(payload, retrieved[0]))
	require.Equal(t, 0, driver.retrieveCalls())
	var hitCounter *metrics.CapturedCounter
	for _, counter := range handler.Counters() {
		if counter.Name == metrics.PayloadCacheLookupHit {
			hitCounter = counter
		}
	}
	require.NotNil(t, hitCounter)
	require.Equal(t, int64(1), hitCounter.Value())
	require.Equal(t, DefaultNamespace, hitCounter.Tags[metrics.NamespaceTagName])
	require.Equal(t, metrics.NoneTagValue, hitCounter.Tags[metrics.TaskQueueTagName])
}

func TestWorkerUsesClientPayloadCacheWithMetrics(t *testing.T) {
	cache := &mapPayloadCache{entries: map[string]*commonpb.Payload{}}
	driver := newCountingStorageDriver()
	handler := metrics.NewCapturingHandler()
	client := newPayloadCacheTestClient(t, cache, driver, handler)
	worker := NewAggregatedWorker(client, "payload-cache-queue", WorkerOptions{})
	params := worker.executionParams
	payload := &commonpb.Payload{Data: []byte("a payload above the size threshold")}

	stored, err := params.outboundPayloadVisitor.Visit(&proxy.VisitPayloadsContext{Context: t.Context()}, []*commonpb.Payload{payload})
	require.NoError(t, err)
	require.Len(t, cache.entries, 1, "the worker writes to the client's cache")

	retrieved, err := params.inboundPayloadVisitor.Visit(&proxy.VisitPayloadsContext{Context: t.Context()}, stored)
	require.NoError(t, err)
	require.True(t, proto.Equal(payload, retrieved[0]))
	require.Equal(t, 0, driver.retrieveCalls(), "the worker reads from the client's cache")

	require.Equal(t, int64(1), payloadCacheHits(handler, "payload-cache-queue"))
	require.Equal(t, int64(0), payloadCacheHits(handler, metrics.NoneTagValue))
}
