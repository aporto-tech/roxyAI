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
