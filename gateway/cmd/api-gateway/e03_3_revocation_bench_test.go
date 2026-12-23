// Copyright (c) PRO-Robotech
// SPDX-License-Identifier: BUSL-1.1

package main

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"net/url"
	"slices"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/PRO-Robotech/kacho/gateway/internal/middleware"
	"github.com/PRO-Robotech/kacho/gateway/internal/principalmeta"
	"github.com/PRO-Robotech/kacho/gateway/internal/streamrevocation"
	"github.com/PRO-Robotech/kacho/gateway/internal/subscriptionstream"
)

type e03RoundTripFunc func(*http.Request) (*http.Response, error)

func (f e03RoundTripFunc) RoundTrip(r *http.Request) (*http.Response, error) { return f(r) }

// e03AuthoritativeJournal simulates primary PostgreSQL trust state and the
// monotonic kaname.federation_invalidation_events journal shared by 3 Kaname
// replicas and 2 Kachō Gateway replicas.
type e03AuthoritativeJournal struct {
	mu              sync.RWMutex
	seq             int64
	revokedBindings map[string]bool
	revokedKeys     map[string]bool
	disabledProvs   map[string]bool
	disabledSAs     map[string]bool
	events          []middleware.FederationInvalidationEvent
}

func newE03Journal() *e03AuthoritativeJournal {
	return &e03AuthoritativeJournal{
		revokedBindings: make(map[string]bool),
		revokedKeys:     make(map[string]bool),
		disabledProvs:   make(map[string]bool),
		disabledSAs:     make(map[string]bool),
	}
}

type e03TokenSpec struct {
	Raw          string
	JTI          string
	ProviderID   string
	KeyID        string
	CredentialID string
	SvaID        string
}

func (j *e03AuthoritativeJournal) isActive(tok e03TokenSpec) bool {
	j.mu.RLock()
	defer j.mu.RUnlock()
	if j.revokedBindings[tok.CredentialID] ||
		j.revokedKeys[tok.KeyID] ||
		j.disabledProvs[tok.ProviderID] ||
		j.disabledSAs[tok.SvaID] {
		return false
	}
	return true
}

func (j *e03AuthoritativeJournal) commitRevocation(kind, objectID string, injectGap bool) int64 {
	j.mu.Lock()
	defer j.mu.Unlock()
	switch kind {
	case "FEDERATION_BINDING_REVOKED":
		j.revokedBindings[objectID] = true
	case "FEDERATION_KEY_REVOKED":
		j.revokedKeys[objectID] = true
	case "FEDERATION_PROVIDER_DISABLED":
		j.disabledProvs[objectID] = true
	case "FEDERATION_SA_DISABLED":
		j.disabledSAs[objectID] = true
	}
	if injectGap {
		// Simulate a dropped/compacted sequence number to verify gap detection.
		j.seq++
	}
	j.seq++
	j.events = append(j.events, middleware.FederationInvalidationEvent{
		Seq:            j.seq,
		EventID:        fmt.Sprintf("evt_%022d", j.seq),
		Kind:           kind,
		AccountID:      "acc_e03",
		ObjectID:       objectID,
		ObjectRevision: j.seq + 1,
		CommittedAt:    time.Now().UTC().Format(time.RFC3339Nano),
	})
	return j.seq
}

func (j *e03AuthoritativeJournal) eventsAfter(afterSeq int64, limit int) []middleware.FederationInvalidationEvent {
	j.mu.RLock()
	defer j.mu.RUnlock()
	var out []middleware.FederationInvalidationEvent
	for _, ev := range j.events {
		if ev.Seq > afterSeq {
			out = append(out, ev)
			if len(out) >= limit {
				break
			}
		}
	}
	return out
}

// e03KanameReplica models one Kaname control-plane replica holding a local
// presentedcred positive-verdict cache (invalidated by its invalidation cursor)
// and serving /internal/tokens/introspect + /internal/workload-federation/invalidations.
type e03KanameReplica struct {
	journal *e03AuthoritativeJournal
	tokens  *sync.Map // rawToken -> e03TokenSpec

	mu        sync.Mutex
	posCache  map[string]time.Time // positive verdict cache with 2s horizon
	lastSeq   int64
	objectRev map[string]int64
	gaps      uint64
}

