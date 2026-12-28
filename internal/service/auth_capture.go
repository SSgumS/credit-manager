package service

import (
	"context"
	"strings"
	"sync"
	"time"

	"github.com/yuluo688/credit-manager/internal/money"
	"github.com/yuluo688/credit-manager/internal/store"
)

const (
	authPendingTTL = 15 * time.Minute
	// maxCaptureSelections bounds the scheduler selections one reservation can
	// own; a retried request re-picks once per attempt.
	maxCaptureSelections = 64
	maxCaptureUsageIDs   = 64
	// maxUsageTombstones bounds each tombstone set. Entries live for
	// authPendingTTL; on overflow the entries closest to expiry are dropped.
	maxUsageTombstones = 4096
)

// usageTombstones remembers identifiers of captures that were consumed,
// cancelled, released or expired. A usage record that names one of them is a
// replay or a late duplicate and must never be attached to another reservation,
// even one that shares its principal and trace.
type usageTombstones struct {
	selections map[string]time.Time
	requests   map[string]time.Time
	traces     map[string]time.Time
	lastPrune  time.Time
}

func newUsageTombstones() *usageTombstones {
	return &usageTombstones{
		selections: make(map[string]time.Time),
		requests:   make(map[string]time.Time),
		traces:     make(map[string]time.Time),
	}
}

func traceTombstoneKey(principal, traceID string) string {
	return principal + "\x00" + traceID
}

func (t *usageTombstones) has(set map[string]time.Time, key string, now time.Time) bool {
	expires, ok := set[key]
	return ok && now.Before(expires)
}

func (t *usageTombstones) add(set map[string]time.Time, key string, now time.Time) {
	if key == "" {
		return
	}
	if len(set) >= maxUsageTombstones {
		if _, exists := set[key]; !exists {
			t.prune(now, true)
		}
		for len(set) >= maxUsageTombstones {
			var oldestKey string
			var oldest time.Time
			for candidate, expires := range set {
				if oldestKey == "" || expires.Before(oldest) {
					oldestKey, oldest = candidate, expires
				}
			}
			delete(set, oldestKey)
		}
	}
	set[key] = now.Add(authPendingTTL)
}

func (t *usageTombstones) prune(now time.Time, force bool) {
	if !force && now.Sub(t.lastPrune) < time.Second {
		return
	}
	t.lastPrune = now
	for _, set := range []map[string]time.Time{t.selections, t.requests, t.traces} {
		for key, expires := range set {
			if !now.Before(expires) {
				delete(set, key)
			}
		}
	}
}

// retireCaptureLocked removes a capture and tombstones everything that tied
// usage records to it.
func (s *Service) retireCaptureLocked(reservationID string) {
	pending := s.authPending[reservationID]
	if pending == nil {
		delete(s.authPending, reservationID)
		return
	}
	s.ensureAuthPendingLocked()
	now := time.Now()
	for selection := range pending.selectionIDs {
		s.tombstones.add(s.tombstones.selections, selection, now)
	}
	for request := range pending.usageRequestIDs {
		s.tombstones.add(s.tombstones.requests, request, now)
	}
	delete(s.authPending, reservationID)
	if pending.principal != "" && pending.traceID != "" {
		s.tombstones.add(s.tombstones.traces, traceTombstoneKey(pending.principal, pending.traceID), now)
		// The retired request can no longer claim its attempts, so a request that
		// overlapped it gives up the shared time.
		until := pending.attemptsUntil
		if until.IsZero() {
			until = now
		}
		for _, other := range s.authPending {
			if other != nil && other.principal == pending.principal && other.traceID == pending.traceID && until.After(other.attemptsFrom) {
				other.attemptsFrom = until
			}
		}
	}
}

// isPluginExecutorType reports whether a usage record was published for this
// plugin's own executor dispatch (CPA labels it "plugin:<id>").
func isPluginExecutorType(executorType string) bool {
	executorType = strings.TrimSpace(executorType)
	return strings.EqualFold(executorType, PluginID) || strings.EqualFold(executorType, "plugin:"+PluginID)
}

