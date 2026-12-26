package management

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

// maxEffectivePricingPairs caps one request at 1000 pairs so a keeper sync
// round stays a single bounded read transaction.
const maxEffectivePricingPairs = 1000

// postPricingEffective returns 200 only for a complete snapshot. Error mapping
// is contractual: bad request shape or pair-cap violation = 400, invalid stored
// rule or regex = 500, storage failure = 503. Anything less than completeness
// must fail because keeper sync retains its previous snapshot on any error.
// (ref: DL-005, DL-006)
func postPricingEffective(ctx context.Context, svc *service.Service, body []byte) (pluginapi.ManagementResponse, error) {
	var req struct {
		Items []store.EffectivePair `json:"items"`
		// Resolve is optional; only its presence adds "resolved" to the answer.
		Resolve []store.EffectiveBackendPair `json:"resolve"`
	}
	if err := json.Unmarshal(body, &req); err != nil {
		return jsonErrNoStore(http.StatusBadRequest, "invalid json"), nil
	}
	if len(req.Items) > maxEffectivePricingPairs {
		return jsonErrNoStore(http.StatusBadRequest, "at most 1000 provider/model pairs"), nil
	}
	for _, pair := range req.Items {
		if strings.TrimSpace(pair.Model) == "" {
			return jsonErrNoStore(http.StatusBadRequest, "model is required for every pair"), nil
		}
	}
	if len(req.Resolve) > maxEffectivePricingPairs {
		return jsonErrNoStore(http.StatusBadRequest, "at most 1000 resolve pairs"), nil
	}
	for _, pair := range req.Resolve {
		if strings.TrimSpace(pair.Model) == "" {
			return jsonErrNoStore(http.StatusBadRequest, "model is required for every resolve pair"), nil
		}
	}
	snapshot, err := svc.Store().EffectivePricingSnapshotFor(ctx, req.Items, req.Resolve, svc.PricingPolicy())
	if err != nil {
		switch {
		case errors.Is(err, store.ErrInvalidArgument):
			return jsonErrNoStore(http.StatusBadRequest, "invalid effective pricing request"), nil
		case isInvalidStoredRule(err):
			// A corrupt stored rule or regex means the rulebook itself cannot be
			// interpreted; that is a server fault, not a store outage.
			return jsonErrNoStore(http.StatusInternalServerError, "pricing rulebook invalid"), nil
		default:
			return jsonErrNoStore(http.StatusServiceUnavailable, "pricing snapshot unavailable"), nil
		}
	}
	return jsonOKNoStore(snapshot), nil
}

func isInvalidStoredRule(err error) bool {
	if err == nil {
		return false
	}
	message := err.Error()
	return strings.Contains(message, "invalid match kind") || strings.Contains(message, "error parsing regexp")
}
