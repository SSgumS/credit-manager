package management

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"strings"
	"time"

	"github.com/yuluo688/credit-manager/internal/money"
	"github.com/yuluo688/credit-manager/internal/service"
	"github.com/yuluo688/credit-manager/internal/store"

	"github.com/router-for-me/CLIProxyAPI/v8/sdk/pluginapi"
)

func putPricing(ctx context.Context, svc *service.Service, body []byte) (pluginapi.ManagementResponse, error) {
	var req struct {
		ID        string `json:"id"`
		MatchKind string `json:"match_kind"`
		Pattern   string `json:"pattern"`
		Priority  int    `json:"priority"`
		Enabled   *bool  `json:"enabled"`
		Price     struct {
			Input          int64  `json:"input"`
			Output         int64  `json:"output"`
			Reasoning      int64  `json:"reasoning"`
			Cached         int64  `json:"cached"`
			CacheRead      int64  `json:"cache_read"`
			CacheCreation  int64  `json:"cache_creation"`
			AccountingMode string `json:"accounting_mode"`
			BillingMode    string `json:"billing_mode"`
			PerImage       int64  `json:"per_image"`
		} `json:"price"`
		Tiers *[]money.PriceTier `json:"tiers"`
	}
	if err := json.Unmarshal(body, &req); err != nil {
		return jsonErr(http.StatusBadRequest, "invalid json"), nil
	}
	enabled := true
	var existingTiers []money.PriceTier
	if id := strings.TrimSpace(req.ID); id != "" {
		if existing, err := svc.Store().GetPricingRule(ctx, id); err == nil {
			enabled = existing.Enabled
			existingTiers = existing.Tiers
		} else if !errors.Is(err, store.ErrPricingRuleNotFound) {
			return jsonErr(http.StatusInternalServerError, err.Error()), nil
		}
	}
	if req.Enabled != nil {
		enabled = *req.Enabled
	}
	tiers := existingTiers
	if req.Tiers != nil {
		tiers = *req.Tiers
	}
	rule := store.PricingRule{
		ID: req.ID, MatchKind: store.MatchKind(req.MatchKind), Pattern: req.Pattern, Priority: req.Priority, Enabled: enabled,
		Tiers: tiers,
		Price: money.PricePerMTok{
			Input: money.MicroUSD(req.Price.Input), Output: money.MicroUSD(req.Price.Output),
			Reasoning: money.MicroUSD(req.Price.Reasoning), Cached: money.MicroUSD(req.Price.Cached),
			CacheRead: money.MicroUSD(req.Price.CacheRead), CacheCreation: money.MicroUSD(req.Price.CacheCreation),
			AccountingMode: strings.TrimSpace(req.Price.AccountingMode),
			BillingMode:    strings.TrimSpace(req.Price.BillingMode),
			PerImage:       money.MicroUSD(req.Price.PerImage),
		},
	}
	if err := svc.Store().PutPricingRule(ctx, rule); err != nil {
		return jsonErr(http.StatusBadRequest, err.Error()), nil
	}
	if err := svc.RefreshModelDirectory(ctx); err != nil {
		return jsonErr(http.StatusBadGateway, err.Error()), nil
	}
	return jsonOK(map[string]any{"id": rule.ID, "saved": true}), nil
}

func setPricingEnabled(ctx context.Context, svc *service.Service, body []byte) (pluginapi.ManagementResponse, error) {
	var req struct {
		ID      string `json:"id"`
		Enabled *bool  `json:"enabled"`
	}
	if err := json.Unmarshal(body, &req); err != nil {
		return jsonErr(http.StatusBadRequest, "invalid json"), nil
	}
	if strings.TrimSpace(req.ID) == "" {
		return jsonErr(http.StatusBadRequest, "id is required"), nil
	}
	if req.Enabled == nil {
		return jsonErr(http.StatusBadRequest, "enabled is required"), nil
	}
	if err := svc.Store().SetPricingRuleEnabled(ctx, req.ID, *req.Enabled); err != nil {
		if errors.Is(err, store.ErrPricingRuleNotFound) {
			return jsonErr(http.StatusNotFound, err.Error()), nil
		}
		return jsonErr(http.StatusBadRequest, err.Error()), nil
	}
	if err := svc.RefreshModelDirectory(ctx); err != nil {
		return jsonErr(http.StatusBadGateway, err.Error()), nil
	}
	return jsonOK(map[string]any{"id": strings.TrimSpace(req.ID), "enabled": *req.Enabled}), nil
}

