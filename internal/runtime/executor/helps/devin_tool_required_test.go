package helps

import (
	"net/http"
	"testing"

	"github.com/stretchr/testify/require"
)

func TestCompleteDevinRequiredProperties(t *testing.T) {
	for _, tc := range []struct {
		name, raw, want string
	}{
		{
			name: "open object creates properties without inventing a type",
			raw:  `{"type":"object","required":["item"]}`,
			want: `{"type":"object","required":["item"],"properties":{"item":{}}}`,
		},
		{
			name: "nested additionalProperties and required constraints preserved",
			raw:  `{"type":"object","properties":{"declared":{"type":"integer"}},"required":["declared","item"],"additionalProperties":{"type":"object","required":["inner"],"additionalProperties":{"type":"string","minLength":3}}}`,
			want: `{"type":"object","properties":{"declared":{"type":"integer"},"item":{"type":"object","required":["inner"],"properties":{"inner":{"type":"string","minLength":3}},"additionalProperties":{"type":"string","minLength":3}}},"required":["declared","item"],"additionalProperties":{"type":"object","required":["inner"],"properties":{"inner":{"type":"string","minLength":3}},"additionalProperties":{"type":"string","minLength":3}}}`,
		},
		{
			name: "composition and literal property names",
			raw:  `{"type":"object","properties":{"a.b":{"anyOf":[{"type":"object","required":["0","n.*"],"additionalProperties":{"type":"string"}},{"type":"null"}]}}}`,
			want: `{"type":"object","properties":{"a.b":{"anyOf":[{"type":"object","required":["0","n.*"],"additionalProperties":{"type":"string"},"properties":{"0":{"type":"string"},"n.*":{"type":"string"}}},{"type":"null"}]}}}`,
		},
		{
			name: "existing definition references retain identity",
			raw:  `{"type":"object","$defs":{"value":{"type":"string","enum":["a"]}},"required":["missing"],"additionalProperties":{"$ref":"#/$defs/value"}}`,
			want: `{"type":"object","$defs":{"value":{"type":"string","enum":["a"]}},"required":["missing"],"properties":{"missing":{"$ref":"#/$defs/value"}},"additionalProperties":{"$ref":"#/$defs/value"}}`,
		},
		{
			name: "closed object stays closed",
			raw:  `{"type":"object","properties":{"declared":{}},"required":["missing"],"additionalProperties":false}`,
		},
		{
			name: "pattern may supply a different constraint",
			raw:  `{"type":"object","required":["key"],"patternProperties":{"^k":{"type":"number"}},"additionalProperties":{"type":"string"}}`,
		},
		{
			name: "unevaluated property semantics are untouched",
			raw:  `{"allOf":[{"required":["key"]}],"unevaluatedProperties":false}`,
		},
		{
			name: "anchors in additional schema are not duplicated",
			raw:  `{"type":"object","required":["key"],"additionalProperties":{"$anchor":"value","type":"string"}}`,
		},
		{
			name: "external or unresolved references are skipped",
			raw:  `{"type":"object","required":["key"],"additionalProperties":{"$ref":"#/$defs/missing"}}`,
		},
		{
			name: "duplicate property declarations are unchanged",
			raw:  `{"type":"object","properties":{"declared":{},"declared":{"type":"string"}},"required":["missing"]}`,
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			got := completeDevinRequiredProperties([]byte(tc.raw))
			if tc.want == "" {
				require.Equal(t, tc.raw, string(got))
			} else {
				require.JSONEq(t, tc.want, string(got))
			}
			require.Equal(t, got, completeDevinRequiredProperties(got))
		})
	}
}

func TestDevinRequiredPropertyRepairScope(t *testing.T) {
	marker := http.Header{"X-Aporto-Flash-Json-Guard": {"early-v1"}}
	if !DevinFlashGuardMatches(marker) {
		t.Skip("requires synthetic marker digest at link time")
	}
	const raw = `{"type":"object","required":["item"],"additionalProperties":{"type":"integer"}}`
	for _, tc := range []struct {
		model  string
		marker http.Header
		repair bool
	}{
		{"gemini-3-7-flash", marker, true},
		{"gemini-3-7-flash-low", marker, true},
		{"gemini-3-7-flash-medium", marker, true},
		{"gemini-3-7-flash-high", marker, true},
		{"gemini-3-7-flash", nil, false},
		{"gemini-3-7-flash", http.Header{"X-Aporto-Flash-Json-Guard": {"wrong"}}, false},
		{"gemini-3-6-flash", marker, false},
		{"gemini-3-8-flash", marker, false},
		{"gemini-4-hydrogen", marker, false},
	} {
		tools := []DevinTool{{Parameters: []byte(raw)}}
		NormalizeDevinFlashToolSchemas(tc.model, tc.marker, tools)
		if tc.repair {
			require.JSONEq(t, `{"type":"object","required":["item"],"properties":{"item":{"type":"integer"}},"additionalProperties":{"type":"integer"}}`, string(tools[0].Parameters))
		} else {
			require.Equal(t, raw, string(tools[0].Parameters))
		}
	}
}
