package plugin

import (
	"bytes"
	"encoding/json"
	"errors"
	"log"
	"os"
	"strings"
	"testing"

	"github.com/yuluo688/credit-manager/internal/store"

	"github.com/router-for-me/CLIProxyAPI/v8/sdk/pluginabi"
)

func TestSlowOperationIsSentToHostLog(t *testing.T) {
	oldHost := HostCall
	t.Cleanup(func() { HostCall = oldHost })
	var method string
	var payload struct {
		Level   string `json:"level"`
		Message string `json:"message"`
	}
	HostCall = func(m string, raw []byte) ([]byte, int, error) {
		method = m
		if err := json.Unmarshal(raw, &payload); err != nil {
			t.Fatal(err)
		}
		return []byte(`{"ok":true,"result":{}}`), 0, nil
	}
	store.ReportSlowOperation("slow message")
	if method != pluginabi.MethodHostLog || payload.Level != "warn" || payload.Message != "slow message" {
		t.Fatalf("method=%q payload=%+v", method, payload)
	}
}

func TestSlowOperationFallsBackToProcessLog(t *testing.T) {
	oldHost := HostCall
	var output bytes.Buffer
	log.SetOutput(&output)
	t.Cleanup(func() {
		HostCall = oldHost
		log.SetOutput(os.Stderr)
	})
	HostCall = func(string, []byte) ([]byte, int, error) { return nil, 1, errors.New("host unavailable") }
	store.ReportSlowOperation("slow message")
	if !strings.Contains(output.String(), "slow message") {
		t.Fatalf("fallback log = %q", output.String())
	}
}
