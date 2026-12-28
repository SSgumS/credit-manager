package service

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"log"
	"strings"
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
	// upstream is set when the name has no rule of its own, so the serving model
	// decides the price.
	upstream *upstreamFallback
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
	plan, err := s.planByRequestedName(ctx, model, body, meta)
	if err != nil {
		return ReservePlan{}, err
	}
	return s.withUpstreamFallback(ctx, plan, body, meta)
}

func (s *Service) planByRequestedName(ctx context.Context, model string, body []byte, meta *requestMetadata) (ReservePlan, error) {
	plan := ReservePlan{Model: model}
	rule, err := s.store.ResolvePricingRule(ctx, model)
	switch {
	case err == nil:
		if !rule.Enabled {
			return ReservePlan{}, fmt.Errorf("%w: %s", store.ErrModelDisabled, model)
		}
		plan.Price = rule.Price
		plan.Tiers = rule.Tiers
		id := rule.ID
		plan.PricingRuleID = &id
	case errors.Is(err, store.ErrPricingRuleNotFound):
		switch s.cfg.Pricing.UnknownPolicy {
		case config.UnknownPricingDeny:
			return ReservePlan{}, fmt.Errorf("%w %q", ErrModelUnpriced, model)
		case config.UnknownPricingAllow:
			plan.AllowUnpriced = true
		case config.UnknownPricingDefault:
			if s.cfg.Pricing.Default == nil {
				return ReservePlan{}, errors.New("default pricing missing")
			}
			plan.Price = defaultPriceCard(s.cfg.Pricing.Default)
		}
	default:
		return ReservePlan{}, err
	}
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
		return plan, nil
	}
	inputEst, outputEst := estimateTokensWithLimit(body, meta.outputLimit(), s.cfg.Limits.DefaultOutputReserve, s.cfg.Limits.MaxTokenEstimate)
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
	return plan, nil
}

func defaultPriceCard(card *config.PerMTokPricing) money.PricePerMTok {
	return money.PricePerMTok{
		Input: money.MicroUSD(card.Input), Output: money.MicroUSD(card.Output),
		Reasoning: money.MicroUSD(card.Reasoning), Cached: money.MicroUSD(card.Cached),
		CacheRead: money.MicroUSD(card.CacheRead), CacheCreation: money.MicroUSD(card.CacheCreation),
	}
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
	// A live reservation keeps its capture, and with it late usage, attached.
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
	if hostUsage, ok := s.closeAttempts(reservation.ID, requestDidFail(metrics), true); ok {
		return s.settleResolvedUsage(ctx, reservation, plan, hostUsage, "host_usage", "host_usage_callback", metrics)
	}
	if parsed.Found {
		return s.settleResolvedUsage(ctx, reservation, plan, parsed.Usage, parsed.Source, fmt.Sprintf("format=%s source=%s", format, parsed.Source), metrics)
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
			return s.settleResolvedUsage(ctx, reservation, plan, money.TokenUsage{Images: plan.ImageCount}, "per_image", "missing_usage_settle_per_image", metrics)
		}
		return s.settleMissingUsage(ctx, reservation, plan, metrics)
	}
}

// requestDidFail reports whether the client got no complete response.
func requestDidFail(metrics store.UsageMetrics) bool {
	return metrics.Result != nil && *metrics.Result != "success"
}

func (s *Service) settlesPerImage(plan ReservePlan, reservationID string) (bool, error) {
	if plan.upstream == nil {
		return plan.Price.IsPerImage(), nil
	}
	s.authMu.Lock()
	model := ""
	if pending := s.authPending[reservationID]; pending != nil {
		model = pending.upstreamResponseModel
	}
	s.authMu.Unlock()
	resolution, err := plan.upstream.resolve(model)
	return resolution.Price.IsPerImage(), err
}

func (s *Service) settleResolvedUsage(ctx context.Context, reservation store.Reservation, plan ReservePlan, usage money.TokenUsage, source, summary string, metrics store.UsageMetrics) error {
	settlement, err := s.resolvedUsageSettlement(reservation, plan, usage, source, summary, metrics)
	if err != nil {
		return err
	}
	return s.settleWithAuth(ctx, settlement, plan)
}

