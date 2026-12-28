package plugin

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/yuluo688/credit-manager/internal/config"
	"github.com/yuluo688/credit-manager/internal/keys"
	"github.com/yuluo688/credit-manager/internal/money"
	"github.com/yuluo688/credit-manager/internal/service"
	"github.com/yuluo688/credit-manager/internal/store"

	"github.com/router-for-me/CLIProxyAPI/v8/sdk/pluginabi"
	"github.com/router-for-me/CLIProxyAPI/v8/sdk/pluginapi"
)

type wireError struct {
	status  int
	code    string
	message string
}

// clientBody is the JSON the client finally sees. CPA forwards a message that
// is valid JSON unchanged, so the typed fields must live inside it.
type clientBody struct {
	Error struct {
		Message string `json:"message"`
		Type    string `json:"type"`
		Code    string `json:"code"`
	} `json:"error"`
}

func (w wireError) body(t *testing.T) clientBody {
	t.Helper()
	var body clientBody
	if err := json.Unmarshal([]byte(w.message), &body); err != nil {
		t.Fatalf("message is not the typed JSON body: %q (%v)", w.message, err)
	}
	return body
}

func assertClientError(t *testing.T, got wireError, status int, code string) {
	t.Helper()
	if got.status != status {
		t.Fatalf("status = %d, want %d (message %q)", got.status, status, got.message)
	}
	if body := got.body(t); body.Error.Code != code || body.Error.Message == "" {
		t.Fatalf("body = %+v, want code %s", body, code)
	}
	if got.code != requestScopedErrorCode {
		t.Fatalf("transport code = %q, want %s so one customer's refusal never cools a credential", got.code, requestScopedErrorCode)
	}
}

type errorFixture struct {
	t   *testing.T
	svc *service.Service
}

func newErrorFixture(t *testing.T) *errorFixture {
	t.Helper()
	return newErrorFixtureWithConfig(t, nil)
}

func newErrorFixtureWithConfig(t *testing.T, mutate func(*config.Config)) *errorFixture {
	t.Helper()
	service.Shutdown()
	cfg := config.Default()
	cfg.DataDir = t.TempDir()
	if mutate != nil {
		mutate(&cfg)
	}
	svc, err := service.Open(context.Background(), cfg)
	if err != nil {
		t.Fatal(err)
	}
	service.Replace(svc)
	t.Cleanup(service.Shutdown)
	if mutate != nil {
		// The bootstrap match-all rule would price every model.
		if err := svc.Store().DeletePricingRule(context.Background(), service.BootstrapPricingRuleID); err != nil {
			t.Fatal(err)
		}
	} else {
		if err := svc.Store().PutPricingRule(context.Background(), store.PricingRule{
			ID: "all", MatchKind: store.MatchGlob, Pattern: "*", Priority: 1, Enabled: true,
			Price: money.PricePerMTok{Input: 1_000_000, Output: 1_000_000},
		}); err != nil {
			t.Fatal(err)
		}
	}
	return &errorFixture{t: t, svc: svc}
}

func (f *errorFixture) key(req service.MintKeyRequest) (store.PluginKey, keys.Material) {
	f.t.Helper()
	req.CallerID = service.BootstrapCallerID
	if req.Label == "" {
		req.Label = "errors"
	}
	key, material, err := f.svc.MintKeyWithPolicy(context.Background(), req)
	if err != nil {
		f.t.Fatal(err)
	}
	return key, material
}

func (f *errorFixture) request(token, model string, stream bool) rpcExecutorRequest {
	headers := http.Header{}
	if token != "" {
		headers.Set("Authorization", "Bearer "+token)
	}
	body := fmt.Sprintf(`{"model":%q,"max_tokens":1,"messages":[{"role":"user","content":"hi"}]}`, model)
	return rpcExecutorRequest{ExecutorRequest: pluginapi.ExecutorRequest{
		Model: model, SourceFormat: "openai", Format: "openai", Stream: stream, Headers: headers, Payload: []byte(body),
	}, StreamID: "stream-" + model}
}

func (f *errorFixture) executeError(req rpcExecutorRequest) wireError {
	f.t.Helper()
	raw, err := json.Marshal(req)
	if err != nil {
		f.t.Fatal(err)
	}
	resp, err := execute(raw)
	if err != nil {
		f.t.Fatal(err)
	}
	var env envelope
	if err := json.Unmarshal(resp, &env); err != nil || env.OK || env.Error == nil {
		f.t.Fatalf("expected an error envelope, got %s", resp)
	}
	return wireError{status: env.Error.HTTPStatus, code: env.Error.Code, message: env.Error.Message}
}