// requestOutcome decides whether failed attempts count: they do not describe a
// request that a later attempt served.
type requestOutcome int

const (
	requestRunning requestOutcome = iota
	requestSucceeded
	requestFailed
)

type pendingAuthCapture struct {
	reservationID string
	outcome       requestOutcome
	// failedAttempt is the last failed attempt, one with tokens preferred. It is
	// kept aside until the outcome is known.
	failedAttempt *HostUsageObservation
	// principal is the verified cmk:<kid> identity of the reservation's key.
	// Host usage records report it as their API key.
	principal string
	// traceID is the host inbound-request trace ID seen when the reservation
	// was made. It is the only correlation left when a record has no selection.
	traceID string
	// selectionIDs are scheduler selections made for this reservation's nested
	// host call, bound from the trusted reservation header.
	selectionIDs    map[string]struct{}
	usageRequestIDs map[string]struct{}
	models          []string
	startedAt       time.Time
	// Attempts of this request begin between attemptsFrom and attemptsUntil,
	// which is zero while the request runs.
	attemptsFrom, attemptsUntil time.Time
	// renewedAt is the last heartbeat; only expiry reads it.
	renewedAt time.Time
	active    bool
	ledgerID  string
	// plan holds the price read at admission; late usage is billed with it.
	// Set by the settlement, before ledgerID is published.
	plan    *ReservePlan
	auth    store.AuthIdentity
	hasAuth bool
	// routingMode is the strategy that owns this request's auth selection for
	// its whole lifetime, so retries never mix CM and CPA-native binding.
	routingMode string
	// routingPinned records that routingMode and the affinity fields were
	// snapshotted together at first pick.
	routingPinned     bool
	routingAffinity   bool
	routingTTLSeconds int64
	// nativeCandidates lists the possibly selected auth identities of a native
	// request. CPA selects without a callback, so warmup treats them as active.
	nativeCandidates map[string]struct{}
	usage            money.TokenUsage
	hasUsage         bool
	usageTier        string
	// usageFailed marks usage of a failed attempt; any later usage replaces it.
	usageFailed bool
	// usageSettled is true once a settlement or correction took the usage.
	usageSettled bool
	// settling is true while a settlement is between its capture snapshot and its
	// ledger commit; the ledger ID is not valid yet.
	settling bool
	// schedulerRejected records that this plugin's own scheduler refused the
	// latest pick for the reservation because of auth concurrency.
	schedulerRejected          bool
	executorType               string
	upstreamResponseModel      string
	upstreamModelFromHostUsage bool
}

// TrackAuthCapture registers a reservation that will later receive a selected
// auth identity. Without a verified principal it can never be matched to a host
// usage record; use TrackBoundAuthCapture for that.
func (s *Service) TrackAuthCapture(reservationID string, models ...string) {
	s.TrackBoundAuthCapture(reservationID, "", "", models...)
}

// TrackBoundAuthCapture registers a reservation together with the verified
// principal of its key and the host trace ID of its request. Host usage records
// are accepted only for captures that carry a principal.
func (s *Service) TrackBoundAuthCapture(reservationID, principal, traceID string, models ...string) {
	if s == nil {
		return
	}
	reservationID = strings.TrimSpace(reservationID)
	cleaned := uniqueModels(models...)
	if reservationID == "" || len(cleaned) == 0 {
		return
	}
	s.authMu.Lock()
	defer s.authMu.Unlock()
	s.ensureAuthPendingLocked()
	s.pruneAuthPendingLocked(time.Now())
	now := time.Now()
	s.authPending[reservationID] = &pendingAuthCapture{
		reservationID: reservationID,
		principal:     strings.TrimSpace(principal),
		traceID:       strings.TrimSpace(traceID),
		models:        cleaned,
		startedAt:     now,
		attemptsFrom:  now,
		active:        true,
	}
}

