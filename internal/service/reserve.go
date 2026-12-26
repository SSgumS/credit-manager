package service

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"log"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/yuluo688/credit-manager/internal/config"
	"github.com/yuluo688/credit-manager/internal/money"
	"github.com/yuluo688/credit-manager/internal/store"
	"github.com/yuluo688/credit-manager/internal/usageparse"
)

var (
	// ErrModelUnpriced reports a model without a pricing rule under the deny policy.
	ErrModelUnpriced = errors.New("no pricing rule for model")
	// ErrInvalidRequest reports a request the caller must fix, such as a missing model.
	ErrInvalidRequest = errors.New("invalid request")
	// ErrRequestTooLarge reports a request whose token estimate exceeds the configured maximum.
	ErrRequestTooLarge = errors.New("request too large")
)

type ReservePlan struct {
	Model          string
	InputEstimate  int64
	OutputEstimate int64
	TokenEstimate  int64
	ImageCount     int64
	Price          money.PricePerMTok
	Tiers          []money.PriceTier
	PricingRuleID  *string
	Amount         money.MicroUSD
	AllowUnpriced  bool
	// rulebook is what admission read; settlement prices from the same rules.
	rulebook *store.Rulebook
	// backendPriced marks a name without its own rule.
	backendPriced bool
}

func (p ReservePlan) priceFor(usage money.TokenUsage, serviceTier string) money.PricePerMTok {
	return money.SelectPrice(p.Price, p.Tiers, usage, serviceTier)
}

func metricsServiceTier(metrics store.UsageMetrics) string {
	if metrics.Tier == nil {
		return ""
	}
	return strings.TrimSpace(*metrics.Tier)
}

func overlayParsedServiceTier(metrics store.UsageMetrics, parsed usageparse.Result) store.UsageMetrics {
	if t := strings.TrimSpace(parsed.ServiceTier); t != "" {
		metrics.Tier = &t
	}
	return metrics
}

func (s *Service) BuildReservePlan(ctx context.Context, model string, body []byte) (ReservePlan, error) {
	meta := readRequestMetadata(body)
	model = strings.TrimSpace(model)
	if model == "" {
		model = meta.model()
	}
	if model == "" {
		return ReservePlan{}, fmt.Errorf("%w: %w: model is required", ErrInvalidRequest, store.ErrInvalidArgument)
	}
	book, err := s.store.CurrentRulebook(ctx)
	if err != nil {
		return ReservePlan{}, err
	}
	plan := ReservePlan{Model: model, rulebook: book}
	rule, found, own, err := book.Winner(model)
	if err != nil {
		return ReservePlan{}, err
	}
	plan.backendPriced = !own
	if found {
		if !rule.Enabled {
			return ReservePlan{}, fmt.Errorf("%w: %s", store.ErrModelDisabled, model)
		}
		plan.Price = rule.Price
		plan.Tiers = rule.Tiers
		id := rule.ID
		plan.PricingRuleID = &id
	} else {
		switch s.cfg.Pricing.UnknownPolicy {
		case config.UnknownPricingDeny:
			return ReservePlan{}, fmt.Errorf("%w %q", ErrModelUnpriced, model)
		case config.UnknownPricingAllow:
			plan.AllowUnpriced = true
		case config.UnknownPricingDefault:
			card := s.PricingPolicy().Default
			if card == nil {
				return ReservePlan{}, errors.New("default pricing missing")
			}
			plan.Price = *card
		}
	}
	if plan.backendPriced {
		plan.ImageCount = 1
		if len(body) > 0 {
			plan.ImageCount = meta.imageCount()
		}
	}
	var inputEst, outputEst int64
	if plan.Price.IsPerImage() {
		images := int64(1)
		if len(body) > 0 {
			images = meta.imageCount()
		}
		plan.ImageCount = images
		plan.TokenEstimate = images
		cost, err := money.Cost(money.TokenUsage{Images: images}, plan.Price)
		if err != nil {
			return ReservePlan{}, err
		}
		plan.Amount = cost
	} else {
		inputEst, outputEst = estimateTokensWithLimit(body, meta.outputLimit(), s.cfg.Limits.DefaultOutputReserve, s.cfg.Limits.MaxTokenEstimate)
		if err := s.cfg.ValidateTokenEstimate(inputEst + outputEst); err != nil {
			if inputEst+outputEst > s.cfg.Limits.MaxTokenEstimate {
				return ReservePlan{}, fmt.Errorf("%w: %v", ErrRequestTooLarge, err)
			}
			return ReservePlan{}, fmt.Errorf("%w: %v", ErrInvalidRequest, err)
		}
		plan.InputEstimate = inputEst
		plan.OutputEstimate = outputEst
		plan.TokenEstimate = inputEst + outputEst
		usage := money.TokenUsage{Input: inputEst, Output: outputEst}
		cost, err := money.CostFor(usage, money.SelectPrice(plan.Price, money.ServiceTiers(plan.Tiers), usage, meta.serviceTier()), plan.Model, "")
		if err != nil {
			return ReservePlan{}, err
		}
		plan.Amount = cost
	}
	if plan.backendPriced {
		if err := s.raiseHoldToRecentBackends(ctx, &plan, meta); err != nil {
			return ReservePlan{}, err
		}
	}
	return plan, nil
}

