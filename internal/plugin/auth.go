package plugin

import (
	"context"
	"encoding/json"
	"net/http"
	"strings"

	"github.com/yuluo688/credit-manager/internal/service"
	"github.com/yuluo688/credit-manager/internal/store"
	"github.com/yuluo688/credit-manager/internal/usageparse"

	"github.com/router-for-me/CLIProxyAPI/v8/sdk/pluginapi"
)

func authenticate(raw []byte) ([]byte, error) {
	svc := service.Current()
	if svc == nil {
		return okEnvelope(pluginapi.FrontendAuthResponse{Authenticated: false})
	}
	var req pluginapi.FrontendAuthRequest
	if err := json.Unmarshal(raw, &req); err != nil {
		return okEnvelope(pluginapi.FrontendAuthResponse{Authenticated: false})
	}
	// CLIProxyAPI's management center queries the read-only model directory
	// without a client Key. Keep that anonymous. A verified Key does not change
	// the auth result; the response interceptor trims the catalog to what that
	// Key can call. Model execution stays exclusively Key-authenticated.
	if publicModelDirectoryRequest(req.Method, req.Path) {
		noteModelDirectoryAuth(req)
		return okEnvelope(pluginapi.FrontendAuthResponse{
			Authenticated: true,
			Principal:     "credit-manager:model-directory",
			Metadata:      map[string]string{"plugin": service.PluginID, "public_models": "true"},
		})
	}
	principal, meta, ok := svc.Authenticate(context.Background(), req.Headers, req.Query, req.Path)
	if !ok {
		return okEnvelope(pluginapi.FrontendAuthResponse{Authenticated: false})
	}
	return okEnvelope(pluginapi.FrontendAuthResponse{
		Authenticated: true,
		Principal:     principal,
		Metadata:      meta,
	})
}

func publicModelDirectoryRequest(method, path string) bool {
	if !strings.EqualFold(strings.TrimSpace(method), http.MethodGet) {
		return false
	}
	path = strings.TrimSpace(path)
	if i := strings.IndexByte(path, '?'); i >= 0 {
		path = path[:i]
	}
	switch strings.TrimRight(path, "/") {
	case "/v1/models", "/v1beta/models":
		return true
	default:
		return false
	}
}

func interceptRequestAfterAuth(raw []byte) ([]byte, error) {
	svc := service.Current()
	if svc == nil {
		return okEnvelope(pluginapi.RequestInterceptResponse{})
	}
	var req pluginapi.RequestInterceptRequest
	if err := json.Unmarshal(raw, &req); err != nil {
		return nil, err
	}
	requestID := strings.TrimSpace(req.RequestID)
	if requestID == "" {
		return okEnvelope(pluginapi.RequestInterceptResponse{})
	}
	ctx := context.Background()
	key, _, err := svc.ResolveIdentity(ctx, req.Headers, nil, req.Metadata)
	if !isNativeImageProtocol(req.SourceFormat) && !isImageOnlyModel(firstNonEmpty(req.RequestedModel, req.Model)) {
		// CPA invokes this hook before its executor. Carry the lifecycle request ID
		// into our executor, then remove it before the nested host model call.
		if err == nil && req.Stream {
			trackStreamLifecycle(requestID, svc)
			return okEnvelope(pluginapi.RequestInterceptResponse{Headers: http.Header{
				lifecycleRequestHeader: []string{requestID},
			}})
		}
		return okEnvelope(pluginapi.RequestInterceptResponse{})
	}
	if err != nil {
		// No attributable plugin key — cannot write usage_ledger.
		return okEnvelope(rejectionInterceptResponse(classifyIdentityError(err)))
	}
	modelName := firstNonEmpty(req.RequestedModel, req.Model)
	plan, err := svc.BuildReservePlan(ctx, modelName, req.Body)
	if err != nil {
		recordRejectedAttempt(ctx, svc, key, firstNonEmpty(modelName, "unknown"), "failed", service.SourceAttemptRejected, planRejectedSummary(err)+":"+err.Error())
		return okEnvelope(rejectionInterceptResponse(classifyPlanError(err)))
	}
	reservation, err := svc.Reserve(ctx, key, plan, "")
	if err != nil {
		recordRejectedAttempt(ctx, svc, key, plan.Model, "failed", service.SourceAttemptRejected, rejectedSummaryPrefix(err)+":"+err.Error())
		return okEnvelope(rejectionInterceptResponse(classifyAdmissionError(err)))
	}
	svc.TrackBoundAuthCapture(reservation.ID, key.Principal, firstNonEmpty(req.TraceID, metadataString(req.Metadata, traceIDMetadataKey)), plan.Model, req.Model, req.RequestedModel)
	// The image call is executed by the host itself, so no nested-call header
	// exists; the selection the host recorded for this request is the link.
	svc.BindSelection(reservation.ID, metadataString(req.Metadata, pluginapi.SelectionIDMetadataKey))
	if err := svc.AdmitAuth(ctx, reservation.ID, authIdentityFromIntercept(req)); err != nil {
		settleAttemptOrRelease(ctx, svc, reservation, plan.Model, "failed", service.SourceAttemptFailed, "auth_concurrency:"+err.Error())
		return okEnvelope(rejectionInterceptResponse(classifyAdmissionError(err)))
	}
	imageHoldsMu.Lock()
	// Image holds have no stream goroutine of their own. If the completion
	// callback never arrives, stop refreshing the heartbeat at the stale
	// timeout so the hold cannot pin the key forever.
	imageHolds[requestID] = imageHold{reservation: reservation, plan: plan, stopHeart: startReservationHeartbeat(svc, reservation.ID, svc.Config().Stream.StaleReservationTimeout)}
	imageHoldsMu.Unlock()
	return okEnvelope(pluginapi.RequestInterceptResponse{})
}