// streamError runs executeStream and returns what the plugin tells CPA when it
// closes the stream before any chunk was emitted.
func (f *errorFixture) streamError(req rpcExecutorRequest, hostStub func(method string, raw []byte) ([]byte, int, error)) wireError {
	f.t.Helper()
	closed := make(chan rpcStreamCloseRequest, 1)
	var emitted sync.Map
	oldHost := HostCall
	defer func() { HostCall = oldHost }()
	HostCall = func(method string, raw []byte) ([]byte, int, error) {
		switch method {
		case pluginabi.MethodHostStreamClose:
			var closeReq rpcStreamCloseRequest
			if err := json.Unmarshal(raw, &closeReq); err != nil {
				f.t.Error(err)
			}
			closed <- closeReq
			encoded, err := okEnvelope(map[string]any{})
			return encoded, 0, err
		case pluginabi.MethodHostStreamEmit:
			emitted.Store("emit", true)
			encoded, err := okEnvelope(map[string]any{})
			return encoded, 0, err
		}
		if hostStub != nil {
			return hostStub(method, raw)
		}
		return nil, 0, fmt.Errorf("unexpected host method %s", method)
	}
	raw, err := json.Marshal(req)
	if err != nil {
		f.t.Fatal(err)
	}
	if _, err := executeStream(raw); err != nil {
		f.t.Fatal(err)
	}
	select {
	case closeReq := <-closed:
		if _, sent := emitted.Load("emit"); sent {
			f.t.Fatal("a chunk was emitted before the admission error")
		}
		if closeReq.ErrorDetail == nil {
			f.t.Fatalf("stream closed without a structured error: %+v", closeReq)
		}
		return wireError{status: closeReq.ErrorDetail.HTTPStatus, code: closeReq.ErrorDetail.Code, message: closeReq.ErrorDetail.Message}
	case <-time.After(5 * time.Second):
		f.t.Fatal("stream was never closed")
	}
	return wireError{}
}

func TestExecutorAdmissionErrorsCarryTypedStatusOnTextAndStream(t *testing.T) {
	f := newErrorFixture(t)
	ctx := context.Background()
	if err := f.svc.Store().PutPricingRule(ctx, store.PricingRule{
		ID: "off", MatchKind: store.MatchGlob, Pattern: "off-*", Priority: 50, Enabled: false,
		Price: money.PricePerMTok{Input: 1_000_000, Output: 1_000_000},
	}); err != nil {
		t.Fatal(err)
	}
	revoked, revokedMaterial := f.key(service.MintKeyRequest{Label: "revoked", QuotaMicroUSD: 1_000_000_000})
	if err := f.svc.Store().RevokePluginKey(ctx, revoked.ID); err != nil {
		t.Fatal(err)
	}
	_, allowlisted := f.key(service.MintKeyRequest{Label: "allowlisted", QuotaMicroUSD: 1_000_000_000, AllowedModels: []string{"only-this"}})
	_, broke := f.key(service.MintKeyRequest{Label: "broke", QuotaMicroUSD: 1})
	_, daily := f.key(service.MintKeyRequest{Label: "daily", QuotaMicroUSD: 1_000_000_000, DailyQuotaMicroUSD: 1})
	_, weekly := f.key(service.MintKeyRequest{Label: "weekly", QuotaMicroUSD: 1_000_000_000, WeeklyQuotaMicroUSD: 1})
	_, monthly := f.key(service.MintKeyRequest{Label: "monthly", QuotaMicroUSD: 1_000_000_000, MonthlyQuotaMicroUSD: 1})
	_, tokenCapped := f.key(service.MintKeyRequest{
		Label: "tokens", QuotaMicroUSD: 1_000_000_000,
		ModelTokenLimits: []store.ModelTokenLimit{{Model: "capped-model", Total: store.ModelPeriodTokenLimit{Tokens: 1}}},
	})
	busyKey, busy := f.key(service.MintKeyRequest{Label: "busy", QuotaMicroUSD: 1_000_000_000, MaxConcurrentRequests: 1})
	if _, err := f.svc.Store().Reserve(ctx, store.ReserveRequest{
		CallerID: busyKey.CallerID, PluginKeyID: busyKey.ID, IdempotencyKey: "held", Model: "busy-model", RequestTokenEstimate: 1, AmountMicroUSD: 1,
	}); err != nil {
		t.Fatal(err)
	}

	cases := []struct {
		name   string
		token  string
		model  string
		status int
		code   string
	}{
		{"unknown key", "tk-ABCDEFGHIJKLMNOP-QRSTUVWXYZ234567", "model", http.StatusUnauthorized, "invalid_api_key"},
		{"missing key", "", "model", http.StatusUnauthorized, "invalid_api_key"},
		{"revoked key", revokedMaterial.Plaintext, "model", http.StatusUnauthorized, "invalid_api_key"},
		{"model not allowed", allowlisted.Plaintext, "other-model", http.StatusForbidden, "model_not_allowed"},
		{"model disabled", allowlisted.Plaintext, "off-model", http.StatusForbidden, "model_disabled"},
		{"insufficient quota", broke.Plaintext, "model", http.StatusTooManyRequests, "insufficient_quota"},
		{"daily quota", daily.Plaintext, "model", http.StatusTooManyRequests, "quota_exceeded"},
		{"weekly quota", weekly.Plaintext, "model", http.StatusTooManyRequests, "quota_exceeded"},
		{"monthly quota", monthly.Plaintext, "model", http.StatusTooManyRequests, "quota_exceeded"},
		{"token limit", tokenCapped.Plaintext, "capped-model", http.StatusTooManyRequests, "token_limit_exceeded"},
		{"key concurrency", busy.Plaintext, "busy-model", http.StatusTooManyRequests, "concurrency_limit_exceeded"},
	}
	for _, tc := range cases {
		t.Run("text/"+tc.name, func(t *testing.T) {
			got := f.executeError(f.request(tc.token, tc.model, false))
			assertClientError(t, got, tc.status, tc.code)
		})
		t.Run("stream/"+tc.name, func(t *testing.T) {
			got := f.streamError(f.request(tc.token, tc.model, true), nil)
			assertClientError(t, got, tc.status, tc.code)
		})
	}
}

