package helps

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/MoeForge/moego/json"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func waitDevinJSONDiagnostics(t *testing.T) {
	t.Helper()
	require.Eventually(t, func() bool { return devinJSONDiagnosticPending.Load() == 0 }, 5*time.Second, time.Millisecond)
}

func diagnosticContract(t *testing.T) *DevinStructuredOutput {
	t.Helper()
	s, err := ParseDevinStructuredOutput([]byte(`{"response_format":{"type":"json_schema","json_schema":{"strict":true,"schema":{"type":"object","properties":{"answer":{"type":"integer"}},"required":["answer"],"additionalProperties":false}}}}`), nil)
	require.NoError(t, err)
	return s
}

func TestDevinJSONDiagnosticClassification(t *testing.T) {
	s := diagnosticContract(t)
	for _, tc := range []struct{ name, text, want string }{
		{"syntax", `{"answer":!}`, "syntax"},
		{"truncated", `{"answer":`, "truncated"},
		{"duplicate", `{"answer":1,"answer":2}`, "duplicate_key"},
		{"trailing", `{"answer":1} {}`, "trailing_data"},
		{"schema", `{"answer":"PRIVATE_TEXT"}`, "schema_mismatch"},
		{"depth", strings.Repeat("[", 66) + "0" + strings.Repeat("]", 66), "depth_limit"},
		{"size", strings.Repeat(" ", devinJSONLimit+1), "size_limit"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			p := s.jsonParseProfile(tc.text)
			assert.Equal(t, tc.want, p.Class)
			assert.GreaterOrEqual(t, p.Offset, int64(0))
			assert.Equal(t, len(tc.text), p.Bytes)
		})
	}
}

func TestDevinJSONDiagnosticPrivacyScopePublicParityAndRing(t *testing.T) {
	dir := t.TempDir()
	require.NoError(t, os.Chmod(dir, 0700))
	old := devinJSONDiagnosticDirectory
	devinJSONDiagnosticDirectory = dir
	t.Cleanup(func() { devinJSONDiagnosticDirectory = old })
	s := diagnosticContract(t)
	s.SetUpstreamModel("gpt-6-2-sol-low")
	raw := `{"PRIVATE_KEY":"PRIVATE_TEXT"}`
	original := s.Validate(raw, nil, "")
	_, _, err := s.ValidatedTextRange(raw, nil, "")
	require.EqualError(t, err, original.Error())
	var public DevinStructuredOutputError
	require.ErrorAs(t, err, &public)
	assert.Equal(t, 422, public.StatusCode())
	waitDevinJSONDiagnostics(t)
	entries, err := filepath.Glob(filepath.Join(dir, "[0-9]*.json"))
	require.NoError(t, err)
	require.Len(t, entries, 1)
	data, err := os.ReadFile(entries[0])
	require.NoError(t, err)
	assert.NotContains(t, string(data), "PRIVATE")
	assert.NotContains(t, string(data), "answer")
	var profile devinJSONFailureProfile
	require.NoError(t, json.Unmarshal(data, &profile))
	assert.Equal(t, "schema_mismatch", profile.Reason)
	s.SetUpstreamModel("CLIENT_PRIVATE_MODEL")
	assert.Equal(t, "unknown", s.diagnosticModel)
	_, _, err = s.ValidatedTextRange(`{"answer":1}`, []DevinToolCall{{Name: "PRIVATE_TOOL"}}, "length")
	require.Error(t, err)
	waitDevinJSONDiagnostics(t)
	entries, _ = filepath.Glob(filepath.Join(dir, "[0-9]*.json"))
	require.Len(t, entries, 2)
	found := false
	for _, name := range entries {
		data, err = os.ReadFile(name)
		require.NoError(t, err)
		assert.NotContains(t, string(data), "PRIVATE")
		require.NoError(t, json.Unmarshal(data, &profile))
		if profile.Reason == "undeclared_tool" {
			found = true
			assert.Equal(t, "length", profile.Finish)
		}
	}
	assert.True(t, found)
	// Repeated failures rotate a fixed-size ring and retain private permissions.
	for i := 0; i < 130; i++ {
		_, _, err = s.ValidatedTextRange(raw, nil, "content_filter")
		require.Error(t, err)
		waitDevinJSONDiagnostics(t)
	}
	waitDevinJSONDiagnostics(t)
	entries, _ = filepath.Glob(filepath.Join(dir, "[0-9]*.json"))
	require.Len(t, entries, 128)
	for _, name := range entries {
		info, err := os.Stat(name)
		require.NoError(t, err)
		assert.Equal(t, os.FileMode(0600), info.Mode().Perm())
		assert.LessOrEqual(t, info.Size(), int64(2049))
	}
}

func TestDevinJSONDiagnosticWrapperAndWriteFailure(t *testing.T) {
	dir := t.TempDir()
	require.NoError(t, os.Chmod(dir, 0700))
	old := devinJSONDiagnosticDirectory
	devinJSONDiagnosticDirectory = dir
	t.Cleanup(func() { devinJSONDiagnosticDirectory = old })
	s := diagnosticContract(t)
	s.SetUpstreamModel("claude-opus-5")
	text := "```json\n{\"answer\":1}\n``` PRIVATE_PROSE"
	_, _, err := s.ValidatedTextRange(text, nil, "")
	require.Error(t, err)
	waitDevinJSONDiagnostics(t)
	files, _ := filepath.Glob(filepath.Join(dir, "[0-9]*.json"))
	require.Len(t, files, 1)
	data, err := os.ReadFile(files[0])
	require.NoError(t, err)
	assert.NotContains(t, string(data), "PRIVATE")
	var profile devinJSONFailureProfile
	require.NoError(t, json.Unmarshal(data, &profile))
	assert.Equal(t, "trailing_data", profile.Wrapper)
	require.NotNil(t, profile.Inner)
	assert.Equal(t, "valid_json", profile.Inner.Class)
	// A bad sink cannot alter the public error or its status.
	devinJSONDiagnosticDirectory = files[0]
	original := s.Validate(text, nil, "")
	_, _, err = s.ValidatedTextRange(text, nil, "")
	require.EqualError(t, err, original.Error())
	waitDevinJSONDiagnostics(t)
}