func newE03KanameReplica(journal *e03AuthoritativeJournal, tokens *sync.Map) *e03KanameReplica {
	return &e03KanameReplica{
		journal:   journal,
		tokens:    tokens,
		posCache:  make(map[string]time.Time),
		objectRev: make(map[string]int64),
	}
}

func (k *e03KanameReplica) pollInvalidations() {
	k.mu.Lock()
	afterSeq := k.lastSeq
	k.mu.Unlock()

	evs := k.journal.eventsAfter(afterSeq, 200)
	if len(evs) == 0 {
		return
	}
	k.mu.Lock()
	defer k.mu.Unlock()
	needFlush := false
	if k.lastSeq > 0 && evs[0].Seq > k.lastSeq+1 {
		k.gaps++
		needFlush = true
	}
	for _, ev := range evs {
		if ev.Seq > k.lastSeq {
			if k.lastSeq > 0 && ev.Seq > k.lastSeq+1 {
				k.gaps++
				needFlush = true
			}
			k.lastSeq = ev.Seq
		}
		if prev, ok := k.objectRev[ev.ObjectID]; ok && ev.ObjectRevision <= prev {
			continue
		}
		k.objectRev[ev.ObjectID] = ev.ObjectRevision
		needFlush = true
	}
	if needFlush {
		clear(k.posCache)
	}
}

func (k *e03KanameReplica) checkPresented(rawToken string) bool {
	now := time.Now().UTC()
	k.mu.Lock()
	if exp, ok := k.posCache[rawToken]; ok && now.Before(exp) {
		k.mu.Unlock()
		return true
	}
	k.mu.Unlock()

	val, ok := k.tokens.Load(rawToken)
	if !ok {
		return false
	}
	active := k.journal.isActive(val.(e03TokenSpec))
	if active {
		k.mu.Lock()
		k.posCache[rawToken] = now.Add(2 * time.Second)
		k.mu.Unlock()
	}
	return active
}

func (k *e03KanameReplica) handleHTTP(r *http.Request) (*http.Response, error) {
	switch r.URL.Path {
	case "/internal/tokens/introspect":
		body, _ := io.ReadAll(r.Body)
		vals, _ := url.ParseQuery(string(body))
		rawTok := vals.Get("token")
		if k.checkPresented(rawTok) {
			respBody := `{"active":true,"fresh_until":"` + time.Now().UTC().Add(2*time.Second).Format(time.RFC3339Nano) + `"}`
			return &http.Response{
				StatusCode: http.StatusOK,
				Header:     http.Header{"Content-Type": []string{"application/json"}},
				Body:       io.NopCloser(strings.NewReader(respBody)),
			}, nil
		}
		return &http.Response{
			StatusCode: http.StatusOK,
			Header:     http.Header{"Content-Type": []string{"application/json"}},
			Body:       io.NopCloser(strings.NewReader(`{"active":false}`)),
		}, nil

	case middleware.FederationInvalidationsPath:
		afterSeq, _ := strconv.ParseInt(r.URL.Query().Get("after_seq"), 10, 64)
		limit, _ := strconv.Atoi(r.URL.Query().Get("limit"))
		if limit <= 0 {
			limit = 200
		}
		evs := k.journal.eventsAfter(afterSeq, limit)
		nextSeq := afterSeq
		for _, ev := range evs {
			if ev.Seq > nextSeq {
				nextSeq = ev.Seq
			}
		}
		raw, _ := json.Marshal(map[string]any{"events": evs, "next_seq": nextSeq})
		return &http.Response{
			StatusCode: http.StatusOK,
			Header:     http.Header{"Content-Type": []string{"application/json"}},
			Body:       io.NopCloser(strings.NewReader(string(raw))),
		}, nil
	default:
		return &http.Response{StatusCode: http.StatusNotFound, Body: io.NopCloser(strings.NewReader(""))}, nil
	}
}

type e03StreamRegistry struct {
	mu      sync.Mutex
	streams map[string]*e03OpenStreamEntry
}

type e03OpenStreamEntry struct {
	open   subscriptionstream.OpenStream
	closed atomic.Bool
}

func newE03StreamRegistry() *e03StreamRegistry {
	return &e03StreamRegistry{streams: make(map[string]*e03OpenStreamEntry)}
}

