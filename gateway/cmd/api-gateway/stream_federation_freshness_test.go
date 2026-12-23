// Copyright (c) PRO-Robotech
// SPDX-License-Identifier: BUSL-1.1

package main

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"sync"
	"testing"
	"time"

	"google.golang.org/grpc"

	iamv1 "github.com/PRO-Robotech/kaname/pkg/api/kaname/cloud/iam/v1"

	"github.com/PRO-Robotech/kacho/gateway/internal/clients"
	"github.com/PRO-Robotech/kacho/gateway/internal/config"
	"github.com/PRO-Robotech/kacho/gateway/internal/middleware"
	"github.com/PRO-Robotech/kacho/gateway/internal/principalmeta"
	"github.com/PRO-Robotech/kacho/gateway/internal/streamrevocation"
	"github.com/PRO-Robotech/kacho/gateway/internal/subscriptionstream"
)

type roundTripFunc func(*http.Request) (*http.Response, error)

func (f roundTripFunc) RoundTrip(r *http.Request) (*http.Response, error) { return f(r) }

func TestR4FreshnessProfile_StreamRecheckBudgetAtMostOneSecond(t *testing.T) {
	iamConn := bufconnDial(t, func(s *grpc.Server) {
		iamv1.RegisterInternalSessionRevocationsServiceServer(s, revokingAuthority{})
	})

	t.Run("2s introspection TTL auto-narrows stream recheck to 1s", func(t *testing.T) {
		cfg := config.Config{
			IntrospectionCacheTTLSeconds: 2,
			SubscriptionStreamBudget:     90 * time.Second,
			IdentityCallBudget:           time.Second,
		}
		sweeper, err := buildStreamRevocationSweeper(cfg, iamConn, nil, probeProjection(t), quietLog())
		if err != nil {
			t.Fatalf("build sweeper in R4 2s profile: %v", err)
		}
		if got := sweeper.Interval(); got != time.Second {
			t.Fatalf("sweeper interval = %v, want 1s (<= 1s R4/E03 budget)", got)
		}
		if got := sweeper.StaleAfter(); got >= cfg.SubscriptionStreamBudget {
			t.Fatalf("staleAfter %v >= streamBudget %v", got, cfg.SubscriptionStreamBudget)
		}
	})

	t.Run("explicit StreamCredentialRecheckInterval narrows below introspection TTL", func(t *testing.T) {
		cfg := config.Config{
			IntrospectionCacheTTLSeconds:    2,
			StreamCredentialRecheckInterval: 500 * time.Millisecond,
			SubscriptionStreamBudget:        90 * time.Second,
			IdentityCallBudget:              time.Second,
		}
		sweeper, err := buildStreamRevocationSweeper(cfg, iamConn, nil, probeProjection(t), quietLog())
		if err != nil {
			t.Fatalf("build sweeper with 500ms override: %v", err)
		}
		if got := sweeper.Interval(); got != 500*time.Millisecond {
			t.Fatalf("sweeper interval = %v, want 500ms", got)
		}
	})

	t.Run("StreamCredentialRecheckInterval wider than introspection TTL refuses startup", func(t *testing.T) {
		cfg := config.Config{
			IntrospectionCacheTTLSeconds:    2,
			StreamCredentialRecheckInterval: 3 * time.Second,
			SubscriptionStreamBudget:        90 * time.Second,
			IdentityCallBudget:              time.Second,
		}
		if _, err := buildStreamRevocationSweeper(cfg, iamConn, nil, probeProjection(t), quietLog()); err == nil {
			t.Fatal("expected startup refusal when StreamCredentialRecheckInterval > IntrospectionCacheTTLSeconds")
		}
	})

	t.Run("negative StreamCredentialRecheckInterval refuses startup", func(t *testing.T) {
		cfg := config.Config{
			IntrospectionCacheTTLSeconds:    2,
			StreamCredentialRecheckInterval: -1 * time.Second,
			SubscriptionStreamBudget:        90 * time.Second,
			IdentityCallBudget:              time.Second,
		}
		if _, err := buildStreamRevocationSweeper(cfg, iamConn, nil, probeProjection(t), quietLog()); err == nil {
			t.Fatal("expected startup refusal on negative StreamCredentialRecheckInterval")
		}
	})
}

