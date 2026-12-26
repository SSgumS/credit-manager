package management

import (
	"net/http"
	"testing"

	"github.com/yuluo688/credit-manager/internal/service"

	"github.com/router-for-me/CLIProxyAPI/v8/sdk/pluginapi"
)

// Every registered route is checked so a new one is not cancellable by default.
func TestStopsWithCallerAllowlist(t *testing.T) {
	const resources = "/v0/resource/plugins/" + service.PluginID
	allowed := map[string]bool{resources + "/lookup/data": true}
	for _, path := range []string{
		"overview", "callers", "keys", "pricing", "pricing/unpriced-backends", "usage", "usage/summary", "audit", "balance",
		"auth-quotas", "auth-quotas/routing", "auth-quotas/warmup/settings",
	} {
		allowed["/v0/management/credit-manager/"+path] = true
	}
	matched := 0
	check := func(method, path string) {
		want := method == http.MethodGet && allowed[path]
		if got := StopsWithCaller(pluginapi.ManagementRequest{Method: method, Path: path}); got != want {
			t.Errorf("StopsWithCaller(%s %s) = %v, want %v", method, path, got, want)
		}
		if want {
			matched++
		}
	}
	for _, route := range Routes() {
		check(route.Method, "/v0/management/"+route.Path)
	}
	for _, resource := range Resources() {
		check(http.MethodGet, resources+resource.Path)
		check(http.MethodPost, resources+resource.Path)
	}
	if matched != len(allowed) {
		t.Fatalf("matched %d of %d allowed routes", matched, len(allowed))
	}
}
