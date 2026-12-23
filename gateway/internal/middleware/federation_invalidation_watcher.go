// Copyright (c) PRO-Robotech
// SPDX-License-Identifier: BUSL-1.1

package middleware

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"sync"
	"time"
)

const (
	// FederationInvalidationsPath is Kaname's cluster-internal mTLS cursor feed
	// path serving kaname.federation_invalidation_events (ADR-0004, E03.3).
	FederationInvalidationsPath = "/internal/workload-federation/invalidations"

	maxInvalidationResponseBytes = 256 << 10
)

// FederationInvalidationEvent mirrors one wire event returned by Kaname's
// GET /internal/workload-federation/invalidations cursor feed.
type FederationInvalidationEvent struct {
	Seq            int64  `json:"seq"`
	EventID        string `json:"event_id"`
	Kind           string `json:"kind"`
	AccountID      string `json:"account_id"`
	ObjectID       string `json:"object_id"`
	ObjectRevision int64  `json:"object_revision"`
	CommittedAt    string `json:"committed_at"`
}

// FederationInvalidationWatcherConfig configures Kachō Gateway's cursor watcher
// for Kaname R4 workload federation invalidations.
type FederationInvalidationWatcherConfig struct {
	FeedURL      string
	HTTPClient   *http.Client
	Cache        *IntrospectionCache
	OnRevocation func(ctx context.Context)
	PollInterval time.Duration
	BatchLimit   int
	Logger       *slog.Logger
}

// FederationInvalidationStats summarizes monotonic cursor progress and cache flushes.
type FederationInvalidationStats struct {
	LastSeq          int64
	EventsApplied    uint64
	StaleIgnored     uint64
	GapsDetected     uint64
	FlushesTriggered uint64
	Errors           uint64
}

// FederationInvalidationWatcher polls Kaname's cluster-internal mTLS
// invalidation cursor feed, tracks monotonic per-object revisions, flushes
// IntrospectionCache immediately on revocation events, sequence gaps, or feed
// errors, and triggers immediate open-stream recheck.
type FederationInvalidationWatcher struct {
	feedURL      string
	client       *http.Client
	cache        *IntrospectionCache
	onRevocation func(ctx context.Context)
	pollInterval time.Duration
	batchLimit   int
	logger       *slog.Logger

	mu               sync.Mutex
	lastSeq          int64
	objectRev        map[string]int64
	eventsApplied    uint64
	staleIgnored     uint64
	gapsDetected     uint64
	flushesTriggered uint64
	errorsTotal      uint64
}

// NewFederationInvalidationWatcher constructs an R4 invalidation cursor watcher.
func NewFederationInvalidationWatcher(cfg FederationInvalidationWatcherConfig) (*FederationInvalidationWatcher, error) {
	if strings.TrimSpace(cfg.FeedURL) == "" {
		return nil, fmt.Errorf("federation invalidation watcher: FeedURL is required")
	}
	client := cfg.HTTPClient
	if client == nil {
		client = &http.Client{Timeout: 2 * time.Second}
	}
	interval := cfg.PollInterval
	if interval <= 0 {
		interval = 200 * time.Millisecond
	}
	limit := cfg.BatchLimit
	if limit <= 0 || limit > 1000 {
		limit = 200
	}
	logger := cfg.Logger
	if logger == nil {
		logger = slog.Default()
	}
	return &FederationInvalidationWatcher{
		feedURL:      strings.TrimRight(cfg.FeedURL, "/"),
		client:       client,
		cache:        cfg.Cache,
		onRevocation: cfg.OnRevocation,
		pollInterval: interval,
		batchLimit:   limit,
		logger:       logger,
		objectRev:    make(map[string]int64),
	}, nil
}

// DeriveFederationInvalidationsURL derives Kaname's internal invalidations feed
// URL from the configured internal token introspection URL.
func DeriveFederationInvalidationsURL(introspectURL string) string {
	u, err := url.Parse(strings.TrimSpace(introspectURL))
	if err != nil || u.Scheme == "" || u.Host == "" {
		return ""
	}
	u.Path = FederationInvalidationsPath
	u.RawQuery = ""
	u.Fragment = ""
	return u.String()
}

func isFederationRevocationKind(kind string) bool {
	switch kind {
	case "FEDERATION_BINDING_REVOKED",
		"FEDERATION_KEY_REVOKED",
		"FEDERATION_PROVIDER_DISABLED",
		"FEDERATION_SA_DISABLED":
		return true
	default:
		return false
	}
}

