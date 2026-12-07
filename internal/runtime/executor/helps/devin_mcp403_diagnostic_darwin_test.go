//go:build darwin

package helps

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/MoeForge/moego/base64"
	"github.com/MoeForge/moego/json"
	"github.com/MoeForge/moego/ojson"
	"github.com/google/uuid"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/logging"
	coreexecutor "github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/executor"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"google.golang.org/protobuf/encoding/protowire"
)

func mcp403Fixture(t *testing.T) (context.Context, http.Header) {
	t.Helper()
	waitDevinJSONDiagnostics(t)
	oldDir, oldDigest, oldChannel := devinJSONDiagnosticDirectory, devinJSONPrefixGuardDigest, devinMCP403ChannelID
	devinMCP403ChannelID = "4242"
	devinJSONDiagnosticDirectory = t.TempDir()
	require.NoError(t, os.Chmod(devinJSONDiagnosticDirectory, 0700))
	sum := sha256.Sum256([]byte("fixture-channel-4242"))
	devinJSONPrefixGuardDigest = hex.EncodeToString(sum[:])
	t.Setenv("APORTO_CLIPROXY_SINGLE_ATTEMPT", "1")
	t.Cleanup(func() {
		waitDevinJSONDiagnostics(t)
		devinJSONDiagnosticDirectory, devinJSONPrefixGuardDigest, devinMCP403ChannelID = oldDir, oldDigest, oldChannel
	})
	id, err := uuid.NewV7()
	require.NoError(t, err)
	ctx := logging.WithRequestID(context.Background(), id.String())
	ctx = coreexecutor.ApplySingleAttemptPolicy(ctx)
	h := make(http.Header)
	h.Set("X-Aporto-Flash-JSON-Guard", "fixture-channel-4242")
	return ctx, h
}

func readMCP403Records(t *testing.T) ([]devinMCP403Record, string) {
	t.Helper()
	waitDevinJSONDiagnostics(t)
	paths, err := filepath.Glob(filepath.Join(devinJSONDiagnosticDirectory, "mcp403", "*.json"))
	require.NoError(t, err)
	records := []devinMCP403Record{}
	var all strings.Builder
	for _, path := range paths {
		info, err := os.Lstat(path)
		require.NoError(t, err)
		require.True(t, info.Mode().IsRegular())
		assert.Equal(t, os.FileMode(0600), info.Mode().Perm())
		assert.LessOrEqual(t, info.Size(), int64(2049))
		raw, err := os.ReadFile(path)
		require.NoError(t, err)
		var record devinMCP403Record
		require.NoError(t, json.Unmarshal(raw, &record))
		records = append(records, record)
		all.Write(raw)
	}
	return records, all.String()
}

func TestDevinMCP403DiagnosticScope(t *testing.T) {
	ctx, h := mcp403Fixture(t)
	for _, base := range []string{"gemini-3-5-flash", "gemini-3-6-flash", "gemini-3-7-flash", "gemini-3-8-flash", "gemini-4-argon", "gemini-4-carbon", "gemini-4-hydrogen", "gemini-4-neon"} {
		bound := BindDevinMCP403Diagnostic(ctx, "devin/"+base, base+"-low", h)
		require.NotNil(t, bound.Value(devinMCP403Key{}), base)
		assert.True(t, coreexecutor.SingleAttempt(bound))
	}
	valid := BindDevinMCP403Diagnostic(ctx, "devin/gemini-4-neon", "gemini-4-neon-xhigh", h)
	require.NotNil(t, valid.Value(devinMCP403Key{}))
	for _, tc := range []struct {
		name, requested, wire string
		headers               http.Header
		context               context.Context
	}{
		{"identity changed on bound context", "devin/gemini-4-neon", "gemini-4-carbon-low", h, valid},
		{"mapped mismatch", "devin/gemini-4-neon", "gemini-4-carbon-low", h, ctx},
		{"other provider", "gemini-4-neon", "gemini-4-neon-low", h, ctx},
		{"unsupported level", "devin/gemini-4-argon", "gemini-4-argon-xhigh", h, ctx},
		{"unknown model", "devin/gemini-4-private", "gemini-4-private", h, ctx},
		{"missing marker", "devin/gemini-4-neon", "gemini-4-neon-low", http.Header{}, ctx},
		{"duplicate marker", "devin/gemini-4-neon", "gemini-4-neon-low", http.Header{"X-Aporto-Flash-Json-Guard": {"fixture-channel-4242", "fixture-channel-4242"}}, ctx},
		{"no attempt policy", "devin/gemini-4-neon", "gemini-4-neon-low", h, logging.WithRequestID(context.Background(), logging.GetRequestID(ctx))},
		{"untrusted request id", "devin/gemini-4-neon", "gemini-4-neon-low", h, logging.WithRequestID(ctx, "PRIVATE_ID")},
	} {
		t.Run(tc.name, func(t *testing.T) {
			got := BindDevinMCP403Diagnostic(tc.context, tc.requested, tc.wire, tc.headers)
			assert.Nil(t, got.Value(devinMCP403Key{}))
		})
	}
}

