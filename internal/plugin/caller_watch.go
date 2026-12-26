package plugin

import (
	"context"
	"encoding/json"
	"time"
)

// The SDK pinned in go.mod (v8.0.47) predates this host method.
const methodHostContextDone = "host.context.done"

var callerWatchInterval = time.Second

// watchCaller cancels the returned context once the host reports that the
// caller has left. It polls because host.context.wait would park an OS thread
// for the whole request. stop returns only after the watcher has exited.
func watchCaller(parent context.Context, callbackID string) (context.Context, func()) {
	if callbackID == "" {
		return parent, func() {}
	}
	ctx, cancel := context.WithCancel(parent)
	ticker := time.NewTicker(callerWatchInterval)
	finished := make(chan struct{})
	go func() {
		defer close(finished)
		defer ticker.Stop()
		for {
			select {
			case <-ctx.Done():
				return
			case <-ticker.C:
			}
			raw, err := callHost(methodHostContextDone, map[string]string{"host_callback_id": callbackID})
			if err != nil {
				// Hosts older than v8.1.8 lack the method.
				return
			}
			var state struct {
				Done bool `json:"done"`
			}
			if err := json.Unmarshal(raw, &state); err != nil {
				return
			}
			if state.Done {
				cancel()
				return
			}
		}
	}()
	return ctx, func() {
		cancel()
		<-finished
	}
}
