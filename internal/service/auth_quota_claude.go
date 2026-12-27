package service

import (
	"context"
	"fmt"
	"math"
	"net/http"
	"strings"
	"time"
)

func claude(ctx context.Context, s AuthQuotaSource, cb string, c quotaCredentials) (quotaSnapshot, error) {
	h := headers(c.token)
	h.Set("Anthropic-Beta", "oauth-2025-04-20")
	h.Set("Anthropic-Version", "2023-06-01")
	d, e := request(ctx, s, cb, "GET", "https://api.anthropic.com/api/oauth/usage", h, nil)
	if e != nil {
		return quotaSnapshot{}, e
	}
	w := claudeWindows(d)
	if len(w) == 0 {
		return quotaSnapshot{}, fmt.Errorf("claude quota response has no recognized windows")
	}
	return quotaSnapshot{Plan: claudePlan(ctx, s, cb, h, d), Windows: w}, nil
}

// claudeFlatSpec is one flat usage key. Flat keys fill only the ids the limits
// list did not provide.
type claudeFlatSpec struct {
	id, scope, scopeID string
	duration           *int64
}

func claudeFlatSpecs() []claudeFlatSpec {
	return []claudeFlatSpec{
		{"five_hour", "account", "", int64ptr(18000)},
		{"seven_day", "account", "", int64ptr(604800)},
		{"seven_day_oauth_apps", "account", "", int64ptr(604800)},
		{"seven_day_opus", "model", "opus", int64ptr(604800)},
		{"seven_day_sonnet", "model", "sonnet", int64ptr(604800)},
		{"seven_day_cowork", "account", "", int64ptr(604800)},
		{"seven_day_omelette", "account", "", int64ptr(604800)},
		{"iguana_necktie", "account", "", nil},
	}
}

// claudeWindows orders the windows as session, weekly, per-model weekly, other
// flat keys, then extra usage. The first entry for an id wins, so the limits
// list takes precedence over a flat key with the same id.
func claudeWindows(usage map[string]any) []AuthQuotaWindow {
	var session, weekly, models, others, extra []AuthQuotaWindow
	seen := map[string]bool{}
	add := func(group *[]AuthQuotaWindow, window AuthQuotaWindow) {
		if seen[window.ID] {
			return
		}
		seen[window.ID] = true
		*group = append(*group, window)
	}
	for _, raw := range anySlice(usage, "limits") {
		entry, ok := raw.(map[string]any)
		if !ok {
			continue
		}
		percent := number(entry, "percent_precise", "percent")
		if percent == nil {
			continue
		}
		resetsAt := timeField(entry, "resets_at")
		kind, _ := entry["kind"].(string)
		switch kind {
		case "session":
			add(&session, claudePercentWindow("five_hour", "five_hour", "account", "", int64ptr(18000), resetsAt, *percent))
		case "weekly_all":
			add(&weekly, claudePercentWindow("seven_day", "seven_day", "account", "", int64ptr(604800), resetsAt, *percent))
		case "weekly_scoped":
			if window, ok := claudeScopedWindow(entry, *percent, resetsAt); ok {
				add(&models, window)
			}
		}
	}
	for _, spec := range claudeFlatSpecs() {
		if seen[spec.id] {
			continue
		}
		m, ok := objectAny(usage, spec.id, strings.ReplaceAll(spec.id, "_", ""))
		if !ok {
			continue
		}
		percent := number(m, "utilization")
		if percent == nil {
			continue
		}
		window := claudePercentWindow(spec.id, spec.id, spec.scope, spec.scopeID, spec.duration, timeField(m, "resets_at", "resetsAt"), *percent)
		switch spec.id {
		case "five_hour":
			add(&session, window)
		case "seven_day":
			add(&weekly, window)
		case "seven_day_opus", "seven_day_sonnet":
			add(&models, window)
		default:
			add(&others, window)
		}
	}
	if m, ok := object(usage, "extra_usage"); ok {
		if window, ok := valueWindow("extra_usage", "Extra usage", "credits", number(m, "monthly_limit"), number(m, "used_credits"), claudeOptionalFraction(number(m, "utilization")), timeField(m, "resets_at"), nil); ok {
			extra = append(extra, window)
		}
	}
	var out []AuthQuotaWindow
	for _, group := range [][]AuthQuotaWindow{session, weekly, models, others, extra} {
		out = append(out, group...)
	}
	return out
}