func (s *Service) resolvedUsageSettlement(reservation store.Reservation, plan ReservePlan, usage money.TokenUsage, source, summary string, metrics store.UsageMetrics) (store.Settlement, error) {
	if plan.Price.IsPerImage() && usage.Images <= 0 {
		usage.Images = plan.ImageCount
	}
	cost, err := money.CostFor(usage, plan.priceFor(usage, metricsServiceTier(metrics)), plan.Model, "")
	if err != nil {
		return store.Settlement{}, err
	}
	if plan.AllowUnpriced {
		cost = 0
	}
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
		PricingRuleID:         plan.PricingRuleID,
		PricingBasis:          store.BasisRequested,
		Usage:                 usage,
		CostMicroUSD:          cost,
		EstimatedCostMicroUSD: reservation.HeldMicroUSD,
		Source:                source,
		Metrics:               metrics,
		SettlementSummary:     summary,
	}, nil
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
		PricingRuleID:         plan.PricingRuleID,
		PricingBasis:          store.BasisRequested,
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
			resolved, err := s.resolvedUsageSettlement(reservation, plan, pending.usage, "host_usage", "host_usage_callback", metrics)
			if err != nil {
				return err
			}
			settlement = resolved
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
		if plan.upstream != nil {
			if err := plan.upstream.price(&settlement); err != nil {
				return err
			}
		}
		previousLedgerID := pending.ledgerID
		// Keep usage.handle from seeing this ID until the ledger row exists.
		pending.ledgerID = ledgerID
		pending.plan = &plan
		_, err := s.store.Settle(ctx, settlement)
		if err != nil {
			pending.ledgerID = previousLedgerID
			return err
		}
		if pending.complete() {
			s.retireCaptureLocked(reservation.ID)
		}
	} else {
		if plan.upstream != nil {
			if err := plan.upstream.price(&settlement); err != nil {
				return err
			}
		}
		if _, err := s.store.Settle(ctx, settlement); err != nil {
			return err
		}
	}
	return nil
}

func (s *Service) ApplyHostUsage(ctx context.Context, ledgerID string, usage money.TokenUsage) error {
	return s.applyHostUsage(ctx, HostUsageMatch{LedgerID: ledgerID}, usage, "", false)
}

// ApplyHostUsageRecord bills the usage of a matched host record on its settled row.
func (s *Service) ApplyHostUsageRecord(ctx context.Context, match HostUsageMatch, usage money.TokenUsage, hostServiceTier string) error {
	hostServiceTier = strings.TrimSpace(hostServiceTier)
	if hostServiceTier != "" {
		if err := s.store.UpdateUsageTier(ctx, match.LedgerID, hostServiceTier); err != nil {
			return err
		}
	}
	return s.applyHostUsage(ctx, match, usage, hostServiceTier, true)
}

func (s *Service) applyHostUsage(ctx context.Context, match HostUsageMatch, usage money.TokenUsage, hostServiceTier string, fromHost bool) error {
	if !usageFound(usage) {
		return nil
	}
	upstream := match.upstream()
	if upstream != nil {
		repriceMu.Lock()
		defer repriceMu.Unlock()
	}
	ledgerID := match.LedgerID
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
	if upstream != nil {
		return s.repriceByUpstream(ctx, upstream, entry, usage, serviceTier)
	}
	price, err := s.priceForUsage(ctx, match.plan, entry, usage, serviceTier)
	if err != nil {
		return err
	}
	if price.IsPerImage() && usage.Images <= 0 {
		return s.store.UpdateUsageDetail(ctx, ledgerID, usage, entry.CostMicroUSD)
	}
	cost, err := money.CostFor(usage, price, entry.Model, entry.Auth.Provider)
	if err != nil {
		return err
	}
	if price == (money.PricePerMTok{}) && entry.PricingRuleID == nil {
		cost = 0
	}
	return s.store.UpdateUsageDetail(ctx, ledgerID, usage, cost)
}

// priceForUsage uses the price read at admission, so a rule edited or deleted
// meanwhile does not change the bill. Only a row given without its plan is
// priced by the current rules.
func (s *Service) priceForUsage(ctx context.Context, plan *ReservePlan, entry store.UsageEntry, usage money.TokenUsage, serviceTier string) (money.PricePerMTok, error) {
	if plan != nil {
		return plan.priceFor(usage, serviceTier), nil
	}
	base := money.PricePerMTok{}
	var tiers []money.PriceTier
	found := false
	if entry.PricingRuleID != nil {
		if rule, err := s.store.GetPricingRule(ctx, *entry.PricingRuleID); err == nil {
			base, tiers, found = rule.Price, rule.Tiers, true
		} else if !errors.Is(err, store.ErrPricingRuleNotFound) {
			return money.PricePerMTok{}, err
		}
	}
	if !found {
		rule, err := s.store.ResolvePricingRule(ctx, entry.Model)
		switch {
		case err == nil:
			base, tiers = rule.Price, rule.Tiers
		case errors.Is(err, store.ErrPricingRuleNotFound):
			if s.cfg.Pricing.UnknownPolicy == config.UnknownPricingDefault && s.cfg.Pricing.Default != nil {
				base = defaultPriceCard(s.cfg.Pricing.Default)
			}
		default:
			return money.PricePerMTok{}, err
		}
	}
	return money.SelectPrice(base, tiers, usage, serviceTier), nil
}

