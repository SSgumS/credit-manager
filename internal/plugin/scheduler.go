package plugin

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"strings"

	"github.com/yuluo688/credit-manager/internal/service"
	"github.com/yuluo688/credit-manager/internal/store"

	"github.com/router-for-me/CLIProxyAPI/v8/sdk/pluginapi"
)

// schedulerPickResponse mirrors pluginapi.SchedulerPickResponse and adds the
// host's ExcludeCandidates wire field, which the pinned SDK v8.0.47 predates.
type schedulerPickResponse struct {
	AuthID            string   `json:"AuthID,omitempty"`
	DelegateBuiltin   string   `json:"DelegateBuiltin,omitempty"`
	Handled           bool     `json:"Handled"`
	Reject            bool     `json:"Reject,omitempty"`
	RejectReason      string   `json:"RejectReason,omitempty"`
	RejectCode        string   `json:"RejectCode,omitempty"`
	ExcludeCandidates []string `json:"ExcludeCandidates,omitempty"`
}

func pickAuth(raw []byte) ([]byte, error) {
	svc := service.Current()
	if svc == nil {
		return okEnvelope(schedulerPickResponse{})
	}
	var req pluginapi.SchedulerPickRequest
	if err := json.Unmarshal(raw, &req); err != nil {
		return nil, err
	}
	candidates := make([]service.AuthPickCandidate, 0, len(req.Candidates))
	for _, candidate := range req.Candidates {
		id := firstNonEmpty(candidate.ID)
		if id == "" {
			continue
		}
		candidates = append(candidates, service.AuthPickCandidate{ID: id, Provider: candidate.Provider, Priority: candidate.Priority, Status: candidate.Status})
	}
	offered := candidates
	if authID, handled, err := warmupTarget(req.Options.Headers, candidates); handled {
		if err != nil {
			return errorEnvelope("warmup_rejected", err.Error()), nil
		}
		return okEnvelope(schedulerPickResponse{AuthID: authID, Handled: true})
	}
	ctx := context.Background()
	reservationID := headerValueFold(req.Options.Headers, reservationHeader)
	settings, err := svc.ReservationRoutingSettings(ctx, reservationID)
	if err != nil {
		// Never guess a selection when routing settings cannot be read.
		recordRejectedFromHeaders(ctx, svc, req.Options.Headers, req.Options.Metadata, firstNonEmpty(req.Model, "unknown"), "failed", service.SourceAttemptRejected, "routing_settings:"+err.Error())
		return errorEnvelope("routing_settings", err.Error()), nil
	}
	strategy := settings.Strategy
	providerExcludedIDs := []string{}
	providerExcluded := false
	if svc.Config().Scheduler.AllowProviderExclusions && reservationID != "" {
		if excluded := parseExcludedProviders(req.Options.Headers); len(excluded) > 0 {
			filtered := make([]service.AuthPickCandidate, 0, len(candidates))
			for _, candidate := range candidates {
				if _, drop := excluded[strings.ToLower(strings.TrimSpace(candidate.Provider))]; !drop {
					filtered = append(filtered, candidate)
					continue
				}
				providerExcludedIDs = append(providerExcludedIDs, candidate.ID)
			}
			providerExcluded = len(providerExcludedIDs) > 0
			if strategy != store.AuthRoutingNative {
				switch {
				case len(filtered) > 0:
					candidates = filtered
				case svc.HasPriorAuthPick(reservationID):
					// A retry re-pick where exclusion removed the last candidates:
					// reject so CPA returns the earlier upstream error instead of
					// routing the retry back to an excluded provider.
					return okEnvelope(schedulerPickResponse{
						Handled:      true,
						Reject:       true,
						RejectCode:   "provider_excluded",
						RejectReason: "all remaining candidates excluded for this request",
					})
				default:
					// First pick with every candidate excluded: retain the unfiltered
					// list so the selected provider's after-auth path can answer with a
					// clear local rejection instead of a generic auth_not_found.
					providerExcludedIDs = nil
					providerExcluded = false
				}
			}
		}
	}
	if strategy == store.AuthRoutingNative {
		// CPA owns the ordinary pick; do not bind the host selection ID, which
		// stock CPA clears when the plugin declines to handle. The original
		// candidate list stays intact; exclusions travel in ExcludeCandidates.
		priorNative := svc.HasPriorNativePick(reservationID)
		if providerExcluded && len(offered) > 0 && len(providerExcludedIDs) >= len(offered) {
			if priorNative {
				return okEnvelope(schedulerPickResponse{
					Handled:      true,
					Reject:       true,
					RejectCode:   "provider_excluded",
					RejectReason: "all remaining candidates excluded for this request",
				})
			}
			// First pick with every candidate provider-excluded: keep the
			// original list in play so CPA's after-auth path answers with a
			// local 413, but still exclude warming candidates.
			providerExcludedIDs = nil
		}
		result := svc.RecordNativePick(reservationID, offered, providerExcludedIDs...)
		svc.SetSchedulerRejection(reservationID, false)
		if len(offered) > 0 && len(result.Excluded) >= len(offered) {
			// Every remaining offered candidate is warming or excluded:
			// reject cleanly instead of leaving CPA with an empty set.
			svc.SetSchedulerRejection(reservationID, true)
			return okEnvelope(schedulerPickResponse{Handled: true, Reject: true, RejectCode: "concurrency_limit_reached", RejectReason: store.ErrConcurrentLimit.Error()})
		}
		return okEnvelope(schedulerPickResponse{Handled: false, ExcludeCandidates: result.Excluded})
	}
	if reservationID != "" {
		// The nested call's header is written by this plugin; the host's selection
		// ID ties later usage records to the reservation. A forged header cannot
		// move usage to another key because records must also match its principal.
		svc.BindSelection(reservationID, metadataString(req.Options.Metadata, pluginapi.SelectionIDMetadataKey))
	}
	authID, handled, err := svc.PickAuthForRequest(ctx, req.Model, headerValueFold(req.Options.Headers, sessionAffinityHeader), reservationID, candidates)
	if err != nil {
		recordRejectedFromHeaders(ctx, svc, req.Options.Headers, req.Options.Metadata, firstNonEmpty(req.Model, "unknown"), "failed", service.SourceAttemptRejected, "scheduler_reject:"+err.Error())
		if errors.Is(err, store.ErrConcurrentLimit) {
			svc.SetSchedulerRejection(reservationID, true)
			// Every candidate in every tier is full: terminate selection
			// cleanly instead of failing the RPC.
			return okEnvelope(schedulerPickResponse{Handled: true, Reject: true, RejectCode: "concurrency_limit_reached", RejectReason: err.Error()})
		}
		return errorEnvelope("limit_rejected", err.Error()), nil
	}
	svc.SetSchedulerRejection(reservationID, false)
	return okEnvelope(schedulerPickResponse{
		AuthID:  authID,
		Handled: handled,
	})
}

// parseExcludedProviders collects the lowercase provider set from every
// X-Credit-Manager-Exclude-Providers value; the header may repeat and each
// value may be comma-separated.
func parseExcludedProviders(headers http.Header) map[string]struct{} {
	out := map[string]struct{}{}
	for name, values := range headers {
		if !strings.EqualFold(name, excludeProvidersHeader) {
			continue
		}
		for _, value := range values {
			for _, token := range strings.Split(value, ",") {
				if token = strings.ToLower(strings.TrimSpace(token)); token != "" {
					out[token] = struct{}{}
				}
			}
		}
	}
	return out
}