func (r *e03StreamRegistry) add(id string, tok e03TokenSpec) *e03OpenStreamEntry {
	entry := &e03OpenStreamEntry{}
	entry.open = subscriptionstream.OpenStream{
		Subject: "service_account:" + tok.SvaID,
		Credential: principalmeta.Credential{
			JTI:       tok.JTI,
			Presented: principalmeta.PresentedToken(tok.Raw, true),
		},
		Close: func() {
			entry.closed.Store(true)
			r.mu.Lock()
			delete(r.streams, id)
			r.mu.Unlock()
		},
	}
	r.mu.Lock()
	r.streams[id] = entry
	r.mu.Unlock()
	return entry
}

func (r *e03StreamRegistry) OpenStreams() []subscriptionstream.OpenStream {
	r.mu.Lock()
	defer r.mu.Unlock()
	out := make([]subscriptionstream.OpenStream, 0, len(r.streams))
	for _, s := range r.streams {
		out = append(out, s.open)
	}
	return out
}

func (r *e03StreamRegistry) CloseAll() int {
	r.mu.Lock()
	defer r.mu.Unlock()
	n := len(r.streams)
	for id, s := range r.streams {
		s.closed.Store(true)
		delete(r.streams, id)
	}
	return n
}

type e03NoopStreamAuthority struct{}

func (e03NoopStreamAuthority) IsSessionRevoked(context.Context, string) (bool, error) {
	return false, nil
}
func (e03NoopStreamAuthority) SessionCutoffOf(context.Context, middleware.CutoffSubject) (time.Time, bool, error) {
	return time.Time{}, false, nil
}
func (e03NoopStreamAuthority) ResolveHumanSession(context.Context, string) (middleware.HumanSession, bool, error) {
	return middleware.HumanSession{}, false, nil
}
func (e03NoopStreamAuthority) IsBasicCredentialLive(context.Context, string) (bool, error) {
	return true, nil
}

