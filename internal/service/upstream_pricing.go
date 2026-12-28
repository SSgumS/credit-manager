package service

import (
	"context"
	"fmt"
	"reflect"
	"sync"
	"time"

	"github.com/yuluo688/credit-manager/internal/config"
	"github.com/yuluo688/credit-manager/internal/money"
	"github.com/yuluo688/credit-manager/internal/store"
)

// upstreamFallback prices a requested name that has no rule of its own. It
// keeps the rules admission read, so a rule changed while the request runs does
// not change its price. It lives as long as the capture, which is also
// the only way late host usage can reach the ledger row.
type upstreamFallback struct {
	model       string
	rules       []store.PricingRule
	defaultCard *money.PricePerMTok
	images      int64
}

// upstream is nil when the requested name's own rule prices the row.
func (m HostUsageMatch) upstream() *upstreamFallback {
	if m.plan == nil {
		return nil
	}
	return m.plan.upstream
}

func (f *upstreamFallback) resolve(upstream string) (store.PricingResolution, error) {
	return store.ResolveUpstreamPricing(f.rules, f.model, upstream, f.defaultCard)
}

// forFailedAttempt keeps the same rules for a failed attempt but drops its
// reserved image count, so a failure never bills images.
func (f *upstreamFallback) forFailedAttempt() *upstreamFallback {
	if f == nil {
		return nil
	}
	failed := *f
	failed.images = 0
	return &failed
}

// price fills cost and rule once the settlement names the upstream model. It
// does not touch the database and may run under the capture lock.
func (f *upstreamFallback) price(settlement *store.Settlement) error {
	resolution, err := f.resolve(settlement.UpstreamResponseModel)
	if err != nil {
		return err
	}
	settlement.PricingRuleID, settlement.PricingBasis = resolution.RuleID, resolution.Basis
	// Missing usage is billed later, when the host reports it.
	if settlement.Source == "reserved_fallback" {
		return nil
	}
	if resolution.Price.IsPerImage() && settlement.Usage.Images <= 0 {
		settlement.Usage.Images = f.images
	}
	settlement.CostMicroUSD, err = costUpstream(resolution, settlement.Usage, metricsServiceTier(settlement.Metrics))
	return err
}

// costUpstream bills usage with the resolved card. A per-image card with no
// images bills nothing: money.Cost would bill one image for a zero count, and
// only a failed attempt, whose image count is dropped, gets there.
func costUpstream(resolution store.PricingResolution, usage money.TokenUsage, serviceTier string) (money.MicroUSD, error) {
	if resolution.Price.IsPerImage() && usage.Images <= 0 {
		return 0, nil
	}
	return resolution.Cost(usage, serviceTier)
}

// withUpstreamFallback marks a plan whose name has no rule of its own and holds
// what its dearest recent upstream model would cost. The model that will serve
// the request is unknown here; without this hold, requests in flight would not
// count against the key's limits.
func (s *Service) withUpstreamFallback(ctx context.Context, plan ReservePlan, body []byte, meta *requestMetadata) (ReservePlan, error) {
	rules, err := s.store.ListPricingRules(ctx)
	if err != nil {
		return ReservePlan{}, fmt.Errorf("list pricing rules: %w", err)
	}
	if own, err := store.HasOwnPricingRule(rules, plan.Model); err != nil || own {
		return plan, err
	}
	fallback := &upstreamFallback{model: plan.Model, rules: s.sharedRules(rules), images: 1}
	if s.cfg.Pricing.UnknownPolicy == config.UnknownPricingDefault {
		card := defaultPriceCard(s.cfg.Pricing.Default)
		fallback.defaultCard = &card
	}
	if len(body) > 0 {
		fallback.images = meta.imageCount()
	}
	plan.upstream = fallback
	input, output := plan.InputEstimate, plan.OutputEstimate
	if plan.Price.IsPerImage() {
		// A per-image catch-all leaves no token estimate.
		input, output = estimateTokensWithLimit(body, meta.outputLimit(), s.cfg.Limits.DefaultOutputReserve, s.cfg.Limits.MaxTokenEstimate)
	}

	upstreams, err := s.recentUpstreamModels(ctx, plan.Model)
	if err != nil {
		return ReservePlan{}, err
	}
	for _, upstream := range upstreams {
		rule, ok, err := store.UpstreamPricingRule(rules, upstream)
		if err != nil {
			return ReservePlan{}, err
		}
		if !ok {
			continue
		}
		usage := money.TokenUsage{Images: fallback.images}
		if !rule.Price.IsPerImage() {
			usage = money.TokenUsage{Input: input, Output: output}
		}
		cost, err := money.CostForTiered(usage, rule.Price, money.ServiceTiers(rule.Tiers), upstream, "", meta.serviceTier())
		if err != nil {
			return ReservePlan{}, err
		}
		plan.Amount = max(plan.Amount, cost)
	}
	return plan, nil
}

