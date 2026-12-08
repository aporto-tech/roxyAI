package api

import (
	"context"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/gin-gonic/gin"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/logging"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/runtime/executor/helps"
	"github.com/router-for-me/CLIProxyAPI/v8/sdk/api/handlers"
	"github.com/stretchr/testify/require"
)

type partialIngressBody struct{ io.Reader }

func (b partialIngressBody) Close() error { return nil }

type canceledIngressRead struct{}

func (canceledIngressRead) Read([]byte) (int, error) { return 0, context.Canceled }

func TestFlashIngressMiddlewarePreservesBodyAndScope(t *testing.T) {
	const key = "X-Aporto-Flash-JSON-Guard"
	for _, tc := range []struct {
		name, path      string
		marker          []string
		scoped, partial bool
	}{
		{"chat", "/v1/chat/completions", []string{"early-v1"}, true, false},
		{"responses", "/v1/responses", []string{"early-v1"}, true, false},
		{"partial", "/v1/responses", []string{"early-v1"}, true, true},
		{"wrong", "/v1/chat/completions", []string{"wrong"}, false, false},
		{"duplicate", "/v1/chat/completions", []string{"early-v1", "early-v1"}, false, false},
		{"absent", "/v1/chat/completions", nil, false, false},
		{"other route", "/v1/messages", []string{"early-v1"}, false, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			req := httptest.NewRequest(http.MethodPost, tc.path, strings.NewReader("abcd"))
			for _, v := range tc.marker {
				req.Header.Add(key, v)
			}
			if tc.scoped && !helps.DevinFlashGuardMatches(req.Header) {
				t.Skip("requires synthetic channel digest linked at test time")
			}
			if tc.partial {
				req.Body = partialIngressBody{io.MultiReader(strings.NewReader("ab"), canceledIngressRead{})}
			}
			engine := gin.New()
			engine.Use(logging.GinLogrusLogger())
			engine.Use((*Server)(nil).maxRequestBodyBytesMiddleware())
			engine.POST(tc.path, func(c *gin.Context) {
				require.Equal(t, tc.scoped, logging.GinFlashIngress(c) != nil)
				body, err := handlers.ReadRequestBody(c)
				if tc.partial {
					require.True(t, errors.Is(err, context.Canceled))
					require.Nil(t, body)
					c.Status(400)
					return
				}
				require.NoError(t, err)
				require.Equal(t, "abcd", string(body))
				c.Status(200)
			})
			w := httptest.NewRecorder()
			wrapUnconsumedRequestBodyHandler(engine).ServeHTTP(w, req)
			if tc.partial {
				require.Equal(t, 400, w.Code)
			} else {
				require.Equal(t, 200, w.Code)
			}
			for _, v := range w.Header() {
				for _, s := range v {
					require.NotContains(t, s, "early-v1")
				}
			}
		})
	}
}

func TestUploadTimingHeaderIsConsumedBeforeHandlers(t *testing.T) {
	t.Setenv("CLIPROXY_UPLOAD_TIMING", "1")
	for _, h2 := range []bool{false, true} {
		engine := gin.New()
		engine.Use((*Server)(nil).maxRequestBodyBytesMiddleware())
		for _, path := range []string{"/v1/chat/completions", "/v1/responses", "/v1/messages"} {
			engine.POST(path, func(c *gin.Context) {
				if h2 != (c.Request.ProtoMajor == 2) || c.Request.Header.Get("X-Aporto-Upload-Attempt") != "" {
					t.Error("unexpected protocol or leaked attempt header")
				}
				tracker := c.Request.Body.(*requestBodyTracker)
				if tracker.upload == nil {
					t.Error("missing observer")
					c.Status(500)
					return
				}
				data, err := io.ReadAll(tracker)
				if err != nil || !strings.Contains(tracker.upload.Summary("test"), "complete=true") {
					t.Error("incomplete body")
				}
				c.Data(200, "application/json", data)
			})
		}
		server := httptest.NewUnstartedServer(engine)
		server.EnableHTTP2 = h2
		server.StartTLS()
		t.Cleanup(server.Close)
		for _, path := range []string{"/v1/chat/completions", "/v1/responses", "/v1/messages"} {
			for _, payload := range []string{`{"stream":true}`, `{"stream":false}`} {
				req, err := http.NewRequest(http.MethodPost, server.URL+path, strings.NewReader(payload))
				require.NoError(t, err)
				req.Header.Set("X-Aporto-Upload-Attempt", "0123456789abcdef0123456789abcdef")
				res, err := server.Client().Do(req)
				require.NoError(t, err)
				got, err := io.ReadAll(res.Body)
				require.NoError(t, err)
				require.NoError(t, res.Body.Close())
				require.Equal(t, http.StatusOK, res.StatusCode)
				require.Equal(t, payload, string(got))
			}
		}
	}
}