// TestE03_3_MultiReplica1000RevocationsConvergeWithin5s is the reproducible E03.3
// multi-replica revocation latency verification suite (kaname#1196, kacho#3366,
// OpenSpec FR-IAM-16): 3 Kaname replicas + 2 Kachō Gateway replicas + active
// subscription streams + sibling control bindings across 1,000 independent
// revocations spanning all 4 critical classes + sequence-gap fault injection.
func TestE03_3_MultiReplica1000RevocationsConvergeWithin5s(t *testing.T) {
	const (
		totalRevocations = 1000
		kanameReplicas   = 3
		gatewayReplicas  = 2
		budgetP99        = 5 * time.Second
	)

	journal := newE03Journal()
	tokenDirectory := &sync.Map{}

	kanames := make([]*e03KanameReplica, kanameReplicas)
	for i := range kanames {
		kanames[i] = newE03KanameReplica(journal, tokenDirectory)
	}

	type gwReplica struct {
		cache   *middleware.IntrospectionCache
		watcher *middleware.FederationInvalidationWatcher
		streams *e03StreamRegistry
		sweeper *streamrevocation.Sweeper
	}

	quietLogger := slog.New(slog.NewTextHandler(io.Discard, nil))
	gateways := make([]*gwReplica, gatewayReplicas)
	var rrCounter atomic.Uint64

	for g := range gateways {
		hc := &http.Client{
			Transport: e03RoundTripFunc(func(r *http.Request) (*http.Response, error) {
				idx := int(rrCounter.Add(1) % uint64(len(kanames)))
				return kanames[idx].handleHTTP(r)
			}),
		}
		cache, err := middleware.NewIntrospectionCache(middleware.IntrospectionCacheConfig{
			IntrospectionURL: "https://kaname.internal/internal/tokens/introspect",
			HTTPClient:       hc,
			TTL:              2 * time.Second,
		})
		if err != nil {
			t.Fatal(err)
		}
		streams := newE03StreamRegistry()
		sweeper, err := streamrevocation.New(streamrevocation.Config{
			Streams:    streams,
			Authority:  e03NoopStreamAuthority{},
			OurTokens:  cache,
			Interval:   time.Second,
			StaleAfter: 3 * time.Second,
			Logger:     quietLogger,
		})
		if err != nil {
			t.Fatal(err)
		}
		watcher, err := middleware.NewFederationInvalidationWatcher(middleware.FederationInvalidationWatcherConfig{
			FeedURL:    middleware.DeriveFederationInvalidationsURL("https://kaname.internal/internal/tokens/introspect"),
			HTTPClient: hc,
			Cache:      cache,
			OnRevocation: func(ctx context.Context) {
				sweeper.Sweep(ctx)
			},
			Logger: quietLogger,
		})
		if err != nil {
			t.Fatal(err)
		}
		gateways[g] = &gwReplica{cache: cache, watcher: watcher, streams: streams, sweeper: sweeper}
	}

	// Register 4 unaffected sibling control bindings & open streams across both gateways.
	siblings := make([]e03TokenSpec, 4)
	siblingEntries := make([]*e03OpenStreamEntry, 0, 8)
	for i := range siblings {
		sib := e03TokenSpec{
			Raw:          fmt.Sprintf("jwt-sibling-%d", i),
			JTI:          fmt.Sprintf("jti-sibling-%d", i),
			ProviderID:   fmt.Sprintf("wip_sibling_%d", i),
			KeyID:        fmt.Sprintf("wik_sibling_%d", i),
			CredentialID: fmt.Sprintf("soc_sibling_%d", i),
			SvaID:        fmt.Sprintf("sva_sibling_%d", i),
		}
		siblings[i] = sib
		tokenDirectory.Store(sib.Raw, sib)
		for g, gw := range gateways {
			siblingEntries = append(siblingEntries, gw.streams.add(fmt.Sprintf("sib-%d-gw-%d", i, g), sib))
		}
	}

	classes := []string{
		"FEDERATION_BINDING_REVOKED",
		"FEDERATION_KEY_REVOKED",
		"FEDERATION_PROVIDER_DISABLED",
		"FEDERATION_SA_DISABLED",
	}

	ctx := context.Background()
	latencies := make([]time.Duration, 0, totalRevocations)
	var siblingFalsePositives int

	for i := 0; i < totalRevocations; i++ {
		tok := e03TokenSpec{
			Raw:          fmt.Sprintf("jwt-target-%04d", i),
			JTI:          fmt.Sprintf("jti-target-%04d", i),
			ProviderID:   fmt.Sprintf("wip_t_%04d", i),
			KeyID:        fmt.Sprintf("wik_t_%04d", i),
			CredentialID: fmt.Sprintf("soc_t_%04d", i),
			SvaID:        fmt.Sprintf("sva_t_%04d", i),
		}
		tokenDirectory.Store(tok.Raw, tok)

		// Pre-warm positive caches on all 3 Kaname replicas and both Gateway replicas,
		// and attach live subscription streams on both Gateway replicas.
		for _, k := range kanames {
			if !k.checkPresented(tok.Raw) {
				t.Fatalf("iter %d: expected warm Kaname accept before revocation", i)
			}
		}
		targetStreams := make([]*e03OpenStreamEntry, len(gateways))
		for g, gw := range gateways {
			res, err := gw.cache.Introspect(ctx, tok.JTI, tok.Raw)
			if err != nil || !res.Active {
				t.Fatalf("iter %d gw %d: expected warm Gateway accept before revocation: res=%+v err=%v", i, g, res, err)
			}
			targetStreams[g] = gw.streams.add(fmt.Sprintf("target-%d-gw-%d", i, g), tok)
		}

		kind := classes[i%len(classes)]
		var objID string
		switch kind {
		case "FEDERATION_BINDING_REVOKED":
			objID = tok.CredentialID
		case "FEDERATION_KEY_REVOKED":
			objID = tok.KeyID
		case "FEDERATION_PROVIDER_DISABLED":
			objID = tok.ProviderID
		case "FEDERATION_SA_DISABLED":
			objID = tok.SvaID
		}
		injectGap := i > 0 && i%100 == 0

		commitAt := time.Now()
		journal.commitRevocation(kind, objID, injectGap)

		// Propagate across all 3 Kaname replicas and both Gateway replicas concurrently.
		var wg sync.WaitGroup
		for _, k := range kanames {
			wg.Add(1)
			go func(rep *e03KanameReplica) {
				defer wg.Done()
				rep.pollInvalidations()
			}(k)
		}
		wg.Wait()

		for _, gw := range gateways {
			wg.Add(1)
			go func(rep *gwReplica) {
				defer wg.Done()
				if _, err := rep.watcher.PollOnce(ctx); err != nil {
					t.Errorf("iter %d: gateway watcher poll error: %v", i, err)
				}
			}(gw)
		}
		wg.Wait()

		// Confirm enforcement on all 3 Kaname replicas, both Gateway caches, and both open streams.
		for ki, k := range kanames {
			if k.checkPresented(tok.Raw) {
				t.Fatalf("iter %d: Kaname replica %d still accepted revoked token", i, ki)
			}
		}
		for gi, gw := range gateways {
			if _, err := gw.cache.Introspect(ctx, tok.JTI, tok.Raw); err == nil {
				t.Fatalf("iter %d: Gateway replica %d still accepted revoked token", i, gi)
			}
			if !targetStreams[gi].closed.Load() {
				t.Fatalf("iter %d: Gateway replica %d did not close revoked stream", i, gi)
			}
		}
		latencies = append(latencies, time.Since(commitAt))

		// Periodically verify sibling control tokens & streams remain unaffected (0 false positives).
		if i%25 == 0 || i == totalRevocations-1 {
			for _, sib := range siblings {
				for _, gw := range gateways {
					res, err := gw.cache.Introspect(ctx, sib.JTI, sib.Raw)
					if err != nil || !res.Active {
						siblingFalsePositives++
					}
				}
			}
			for _, se := range siblingEntries {
				if se.closed.Load() {
					siblingFalsePositives++
				}
			}
		}
	}

	slices.Sort(latencies)
	pct := func(p float64) time.Duration {
		idx := int(float64(len(latencies)-1) * p)
		return latencies[idx]
	}
	p50 := pct(0.50)
	p95 := pct(0.95)
	p99 := pct(0.99)
	maxLat := latencies[len(latencies)-1]

	var totalGaps uint64
	for _, gw := range gateways {
		totalGaps += gw.watcher.Stats().GapsDetected
	}
	t.Logf("E03.3 Multi-Replica Revocation Convergence (n=%d, kaname=%d, gateway=%d): p50=%v p95=%v p99=%v max=%v gaps_detected=%d sibling_false_positives=%d",
		len(latencies), kanameReplicas, gatewayReplicas, p50, p95, p99, maxLat, totalGaps, siblingFalsePositives)

	if len(latencies) != totalRevocations {
		t.Fatalf("expected %d latency samples, got %d", totalRevocations, len(latencies))
	}
	if p99 > budgetP99 {
		t.Fatalf("E03.3 SLO violated: p99=%v > budget=%v", p99, budgetP99)
	}
	if maxLat > budgetP99 {
		t.Fatalf("E03.3 max latency exceeded budget: max=%v > budget=%v", maxLat, budgetP99)
	}
	if siblingFalsePositives != 0 {
		t.Fatalf("sibling isolation violated: %d false-positive revocations", siblingFalsePositives)
	}
	if totalGaps < 18 {
		t.Fatalf("expected >= 18 injected sequence gaps detected across 2 gateways, got %d", totalGaps)
	}
}

