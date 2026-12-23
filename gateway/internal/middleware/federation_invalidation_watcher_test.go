// Copyright (c) PRO-Robotech
// SPDX-License-Identifier: BUSL-1.1

package middleware

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

type roundTripFunc func(*http.Request) (*http.Response, error)

func (f roundTripFunc) RoundTrip(r *http.Request) (*http.Response, error) { return f(r) }

func TestFederationInvalidationWatcher_FlushesCacheTriggersRecheckAndHandlesGaps(t *testing.T) {
	var mu sync.Mutex
	tokenActive := true
	events := []FederationInvalidationEvent{}
	var feedBroken atomic.Bool
	var introspectHits atomic.Int32

	transport := roundTripFunc(func(r *http.Request) (*http.Response, error) {
		if r.URL.Path == "/internal/tokens/introspect" {
			introspectHits.Add(1)
			mu.Lock()
			active := tokenActive
			mu.Unlock()
			body := `{"active":false}`
			if active {
				body = `{"active":true,"fresh_until":"` + time.Now().UTC().Add(2*time.Second).Format(time.RFC3339Nano) + `"}`
			}
			return &http.Response{
				StatusCode: http.StatusOK,
				Header:     http.Header{"Content-Type": []string{"application/json"}},
				Body:       io.NopCloser(strings.NewReader(body)),
			}, nil
		}
		if r.URL.Path == FederationInvalidationsPath {
			if feedBroken.Load() {
				return &http.Response{
					StatusCode: http.StatusServiceUnavailable,
					Header:     http.Header{"Content-Type": []string{"application/json"}},
					Body:       io.NopCloser(strings.NewReader(`{"error":"unavailable"}`)),
				}, nil
			}
			afterSeq, _ := strconv.ParseInt(r.URL.Query().Get("after_seq"), 10, 64)
			mu.Lock()
			var batch []FederationInvalidationEvent
			nextSeq := afterSeq
			for _, ev := range events {
				if ev.Seq > afterSeq {
					batch = append(batch, ev)
					nextSeq = ev.Seq
				}
			}
			mu.Unlock()
			raw, _ := json.Marshal(map[string]any{"events": batch, "next_seq": nextSeq})
			return &http.Response{
				StatusCode: http.StatusOK,
				Header:     http.Header{"Content-Type": []string{"application/json"}},
				Body:       io.NopCloser(strings.NewReader(string(raw))),
			}, nil
		}
		return &http.Response{StatusCode: http.StatusNotFound, Body: io.NopCloser(strings.NewReader(""))}, nil
	})

	hc := &http.Client{Transport: transport}
	cache, err := NewIntrospectionCache(IntrospectionCacheConfig{
		IntrospectionURL: "https://kaname.internal/internal/tokens/introspect",
		HTTPClient:       hc,
		TTL:              5 * time.Second,
	})
	if err != nil {
		t.Fatal(err)
	}

	var recheckTriggers atomic.Int32
	watcher, err := NewFederationInvalidationWatcher(FederationInvalidationWatcherConfig{
		FeedURL:    DeriveFederationInvalidationsURL("https://kaname.internal/internal/tokens/introspect"),
		HTTPClient: hc,
		Cache:      cache,
		OnRevocation: func(context.Context) {
			recheckTriggers.Add(1)
		},
	})
	if err != nil {
		t.Fatal(err)
	}

	// 1. Warm positive cache entry (TTL=2s via fresh_until).
	res, err := cache.Introspect(context.Background(), "jti-r4-1", "tok-r4-1")
	if err != nil || !res.Active {
		t.Fatalf("expected active warm token, got res=%+v err=%v", res, err)
	}
	if introspectHits.Load() != 1 {
		t.Fatalf("expected 1 introspect hit, got %d", introspectHits.Load())
	}

	// 2. Commit binding revocation upstream and poll watcher once.
	mu.Lock()
	tokenActive = false
	events = append(events, FederationInvalidationEvent{
		Seq: 1, EventID: "evt_0000000000000000000001", Kind: "FEDERATION_BINDING_REVOKED",
		AccountID: "acc_1", ObjectID: "soc_1", ObjectRevision: 2,
	})
	mu.Unlock()

	applied, err := watcher.PollOnce(context.Background())
	if err != nil || applied != 1 {
		t.Fatalf("PollOnce failed: applied=%d err=%v", applied, err)
	}
	if recheckTriggers.Load() != 1 {
		t.Fatalf("expected stream recheck trigger, got %d", recheckTriggers.Load())
	}

	// 3. Immediately after flush, cache MUST re-ask upstream and reject token!
	_, err = cache.Introspect(context.Background(), "jti-r4-1", "tok-r4-1")
	if err == nil {
		t.Fatalf("expected ErrTokenInactive after invalidation flush")
	}
	if introspectHits.Load() != 2 {
		t.Fatalf("expected cache miss forcing 2nd introspect hit, got %d", introspectHits.Load())
	}

	// 4. Stale revision on same object ignored; sequence gap (1 -> 4) flushes fail-closed.
	mu.Lock()
	events = append(events,
		FederationInvalidationEvent{Seq: 2, EventID: "evt_0000000000000000000002", Kind: "FEDERATION_KEYSET_PUBLISHED", AccountID: "acc_1", ObjectID: "soc_1", ObjectRevision: 1},
		FederationInvalidationEvent{Seq: 4, EventID: "evt_0000000000000000000004", Kind: "FEDERATION_KEYSET_PUBLISHED", AccountID: "acc_1", ObjectID: "wip_1", ObjectRevision: 2},
	)
	mu.Unlock()
	applied, err = watcher.PollOnce(context.Background())
	if err != nil || applied != 1 {
		t.Fatalf("gap/stale poll unexpected: applied=%d err=%v", applied, err)
	}
	st := watcher.Stats()
	if st.StaleIgnored != 1 || st.GapsDetected != 1 {
		t.Fatalf("expected StaleIgnored=1 GapsDetected=1, got %+v", st)
	}

	// 5. Feed outage flushes fail-closed.
	feedBroken.Store(true)
	if _, err := watcher.PollOnce(context.Background()); err == nil {
		t.Fatalf("expected error on 503 feed")
	}
	if watcher.Stats().Errors != 1 {
		t.Fatalf("expected Errors=1, got %+v", watcher.Stats())
	}
}
