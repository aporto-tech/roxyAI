package executor

import (
	"context"
	"crypto/sha256"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/gin-gonic/gin"
	claudeauth "github.com/router-for-me/CLIProxyAPI/v8/internal/auth/claude"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/config"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/dialogaccount"
	cliproxyauth "github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/auth"
	"github.com/stretchr/testify/require"
)

func TestClaudeDialogAccount(t *testing.T) {
	const id = "aaaaaaaa-aaaa-4aaa-8aaa-aaaaaaaaaaaa"
	pin := fmt.Sprintf("%x", sha256.Sum256([]byte(id)))
	t.Setenv(dialogaccount.Env, pin)
	engine := gin.New()
	var ctx context.Context
	engine.POST("/v1/owned/chat/completions", dialogaccount.Require, func(c *gin.Context) {
		require.Empty(t, c.GetHeader(dialogaccount.Header))
		ctx = dialogaccount.Inherit(t.Context(), c.Request.Context())
		c.Status(204)
	})
	for _, h := range [][]string{nil, {pin, pin}, {strings.Repeat("b", 64)}, {pin}} {
		r := httptest.NewRequest("POST", "/v1/owned/chat/completions", nil)
		r.Header[dialogaccount.Header] = h
		w := httptest.NewRecorder()
		engine.ServeHTTP(w, r)
		if len(h) == 1 && h[0] == pin {
			require.Equal(t, 204, w.Code)
		} else {
			require.Equal(t, 503, w.Code)
			require.Nil(t, ctx)
		}
	}
	require.Equal(t, pin, dialogaccount.Expected(ctx))
	e := NewClaudeExecutor(&config.Config{})
	auth := &cliproxyauth.Auth{Provider: "claude", Metadata: map[string]any{"account_uuid": id}}
	calls, checks := 0, 0
	client := &http.Client{Transport: claudeFingerprintRoundTripperFunc(func(r *http.Request) (*http.Response, error) {
		calls++
		require.Nil(t, r.GetBody)
		return &http.Response{StatusCode: 200, Body: io.NopCloser(strings.NewReader("")), Request: r}, nil
	})}
	for _, tc := range []struct {
		name, profile string
		allowed       bool
	}{
		{"first", id, true}, {"rotated-other", "bbbbbbbb-bbbb-4bbb-8bbb-bbbbbbbbbbbb", false},
		{"empty", "", false}, {"denied", "", false}, {"setup", id, false}, {"override", id, false},
		{"duplicate", id, false}, {"wrong-host", id, false}, {"refreshed-same", id, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			token := "sk-ant-oat-test-" + tc.name
			auth.Metadata["access_token"] = token
			auth.Metadata["is_setup_token"] = tc.name == "setup"
			e.oauthProfileFetcher = func(_ context.Context, a *cliproxyauth.Auth, bearer string) (*claudeauth.OAuthProfile, error) {
				checks++
				require.Same(t, auth, a)
				require.Equal(t, token, bearer)
				if tc.name == "denied" {
					return nil, errors.New("status 403")
				}
				p := &claudeauth.OAuthProfile{}
				p.Account.UUID = tc.profile
				return p, nil
			}
			req, err := http.NewRequestWithContext(ctx, "POST", "https://api.anthropic.com/v1/messages", strings.NewReader("synthetic"))
			require.NoError(t, err)
			req.Header.Set("Authorization", "Bearer "+token)
			switch tc.name {
			case "override":
				req.Header.Set("Authorization", "Bearer replaced")
			case "duplicate":
				req.Header["authorization"] = []string{"Bearer replaced"}
			case "wrong-host":
				req.URL.Host = "elsewhere.invalid"
			}
			before := calls
			resp, err := e.doClaudeUpstreamRequest(client, req, auth)
			if tc.allowed {
				require.NoError(t, err)
				require.NoError(t, resp.Body.Close())
				require.Equal(t, before+1, calls)
			} else {
				require.ErrorContains(t, err, "dialog_owner_unavailable")
				require.Nil(t, resp)
				require.Equal(t, before, calls)
			}
		})
	}
	require.Equal(t, 5, checks)
	require.Equal(t, 2, calls)
}
