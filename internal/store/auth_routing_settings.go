package store

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"strings"
	"time"
)

// Plugin auth pick strategies. They only apply when the plugin itself picks an
// auth, i.e. when at least one candidate has a concurrency limit.
const (
	AuthRoutingRoundRobin = "round-robin"
	AuthRoutingFillFirst  = "fill-first"
	AuthRoutingLeastBusy  = "least-busy"
	AuthRoutingNative     = "cpa-native"

	DefaultSessionAffinityTTLSeconds int64 = 3600
)

// ErrRoutingCapConflict reports a request that would leave CPA-native routing
// enabled while positive per-auth concurrency caps still apply.
var ErrRoutingCapConflict = errors.New("cpa-native routing cannot be combined with positive auth concurrency limits; set max_concurrent_requests to 0 for all auths first")

// ErrRoutingCapDraining reports a positive cap write while CPA-native requests
// are still in flight after switching back to plugin-managed routing.
var ErrRoutingCapDraining = errors.New("cpa-native requests are still in flight; retry after they finish (max_concurrent_requests=0 stays allowed)")

// hasPositiveAuthConcurrencyLimitTx reports whether any auth has a positive cap.
func hasPositiveAuthConcurrencyLimitTx(ctx context.Context, tx *sql.Tx) (bool, error) {
	var exists int
	err := tx.QueryRowContext(ctx, `SELECT 1 FROM auth_concurrency_limits WHERE max_concurrent_requests > 0 LIMIT 1`).Scan(&exists)
	if errors.Is(err, sql.ErrNoRows) {
		return false, nil
	}
	if err != nil {
		return false, fmt.Errorf("check auth concurrency limits: %w", err)
	}
	return true, nil
}

func authRoutingStrategyTx(ctx context.Context, tx *sql.Tx) (string, error) {
	var strategy string
	err := tx.QueryRowContext(ctx, `SELECT strategy FROM auth_routing_settings WHERE id = 1`).Scan(&strategy)
	if errors.Is(err, sql.ErrNoRows) {
		return AuthRoutingRoundRobin, nil
	}
	if err != nil {
		return "", fmt.Errorf("get auth routing strategy: %w", err)
	}
	if normalized := NormalizeAuthRoutingStrategy(strategy); normalized != "" {
		return normalized, nil
	}
	return AuthRoutingRoundRobin, nil
}

// AuthRoutingSettings controls how the plugin picks among non-full candidates.
type AuthRoutingSettings struct {
	Strategy string `json:"strategy"`
	// SessionAffinity keeps one client session on one auth (prompt cache reuse).
	SessionAffinity bool `json:"session_affinity"`
	// SessionAffinityTTLSeconds is how long an idle binding is kept (default 3600).
	SessionAffinityTTLSeconds int64      `json:"session_affinity_ttl_seconds"`
	UpdatedAt                 *time.Time `json:"updated_at,omitempty"`
}

// NormalizeAuthRoutingStrategy returns a known strategy or "" when invalid.
// Empty input maps to the default round-robin.
func NormalizeAuthRoutingStrategy(strategy string) string {
	switch strings.ToLower(strings.TrimSpace(strategy)) {
	case "", AuthRoutingRoundRobin, "roundrobin", "round_robin":
		return AuthRoutingRoundRobin
	case AuthRoutingFillFirst, "fillfirst", "fill_first":
		return AuthRoutingFillFirst
	case AuthRoutingLeastBusy, "leastbusy", "least_busy":
		return AuthRoutingLeastBusy
	case AuthRoutingNative, "cpa_native":
		return AuthRoutingNative
	default:
		return ""
	}
}

func (s *Store) GetAuthRoutingSettings(ctx context.Context) (AuthRoutingSettings, error) {
	settings := AuthRoutingSettings{Strategy: AuthRoutingRoundRobin, SessionAffinityTTLSeconds: DefaultSessionAffinityTTLSeconds}
	var strategy string
	var affinity, ttl, updated int64
	err := s.db.QueryRowContext(ctx, `SELECT strategy, session_affinity, session_affinity_ttl_seconds, updated_at_unix_ms FROM auth_routing_settings WHERE id = 1`).Scan(&strategy, &affinity, &ttl, &updated)
	if err == sql.ErrNoRows {
		return settings, nil
	}
	if err != nil {
		return AuthRoutingSettings{}, fmt.Errorf("get auth routing settings: %w", err)
	}
	if normalized := NormalizeAuthRoutingStrategy(strategy); normalized != "" {
		settings.Strategy = normalized
	}
	settings.SessionAffinity = affinity != 0
	if ttl > 0 {
		settings.SessionAffinityTTLSeconds = ttl
	}
	value := time.UnixMilli(updated).UTC()
	settings.UpdatedAt = &value
	return settings, nil
}

func (s *Store) UpsertAuthRoutingSettings(ctx context.Context, settings AuthRoutingSettings) (AuthRoutingSettings, error) {
	strategy := NormalizeAuthRoutingStrategy(settings.Strategy)
	if strategy == "" {
		return AuthRoutingSettings{}, fmt.Errorf("%w: unknown routing strategy %q", ErrInvalidArgument, settings.Strategy)
	}
	ttl := settings.SessionAffinityTTLSeconds
	if ttl == 0 {
		ttl = DefaultSessionAffinityTTLSeconds
	}
	if ttl < 60 || ttl > 7*24*3600 {
		return AuthRoutingSettings{}, fmt.Errorf("%w: session affinity ttl must be between 60 and 604800 seconds", ErrInvalidArgument)
	}
	affinity := int64(0)
	if settings.SessionAffinity {
		affinity = 1
	}
	now := nowUnixMilli()
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return AuthRoutingSettings{}, fmt.Errorf("begin auth routing settings: %w", err)
	}
	defer tx.Rollback()
	if strategy == AuthRoutingNative {
		hasCap, err := hasPositiveAuthConcurrencyLimitTx(ctx, tx)
		if err != nil {
			return AuthRoutingSettings{}, err
		}
		if hasCap {
			return AuthRoutingSettings{}, ErrRoutingCapConflict
		}
	}
	if _, err := tx.ExecContext(ctx, `INSERT INTO auth_routing_settings(id, strategy, session_affinity, session_affinity_ttl_seconds, updated_at_unix_ms) VALUES (1, ?, ?, ?, ?)
		ON CONFLICT(id) DO UPDATE SET strategy = excluded.strategy, session_affinity = excluded.session_affinity,
			session_affinity_ttl_seconds = excluded.session_affinity_ttl_seconds, updated_at_unix_ms = excluded.updated_at_unix_ms`, strategy, affinity, ttl, now); err != nil {
		return AuthRoutingSettings{}, fmt.Errorf("save auth routing settings: %w", err)
	}
	if err := tx.Commit(); err != nil {
		return AuthRoutingSettings{}, fmt.Errorf("commit auth routing settings: %w", err)
	}
	updated := time.UnixMilli(now).UTC()
	return AuthRoutingSettings{Strategy: strategy, SessionAffinity: settings.SessionAffinity, SessionAffinityTTLSeconds: ttl, UpdatedAt: &updated}, nil
}
