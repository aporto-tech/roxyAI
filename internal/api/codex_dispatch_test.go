package api

import (
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"

	"github.com/MoeForge/moego/json"
	"github.com/gin-gonic/gin"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/config"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/registry"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/runtime/executor"
	"github.com/router-for-me/CLIProxyAPI/v8/sdk/api/handlers"
	"github.com/router-for-me/CLIProxyAPI/v8/sdk/api/handlers/openai"
	"github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/auth"
	"github.com/router-for-me/CLIProxyAPI/v8/sdk/uploadtiming"
	log "github.com/sirupsen/logrus"
	"github.com/stretchr/testify/require"
)

type auditHook struct {
	mu      sync.Mutex
	records []string
}

func (*auditHook) Levels() []log.Level { return []log.Level{log.InfoLevel} }
func (h *auditHook) Fire(e *log.Entry) error {
	if data, ok := strings.CutPrefix(e.Message, "codex_dispatch_audit "); ok {
		h.mu.Lock()
		defer h.mu.Unlock()
		h.records = append(h.records, data)
	}
	return nil
}

type auditTransport struct {
	mu         sync.Mutex
	first      int
	recipients []string
	badHeader  bool
}

func (w *auditTransport) RoundTripperFor(*auth.Auth) http.RoundTripper { return w }
func (w *auditTransport) RoundTrip(r *http.Request) (*http.Response, error) {
	w.mu.Lock()
	defer w.mu.Unlock()
	w.recipients = append(w.recipients, r.Header.Get("Authorization"))
	if r.Header.Get(uploadtiming.Header) != "" || (r.Header.Get("Content-Encoding") == "zstd") != (w.first == 415 && len(w.recipients) == 1) {
		w.badHeader = true
	}
	status := 200
	body := "data: " + `{"type":"response.completed","response":{"id":"resp_mock","model":"gpt-6.1-terra","status":"completed","output":[],"usage":{"input_tokens":1,"output_tokens":1,"total_tokens":2}}}` + "\n\n"
	if len(w.recipients) == 1 && w.first != 0 {
		status = w.first
		body = `{"error":{"message":"temporary failure"}}`
	}
	return &http.Response{StatusCode: status, Header: http.Header{"Content-Type": {"text/event-stream"}}, Body: io.NopCloser(strings.NewReader(body)), Request: r}, nil
}

