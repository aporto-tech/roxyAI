package executor

import (
	"crypto/sha256"
	"fmt"
	"net/http"
	"testing"

	"github.com/MoeForge/moego/json"
	"github.com/MoeForge/moego/ojson"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/config"
	cliproxyauth "github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/auth"
	cliproxyexecutor "github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/executor"
	sdktranslator "github.com/router-for-me/CLIProxyAPI/v8/sdk/translator"
	"github.com/stretchr/testify/require"
)

// Synthetic Responses fixture. The control differs only in how it allows null.
func carbonResponses(t *testing.T, normalized bool) []byte {
	t.Helper()
	type obj = map[string]any
	var tools []obj
	for i := 0; i < 33; i++ {
		props := obj{"term": obj{"type": "string"}}
		p := obj{"type": "object", "properties": props}
		if i < 4 {
			var alternatives []obj
			for j := 0; j < 2+i/2; j++ {
				name := fmt.Sprintf("option_%d", j)
				props[name] = obj{"type": "string"}
				alternatives = append(alternatives, obj{"required": []string{name}})
			}
			p["oneOf"] = alternatives
		} else if i < 18 {
			props["term"] = obj{"type": []string{"string", "null"}}
			if normalized {
				props["term"] = obj{"anyOf": []obj{{"type": "string"}, {"type": "null"}}}
			}
		}
		tools = append(tools, obj{"type": "function", "name": fmt.Sprintf("synthetic_%d", i), "parameters": p})
	}
	body, err := json.Marshal(obj{"model": "devin/gemini-4-carbon", "stream": true, "input": "Synthetic fixture", "tools": tools, "reasoning": obj{"effort": "high", "summary": "auto"}, "tool_choice": "auto", "temperature": 1})
	require.NoError(t, err)
	return body
}

func TestDevinCarbonResponsesToolUnions(t *testing.T) {
	const marker = "synthetic-carbon"
	t.Setenv("APORTO_DEVIN_CARBON_GUARD_SHA256", fmt.Sprintf("%x", sha256.Sum256([]byte(marker))))
	headers := http.Header{"X-Aporto-Flash-Json-Guard": {marker}}
	original := carbonResponses(t, false)
	control := carbonResponses(t, true)
	prepare := func(raw []byte, h http.Header, cfg *config.Config) ([][]byte, []byte) {
		req := cliproxyexecutor.Request{Model: "devin/gemini-4-carbon", Payload: raw}
		opts := cliproxyexecutor.Options{Stream: true, SourceFormat: sdktranslator.FormatOpenAIResponse, OriginalRequest: raw, Headers: h}
		up, _, audit, err := NewDevinExecutor(cfg).prepareDevinHTTPRequest(t.Context(), &cliproxyauth.Auth{Attributes: map[string]string{"api_key": "synthetic-only"}}, req, opts)
		require.NoError(t, err)
		return devinUnionWireTools(t, up), audit
	}
	got, audit := prepare(original, headers, &config.Config{})
	want, _ := prepare(control, nil, &config.Config{})
	require.Len(t, got, 33)
	require.Equal(t, want, got)
	require.Equal(t, "null", ojson.GetBytesNoCopy(audit, "tools.4.parameters.properties.term.anyOf.1.type").String())
	require.True(t, ojson.GetBytesNoCopy(original, "tools.4.parameters.properties.term.type").IsArray())
	unmarked, _ := prepare(original, nil, &config.Config{})
	require.NotEqual(t, want, unmarked)
	override := config.PayloadRule{Models: []config.PayloadModelRule{{Name: "*", Protocol: "devin"}}, Params: map[string]any{"tools": []map[string]any{{"name": "operator", "parameters": map[string]any{"type": []string{"string", "null"}}}}}}
	final, overridden := prepare(original, headers, &config.Config{Payload: config.PayloadConfig{Override: []config.PayloadRule{override}}})
	require.Len(t, final, 1)
	require.True(t, ojson.GetBytesNoCopy(overridden, "tools.0.parameters.type").IsArray())
}
