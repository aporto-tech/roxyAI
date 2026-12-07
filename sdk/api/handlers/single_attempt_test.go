package handlers

import (
	"context"
	"net/http"
	"testing"
	"time"

	"github.com/router-for-me/CLIProxyAPI/v8/internal/registry"
	coreauth "github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/auth"
	sdkconfig "github.com/router-for-me/CLIProxyAPI/v8/sdk/config"
)

func TestSingleAttemptStopsInitialStreamError(t *testing.T) {
	t.Setenv("APORTO_CLIPROXY_SINGLE_ATTEMPT", "1")
	upstream := &failOnceStreamExecutor{}
	manager := coreauth.NewManager(nil, nil, nil)
	manager.SetRetryConfig(3, time.Second, 0)
	manager.RegisterExecutor(upstream)
	for _, id := range []string{"single-attempt-a", "single-attempt-b"} {
		if _, err := manager.Register(context.Background(), &coreauth.Auth{ID: id, Provider: "codex", Status: coreauth.StatusActive, Metadata: map[string]any{"refresh_token": "fixture"}}); err != nil {
			t.Fatal(err)
		}
		registry.GetGlobalRegistry().RegisterClient(id, "codex", []*registry.ModelInfo{{ID: "single-attempt-test"}})
		t.Cleanup(func() { registry.GetGlobalRegistry().UnregisterClient(id) })
	}
	handler := NewBaseAPIHandlers(&sdkconfig.SDKConfig{Streaming: sdkconfig.StreamingConfig{BootstrapRetries: 3}}, manager)
	data, _, errs := handler.ExecuteStreamWithAuthManager(context.Background(), "openai", "single-attempt-test", []byte(`{"model":"single-attempt-test"}`), "")
	if data != nil {
		for b := range data {
			t.Errorf("unexpected output %q", b)
		}
	}
	got := <-errs
	if got == nil || got.StatusCode != http.StatusUnauthorized {
		t.Fatalf("lost initial 401: %+v", got)
	}
	upstream.mu.Lock()
	defer upstream.mu.Unlock()
	if upstream.calls != 1 {
		t.Fatalf("sent %d times", upstream.calls)
	}
}