func TestR4StreamRevocation_SelectiveBindingRevokeAndFailClosedOutage(t *testing.T) {
	var mu sync.Mutex
	now := time.Date(2026, 12, 22, 16, 0, 0, 0, time.UTC)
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

	activeTokens := map[string]bool{
		"raw-r4-binding-1": true,
		"raw-r4-binding-2": true,
	}
	authorityDown := false

	introspectClient := &http.Client{
		Transport: roundTripFunc(func(r *http.Request) (*http.Response, error) {
			_ = r.ParseForm()
			tok := r.PostForm.Get("token")
			mu.Lock()
			down := authorityDown
			live := activeTokens[tok]
			tNow := now
			mu.Unlock()
			if down {
				return nil, errors.New("authority unreachable")
			}
			body := map[string]any{"active": false}
			if live {
				body = map[string]any{
					"active":      true,
					"sub":         "sva_r4",
					"exp":         tNow.Add(5 * time.Minute).Unix(),
					"fresh_until": tNow.Add(1500 * time.Millisecond).Format(time.RFC3339Nano),
				}
			}
			b, _ := json.Marshal(body)
			return &http.Response{
				StatusCode: http.StatusOK,
				Header:     http.Header{"Content-Type": []string{"application/json"}},
				Body:       io.NopCloser(bytes.NewReader(b)),
			}, nil
		}),
	}

	ourTokens, err := middleware.NewIntrospectionCache(middleware.IntrospectionCacheConfig{
		IntrospectionURL: "https://kaname-internal.local/internal/tokens/introspect",
		HTTPClient:       introspectClient,
		TTL:              2 * time.Second,
		Now:              clock,
	})
	if err != nil {
		t.Fatalf("new introspection cache: %v", err)
	}

	owner, projection := newHeldStreamStand(t)
	iamConn := bufconnDial(t, func(s *grpc.Server) {
		iamv1.RegisterInternalSessionRevocationsServiceServer(s, revokingAuthority{})
	})

	cfg := config.Config{
		IntrospectionCacheTTLSeconds: 2,
		SubscriptionStreamBudget:     90 * time.Second,
		IdentityCallBudget:           time.Second,
	}
	sweeper, err := buildStreamRevocationSweeper(cfg, iamConn, ourTokens, projection, quietLog())
	if err != nil {
		t.Fatalf("build sweeper: %v", err)
	}

	openR4Stream := func(jti, raw string) <-chan struct{} {
		r := httptest.NewRequest(http.MethodGet, subscriptionstream.Path+"?owner=probe", nil)
		r.Header.Set(principalmeta.HeaderPrincipalType, "service_account")
		r.Header.Set(principalmeta.HeaderPrincipalID, "sva_r4")
		r.Header.Set(principalmeta.HeaderTokenJti, jti)
		r = r.WithContext(principalmeta.WithPresented(r.Context(), principalmeta.PresentedToken(raw, true)))
		done := make(chan struct{})
		go func() {
			defer close(done)
			projection.ServeHTTP(httptest.NewRecorder(), r)
		}()
		return done
	}

	done1 := openR4Stream("jti-r4-b1", "raw-r4-binding-1")
	done2 := openR4Stream("jti-r4-b2", "raw-r4-binding-2")
	owner.awaitStreams(t, 2)

	// Sweep while both bindings are active -> both remain open.
	sweeper.Sweep(context.Background())
	select {
	case <-done1:
		t.Fatal("stream 1 closed while binding 1 was active")
	case <-done2:
		t.Fatal("stream 2 closed while binding 2 was active")
	default:
	}

	// Revoke binding 1 only, advance past fresh_until (1500ms) so cache must re-query.
	mu.Lock()
	activeTokens["raw-r4-binding-1"] = false
	mu.Unlock()
	advance(1600 * time.Millisecond)

	sweeper.Sweep(context.Background())

	select {
	case <-done1:
	case <-time.After(5 * time.Second):
		t.Fatal("stream 1 was NOT closed after binding 1 revocation past fresh_until")
	}

	// Sibling binding 2 stream MUST remain open.
	select {
	case <-done2:
		t.Fatal("sibling binding 2 stream was unexpectedly closed")
	default:
	}

	// Now verify fail-closed closure when the introspection authority becomes
	// unreachable beyond staleAfter using a deterministic injectable clock.
	detSweeper, err := streamrevocation.New(streamrevocation.Config{
		Streams:    projection,
		Authority:  clients.NewSessionRevocationsAdapter(iamConn, cfg.IdentityCallBudget),
		OurTokens:  ourTokens,
		Interval:   time.Second,
		StaleAfter: 5 * time.Second,
		Now:        clock,
		Logger:     quietLog(),
	})
	if err != nil {
		t.Fatalf("new deterministic sweeper: %v", err)
	}
	// Establish a healthy baseline sweep while stream 2 is active.
	detSweeper.Sweep(context.Background())
	select {
	case <-done2:
		t.Fatal("stream 2 closed during healthy baseline sweep")
	default:
	}

	// Simulate authority outage and advance beyond both fresh_until and StaleAfter.
	mu.Lock()
	authorityDown = true
	mu.Unlock()
	advance(6 * time.Second)

	detSweeper.Sweep(context.Background())
	select {
	case <-done2:
	case <-time.After(5 * time.Second):
		t.Fatal("stream 2 was NOT closed fail-closed when introspection authority was unreachable past StaleAfter")
	}
}
