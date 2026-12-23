package classic

import (
	"context"
	"errors"
	"fmt"
	"net"
	"net/http"
	"strconv"
	"strings"
	"sync"
	"time"
)

const (
	defaultCooldownBase     = 30 * time.Second
	maxCooldownCap          = 5 * time.Minute
	defaultRetryBaseBackoff = 400 * time.Millisecond
	maxRetryAfterCap        = 5 * time.Second
	maxPlannerRetriesCap    = 5
)

// PlannerHTTPError records an upstream HTTP status code without ever embedding secrets
// or raw response bodies.
type PlannerHTTPError struct {
	Provider   string
	StatusCode int
	RetryAfter time.Duration
}

func (e *PlannerHTTPError) Error() string {
	return fmt.Sprintf("classic %s: HTTP %d", e.Provider, e.StatusCode)
}

func parseRetryAfterHeader(h http.Header) time.Duration {
	if h == nil {
		return 0
	}
	raw := strings.TrimSpace(h.Get("Retry-After"))
	if raw == "" {
		return 0
	}
	secs, err := strconv.Atoi(raw)
	if err != nil || secs <= 0 {
		return 0
	}
	d := time.Duration(secs) * time.Second
	if d > maxRetryAfterCap {
		return maxRetryAfterCap
	}
	return d
}

func defaultSleepWithContext(ctx context.Context, d time.Duration) error {
	if d <= 0 {
		return ctx.Err()
	}
	timer := time.NewTimer(d)
	defer timer.Stop()
	select {
	case <-ctx.Done():
		return ctx.Err()
	case <-timer.C:
		return nil
	}
}

func computeRetryBackoff(attempt int, err error) time.Duration {
	delay := defaultRetryBaseBackoff
	for i := 0; i < attempt; i++ {
		if delay >= maxRetryAfterCap/2 {
			delay = maxRetryAfterCap
			break
		}
		delay *= 2
	}
	delay += time.Duration(time.Now().UnixNano()%100) * time.Millisecond
	var httpErr *PlannerHTTPError
	if errors.As(err, &httpErr) && httpErr.RetryAfter > delay {
		delay = httpErr.RetryAfter
	}
	if delay > maxRetryAfterCap {
		delay = maxRetryAfterCap
	}
	return delay
}

// IsTransientPlannerError reports whether err is a transient LLM transport/availability failure
// eligible for cooldown & secondary planner fallback.
//   - Eligible: HTTP 429, 502, 503, 504, 529, or network timeout / temporary deadline exceeded.
//   - NEVER eligible: HTTP 401/403 auth errors (avoids re-uploading screenshots on bad keys),
//     HTTP 400/404/422 client/schema errors, or non-HTTP decode/policy failures.
func IsTransientPlannerError(err error) bool {
	if err == nil {
		return false
	}
	var httpErr *PlannerHTTPError
	if errors.As(err, &httpErr) {
		switch httpErr.StatusCode {
		case http.StatusTooManyRequests,
			http.StatusBadGateway,
			http.StatusServiceUnavailable,
			http.StatusGatewayTimeout,
			529:
			return true
		default:
			return false
		}
	}
	if errors.Is(err, context.DeadlineExceeded) || errors.Is(err, net.ErrClosed) {
		// A transport-level connection closure can be transient while the caller's context remains
		// active. Plan() checks ctx.Err() before retrying, so explicit task cancellation still stops.
		return true
	}
	var netErr net.Error
	if errors.As(err, &netErr) && netErr.Timeout() {
		return true
	}
	return false
}

// PlannerTargetKey uniquely identifies a planner upstream endpoint and model ID.
type PlannerTargetKey struct {
	Endpoint string
	Model    string
}

func normalizePlannerTargetKey(k PlannerTargetKey) PlannerTargetKey {
	return PlannerTargetKey{
		Endpoint: strings.ToLower(strings.TrimRight(strings.TrimSpace(k.Endpoint), "/")),
		Model:    strings.TrimSpace(k.Model),
	}
}

type cooldownEntry struct {
	failures int
	until    time.Time
}

// CooldownRegistry tracks monotonic exponential cooldown windows (base -> 2x -> 4x, capped at 5m)
// per (normalizedEndpoint, modelID) pair.
type CooldownRegistry struct {
	mu      sync.Mutex
	base    time.Duration
	maxCap  time.Duration
	now     func() time.Time
	entries map[PlannerTargetKey]cooldownEntry
}

// NewCooldownRegistry creates a thread-safe CooldownRegistry.
// Non-positive baseCooldown defaults to 30s.
func NewCooldownRegistry(baseCooldown time.Duration, nowFn func() time.Time) *CooldownRegistry {
	if baseCooldown <= 0 {
		baseCooldown = defaultCooldownBase
	}
	if baseCooldown > maxCooldownCap {
		baseCooldown = maxCooldownCap
	}
	if nowFn == nil {
		nowFn = time.Now
	}
	return &CooldownRegistry{
		base:    baseCooldown,
		maxCap:  maxCooldownCap,
		now:     nowFn,
		entries: make(map[PlannerTargetKey]cooldownEntry),
	}
}

// InCooldown reports whether key is currently in cooldown and the remaining duration until retry.
func (r *CooldownRegistry) InCooldown(key PlannerTargetKey) (bool, time.Duration) {
	if r == nil {
		return false, 0
	}
	nk := normalizePlannerTargetKey(key)
	now := r.now()
	r.mu.Lock()
	defer r.mu.Unlock()
	ent, ok := r.entries[nk]
	if !ok {
		return false, 0
	}
	if !now.Before(ent.until) {
		return false, 0
	}
	return true, ent.until.Sub(now)
}