// settleTestHooks lets tests interleave host usage with the settlement
// handoff at its race windows. It is nil in production.
type settleTestHooks struct {
	beforePrepare    func(reservationID string)
	beforeCommit     func(reservationID string)
	beforeCorrection func(reservationID string)
}

var settleHooks settleTestHooks

// settleWithAuth commits a settlement while handing the pending capture over
// atomically. The capture is marked settling under the capture lock before the
// ledger write and the ledger ID is published only after the row commits, so a
// usage record arriving in between is held in the capture and applied to the
// committed row here; it is never reported against a row that does not exist
// yet, and never dropped when the capture is retired. A failed write rolls the
// marker back. The lock is never held across the database write.
func (s *Service) settleWithAuth(ctx context.Context, settlement store.Settlement, plan ReservePlan) error {
	if strings.TrimSpace(settlement.LedgerID) == "" {
		settlement.LedgerID = store.NewID()
	}
	if hook := settleHooks.beforePrepare; hook != nil {
		hook(settlement.ReservationID)
	}
	s.prepareSettlement(&settlement, plan)
	if plan.upstream != nil {
		if err := plan.upstream.price(&settlement); err != nil {
			s.completeSettlement(&settlement, false)
			return err
		}
	}
	if hook := settleHooks.beforeCommit; hook != nil {
		hook(settlement.ReservationID)
	}
	_, err := s.store.Settle(ctx, settlement)
	// A record that arrives while a correction is written waits for the next
	// round, so an older correction never overwrites it.
	for {
		correction := s.completeSettlement(&settlement, err == nil)
		if correction == (settlementCorrection{}) {
			return err
		}
		if hook := settleHooks.beforeCorrection; hook != nil {
			hook(settlement.ReservationID)
		}
		s.applySettlementCorrection(ctx, HostUsageMatch{LedgerID: settlement.LedgerID, plan: &plan}, correction)
	}
}

// settlementCorrection is what the capture knows and the committed row still
// lacks.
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

func (s *Service) prepareSettlement(settlement *store.Settlement, plan ReservePlan) {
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
	pending.plan = &plan
	pending.settling = true
}

// completeSettlement returns what the committed row still lacks and notes it in
// settlement. When nothing is missing, it publishes the ledger ID or retires the
// capture.
func (s *Service) completeSettlement(settlement *store.Settlement, committed bool) settlementCorrection {
	s.authMu.Lock()
	defer s.authMu.Unlock()
	pending := s.authPending[settlement.ReservationID]
	if pending == nil {
		return settlementCorrection{}
	}
	if !committed {
		pending.settling = false
		return settlementCorrection{}
	}
	var correction settlementCorrection
	if pending.hasUsage && !pending.usageSettled {
		correction.usage, correction.tier, correction.applyUsage = pending.usage, pending.usageTier, true
		pending.usageSettled = true
	}
	if pending.hasAuth && pending.auth != settlement.Auth {
		correction.auth, correction.applyAuth = pending.auth, true
		settlement.Auth = pending.auth
	}
	if pending.executorType != "" && pending.executorType != settlement.ExecutorType {
		correction.executorType, correction.applyExecutor = pending.executorType, true
		settlement.ExecutorType = pending.executorType
	}
	if pending.upstreamModelFromHostUsage && pending.upstreamResponseModel != settlement.UpstreamResponseModel {
		correction.model, correction.applyModel = pending.upstreamResponseModel, true
		settlement.UpstreamResponseModel = pending.upstreamResponseModel
	}
	if correction != (settlementCorrection{}) {
		return correction
	}
	pending.settling = false
	if pending.complete() {
		s.retireCaptureLocked(settlement.ReservationID)
	} else {
		pending.ledgerID = settlement.LedgerID
	}
	return correction
}

func (s *Service) applySettlementCorrection(ctx context.Context, match HostUsageMatch, correction settlementCorrection) {
	ledgerID := match.LedgerID
	if correction.applyModel {
		if err := s.CorrectUpstreamModel(ctx, match, correction.model); err != nil {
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
		if err := s.ApplyHostUsageRecord(ctx, match, correction.usage, correction.tier); err != nil {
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
	return fmt.Sprintf("model=%s in=%d out=%d", plan.Model, plan.InputEstimate, plan.OutputEstimate)
}

func newIdempotency(keyID, model string, tokens int64, amount money.MicroUSD) string {
	sum := sha256.Sum256([]byte(fmt.Sprintf("%s|%s|%d|%d|%d", keyID, model, tokens, amount, time.Now().UnixNano())))
	return hex.EncodeToString(sum[:16])
}
