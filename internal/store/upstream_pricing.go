package store

import (
	"context"
	"errors"
	"fmt"
	"regexp/syntax"
	"slices"
	"strings"

	"github.com/yuluo688/credit-manager/internal/money"
)

// Pricing basis tells which rule priced a ledger row. Rows settled before this
// was recorded, rejected requests, and zero-cost attempts on names with their
// own rule (even when late usage charges them) have none.
const (
	BasisRequested = "requested"
	BasisUpstream  = "backend"
	BasisDefault   = "default"
	BasisNone      = "none"
)

// PricingResolution is the price card that applies to one request.
type PricingResolution struct {
	Basis string
	// RuleID is nil when no stored rule applies.
	RuleID *string
	// PricedModel is the name whose rule was used. An empty accounting mode is
	// inferred from it.
	PricedModel string
	Price       money.PricePerMTok
	Tiers       []money.PriceTier
}

// Cost bills usage with the resolved card.
func (r PricingResolution) Cost(usage money.TokenUsage, serviceTier string) (money.MicroUSD, error) {
	return money.CostForTiered(usage, r.Price, r.Tiers, r.PricedModel, "", serviceTier)
}

// ResolveUpstreamPricing prices a requested name that has no rule of its own:
// first the rule of the model that served it, then the catch-all rule, then the
// default card. Without any of them the request is free.
func ResolveUpstreamPricing(rules []PricingRule, requested, upstream string, defaultCard *money.PricePerMTok) (PricingResolution, error) {
	upstream = strings.TrimSpace(upstream)
	rule, ok, err := UpstreamPricingRule(rules, upstream)
	if err != nil {
		return PricingResolution{}, err
	}
	if ok {
		return ruleResolution(BasisUpstream, rule, upstream), nil
	}
	rule, err = WinningPricingRule(rules, requested)
	switch {
	case err == nil && hasPrice(rule.Price, rule.Tiers):
		return ruleResolution(BasisDefault, rule, requested), nil
	case err == nil:
		return ruleResolution(BasisNone, rule, requested), nil
	case !errors.Is(err, ErrPricingRuleNotFound):
		return PricingResolution{}, err
	case defaultCard != nil && hasPrice(*defaultCard, nil):
		return PricingResolution{Basis: BasisDefault, PricedModel: requested, Price: *defaultCard}, nil
	}
	return PricingResolution{Basis: BasisNone, PricedModel: requested}, nil
}

func ruleResolution(basis string, rule PricingRule, priced string) PricingResolution {
	id := rule.ID
	return PricingResolution{Basis: basis, RuleID: &id, PricedModel: priced, Price: rule.Price, Tiers: rule.Tiers}
}

// HasOwnPricingRule reports whether the winning rule of a name is more specific
// than a catch-all.
func HasOwnPricingRule(rules []PricingRule, model string) (bool, error) {
	_, own, err := ownPricingRule(rules, model)
	return own, err
}

func ownPricingRule(rules []PricingRule, model string) (PricingRule, bool, error) {
	rule, err := WinningPricingRule(rules, model)
	if errors.Is(err, ErrPricingRuleNotFound) {
		return PricingRule{}, false, nil
	}
	if err != nil {
		return PricingRule{}, false, err
	}
	return rule, !isCatchAll(rule), nil
}

// isCatchAll reports whether a rule is written to match any name: a glob of
// only *, or a regexp of only "any character", such as .* or ^.+$. Every other
// pattern, however broad, belongs to the names it matches and keeps its price.
func isCatchAll(rule PricingRule) bool {
	switch rule.MatchKind {
	case MatchGlob:
		return rule.Pattern != "" && strings.Trim(rule.Pattern, "*") == ""
	case MatchRegexp:
		parsed, err := syntax.Parse(rule.Pattern, syntax.Perl)
		return err == nil && matchesAnyText(parsed)
	}
	return false
}

func matchesAnyText(re *syntax.Regexp) bool {
	switch re.Op {
	case syntax.OpAnyChar, syntax.OpAnyCharNotNL:
		return true
	case syntax.OpStar, syntax.OpPlus, syntax.OpCapture:
		return matchesAnyText(re.Sub[0])
	case syntax.OpConcat:
		inner := slices.DeleteFunc(slices.Clone(re.Sub), func(sub *syntax.Regexp) bool {
			return sub.Op == syntax.OpBeginText || sub.Op == syntax.OpEndText
		})
		return len(inner) == 1 && matchesAnyText(inner[0])
	}
	return false
}

// HasOwnPricingRules reports whether any rule is more specific than a catch-all.
// Only catch-alls price every name the same way, so with none the console
// does not flag unpriced usage.
func HasOwnPricingRules(rules []PricingRule) bool {
	return slices.ContainsFunc(rules, func(rule PricingRule) bool { return !isCatchAll(rule) })
}

// UpstreamPricingRule returns the rule that prices requests served by upstream.
// Disabling a rule stops clients from asking for that name; a request already
// served through another name still costs its price. A disabled rule at zero is
// how the console switches off an unpriced model, so it counts as no price.
func UpstreamPricingRule(rules []PricingRule, upstream string) (PricingRule, bool, error) {
	if upstream = strings.TrimSpace(upstream); upstream == "" {
		return PricingRule{}, false, nil
	}
	rule, own, err := ownPricingRule(rules, upstream)
	if err != nil || !own || (!rule.Enabled && !hasPrice(rule.Price, rule.Tiers)) {
		return PricingRule{}, false, err
	}
	return rule, true, nil
}

func hasPrice(price money.PricePerMTok, tiers []money.PriceTier) bool {
	if price.IsPerImage() {
		return price.PerImage > 0
	}
	cards := []money.PricePerMTok{price}
	for _, tier := range tiers {
		cards = append(cards, tier.Price)
	}
	for _, card := range cards {
		if card.Input > 0 || card.Output > 0 || card.Reasoning > 0 || card.Cached > 0 || card.CacheRead > 0 || card.CacheCreation > 0 {
			return true
		}
	}
	return false
}

// recentUpstreamModelsQuery is served by the created index, so the window scan
// does not grow with the table's history for other names.
const recentUpstreamModelsQuery = `SELECT DISTINCT upstream_response_model FROM usage_ledger INDEXED BY usage_ledger_created_idx
	WHERE created_at_unix_ms >= ? AND model = ? AND upstream_response_model <> ''`

// RecentUpstreamModels lists the models that served a requested name since then.
func (s *Store) RecentUpstreamModels(ctx context.Context, model string, sinceUnixMilli int64) ([]string, error) {
	rows, err := s.db.QueryContext(ctx, recentUpstreamModelsQuery, sinceUnixMilli, model)
	if err != nil {
		return nil, fmt.Errorf("list recent upstream models: %w", err)
	}
	defer rows.Close()
	var out []string
	for rows.Next() {
		var value string
		if err := rows.Scan(&value); err != nil {
			return nil, err
		}
		out = append(out, value)
	}
	return out, rows.Err()
}