func TestAuthConcurrencyRefusalIsTypedOnTextAndStream(t *testing.T) {
	f := newErrorFixture(t)
	ctx := context.Background()
	_, material := f.key(service.MintKeyRequest{QuotaMicroUSD: 1_000_000_000})
	if err := f.svc.Store().UpsertAuthConcurrencyLimits(ctx, []store.AuthConcurrencyLimit{{Provider: "claude", AuthID: "auth-full", MaxConcurrentRequests: 1}}); err != nil {
		t.Fatal(err)
	}
	f.svc.TrackAuthCapture("occupant", "m")
	if err := f.svc.AdmitAuth(ctx, "occupant", store.AuthIdentity{Provider: "claude", AuthID: "auth-full"}); err != nil {
		t.Fatal(err)
	}
	withAuth := func(stream bool) rpcExecutorRequest {
		req := f.request(material.Plaintext, "model", stream)
		req.AuthID, req.AuthProvider = "auth-full", "claude"
		return req
	}
	assertClientError(t, f.executeError(withAuth(false)), http.StatusTooManyRequests, "concurrency_limit_exceeded")
	assertClientError(t, f.streamError(withAuth(true), nil), http.StatusTooManyRequests, "concurrency_limit_exceeded")
}

func TestAdmissionErrorsDoNotLeaveAHoldAndNeverDuplicateTheReservation(t *testing.T) {
	f := newErrorFixture(t)
	key, material := f.key(service.MintKeyRequest{QuotaMicroUSD: 1_000_000_000, DailyQuotaMicroUSD: 1})
	for range 2 {
		assertClientError(t, f.executeError(f.request(material.Plaintext, "model", false)), http.StatusTooManyRequests, "quota_exceeded")
		assertClientError(t, f.streamError(f.request(material.Plaintext, "model", true), nil), http.StatusTooManyRequests, "quota_exceeded")
	}
	got, err := f.svc.Store().GetPluginKey(context.Background(), key.ID)
	if err != nil || got.HeldAmountMicroUSD != 0 {
		t.Fatalf("held = %d err=%v", got.HeldAmountMicroUSD, err)
	}
	entries, err := f.svc.Store().ListUsage(context.Background(), store.UsageFilter{PluginKeyID: key.ID, Limit: 20})
	if err != nil || len(entries) != 4 {
		t.Fatalf("ledger rows = %d, want one rejected row per refused call (err=%v)", len(entries), err)
	}
}

func TestNestedUpstreamStatusIsPreservedAndNotTreatedAsLocalDenial(t *testing.T) {
	const upstreamBody = `{"error":{"code":"invalid_request_error","message":"bad fixture input","type":"invalid_request_error"}}`
	for _, status := range []int{http.StatusBadRequest, http.StatusTooManyRequests, http.StatusServiceUnavailable} {
		t.Run(fmt.Sprintf("status %d", status), func(t *testing.T) {
			f := newErrorFixture(t)
			key, material := f.key(service.MintKeyRequest{QuotaMicroUSD: 1_000_000_000})
			nested := func(method string, raw []byte) ([]byte, int, error) {
				if method != pluginabi.MethodHostModelExecute && method != pluginabi.MethodHostModelExecuteStream {
					return nil, 0, fmt.Errorf("unexpected host method %s", method)
				}
				// Matches the real host: a typed envelope error carrying the status.
				encoded, _ := json.Marshal(envelope{Error: &envelopeError{Code: "host_call_failed", Message: upstreamBody, HTTPStatus: status}})
				return encoded, 0, nil
			}
			oldHost := HostCall
			defer func() { HostCall = oldHost }()
			HostCall = nested
			text := f.executeError(f.request(material.Plaintext, "model", false))
			if text.status != status || text.message != upstreamBody {
				t.Fatalf("text error = %+v, want status %d with the upstream body", text, status)
			}
			if text.code == "model_not_allowed" || text.code == "limit_rejected" {
				t.Fatalf("upstream error classified as local denial: %+v", text)
			}
			stream := f.streamError(f.request(material.Plaintext, "model", true), nested)
			if stream.status != status || stream.message != upstreamBody {
				t.Fatalf("stream error = %+v, want status %d with the upstream body", stream, status)
			}
			entries, err := f.svc.Store().ListUsage(context.Background(), store.UsageFilter{PluginKeyID: key.ID, Limit: 10})
			if err != nil || len(entries) != 2 {
				t.Fatalf("ledger rows = %d err=%v", len(entries), err)
			}
			for _, entry := range entries {
				if entry.CostMicroUSD != 0 || entry.Source != service.SourceAttemptFailed {
					t.Fatalf("upstream failure must settle at zero cost as a failed attempt: %+v", entry)
				}
			}
			held, err := f.svc.Store().GetPluginKey(context.Background(), key.ID)
			if err != nil || held.HeldAmountMicroUSD != 0 {
				t.Fatalf("held = %d err=%v", held.HeldAmountMicroUSD, err)
			}
		})
	}
}

