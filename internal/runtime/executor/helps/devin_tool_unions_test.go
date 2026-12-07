package helps

import (
	"bytes"
	"crypto/sha256"
	"encoding/hex"
	"net/http"
	"testing"

	"github.com/MoeForge/moego/ojson"
	"github.com/santhosh-tekuri/jsonschema/v6"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestDevinToolUnionPreservesSchemaSemantics(t *testing.T) {
	for _, tc := range []struct{ name, raw string }{
		{"nullable", `{"type":["string","null"],"default":null}`},
		{"numeric enum", `{"type":["string","integer","null"],"enum":["alpha",1.0,10e-1,9007199254740993,1.1,null]}`},
		{"overlapping number and integer", `{"type":["number","integer"],"enum":[1,1.5,1e1]}`},
		{"enum removes impossible null", `{"type":["string","null"],"enum":["alpha","beta"]}`},
		{"array constraints", `{"type":["array","null"],"items":{"type":"string"},"minItems":1,"default":null}`},
	} {
		t.Run(tc.name, func(t *testing.T) {
			got := normalizeDevinToolUnions([]byte(tc.raw))
			require.NotEqual(t, tc.raw, string(got))
			compile := func(raw []byte) *jsonschema.Schema {
				v, err := jsonschema.UnmarshalJSON(bytes.NewReader(raw))
				require.NoError(t, err)
				c := jsonschema.NewCompiler()
				c.DefaultDraft(jsonschema.Draft2020)
				c.UseLoader(nil)
				require.NoError(t, c.AddResource("urn:union-fixture", v))
				s, err := c.Compile("urn:union-fixture")
				require.NoError(t, err)
				return s
			}
			before, after := compile([]byte(tc.raw)), compile(got)
			for _, sample := range []string{`null`, `true`, `false`, `"alpha"`, `"beta"`, `"other"`, `0`, `1`, `1.0`, `1.1`, `10`, `9007199254740993`, `9007199254740992`, `[]`, `["a"]`, `[1]`, `{}`} {
				instance, err := jsonschema.UnmarshalJSON(bytes.NewBufferString(sample))
				require.NoError(t, err)
				assert.Equal(t, before.Validate(instance) == nil, after.Validate(instance) == nil, sample+" -> "+string(got))
			}
		})
	}
}

func TestDevinToolUnionPrecisionAndLiterals(t *testing.T) {
	raw := []byte(`{"type":"object","properties":{"v":{"type":["integer","null"],"enum":[9007199254740993,1.0,10e-1,null],"default":{"type":["unrelated","literal"],"$ref":"literal","value":9007199254740993}}},"examples":[{"type":["do","not","touch"]}]}`)
	got := normalizeDevinToolUnions(raw)
	require.NotEqual(t, string(raw), string(got))
	assert.Contains(t, string(got), "9007199254740993")
	assert.Equal(t, ojson.GetBytesNoCopy(raw, "properties.v.default").Raw, ojson.GetBytesNoCopy(got, "properties.v.default").Raw)
	assert.Equal(t, ojson.GetBytesNoCopy(raw, "examples").Raw, ojson.GetBytesNoCopy(got, "examples").Raw)
	assert.Equal(t, `[9007199254740993,1.0,10e-1]`, ojson.GetBytesNoCopy(got, "properties.v.anyOf.0.enum").Raw)
	for _, tc := range []struct {
		n       string
		integer bool
	}{{"1", true}, {"1.0", true}, {"10e-1", true}, {"1.0000000000000000001", false}, {"9007199254740993", true}, {"1e99999", true}, {"1e-99999", false}, {"-0.0", true}} {
		got, ok := devinToolInteger(tc.n)
		assert.True(t, ok)
		assert.Equal(t, tc.integer, got, tc.n)
	}
}

func TestDevinToolUnionSkipsRiskySchemasAndNoops(t *testing.T) {
	for _, raw := range []string{
		`{"properties":{"a":{"type":["string","null"]}},"custom":{"$ref":"#/properties/a/type/0"}}`,
		`{"properties":{"a":{"type":["string","null"]}},"custom":[{"type":["integer","null"]}]}`,
		`{"type":["string","null"],"custom":true}`,
		`{"$recursiveAnchor":true,"type":["string","null"]}`,
		`{"$dynamicRef":"#X","type":["string","null"]}`,
		`{"$recursiveRef":"#","type":["string","null"]}`,

		`{"type":"object","properties":{"dot.key":{"type":["string","null"]}}}`,
		`{"type":["string","null"],"type":["integer","null"]}`,
		`{"properties":{"a":{"type":["string","null"]},"a":{"type":["integer","null"]}}}`,
		`{"type":"object","properties":{"v":{"type":"string"}}}`,
		`{"$schema":"https://json-schema.org/draft/2020-12/schema","type":["string","null"]}`,
		`{"type":"object","$defs":{"X":{"type":"string"}},"properties":{"v":{"type":["string","null"]},"ref":{"$ref":"#/$defs/X"}}}`,
		`{"$id":"urn:example","type":["string","null"]}`,
		`{"type":["string","null"],"pattern":"a"}`,
		`{"type":["array","null"],"items":[{"type":"string"}]}`,
		`{"type":["array","null"],"maxItems":2}`,
		`{"type":["string","null"],"anyOf":[{"const":"a"}]}`,
		`{"type":["object","null"],"enum":[{},null]}`,
		`{"type":["string","string"]}`,
		`{"type":"object","properties":{"":{"type":["string","null"]}}}`,
		`{"type":["integer","null"],"enum":[1e9999999999999999999999999999999]}`,
	} {
		assert.Equal(t, raw, string(normalizeDevinToolUnions([]byte(raw))))
	}
}

func TestDevinFlashToolUnionScope(t *testing.T) {
	previous := devinJSONPrefixGuardDigest
	t.Cleanup(func() { devinJSONPrefixGuardDigest = previous })
	sum := sha256.Sum256([]byte("union-fixture"))
	devinJSONPrefixGuardDigest = hex.EncodeToString(sum[:])
	raw := []byte(`{"type":["string","null"]}`)
	for _, uid := range []string{"gemini-3-8-flash", "gemini-3-8-flash-low", "gemini-3-8-flash-medium", "gemini-3-8-flash-high", "gemini-3-9-flash", "gemini-3-10-flash", "gemini-3-8-flash-lite", "gpt-5-5"} {
		for _, marker := range []string{"union-fixture", "wrong", ""} {
			tools := []DevinTool{{Name: "kept", Description: "kept", Parameters: raw}}
			NormalizeDevinFlashToolSchemas(uid, http.Header{"X-Aporto-Flash-Json-Guard": {marker}}, tools)
			want := (uid == "gemini-3-8-flash" || uid == "gemini-3-8-flash-low" || uid == "gemini-3-8-flash-medium" || uid == "gemini-3-8-flash-high") && marker == "union-fixture"
			assert.Equal(t, want, string(tools[0].Parameters) != string(raw), uid+"/"+marker)
			assert.Equal(t, "kept", tools[0].Name)
			assert.Equal(t, "kept", tools[0].Description)
		}
	}
	assert.Equal(t, `{"type":["string","null"]}`, string(raw), "client schema bytes stay intact")
}

func TestDevinGoogleToolUnionScope(t *testing.T) {
	previous := devinJSONPrefixGuardDigest
	t.Cleanup(func() { devinJSONPrefixGuardDigest = previous })
	sum := sha256.Sum256([]byte("union-fixture"))
	devinJSONPrefixGuardDigest = hex.EncodeToString(sum[:])
	raw := []byte(`{"type":["string","null"]}`)
	for _, tc := range []struct {
		uid  string
		want bool
	}{
		{"gemini-3-5-flash", true},
		{"gemini-3-5-flash-minimal", true},
		{"gemini-3-5-flash-low", true},
		{"gemini-3-5-flash-medium", true},
		{"gemini-3-5-flash-high", true},
		{"gemini-3-6-flash", true},
		{"gemini-3-6-flash-minimal", true},
		{"gemini-3-6-flash-low", true},
		{"gemini-3-6-flash-medium", true},
		{"gemini-3-6-flash-high", true},
		{"gemini-3-7-flash", true},
		{"gemini-3-7-flash-low", true},
		{"gemini-3-7-flash-medium", true},
		{"gemini-3-7-flash-high", true},
		{"gemini-3-8-flash", true},
		{"gemini-3-8-flash-low", true},
		{"gemini-3-8-flash-medium", true},
		{"gemini-3-8-flash-high", true},
		{"gemini-4-argon", true},
		{"gemini-4-argon-low", true},
		{"gemini-4-argon-medium", true},
		{"gemini-4-argon-high", true},
		{"gemini-4-carbon", true},
		{"gemini-4-carbon-low", true},
		{"gemini-4-carbon-medium", true},
		{"gemini-4-carbon-high", true},
		{"gemini-4-hydrogen", true},
		{"gemini-4-hydrogen-low", true},
		{"gemini-4-hydrogen-medium", true},
		{"gemini-4-hydrogen-high", true},
		{"gemini-4-hydrogen-xhigh", true},
		{"gemini-4-neon", true},
		{"gemini-4-neon-low", true},
		{"gemini-4-neon-medium", true},
		{"gemini-4-neon-high", true},
		{"gemini-4-neon-xhigh", true},
		{"gemini-3-5-flash-none", false},
		{"gemini-3-6-flash-xhigh", false},
		{"gemini-3-7-flash-minimal", false},
		{"gemini-3-8-flash-xhigh", false},
		{"gemini-4-argon-xhigh", false},
		{"gemini-4-carbon-xhigh", false},
		{"gemini-4-hydrogen-max", false},
		{"gemini-4-neon-max", false},
		{"gemini-4-neon-xhigh-fast", false},
		{"gemini-4-neon-preview", false},
		{"devin/gemini-4-neon", false},
		{"gemini-3-9-flash", false},
		{"deepseek-v4-pro", false},
	} {
		for _, markers := range [][]string{{"union-fixture"}, {"wrong"}, nil, {"union-fixture", "union-fixture"}} {
			tools := []DevinTool{{Name: "kept", Description: "kept", Parameters: raw}}
			NormalizeDevinFlashToolSchemas(tc.uid, http.Header{"X-Aporto-Flash-Json-Guard": markers}, tools)
			want := tc.want && len(markers) == 1 && markers[0] == "union-fixture"
			assert.Equal(t, want, string(tools[0].Parameters) != string(raw), "%s/%v", tc.uid, markers)
			assert.Equal(t, "kept", tools[0].Name)
			assert.Equal(t, "kept", tools[0].Description)
		}
	}
	assert.Equal(t, `{"type":["string","null"]}`, string(raw), "client schema bytes stay intact")
}
