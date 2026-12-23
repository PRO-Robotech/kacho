// Copyright (c) PRO-Robotech
// SPDX-License-Identifier: BUSL-1.1

package middleware_test

import (
	"bytes"
	"context"
	"encoding/json"
	"io"
	"net/http"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	"github.com/PRO-Robotech/kacho/gateway/internal/middleware"
)

type roundTripFunc func(*http.Request) (*http.Response, error)

func (f roundTripFunc) RoundTrip(r *http.Request) (*http.Response, error) { return f(r) }

func jsonResponse(status int, body any) *http.Response {
	b, _ := json.Marshal(body)
	return &http.Response{
		StatusCode: status,
		Header:     http.Header{"Content-Type": []string{"application/json"}},
		Body:       io.NopCloser(bytes.NewReader(b)),
	}
}

func TestIntrospection_FreshUntilClampsPositiveTTLWithoutExtending(t *testing.T) {
	t.Parallel()

	var mu sync.Mutex
	now := time.Date(2026, 12, 22, 15, 0, 0, 0, time.UTC)
	clock := func() time.Time {
		mu.Lock()
		defer mu.Unlock()
		return now
	}
	advance := func(d time.Duration) {
		mu.Lock()
		now = now.Add(d)
		mu.Unlock()
	}

	var hits atomic.Int32
	client := &http.Client{
		Transport: roundTripFunc(func(_ *http.Request) (*http.Response, error) {
			hits.Add(1)
			tNow := clock()
			return jsonResponse(http.StatusOK, map[string]any{
				"active":      true,
				"sub":         "sva_r4_1",
				"exp":         tNow.Add(300 * time.Second).Unix(),
				"fresh_until": tNow.Add(1500 * time.Millisecond).Format(time.RFC3339Nano),
			}), nil
		}),
	}

	c, err := middleware.NewIntrospectionCache(middleware.IntrospectionCacheConfig{
		IntrospectionURL: "https://kaname-internal.local/internal/tokens/introspect",
		HTTPClient:       client,
		TTL:              5 * time.Second, // local TTL is wider than upstream fresh_until
		Now:              clock,
	})
	require.NoError(t, err)

	// Initial call hits authority and caches for 1500ms (clamped to fresh_until).
	res, err := c.Introspect(context.Background(), "jti-r4-1", "raw-token-1")
	require.NoError(t, err)
	require.True(t, res.Active)
	require.Equal(t, int32(1), hits.Load())

	// At +1000ms: still within fresh_until -> served from cache.
	advance(1000 * time.Millisecond)
	_, err = c.Introspect(context.Background(), "jti-r4-1", "raw-token-1")
	require.NoError(t, err)
	require.Equal(t, int32(1), hits.Load())

	// At +1600ms (past 1500ms fresh_until, though well within 5s local TTL):
	// cache entry must have expired, forcing a fresh upstream query.
	advance(600 * time.Millisecond)
	_, err = c.Introspect(context.Background(), "jti-r4-1", "raw-token-1")
	require.NoError(t, err)
	require.Equal(t, int32(2), hits.Load())
}

func TestIntrospection_FreshUntilNeverExtendsLocalTTLOrExp(t *testing.T) {
	t.Parallel()

	var mu sync.Mutex
	now := time.Date(2026, 12, 22, 15, 0, 0, 0, time.UTC)
	clock := func() time.Time {
		mu.Lock()
		defer mu.Unlock()
		return now
	}
	advance := func(d time.Duration) {
		mu.Lock()
		now = now.Add(d)
		mu.Unlock()
	}

	var hits atomic.Int32
	client := &http.Client{
		Transport: roundTripFunc(func(_ *http.Request) (*http.Response, error) {
			hits.Add(1)
			tNow := clock()
			// Upstream advertises fresh_until = now+30s, which is MUCH wider than local 2s TTL.
			return jsonResponse(http.StatusOK, map[string]any{
				"active":      true,
				"sub":         "sva_r4_1",
				"exp":         tNow.Add(300 * time.Second).Unix(),
				"fresh_until": tNow.Add(30 * time.Second).Format(time.RFC3339Nano),
			}), nil
		}),
	}

	c, err := middleware.NewIntrospectionCache(middleware.IntrospectionCacheConfig{
		IntrospectionURL: "https://kaname-internal.local/internal/tokens/introspect",
		HTTPClient:       client,
		TTL:              2 * time.Second,
		Now:              clock,
	})
	require.NoError(t, err)

	_, err = c.Introspect(context.Background(), "jti-r4-2", "raw-token-2")
	require.NoError(t, err)
	require.Equal(t, int32(1), hits.Load())

	// Advance 2100ms: local 2s TTL must still expire even though fresh_until was 30s.
	advance(2100 * time.Millisecond)
	_, err = c.Introspect(context.Background(), "jti-r4-2", "raw-token-2")
	require.NoError(t, err)
	require.Equal(t, int32(2), hits.Load())
}