func TestNestedTransportFailuresWithTypedStatusStayGeneric(t *testing.T) {
	const transport = `Post "http://127.0.0.1:44933/v1/chat/completions": EOF`
	f := newErrorFixture(t)
	_, material := f.key(service.MintKeyRequest{QuotaMicroUSD: 1_000_000_000})
	statusStub := func(status int, message string) func(string, []byte) ([]byte, int, error) {
		return func(method string, raw []byte) ([]byte, int, error) {
			encoded, _ := json.Marshal(envelope{Error: &envelopeError{Code: "host_call_failed", Message: message, HTTPStatus: status}})
			return encoded, 0, nil
		}
	}
	oldHost := HostCall
	defer func() { HostCall = oldHost }()
	check := func(name string, status int, message string, wantStatus int, wantCode string, wantMessage string) {
		t.Run(name, func(t *testing.T) {
			stub := statusStub(status, message)
			HostCall = stub
			text := f.executeError(f.request(material.Plaintext, "model", false))
			stream := f.streamError(f.request(material.Plaintext, "model", true), stub)
			for kind, got := range map[string]wireError{"text": text, "stream": stream} {
				if got.status != wantStatus {
					t.Fatalf("%s status = %d, want %d (%q)", kind, got.status, wantStatus, got.message)
				}
				if wantMessage != "" && got.message != wantMessage {
					t.Fatalf("%s message = %q, want the upstream body", kind, got.message)
				}
				if wantCode != "" && got.body(t).Error.Code != wantCode {
					t.Fatalf("%s body = %s", kind, got.message)
				}
				if strings.Contains(got.message, "127.0.0.1") || strings.Contains(got.message, "EOF") {
					if wantMessage == "" {
						t.Fatalf("%s leaked a transport detail: %s", kind, got.message)
					}
				}
			}
		})
	}
	check("unstructured 500", http.StatusInternalServerError, transport, http.StatusInternalServerError, "internal_server_error", "")
	check("unstructured 502", http.StatusBadGateway, transport, http.StatusBadGateway, "upstream_error", "")
	check("unstructured 503 with prefix", http.StatusServiceUnavailable, "host_call_failed: "+transport, http.StatusServiceUnavailable, "upstream_error", "")
	const providerJSON = `{"error":{"code":"server_error","message":"The server had an error","type":"server_error"}}`
	check("JSON 500 body is the provider's", http.StatusInternalServerError, providerJSON, http.StatusInternalServerError, "", providerJSON)
	const bad = `{"error":{"code":"invalid_request_error","message":"bad fixture input","type":"invalid_request_error"}}`
	check("genuine 400", http.StatusBadRequest, bad, http.StatusBadRequest, "", bad)
	check("plain-text 400 is kept", http.StatusBadRequest, "unsupported parameter: foo", http.StatusBadRequest, "upstream_error", "")
}