// raiseHoldToRecentBackends holds what the dearest recent backend of this name
// would cost, so that in-flight alias requests count against the limits.
func (s *Service) raiseHoldToRecentBackends(ctx context.Context, plan *ReservePlan, meta *requestMetadata) error {
	backends, err := s.recentBackendModels(ctx, plan.Model)
	if err != nil {
		return fmt.Errorf("list recent backends: %w", err)
	}
	input, output := plan.InputEstimate, plan.OutputEstimate
	for _, backend := range backends {
		rule, ok, err := plan.rulebook.BackendRule(backend)
		if err != nil {
			return err
		}
		if !ok {
			continue
		}
		var cost money.MicroUSD
		if rule.Price.IsPerImage() {
			cost, err = money.Cost(money.TokenUsage{Images: plan.ImageCount}, rule.Price)
		} else {
			// A per-image fallback card leaves no token estimate.
			if input == 0 && output == 0 {
				input, output = estimateTokensWithLimit(meta.body, meta.outputLimit(), s.cfg.Limits.DefaultOutputReserve, s.cfg.Limits.MaxTokenEstimate)
			}
			usage := money.TokenUsage{Input: input, Output: output}
			cost, err = money.CostFor(usage, money.SelectPrice(rule.Price, money.ServiceTiers(rule.Tiers), usage, meta.serviceTier()), backend, "")
		}
		if err != nil {
			return err
		}
		plan.Amount = max(plan.Amount, cost)
	}
	return nil
}

const (
	recentBackendWindow = 24 * time.Hour
	recentBackendTTL    = 5 * time.Minute
	// maxRecentBackendNames bounds the cache; clients choose the names.
	maxRecentBackendNames = 1024
)

type recentBackends struct {
	models  []string
	expires time.Time
}

func (s *Service) recentBackendModels(ctx context.Context, model string) ([]string, error) {
	s.backendsMu.Lock()
	defer s.backendsMu.Unlock()
	now := time.Now()
	if cached, ok := s.backends[model]; ok && now.Before(cached.expires) {
		return cached.models, nil
	}
	models, err := s.store.RecentBackendModels(ctx, model, now.Add(-recentBackendWindow).UnixMilli())
	if err != nil {
		return nil, err
	}
	// An empty history is asked again: the first settled request fills it.
	if len(models) == 0 {
		return nil, nil
	}
	if s.backends == nil || len(s.backends) >= maxRecentBackendNames {
		s.backends = make(map[string]recentBackends)
	}
	s.backends[model] = recentBackends{models: models, expires: now.Add(recentBackendTTL)}
	return models, nil
}