func listPricing(ctx context.Context, svc *service.Service) (pluginapi.ManagementResponse, error) {
	items, err := svc.Store().ListPricingRules(ctx)
	if err != nil {
		return jsonErr(http.StatusInternalServerError, err.Error()), nil
	}
	return jsonOK(map[string]any{"items": items}), nil
}

func deletePricing(ctx context.Context, svc *service.Service, body []byte) (pluginapi.ManagementResponse, error) {
	var req struct {
		ID string `json:"id"`
	}
	if err := json.Unmarshal(body, &req); err != nil {
		return jsonErr(http.StatusBadRequest, "invalid json"), nil
	}
	if err := svc.Store().DeletePricingRule(ctx, req.ID); err != nil {
		if errors.Is(err, store.ErrPricingRuleNotFound) {
			return jsonErr(http.StatusNotFound, err.Error()), nil
		}
		return jsonErr(http.StatusBadRequest, err.Error()), nil
	}
	if err := svc.RefreshModelDirectory(ctx); err != nil {
		return jsonErr(http.StatusBadGateway, err.Error()), nil
	}
	return jsonOK(map[string]any{"id": req.ID, "deleted": true}), nil
}

// unpricedBackendWindow is how far back the pricing page looks for backends
// that would be served for free once no alias rule prices them.
const unpricedBackendWindow = 7 * 24 * time.Hour

type unpricedBackend struct {
	Model        string `json:"model"`
	BackendModel string `json:"backend_model"`
	Requests     int64  `json:"requests"`
	// Charged is what these requests cost now: alias_rule, default or free.
	Charged string `json:"charged"`
}

func listUnpricedBackends(ctx context.Context, svc *service.Service) (pluginapi.ManagementResponse, error) {
	items, err := unpricedBackends(ctx, svc)
	if err != nil {
		return jsonErr(http.StatusInternalServerError, err.Error()), nil
	}
	return jsonOK(map[string]any{"items": items}), nil
}

func unpricedBackends(ctx context.Context, svc *service.Service) ([]unpricedBackend, error) {
	items := []unpricedBackend{}
	book, err := svc.Store().CurrentRulebook(ctx)
	if err != nil {
		return nil, err
	}
	// Without any priced model there is nothing to complete.
	if own, err := book.HasOwnRule(); err != nil || !own {
		return items, err
	}
	now := time.Now()
	used, err := svc.Store().BackendUsageSince(ctx, now.Add(-unpricedBackendWindow).UnixMilli())
	if err != nil {
		return nil, err
	}
	for _, usage := range used {
		if _, priced, err := book.BackendRule(usage.BackendModel); err != nil {
			return nil, err
		} else if priced {
			continue
		}
		resolution, err := book.Resolve(now.UnixMilli(), usage.Model, usage.BackendModel, svc.PricingPolicy())
		if err != nil {
			return nil, err
		}
		charged := "free"
		switch {
		case resolution.Basis == store.BasisDefault:
			charged = "default"
		case resolution.Basis == store.BasisRequested && resolution.Price != (money.PricePerMTok{}):
			charged = "alias_rule"
		}
		items = append(items, unpricedBackend{Model: usage.Model, BackendModel: usage.BackendModel, Requests: usage.Requests, Charged: charged})
	}
	return items, nil
}