func completeInterceptedRequest(raw []byte) ([]byte, error) {
	svc := service.Current()
	if svc == nil {
		return okEnvelope(map[string]any{})
	}
	var req pluginapi.RequestCompletion
	if err := json.Unmarshal(raw, &req); err != nil {
		return nil, err
	}
	completeStreamLifecycle(req)
	requestID := strings.TrimSpace(req.RequestID)
	imageHoldsMu.Lock()
	hold, ok := imageHolds[requestID]
	if ok {
		delete(imageHolds, requestID)
	}
	imageHoldsMu.Unlock()
	if !ok {
		return okEnvelope(map[string]any{})
	}
	if hold.stopHeart != nil {
		hold.stopHeart()
	}
	ctx := context.Background()
	defer svc.ReleaseIfHeld(ctx, hold.reservation.ID, "unsettled_exit")
	if req.Outcome != pluginapi.RequestCompletionSucceeded {
		result, source := "failed", service.SourceAttemptFailed
		if req.Outcome == pluginapi.RequestCompletionCanceled {
			result, source = "cancelled", service.SourceAttemptCancelled
		}
		summary := formatAttemptSummary("image_"+string(req.Outcome), firstNonEmpty(req.Error, httpStatusDetail(req.StatusCode)))
		settleAttemptOrRelease(ctx, svc, hold.reservation, hold.plan.Model, result, source, summary)
		return okEnvelope(map[string]any{})
	}
	metrics := usageMetricsFromRequest(nil, req.StartedAt, req.CompletedAt, resultFromStatus(req.StatusCode))
	if settleErr := svc.SettleFromUsage(ctx, hold.reservation, hold.plan, usageparse.Result{}, firstNonEmpty(req.SourceFormat, "openai-image"), metrics); settleErr != nil {
		_ = svc.Release(ctx, hold.reservation.ID, "settle_failed")
	}
	return okEnvelope(map[string]any{})
}

func interceptModelDirectoryResponse(raw []byte) ([]byte, error) {
	svc := service.Current()
	if svc == nil {
		return okEnvelope(pluginapi.ResponseInterceptResponse{})
	}
	var req pluginapi.ResponseInterceptRequest
	if err := json.Unmarshal(raw, &req); err != nil {
		return nil, err
	}
	if !service.IsModelDirectoryBody(req.Body) {
		return okEnvelope(pluginapi.ResponseInterceptResponse{})
	}
	key := modelDirectoryKey(context.Background(), req.RequestHeaders)
	filtered, changed, err := svc.FilterModelDirectoryForKey(context.Background(), req.Body, key)
	if err != nil {
		return nil, err
	}
	if !changed {
		return okEnvelope(pluginapi.ResponseInterceptResponse{})
	}
	return okEnvelope(pluginapi.ResponseInterceptResponse{Body: filtered})
}

func authIdentityFromIntercept(req pluginapi.RequestInterceptRequest) store.AuthIdentity {
	meta := req.Metadata
	return store.AuthIdentity{
		AuthID:    firstNonEmpty(metadataString(meta, "selected_auth_id"), metadataString(meta, "auth_id")),
		AuthIndex: firstNonEmpty(metadataString(meta, "selected_auth_index"), metadataString(meta, "auth_index")),
		Provider:  firstNonEmpty(metadataString(meta, "selected_auth_provider"), metadataString(meta, "auth_provider"), metadataString(meta, "provider")),
	}
}