func TestNestedJSONErrorWithoutStatusKeepsTheProviderBody(t *testing.T) {
	const body = `{"error":{"code":"model_cooldown","message":"All credentials for model m are cooling down"}}`
	f := newErrorFixture(t)
	_, material := f.key(service.MintKeyRequest{QuotaMicroUSD: 1_000_000_000})
	stub := func(method string, raw []byte) ([]byte, int, error) {
		return nil, 0, fmt.Errorf("host_call_failed: %s", body)
	}
	oldHost := HostCall
	defer func() { HostCall = oldHost }()
	HostCall = stub
	if got := f.executeError(f.request(material.Plaintext, "model", false)); got.message != body {
		t.Fatalf("text message = %q", got.message)
	}
	closed := make(chan rpcStreamCloseRequest, 1)
	HostCall = func(method string, raw []byte) ([]byte, int, error) {
		if method == pluginabi.MethodHostStreamClose {
			var closeReq rpcStreamCloseRequest
			_ = json.Unmarshal(raw, &closeReq)
			closed <- closeReq
			encoded, _ := okEnvelope(map[string]any{})
			return encoded, 0, nil
		}
		return stub(method, raw)
	}
	streamRaw, _ := json.Marshal(f.request(material.Plaintext, "model", true))
	if _, err := executeStream(streamRaw); err != nil {
		t.Fatal(err)
	}
	select {
	case closeReq := <-closed:
		if closeReq.Error != body {
			t.Fatalf("stream close error = %q", closeReq.Error)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("stream not closed")
	}
}

func TestNestedStreamStatusResponsePreservesGenuineStatus(t *testing.T) {
	f := newErrorFixture(t)
	_, material := f.key(service.MintKeyRequest{QuotaMicroUSD: 1_000_000_000})
	got := f.streamError(f.request(material.Plaintext, "model", true), func(method string, raw []byte) ([]byte, int, error) {
		switch method {
		case pluginabi.MethodHostModelExecuteStream:
			result, _ := json.Marshal(pluginapi.HostModelStreamResponse{StatusCode: http.StatusBadGateway, StreamID: "s-502"})
			return mustMarshalEnvelopeOK(result), 0, nil
		case pluginabi.MethodHostModelStreamClose:
			return mustMarshalEnvelopeOK([]byte(`{}`)), 0, nil
		}
		return nil, 0, fmt.Errorf("unexpected host method %s", method)
	})
	if got.status != http.StatusBadGateway {
		t.Fatalf("status = %d, want 502", got.status)
	}
}

func assertGenericInternal(t *testing.T, got wireError, leaked ...string) {
	t.Helper()
	if got.status != http.StatusInternalServerError {
		t.Fatalf("status = %d, want 500 (%q)", got.status, got.message)
	}
	body := got.body(t)
	if body.Error.Code != "internal_server_error" || body.Error.Type != "server_error" {
		t.Fatalf("body = %+v", body)
	}
	for _, text := range leaked {
		if strings.Contains(got.message, text) {
			t.Fatalf("internal detail %q leaked: %s", text, got.message)
		}
	}
}

func TestNestedErrorWithoutStatusIsGenericInternal(t *testing.T) {
	f := newErrorFixture(t)
	key, material := f.key(service.MintKeyRequest{QuotaMicroUSD: 1_000_000_000})
	nested := func(method string, raw []byte) ([]byte, int, error) {
		return nil, 0, fmt.Errorf("connection reset by 10.0.0.7")
	}
	oldHost := HostCall
	defer func() { HostCall = oldHost }()
	HostCall = nested
	assertGenericInternal(t, f.executeError(f.request(material.Plaintext, "model", false)), "connection reset", "10.0.0.7")
	assertGenericInternal(t, f.streamError(f.request(material.Plaintext, "model", true), nested), "connection reset", "10.0.0.7")
	entries, err := f.svc.Store().ListUsage(context.Background(), store.UsageFilter{PluginKeyID: key.ID, Limit: 10})
	if err != nil || len(entries) != 2 {
		t.Fatalf("ledger rows = %d err=%v", len(entries), err)
	}
	for _, entry := range entries {
		if entry.Source != service.SourceAttemptFailed || entry.CostMicroUSD != 0 || !strings.Contains(entry.SettlementSummary, "connection reset") {
			t.Fatalf("cause must stay in the ledger summary only: %+v", entry)
		}
	}
}

func TestStreamOpenDecodeEmptyIDAndReadFailuresAreGeneric(t *testing.T) {
	f := newErrorFixture(t)
	_, material := f.key(service.MintKeyRequest{QuotaMicroUSD: 1_000_000_000})
	respond := func(result any) func(string, []byte) ([]byte, int, error) {
		return func(method string, raw []byte) ([]byte, int, error) {
			switch method {
			case pluginabi.MethodHostModelExecuteStream:
				if result == nil {
					return mustMarshalEnvelopeOK([]byte(`"not-an-object"`)), 0, nil
				}
				encoded, _ := json.Marshal(result)
				return mustMarshalEnvelopeOK(encoded), 0, nil
			case pluginabi.MethodHostModelStreamRead:
				return nil, 0, fmt.Errorf("read tcp 10.1.2.3: broken pipe")
			case pluginabi.MethodHostModelStreamClose:
				return mustMarshalEnvelopeOK([]byte(`{}`)), 0, nil
			}
			return nil, 0, fmt.Errorf("unexpected host method %s", method)
		}
	}
	cases := map[string]func(string, []byte) ([]byte, int, error){
		"undecodable stream response": respond(nil),
		"empty stream id":             respond(pluginapi.HostModelStreamResponse{StatusCode: http.StatusOK}),
		"read failure before data":    respond(pluginapi.HostModelStreamResponse{StatusCode: http.StatusOK, StreamID: "s-1"}),
	}
	for name, stub := range cases {
		t.Run(name, func(t *testing.T) {
			got := f.streamError(f.request(material.Plaintext, "model", true), stub)
			assertGenericInternal(t, got, "10.1.2.3", "broken pipe", "not-an-object", "empty host stream id", "cannot unmarshal")
		})
	}
}

func TestPlanValidationErrorsAreGeneric400(t *testing.T) {
	f := newErrorFixture(t)
	_, material := f.key(service.MintKeyRequest{QuotaMicroUSD: 1_000_000_000})
	req := f.request(material.Plaintext, "", false)
	req.Payload = []byte(`{"max_tokens":1,"messages":[{"role":"user","content":"hi"}]}`)
	for name, got := range map[string]wireError{
		"text":   f.executeError(req),
		"stream": f.streamError(func() rpcExecutorRequest { r := req; r.Stream = true; return r }(), nil),
	} {
		if got.status != http.StatusBadRequest || got.body(t).Error.Code != "invalid_request_error" {
			t.Fatalf("%s: %+v", name, got)
		}
		if strings.Contains(got.message, "model is required") || strings.Contains(got.message, "invalid argument") {
			t.Fatalf("%s: raw detail leaked: %s", name, got.message)
		}
	}
	for _, err := range []error{
		fmt.Errorf("%w: model is required", service.ErrInvalidRequest),
		fmt.Errorf("%w: request token estimate is required", service.ErrInvalidRequest),
	} {
		got := classifyPlanError(err)
		if got.status != http.StatusBadRequest || got.code != "invalid_request_error" || strings.Contains(got.Error(), "estimate") {
			t.Fatalf("classify(%v) = %s", err, got.Error())
		}
	}
}

func TestNestedRequestTooLargeIsPreserved(t *testing.T) {
	f := newErrorFixture(t)
	_, material := f.key(service.MintKeyRequest{QuotaMicroUSD: 1_000_000_000})
	nested := func(method string, raw []byte) ([]byte, int, error) {
		encoded, _ := json.Marshal(envelope{Error: &envelopeError{Code: "host_call_failed", Message: "request body exceeds the request budget", HTTPStatus: http.StatusRequestEntityTooLarge}})
		return encoded, 0, nil
	}
	oldHost := HostCall
	defer func() { HostCall = oldHost }()
	HostCall = nested
	got := f.executeError(f.request(material.Plaintext, "model", false))
	assertClientError(t, got, http.StatusRequestEntityTooLarge, "request_too_large")
	stream := f.streamError(f.request(material.Plaintext, "model", true), nested)
	assertClientError(t, stream, http.StatusRequestEntityTooLarge, "request_too_large")
}

func TestImageAdmissionErrorsAreTypedBeforeTheUpstreamCall(t *testing.T) {
	f := newErrorFixture(t)
	ctx := context.Background()
	if err := f.svc.Store().PutPricingRule(ctx, store.PricingRule{
		ID: "img", MatchKind: store.MatchGlob, Pattern: "gpt-image-*", Priority: 60, Enabled: true,
		Price: money.PricePerMTok{BillingMode: money.BillingPerImage, PerImage: 1_000_000},
	}); err != nil {
		t.Fatal(err)
	}
	revoked, revokedMaterial := f.key(service.MintKeyRequest{Label: "revoked", QuotaMicroUSD: 1_000_000_000})
	if err := f.svc.Store().RevokePluginKey(ctx, revoked.ID); err != nil {
		t.Fatal(err)
	}
	_, allowlisted := f.key(service.MintKeyRequest{Label: "allowlisted", QuotaMicroUSD: 1_000_000_000, AllowedModels: []string{"other"}})
	_, broke := f.key(service.MintKeyRequest{Label: "broke", QuotaMicroUSD: 1})
	_, daily := f.key(service.MintKeyRequest{Label: "daily", QuotaMicroUSD: 1_000_000_000, DailyQuotaMicroUSD: 1})
	cases := []struct {
		name   string
		token  string
		status int
		code   string
	}{
		{"invalid key", revokedMaterial.Plaintext, http.StatusUnauthorized, "invalid_api_key"},
		{"not allowed", allowlisted.Plaintext, http.StatusForbidden, "model_not_allowed"},
		{"insufficient quota", broke.Plaintext, http.StatusTooManyRequests, "insufficient_quota"},
		{"daily quota", daily.Plaintext, http.StatusTooManyRequests, "quota_exceeded"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			raw, err := json.Marshal(pluginapi.RequestInterceptRequest{
				RequestID: "img-" + tc.name, SourceFormat: "openai-image", Model: "gpt-image-2", RequestedModel: "gpt-image-2",
				Headers: http.Header{"Authorization": []string{"Bearer " + tc.token}}, Body: []byte(`{"model":"gpt-image-2","prompt":"x"}`),
			})
			if err != nil {
				t.Fatal(err)
			}
			respRaw, err := interceptRequestAfterAuth(raw)
			if err != nil {
				t.Fatal(err)
			}
			var env envelope
			if err := json.Unmarshal(respRaw, &env); err != nil || !env.OK {
				t.Fatalf("envelope = %s", respRaw)
			}
			var resp pluginapi.RequestInterceptResponse
			if err := json.Unmarshal(env.Result, &resp); err != nil {
				t.Fatal(err)
			}
			if !resp.Terminate || resp.StatusCode != tc.status {
				t.Fatalf("response = terminate %v status %d, want %d", resp.Terminate, resp.StatusCode, tc.status)
			}
			var body clientBody
			if err := json.Unmarshal(resp.ResponseBody, &body); err != nil || body.Error.Code != tc.code {
				t.Fatalf("body = %s (%v)", resp.ResponseBody, err)
			}
			imageHoldsMu.Lock()
			_, held := imageHolds["img-"+tc.name]
			imageHoldsMu.Unlock()
			if held {
				t.Fatal("refused image request kept a hold")
			}
		})
	}
}

