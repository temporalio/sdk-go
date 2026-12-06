package extstore

import (
	"context"
	"fmt"
	"slices"
	"strconv"
	"strings"
	"sync"

	commonpb "go.temporal.io/api/common/v1"
)

// PayloadCache stores payloads under opaque string keys. External Storage is
// currently its only user.
//
// Implementations must be safe for concurrent use. They should not panic. The
// SDK treats a failed Get as a miss and ignores a failed Set.
//
// NOTE: Experimental
type PayloadCache interface {
	// Get returns the payload stored under key. found is false on a miss.
	Get(ctx context.Context, key string) (payload *commonpb.Payload, found bool, err error)

	// Set stores payload under key and reports whether the cache accepted it.
	Set(ctx context.Context, key string, payload *commonpb.Payload) (accepted bool, err error)
}

// claimCacheKeyPrefix starts every key from claimCacheKey.
const claimCacheKeyPrefix = "v0/temporal/extstore/"

// claimCacheKey returns the cache key for an External Storage claim in
// namespace. Claim entries are ordered by the bytes of their keys.
func claimCacheKey(namespace string, driverName string, claimData map[string]string) string {
	keys := make([]string, 0, len(claimData))
	for key := range claimData {
		keys = append(keys, key)
	}
	slices.Sort(keys)

	var builder strings.Builder
	builder.WriteString(claimCacheKeyPrefix)
	writeLengthPrefixed(&builder, namespace)
	writeLengthPrefixed(&builder, driverName)
	for _, key := range keys {
		writeLengthPrefixed(&builder, key)
		writeLengthPrefixed(&builder, claimData[key])
	}
	return builder.String()
}

func writeLengthPrefixed(builder *strings.Builder, value string) {
	builder.WriteString(strconv.Itoa(len(value)))
	builder.WriteByte(':')
	builder.WriteString(value)
}

func callPayloadCacheGet(ctx context.Context, cache PayloadCache, key string) (payload *commonpb.Payload, found bool, err error) {
	defer func() {
		if r := recover(); r != nil {
			payload, found, err = nil, false, fmt.Errorf("panicked: %v", r)
		}
	}()
	return cache.Get(ctx, key)
}

func callPayloadCacheSet(ctx context.Context, cache PayloadCache, key string, payload *commonpb.Payload) (accepted bool, err error) {
	defer func() {
		if r := recover(); r != nil {
			accepted, err = false, fmt.Errorf("panicked: %v", r)
		}
	}()
	return cache.Set(ctx, key, payload)
}

// isCacheHit reports whether a PayloadCache.Get result is a usable payload.
func isCacheHit(payload *commonpb.Payload, found bool, err error) bool {
	return err == nil && found && payload != nil
}

// cacheGet looks up key, treating a failure as a miss. The payload cache must be set.
func (p StorageParameters) cacheGet(ctx context.Context, key string) (*commonpb.Payload, bool) {
	payload, found, err := callPayloadCacheGet(ctx, p.payloadCache, key)
	if !isCacheHit(payload, found, err) {
		return nil, false
	}
	return payload, true
}

// cacheSet stores payload under key, ignoring a failure. The payload cache must be set.
func (p StorageParameters) cacheSet(ctx context.Context, key string, payload *commonpb.Payload) {
	_, _ = callPayloadCacheSet(ctx, p.payloadCache, key, payload)
}

// lookupCachedPayloads looks up every key in the payload cache concurrently. It
// returns the cached payload for each key, or nil for a miss. The payload cache
// must be set.
func (p StorageParameters) lookupCachedPayloads(ctx context.Context, cacheKeys []string) []*commonpb.Payload {
	cached := make([]*commonpb.Payload, len(cacheKeys))
	var wg sync.WaitGroup
	for keyIndex, key := range cacheKeys {
		wg.Go(func() {
			if payload, found := p.cacheGet(ctx, key); found {
				cached[keyIndex] = payload
			}
		})
	}
	wg.Wait()
	return cached
}
