package executor

import (
	"bytes"
	"io"
	"net/http"
	"os"
	"testing"

	"github.com/MoeForge/moego/ojson"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/config"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/runtime/executor/helps"
	cliproxyauth "github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/auth"
	cliproxyexecutor "github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/executor"
	sdktranslator "github.com/router-for-me/CLIProxyAPI/v8/sdk/translator"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"google.golang.org/protobuf/encoding/protowire"
)

func devinUnionWireTools(t *testing.T, req *http.Request) [][]byte {
	t.Helper()
	raw, err := io.ReadAll(req.Body)
	require.NoError(t, err)
	_, wire, err := helps.ReadConnectFrame(bytes.NewReader(raw))
	require.NoError(t, err)
	var tools [][]byte
	for len(wire) > 0 {
		num, kind, n := protowire.ConsumeTag(wire)
		require.Greater(t, n, 0)
		wire = wire[n:]
		size := protowire.ConsumeFieldValue(num, kind, wire)
		require.Greater(t, size, 0)
		if num == 10 && kind == protowire.BytesType {
			v, n := protowire.ConsumeBytes(wire)
			require.Greater(t, n, 0)
			tools = append(tools, bytes.Clone(v))
		}
		wire = wire[size:]
	}
	return tools
}

func TestDevinFlashToolUnionsEncodeAcceptedFixtures(t *testing.T) {
	headers := http.Header{"X-Aporto-Flash-Json-Guard": {"early-v1"}}
	if !helps.DevinFlashGuardMatches(headers) {
		t.Skip("requires the isolated synthetic channel marker digest linked at test time")
	}
	for _, name := range []string{"mcp", "enum"} {
		original, err := os.ReadFile("helps/testdata/devin-tool-unions/" + name + "-array.json")
		require.NoError(t, err)
		accepted, err := os.ReadFile("helps/testdata/devin-tool-unions/" + name + "-typed-branches.json")
		require.NoError(t, err)
		saved := bytes.Clone(original)
		prepare := func(body []byte, model string, h http.Header, cfg *config.Config) (*http.Request, []byte) {
			req := cliproxyexecutor.Request{Model: model, Payload: body}
			opts := cliproxyexecutor.Options{SourceFormat: sdktranslator.FormatOpenAI, OriginalRequest: body, Headers: h}
			up, _, audit, err := NewDevinExecutor(cfg).prepareDevinHTTPRequest(t.Context(), &cliproxyauth.Auth{Attributes: map[string]string{"api_key": "synthetic-only"}}, req, opts)
			require.NoError(t, err)
			return up, audit
		}
		actual, actualAudit := prepare(original, "devin/gemini-3-8-flash", headers, &config.Config{})
		expected, expectedAudit := prepare(accepted, "devin/gemini-3-8-flash", headers, &config.Config{})
		assert.JSONEq(t, ojson.GetBytesNoCopy(expectedAudit, "tools").Raw, ojson.GetBytesNoCopy(actualAudit, "tools").Raw)
		assert.Equal(t, devinUnionWireTools(t, expected), devinUnionWireTools(t, actual), "entire encoded tools, including count, names, descriptions and raw schema bytes")
		assert.Equal(t, saved, original)
		for _, tc := range []struct {
			model string
			h     http.Header
		}{{"devin/deepseek-v4-pro", headers}, {"devin/gemini-3-8-flash", nil}} {
			up, audit := prepare(original, tc.model, tc.h, &config.Config{})
			assert.Contains(t, ojson.GetBytesNoCopy(audit, "tools").Raw, `"type":[`)
			require.NotEmpty(t, devinUnionWireTools(t, up))
		}
		override := config.PayloadRule{Models: []config.PayloadModelRule{{Name: "*", Protocol: "devin"}}, Params: map[string]any{"tools": []map[string]any{{"name": "operator", "parameters": map[string]any{"type": []string{"integer", "null"}}}}}}
		up, audit := prepare(original, "devin/gemini-3-8-flash", headers, &config.Config{Payload: config.PayloadConfig{Override: []config.PayloadRule{override}}})
		assert.Equal(t, "operator", ojson.GetBytesNoCopy(audit, "tools.0.name").String())
		assert.True(t, ojson.GetBytesNoCopy(audit, "tools.0.parameters.type").IsArray(), "operator payload rules remain the final semantic barrier")
		require.Len(t, devinUnionWireTools(t, up), 1)
	}
}