func TestInternalFailuresAreGenericServerErrors(t *testing.T) {
	rejection := internalRejection("test", fmt.Errorf("sqlite: disk I/O error at /var/lib/credit-manager"))
	if rejection.status != http.StatusInternalServerError || strings.Contains(rejection.Error(), "sqlite") || strings.Contains(rejection.Error(), "/var/lib") {
		t.Fatalf("internal rejection leaked details or wrong status: %s", rejection.Error())
	}
	if got := classifyIdentityError(fmt.Errorf("sqlite: busy")); got.status != http.StatusInternalServerError {
		t.Fatalf("storage error classified as %d", got.status)
	}
}

func TestPlanBuildErrorsAreClassifiedOnAllPaths(t *testing.T) {
	f := newErrorFixtureWithConfig(t, func(cfg *config.Config) {
		cfg.Pricing.UnknownPolicy = config.UnknownPricingDeny
		cfg.Limits.MaxTokenEstimate = 50
		cfg.Limits.DefaultOutputReserve = 10
	})
	ctx := context.Background()
	for _, rule := range []store.PricingRule{
		{ID: "priced", MatchKind: store.MatchGlob, Pattern: "priced-*", Priority: 5, Enabled: true, Price: money.PricePerMTok{Input: 1_000_000, Output: 1_000_000}},
		{ID: "off", MatchKind: store.MatchGlob, Pattern: "off-*", Priority: 50, Enabled: false, Price: money.PricePerMTok{Input: 1}},
	} {
		if err := f.svc.Store().PutPricingRule(ctx, rule); err != nil {
			t.Fatal(err)
		}
	}
	_, material := f.key(service.MintKeyRequest{QuotaMicroUSD: 1_000_000_000})
	const huge = "hi"
	request := func(model, content string, maxTokens int, stream bool) rpcExecutorRequest {
		req := f.request(material.Plaintext, model, stream)
		req.Payload = []byte(fmt.Sprintf(`{"model":%q,"max_tokens":%d,"messages":[{"role":"user","content":%q}]}`, model, maxTokens, content))
		return req
	}
	cases := []struct {
		name   string
		model  string
		tokens int
		status int
		code   string
	}{
		{"unknown pricing denied", "unpriced-model", 1, http.StatusForbidden, "model_not_allowed"},
		{"disabled", "off-model", 1, http.StatusForbidden, "model_disabled"},
		{"estimate too large", "priced-model", 1000, http.StatusRequestEntityTooLarge, "request_too_large"},
	}
	for _, tc := range cases {
		t.Run("text/"+tc.name, func(t *testing.T) {
			got := f.executeError(request(tc.model, huge, tc.tokens, false))
			assertClientError(t, got, tc.status, tc.code)
			if strings.Contains(got.message, "pricing rule") || strings.Contains(got.message, "estimate") && tc.status == http.StatusForbidden {
				t.Fatalf("raw internal message leaked: %s", got.message)
			}
		})
		t.Run("stream/"+tc.name, func(t *testing.T) {
			assertClientError(t, f.streamError(request(tc.model, huge, tc.tokens, true), nil), tc.status, tc.code)
		})
	}
}