func (s *Service) resetRecentBackends() {
	s.backendsMu.Lock()
	defer s.backendsMu.Unlock()
	s.backends = nil
}

// PricingPolicy is the configured treatment of names without a rule.
func (s *Service) PricingPolicy() store.UnknownPricingPolicyInput {
	input := store.UnknownPricingPolicyInput{Policy: string(s.cfg.Pricing.UnknownPolicy)}
	if card := s.cfg.Pricing.Default; card != nil {
		input.Default = &money.PricePerMTok{
			Input:         money.MicroUSD(card.Input),
			Output:        money.MicroUSD(card.Output),
			Reasoning:     money.MicroUSD(card.Reasoning),
			Cached:        money.MicroUSD(card.Cached),
			CacheRead:     money.MicroUSD(card.CacheRead),
			CacheCreation: money.MicroUSD(card.CacheCreation),
		}
	}
	return input
}

func (s *Service) Reserve(ctx context.Context, key store.PluginKey, plan ReservePlan, idempotency string) (store.Reservation, error) {
	if _, err := s.cleanupStaleReservations(ctx, false); err != nil {
		return store.Reservation{}, fmt.Errorf("release stale reservations: %w", err)
	}
	if idempotency == "" {
		idempotency = newIdempotency(key.ID, plan.Model, plan.TokenEstimate, plan.Amount)
	}
	return s.store.Reserve(ctx, store.ReserveRequest{
		CallerID:             key.CallerID,
		PluginKeyID:          key.ID,
		IdempotencyKey:       idempotency,
		Model:                plan.Model,
		RequestTokenEstimate: plan.TokenEstimate,
		AmountMicroUSD:       plan.Amount,
		RequestSummary:       reserveSummary(plan),
	})
}

func (s *Service) cleanupStaleReservations(ctx context.Context, force bool) (int64, error) {
	s.cleanupMu.Lock()
	defer s.cleanupMu.Unlock()
	now := time.Now().UTC()
	if !force && !s.lastCleanup.IsZero() && now.Sub(s.lastCleanup) < staleCleanupInterval {
		return 0, nil
	}
	// Request cancellation must not skip recovery. A hold leaked by a failed
	// settle would otherwise keep consuming quota until the long stale timeout.
	ctx, cancel := accountingContext(ctx)
	defer cancel()
	grace := finishedHoldGrace
	if timeout := s.cfg.Stream.StaleReservationTimeout; timeout > 0 && timeout < grace {
		grace = timeout
	}
	abandoned, err := s.store.ReleaseAbandonedFinishedReservations(ctx, now.Add(-grace))
	if err != nil {
		return 0, err
	}
	for _, id := range abandoned {
		// The owning goroutine is gone. Drop the in-memory auth slot too.
		s.CancelAuthCapture(id)
	}
	released, err := s.store.ReleaseStaleReservations(ctx, now.Add(-s.cfg.Stream.StaleReservationTimeout))
	if err != nil {
		return 0, err
	}
	s.lastCleanup = now
	return released + int64(len(abandoned)), nil
}

// ReleaseIfHeld frees a reservation that is still financially held. Already
// settled or released rows are left unchanged and are not logged.
func (s *Service) ReleaseIfHeld(ctx context.Context, reservationID, reason string) {
	if s == nil || strings.TrimSpace(reservationID) == "" {
		return
	}
	ctx, cancel := accountingContext(ctx)
	defer cancel()
	_, err := s.store.Release(ctx, reservationID, reason)
	if err != nil && !errors.Is(err, store.ErrReservationFinalized) && !errors.Is(err, store.ErrReservationNotFound) {
		log.Printf("credit-manager: release reservation %s (%s): %v", reservationID, reason, err)
	}
}

