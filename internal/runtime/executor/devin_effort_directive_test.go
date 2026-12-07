package executor

import (
	"bytes"
	"context"
	"fmt"
	"io"
	"net/http"
	"testing"

	"github.com/router-for-me/CLIProxyAPI/v8/internal/config"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/runtime/executor/helps"
	_ "github.com/router-for-me/CLIProxyAPI/v8/internal/translator/interactions/claude"
	cliproxyauth "github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/auth"
	cliproxyexecutor "github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/executor"
	sdktranslator "github.com/router-for-me/CLIProxyAPI/v8/sdk/translator"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestDevinExecutorUsesClaudeEffortDirective(t *testing.T) {
	const model = "devin/claude-opus-5-5"
	const topLevelOnly = `{"model":"` + model + `","max_tokens":1024,"thinking":{"type":"adaptive"},"output_config":{"effort":"low"},` +
		`"messages":[{"role":"user","content":"hi"}]}`
	const withDirectives = `{"model":"` + model + `","max_tokens":1024,"thinking":{"type":"adaptive"},"output_config":{"effort":"low"},` +
		`"messages":[{"role":"system","content":[],"output_config":{"effort":"medium"}},{"role":"user","content":"first"},` +
		`{"role":"assistant","content":"ok"},{"role":"system","content":[],"output_config":{"effort":"high"}},{"role":"user","content":"hi"}]}`
	const disabledWithDirective = `{"model":"` + model + `","max_tokens":1024,"thinking":{"type":"disabled"},` +
		`"messages":[{"role":"system","content":[],"output_config":{"effort":"high"}},{"role":"user","content":"hi"}]}`

	wantLow := helps.ResolveDevinChatModelUID(model, "low", 0)
	wantMedium := helps.ResolveDevinChatModelUID(model, "medium", 0)
	wantNone := helps.ResolveDevinChatModelUID(model, "none", 0)
	wantHigh := helps.ResolveDevinChatModelUID(model, "high", 0)
	if wantLow == wantHigh || wantNone == wantHigh || wantMedium == wantHigh {
		t.Fatalf("fixture model does not separate low %q, medium %q, none %q and high %q", wantLow, wantMedium, wantNone, wantHigh)
	}

	exec := NewDevinExecutor(&config.Config{})
	auth := &cliproxyauth.Auth{ID: "devin-effort-directive", Provider: "devin", Attributes: map[string]string{"api_key": "test-key"}}
	opts := cliproxyexecutor.Options{SourceFormat: sdktranslator.FormatClaude}
	for _, tc := range []struct {
		name    string
		model   string
		payload string
		want    string
	}{
		{name: "top-level effort only", model: model, payload: topLevelOnly, want: wantLow},
		{name: "last directive wins over the top-level placeholder", model: model, payload: withDirectives, want: wantHigh},
		{name: "model suffix wins over directive", model: model + "(medium)", payload: withDirectives, want: wantMedium},
		{name: "disabled thinking keeps a historical directive from selecting a variant", model: model, payload: disabledWithDirective, want: wantNone},
	} {
		t.Run(tc.name, func(t *testing.T) {
			req := cliproxyexecutor.Request{Model: tc.model, Payload: []byte(tc.payload)}
			_, chatModelUID, _, err := exec.prepareDevinHTTPRequest(context.Background(), auth, req, opts)
			if err != nil {
				t.Fatalf("prepareDevinHTTPRequest: %v", err)
			}
			if chatModelUID != tc.want {
				t.Fatalf("chat model uid = %q, want %q", chatModelUID, tc.want)
			}
		})
	}
}

func TestDevinGPTClaudeEffortDirectiveOnWire(t *testing.T) {
	for _, streaming := range []bool{false, true} {
		for _, tc := range []struct {
			name, model, top, directives, thinking, other, want string
			refuse                                              bool
		}{
			{name: "last directive supersedes cache placeholder", model: "devin/gpt-6-2-astra", top: "low", directives: `{"role":"system","content":[],"output_config":{"effort":"medium"}},{"role":"user","content":"first"},{"role":"assistant","content":"ok"},{"role":"system","content":[],"output_config":{"effort":"high"}},`, thinking: "adaptive", want: "gpt-6-2-astra-high"},
			{name: "top level medium without directive", model: "devin/gpt-6-2-astra", top: "medium", thinking: "adaptive", want: "gpt-6-2-astra-medium"},
			{name: "unsupported effective directive", model: "devin/gpt-6-2-astra", top: "low", directives: `{"role":"system","content":[],"output_config":{"effort":"minimal"}},`, thinking: "adaptive", refuse: true},
			{name: "unknown effective directive", model: "devin/gpt-6-2-astra", top: "low", directives: `{"role":"system","content":[],"output_config":{"effort":"ultra"}},`, thinking: "adaptive", refuse: true},
			{name: "suffix independently conflicts", model: "devin/gpt-6-2-astra(medium)", top: "low", directives: `{"role":"system","content":[],"output_config":{"effort":"high"}},`, thinking: "adaptive", refuse: true},
			{name: "parameter independently conflicts", model: "devin/gpt-6-2-astra", top: "low", other: `"reasoning_effort":"medium",`, directives: `{"role":"system","content":[],"output_config":{"effort":"high"}},`, thinking: "adaptive", refuse: true},
			{name: "disabled ignores placeholder", model: "devin/gpt-5-5", top: "low", directives: `{"role":"system","content":[],"output_config":{"effort":"high"}},`, thinking: "disabled", want: "gpt-5-5-none"},
			{name: "disabled conflicts with independent suffix", model: "devin/gpt-5-5(low)", top: "low", directives: `{"role":"system","content":[],"output_config":{"effort":"high"}},`, thinking: "disabled", refuse: true},
			{name: "disabled ignores history", model: "devin/gpt-5-5", directives: `{"role":"system","content":[],"output_config":{"effort":"high"}},`, thinking: "disabled", want: "gpt-5-5-none"},
		} {
			t.Run(fmt.Sprintf("stream=%t/%s", streaming, tc.name), func(t *testing.T) {
				top := ""
				if tc.top != "" {
					top = `"output_config":{"effort":"` + tc.top + `"},`
				}
				body := []byte(`{"max_tokens":128,"thinking":{"type":"` + tc.thinking + `"},` + top + tc.other + `"messages":[` + tc.directives + `{"role":"user","content":"answer"}]}`)
				calls := 0
				transport := roundTripperFunc(func(r *http.Request) (*http.Response, error) {
					calls++
					framed, err := io.ReadAll(r.Body)
					require.NoError(t, err)
					_, wire, err := helps.ReadConnectFrame(bytes.NewReader(framed))
					require.NoError(t, err)
					assert.Equal(t, tc.want, string(devinParityProtoField(t, wire, 21)))
					return &http.Response{StatusCode: http.StatusOK, Header: http.Header{}, Body: io.NopCloser(bytes.NewReader(devinParityTurn(nil, false)))}, nil
				})
				ctx := context.WithValue(t.Context(), "cliproxy.roundtripper", transport)
				req := cliproxyexecutor.Request{Model: tc.model, Payload: body}
				opts := cliproxyexecutor.Options{SourceFormat: sdktranslator.FormatClaude, OriginalRequest: body, Stream: streaming}
				auth := &cliproxyauth.Auth{Provider: "devin", Attributes: map[string]string{"api_key": "fixture"}}
				ex := NewDevinExecutor(&config.Config{})
				var err error
				if streaming {
					var result *cliproxyexecutor.StreamResult
					result, err = ex.ExecuteStream(ctx, auth, req, opts)
					if err == nil {
						for chunk := range result.Chunks {
							require.NoError(t, chunk.Err)
						}
					}
				} else {
					_, err = ex.Execute(ctx, auth, req, opts)
				}
				if tc.refuse {
					require.Error(t, err)
					assert.Zero(t, calls)
					var stop interface{ IsRequestStop() bool }
					require.ErrorAs(t, err, &stop)
					assert.True(t, stop.IsRequestStop())
					return
				}
				require.NoError(t, err)
				assert.Equal(t, 1, calls)
			})
		}
	}
}
