package executor

import (
	"net/http"
	"testing"

	"github.com/MoeForge/moego/ojson"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/config"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/runtime/executor/helps"
	cliproxyauth "github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/auth"
	cliproxyexecutor "github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/executor"
	sdktranslator "github.com/router-for-me/CLIProxyAPI/v8/sdk/translator"
	"github.com/stretchr/testify/require"
)

func TestDevinFlash37RequiredPropertyReachesWire(t *testing.T) {
	marker := http.Header{"X-Aporto-Flash-Json-Guard": {"early-v1"}}
	if !helps.DevinFlashGuardMatches(marker) {
		t.Skip("requires synthetic marker digest at link time")
	}
	const body = `{"input":"Synthetic fixture", "tools":[{"type":"function","name":"fixture","parameters":{"type":"object","properties":{"value":{"type":"integer"}},"required":["value","tag"],"additionalProperties":{"type":"string","minLength":2}}}]}`
	const schema = `{"type":"object","properties":{"value":{"type":"integer"},"tag":{"type":"string","minLength":2}},"required":["value","tag"],"additionalProperties":{"type":"string","minLength":2}}`
	raw := []byte(body)
	prepared := ojson.NewDoc(raw)
	require.NoError(t, prepared.SetRaw("tools.0.parameters", schema))
	prepare := func(raw []byte, h http.Header) ([][]byte, []byte) {
		e := NewDevinExecutor(&config.Config{})
		a := &cliproxyauth.Auth{Attributes: map[string]string{"api_key": "synthetic-only"}}
		r := cliproxyexecutor.Request{Model: "devin/gemini-3-7-flash", Payload: raw}
		opts := cliproxyexecutor.Options{Stream: true, SourceFormat: sdktranslator.FormatOpenAIResponse, OriginalRequest: raw, Headers: h}
		req, _, audit, err := e.prepareDevinHTTPRequest(t.Context(), a, r, opts)
		require.NoError(t, err)
		return devinUnionWireTools(t, req), audit
	}
	got, audit := prepare(raw, marker)
	want, _ := prepare(prepared.Bytes(), nil)
	require.Len(t, got, 1)
	require.Equal(t, want, got)
	require.JSONEq(t, schema, ojson.GetBytesNoCopy(audit, "tools.0.parameters").Raw)
	require.Equal(t, body, string(raw))
}