// SetSchedulerRejection records, from the plugin's own scheduler, whether the
// latest pick for the reservation was refused for auth concurrency. It is the
// only trusted way to tell a local refusal from a provider error that merely
// mentions concurrency.
func (s *Service) SetSchedulerRejection(reservationID string, rejected bool) {
	if s == nil {
		return
	}
	s.authMu.Lock()
	defer s.authMu.Unlock()
	if pending := s.authPending[strings.TrimSpace(reservationID)]; pending != nil {
		pending.schedulerRejected = rejected
	}
}

// SchedulerRejected reports whether the plugin's scheduler refused the latest
// pick of the reservation for auth concurrency.
func (s *Service) SchedulerRejected(reservationID string) bool {
	if s == nil {
		return false
	}
	s.authMu.Lock()
	defer s.authMu.Unlock()
	pending := s.authPending[strings.TrimSpace(reservationID)]
	return pending != nil && pending.schedulerRejected
}

// BindSelection records that a scheduler selection belongs to a reservation.
// The caller must have read reservationID from the plugin's own nested-call
// header. A selection owned by another reservation is never rebound.
func (s *Service) BindSelection(reservationID, selectionID string) bool {
	if s == nil {
		return false
	}
	reservationID = strings.TrimSpace(reservationID)
	selectionID = strings.TrimSpace(selectionID)
	if reservationID == "" || selectionID == "" {
		return false
	}
	s.authMu.Lock()
	defer s.authMu.Unlock()
	s.ensureAuthPendingLocked()
	s.pruneAuthPendingLocked(time.Now())
	pending := s.authPending[reservationID]
	if pending == nil {
		return false
	}
	if s.tombstones.has(s.tombstones.selections, selectionID, time.Now()) {
		return false
	}
	for id, other := range s.authPending {
		if id == reservationID || other == nil {
			continue
		}
		if _, owned := other.selectionIDs[selectionID]; owned {
			return false
		}
	}
	if _, bound := pending.selectionIDs[selectionID]; bound {
		return true
	}
	if len(pending.selectionIDs) >= maxCaptureSelections {
		return false
	}
	if pending.selectionIDs == nil {
		pending.selectionIDs = make(map[string]struct{})
	}
	pending.selectionIDs[selectionID] = struct{}{}
	return true
}

// HostUsageObservation is one usage record published by CPA for a model
// execution. RequestID is the usage record's own execution ID; it is unrelated
// to the request lifecycle ID and only identifies replays of the same record.
type HostUsageObservation struct {
	Principal   string
	SelectionID string
	TraceID     string
	RequestID   string
	// RequestedAt is when the host began this attempt; zero if it did not say.
	RequestedAt  time.Time
	Auth         store.AuthIdentity
	Usage        money.TokenUsage
	ExecutorType string
	Model        string
	// ServiceTier is the tier the host reports for this execution, if any.
	ServiceTier string
	// Failed marks a record of an attempt that did not succeed.
	Failed bool
}

// HostUsageMatch reports what a verified observation newly contributed. Callers
// must apply only the flagged parts to the ledger row.
type HostUsageMatch struct {
	ReservationID string
	// LedgerID is empty until the reservation is settled.
	LedgerID    string
	NewAuth     bool
	NewUsage    bool
	NewExecutor bool
	NewModel    bool
	plan        *ReservePlan
}

func (m HostUsageMatch) changed() bool {
	return m.NewAuth || m.NewUsage || m.NewExecutor || m.NewModel
}