func TestCodexDispatchAudit(t *testing.T) {
	const tag = "0123456789abcdef0123456789abcdef"
	const model = "gpt-6.1-terra"
	t.Setenv("CLIPROXY_UPLOAD_TIMING", "0")
	for _, stream := range []bool{false, true} {
		for _, tc := range []struct {
			name                     string
			first                    int
			single, reject, disabled bool
			expected                 []string
		}{
			{"off", 503, false, false, true, []string{"a", "b"}},
			{"retry", 503, false, false, false, []string{"a", "b"}},
			{"chat", 503, false, false, false, []string{"a", "b"}},
			{"unmapped", 503, false, false, false, []string{"a", "b"}},
			{"compression", 415, false, false, false, []string{"a", "a"}},
			{"single", 503, true, false, false, []string{"a"}},
			{"preflight", 0, false, true, false, nil},
		} {
			t.Run(fmt.Sprintf("%s/stream=%t", tc.name, stream), func(t *testing.T) {
				t.Setenv("APORTO_CODEX_DISPATCH_AUDIT", map[bool]string{true: "0", false: "1"}[tc.disabled])
				t.Setenv("APORTO_CLIPROXY_SINGLE_ATTEMPT", map[bool]string{true: "1", false: "0"}[tc.single])
				hook := new(auditHook)
				logger := log.StandardLogger()
				saved := logger.ReplaceHooks(make(log.LevelHooks))
				logger.AddHook(hook)
				t.Cleanup(func() { logger.ReplaceHooks(saved) })
				cfg := &config.Config{}
				cfg.Codex.UpstreamRequestCompression = tc.first == 415
				m := auth.NewManager(nil, &auth.FillFirstSelector{}, nil)
				wire := &auditTransport{first: tc.first}
				m.SetRoundTripperProvider(wire)
				m.RegisterExecutor(executor.NewCodexAutoExecutor(cfg))
				var aliases []string
				for i, suffix := range []string{"a", "b"} {
					id := "private-fixture-" + suffix
					a := &auth.Auth{ID: id, Provider: "codex", Status: auth.StatusActive, Attributes: map[string]string{"api_key": id, "base_url": "http://127.0.0.1:1"}}
					if tc.first == 415 {
						a.Attributes = nil
						a.Metadata = map[string]any{"access_token": id}
					}
					reg := registry.GetGlobalRegistry()
					reg.RegisterClient(id, "codex", []*registry.ModelInfo{{ID: model}})
					t.Cleanup(func() { reg.UnregisterClient(id) })
					aliases = append(aliases, fmt.Sprintf("%s=auth-%03d", a.EnsureIndex(), i+1))
					_, err := m.Register(t.Context(), a)
					require.NoError(t, err)
				}
				t.Setenv("APORTO_CODEX_AUTH_ALIASES", strings.Join(aliases, ","))
				if tc.name == "unmapped" {
					t.Setenv("APORTO_CODEX_AUTH_ALIASES", aliases[0])
				}
				engine := gin.New()
				engine.Use((*Server)(nil).maxRequestBodyBytesMiddleware())
				base := handlers.NewBaseAPIHandlers(&cfg.SDKConfig, m)
				path := "/v1/responses"
				engine.POST(path, openai.NewOpenAIResponsesAPIHandler(base).Responses)
				extra := ""
				if tc.reject {
					extra = `,"previous_response_id":"resp_previous"`
				}
				data := fmt.Sprintf(`{"model":%q,"stream":%t,"input":"%s"%s}`, model, stream, strings.Repeat("synthetic-body", 500), extra)
				if tc.name == "chat" {
					path = "/v1/chat/completions"
					engine.POST(path, openai.NewOpenAIAPIHandler(base).ChatCompletions)
					data = fmt.Sprintf(`{"model":%q,"stream":%t,"messages":[{"role":"user","content":"synthetic-body"}]}`, model, stream)
				}
				req := httptest.NewRequest(http.MethodPost, path, strings.NewReader(data))
				req.Header.Set(uploadtiming.Header, tag)
				rec := httptest.NewRecorder()
				engine.ServeHTTP(rec, req)
				wire.mu.Lock()
				defer wire.mu.Unlock()
				require.False(t, wire.badHeader)
				require.Len(t, wire.recipients, len(tc.expected))
				for i, suffix := range tc.expected {
					require.Equal(t, "Bearer private-fixture-"+suffix, wire.recipients[i])
				}
				require.NotContains(t, rec.Body.String(), tag)
				if tc.reject {
					require.Equal(t, http.StatusBadRequest, rec.Code)
					require.Contains(t, rec.Body.String(), "previous_response_not_found")
				} else if !tc.single {
					require.Equal(t, 200, rec.Code)
				}
				hook.mu.Lock()
				defer hook.mu.Unlock()
				if tc.disabled {
					require.Empty(t, hook.records)
					return
				}
				require.Len(t, hook.records, 1)
				raw := hook.records[0]
				for _, v := range []string{"private-fixture", "synthetic-body", "Bearer", strings.Split(aliases[0], "=")[0], strings.Split(aliases[1], "=")[0]} {
					require.NotContains(t, raw, v)
				}
				var row struct {
					ID       string `json:"dispatch_id"`
					Complete bool   `json:"complete"`
					Total    int    `json:"total_calls"`
					HTTP     int    `json:"http_status"`
					Calls    []struct {
						Seq    int    `json:"seq"`
						Auth   string `json:"auth_id"`
						Status int    `json:"status"`
					} `json:"calls"`
				}
				require.NoError(t, json.Unmarshal([]byte(raw), &row))
				require.Equal(t, tag, row.ID)
				require.Equal(t, rec.Code, row.HTTP)
				if tc.name == "unmapped" {
					require.False(t, row.Complete)
					require.Nil(t, row.Calls)
					require.Zero(t, row.Total)
					return
				}
				require.True(t, row.Complete)
				require.Equal(t, len(tc.expected), row.Total)
				require.Len(t, row.Calls, len(tc.expected))
				for i, call := range row.Calls {
					require.Equal(t, i+1, call.Seq)
					require.Equal(t, map[string]string{"a": "auth-001", "b": "auth-002"}[tc.expected[i]], call.Auth)
					want := 200
					if i == 0 {
						want = tc.first
					}
					require.Equal(t, want, call.Status)
				}
			})
		}
	}
}