func TestDevinMCP403DiagnosticPrivateDetailsAndPerRequestDedupe(t *testing.T) {
	ctx, h := mcp403Fixture(t)
	ctx = BindDevinMCP403Diagnostic(ctx, "devin/gemini-3.8-flash", "gemini-3-8-flash-low", h)
	payload := []byte(`{"error":{"code":"permission_denied","message":"MCP configuration issue PRIVATE_MESSAGE 987 (trace ID: ABCDEF0123456789ABCDEF0123456789)","details":[{"@type":"type.googleapis.com/google.rpc.BadRequest","fieldViolations":[{"field":"PRIVATE_TOOLS[0].PRIVATE_KEY[12]","description":"PRIVATE_ARGUMENT"}]},{"type":"google.rpc.ErrorInfo","debug":{"reason":"PRIVATE_REASON","domain":"PRIVATE_DOMAIN"}},{"type":"PRIVATE_UNKNOWN_TYPE","debug":{"fieldViolations":[{"field":"[999]"}]}}]}}`)
	before := append([]byte{}, payload...)
	CaptureDevinMCP403Diagnostic(ctx, 403, payload, "connect_end_stream")
	CaptureDevinMCP403Diagnostic(ctx, 403, payload, "connect_end_stream")
	assert.Equal(t, before, payload)
	records, raw := readMCP403Records(t)
	require.Len(t, records, 1)
	r := records[0]
	assert.Equal(t, "devin_mcp403_v1", r.Event)
	assert.Equal(t, logging.GetRequestID(ctx), r.RequestID)
	assert.Equal(t, "google/gemini-3.8-flash", r.Model)
	assert.Equal(t, 4242, r.ChannelID)
	assert.Equal(t, "permission_denied", r.ErrorCode)
	assert.Equal(t, []string{"BadRequest", "ErrorInfo"}, r.DetailKinds)
	assert.Equal(t, []uint32{0, 12}, r.FieldOrdinals)
	assert.Equal(t, []devinMCP403OrdinalRef{{Kind: "unknown", Ordinal: 0}, {Kind: "unknown", Ordinal: 12}}, r.FieldOrdinalRefs)
	assert.Equal(t, "available", r.FieldOrdinalsStatus)
	assert.Equal(t, "abcdef0123456789abcdef0123456789", r.TraceID)
	assert.Equal(t, "message", r.TraceSource)
	assert.NotContains(t, raw, "PRIVATE")
	// Dynamic timestamps and request IDs may coincidentally contain the private numeric marker.
	content := ojson.NewDocString(raw)
	require.NoError(t, content.Delete("utc"))
	require.NoError(t, content.Delete("request_id"))
	assert.NotContains(t, content.String(), "987")
	info, err := os.Stat(filepath.Join(devinJSONDiagnosticDirectory, "mcp403"))
	require.NoError(t, err)
	assert.Equal(t, os.FileMode(0700), info.Mode().Perm())

	id, err := uuid.NewV7()
	require.NoError(t, err)
	second := logging.WithRequestID(coreexecutor.ApplySingleAttemptPolicy(context.Background()), id.String())
	second = BindDevinMCP403Diagnostic(second, "devin/gemini-4-neon", "gemini-4-neon-high", h)
	CaptureDevinMCP403Diagnostic(second, 403, payload, "http_error")
	records, _ = readMCP403Records(t)
	require.Len(t, records, 2)
}

func TestDevinMCP403DiagnosticOrdinalAssociationAndBounds(t *testing.T) {
	r := devinMCP403Record{FieldOrdinals: []uint32{}, FieldOrdinalRefs: []devinMCP403OrdinalRef{}, FieldOrdinalsStatus: "unavailable"}
	for _, field := range []string{"tools[0].parameters.properties.tools[4]", "properties.tools[5]", "function_declarations[2]", "mcpServers[3]", "tools[", "tools[9", "tools.8]", "PRIVATE_777"} {
		r.observeField(field)
	}
	assert.Equal(t, []uint32{0, 4, 5, 2, 3}, r.FieldOrdinals)
	assert.Equal(t, []devinMCP403OrdinalRef{{Kind: "tools", Ordinal: 0}, {Kind: "unknown", Ordinal: 4}, {Kind: "unknown", Ordinal: 5}, {Kind: "function_declarations", Ordinal: 2}, {Kind: "mcp_servers", Ordinal: 3}}, r.FieldOrdinalRefs)
	r.observeField(strings.Repeat("x", 1025))
	assert.Equal(t, "limited", r.FieldOrdinalsStatus)
}