// ObserveHostUsage binds a usage record to exactly one live reservation or to
// none. The record must come from the reservation's verified principal and be
// tied to it by a scheduler selection bound from the trusted nested-call
// header, or, when its selection is unknown, by its trace ID with tokens. Several
// requests can share a trace, such as the turns of one websocket; the attempt
// must then have begun while exactly one of them ran. Model names, arrival times
// and the number of pending reservations never match.
func (s *Service) ObserveHostUsage(obs HostUsageObservation) (HostUsageMatch, bool) {
	if s == nil {
		return HostUsageMatch{}, false
	}
	principal := strings.TrimSpace(obs.Principal)
	if principal == "" {
		return HostUsageMatch{}, false
	}
	obs.Principal = principal
	obs.SelectionID = strings.TrimSpace(obs.SelectionID)
	obs.TraceID = strings.TrimSpace(obs.TraceID)
	obs.RequestID = strings.TrimSpace(obs.RequestID)

	s.authMu.Lock()
	defer s.authMu.Unlock()
	s.ensureAuthPendingLocked()
	s.pruneAuthPendingLocked(time.Now())

	if obs.RequestID != "" && s.tombstones.has(s.tombstones.requests, obs.RequestID, time.Now()) {
		return HostUsageMatch{}, false
	}
	pending := s.pendingForUsageLocked(obs)
	if pending == nil {
		return HostUsageMatch{}, false
	}
	if obs.RequestID != "" {
		if _, replay := pending.usageRequestIDs[obs.RequestID]; replay {
			return HostUsageMatch{}, false
		}
		if len(pending.usageRequestIDs) >= maxCaptureUsageIDs {
			return HostUsageMatch{}, false
		}
		if pending.usageRequestIDs == nil {
			pending.usageRequestIDs = make(map[string]struct{})
		}
		pending.usageRequestIDs[obs.RequestID] = struct{}{}
	}

	if obs.Failed && pending.outcome != requestFailed {
		kept := pending.failedAttempt
		if pending.outcome == requestRunning && (kept == nil || usageFound(obs.Usage) || !usageFound(kept.Usage)) {
			pending.failedAttempt = &obs
		}
		return HostUsageMatch{ReservationID: pending.reservationID}, true
	}
	match := pending.merge(obs)
	if match.changed() {
		s.signalAuthPendingLocked()
	}
	// While a settlement is in flight its row does not exist yet; whatever this
	// record contributed stays in the capture and is applied when it commits.
	if !pending.settling {
		match.LedgerID = strings.TrimSpace(pending.ledgerID)
		match.plan = pending.plan
	}
	if match.LedgerID != "" && pending.complete() {
		s.retireCaptureLocked(pending.reservationID)
	}
	return match, true
}

// complete reports that no later record can change the settled row.
func (pending *pendingAuthCapture) complete() bool {
	return pending.hasAuth && pending.hasUsage && !pending.usageFailed
}

// merge adds a record that describes the request to the capture.
func (pending *pendingAuthCapture) merge(obs HostUsageObservation) HostUsageMatch {
	match := HostUsageMatch{ReservationID: pending.reservationID}
	if usageFound(obs.Usage) && (!pending.hasUsage || pending.usageFailed) {
		pending.usage = obs.Usage
		pending.usageTier = strings.TrimSpace(obs.ServiceTier)
		pending.hasUsage = true
		pending.usageFailed = obs.Failed
		pending.usageSettled = false
		match.NewUsage = true
	}
	// The record that supplies the settled usage also owns the credential,
	// executor and model; an earlier token-less attempt only fills gaps.
	authoritative := match.NewUsage
	if !obs.Auth.Empty() && (!pending.hasAuth || authoritative) {
		pending.auth = obs.Auth
		pending.hasAuth = true
		match.NewAuth = true
	}
	if executorType := strings.TrimSpace(obs.ExecutorType); executorType != "" && (pending.executorType == "" || authoritative) && pending.executorType != executorType {
		pending.executorType = executorType
		match.NewExecutor = true
	}
	upstreamModel := strings.TrimSpace(obs.Model)
	if upstreamModel != "" && (!pending.upstreamModelFromHostUsage || authoritative) && pending.upstreamResponseModel != upstreamModel {
		pending.upstreamResponseModel = upstreamModel
		pending.upstreamModelFromHostUsage = true
		match.NewModel = true
	}
	return match
}