// accountingContext detaches financial closeout from the request context.
// Host cancellation (for example the 300s upstream cap) must not fail the
// settle or release that frees a hold.
func accountingContext(ctx context.Context) (context.Context, context.CancelFunc) {
	if ctx == nil {
		ctx = context.Background()
	}
	return context.WithTimeout(context.WithoutCancel(ctx), accountingTimeout)
}

func (s *Service) TouchReservation(ctx context.Context, reservationID string) error {
	if err := s.store.TouchReservation(ctx, reservationID); err != nil {
		return err
	}
	// The capture holds the backend that prices this reservation, so a live
	// reservation keeps it from expiring.
	s.authMu.Lock()
	defer s.authMu.Unlock()
	if pending := s.authPending[strings.TrimSpace(reservationID)]; pending != nil {
		pending.renewedAt = time.Now()
	}
	return nil
}

func (s *Service) SettleFromUsage(ctx context.Context, reservation store.Reservation, plan ReservePlan, parsed usageparse.Result, format string, metrics store.UsageMetrics) (err error) {
	ctx, cancel := accountingContext(ctx)
	defer cancel()
	defer func() {
		if err != nil {
			log.Printf("credit-manager: settle reservation %s: %v", reservation.ID, err)
		}
	}()
	// Execution completion is a concurrency optimization, not a precondition for
	// accounting. Never leave a financial hold unresolved because this marker hit
	// a transient SQLite error.
	_ = s.FinishExecution(ctx, reservation.ID)
	metrics = overlayParsedServiceTier(metrics, parsed)
	if hostUsage, ok := s.CapturedHostUsage(reservation.ID); ok {
		return s.settleResolvedUsage(ctx, reservation, plan, hostUsage, "host_usage", "host_usage_callback", metrics, true)
	}
	if parsed.Found {
		return s.settleResolvedUsage(ctx, reservation, plan, parsed.Usage, parsed.Source, fmt.Sprintf("format=%s source=%s", format, parsed.Source), metrics, false)
	}
	switch s.cfg.Settlement.MissingUsage {
	case config.MissingUsageRelease:
		s.CancelAuthCapture(reservation.ID)
		_, err = s.store.Release(ctx, reservation.ID, "missing_usage")
		return err
	default:
		perImage, err := s.settlesPerImage(plan, reservation.ID)
		if err != nil {
			return err
		}
		if perImage {
			return s.settleResolvedUsage(ctx, reservation, plan, money.TokenUsage{Images: plan.ImageCount}, "per_image", "missing_usage_settle_per_image", metrics, false)
		}
		return s.settleMissingUsage(ctx, reservation, plan, metrics)
	}
}

// settlementPrice resolves the rule of a settlement from the rules admission
// read and the backend known now.
func (s *Service) settlementPrice(plan ReservePlan, backend string) (store.Resolution, error) {
	// Plans built without a rulebook carry their price themselves.
	if plan.rulebook == nil {
		return store.Resolution{RuleID: plan.PricingRuleID, PricedModel: plan.Model, Price: plan.Price, Tiers: plan.Tiers}, nil
	}
	return plan.rulebook.Resolve(time.Now().UnixMilli(), plan.Model, backend, s.PricingPolicy())
}

func (s *Service) settlesPerImage(plan ReservePlan, reservationID string) (bool, error) {
	s.authMu.Lock()
	backend := ""
	if pending := s.authPending[reservationID]; pending != nil {
		backend = pending.upstreamResponseModel
	}
	s.authMu.Unlock()
	resolution, err := s.settlementPrice(plan, backend)
	return resolution.Price.IsPerImage(), err
}

