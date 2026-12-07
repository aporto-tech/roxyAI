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
	_ "github.com/router-for-me/CLIProxyAPI/v8/internal/translator/openai/interactions/chat-completions"
	_ "github.com/router-for-me/CLIProxyAPI/v8/internal/translator/openai/interactions/responses"
	cliproxyauth "github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/auth"
	cliproxyexecutor "github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/executor"
	sdktranslator "github.com/router-for-me/CLIProxyAPI/v8/sdk/translator"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestDevinGPTExplicitEffortIsNeverSubstituted(t *testing.T) {
	for _, format := range []sdktranslator.Format{sdktranslator.FormatOpenAI, sdktranslator.FormatOpenAIResponse} {
		for _, streaming := range []bool{false, true} {
			for _, tc := range []struct {
				name, model, fields, finalModel, wantWire string
				refuse                                    bool
			}{
				{name: "nested medium", model: "devin/gpt-6-2-astra", fields: `"reasoning":{"effort":"medium"}`, wantWire: "gpt-6-2-astra-medium"},
				{name: "chat medium", model: "devin/gpt-6-2-astra", fields: `"reasoning_effort":"medium"`, wantWire: "gpt-6-2-astra-medium"},
				{name: "another GPT", model: "devin/gpt-6-sol", fields: `"reasoning":{"effort":"medium"}`, wantWire: "gpt-6-sol-medium"},
				{name: "suffix medium", model: "devin/gpt-6-2-astra(medium)", wantWire: "gpt-6-2-astra-medium"},
				{name: "native suffix medium", model: "devin/gpt-6-2-astra-medium", wantWire: "gpt-6-2-astra-medium"},
				{name: "matching suffix", model: "devin/gpt-6-2-astra(medium)", fields: `"reasoning":{"effort":"medium"}`, wantWire: "gpt-6-2-astra-medium"},
				{name: "conflicting suffix", model: "devin/gpt-6-2-astra(high)", fields: `"reasoning":{"effort":"medium"}`, refuse: true},
				{name: "conflicting native suffix", model: "devin/gpt-6-2-astra-high", fields: `"reasoning":{"effort":"medium"}`, refuse: true},
				{name: "conflicting parameters", model: "devin/gpt-6-2-astra", fields: `"reasoning_effort":"high","reasoning":{"effort":"medium"}`, refuse: true},
				{name: "medium conflicts with disabled", model: "devin/gpt-6-2-astra", fields: `"reasoning":{"effort":"medium","enabled":false}`, refuse: true},
				{name: "disabled without effort", model: "devin/gpt-5-5", fields: `"reasoning":{"enabled":false}`, wantWire: "gpt-5-5-none"},
				{name: "visibility independent", model: "devin/gpt-6-2-astra", fields: `"reasoning":{"effort":"medium","exclude":true,"summary":"none"}`, wantWire: "gpt-6-2-astra-medium"},
				{name: "unsupported level", model: "devin/gpt-6-2-astra", fields: `"reasoning":{"effort":"minimal"}`, refuse: true},
				{name: "unknown level", model: "devin/gpt-6-2-astra", fields: `"reasoning":{"effort":"ultra"}`, refuse: true},
				{name: "invalid type", model: "devin/gpt-6-2-astra", fields: `"reasoning":{"effort":7}`, refuse: true},
				{name: "rule changes medium to high", model: "devin/gpt-6-2-astra", fields: `"reasoning":{"effort":"medium"}`, finalModel: "gpt-6-2-astra-high", refuse: true},
				{name: "rule removes model", model: "devin/gpt-6-2-astra", fields: `"reasoning":{"effort":"medium"}`, finalModel: "FILTER", refuse: true},
				{name: "rule changes tier only", model: "devin/gpt-6-2-astra", fields: `"reasoning":{"effort":"medium"}`, finalModel: "gpt-6-2-astra-medium-fast", wantWire: "gpt-6-2-astra-medium-fast"},
				{name: "rule changes family", model: "devin/gpt-6-2-astra", fields: `"reasoning":{"effort":"medium"}`, finalModel: "gpt-6-sol-medium", refuse: true},
				{name: "rule preserves medium", model: "devin/gpt-6-2-astra", fields: `"reasoning":{"effort":"medium"}`, finalModel: "gpt-6-2-astra-medium", wantWire: "gpt-6-2-astra-medium"},
				{name: "no explicit preserves rule", model: "devin/gpt-6-2-astra", finalModel: "gpt-6-2-astra-high", wantWire: "gpt-6-2-astra-high"},
				{name: "non GPT preserves precedence", model: "devin/swe-2(high)", fields: `"reasoning":{"effort":"medium"}`, wantWire: "swe-2-high"},
			} {
				t.Run(fmt.Sprintf("%s/stream=%t/%s", format, streaming, tc.name), func(t *testing.T) {
					cfg := &config.Config{}
					rules := []config.PayloadModelRule{{Name: "*", Protocol: "devin"}}
					if tc.finalModel == "FILTER" {
						cfg.Payload.Filter = []config.PayloadFilterRule{{Models: rules, Params: []string{"model"}}}
					} else if tc.finalModel != "" {
						cfg.Payload.Override = []config.PayloadRule{{Models: rules, Params: map[string]any{"model": tc.finalModel}}}
					}
					calls := 0
					transport := roundTripperFunc(func(r *http.Request) (*http.Response, error) {
						calls++
						framed, err := io.ReadAll(r.Body)
						require.NoError(t, err)
						_, wire, err := helps.ReadConnectFrame(bytes.NewReader(framed))
						require.NoError(t, err)
						assert.Equal(t, tc.wantWire, string(devinParityProtoField(t, wire, 21)))
						return &http.Response{StatusCode: http.StatusOK, Header: http.Header{}, Body: io.NopCloser(bytes.NewReader(devinParityTurn(nil, false)))}, nil
					})
					ctx := context.WithValue(t.Context(), "cliproxy.roundtripper", transport)
					body := devinParityRequest(format, tc.fields)
					req := cliproxyexecutor.Request{Model: tc.model, Payload: body}
					opts := cliproxyexecutor.Options{SourceFormat: format, OriginalRequest: body, Stream: streaming}
					auth := &cliproxyauth.Auth{Provider: "devin", Attributes: map[string]string{"api_key": "fixture"}}
					ex := NewDevinExecutor(cfg)
					var err error
					if streaming {
						var stream *cliproxyexecutor.StreamResult
						stream, err = ex.ExecuteStream(ctx, auth, req, opts)
						if err == nil {
							for chunk := range stream.Chunks {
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
						var status interface{ StatusCode() int }
						require.ErrorAs(t, err, &status)
						assert.Equal(t, http.StatusBadRequest, status.StatusCode())
						return
					}
					require.NoError(t, err)
					assert.Equal(t, 1, calls)
				})
			}
		}
	}
}