// TestR4Wave3_StreamStaleCeilingAndSeparatedRevocationScenarios verifies the
// three distinct R4/E03 stream scenarios (ADR-0005, kaname#1186):
//  1. Effective E03/R4 profile clamps stream StaleAfter <= 5s (3s at 1s recheck)
//     while preserving the legacy 10s floor for >2s profiles.
//  2. Targeted binding revocation closes the target stream while keeping the
//     sibling stream open.
//  3. General loss of revocation confirmation (authority outage / stale
//     fresh_until) closes ALL streams (including sibling) at StaleAfter <= 5s.
//  4. Disabling a ServiceAccount closes all R4 streams of that SA across
//     MULTIPLE external providers simultaneously while leaving other SAs open.
func TestR4Wave3_StreamStaleCeilingAndSeparatedRevocationScenarios(t *testing.T) {
	// 1. Verify R4 effective StaleAfter <= 5s vs legacy >= 10s.
	r4Cfg := recheckProbeConfig()
	r4Cfg.IntrospectionCacheTTLSeconds = 2
	r4Interval := credentialRecheckInterval(r4Cfg)
	if r4Interval != time.Second {
		t.Fatalf("expected R4 recheck interval 1s, got %v", r4Interval)
	}
	r4Stale := streamCredentialStaleAfter(r4Cfg, r4Interval)
	if r4Stale != 3*time.Second || r4Stale > 5*time.Second {
		t.Fatalf("expected R4 StaleAfter=3s (<= 5s), got %v", r4Stale)
	}
	legacyStale := streamCredentialStaleAfter(recheckProbeConfig(), 5*time.Second)
	if legacyStale < 10*time.Second {
		t.Fatalf("expected legacy StaleAfter >= 10s, got %v", legacyStale)
	}

	ctx := context.Background()
	journal := newE03Journal()
	tokens := &sync.Map{}
	kaname := newE03KanameReplica(journal, tokens)

	var outage atomic.Bool
	var staleFreshUntil atomic.Bool

	now := time.Now().UTC()
	var clockMu sync.Mutex
	clockNow := func() time.Time {
		clockMu.Lock()
		defer clockMu.Unlock()
		return now
	}
	advanceClock := func(d time.Duration) {
		clockMu.Lock()
		now = now.Add(d)
		clockMu.Unlock()
	}

	introspectClient := &http.Client{
		Transport: e03RoundTripFunc(func(r *http.Request) (*http.Response, error) {
			if outage.Load() {
				return &http.Response{
					StatusCode: http.StatusServiceUnavailable,
					Header:     http.Header{"Content-Type": []string{"text/plain"}},
					Body:       io.NopCloser(strings.NewReader("authority unavailable")),
					Request:    r,
				}, nil
			}
			bodyBytes, _ := io.ReadAll(r.Body)
			vals, _ := url.ParseQuery(string(bodyBytes))
			rawTok := vals.Get("token")
			v, ok := tokens.Load(rawTok)
			if !ok {
				return &http.Response{
					StatusCode: http.StatusOK,
					Header:     http.Header{"Content-Type": []string{"application/json"}},
					Body:       io.NopCloser(strings.NewReader(`{"active":false}`)),
					Request:    r,
				}, nil
			}
			spec := v.(e03TokenSpec)
			active := journal.isActive(spec)
			horizon := clockNow().Add(2 * time.Second)
			if staleFreshUntil.Load() {
				horizon = clockNow().Add(-100 * time.Millisecond)
			}
			payload, _ := json.Marshal(map[string]any{
				"active":      active,
				"sub":         spec.SvaID,
				"exp":         clockNow().Add(300 * time.Second).Unix(),
				"fresh_until": horizon.Format(time.RFC3339Nano),
			})
			return &http.Response{
				StatusCode: http.StatusOK,
				Header:     http.Header{"Content-Type": []string{"application/json"}},
				Body:       io.NopCloser(strings.NewReader(string(payload))),
				Request:    r,
			}, nil
		}),
	}

	cache, err := middleware.NewIntrospectionCache(middleware.IntrospectionCacheConfig{
		IntrospectionURL: "https://kaname-r4.internal/internal/tokens/introspect",
		HTTPClient:       introspectClient,
		TTL:              2 * time.Second,
		Now:              clockNow,
	})
	if err != nil {
		t.Fatalf("new introspection cache: %v", err)
	}

	reg := newE03StreamRegistry()
	sweeper, err := streamrevocation.New(streamrevocation.Config{
		Streams:    reg,
		Authority:  e03NoopStreamAuthority{},
		OurTokens:  cache,
		Interval:   r4Interval,
		StaleAfter: r4Stale,
		Now:        clockNow,
		Logger:     slog.New(slog.NewTextHandler(io.Discard, nil)),
	})
	if err != nil {
		t.Fatalf("new stream sweeper: %v", err)
	}

	feedClient := &http.Client{
		Transport: e03RoundTripFunc(func(r *http.Request) (*http.Response, error) {
			return kaname.handleHTTP(r)
		}),
	}
	watcher, err := middleware.NewFederationInvalidationWatcher(middleware.FederationInvalidationWatcherConfig{
		FeedURL:      "https://kaname-r4.internal" + middleware.FederationInvalidationsPath,
		HTTPClient:   feedClient,
		Cache:        cache,
		OnRevocation: func(sweepCtx context.Context) { sweeper.Sweep(sweepCtx) },
		Logger:       slog.New(slog.NewTextHandler(io.Discard, nil)),
	})
	if err != nil {
		t.Fatalf("new invalidation watcher: %v", err)
	}

	tokTarget := e03TokenSpec{Raw: "tok-target", JTI: "jti-target", ProviderID: "wip_p1", KeyID: "wik_p1_k1", CredentialID: "soc_target", SvaID: "sva_target"}
	tokMultiP1 := e03TokenSpec{Raw: "tok-multi-p1", JTI: "jti-multi-p1", ProviderID: "wip_p1", KeyID: "wik_p1_k1", CredentialID: "soc_multi_p1", SvaID: "sva_multi"}
	tokMultiP2 := e03TokenSpec{Raw: "tok-multi-p2", JTI: "jti-multi-p2", ProviderID: "wip_p2", KeyID: "wik_p2_k1", CredentialID: "soc_multi_p2", SvaID: "sva_multi"}
	tokSibling := e03TokenSpec{Raw: "tok-sib", JTI: "jti-sib", ProviderID: "wip_p2", KeyID: "wik_p2_k1", CredentialID: "soc_sib", SvaID: "sva_sibling"}

	for _, tok := range []e03TokenSpec{tokTarget, tokMultiP1, tokMultiP2, tokSibling} {
		tokens.Store(tok.Raw, tok)
		res, ierr := cache.Introspect(ctx, tok.JTI, tok.Raw)
		if ierr != nil || !res.Active {
			t.Fatalf("warm cache failed for %s: %v", tok.JTI, ierr)
		}
	}

	stTarget := reg.add("st-target", tokTarget)
	stMultiP1 := reg.add("st-multi-p1", tokMultiP1)
	stMultiP2 := reg.add("st-multi-p2", tokMultiP2)
	stSibling := reg.add("st-sibling", tokSibling)

	// Confirm baseline sweep keeps all 4 streams open.
	sweeper.Sweep(ctx)
	for name, st := range map[string]*e03OpenStreamEntry{
		"target": stTarget, "multiP1": stMultiP1, "multiP2": stMultiP2, "sibling": stSibling,
	} {
		if st.closed.Load() {
			t.Fatalf("baseline sweep unexpectedly closed %s", name)
		}
	}

	// Scenario A: Targeted binding revoke closes ONLY stTarget; sibling & multi streams stay open.
	journal.commitRevocation("FEDERATION_BINDING_REVOKED", tokTarget.CredentialID, false)
	if _, err := watcher.PollOnce(ctx); err != nil {
		t.Fatalf("watcher poll targeted revoke: %v", err)
	}
	if !stTarget.closed.Load() {
		t.Fatal("targeted revoke must close target stream")
	}
	if stSibling.closed.Load() || stMultiP1.closed.Load() || stMultiP2.closed.Load() {
		t.Fatal("targeted revoke must keep unaffected sibling streams open")
	}

	// Scenario B: Disabling sva_multi closes BOTH stMultiP1 (provider 1) AND stMultiP2 (provider 2),
	// while leaving stSibling (other SA) open.
	journal.commitRevocation("FEDERATION_SA_DISABLED", "sva_multi", false)
	if _, err := watcher.PollOnce(ctx); err != nil {
		t.Fatalf("watcher poll SA disable: %v", err)
	}
	if !stMultiP1.closed.Load() || !stMultiP2.closed.Load() {
		t.Fatal("disabling SA must close all open R4 streams of that SA across ALL providers")
	}
	if stSibling.closed.Load() {
		t.Fatal("disabling sva_multi must not close unrelated sva_sibling stream")
	}

	// Scenario C: General loss of confirmation (expired fresh_until / outage) closes
	// the remaining sibling stream fail-closed once StaleAfter (3s <= 5s) elapses.
	staleFreshUntil.Store(true)
	cache.FlushAll()
	// First failed sweep starts the unconfirmed clock at t=0 (stream still within StaleAfter grace).
	sweeper.Sweep(ctx)
	if stSibling.closed.Load() {
		t.Fatal("single stale check before StaleAfter should not immediately close before deadline")
	}
	// Advance past r4Stale (3s <= 5s) and sweep again -> MUST close sibling fail-closed!
	advanceClock(r4Stale + 100*time.Millisecond)
	sweeper.Sweep(ctx)
	if !stSibling.closed.Load() {
		t.Fatalf("general loss of confirmation past StaleAfter=%v MUST close sibling stream fail-closed", r4Stale)
	}
}