// priceSettlement fills the cost, rule and basis once the backend is known. It
// does not touch the database and may run under the capture lock.
func (s *Service) priceSettlement(settlement *store.Settlement, plan ReservePlan) error {
	resolution, err := s.settlementPrice(plan, settlement.UpstreamResponseModel)
	if err != nil {
		return err
	}
	settlement.PricingRuleID, settlement.PricingBasis = resolution.RuleID, resolution.Basis
	// Missing usage is billed later, when the host reports it.
	if settlement.Source == "reserved_fallback" {
		return nil
	}
	if resolution.Price.IsPerImage() && settlement.Usage.Images <= 0 {
		settlement.Usage.Images = plan.ImageCount
	}
	settlement.CostMicroUSD, err = resolution.Cost(settlement.Usage, metricsServiceTier(settlement.Metrics))
	return err
}

func (s *Service) settleResolvedUsage(ctx context.Context, reservation store.Reservation, plan ReservePlan, usage money.TokenUsage, source, summary string, metrics store.UsageMetrics, usedHostUsage bool) error {
	return s.settleWithAuth(ctx, resolvedUsageSettlement(reservation, plan, usage, source, summary, metrics), &plan, usedHostUsage)
}

func resolvedUsageSettlement(reservation store.Reservation, plan ReservePlan, usage money.TokenUsage, source, summary string, metrics store.UsageMetrics) store.Settlement {
	if reason := strings.TrimSpace(metrics.FailureReason); reason != "" {
		if strings.TrimSpace(summary) == "" {
			summary = reason
		} else {
			summary = strings.TrimSpace(summary) + "; " + reason
		}
	}
	metrics.TokensPerSecond = tokensPerSecond(usage.Output, metrics.GenerationDuration)
	return store.Settlement{
		ReservationID:         reservation.ID,
		Model:                 plan.Model,
		Usage:                 usage,
		EstimatedCostMicroUSD: reservation.HeldMicroUSD,
		Source:                source,
		Metrics:               metrics,
		SettlementSummary:     summary,
	}
}

// settleMissingUsage finalizes the quota hold immediately so accounting delays
// never consume request concurrency. The host callback can still reprice the
// fallback ledger row after the response has returned.
func (s *Service) settleMissingUsage(ctx context.Context, reservation store.Reservation, plan ReservePlan, metrics store.UsageMetrics) error {
	ledgerID := store.NewID()
	summary := "missing_usage_pending_host"
	if reason := strings.TrimSpace(metrics.FailureReason); reason != "" {
		summary = reason
	}
	settlement := store.Settlement{
		LedgerID:              ledgerID,
		ReservationID:         reservation.ID,
		Model:                 plan.Model,
		Usage:                 money.TokenUsage{},
		CostMicroUSD:          0,
		EstimatedCostMicroUSD: reservation.HeldMicroUSD,
		Source:                "reserved_fallback",
		Metrics:               metrics,
		SettlementSummary:     summary,
	}

	s.authMu.Lock()
	defer s.authMu.Unlock()
	s.ensureAuthPendingLocked()
	s.pruneAuthPendingLocked(time.Now())
	pending := s.authPending[reservation.ID]
	if pending != nil {
		if pending.hasUsage {
			settlement = resolvedUsageSettlement(reservation, plan, pending.usage, "host_usage", "host_usage_callback", metrics)
			settlement.LedgerID = ledgerID
		}
		if settlement.ExecutorType == "" {
			settlement.ExecutorType = pending.executorType
		}
		if settlement.UpstreamResponseModel == "" {
			settlement.UpstreamResponseModel = pending.upstreamResponseModel
		}
		if pending.hasAuth {
			settlement.Auth = pending.auth
		}
		if err := s.priceSettlement(&settlement, plan); err != nil {
			return err
		}
		previousLedgerID := pending.ledgerID
		// Keep usage.handle from seeing this ID until the ledger row exists.
		pending.ledgerID = ledgerID
		_, err := s.store.Settle(ctx, settlement)
		if err != nil {
			pending.ledgerID = previousLedgerID
			return err
		}
		if pending.hasUsage && pending.hasAuth {
			s.retireCaptureLocked(reservation.ID)
		}
	} else {
		if err := s.priceSettlement(&settlement, plan); err != nil {
			return err
		}
		if _, err := s.store.Settle(ctx, settlement); err != nil {
			return err
		}
	}
	return nil
}

