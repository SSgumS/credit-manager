package plugin

import (
	"log"

	"github.com/yuluo688/credit-manager/internal/store"

	"github.com/router-for-me/CLIProxyAPI/v8/sdk/pluginabi"
)

// CPA's log formatter prints only known fields, so the numbers stay in the message.
func init() {
	store.ReportSlowOperation = func(message string) {
		if _, err := callHost(pluginabi.MethodHostLog, map[string]string{"level": "warn", "message": message}); err != nil {
			log.Print(message)
		}
	}
}
