package api

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/router-for-me/CLIProxyAPI/v8/internal/dialogaccount"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/registry"
	"github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/auth"
	coreexecutor "github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/executor"
	"github.com/stretchr/testify/require"
)

type dialogCaptureExecutor struct {
	codexSearchCaptureExecutor
	matched, missing atomic.Int32
	expected         string
}

func (e *dialogCaptureExecutor) Identifier() string { return "claude" }
func (e *dialogCaptureExecutor) record(ctx context.Context, opts coreexecutor.Options) error {
	if dialogaccount.Expected(ctx) == e.expected && opts.Headers.Get(dialogaccount.Header) == "" {
		e.matched.Add(1)
	} else {
		e.missing.Add(1)
	}
	return errors.New("stop at local test executor")
}
func (e *dialogCaptureExecutor) Execute(ctx context.Context, _ *auth.Auth, _ coreexecutor.Request, opts coreexecutor.Options) (coreexecutor.Response, error) {
	return coreexecutor.Response{}, e.record(ctx, opts)
}
func (e *dialogCaptureExecutor) ExecuteStream(ctx context.Context, _ *auth.Auth, _ coreexecutor.Request, opts coreexecutor.Options) (*coreexecutor.StreamResult, error) {
	return nil, e.record(ctx, opts)
}

func TestDialogAccountRoutes(t *testing.T) {
	pin := strings.Repeat("a", 64)
	t.Setenv(dialogaccount.Env, pin)
	for _, path := range []string{"chat/completions", "messages", "responses"} {
		for _, stream := range []bool{false, true} {
			t.Run(fmt.Sprintf("%s/stream=%t", path, stream), func(t *testing.T) {
				s := newTestServer(t)
				e := &dialogCaptureExecutor{expected: pin}
				m := s.handlers.AuthManager
				m.RegisterExecutor(e)
				credential := &auth.Auth{ID: "dialog-local", Provider: "claude", Status: auth.StatusActive, Metadata: map[string]any{"access_token": "synthetic"}}
				_, err := m.Register(t.Context(), credential)
				require.NoError(t, err)
				reg := registry.GetGlobalRegistry()
				reg.RegisterClient(credential.ID, "claude", []*registry.ModelInfo{{ID: "claude-sonnet-5.5"}})
				t.Cleanup(func() { reg.UnregisterClient(credential.ID) })
				input := `"messages":[{"role":"user","content":"test"}]`
				if path == "responses" {
					input = `"input":"test"`
				}
				body := fmt.Sprintf(`{"model":"claude-sonnet-5.5",%s,"max_tokens":20,"stream":%t}`, input, stream)
				for _, header := range []string{"", strings.Repeat("b", 64), pin} {
					r := httptest.NewRequest(http.MethodPost, "/v1/owned/"+path, strings.NewReader(body))
					r.Header.Set("Authorization", "Bearer test-key")
					r.Header.Set("Content-Type", "application/json")
					r.Header.Set(dialogaccount.Header, header)
					w := httptest.NewRecorder()
					s.engine.ServeHTTP(w, r)
					if header != pin {
						require.Equal(t, 503, w.Code)
						require.Zero(t, e.matched.Load())
					} else {
						require.Positive(t, e.matched.Load(), "status %d", w.Code)
					}
					require.Zero(t, e.missing.Load())
				}
			})
		}
	}
}