func TestDevinMCP403DiagnosticAnyJSONWireAndUnavailable(t *testing.T) {
	for _, tc := range []struct {
		name, detail, message, trace, source, status string
		ordinals                                     []uint32
	}{
		{"Connect debug", `{"type":"google.rpc.BadRequest","debug":{"field_violations":[{"field":"PRIVATE.0.PRIVATE"}]}}`, "", "unavailable", "unavailable", "available", []uint32{0}},
		{"typed JSON", `{"@type":"type.googleapis.com/google.rpc.BadRequest","fieldViolations":[{"field":"PRIVATE"}]}`, " 12345", "unavailable", "unavailable", "unavailable", []uint32{}},
		{"absent", "", "", "unavailable", "unavailable", "unavailable", []uint32{}},
		{"bad trace", "", " (trace ID: 0123456789abcdef0123456789abcdeg)", "unavailable", "unavailable", "unavailable", []uint32{}},
		{"conflicting trace", `{"type":"google.rpc.RequestInfo","debug":{"requestId":"11111111111111111111111111111111"}}`, " (trace ID: 22222222222222222222222222222222)", "unavailable", "ambiguous", "unavailable", []uint32{}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ctx, h := mcp403Fixture(t)
			ctx = BindDevinMCP403Diagnostic(ctx, "devin/gemini-4-carbon", "gemini-4-carbon-high", h)
			details := "[]"
			if tc.detail != "" {
				details = "[" + tc.detail + "]"
			}
			payload := []byte(`{"error":{"code":"permission_denied","message":"MCP configuration issue` + tc.message + `","details":` + details + `}}`)
			CaptureDevinMCP403Diagnostic(ctx, 403, payload, "http_error")
			records, raw := readMCP403Records(t)
			require.Len(t, records, 1)
			assert.Equal(t, tc.ordinals, records[0].FieldOrdinals)
			assert.Equal(t, tc.status, records[0].FieldOrdinalsStatus)
			assert.Equal(t, tc.trace, records[0].TraceID)
			assert.Equal(t, tc.source, records[0].TraceSource)
			assert.NotContains(t, raw, "PRIVATE")
		})
	}
	t.Run("protobuf Any", func(t *testing.T) {
		ctx, h := mcp403Fixture(t)
		ctx = BindDevinMCP403Diagnostic(ctx, "devin/gemini-4-hydrogen", "gemini-4-hydrogen-xhigh", h)
		violation := protowire.AppendTag(nil, 1, protowire.BytesType)
		violation = protowire.AppendString(violation, "PRIVATE[0].PRIVATE[9]")
		violation = protowire.AppendTag(violation, 2, protowire.BytesType)
		violation = protowire.AppendString(violation, "PRIVATE_DESCRIPTION")
		wire := protowire.AppendTag(nil, 1, protowire.BytesType)
		wire = protowire.AppendBytes(wire, violation)
		payload := []byte(`{"error":{"code":"permission_denied","message":"MCP configuration issue","details":[{"type":"google.rpc.BadRequest","value":"` + base64.StdEncoding.EncodeToString(wire) + `"}]}}`)
		CaptureDevinMCP403Diagnostic(ctx, 403, payload, "connect_end_stream")
		records, raw := readMCP403Records(t)
		require.Len(t, records, 1)
		assert.Equal(t, []uint32{0, 9}, records[0].FieldOrdinals)
		assert.NotContains(t, raw, "PRIVATE")
	})
}

func TestDevinMCP403DiagnosticNonmatchingAndPrivateSink(t *testing.T) {
	ctx, h := mcp403Fixture(t)
	ctx = BindDevinMCP403Diagnostic(ctx, "devin/gemini-4-neon", "gemini-4-neon-low", h)
	for _, payload := range []string{
		`{"error":{"code":"permission_denied","message":"content policy PRIVATE"}}`,
		`{"error":{"code":"invalid_argument","message":"MCP configuration issue"}}`,
		`{"error":{"code":"permission_denied","message":"MCP configuration issue"`,
		strings.Repeat(" ", 65537),
	} {
		CaptureDevinMCP403Diagnostic(ctx, 403, []byte(payload), "connect_end_stream")
	}
	records, _ := readMCP403Records(t)
	assert.Empty(t, records)
	// A symlink cannot redirect the private record into another directory.
	target := t.TempDir()
	require.NoError(t, os.Symlink(target, filepath.Join(devinJSONDiagnosticDirectory, "mcp403")))
	payload := []byte(`{"error":{"code":"permission_denied","message":"MCP configuration issue"}}`)
	CaptureDevinMCP403Diagnostic(ctx, 403, payload, "connect_end_stream")
	waitDevinJSONDiagnostics(t)
	names, err := os.ReadDir(target)
	require.NoError(t, err)
	assert.Empty(t, names)
}

func TestDevinMCP403RequiresConfiguredChannel(t *testing.T) {
	ctx, h := mcp403Fixture(t)
	for _, id := range []string{"", "bad", "0", "-1"} {
		devinMCP403ChannelID = id
		assert.Nil(t, BindDevinMCP403Diagnostic(ctx, "devin/gemini-3.8-flash", "gemini-3-8-flash-low", h).Value(devinMCP403Key{}))
	}
}