func (s *Service) ApplyHostUsage(ctx context.Context, ledgerID string, usage money.TokenUsage) error {
	return s.applyHostUsage(ctx, ledgerID, usage, "", false)
}

func (s *Service) ApplyHostUsageRecord(ctx context.Context, ledgerID string, usage money.TokenUsage, hostServiceTier string) error {
	hostServiceTier = strings.TrimSpace(hostServiceTier)
	if hostServiceTier != "" {
		if err := s.store.UpdateUsageTier(ctx, ledgerID, hostServiceTier); err != nil {
			return err
		}
	}
	return s.applyHostUsage(ctx, ledgerID, usage, hostServiceTier, true)
}

func (s *Service) applyHostUsage(ctx context.Context, ledgerID string, usage money.TokenUsage, hostServiceTier string, fromHost bool) error {
	if !usageFound(usage) {
		return nil
	}
	repriceMu.Lock()
	defer repriceMu.Unlock()
	entry, err := s.store.GetUsage(ctx, ledgerID)
	if err != nil {
		return err
	}
	serviceTier := metricsServiceTier(entry.Metrics)
	if fromHost {
		if hostServiceTier != "" {
			serviceTier = hostServiceTier
		} else if entry.Source == "reserved_fallback" {
			serviceTier = ""
			_ = s.store.UpdateUsageTier(ctx, ledgerID, "default")
		}
	}
	return s.repriceUsage(ctx, entry, usage, serviceTier)
}

// repriceMu makes reading a row and writing its repriced tokens one step, so a
// model correction cannot overwrite usage applied in between. It is shared by
// every Service, as a reconfigured one uses the same store.
var repriceMu sync.Mutex

// repriceUsage bills a settled row with the rulebook of its reservation time.
func (s *Service) repriceUsage(ctx context.Context, entry store.UsageEntry, usage money.TokenUsage, serviceTier string) error {
	reservation, err := s.store.GetReservation(ctx, entry.ReservationID)
	if err != nil {
		return err
	}
	book, err := s.store.PricingHistory(ctx)
	if err != nil {
		return err
	}
	reservedAt := reservation.CreatedAt.UnixMilli()
	resolution, err := book.Resolve(reservedAt, entry.Model, entry.UpstreamResponseModel, s.PricingPolicy())
	if err != nil {
		return err
	}
	if resolution.Status == store.ResolutionRuleLost {
		return s.store.UpdateUsageDetail(ctx, entry.ID, usage, entry.CostMicroUSD)
	}
	legacy := book.BeforeInstall(reservedAt)
	var applied []store.UsagePricing
	if !legacy {
		applied = append(applied, store.UsagePricing{RuleID: resolution.RuleID, Basis: resolution.Basis})
	}
	if resolution.Price.IsPerImage() && usage.Images <= 0 {
		// Hosts report no image count, so an unchanged price keeps its amount.
		sameRule := entry.PricingRuleID == nil || (resolution.RuleID != nil && *entry.PricingRuleID == *resolution.RuleID)
		unchanged := entry.PricingBasis != nil && *entry.PricingBasis == resolution.Basis && sameRule && entry.CostMicroUSD > 0
		if legacy || unchanged {
			return s.store.UpdateUsageDetail(ctx, entry.ID, usage, entry.CostMicroUSD, applied...)
		}
		usage.Images = reservedImages(reservation.RequestSummary)
	}
	cost, err := resolution.Cost(usage, serviceTier)
	if err != nil {
		return err
	}
	return s.store.UpdateUsageDetail(ctx, entry.ID, usage, cost, applied...)
}

