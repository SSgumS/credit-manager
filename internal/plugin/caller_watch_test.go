package plugin

import (
	"context"
	"encoding/json"
	"net/http"
	"sync/atomic"
	"testing"
	"time"

	"github.com/yuluo688/credit-manager/internal/service"

	"github.com/router-for-me/CLIProxyAPI/v8/sdk/pluginabi"
	"github.com/router-for-me/CLIProxyAPI/v8/sdk/pluginapi"
)

const (
	doneReply        = `{"ok":true,"result":{"done":true,"reason":"closed"}}`
	liveReply        = `{"ok":true,"result":{"done":false}}`
	unsupportedReply = `{"ok":false,"error":{"code":"host_call_failed","message":"unsupported host callback host.context.done"}}`
)

// watchHost answers host.context.done with reply and counts those calls.
func watchHost(t *testing.T, reply func() string) *atomic.Int32 {
	t.Helper()
	oldHost, oldInterval := HostCall, callerWatchInterval
	t.Cleanup(func() { HostCall, callerWatchInterval = oldHost, oldInterval })
	callerWatchInterval = 5 * time.Millisecond
	calls := new(atomic.Int32)
	HostCall = func(method string, _ []byte) ([]byte, int, error) {
		if method != methodHostContextDone {
			return []byte(`{"ok":true,"result":{}}`), 0, nil
		}
		calls.Add(1)
		return []byte(reply()), 0, nil
	}
	return calls
}

func always(reply string) func() string { return func() string { return reply } }

func TestWatchCallerCancelsWhenCallerLeft(t *testing.T) {
	watchHost(t, always(doneReply))
	ctx, stop := watchCaller(context.Background(), "callback")
	defer stop()
	select {
	case <-ctx.Done():
	case <-time.After(time.Second):
		t.Fatal("context was not cancelled")
	}
}

func TestWatchCallerStopsOnUnsupportedHost(t *testing.T) {
	calls := watchHost(t, always(unsupportedReply))
	ctx, stop := watchCaller(context.Background(), "callback")
	defer stop()
	time.Sleep(60 * time.Millisecond)
	if got := calls.Load(); got != 1 || ctx.Err() != nil {
		t.Fatalf("calls=%d err=%v", got, ctx.Err())
	}
}

func TestWatchCallerWithoutCallbackID(t *testing.T) {
	calls := watchHost(t, always(doneReply))
	parent := context.Background()
	ctx, stop := watchCaller(parent, "")
	time.Sleep(30 * time.Millisecond)
	stop()
	if ctx != parent || calls.Load() != 0 {
		t.Fatalf("ctx=%v calls=%d", ctx, calls.Load())
	}
}

func TestWatchCallerStopJoinsWatcher(t *testing.T) {
	entered, release := make(chan struct{}, 1), make(chan struct{})
	calls := watchHost(t, func() string {
		select {
		case entered <- struct{}{}:
		default:
		}
		<-release
		return liveReply
	})
	_, stop := watchCaller(context.Background(), "callback")
	<-entered
	stopped := make(chan struct{})
	go func() {
		stop()
		close(stopped)
	}()
	select {
	case <-stopped:
		t.Fatal("stop returned while a callback was in flight")
	case <-time.After(30 * time.Millisecond):
	}
	close(release)
	<-stopped
	after := calls.Load()
	time.Sleep(30 * time.Millisecond)
	if calls.Load() != after {
		t.Fatal("callback after stop")
	}
}

func manage(t *testing.T, method, path, callbackID string, body []byte) pluginapi.ManagementResponse {
	t.Helper()
	raw, err := json.Marshal(rpcManagementRequest{
		ManagementRequest: pluginapi.ManagementRequest{Method: method, Path: "/v0/management/credit-manager/" + path, Body: body},
		HostCallbackID:    callbackID,
	})
	if err != nil {
		t.Fatal(err)
	}
	reply, err := HandleMethod(pluginabi.MethodManagementHandle, raw)
	if err != nil {
		t.Error(err)
	}
	var env envelope
	var response pluginapi.ManagementResponse
	if err := json.Unmarshal(reply, &env); err != nil || !env.OK {
		t.Errorf("envelope=%s err=%v", reply, err)
	} else if err := json.Unmarshal(env.Result, &response); err != nil {
		t.Error(err)
	}
	return response
}

func TestHandleManagementReleasesWaitingRead(t *testing.T) {
	configureSchedulerTestService(t, "")
	watchHost(t, always(doneReply))
	held, err := service.Current().Store().DB().Conn(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	defer held.Close()
	finished := make(chan pluginapi.ManagementResponse, 1)
	go func() { finished <- manage(t, http.MethodGet, "usage", "callback", nil) }()
	select {
	case response := <-finished:
		if response.StatusCode != http.StatusServiceUnavailable || response.Headers.Get("Cache-Control") != "no-store" {
			t.Fatalf("response=%d %v %s", response.StatusCode, response.Headers, response.Body)
		}
	case <-time.After(time.Second):
		_ = held.Close()
		t.Fatal("read still waiting for the held connection")
	}
}

func TestHandleManagementUnchangedOnOldHost(t *testing.T) {
	configureSchedulerTestService(t, "")
	calls := watchHost(t, always(unsupportedReply))
	want := manage(t, http.MethodGet, "callers", "", nil)
	held, err := service.Current().Store().DB().Conn(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	finished := make(chan pluginapi.ManagementResponse, 1)
	go func() { finished <- manage(t, http.MethodGet, "callers", "callback", nil) }()
	time.Sleep(60 * time.Millisecond)
	if err := held.Close(); err != nil {
		t.Fatal(err)
	}
	got := <-finished
	if got.StatusCode != want.StatusCode || string(got.Body) != string(want.Body) || calls.Load() != 1 {
		t.Fatalf("got=%d %s want=%d %s calls=%d", got.StatusCode, got.Body, want.StatusCode, want.Body, calls.Load())
	}
}

func TestHandleManagementNeverCancelsWrites(t *testing.T) {
	configureSchedulerTestService(t, "")
	calls := watchHost(t, always(doneReply))
	held, err := service.Current().Store().DB().Conn(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	finished := make(chan pluginapi.ManagementResponse, 1)
	go func() {
		finished <- manage(t, http.MethodPost, "callers", "callback", []byte(`{"id":"departed"}`))
	}()
	time.Sleep(60 * time.Millisecond)
	if err := held.Close(); err != nil {
		t.Fatal(err)
	}
	if response := <-finished; response.StatusCode != http.StatusOK {
		t.Fatalf("response=%d %s", response.StatusCode, response.Body)
	}
	if _, err := service.Current().Store().GetCaller(context.Background(), "departed"); err != nil {
		t.Fatal(err)
	}
	if calls.Load() != 0 {
		t.Fatalf("host.context.done calls=%d", calls.Load())
	}
}