func TestImageUnknownPricingIsClassified(t *testing.T) {
	f := newErrorFixtureWithConfig(t, func(cfg *config.Config) { cfg.Pricing.UnknownPolicy = config.UnknownPricingDeny })
	_, material := f.key(service.MintKeyRequest{QuotaMicroUSD: 1_000_000_000})
	raw, _ := json.Marshal(pluginapi.RequestInterceptRequest{
		RequestID: "img-unpriced", SourceFormat: "openai-image", Model: "gpt-image-2", RequestedModel: "gpt-image-2",
		Headers: http.Header{"Authorization": []string{"Bearer " + material.Plaintext}}, Body: []byte(`{"model":"gpt-image-2","prompt":"x"}`),
	})
	respRaw, err := interceptRequestAfterAuth(raw)
	if err != nil {
		t.Fatal(err)
	}
	var env envelope
	_ = json.Unmarshal(respRaw, &env)
	var resp pluginapi.RequestInterceptResponse
	_ = json.Unmarshal(env.Result, &resp)
	var body clientBody
	_ = json.Unmarshal(resp.ResponseBody, &body)
	if !resp.Terminate || resp.StatusCode != http.StatusForbidden || body.Error.Code != "model_not_allowed" {
		t.Fatalf("image unpriced = status %d body %s", resp.StatusCode, resp.ResponseBody)
	}
	if strings.Contains(string(resp.ResponseBody), "pricing rule") {
		t.Fatalf("raw internal message leaked: %s", resp.ResponseBody)
	}
}

func TestPlanClassificationHidesInternalFaults(t *testing.T) {
	got := classifyPlanError(fmt.Errorf("sqlite: database is locked at /var/lib/credit-manager/db"))
	if got.status != http.StatusInternalServerError || strings.Contains(got.Error(), "sqlite") || strings.Contains(got.Error(), "/var/lib") {
		t.Fatalf("internal plan fault = %s", got.Error())
	}
	if got := classifyPlanError(fmt.Errorf("wrap: %w", store.ErrModelDisabled)); got.status != http.StatusForbidden || got.code != "model_disabled" {
		t.Fatalf("disabled = %+v", got)
	}
}

