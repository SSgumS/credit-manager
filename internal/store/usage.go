package store

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"sort"
	"strconv"
	"strings"
	"time"

	_ "modernc.org/sqlite"

	"github.com/yuluo688/credit-manager/internal/money"
)

type UsageMetrics struct {
	Tier               *string
	Result             *string
	FirstTokenLatency  *time.Duration
	GenerationDuration *time.Duration
	TokensPerSecond    *float64
	ThinkingIntensity  *string
	FailureReason      string
}

type UsageEntry struct {
	ID                    string
	ReservationID         string
	CallerID              string
	PluginKeyID           string
	ExecutorType          string
	Model                 string
	UpstreamResponseModel string
	PricingRuleID         *string
	PricingBasis          *string
	Usage                 money.TokenUsage
	CostMicroUSD          money.MicroUSD
	EstimatedCostMicroUSD money.MicroUSD
	Source                string
	SettlementSummary     string
	Auth                  AuthIdentity
	Metrics               UsageMetrics
	CreatedAt             time.Time
}

// UpdateUsageTier records the actual upstream service_tier on a ledger row.
func (s *Store) UpdateUsageTier(ctx context.Context, ledgerID, tier string) error {
	ledgerID = strings.TrimSpace(ledgerID)
	tier = strings.TrimSpace(tier)
	if ledgerID == "" || tier == "" {
		return fmt.Errorf("%w: ledger id and tier are required", ErrInvalidArgument)
	}
	result, err := s.db.ExecContext(ctx, `UPDATE usage_ledger SET tier = ? WHERE id = ?`, tier, ledgerID)
	if err != nil {
		return fmt.Errorf("update usage tier: %w", err)
	}
	return requireOneRow(result, ErrInvalidArgument)
}

// UpdateUsageUpstreamResponseModel records the actual model supplied by the
// host usage callback. It replaces a response-body fallback because CPA may
// rewrite force-mapped response bodies to the client-visible alias.
func (s *Store) UpdateUsageUpstreamResponseModel(ctx context.Context, ledgerID, model string) error {
	ledgerID = strings.TrimSpace(ledgerID)
	model = strings.TrimSpace(model)
	if ledgerID == "" || model == "" {
		return fmt.Errorf("%w: ledger id and upstream response model are required", ErrInvalidArgument)
	}
	result, err := s.db.ExecContext(ctx, `UPDATE usage_ledger SET upstream_response_model = ? WHERE id = ?`, model, ledgerID)
	if err != nil {
		return fmt.Errorf("update upstream response model: %w", err)
	}
	return requireOneRow(result, ErrInvalidArgument)
}

// UpdateUsageExecutor attaches the concrete host executor to an existing ledger row.
func (s *Store) UpdateUsageExecutor(ctx context.Context, ledgerID, executorType string) error {
	ledgerID = strings.TrimSpace(ledgerID)
	executorType = strings.TrimSpace(executorType)
	if ledgerID == "" || executorType == "" {
		return fmt.Errorf("%w: ledger id and executor type are required", ErrInvalidArgument)
	}
	result, err := s.db.ExecContext(ctx, `UPDATE usage_ledger SET
		executor_type = COALESCE(NULLIF(TRIM(executor_type), ''), ?)
		WHERE id = ?`, executorType, ledgerID)
	if err != nil {
		return fmt.Errorf("update usage executor: %w", err)
	}
	if err := requireOneRow(result, ErrInvalidArgument); err != nil {
		return err
	}
	return nil
}

// UpdateUsageAuth attaches selected auth-file identity to an existing ledger row.
func (s *Store) UpdateUsageAuth(ctx context.Context, ledgerID string, auth AuthIdentity) error {
	ledgerID = strings.TrimSpace(ledgerID)
	if ledgerID == "" || auth.Empty() {
		return fmt.Errorf("%w: ledger id and auth identity are required", ErrInvalidArgument)
	}
	result, err := s.db.ExecContext(ctx, `UPDATE usage_ledger SET
		auth_id = COALESCE(NULLIF(TRIM(auth_id), ''), ?),
		auth_index = COALESCE(NULLIF(TRIM(auth_index), ''), ?),
		auth_name = COALESCE(NULLIF(TRIM(auth_name), ''), ?),
		auth_label = COALESCE(NULLIF(TRIM(auth_label), ''), ?),
		auth_provider = COALESCE(NULLIF(TRIM(auth_provider), ''), ?),
		auth_type = COALESCE(NULLIF(TRIM(auth_type), ''), ?),
		auth_email = COALESCE(NULLIF(TRIM(auth_email), ''), ?),
		auth_path = COALESCE(NULLIF(TRIM(auth_path), ''), ?)
		WHERE id = ?`,
		nullableString(auth.AuthID), nullableString(auth.AuthIndex), nullableString(auth.Name), nullableString(auth.Label),
		nullableString(auth.Provider), nullableString(auth.Type), nullableString(auth.Email), nullableString(auth.Path), ledgerID)
	if err != nil {
		return fmt.Errorf("update usage auth: %w", err)
	}
	rows, err := result.RowsAffected()
	if err != nil {
		return err
	}
	if rows == 0 {
		return fmt.Errorf("%w: usage ledger not found", ErrInvalidArgument)
	}
	return nil
}

// ModelsRelated reports whether two model ids are the same or a dated/build suffix of each other.
func ModelsRelated(left, right string) bool {
	left = strings.ToLower(strings.TrimSpace(left))
	right = strings.ToLower(strings.TrimSpace(right))
	if left == "" || right == "" {
		return false
	}
	if left == right {
		return true
	}
	return modelHasPrefix(left, right) || modelHasPrefix(right, left)
}