// RecordFailure advances key's exponential cooldown (base -> 2x -> 4x -> ..., capped at 5m)
// and returns the applied cooldown duration.
func (r *CooldownRegistry) RecordFailure(key PlannerTargetKey) time.Duration {
	if r == nil {
		return 0
	}
	nk := normalizePlannerTargetKey(key)
	now := r.now()
	r.mu.Lock()
	defer r.mu.Unlock()
	ent := r.entries[nk]
	ent.failures++
	dur := r.base
	for i := 1; i < ent.failures; i++ {
		if dur >= r.maxCap/2 {
			dur = r.maxCap
			break
		}
		dur *= 2
	}
	if dur > r.maxCap {
		dur = r.maxCap
	}
	ent.until = now.Add(dur)
	r.entries[nk] = ent
	return dur
}

// RecordSuccess clears any accumulated failure streak and cooldown window for key.
func (r *CooldownRegistry) RecordSuccess(key PlannerTargetKey) {
	if r == nil {
		return
	}
	nk := normalizePlannerTargetKey(key)
	r.mu.Lock()
	delete(r.entries, nk)
	r.mu.Unlock()
}

// PlannerRoute binds a Planner instance to its normalized endpoint/model cooldown key.
type PlannerRoute struct {
	Key     PlannerTargetKey
	Planner Planner
}

// CooldownRouterConfig configures a multi-model transient-error fallback router.
type CooldownRouterConfig struct {
	Primary    PlannerRoute
	Fallbacks  []PlannerRoute
	Cooldown   time.Duration // Defaults to 30s (e.g. from FallbackConfig.CooldownSeconds).
	MaxRetries int           // Per-route transient error retries (clamped to [0, 5]).
	Sleep      func(context.Context, time.Duration) error
	Registry   *CooldownRegistry
	Now        func() time.Time
}

// CooldownRouter routes Plan calls across primary and fallback planners strictly on transient
// LLM errors (429/502/503/504/529/timeout). It NEVER retries 401/403 auth failures and NEVER
// sits in front of desktop ActionProposer execution.
type CooldownRouter struct {
	routes     []PlannerRoute
	registry   *CooldownRegistry
	maxRetries int
	sleep      func(context.Context, time.Duration) error
}

// NewCooldownRouter constructs a validated CooldownRouter.
func NewCooldownRouter(cfg CooldownRouterConfig) (*CooldownRouter, error) {
	if cfg.Primary.Planner == nil {
		return nil, errors.New("classic cooldown router: primary planner is required")
	}
	routes := make([]PlannerRoute, 0, 1+len(cfg.Fallbacks))
	routes = append(routes, PlannerRoute{
		Key:     normalizePlannerTargetKey(cfg.Primary.Key),
		Planner: cfg.Primary.Planner,
	})
	for _, fb := range cfg.Fallbacks {
		if fb.Planner == nil {
			continue
		}
		routes = append(routes, PlannerRoute{
			Key:     normalizePlannerTargetKey(fb.Key),
			Planner: fb.Planner,
		})
	}
	reg := cfg.Registry
	if reg == nil {
		reg = NewCooldownRegistry(cfg.Cooldown, cfg.Now)
	}
	maxRetries := cfg.MaxRetries
	if maxRetries < 0 {
		maxRetries = 0
	}
	if maxRetries > maxPlannerRetriesCap {
		maxRetries = maxPlannerRetriesCap
	}
	sleepFn := cfg.Sleep
	if sleepFn == nil {
		sleepFn = defaultSleepWithContext
	}
	return &CooldownRouter{
		routes:     routes,
		registry:   reg,
		maxRetries: maxRetries,
		sleep:      sleepFn,
	}, nil
}

func (r *CooldownRouter) Name() string {
	return "cooldown_router:" + r.routes[0].Planner.Name()
}

// Close closes primary and fallback planners that implement Close().
func (r *CooldownRouter) Close() {
	for _, rt := range r.routes {
		if c, ok := rt.Planner.(interface{ Close() }); ok {
			c.Close()
		}
	}
}

// Registry exposes the router's CooldownRegistry for inspection in diagnostics/tests.
func (r *CooldownRouter) Registry() *CooldownRegistry {
	return r.registry
}

func (r *CooldownRouter) Plan(ctx context.Context, req PlanRequest) (PlanDecision, error) {
	var lastErr error
	var minRemaining time.Duration
	tried := 0

	for _, rt := range r.routes {
		if cooling, rem := r.registry.InCooldown(rt.Key); cooling {
			if minRemaining == 0 || rem < minRemaining {
				minRemaining = rem
			}
			continue
		}
		tried++
		var routeErr error
		for attempt := 0; attempt <= r.maxRetries; attempt++ {
			dec, err := rt.Planner.Plan(ctx, req)
			if err == nil {
				r.registry.RecordSuccess(rt.Key)
				return dec, nil
			}
			// Never retry or fall back when caller context was cancelled or when the error is non-transient (e.g. 401/403).
			if ctx.Err() != nil || !IsTransientPlannerError(err) {
				return PlanDecision{}, err
			}
			routeErr = err
			if attempt < r.maxRetries {
				delay := computeRetryBackoff(attempt, err)
				if serr := r.sleep(ctx, delay); serr != nil {
					return PlanDecision{}, serr
				}
			}
		}
		r.registry.RecordFailure(rt.Key)
		lastErr = routeErr
	}

	if tried == 0 {
		return PlanDecision{}, fmt.Errorf("classic cooldown router: all planner targets in cooldown (next retry in %s)", minRemaining.Round(time.Millisecond))
	}
	return PlanDecision{}, lastErr
}