func TestDevinGoogleToolUnionsEncodeAcceptedFixtures(t *testing.T) {
	headers := http.Header{"X-Aporto-Flash-Json-Guard": {"early-v1"}}
	if !helps.DevinFlashGuardMatches(headers) {
		t.Skip("requires the isolated synthetic channel marker digest linked at test time")
	}
	for _, name := range []string{"mcp", "enum"} {
		original, err := os.ReadFile("helps/testdata/devin-tool-unions/" + name + "-array.json")
		require.NoError(t, err)
		accepted, err := os.ReadFile("helps/testdata/devin-tool-unions/" + name + "-typed-branches.json")
		require.NoError(t, err)
		saved := bytes.Clone(original)
		prepare := func(body []byte, model string, h http.Header, cfg *config.Config) (*http.Request, []byte) {
			req := cliproxyexecutor.Request{Model: model, Payload: body}
			opts := cliproxyexecutor.Options{SourceFormat: sdktranslator.FormatOpenAI, OriginalRequest: body, Headers: h}
			up, _, audit, err := NewDevinExecutor(cfg).prepareDevinHTTPRequest(t.Context(), &cliproxyauth.Auth{Attributes: map[string]string{"api_key": "synthetic-only"}}, req, opts)
			require.NoError(t, err)
			return up, audit
		}
		for _, tc := range []struct{ model, uid string }{
			{"gemini-3-5-flash", "gemini-3-5-flash-medium"},
			{"gemini-3-5-flash(minimal)", "gemini-3-5-flash-minimal"},
			{"gemini-3-5-flash-low", "gemini-3-5-flash-low"},
			{"gemini-3-5-flash-medium", "gemini-3-5-flash-medium"},
			{"gemini-3-5-flash-high", "gemini-3-5-flash-high"},
			{"gemini-3-6-flash", "gemini-3-6-flash-medium"},
			{"gemini-3-6-flash(minimal)", "gemini-3-6-flash-minimal"},
			{"gemini-3-6-flash-low", "gemini-3-6-flash-low"},
			{"gemini-3-6-flash-medium", "gemini-3-6-flash-medium"},
			{"gemini-3-6-flash-high", "gemini-3-6-flash-high"},
			{"gemini-3-7-flash", "gemini-3-7-flash-medium"},
			{"gemini-3-7-flash-low", "gemini-3-7-flash-low"},
			{"gemini-3-7-flash-medium", "gemini-3-7-flash-medium"},
			{"gemini-3-7-flash-high", "gemini-3-7-flash-high"},
			{"gemini-3-8-flash", "gemini-3-8-flash-medium"},
			{"gemini-3-8-flash-low", "gemini-3-8-flash-low"},
			{"gemini-3-8-flash-medium", "gemini-3-8-flash-medium"},
			{"gemini-3-8-flash-high", "gemini-3-8-flash-high"},
			{"gemini-4-argon", "gemini-4-argon-medium"},
			{"gemini-4-argon-low", "gemini-4-argon-low"},
			{"gemini-4-argon-medium", "gemini-4-argon-medium"},
			{"gemini-4-argon-high", "gemini-4-argon-high"},
			{"gemini-4-carbon", "gemini-4-carbon-medium"},
			{"gemini-4-carbon-low", "gemini-4-carbon-low"},
			{"gemini-4-carbon-medium", "gemini-4-carbon-medium"},
			{"gemini-4-carbon-high", "gemini-4-carbon-high"},
			{"gemini-4-hydrogen", "gemini-4-hydrogen-medium"},
			{"gemini-4-hydrogen-low", "gemini-4-hydrogen-low"},
			{"gemini-4-hydrogen-medium", "gemini-4-hydrogen-medium"},
			{"gemini-4-hydrogen-high", "gemini-4-hydrogen-high"},
			{"gemini-4-hydrogen-xhigh", "gemini-4-hydrogen-xhigh"},
			{"gemini-4-neon", "gemini-4-neon-medium"},
			{"gemini-4-neon-low", "gemini-4-neon-low"},
			{"gemini-4-neon-medium", "gemini-4-neon-medium"},
			{"gemini-4-neon-high", "gemini-4-neon-high"},
			{"gemini-4-neon-xhigh", "gemini-4-neon-xhigh"},
		} {
			t.Run(name+"/"+tc.model, func(t *testing.T) {
				actual, actualAudit := prepare(original, "devin/"+tc.model, headers, &config.Config{})
				expected, expectedAudit := prepare(accepted, "devin/"+tc.model, headers, &config.Config{})
				framed, err := io.ReadAll(actual.Body)
				require.NoError(t, err)
				_, wire, err := helps.ReadConnectFrame(bytes.NewReader(framed))
				require.NoError(t, err)
				wantUID := tc.uid
				assert.Equal(t, wantUID, string(devinParityProtoField(t, wire, 21)))
				assert.Equal(t, wantUID, ojson.GetBytesNoCopy(actualAudit, "model").String())
				actual.Body = io.NopCloser(bytes.NewReader(framed))
				assert.JSONEq(t, ojson.GetBytesNoCopy(expectedAudit, "tools").Raw, ojson.GetBytesNoCopy(actualAudit, "tools").Raw)
				assert.Equal(t, devinUnionWireTools(t, expected), devinUnionWireTools(t, actual), "encoded tools retain count, names, descriptions and schema bytes")
				assert.Equal(t, saved, original)
				unmarked, unmarkedAudit := prepare(original, "devin/"+tc.model, nil, &config.Config{})
				assert.Contains(t, ojson.GetBytesNoCopy(unmarkedAudit, "tools").Raw, `"type":[`)
				require.NotEmpty(t, devinUnionWireTools(t, unmarked))
			})
		}
		for _, tc := range []struct {
			model string
			h     http.Header
		}{
			{"devin/deepseek-v4-pro", headers},
			{"devin/gemini-3-9-flash", headers},
			{"devin/deepseek-v4-pro", headers},
			{"devin/gemini-4-carbon-xhigh", headers},
			{"devin/gemini-4-neon", nil},
			{"devin/gemini-4-neon", http.Header{"X-Aporto-Flash-Json-Guard": {"wrong"}}},
			{"devin/gemini-4-neon", http.Header{"X-Aporto-Flash-Json-Guard": {"early-v1", "early-v1"}}},
		} {
			up, audit := prepare(original, tc.model, tc.h, &config.Config{})
			assert.Contains(t, ojson.GetBytesNoCopy(audit, "tools").Raw, `"type":[`)
			require.NotEmpty(t, devinUnionWireTools(t, up))
		}
		override := config.PayloadRule{Models: []config.PayloadModelRule{{Name: "*", Protocol: "devin"}}, Params: map[string]any{"tools": []map[string]any{{"name": "operator", "parameters": map[string]any{"type": []string{"integer", "null"}}}}}}
		up, audit := prepare(original, "devin/gemini-4-neon", headers, &config.Config{Payload: config.PayloadConfig{Override: []config.PayloadRule{override}}})
		assert.Equal(t, "operator", ojson.GetBytesNoCopy(audit, "tools.0.name").String())
		assert.True(t, ojson.GetBytesNoCopy(audit, "tools.0.parameters.type").IsArray(), "operator payload rules remain the final semantic barrier")
		require.Len(t, devinUnionWireTools(t, up), 1)
	}
}