// closeAttempts records how the request ended and returns its host usage. A
// failed attempt counts only when the request itself failed. With takeUsage the
// caller settles with that usage; otherwise it is applied to the settled row.
func (s *Service) closeAttempts(reservationID string, failed, takeUsage bool) (money.TokenUsage, bool) {
	s.authMu.Lock()
	defer s.authMu.Unlock()
	s.pruneAuthPendingLocked(time.Now())
	pending := s.authPending[strings.TrimSpace(reservationID)]
	if pending == nil {
		return money.TokenUsage{}, false
	}
	pending.outcome = requestSucceeded
	if failed {
		pending.outcome = requestFailed
		if pending.failedAttempt != nil {
			pending.merge(*pending.failedAttempt)
		}
	}
	pending.failedAttempt = nil
	pending.attemptsUntil = time.Now()
	pending.usageSettled = takeUsage && pending.hasUsage
	return pending.usage, pending.hasUsage
}

// ranAt reports whether an attempt begun at that time can belong to the request.
// An attempt without a time can belong to any.
func (pending *pendingAuthCapture) ranAt(requestedAt time.Time) bool {
	return requestedAt.IsZero() || !requestedAt.Before(pending.attemptsFrom) &&
		(pending.attemptsUntil.IsZero() || !requestedAt.After(pending.attemptsUntil))
}

// pendingForUsageLocked resolves the single reservation an observation belongs
// to. It returns nil when ownership is missing, mismatched or ambiguous.
func (s *Service) pendingForUsageLocked(obs HostUsageObservation) *pendingAuthCapture {
	now := time.Now()
	if obs.SelectionID != "" {
		for _, pending := range s.authPending {
			if pending == nil {
				continue
			}
			if _, bound := pending.selectionIDs[obs.SelectionID]; bound {
				if pending.principal != obs.Principal {
					return nil
				}
				return pending
			}
		}
		// A selection of a finished capture names a replay or a late duplicate.
		if s.tombstones.has(s.tombstones.selections, obs.SelectionID, now) {
			return nil
		}
	}
	// No bound selection: only a record that carries tokens may attach by trace.
	// Failed outer executions publish token-less records under the same trace.
	if obs.TraceID == "" || !usageFound(obs.Usage) || isPluginExecutorType(obs.ExecutorType) {
		return nil
	}
	// Another capture already finished under this trace: an undated record without
	// a bound selection cannot be told apart from its replay.
	if obs.RequestedAt.IsZero() && s.tombstones.has(s.tombstones.traces, traceTombstoneKey(obs.Principal, obs.TraceID), now) {
		return nil
	}
	var found *pendingAuthCapture
	for _, pending := range s.authPending {
		if pending == nil || pending.principal != obs.Principal || pending.traceID != obs.TraceID || !pending.ranAt(obs.RequestedAt) {
			continue
		}
		if found != nil {
			return nil
		}
		found = pending
	}
	// A reservation with bound selections is matched by them alone; an unknown
	// selection must not borrow its trace.
	if found == nil || (found.hasUsage && !found.usageFailed) || len(found.selectionIDs) > 0 {
		return nil
	}
	return found
}

// CaptureUpstreamResponseModel stores a model declared in the response body
// until its reservation is settled. It is a fallback only: CPA can rewrite a
// force-mapped response back to the client alias, while its usage callback
// retains the actual upstream model.
func (s *Service) CaptureUpstreamResponseModel(reservationID, model string) {
	if s == nil {
		return
	}
	reservationID = strings.TrimSpace(reservationID)
	model = strings.TrimSpace(model)
	if reservationID == "" || model == "" {
		return
	}
	s.authMu.Lock()
	defer s.authMu.Unlock()
	s.pruneAuthPendingLocked(time.Now())
	if pending := s.authPending[reservationID]; pending != nil && !pending.upstreamModelFromHostUsage {
		pending.upstreamResponseModel = model
	}
}

// CapturedHostUsage returns final host usage that arrived before settlement.
func (s *Service) CapturedHostUsage(reservationID string) (money.TokenUsage, bool) {
	if s == nil {
		return money.TokenUsage{}, false
	}
	s.authMu.Lock()
	defer s.authMu.Unlock()
	s.pruneAuthPendingLocked(time.Now())
	pending := s.authPending[strings.TrimSpace(reservationID)]
	if pending == nil || !pending.hasUsage {
		return money.TokenUsage{}, false
	}
	return pending.usage, true
}

