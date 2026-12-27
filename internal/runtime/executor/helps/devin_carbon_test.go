package helps

import (
	"crypto/sha256"
	"fmt"
	"net/http"
	"strings"
	"testing"

	log "github.com/sirupsen/logrus"
	logtest "github.com/sirupsen/logrus/hooks/test"
	"github.com/stretchr/testify/require"
)

func TestDevinCarbonGuardBinding(t *testing.T) {
	const key = "APORTO_DEVIN_CARBON_GUARD_SHA256"
	const raw = `{"type":["string","null"]}`
	const normalized = `{"anyOf":[{"type":"string"},{"type":"null"}]}`
	compile := func(s string) string { return fmt.Sprintf("%x", sha256.Sum256([]byte(s))) }
	previous := devinJSONPrefixGuardDigest
	t.Cleanup(func() { devinJSONPrefixGuardDigest = previous })
	devinJSONPrefixGuardDigest = compile("compiled")
	apply := func(model string, markers ...string) string {
		tools := []DevinTool{{Parameters: []byte(raw)}}
		NormalizeDevinFlashToolSchemas(model, http.Header{"X-Aporto-Flash-Json-Guard": markers}, tools)
		return string(tools[0].Parameters)
	}
	t.Setenv(key, compile("runtime"))
	for _, suffix := range []string{"", "-low", "-medium", "-high"} {
		model := "gemini-4-carbon" + suffix
		require.Equal(t, normalized, apply(model, "runtime"))
		for _, markers := range [][]string{nil, {""}, {"compiled"}, {"wrong"}, {"runtime", "runtime"}, {strings.Repeat("x", 257)}} {
			require.Equal(t, raw, apply(model, markers...))
		}
	}
	for _, model := range []string{"gemini-4-neon", "gemini-3-7-flash"} {
		require.Equal(t, raw, apply(model, "runtime"))
		require.Equal(t, normalized, apply(model, "compiled"))
	}
	require.Equal(t, raw, apply("gemini-4-carbon-xhigh", "runtime"))
	require.False(t, DevinFlashGuardMatches(http.Header{"X-Aporto-Flash-Json-Guard": {"runtime"}}))
	for _, value := range []string{"", "bad", strings.Repeat("x", 64)} {
		t.Setenv(key, value)
		require.Equal(t, raw, apply("gemini-4-carbon", "compiled"))
		require.Equal(t, raw, apply("gemini-4-carbon", "runtime"))
	}
}

func TestDevinCarbonSchemaDiagnostics(t *testing.T) {
	previous := devinJSONPrefixGuardDigest
	t.Cleanup(func() { devinJSONPrefixGuardDigest = previous })
	devinJSONPrefixGuardDigest = ""
	const marker = "synthetic-channel"
	digest := fmt.Sprintf("%x", sha256.Sum256([]byte(marker)))
	headers := http.Header{"X-Aporto-Flash-Json-Guard": {marker}}
	t.Setenv("APORTO_DEVIN_CARBON_GUARD_SHA256", digest)
	t.Setenv("APORTO_DEVIN_CARBON_SCHEMA_DIAGNOSTICS", "0")
	hooks := log.StandardLogger().ReplaceHooks(make(log.LevelHooks))
	t.Cleanup(func() { log.StandardLogger().ReplaceHooks(hooks) })
	hook := logtest.NewGlobal()
	const model = "gemini-4-carbon-high"
	NormalizeDevinFlashToolSchemas(model, headers, nil)
	require.Empty(t, hook.AllEntries())
	t.Setenv("APORTO_DEVIN_CARBON_SCHEMA_DIAGNOSTICS", "1")
	NormalizeDevinFlashToolSchemas("gemini-4-neon", headers, nil)
	require.Empty(t, hook.AllEntries())
	for _, tc := range []struct {
		digest  string
		headers http.Header
		label   string
	}{
		{"", headers, "unconfigured"},
		{"bad", headers, "invalid_digest"},
		{digest, nil, "missing_header"},
		{digest, http.Header{"X-Aporto-Flash-Json-Guard": {marker, marker}}, "invalid_header"},
		{digest, http.Header{"X-Aporto-Flash-Json-Guard": {"different"}}, "mismatch"},
		{digest, headers, "matched"},
	} {
		t.Setenv("APORTO_DEVIN_CARBON_GUARD_SHA256", tc.digest)
		hook.Reset()
		tools := []DevinTool{
			{Name: "private", Parameters: []byte(`{"type":["string","null"]}`)},
			{Name: "private", Parameters: []byte(`{"type":["string","null"],"$ref":"#/private"}`)},
		}
		NormalizeDevinFlashToolSchemas(model, tc.headers, tools)
		require.Len(t, hook.AllEntries(), 1)
		entry := hook.LastEntry()
		changed := 0
		if tc.label == "matched" {
			changed = 1
		}
		require.Equal(t, log.Fields{"source": "runtime", "build_guard": "unconfigured", "guard": tc.label, "tools": 2, "changed_tools": changed, "remaining_type_array_hints": 2 - changed}, entry.Data)
		require.Equal(t, "Devin Carbon tool schemas before payload rules", entry.Message)
	}
}