// CorrectUpstreamModel records the backend the host names for a settled row and
// reprices the stored tokens when the price depends on it.
func (s *Service) CorrectUpstreamModel(ctx context.Context, ledgerID, model string) error {
	if err := s.store.UpdateUsageUpstreamResponseModel(ctx, ledgerID, model); err != nil {
		return err
	}
	repriceMu.Lock()
	defer repriceMu.Unlock()
	entry, err := s.store.GetUsage(ctx, ledgerID)
	if err != nil {
		return err
	}
	// Rows without a basis were not priced by this order.
	if entry.PricingBasis == nil || *entry.PricingBasis == store.BasisRequested {
		return nil
	}
	return s.repriceUsage(ctx, entry, entry.Usage, metricsServiceTier(entry.Metrics))
}

const summaryImagesField = " images="

func reservedImages(summary string) int64 {
	if at := strings.LastIndex(summary, summaryImagesField); at >= 0 {
		if images, err := strconv.ParseInt(summary[at+len(summaryImagesField):], 10, 64); err == nil && images > 0 {
			return images
		}
	}
	return 1
}

// settleTestHooks lets tests interleave host usage with the settlement
// handoff at its two race windows. It is nil in production.
type settleTestHooks struct {
	beforePrepare func(reservationID string)
	beforeCommit  func(reservationID string)
}

var settleHooks settleTestHooks

// settleWithAuth commits a settlement while handing the pending capture over
// atomically. The capture is marked settling under the capture lock before the
// ledger write and the ledger ID is published only after the row commits, so a
// usage record arriving in between is held in the capture and applied to the
// committed row here; it is never reported against a row that does not exist
// yet, and never dropped when the capture is retired. A failed write rolls the
// marker back. The lock is never held across the database write.
// usedHostUsage tells whether settlement.Usage already came from the capture.
func (s *Service) settleWithAuth(ctx context.Context, settlement store.Settlement, plan *ReservePlan, usedHostUsage bool) error {
	if strings.TrimSpace(settlement.LedgerID) == "" {
		settlement.LedgerID = store.NewID()
	}
	if hook := settleHooks.beforePrepare; hook != nil {
		hook(settlement.ReservationID)
	}
	s.prepareSettlement(&settlement)
	// A zero-cost attempt has no plan and nothing to price.
	if plan != nil {
		if err := s.priceSettlement(&settlement, *plan); err != nil {
			s.completeSettlement(settlement, false, usedHostUsage)
			return err
		}
	}
	if hook := settleHooks.beforeCommit; hook != nil {
		hook(settlement.ReservationID)
	}
	_, err := s.store.Settle(ctx, settlement)
	correction := s.completeSettlement(settlement, err == nil, usedHostUsage)
	if err != nil {
		return err
	}
	s.applySettlementCorrection(ctx, settlement.LedgerID, correction)
	return nil
}

// settlementCorrection is what the capture learned after the settlement
// snapshot was taken and the committed row still lacks.
type settlementCorrection struct {
	usage         money.TokenUsage
	tier          string
	applyUsage    bool
	auth          store.AuthIdentity
	applyAuth     bool
	executorType  string
	applyExecutor bool
	model         string
	applyModel    bool
}

func (s *Service) prepareSettlement(settlement *store.Settlement) {
	s.authMu.Lock()
	defer s.authMu.Unlock()
	s.ensureAuthPendingLocked()
	s.pruneAuthPendingLocked(time.Now())
	pending := s.authPending[settlement.ReservationID]
	if pending == nil {
		return
	}
	if strings.TrimSpace(settlement.ExecutorType) == "" {
		settlement.ExecutorType = pending.executorType
	}
	if strings.TrimSpace(settlement.UpstreamResponseModel) == "" {
		settlement.UpstreamResponseModel = pending.upstreamResponseModel
	}
	if pending.hasAuth {
		settlement.Auth = pending.auth
	}
	pending.settling = true
}

