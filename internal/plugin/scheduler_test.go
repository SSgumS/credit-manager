package plugin

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"strings"
	"testing"

	"github.com/yuluo688/credit-manager/internal/service"

	"github.com/router-for-me/CLIProxyAPI/v8/sdk/pluginabi"
	"github.com/router-for-me/CLIProxyAPI/v8/sdk/pluginapi"
)

func configureSchedulerTestService(t *testing.T, extraYAML string) {
	t.Helper()
	service.Shutdown()
	yaml := "data_dir: \"" + strings.ReplaceAll(t.TempDir(), "\\", "\\\\") + "\"\n" + extraYAML
	if err := service.Configure(context.Background(), []byte(yaml)); err != nil {
		t.Fatalf("configure service: %v", err)
	}
	t.Cleanup(service.Shutdown)
}

func schedulerPickRequestBody(model, reservation string, extraHeaders map[string][]string, candidates ...pluginapi.SchedulerAuthCandidate) []byte {
	headers := map[string][]string{}
	for k, v := range extraHeaders {
		headers[k] = v
	}
	if reservation != "" {
		headers[reservationHeader] = []string{reservation}
	}
	body, err := json.Marshal(pluginapi.SchedulerPickRequest{
		Model:      model,
		Options:    pluginapi.SchedulerOptions{Headers: headers},
		Candidates: candidates,
	})
	if err != nil {
		panic(err)
	}
	return body
}

func claudeCandidate(id string) pluginapi.SchedulerAuthCandidate {
	return pluginapi.SchedulerAuthCandidate{ID: id, Provider: "claude", Status: "active"}
}

func TestCallHostErrorCarriesHTTPStatus(t *testing.T) {
	old := HostCall
	t.Cleanup(func() { HostCall = old })
	HostCall = func(method string, payload []byte) ([]byte, int, error) {
		return []byte(`{"ok":false,"error":{"code":"host_call_failed","message":"request terminated by plugin","http_status":413}}`), 0, nil
	}
	_, err := callHost("test.method", map[string]string{})
	if err == nil {
		t.Fatal("expected error")
	}
	status, ok := hostCallHTTPStatus(err)
	if !ok || status != http.StatusRequestEntityTooLarge {
		t.Fatalf("hostCallHTTPStatus = %d,%t; err=%v", status, ok, err)
	}
	var hce *hostCallError
	if !errors.As(err, &hce) {
		t.Fatalf("error type %T, want *hostCallError", err)
	}
}

func TestErrorEnvelopeWithStatus(t *testing.T) {
	raw := errorEnvelopeWithStatus("request_too_large", "too big", http.StatusRequestEntityTooLarge)
	var env envelope
	if err := json.Unmarshal(raw, &env); err != nil {
		t.Fatalf("decode: %v", err)
	}
	if env.OK || env.Error == nil {
		t.Fatalf("expected error envelope: %s", raw)
	}
	if env.Error.HTTPStatus != http.StatusRequestEntityTooLarge {
		t.Fatalf("http_status = %d", env.Error.HTTPStatus)
	}
	if env.Error.Code != "request_too_large" {
		t.Fatalf("code = %q", env.Error.Code)
	}
}

func TestClosePluginStreamErrorDetail(t *testing.T) {
	old := HostCall
	t.Cleanup(func() { HostCall = old })
	var gotMethod string
	var gotPayload []byte
	HostCall = func(method string, payload []byte) ([]byte, int, error) {
		gotMethod, gotPayload = method, payload
		return []byte(`{"ok":true,"result":{}}`), 0, nil
	}
	closePluginStreamError("stream-1", &hostCallError{Code: "host_call_failed", Message: "too big", HTTPStatus: http.StatusRequestEntityTooLarge})
	if gotMethod != pluginabi.MethodHostStreamClose {
		t.Fatalf("method = %q", gotMethod)
	}
	var req struct {
		Error       string           `json:"error"`
		ErrorDetail *pluginabi.Error `json:"error_detail"`
	}
	if err := json.Unmarshal(gotPayload, &req); err != nil {
		t.Fatalf("decode close payload: %v", err)
	}
	if req.ErrorDetail == nil {
		t.Fatalf("missing error_detail: %s", gotPayload)
	}
	if req.ErrorDetail.HTTPStatus != http.StatusRequestEntityTooLarge {
		t.Fatalf("error_detail.http_status = %d", req.ErrorDetail.HTTPStatus)
	}
}
