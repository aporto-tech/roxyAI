package helps

import (
	"crypto/sha256"
	"encoding/hex"
	"net/http"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func devinTestGuardHeader(t *testing.T) http.Header {
	t.Helper()
	previous := devinJSONPrefixGuardDigest
	t.Cleanup(func() { devinJSONPrefixGuardDigest = previous })
	hash := sha256.Sum256([]byte("early-v1"))
	devinJSONPrefixGuardDigest = hex.EncodeToString(hash[:])
	return http.Header{"X-Aporto-Flash-Json-Guard": {"early-v1"}}
}

func TestDevinEarlyJSONPrefix(t *testing.T) {
	header := devinTestGuardHeader(t)
	s, err := ParseDevinStructuredOutput([]byte(`{"response_format":{"type":"json_schema","json_schema":{"strict":true,"schema":{}}}}`), nil)
	require.NoError(t, err)
	s.SetUpstreamModel("gemini-3-8-flash")
	for _, valid := range []string{
		"{\"s\":\"escape\\nquote\\\"\\\\\\uD83D\\uDE00雪\",\"n\":-5.7e-12,\"x\":[true,null,false]}",
		" \r\n\t[[]]", "\"雪\"", "false", "123.4e-2", "\"\"",
		"~~jSoN  \r\n{\"ok\":true}\r\n~~ \t\r\n",
		"~~\n1\n~~", " ~~jſon\n\"雪\"\n~~",
		"\u00A0 \t\u3000", "", "  \n\t",
	} {
		valid = strings.ReplaceAll(valid, "~~", strings.Repeat("\x60", 3))
		t.Run(valid, func(t *testing.T) {
			for cut := 0; cut <= len(valid); cut++ {
				g := s.NewJSONPrefixGuard(header)
				require.NotNil(t, g)
				bad := g.Feed(valid[:cut]) || g.Feed(valid[cut:])
				g.Close()
				require.False(t, bad, "unexpected rejection at split %d", cut)
			}
		})
	}
	for _, tc := range []struct{ prefix, breaking, syntax string }{
		{"{\"x\":\"hi", "\n", "invalid_string"},
		{"{\"x\":\"\\", "q", "invalid_escape"},
		{"{\"x\":\"\\u0", "z", "invalid_unicode_escape"},
		{"{\"x\":1 ", "\"", "missing_comma_or_close"},
		{"{\"x\":1e+", "}", "invalid_number"},
		{`{"x":1e+`, " ", "invalid_number"},
		{`{"x":1.`, "}", "invalid_number"},
		{"[true, ", "]", "invalid_value"},
		{"123 ", "0", "trailing_data"},
		{"{}\n", "{", "trailing_data"},
		{"~~json\r\n{\"s\":\"x", "\n", "invalid_string"},
		{"~~json\n{}\n~~\n", "x", "trailing_data"},
		{"~~json\n{} ", "\x60", "trailing_data"},
		{"~~j", "k", "invalid_fence"},
		{"\u3000 ", "{", "invalid_value"},
	} {
		tc.prefix = strings.ReplaceAll(tc.prefix, "~~", strings.Repeat("\x60", 3))
		t.Run(tc.syntax+tc.prefix, func(t *testing.T) {
			g := s.NewJSONPrefixGuard(header)
			defer g.Close()
			for i := range len(tc.prefix) {
				require.False(t, g.Feed(tc.prefix[i:i+1]))
			}
			require.True(t, g.Feed(tc.breaking))
			assert.Equal(t, tc.syntax, g.syntax)
			assert.EqualValues(t, len(tc.prefix)+1, g.offset)
		})
	}
}

func TestDevinVerifiedRootHonorsFinalEnvelope(t *testing.T) {
	const payload = `{"response_format":{"type":"json_schema","json_schema":{"strict":true,"schema":{"const":{"ok":true}}}}}`
	s, err := ParseDevinStructuredOutput([]byte(payload), []DevinTool{{Name: "known"}})
	require.NoError(t, err)
	s.SetUpstreamModel("gemini-3-8-flash-medium")
	g := s.NewJSONPrefixGuard(devinTestGuardHeader(t))
	require.NotNil(t, g)
	t.Cleanup(g.Close)
	const root = `{"ok":true}`
	require.False(t, g.Feed(root))
	require.Equal(t, root, string(g.verifiedRoot))
	for _, tc := range []struct {
		name, content, finish string
		tools                 []DevinToolCall
		valid                 bool
	}{
		{"exact with JSON whitespace", " \r\n" + root + "\t", "", nil, true},
		{"same length but different value", `{"ok":null}`, "", nil, false},
		{"outside JSON whitespace", "\u00a0" + root, "", nil, false},
		{"outer byte limit", root + strings.Repeat(" ", devinJSONLimit-len(root)+1), "", nil, false},
		{"declared tool with text", root, "", []DevinToolCall{{Name: "known"}}, true},
		{"unknown tool after root", root, "", []DevinToolCall{{Name: "other"}}, false},
		{"empty genuine tool turn", "\u00a0", "", []DevinToolCall{{Name: "known"}}, true},
		{"fenced root with tool", "```json\n" + root + "\n```", "", []DevinToolCall{{Name: "known"}}, false},
		{"fenced incomplete finish", "```json\n" + root + "\n```", "length", nil, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			start, end, err := s.ValidatedStreamTextRange(tc.content, tc.tools, tc.finish, g)
			a, b, canonical := s.ValidatedTextRange(tc.content, tc.tools, tc.finish)
			if tc.valid {
				require.NoError(t, err)
				require.NoError(t, canonical)
				require.Equal(t, a, start)
				require.Equal(t, b, end)
			} else {
				require.Error(t, err)
				require.Error(t, canonical)
				require.EqualError(t, err, canonical.Error())
			}
		})
	}
	other, err := ParseDevinStructuredOutput([]byte(strings.Replace(payload, "true}", "false}", 1)), nil)
	require.NoError(t, err)
	_, _, err = other.ValidatedStreamTextRange(root, nil, "", g)
	require.Error(t, err, "proof cannot be shared between strict contracts")
}

func TestDevinClosedContainerDecisiveByte(t *testing.T) {
	const object = `{"type":"object","properties":{"kind":{"enum":["ok"]}},"required":["kind"],"additionalProperties":false}`
	for _, tc := range []struct{ name, schema, content string }{
		{"required", object, " 	 {}"},
		{"enum", object, `{"kind":"no"}`},
		{"nested", object, `{"kind":{"extra":[]}}`},
		{"array", `{"type":"array","minItems":2}`, `[2]`},
		{"opened fence", object, "\x60\x60\x60JSON\r\n { }"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			payload := []byte(`{"response_format":{"type":"json_schema","json_schema":{"strict":true,"schema":` + tc.schema + `}}}`)
			s, err := ParseDevinStructuredOutput(payload, nil)
			require.NoError(t, err)
			s.SetUpstreamModel("gemini-3-8-flash")
			g := s.NewJSONPrefixGuard(devinTestGuardHeader(t))
			require.NotNil(t, g)
			defer g.Close()
			for i := 0; i < len(tc.content)-1; i++ {
				require.False(t, g.Feed(tc.content[i:i+1]))
			}
			require.True(t, g.Feed(tc.content[len(tc.content)-1:]))
			require.Empty(t, g.syntax)
			require.EqualValues(t, len(tc.content), g.offset)
			require.Equal(t, devinSchemaMismatchReason, g.Rejection().Reason)
		})
	}
}