func (s *Service) completeSettlement(settlement store.Settlement, committed, usedHostUsage bool) settlementCorrection {
	s.authMu.Lock()
	defer s.authMu.Unlock()
	pending := s.authPending[settlement.ReservationID]
	if pending == nil {
		return settlementCorrection{}
	}
	pending.settling = false
	if !committed {
		return settlementCorrection{}
	}
	var correction settlementCorrection
	if pending.hasUsage && !usedHostUsage {
		correction.usage, correction.tier, correction.applyUsage = pending.usage, pending.usageTier, true
	}
	if pending.hasAuth && pending.auth != settlement.Auth {
		correction.auth, correction.applyAuth = pending.auth, true
	}
	if pending.executorType != "" && pending.executorType != settlement.ExecutorType {
		correction.executorType, correction.applyExecutor = pending.executorType, true
	}
	if pending.upstreamModelFromHostUsage && pending.upstreamResponseModel != settlement.UpstreamResponseModel {
		correction.model, correction.applyModel = pending.upstreamResponseModel, true
	}
	if pending.hasAuth && pending.hasUsage {
		s.retireCaptureLocked(settlement.ReservationID)
	} else {
		pending.ledgerID = settlement.LedgerID
	}
	return correction
}

func (s *Service) applySettlementCorrection(ctx context.Context, ledgerID string, correction settlementCorrection) {
	if correction.applyModel {
		if err := s.CorrectUpstreamModel(ctx, ledgerID, correction.model); err != nil {
			log.Printf("credit-manager: correct upstream model of %s: %v", ledgerID, err)
		}
	}
	if correction.applyAuth {
		if err := s.store.UpdateUsageAuth(ctx, ledgerID, correction.auth); err != nil {
			log.Printf("credit-manager: correct auth of %s: %v", ledgerID, err)
		}
	}
	if correction.applyExecutor {
		if err := s.store.UpdateUsageExecutor(ctx, ledgerID, correction.executorType); err != nil {
			log.Printf("credit-manager: correct executor of %s: %v", ledgerID, err)
		}
	}
	if correction.applyUsage {
		if err := s.ApplyHostUsageRecord(ctx, ledgerID, correction.usage, correction.tier); err != nil {
			log.Printf("credit-manager: correct usage of %s: %v", ledgerID, err)
		}
	}
}

func tokensPerSecond(output int64, generationDuration *time.Duration) *float64 {
	if output <= 0 || generationDuration == nil || *generationDuration <= 0 {
		return nil
	}
	value := float64(output) / generationDuration.Seconds()
	return &value
}

func (s *Service) Release(ctx context.Context, reservationID, reason string) (err error) {
	ctx, cancel := accountingContext(ctx)
	defer cancel()
	defer func() {
		if err != nil {
			log.Printf("credit-manager: release reservation %s (%s): %v", reservationID, reason, err)
		}
	}()
	s.CancelAuthCapture(reservationID)
	_, err = s.store.Release(ctx, reservationID, reason)
	return err
}

func reserveSummary(plan ReservePlan) string {
	if plan.Price.IsPerImage() {
		return fmt.Sprintf("model=%s images=%d", plan.Model, plan.ImageCount)
	}
	summary := fmt.Sprintf("model=%s in=%d out=%d", plan.Model, plan.InputEstimate, plan.OutputEstimate)
	// A backend may turn out to be priced per image.
	if plan.backendPriced {
		summary += fmt.Sprintf("%s%d", summaryImagesField, plan.ImageCount)
	}
	return summary
}

func newIdempotency(keyID, model string, tokens int64, amount money.MicroUSD) string {
	sum := sha256.Sum256([]byte(fmt.Sprintf("%s|%s|%d|%d|%d", keyID, model, tokens, amount, time.Now().UnixNano())))
	return hex.EncodeToString(sum[:16])
}