// UpstreamResponseModelMismatch reports whether the upstream explicitly
// declared a different model than the one recorded for the request.
func UpstreamResponseModelMismatch(requestModel, upstreamResponseModel string) bool {
	requestModel = strings.TrimSpace(requestModel)
	upstreamResponseModel = strings.TrimSpace(upstreamResponseModel)
	return requestModel != "" && upstreamResponseModel != "" && !strings.EqualFold(requestModel, upstreamResponseModel)
}

// UpstreamResponseModelLikelyVariant identifies a mismatch that differs only
// by a dated or build suffix, such as a provider's rolling model release.
func UpstreamResponseModelLikelyVariant(requestModel, upstreamResponseModel string) bool {
	return UpstreamResponseModelMismatch(requestModel, upstreamResponseModel) && ModelsRelated(requestModel, upstreamResponseModel)
}

func modelHasPrefix(model, prefix string) bool {
	if !strings.HasPrefix(model, prefix) || len(model) <= len(prefix) {
		return false
	}
	next := model[len(prefix)]
	return next == '-' || next == '.' || next == '_'
}

// UsagePricing is how a repriced ledger row was priced.
type UsagePricing struct {
	RuleID *string
	Basis  string
}

// UpdateUsageDetail replaces fallback token estimates with the host's final
// usage record and reprices the already-settled ledger row. Preserve
// protocol-derived sources when they were already available; only relabel
// the synthetic fallback source.
func (s *Store) UpdateUsageDetail(ctx context.Context, ledgerID string, usage money.TokenUsage, cost money.MicroUSD, pricing ...UsagePricing) error {
	ledgerID = strings.TrimSpace(ledgerID)
	if ledgerID == "" {
		return fmt.Errorf("%w: usage ledger id is required", ErrInvalidArgument)
	}
	if cost < 0 {
		return fmt.Errorf("%w: cost must not be negative", ErrInvalidArgument)
	}
	if err := usage.Validate(); err != nil {
		return err
	}
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer tx.Rollback()

	var callerID, pluginKeyID, reservationID string
	var previousCost, createdAt int64
	var totalReset sql.NullInt64
	if err := tx.QueryRowContext(ctx, `SELECT u.caller_id, u.plugin_key_id, u.reservation_id, u.cost_micro_usd, u.created_at_unix_ms,
		k.total_spend_reset_at_unix_ms
		FROM usage_ledger u JOIN plugin_keys k ON k.id = u.plugin_key_id
		WHERE u.id = ?`, ledgerID).Scan(&callerID, &pluginKeyID, &reservationID, &previousCost, &createdAt, &totalReset); err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return fmt.Errorf("%w: usage ledger not found", ErrInvalidArgument)
		}
		return fmt.Errorf("load usage ledger: %w", err)
	}

	now := nowUnixMilli()
	result, err := tx.ExecContext(ctx, `UPDATE usage_ledger SET
		input_tokens=?, output_tokens=?, reasoning_tokens=?, cached_tokens=?, cache_read_tokens=?, cache_creation_tokens=?,
		total_tokens=?, cost_micro_usd=?,
		source=CASE WHEN source='reserved_fallback' AND ? THEN 'host_usage' ELSE source END
		WHERE id=?`,
		usage.Input, usage.Output, usage.Reasoning, usage.Cached, usage.CacheRead, usage.CacheCreation,
		money.ReportedTotal(usage), cost, usage.HasTokens(), ledgerID)
	if err != nil {
		return fmt.Errorf("update usage detail: %w", err)
	}
	if err := requireOneRow(result, ErrInvalidArgument); err != nil {
		return err
	}

	for _, applied := range pricing {
		if _, err := tx.ExecContext(ctx, `UPDATE usage_ledger SET
			pricing_rule_id=(SELECT id FROM pricing_rules WHERE id = ?), pricing_basis=? WHERE id=?`,
			applied.RuleID, nullableString(applied.Basis), ledgerID); err != nil {
			return fmt.Errorf("update usage pricing: %w", err)
		}
	}

	delta := int64(cost) - previousCost
	if delta != 0 {
		if !(totalReset.Valid && createdAt < totalReset.Int64) {
			result, err = tx.ExecContext(ctx, `UPDATE plugin_keys SET
				settled_spend_micro_usd = CASE
					WHEN settled_spend_micro_usd + ? < 0 THEN 0
					ELSE settled_spend_micro_usd + ?
				END,
				updated_at_unix_ms = ?
				WHERE id = ?`, delta, delta, now, pluginKeyID)
			if err != nil {
				return fmt.Errorf("adjust settled spend: %w", err)
			}
			if err := requireOneRow(result, ErrPluginKeyNotFound); err != nil {
				return err
			}
		}
		if _, err := tx.ExecContext(ctx, `UPDATE reservations SET settled_micro_usd=?, updated_at_unix_ms=?
			WHERE id=? AND status='settled'`, cost, now, reservationID); err != nil {
			return fmt.Errorf("adjust settled reservation: %w", err)
		}
		details := fmt.Sprintf(`{"previous":%d,"cost":%d}`, previousCost, cost)
		if err := insertAudit(ctx, tx, callerID, pluginKeyID, reservationID, "quota_repriced", cost, details, now); err != nil {
			return err
		}
	}
	return tx.Commit()
}