type invalidationsWireResponse struct {
	Events  []FederationInvalidationEvent `json:"events"`
	NextSeq int64                         `json:"next_seq"`
}

// PollOnce queries the invalidation feed after the current cursor and applies
// any newly committed events monotonically. Sequence gaps or feed errors flush
// the introspection cache fail-closed.
func (w *FederationInvalidationWatcher) PollOnce(ctx context.Context) (int, error) {
	w.mu.Lock()
	afterSeq := w.lastSeq
	w.mu.Unlock()

	reqURL := w.feedURL + "?after_seq=" + strconv.FormatInt(afterSeq, 10) + "&limit=" + strconv.Itoa(w.batchLimit)
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, reqURL, nil)
	if err != nil {
		return 0, err
	}
	req.Header.Set("Accept", "application/json")

	resp, err := w.client.Do(req)
	if err != nil {
		w.failClosedFlush(ctx)
		return 0, err
	}
	defer func() { _ = resp.Body.Close() }()
	if resp.StatusCode != http.StatusOK {
		w.failClosedFlush(ctx)
		return 0, fmt.Errorf("federation invalidation feed returned HTTP %d", resp.StatusCode)
	}
	body, err := io.ReadAll(io.LimitReader(resp.Body, maxInvalidationResponseBytes+1))
	if err != nil {
		w.failClosedFlush(ctx)
		return 0, err
	}
	if len(body) > maxInvalidationResponseBytes {
		w.failClosedFlush(ctx)
		return 0, fmt.Errorf("federation invalidation response exceeds %d bytes", maxInvalidationResponseBytes)
	}

	var parsed invalidationsWireResponse
	if err := json.Unmarshal(body, &parsed); err != nil {
		w.failClosedFlush(ctx)
		return 0, fmt.Errorf("decode federation invalidations: %w", err)
	}
	if len(parsed.Events) == 0 {
		return 0, nil
	}

	var applied int
	var needFlush bool
	var gapFound bool

	w.mu.Lock()
	expectedSeq := w.lastSeq + 1
	if w.lastSeq > 0 && parsed.Events[0].Seq > expectedSeq {
		gapFound = true
		w.gapsDetected++
		needFlush = true
	}
	for _, ev := range parsed.Events {
		if ev.Seq > w.lastSeq {
			if w.lastSeq > 0 && ev.Seq > w.lastSeq+1 && !gapFound {
				gapFound = true
				w.gapsDetected++
				needFlush = true
			}
			w.lastSeq = ev.Seq
		}
		if prevRev, ok := w.objectRev[ev.ObjectID]; ok && ev.ObjectRevision <= prevRev {
			w.staleIgnored++
			continue
		}
		w.objectRev[ev.ObjectID] = ev.ObjectRevision
		w.eventsApplied++
		applied++
		if isFederationRevocationKind(ev.Kind) {
			needFlush = true
		}
	}
	if needFlush {
		w.flushesTriggered++
	}
	w.mu.Unlock()

	if needFlush {
		if w.cache != nil {
			w.cache.FlushAll()
		}
		if w.onRevocation != nil {
			w.onRevocation(ctx)
		}
	}
	return applied, nil
}

func (w *FederationInvalidationWatcher) failClosedFlush(ctx context.Context) {
	w.mu.Lock()
	w.errorsTotal++
	w.flushesTriggered++
	w.mu.Unlock()
	if w.cache != nil {
		w.cache.FlushAll()
	}
	if w.onRevocation != nil {
		w.onRevocation(ctx)
	}
}

// Run polls Kaname's invalidation feed until ctx is cancelled.
func (w *FederationInvalidationWatcher) Run(ctx context.Context) {
	ticker := time.NewTicker(w.pollInterval)
	defer ticker.Stop()
	for {
		if _, err := w.PollOnce(ctx); err != nil && ctx.Err() == nil {
			w.logger.Warn("federation invalidation feed poll failed (cache flushed fail-closed)",
				slog.String("err", err.Error()))
		}
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
		}
	}
}

// Stats returns a point-in-time snapshot of cursor and flush counters.
func (w *FederationInvalidationWatcher) Stats() FederationInvalidationStats {
	w.mu.Lock()
	defer w.mu.Unlock()
	return FederationInvalidationStats{
		LastSeq:          w.lastSeq,
		EventsApplied:    w.eventsApplied,
		StaleIgnored:     w.staleIgnored,
		GapsDetected:     w.gapsDetected,
		FlushesTriggered: w.flushesTriggered,
		Errors:           w.errorsTotal,
	}
}