// pickingHost simulates CPA's nested call: the plugin scheduler is consulted
// with the real reservation header, then the nested call fails with err.
func pickingHost(t *testing.T, pick bool, status int, message string) func(method string, raw []byte) ([]byte, int, error) {
	return func(method string, raw []byte) ([]byte, int, error) {
		if method != pluginabi.MethodHostModelExecute && method != pluginabi.MethodHostModelExecuteStream {
			return nil, 0, fmt.Errorf("unexpected host method %s", method)
		}
		var req hostModelExecutionRequest
		if err := json.Unmarshal(raw, &req); err != nil {
			t.Error(err)
		}
		if pick {
			pickRaw, _ := json.Marshal(pluginapi.SchedulerPickRequest{
				Model:      req.Model,
				Options:    pluginapi.SchedulerOptions{Headers: req.Headers, Metadata: map[string]any{pluginapi.SelectionIDMetadataKey: "sel-pick"}},
				Candidates: []pluginapi.SchedulerAuthCandidate{{ID: "auth-full", Provider: "claude", Status: "active"}},
			})
			if _, err := pickAuth(pickRaw); err != nil {
				t.Error(err)
			}
		}
		encoded, _ := json.Marshal(envelope{Error: &envelopeError{Code: "host_call_failed", Message: message, HTTPStatus: status}})
		return encoded, 0, nil
	}
}

func TestOnlyTheLocalSchedulerMarkerProducesTypedConcurrencyErrors(t *testing.T) {
	f := newErrorFixture(t)
	ctx := context.Background()
	_, material := f.key(service.MintKeyRequest{QuotaMicroUSD: 1_000_000_000})
	if err := f.svc.Store().UpsertAuthConcurrencyLimits(ctx, []store.AuthConcurrencyLimit{{Provider: "claude", AuthID: "auth-full", MaxConcurrentRequests: 1}}); err != nil {
		t.Fatal(err)
	}
	f.svc.TrackAuthCapture("occupant", "m")
	if err := f.svc.AdmitAuth(ctx, "occupant", store.AuthIdentity{Provider: "claude", AuthID: "auth-full"}); err != nil {
		t.Fatal(err)
	}
	providerBodies := []string{
		`{"error":{"message":"maximum concurrent requests reached for this organization","type":"rate_limit_error","code":"limit_rejected"}}`,
		`{"error":{"message":"limit_rejected: slow down","type":"rate_limit_error","code":"rate_limit_exceeded"}}`,
	}
	for _, body := range providerBodies {
		oldHost := HostCall
		HostCall = pickingHost(t, false, http.StatusTooManyRequests, body)
		text := f.executeError(f.request(material.Plaintext, "model", false))
		stream := f.streamError(f.request(material.Plaintext, "model", true), HostCall)
		HostCall = oldHost
		for name, got := range map[string]wireError{"text": text, "stream": stream} {
			if got.status != http.StatusTooManyRequests || got.message != body {
				t.Fatalf("%s: genuine provider 429 was rewritten: %+v", name, got)
			}
		}
	}
	// The plugin's own scheduler refusal is the only typed local denial.
	oldHost := HostCall
	HostCall = pickingHost(t, true, http.StatusTooManyRequests, "scheduler rejected candidate selection")
	text := f.executeError(f.request(material.Plaintext, "model", false))
	stream := f.streamError(f.request(material.Plaintext, "model", true), HostCall)
	HostCall = oldHost
	assertClientError(t, text, http.StatusTooManyRequests, "concurrency_limit_exceeded")
	assertClientError(t, stream, http.StatusTooManyRequests, "concurrency_limit_exceeded")
}

func TestNested413JSONBodyPassesThrough(t *testing.T) {
	f := newErrorFixture(t)
	_, material := f.key(service.MintKeyRequest{QuotaMicroUSD: 1_000_000_000})
	const upstream = `{"error":{"message":"fake upstream: body too large","type":"invalid_request_error","code":"payload_too_large"}}`
	nested := func(method string, raw []byte) ([]byte, int, error) {
		encoded, _ := json.Marshal(envelope{Error: &envelopeError{Code: "host_call_failed", Message: upstream, HTTPStatus: http.StatusRequestEntityTooLarge}})
		return encoded, 0, nil
	}
	oldHost := HostCall
	defer func() { HostCall = oldHost }()
	HostCall = nested
	if got := f.executeError(f.request(material.Plaintext, "model", false)); got.status != http.StatusRequestEntityTooLarge || got.message != upstream {
		t.Fatalf("text = %+v", got)
	}
	if stream := f.streamError(f.request(material.Plaintext, "model", true), nested); stream.status != http.StatusRequestEntityTooLarge || stream.message != upstream {
		t.Fatalf("stream = %+v", stream)
	}
}