// sharedRules returns the slice kept by earlier requests while the rules are
// unchanged, so waiting captures do not each hold a copy.
func (s *Service) sharedRules(rules []store.PricingRule) []store.PricingRule {
	s.upstreamsMu.Lock()
	defer s.upstreamsMu.Unlock()
	if !reflect.DeepEqual(s.upstreamRules, rules) {
		s.upstreamRules = rules
	}
	return s.upstreamRules
}

const (
	recentUpstreamWindow = 24 * time.Hour
	recentUpstreamTTL    = 5 * time.Minute
	// maxRecentUpstreamNames bounds the cache; clients choose the names.
	maxRecentUpstreamNames = 1024
)

type recentUpstreams struct {
	models  []string
	expires time.Time
}

func (s *Service) recentUpstreamModels(ctx context.Context, model string) ([]string, error) {
	s.upstreamsMu.Lock()
	defer s.upstreamsMu.Unlock()
	now := time.Now()
	if cached, ok := s.upstreams[model]; ok && now.Before(cached.expires) {
		return cached.models, nil
	}
	models, err := s.store.RecentUpstreamModels(ctx, model, now.Add(-recentUpstreamWindow).UnixMilli())
	// An empty history is asked again: the first settled request fills it.
	if err != nil || len(models) == 0 {
		return nil, err
	}
	if s.upstreams == nil || len(s.upstreams) >= maxRecentUpstreamNames {
		s.upstreams = make(map[string]recentUpstreams)
	}
	s.upstreams[model] = recentUpstreams{models: models, expires: now.Add(recentUpstreamTTL)}
	return models, nil
}

// repriceMu makes reading a row and writing its new price one step, so a model
// correction cannot overwrite usage applied in between. It is shared by every
// Service, as a reconfigured one uses the same store.
var repriceMu sync.Mutex

func (s *Service) repriceByUpstream(ctx context.Context, fallback *upstreamFallback, entry store.UsageEntry, usage money.TokenUsage, serviceTier string) error {
	resolution, err := fallback.resolve(entry.UpstreamResponseModel)
	if err != nil {
		return err
	}
	if resolution.Price.IsPerImage() && usage.Images <= 0 {
		usage.Images = fallback.images
	}
	cost, err := costUpstream(resolution, usage, serviceTier)
	if err != nil {
		return err
	}
	return s.store.UpdateUsageDetail(ctx, entry.ID, usage, cost, store.UsagePricing{RuleID: resolution.RuleID, Basis: resolution.Basis})
}

// CorrectUpstreamModel records the model the host names for a settled row and
// reprices the stored usage when the price depends on it.
func (s *Service) CorrectUpstreamModel(ctx context.Context, match HostUsageMatch, model string) error {
	if err := s.store.UpdateUsageUpstreamResponseModel(ctx, match.LedgerID, model); err != nil || match.upstream() == nil {
		return err
	}
	repriceMu.Lock()
	defer repriceMu.Unlock()
	entry, err := s.store.GetUsage(ctx, match.LedgerID)
	if err != nil {
		return err
	}
	return s.repriceByUpstream(ctx, match.upstream(), entry, entry.Usage, metricsServiceTier(entry.Metrics))
}