// claudeScopedWindow names a per-model weekly limit by its display name, or by
// its id when unnamed. A limit tied to a surface is not an account plan window.
func claudeScopedWindow(entry map[string]any, percent float64, resetsAt *time.Time) (AuthQuotaWindow, bool) {
	scope, ok := object(entry, "scope")
	if !ok || scope["surface"] != nil {
		return AuthQuotaWindow{}, false
	}
	model, ok := object(scope, "model")
	if !ok {
		return AuthQuotaWindow{}, false
	}
	label, slug := claudeModelLabelAndSlug(model)
	if slug == "" {
		return AuthQuotaWindow{}, false
	}
	id := "seven_day_model_" + slug
	if slug == "opus" || slug == "sonnet" {
		id = "seven_day_" + slug
	}
	return claudePercentWindow(id, label, "model", slug, int64ptr(604800), resetsAt, percent), true
}

// claudeModelLabelAndSlug labels a per-model limit by its display name, or by its
// id when unnamed. The slug names the window id and comes from the first of the
// display name and id that yields one, so a name in a script the slug cannot
// carry keeps its label.
func claudeModelLabelAndSlug(model map[string]any) (label, slug string) {
	label = claudeModelText(model, "display_name")
	if label == "" {
		label = claudeModelText(model, "id")
	}
	for _, key := range []string{"display_name", "id"} {
		if slug = codexSlug(claudeModelText(model, key)); slug != "" {
			return label, slug
		}
	}
	return label, ""
}

func claudeModelText(model map[string]any, key string) string {
	text, _ := model[key].(string)
	return strings.TrimSpace(strings.TrimPrefix(strings.TrimSpace(text), "Claude "))
}

// claudePercentWindow stores a Claude percentage as the share of a limit of 1.
// Claude percentages always sit on a 0-100 scale, so the value is clamped there
// rather than guessed from its magnitude.
func claudePercentWindow(id, label, scope, scopeID string, seconds *int64, resetsAt *time.Time, percent float64) AuthQuotaWindow {
	fraction := claudeFraction(percent)
	window, _ := valueWindow(id, label, "requests", ptr(1), nil, &fraction, resetsAt, seconds)
	window.Scope, window.ScopeID = scope, scopeID
	if resetsAt != nil && seconds != nil {
		start := resetsAt.Add(-time.Duration(*seconds) * time.Second)
		window.CycleStartAt = &start
	}
	return window
}

func claudeOptionalFraction(percent *float64) *float64 {
	if percent == nil {
		return nil
	}
	fraction := claudeFraction(*percent)
	return &fraction
}

// claudeFraction maps a Claude percentage onto a 0-1 share, clamped to 0-100 first.
func claudeFraction(percent float64) float64 {
	return math.Min(math.Max(percent, 0), 100) / 100
}

func claudePlan(ctx context.Context, s AuthQuotaSource, cb string, h http.Header, usage map[string]any) string {
	plan := quotaPlanText(usage, "plan_type", "plan", "subscriptionType", "subscription_type", "rate_limit_tier")
	profile, err := request(ctx, s, cb, "GET", "https://api.anthropic.com/api/oauth/profile", h, nil)
	if err == nil {
		plan = first(
			quotaPlanText(profile, "rate_limit_tier", "rateLimitTier"),
			quotaPlanText(profile, "organization_type", "organizationType"),
			quotaPlanText(profile, "subscriptionType", "subscription_type"),
			plan,
		)
		if plan == "" {
			if max, ok := findBool(profile, "has_claude_max"); ok && max {
				plan = "max"
			} else if pro, ok := findBool(profile, "has_claude_pro"); ok && pro {
				plan = "pro"
			}
		}
	}
	return plan
}