func TestIntrospection_ElapsedFreshUntilFailsClosed(t *testing.T) {
	t.Parallel()

	now := time.Date(2026, 12, 22, 15, 0, 0, 0, time.UTC)
	for _, tc := range []struct {
		name       string
		freshUntil time.Time
	}{
		{"equal_to_now", now},
		{"in_the_past", now.Add(-500 * time.Millisecond)},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var hits atomic.Int32
			client := &http.Client{
				Transport: roundTripFunc(func(_ *http.Request) (*http.Response, error) {
					hits.Add(1)
					return jsonResponse(http.StatusOK, map[string]any{
						"active":      true,
						"sub":         "sva_r4_1",
						"exp":         now.Add(300 * time.Second).Unix(),
						"fresh_until": tc.freshUntil.Format(time.RFC3339Nano),
					}), nil
				}),
			}

			c, err := middleware.NewIntrospectionCache(middleware.IntrospectionCacheConfig{
				IntrospectionURL: "https://kaname-internal.local/internal/tokens/introspect",
				HTTPClient:       client,
				TTL:              5 * time.Second,
				Now:              func() time.Time { return now },
			})
			require.NoError(t, err)

			res, err := c.Introspect(context.Background(), "jti-r4-stale-"+tc.name, "raw-token-stale")
			require.ErrorIs(t, err, middleware.ErrIntrospectionStale,
				"elapsed fresh_until must fail closed unambiguously")
			require.False(t, res.Active)
			require.Equal(t, 0, c.Len(), "elapsed fresh_until must never populate positive cache")
			require.Equal(t, int32(1), hits.Load())
		})
	}
}

func TestIntrospection_MalformedFreshUntilFailsClosed(t *testing.T) {
	t.Parallel()

	now := time.Date(2026, 12, 22, 15, 0, 0, 0, time.UTC)
	client := &http.Client{
		Transport: roundTripFunc(func(_ *http.Request) (*http.Response, error) {
			return jsonResponse(http.StatusOK, map[string]any{
				"active":      true,
				"sub":         "sva_r4_1",
				"exp":         now.Add(300 * time.Second).Unix(),
				"fresh_until": "not-a-timestamp",
			}), nil
		}),
	}

	c, err := middleware.NewIntrospectionCache(middleware.IntrospectionCacheConfig{
		IntrospectionURL: "https://kaname-internal.local/internal/tokens/introspect",
		HTTPClient:       client,
		TTL:              5 * time.Second,
		Now:              func() time.Time { return now },
	})
	require.NoError(t, err)

	_, err = c.Introspect(context.Background(), "jti-r4-bad", "raw-token-bad")
	require.ErrorIs(t, err, middleware.ErrIntrospectionMisconfigured)
	require.Equal(t, 0, c.Len())
}

func TestIntrospection_FlushAllEvictsAllCachedVerdicts(t *testing.T) {
	t.Parallel()

	now := time.Date(2026, 12, 22, 15, 0, 0, 0, time.UTC)
	var hits atomic.Int32
	var revoked atomic.Bool

	client := &http.Client{
		Transport: roundTripFunc(func(_ *http.Request) (*http.Response, error) {
			hits.Add(1)
			if revoked.Load() {
				return jsonResponse(http.StatusOK, map[string]any{"active": false}), nil
			}
			return jsonResponse(http.StatusOK, map[string]any{
				"active":      true,
				"sub":         "sva_r4_1",
				"exp":         now.Add(300 * time.Second).Unix(),
				"fresh_until": now.Add(2 * time.Second).Format(time.RFC3339Nano),
			}), nil
		}),
	}

	c, err := middleware.NewIntrospectionCache(middleware.IntrospectionCacheConfig{
		IntrospectionURL: "https://kaname-internal.local/internal/tokens/introspect",
		HTTPClient:       client,
		TTL:              5 * time.Second,
		Now:              func() time.Time { return now },
	})
	require.NoError(t, err)

	_, err = c.Introspect(context.Background(), "jti-a", "tok-a")
	require.NoError(t, err)
	_, err = c.Introspect(context.Background(), "jti-b", "tok-b")
	require.NoError(t, err)
	require.Equal(t, 2, c.Len())

	revoked.Store(true)
	c.FlushAll()
	require.Equal(t, 0, c.Len())

	_, err = c.Introspect(context.Background(), "jti-a", "tok-a")
	require.ErrorIs(t, err, middleware.ErrTokenInactive)
	require.Equal(t, int32(3), hits.Load())
}