func (s *Store) GetUsage(ctx context.Context, ledgerID string) (UsageEntry, error) {
	ledgerID = strings.TrimSpace(ledgerID)
	if ledgerID == "" {
		return UsageEntry{}, fmt.Errorf("%w: usage ledger id is required", ErrInvalidArgument)
	}
	entries, err := s.ListUsage(ctx, UsageFilter{LedgerID: ledgerID, Limit: 1})
	if err != nil {
		return UsageEntry{}, err
	}
	if len(entries) == 0 {
		return UsageEntry{}, fmt.Errorf("%w: usage ledger not found", ErrInvalidArgument)
	}
	return entries[0], nil
}

// usageListQuery builds the ListUsage statement and its arguments. The default
// ordering is served by usage_ledger_created_idx, so the filter must not add a sort.
func usageListQuery(filter UsageFilter) (string, []any) {
	limit := filter.Limit
	if limit <= 0 {
		limit = 100
	}
	query := `SELECT u.id, u.reservation_id, u.caller_id, u.plugin_key_id,
		COALESCE(u.executor_type, ''), u.model, COALESCE(u.upstream_response_model, ''), u.pricing_rule_id, u.pricing_basis,
		u.input_tokens, u.output_tokens, u.reasoning_tokens, u.cached_tokens, u.cache_read_tokens,
		u.cache_creation_tokens, u.total_tokens, u.cost_micro_usd, COALESCE(u.estimated_cost_micro_usd, u.cost_micro_usd, 0), u.source,
		COALESCE(r.settlement_summary, ''), u.tier, u.result, u.first_token_latency_ms,
		u.generation_duration_ms, u.tokens_per_second, u.thinking_intensity,
		COALESCE(u.auth_id, ''), COALESCE(u.auth_index, ''), COALESCE(u.auth_name, ''), COALESCE(u.auth_label, ''),
		COALESCE(u.auth_provider, ''), COALESCE(u.auth_type, ''), COALESCE(u.auth_email, ''), COALESCE(u.auth_path, ''),
		u.created_at_unix_ms
		FROM usage_ledger u
		LEFT JOIN reservations r ON r.id = u.reservation_id`
	where, args := usageWhere(filter, "u")
	if where != "" {
		query += ` WHERE ` + where
	}
	query += ` ORDER BY u.created_at_unix_ms DESC, u.rowid ASC LIMIT ? OFFSET ?`
	args = append(args, limit, max(filter.Offset, 0))
	return query, args
}