// WaitForHostUsage blocks until usage.handle fills the reservation or the timeout elapses.
func (s *Service) WaitForHostUsage(ctx context.Context, reservationID string, timeout time.Duration) (money.TokenUsage, bool) {
	if s == nil || timeout <= 0 {
		return s.CapturedHostUsage(reservationID)
	}
	reservationID = strings.TrimSpace(reservationID)
	if reservationID == "" {
		return money.TokenUsage{}, false
	}
	if ctx == nil {
		ctx = context.Background()
	}

	s.authMu.Lock()
	defer s.authMu.Unlock()
	s.ensureAuthPendingLocked()

	timedOut := false
	timer := time.AfterFunc(timeout, func() {
		s.authMu.Lock()
		timedOut = true
		s.signalAuthPendingLocked()
		s.authMu.Unlock()
	})
	defer timer.Stop()

	stop := context.AfterFunc(ctx, func() {
		s.authMu.Lock()
		s.signalAuthPendingLocked()
		s.authMu.Unlock()
	})
	defer stop()

	for {
		s.pruneAuthPendingLocked(time.Now())
		pending := s.authPending[reservationID]
		if pending == nil {
			return money.TokenUsage{}, false
		}
		if pending.hasUsage {
			return pending.usage, true
		}
		if timedOut || ctx.Err() != nil {
			return money.TokenUsage{}, false
		}
		s.authCond.Wait()
	}
}

func usageFound(usage money.TokenUsage) bool {
	return usage.HasTokens()
}

func uniqueModels(models ...string) []string {
	seen := make(map[string]struct{}, len(models))
	out := make([]string, 0, len(models))
	for _, model := range models {
		model = strings.TrimSpace(model)
		if model == "" {
			continue
		}
		key := strings.ToLower(model)
		if _, ok := seen[key]; ok {
			continue
		}
		seen[key] = struct{}{}
		out = append(out, model)
	}
	return out
}

// FinishAuthCapture releases the auth concurrency slot once upstream execution
// ends, while retaining the capture for a later usage callback.
func (s *Service) FinishAuthCapture(reservationID string) {
	if s == nil {
		return
	}
	reservationID = strings.TrimSpace(reservationID)
	if reservationID == "" {
		return
	}
	s.authMu.Lock()
	defer s.authMu.Unlock()
	if pending := s.authPending[reservationID]; pending != nil {
		pending.active = false
	}
}

// CancelAuthCapture drops a pending capture when the reservation is released without settle.
func (s *Service) CancelAuthCapture(reservationID string) {
	if s == nil {
		return
	}
	reservationID = strings.TrimSpace(reservationID)
	if reservationID == "" {
		return
	}
	s.authMu.Lock()
	defer s.authMu.Unlock()
	if s.authPending != nil {
		s.retireCaptureLocked(reservationID)
	}
	s.signalAuthPendingLocked()
}

func (s *Service) ensureAuthPendingLocked() {
	if s.authPending == nil {
		s.authPending = make(map[string]*pendingAuthCapture)
	}
	if s.authCond == nil {
		s.authCond = sync.NewCond(&s.authMu)
	}
	if s.tombstones == nil {
		s.tombstones = newUsageTombstones()
	}
}

func (s *Service) signalAuthPendingLocked() {
	if s.authCond != nil {
		s.authCond.Broadcast()
	}
}

func (s *Service) pruneAuthPendingLocked(now time.Time) {
	for id, pending := range s.authPending {
		if pending == nil {
			delete(s.authPending, id)
		} else if now.Sub(pending.startedAt) > authPendingTTL && now.Sub(pending.renewedAt) > authPendingTTL {
			s.retireCaptureLocked(id)
		}
	}
	if s.tombstones != nil {
		s.tombstones.prune(now, false)
	}
}