func (s *Store) ListUsage(ctx context.Context, filter UsageFilter) ([]UsageEntry, error) {
	query, args := usageListQuery(filter)
	rows, err := s.db.QueryContext(ctx, query, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []UsageEntry
	for rows.Next() {
		var entry UsageEntry
		var pricing, basis sql.NullString
		var created int64
		var firstTokenLatency, generationDuration sql.NullInt64
		var tokensPerSecond sql.NullFloat64
		var tier, resultLabel, thinkingIntensity sql.NullString
		if err := rows.Scan(&entry.ID, &entry.ReservationID, &entry.CallerID, &entry.PluginKeyID,
			&entry.ExecutorType, &entry.Model, &entry.UpstreamResponseModel, &pricing, &basis, &entry.Usage.Input, &entry.Usage.Output, &entry.Usage.Reasoning, &entry.Usage.Cached,
			&entry.Usage.CacheRead, &entry.Usage.CacheCreation, &entry.Usage.ReportedTotal, &entry.CostMicroUSD, &entry.EstimatedCostMicroUSD, &entry.Source,
			&entry.SettlementSummary, &tier,
			&resultLabel, &firstTokenLatency, &generationDuration, &tokensPerSecond, &thinkingIntensity,
			&entry.Auth.AuthID, &entry.Auth.AuthIndex, &entry.Auth.Name, &entry.Auth.Label,
			&entry.Auth.Provider, &entry.Auth.Type, &entry.Auth.Email, &entry.Auth.Path,
			&created); err != nil {
			return nil, err
		}
		if pricing.Valid {
			value := pricing.String
			entry.PricingRuleID = &value
		}
		if basis.Valid {
			value := basis.String
			entry.PricingBasis = &value
		}
		if tier.Valid {
			value := tier.String
			entry.Metrics.Tier = &value
		}
		if resultLabel.Valid {
			value := resultLabel.String
			entry.Metrics.Result = &value
		}
		if thinkingIntensity.Valid {
			value := thinkingIntensity.String
			entry.Metrics.ThinkingIntensity = &value
		}
		if firstTokenLatency.Valid {
			value := time.Duration(firstTokenLatency.Int64) * time.Millisecond
			entry.Metrics.FirstTokenLatency = &value
		}
		if generationDuration.Valid {
			value := time.Duration(generationDuration.Int64) * time.Millisecond
			entry.Metrics.GenerationDuration = &value
		}
		if tokensPerSecond.Valid {
			value := tokensPerSecond.Float64
			entry.Metrics.TokensPerSecond = &value
		}
		entry.CreatedAt = fromUnixMilli(created)
		out = append(out, entry)
	}
	return out, rows.Err()
}

func (s *Store) CountUsage(ctx context.Context, filter UsageFilter) (int64, error) {
	where, args := usageWhere(filter, "u")
	query := `SELECT COUNT(1) FROM usage_ledger u`
	if where != "" {
		query += ` WHERE ` + where
	}
	var total int64
	if err := s.db.QueryRowContext(ctx, query, args...).Scan(&total); err != nil {
		return 0, fmt.Errorf("count usage: %w", err)
	}
	return total, nil
}

type UsageFilter struct {
	LedgerID     string
	CallerID     string
	PluginKeyID  string
	Model        string
	Source       string
	Result       string
	AuthID       string
	AuthProvider string
	AuthIndex    string
	// AuthAccount matches the canonical account of a ledger row: the executed
	// auth file name when recorded, otherwise the auth_id.
	AuthAccount     string
	From            *time.Time
	To              *time.Time
	MinCostMicroUSD *money.MicroUSD
	MaxCostMicroUSD *money.MicroUSD
	MinTokens       *int64
	MaxTokens       *int64
	Limit           int
	Offset          int
}

// UsageAuthSummary is a distinct auth identity observed in the usage ledger.
type UsageAuthSummary struct {
	AuthID      string `json:"auth_id"`
	AuthIndex   string `json:"auth_index"`
	AuthAccount string `json:"auth_account"`
	Provider    string `json:"auth_provider"`
	Name        string `json:"auth_name"`
	Label       string `json:"auth_label"`
	Email       string `json:"auth_email"`
}

func usageReportedTotalSQL(prefix string) string {
	return "CASE WHEN " + prefix + "total_tokens > 0 THEN " + prefix + "total_tokens WHEN (" +
		prefix + "input_tokens + " + prefix + "output_tokens + " + prefix + "reasoning_tokens) > 0 THEN (" +
		prefix + "input_tokens + " + prefix + "output_tokens + " + prefix + "reasoning_tokens) ELSE " +
		prefix + "cached_tokens END"
}

func usageWhere(filter UsageFilter, alias string) (string, []any) {
	prefix := ""
	if strings.TrimSpace(alias) != "" {
		prefix = strings.TrimSpace(alias) + "."
	}
	conds := make([]string, 0, 14)
	args := make([]any, 0, 14)
	if strings.TrimSpace(filter.LedgerID) != "" {
		conds = append(conds, prefix+"id = ?")
		args = append(args, filter.LedgerID)
	}
	if strings.TrimSpace(filter.CallerID) != "" {
		conds = append(conds, prefix+"caller_id = ?")
		args = append(args, filter.CallerID)
	}
	if strings.TrimSpace(filter.PluginKeyID) != "" {
		conds = append(conds, prefix+"plugin_key_id = ?")
		args = append(args, filter.PluginKeyID)
	}
	if strings.TrimSpace(filter.Model) != "" {
		conds = append(conds, prefix+"model = ?")
		args = append(args, filter.Model)
	}
	if strings.TrimSpace(filter.Source) != "" {
		conds = append(conds, prefix+"source = ?")
		args = append(args, filter.Source)
	}
	if result := strings.TrimSpace(filter.Result); result != "" {
		conds = append(conds, "LOWER(TRIM(COALESCE("+prefix+"result, ''))) = LOWER(?)")
		args = append(args, result)
	}
	authID := strings.TrimSpace(filter.AuthID)
	authIndex := strings.TrimSpace(filter.AuthIndex)
	authProvider := strings.TrimSpace(filter.AuthProvider)
	if authProvider != "" {
		providers := authQuotaProviderAliases(authProvider)
		placeholders := strings.TrimRight(strings.Repeat("?,", len(providers)), ",")
		conds = append(conds, "LOWER(TRIM(COALESCE("+prefix+"auth_provider, ''))) IN ("+placeholders+")")
		for _, provider := range providers {
			args = append(args, provider)
		}
	}
	if authID != "" {
		if authIndex == "" {
			conds = append(conds, prefix+"auth_id = ?")
			args = append(args, authID)
		} else {
			conds = append(conds, "("+prefix+"auth_id = ? OR (COALESCE("+prefix+"auth_id, '') = '' AND "+prefix+"auth_index = ?))")
			args = append(args, authID, authIndex)
		}
	} else if authIndex != "" {
		conds = append(conds, prefix+"auth_index = ?")
		args = append(args, authIndex)
	}
	if account := strings.TrimSpace(filter.AuthAccount); account != "" {
		conds = append(conds, usageAuthAccountSQL(prefix)+" = ?")
		args = append(args, account)
	}
	if filter.From != nil {
		conds = append(conds, prefix+"created_at_unix_ms >= ?")
		args = append(args, filter.From.UTC().UnixMilli())
	}
	if filter.To != nil {
		conds = append(conds, prefix+"created_at_unix_ms <= ?")
		args = append(args, filter.To.UTC().UnixMilli())
	}
	if filter.MinCostMicroUSD != nil {
		conds = append(conds, prefix+"cost_micro_usd >= ?")
		args = append(args, int64(*filter.MinCostMicroUSD))
	}
	if filter.MaxCostMicroUSD != nil {
		conds = append(conds, prefix+"cost_micro_usd <= ?")
		args = append(args, int64(*filter.MaxCostMicroUSD))
	}
	totalTokens := usageReportedTotalSQL(prefix)
	if filter.MinTokens != nil {
		conds = append(conds, totalTokens+" >= ?")
		args = append(args, *filter.MinTokens)
	}
	if filter.MaxTokens != nil {
		conds = append(conds, totalTokens+" <= ?")
		args = append(args, *filter.MaxTokens)
	}
	return strings.Join(conds, ` AND `), args
}

type UsageKeySummary struct {
	Label        string         `json:"label"`
	RequestCount int64          `json:"request_count"`
	CostMicroUSD money.MicroUSD `json:"cost_micro_usd"`
	InputTokens  int64          `json:"input_tokens"`
	OutputTokens int64          `json:"output_tokens"`
}

type UsageModelSummary struct {
	Model              string         `json:"model"`
	RequestCount       int64          `json:"request_count"`
	CostMicroUSD       money.MicroUSD `json:"cost_micro_usd"`
	InputTokens        int64          `json:"input_tokens"`
	OutputTokens       int64          `json:"output_tokens"`
	TotalTokens        int64          `json:"total_tokens"`
	CacheReadTokens    int64          `json:"cache_read_tokens"`
	AvgTokensPerSecond *float64       `json:"avg_tokens_per_second,omitempty"`
	CacheRelatedTokens int64          `json:"cache_related_tokens"`
	TPSSum             float64        `json:"tps_sum"`
	TPSCount           int64          `json:"tps_count"`
}

// UsageDailySummary is a UTC calendar-day usage rollup for dashboard trends.
type UsageDailySummary struct {
	Date                string         `json:"date"`
	InputTokens         int64          `json:"input_tokens"`
	OutputTokens        int64          `json:"output_tokens"`
	CachedTokens        int64          `json:"cached_tokens"`
	CacheReadTokens     int64          `json:"cache_read_tokens"`
	CacheCreationTokens int64          `json:"cache_creation_tokens"`
	CostMicroUSD        money.MicroUSD `json:"cost_micro_usd"`
}

type UsageOverviewSummary struct {
	RequestCount          int64          `json:"request_count"`
	TotalTokens           int64          `json:"total_tokens"`
	EstimatedCostMicroUSD money.MicroUSD `json:"estimated_cost_micro_usd"`
}

// UsageFilteredSummary is the aggregate for an arbitrary usage filter.
type UsageFilteredSummary struct {
	RequestCount        int64          `json:"request_count"`
	InputTokens         int64          `json:"input_tokens"`
	OutputTokens        int64          `json:"output_tokens"`
	ReasoningTokens     int64          `json:"reasoning_tokens"`
	CachedTokens        int64          `json:"cached_tokens"`
	CacheReadTokens     int64          `json:"cache_read_tokens"`
	CacheCreationTokens int64          `json:"cache_creation_tokens"`
	TotalTokens         int64          `json:"total_tokens"`
	CostMicroUSD        money.MicroUSD `json:"cost_micro_usd"`
}

type UsageTokenTrendPoint struct {
	Date        string `json:"date"`
	TotalTokens int64  `json:"total_tokens"`
}

func (s *Store) UsageOverviewSummary(ctx context.Context) (UsageOverviewSummary, error) {
	var summary UsageOverviewSummary
	err := s.db.QueryRowContext(ctx, `SELECT
		COUNT(1),
		COALESCE(SUM(`+usageReportedTotalSQL("")+`), 0),
		COALESCE(SUM(cost_micro_usd), 0)
	FROM usage_ledger`).Scan(&summary.RequestCount, &summary.TotalTokens, &summary.EstimatedCostMicroUSD)
	if err != nil {
		return UsageOverviewSummary{}, fmt.Errorf("summarize overview usage: %w", err)
	}
	return summary, nil
}

func (s *Store) SummarizeUsageFiltered(ctx context.Context, filter UsageFilter) (UsageFilteredSummary, error) {
	query := `SELECT COUNT(1), COALESCE(SUM(input_tokens), 0), COALESCE(SUM(output_tokens), 0),
		COALESCE(SUM(reasoning_tokens), 0), COALESCE(SUM(cached_tokens), 0),
		COALESCE(SUM(cache_read_tokens), 0), COALESCE(SUM(cache_creation_tokens), 0),
		COALESCE(SUM(` + usageReportedTotalSQL("") + `), 0),
		COALESCE(SUM(cost_micro_usd), 0)
	FROM usage_ledger u`
	where, args := usageWhere(filter, "u")
	if where != "" {
		query += ` WHERE ` + where
	}
	var summary UsageFilteredSummary
	if err := s.db.QueryRowContext(ctx, query, args...).Scan(
		&summary.RequestCount, &summary.InputTokens, &summary.OutputTokens, &summary.ReasoningTokens,
		&summary.CachedTokens, &summary.CacheReadTokens, &summary.CacheCreationTokens, &summary.TotalTokens, &summary.CostMicroUSD,
	); err != nil {
		return UsageFilteredSummary{}, fmt.Errorf("summarize filtered usage: %w", err)
	}
	return summary, nil
}

func (s *Store) UsageTokenTrend(ctx context.Context, days int) ([]UsageTokenTrendPoint, error) {
	if days <= 0 || days > 365 {
		days = 30
	}
	from := time.Now().UTC().AddDate(0, 0, 1-days).Truncate(24 * time.Hour).UnixMilli()
	rows, err := s.db.QueryContext(ctx, `SELECT
		strftime('%Y-%m-%d', created_at_unix_ms / 1000, 'unixepoch') AS day,
		COALESCE(SUM(`+usageReportedTotalSQL("")+`), 0)
	FROM usage_ledger
	WHERE created_at_unix_ms >= ?
	GROUP BY day
	ORDER BY day`, from)
	if err != nil {
		return nil, fmt.Errorf("summarize token trend: %w", err)
	}
	defer rows.Close()
	points := make([]UsageTokenTrendPoint, 0, days)
	for rows.Next() {
		var point UsageTokenTrendPoint
		if err := rows.Scan(&point.Date, &point.TotalTokens); err != nil {
			return nil, err
		}
		points = append(points, point)
	}
	return points, rows.Err()
}

func (s *Store) SummarizeUsageByKey(ctx context.Context, callerID string) ([]UsageKeySummary, error) {
	return s.SummarizeUsageByKeyFiltered(ctx, UsageFilter{CallerID: callerID})
}

func (s *Store) SummarizeUsageByKeyFiltered(ctx context.Context, filter UsageFilter) ([]UsageKeySummary, error) {
	query := `
SELECT COALESCE(k.label, ''),
	COUNT(1), COALESCE(SUM(u.cost_micro_usd), 0),
	COALESCE(SUM(u.input_tokens), 0), COALESCE(SUM(u.output_tokens), 0)
FROM usage_ledger u
LEFT JOIN plugin_keys k ON k.id = u.plugin_key_id`
	where, args := usageWhere(filter, "u")
	if where != "" {
		query += ` WHERE ` + where
	}
	query += ` GROUP BY u.plugin_key_id, COALESCE(k.label, '')
ORDER BY COALESCE(SUM(u.cost_micro_usd), 0) DESC, COUNT(1) DESC`
	rows, err := s.db.QueryContext(ctx, query, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []UsageKeySummary
	for rows.Next() {
		var item UsageKeySummary
		if err := rows.Scan(&item.Label, &item.RequestCount, &item.CostMicroUSD,
			&item.InputTokens, &item.OutputTokens); err != nil {
			return nil, err
		}
		out = append(out, item)
	}
	return out, rows.Err()
}

func (s *Store) SummarizeUsageByModel(ctx context.Context, callerID, pluginKeyID string) ([]UsageModelSummary, error) {
	return s.SummarizeUsageByModelFiltered(ctx, UsageFilter{CallerID: callerID, PluginKeyID: pluginKeyID})
}

func (s *Store) SummarizeUsageByModelFiltered(ctx context.Context, filter UsageFilter) ([]UsageModelSummary, error) {
	query := `
	SELECT u.model, COUNT(1), COALESCE(SUM(u.cost_micro_usd), 0),
	COALESCE(SUM(u.input_tokens), 0), COALESCE(SUM(u.output_tokens), 0),
	COALESCE(SUM(` + usageReportedTotalSQL("u.") + `), 0),
	COALESCE(SUM(u.cache_read_tokens), 0),
	AVG(CASE WHEN u.tokens_per_second IS NOT NULL AND u.tokens_per_second > 0 THEN u.tokens_per_second END),
	COALESCE(SUM(` + usageCacheRelatedSQL("u.") + `), 0),
	COALESCE(SUM(CASE WHEN u.tokens_per_second > 0 THEN u.tokens_per_second ELSE 0 END), 0),
	COALESCE(SUM(CASE WHEN u.tokens_per_second > 0 THEN 1 ELSE 0 END), 0)
FROM usage_ledger u`
	where, args := usageWhere(filter, "u")
	if where != "" {
		query += ` WHERE ` + where
	}
	query += ` GROUP BY u.model ORDER BY COALESCE(SUM(u.cost_micro_usd), 0) DESC, COUNT(1) DESC`
	rows, err := s.db.QueryContext(ctx, query, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []UsageModelSummary
	for rows.Next() {
		var item UsageModelSummary
		var avgTPS sql.NullFloat64
		if err := rows.Scan(&item.Model, &item.RequestCount, &item.CostMicroUSD, &item.InputTokens, &item.OutputTokens, &item.TotalTokens, &item.CacheReadTokens, &avgTPS, &item.CacheRelatedTokens, &item.TPSSum, &item.TPSCount); err != nil {
			return nil, err
		}
		if avgTPS.Valid {
			value := avgTPS.Float64
			item.AvgTokensPerSecond = &value
		}
		out = append(out, item)
	}
	return out, rows.Err()
}

// ListUsedAuths returns distinct auth identities that appear in the usage ledger.
// usageAuthAccountSQL is the canonical account of a ledger row. Older rows can
// carry a pre-selected auth_id that differs from the auth that actually served
// the request (auth_name/auth_index), so the executed auth file wins.
func usageAuthAccountSQL(prefix string) string {
	return "COALESCE(NULLIF(TRIM(" + prefix + "auth_name), ''), NULLIF(TRIM(" + prefix + "auth_id), ''), TRIM(COALESCE(" + prefix + "auth_index, '')))"
}

// ListUsedAuths returns one entry per canonical account. AuthAccount carries
// the key to filter on; AuthID mirrors it for older clients.
func (s *Store) ListUsedAuths(ctx context.Context) ([]UsageAuthSummary, error) {
	rows, err := s.db.QueryContext(ctx, `
SELECT account, COALESCE(MAX(NULLIF(auth_index, '')), ''), COALESCE(MAX(NULLIF(auth_provider, '')), ''),
	COALESCE(MAX(NULLIF(auth_name, '')), ''), COALESCE(MAX(NULLIF(auth_label, '')), ''), COALESCE(MAX(NULLIF(auth_email, '')), '')
FROM usage_auth_catalog
GROUP BY account
ORDER BY 5 COLLATE NOCASE, 6 COLLATE NOCASE, 4 COLLATE NOCASE, 1 COLLATE NOCASE`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []UsageAuthSummary
	for rows.Next() {
		var item UsageAuthSummary
		if err := rows.Scan(&item.AuthAccount, &item.AuthIndex, &item.Provider, &item.Name, &item.Label, &item.Email); err != nil {
			return nil, err
		}
		item.AuthID = item.AuthAccount
		out = append(out, item)
	}
	return out, rows.Err()
}

func usageTrendLayout(grain string) string {
	switch strings.ToLower(strings.TrimSpace(grain)) {
	case "hour":
		return "%Y-%m-%dT%H:00"
	case "month":
		return "%Y-%m"
	default:
		return "%Y-%m-%d"
	}
}

// quarterHourMS divides every current zone offset, so UTC quarter hours can be
// regrouped into any local hour, day or month.
const quarterHourMS = 15 * 60 * 1000

func (s *Store) SummarizeUsageTrendFiltered(ctx context.Context, filter UsageFilter, grain string) ([]UsageDailySummary, error) {
	zoneName, zone, err := s.Timezone(ctx)
	if err != nil {
		return nil, err
	}
	bucket := `strftime('` + usageTrendLayout(grain) + `', u.created_at_unix_ms / 1000, 'unixepoch')`
	if zoneName != "" {
		bucket = fmt.Sprintf("u.created_at_unix_ms / %d", quarterHourMS)
	}
	query := `SELECT ` + bucket + ` AS bucket,
		COALESCE(SUM(u.input_tokens), 0), COALESCE(SUM(u.output_tokens), 0), COALESCE(SUM(u.cached_tokens), 0),
		COALESCE(SUM(u.cache_read_tokens), 0), COALESCE(SUM(u.cache_creation_tokens), 0),
		COALESCE(SUM(u.cost_micro_usd), 0)
	FROM usage_ledger u`
	where, args := usageWhere(filter, "u")
	if where != "" {
		query += ` WHERE ` + where
	}
	query += ` GROUP BY bucket ORDER BY bucket`
	rows, err := s.db.QueryContext(ctx, query, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []UsageDailySummary
	for rows.Next() {
		var item UsageDailySummary
		if err := rows.Scan(&item.Date, &item.InputTokens, &item.OutputTokens, &item.CachedTokens, &item.CacheReadTokens, &item.CacheCreationTokens, &item.CostMicroUSD); err != nil {
			return nil, err
		}
		out = append(out, item)
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	if zoneName != "" {
		return localTrend(out, zone, grain)
	}
	return out, nil
}

// localTrend regroups quarter-hour rows, whose Date is the quarter's index, into
// the local calendar buckets of the given grain.
func localTrend(quarters []UsageDailySummary, zone *time.Location, grain string) ([]UsageDailySummary, error) {
	layout := "2006-01-02"
	switch usageTrendLayout(grain) {
	case "%Y-%m-%dT%H:00":
		layout = "2006-01-02T15:00"
	case "%Y-%m":
		layout = "2006-01"
	}
	var out []UsageDailySummary
	index := map[string]int{}
	for _, item := range quarters {
		quarter, err := strconv.ParseInt(item.Date, 10, 64)
		if err != nil {
			return nil, fmt.Errorf("parse trend bucket: %w", err)
		}
		item.Date = time.UnixMilli(quarter * quarterHourMS).In(zone).Format(layout)
		i, ok := index[item.Date]
		if !ok {
			index[item.Date] = len(out)
			out = append(out, item)
			continue
		}
		total := &out[i]
		total.InputTokens += item.InputTokens
		total.OutputTokens += item.OutputTokens
		total.CachedTokens += item.CachedTokens
		total.CacheReadTokens += item.CacheReadTokens
		total.CacheCreationTokens += item.CacheCreationTokens
		total.CostMicroUSD += item.CostMicroUSD
	}
	sort.Slice(out, func(i, j int) bool { return out[i].Date < out[j].Date })
	return out, nil
}

// UsageTrendBucket is an hourly usage rollup. StartUnixMS is the start of the
// hour in the caller's fixed UTC offset, so clients can regroup buckets into
// local days or months without the row cap applied to recent usage lists.
type UsageTrendBucket struct {
	StartUnixMS         int64          `json:"start_unix_ms"`
	RequestCount        int64          `json:"request_count"`
	InputTokens         int64          `json:"input_tokens"`
	OutputTokens        int64          `json:"output_tokens"`
	CachedTokens        int64          `json:"cached_tokens"`
	CacheReadTokens     int64          `json:"cache_read_tokens"`
	CacheCreationTokens int64          `json:"cache_creation_tokens"`
	CacheRelatedTokens  int64          `json:"cache_related_tokens"`
	TotalTokens         int64          `json:"total_tokens"`
	CostMicroUSD        money.MicroUSD `json:"cost_micro_usd"`
}

// SummarizeUsageHourlyBuckets aggregates every matching ledger row (no Limit)
// into hourly buckets of the configured zone, or, when none is set, aligned to
// offsetMinutes east of UTC.
func (s *Store) SummarizeUsageHourlyBuckets(ctx context.Context, filter UsageFilter, offsetMinutes int) ([]UsageTrendBucket, error) {
	if offsetMinutes < -14*60 || offsetMinutes > 14*60 {
		offsetMinutes = 0
	}
	zoneName, zone, err := s.Timezone(ctx)
	if err != nil {
		return nil, err
	}
	offsetMS, widthMS := int64(offsetMinutes)*60000, int64(3600000)
	if zoneName != "" {
		offsetMS, widthMS = 0, quarterHourMS
	}
	cacheRelated := usageCacheRelatedSQL("u.")
	query := `SELECT ((u.created_at_unix_ms + ?) / ?) AS bucket, COUNT(1),
		COALESCE(SUM(u.input_tokens), 0), COALESCE(SUM(u.output_tokens), 0), COALESCE(SUM(u.cached_tokens), 0),
		COALESCE(SUM(u.cache_read_tokens), 0), COALESCE(SUM(u.cache_creation_tokens), 0),
		COALESCE(SUM(` + cacheRelated + `), 0), COALESCE(SUM(` + usageReportedTotalSQL("u.") + `), 0),
		COALESCE(SUM(u.cost_micro_usd), 0)
	FROM usage_ledger u`
	args := []any{offsetMS, widthMS}
	where, whereArgs := usageWhere(filter, "u")
	if where != "" {
		query += ` WHERE ` + where
		args = append(args, whereArgs...)
	}
	query += ` GROUP BY bucket ORDER BY bucket`
	rows, err := s.db.QueryContext(ctx, query, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := []UsageTrendBucket{}
	for rows.Next() {
		var item UsageTrendBucket
		var bucket int64
		if err := rows.Scan(&bucket, &item.RequestCount, &item.InputTokens, &item.OutputTokens, &item.CachedTokens, &item.CacheReadTokens, &item.CacheCreationTokens, &item.CacheRelatedTokens, &item.TotalTokens, &item.CostMicroUSD); err != nil {
			return nil, err
		}
		item.StartUnixMS = bucket*widthMS - offsetMS
		out = append(out, item)
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	if zoneName != "" {
		return localHourBuckets(out, zone), nil
	}
	return out, nil
}

// localHourBuckets merges ordered quarter-hour buckets into local hours.
func localHourBuckets(quarters []UsageTrendBucket, zone *time.Location) []UsageTrendBucket {
	out := []UsageTrendBucket{}
	for _, item := range quarters {
		at := time.UnixMilli(item.StartUnixMS).In(zone)
		item.StartUnixMS -= int64(at.Minute()) * 60000
		if len(out) == 0 || out[len(out)-1].StartUnixMS != item.StartUnixMS {
			out = append(out, item)
			continue
		}
		total := &out[len(out)-1]
		total.RequestCount += item.RequestCount
		total.InputTokens += item.InputTokens
		total.OutputTokens += item.OutputTokens
		total.CachedTokens += item.CachedTokens
		total.CacheReadTokens += item.CacheReadTokens
		total.CacheCreationTokens += item.CacheCreationTokens
		total.CacheRelatedTokens += item.CacheRelatedTokens
		total.TotalTokens += item.TotalTokens
		total.CostMicroUSD += item.CostMicroUSD
	}
	return out
}

// usageCacheRelatedSQL mirrors console.js usageCacheRelated for the given column
// prefix ("u." in queries, "NEW."/"OLD." in rollup triggers).
func usageCacheRelatedSQL(prefix string) string {
	return "CASE WHEN " + prefix + "input_tokens > 0 THEN " + prefix + "input_tokens ELSE (CASE WHEN " +
		prefix + "cache_read_tokens > 0 THEN " + prefix + "cache_read_tokens ELSE " + prefix + "cached_tokens END) + " +
		prefix + "cache_creation_tokens END"
}

// SummarizeAllUsageByModel returns the unfiltered per-model summary from the
// usage_model_rollup table maintained by triggers. Ordering matches
// SummarizeUsageByModelFiltered, with model as a deterministic final tiebreak.
func (s *Store) SummarizeAllUsageByModel(ctx context.Context) ([]UsageModelSummary, error) {
	rows, err := s.db.QueryContext(ctx, `SELECT model, request_count, cost_micro_usd, input_tokens, output_tokens,
		total_tokens, cache_read_tokens,
		CASE WHEN tps_count > 0 THEN tps_sum / tps_count END,
		cache_related_tokens, tps_sum, tps_count
	FROM usage_model_rollup
	ORDER BY cost_micro_usd DESC, request_count DESC, model ASC`)
	if err != nil {
		return nil, fmt.Errorf("summarize all usage by model: %w", err)
	}
	defer rows.Close()
	var out []UsageModelSummary
	for rows.Next() {
		var item UsageModelSummary
		var avgTPS sql.NullFloat64
		if err := rows.Scan(&item.Model, &item.RequestCount, &item.CostMicroUSD, &item.InputTokens, &item.OutputTokens, &item.TotalTokens, &item.CacheReadTokens, &avgTPS, &item.CacheRelatedTokens, &item.TPSSum, &item.TPSCount); err != nil {
			return nil, err
		}
		if avgTPS.Valid {
			value := avgTPS.Float64
			item.AvgTokensPerSecond = &value
		}
		out = append(out, item)
	}
	return out, rows.Err()
}

// BackendUsage counts the billed requests of one requested name and backend.
type BackendUsage struct {
	Model        string
	BackendModel string
	Requests     int64
}

func (s *Store) BackendUsageSince(ctx context.Context, sinceUnixMilli int64) ([]BackendUsage, error) {
	rows, err := s.db.QueryContext(ctx, `SELECT model, upstream_response_model, COUNT(1) FROM usage_ledger
		WHERE created_at_unix_ms >= ? AND total_tokens > 0 AND upstream_response_model <> ''
		GROUP BY model, upstream_response_model ORDER BY upstream_response_model, model`, sinceUnixMilli)
	if err != nil {
		return nil, fmt.Errorf("group usage by backend: %w", err)
	}
	defer rows.Close()
	var out []BackendUsage
	for rows.Next() {
		var item BackendUsage
		if err := rows.Scan(&item.Model, &item.BackendModel, &item.Requests); err != nil {
			return nil, err
		}
		out = append(out, item)
	}
	return out, rows.Err()
}
