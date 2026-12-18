//go:build darwin

package helps

import (
	"os"
	"path/filepath"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/MoeForge/moego/json"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"google.golang.org/protobuf/encoding/protowire"
)

func deepText(parts ...string) []byte {
	var p []byte
	for _, part := range parts {
		p = protowire.AppendString(protowire.AppendTag(p, 3, protowire.BytesType), part)
	}
	return p
}

func deepDiagnosticSink(t *testing.T) string {
	t.Helper()
	dir := t.TempDir()
	require.NoError(t, os.Chmod(dir, 0700))
	old := devinJSONDiagnosticDirectory
	devinJSONDiagnosticDirectory = dir
	t.Cleanup(func() { waitDevinJSONDiagnostics(t); devinJSONDiagnosticDirectory = old })
	return dir
}

func TestDevinEarlyDiagnosisBeforeEOS(t *testing.T) {
	dir := deepDiagnosticSink(t)
	s := diagnosticContract(t)
	s.SetUpstreamModel("gemini-3-8-flash-medium")
	s.diagnosticRequestHash = strings.Repeat("a", 64)
	s.BeginWireObservation()
	s.BeginDeepObservation()
	at := time.Unix(1234567890, 0)
	o := s.deepObservation
	o.start, o.lastRead = at, at
	o.now = func() time.Time { return at }
	for _, part := range []string{"{\"private_canary\":\"", "newline\n"} {
		at = at.Add(time.Second)
		frame := deepText(part)
		s.ObserveWireFrame(0, frame)
		s.ObserveDeepFrame(0, frame)
	}
	s.CompareWireContent("{\"private_canary\":\"newline\n")
	g := &DevinJSONPrefixGuard{syntax: "invalid_string", offset: 27}
	at = at.Add(time.Millisecond)
	s.CaptureEarlyJSONFailure(g, 2)
	s.CaptureEarlyJSONFailure(g, 2)
	waitDevinJSONDiagnostics(t)
	files, err := filepath.Glob(filepath.Join(dir, "[0-9]*.json"))
	require.NoError(t, err)
	require.Len(t, files, 1)
	data, err := os.ReadFile(files[0])
	require.NoError(t, err)
	assert.NotContains(t, string(data), "private_canary")
	var p devinJSONFailureProfile
	require.NoError(t, json.Unmarshal(data, &p))
	assert.Equal(t, s.diagnosticRequestHash, p.RequestHash)
	assert.Equal(t, "pre_eos", p.Finish)
	assert.Equal(t, "irreparable_json_prefix", p.Reason)
	require.NotNil(t, p.Deep)
	assert.EqualValues(t, 2, p.Deep.Frame)
	assert.EqualValues(t, 27, p.Deep.Offset)
	assert.EqualValues(t, time.Millisecond, p.Deep.RefusalAfterNS)
	require.NotNil(t, p.Wire)
	assert.False(t, p.Wire.EOS)
	assert.True(t, p.Wire.Equal)
}

func TestDevinDeepRawOffsetsAndEveryChunkBoundary(t *testing.T) {
	deepDiagnosticSink(t)
	for _, tc := range []struct {
		name, text, syntax string
		offset             int64
	}{
		{"object_comma", `{"a":1 "b":2}`, "missing_comma_or_close", 8},
		{"colon", `{"a" 1}`, "missing_colon", 6},
		{"key", `{a:1}`, "invalid_key", 2},
		{"array_comma", `{"a":[1 2]}`, "missing_comma_or_close", 9},
		{"value", `{"a":!}`, "invalid_value", 6},
		{"escape", `{"a":"\q"}`, "invalid_escape", 8},
		{"control_in_string", "{\"a\":\"x\ny\"}", "invalid_string", 8},
		{"trailing_comma", `{"a":1,}`, "invalid_key", 8},
		{"extra_colon", `{"a"::1}`, "invalid_value", 6},
		{"number", `{"a":1e+}`, "invalid_number", 9},
		{"exponent_space", `{"a":1e+ `, "invalid_number", 9},
		{"decimal_point", `{"a":1.}`, "invalid_number", 8},
		{"escape_space", `{"a":"\ `, "invalid_escape", 8},
		{"leading_zero", `{"a":01}`, "missing_comma_or_close", 7},
		{"utf8_before_error", `{"a":"é" "b":2}`, "missing_comma_or_close", 11},
	} {
		t.Run(tc.name, func(t *testing.T) {
			// Feed the live guard one byte at a time. No possible prefix may be
			// rejected until the first byte that makes completion impossible.
			contract := diagnosticContract(t)
			contract.SetUpstreamModel("gemini-3-8-flash")
			guard := contract.NewJSONPrefixGuard(devinTestGuardHeader(t))
			require.NotNil(t, guard)
			defer guard.Close()
			for i := 0; i < int(tc.offset); i++ {
				require.Equal(t, i+1 == int(tc.offset), guard.Feed(tc.text[i:i+1]), "byte %d", i+1)
			}
			assert.Equal(t, tc.offset, guard.offset)
			assert.Equal(t, tc.syntax, guard.syntax)
			for split := 0; split <= len(tc.text); split++ {
				s := diagnosticContract(t)
				s.BeginDeepObservation()
				start := time.Date(2026, 12, 4, 1, 0, 0, 0, time.UTC)
				now := start
				s.deepObservation.now = func() time.Time { return now }
				s.deepObservation.start = start
				s.deepObservation.lastRead = start
				now = start.Add(time.Second)
				s.ObserveDeepFrame(ConnectFlagData, deepText(tc.text[:split]))
				now = start.Add(2 * time.Second)
				s.ObserveDeepFrame(ConnectFlagData, protowire.AppendVarint(protowire.AppendTag(nil, 5, protowire.VarintType), 1))
				now = start.Add(3 * time.Second)
				// Repeated field3 values and the compressed flag refer to the
				// already decoded ReadConnectFrame payload, with no byte rewrite.
				tail := tc.text[split:]
				s.ObserveDeepFrame(ConnectFlagCompressed, deepText(tail[:len(tail)/2], tail[len(tail)/2:]))
				now = start.Add(4 * time.Second)
				s.ObserveDeepFrame(ConnectFlagEndStream, []byte(`{}`))
				p := s.deepDiagnostic(tc.text, "syntax", "none", "", start.Add(7*time.Second))
				require.Equal(t, "mapped", p.State, "split=%d %+v", split, p)
				assert.Equal(t, tc.offset, p.Offset)
				assert.Equal(t, tc.syntax, p.Syntax)
				frame, read := uint32(3), 3*time.Second
				if int64(split) >= tc.offset {
					frame, read = 1, time.Second
				}
				assert.Equal(t, frame, p.Frame)
				assert.Equal(t, start.Add(read).Format(time.RFC3339Nano), p.FrameUTC)
				assert.EqualValues(t, read, p.ReadElapsedNS)
				assert.EqualValues(t, 7*time.Second-read, p.RefusalAfterNS)
			}
		})
	}
}

func TestDevinDeepDeferredCategoriesAndUncertainMapping(t *testing.T) {
	deepDiagnosticSink(t)
	for _, tc := range []struct{ text, class, wrapper, finish, state, cause string }{
		{`{"a":`, "truncated", "none", "", "deferred", "incomplete_json"},
		{`{"a":1e+`, "syntax", "none", "", "deferred", "incomplete_json"},
		{`{"a":1.`, "syntax", "none", "", "deferred", "incomplete_json"},
		{`{"a":"\`, "syntax", "none", "", "deferred", "incomplete_json"},
		{`{"a":t`, "syntax", "none", "", "deferred", "incomplete_json"},
		{`{}!`, "syntax", "none", "", "deferred", "trailing_data"},
		{`{"a":1e+`, "syntax", "none", "content_filter", "deferred", "incomplete_json"},
		{`1`, "schema_mismatch", "none", "", "not_syntax", "validator_category"},
		{`{"a":1,"a":2}`, "duplicate_key", "none", "", "not_syntax", "validator_category"},
		{strings.Repeat("[", 66) + "0" + strings.Repeat("]", 66), "depth_limit", "none", "", "not_syntax", "validator_category"},
		{`{} {}`, "trailing_data", "none", "", "deferred", "trailing_data"},
		{"```json\n{\"a\":!}\n```", "syntax", "whole", "", "deferred", "wrapper"},
		{`{"a":"\uD800"}`, "invalid_unicode_escape", "none", "", "deferred", "unicode"},
		{"{\"a\":\"\xff\"}", "invalid_utf8", "none", "", "deferred", "unicode"},
		{`{"a":!}`, "syntax", "none", "length", "mapped", "structural_syntax"},
		{`{"a":!}`, "syntax", "none", "content_filter", "mapped", "structural_syntax"},
	} {
		s := diagnosticContract(t)
		s.BeginDeepObservation()
		s.ObserveDeepFrame(0, deepText(tc.text))
		s.ObserveDeepFrame(2, nil)
		p := s.deepDiagnostic(tc.text, tc.class, tc.wrapper, tc.finish, time.Now())
		assert.Equal(t, tc.state, p.State)
		assert.Equal(t, tc.cause, p.Cause)
		if tc.state != "mapped" {
			assert.Zero(t, p.Offset)
			assert.Zero(t, p.Frame)
		}
	}
	s := diagnosticContract(t)
	s.BeginDeepObservation()
	s.ObserveDeepFrame(0, deepText(`{"a":?}`))
	s.ObserveDeepFrame(2, nil)
	p := s.deepDiagnostic(`{"a":!}`, "syntax", "none", "", time.Now())
	assert.Equal(t, "unknown", p.State)
	assert.Equal(t, "accumulation_mismatch", p.Cause)
	s = diagnosticContract(t)
	s.BeginDeepObservation()
	s.ObserveDeepFrame(0, deepText(`{"a":!}`))
	assert.Equal(t, "incomplete_wire", s.deepDiagnostic(`{"a":!}`, "syntax", "none", "", time.Now()).Cause)
}

func TestDevinDeepFinalField2AndBounds(t *testing.T) {
	deepDiagnosticSink(t)
	s := diagnosticContract(t)
	for _, tc := range []struct {
		payload []byte
		want    string
	}{
		{protowire.AppendString(protowire.AppendTag(nil, 2, 2), s.Instruction), "preserved"},
		{protowire.AppendString(protowire.AppendTag(nil, 2, 2), "changed"), "changed_or_missing"},
		{nil, "changed_or_missing"},
		{append(protowire.AppendString(protowire.AppendTag(nil, 2, 2), s.Instruction), 0xff), "unknown"},
		{append(protowire.AppendString(protowire.AppendTag(nil, 2, 2), s.Instruction), protowire.AppendString(protowire.AppendTag(nil, 2, 2), s.Instruction)...), "unknown"},
	} {
		before := append([]byte(nil), tc.payload...)
		s.ObserveFinalDevinRequest(tc.payload)
		assert.Equal(t, tc.want, s.deepObservation.instruction)
		assert.Equal(t, before, tc.payload)
	}
	s.BeginDeepObservation()
	for i := 0; i <= devinDeepSpanLimit; i++ {
		s.ObserveDeepFrame(0, deepText("x"))
	}
	assert.Equal(t, "frame_map_limit", s.deepObservation.unknown)
	assert.Nil(t, s.deepObservation.spans)
	assert.Nil(t, s.deepObservation.digest)
	s.BeginDeepObservation()
	s.deepObservation.unknown = ""
	s.ObserveDeepFrame(0, deepText(strings.Repeat("x", devinJSONLimit+1)))
	assert.Equal(t, "observation_limit", s.deepObservation.unknown)
	var absent *DevinStructuredOutput
	absent.ObserveFinalDevinRequest(nil)
	absent.BeginDeepObservation()
	absent.ObserveDeepFrame(0, nil)
}

func TestDevinDeepPrivacyAndNonblockingRingContention(t *testing.T) {
	dir := deepDiagnosticSink(t)
	s := diagnosticContract(t)
	s.Instruction += " UNIQUE_SCHEMA_CANARY_9317"
	s.ObserveFinalDevinRequest(protowire.AppendString(protowire.AppendTag(nil, 2, 2), s.Instruction))
	s.BeginDeepObservation()
	text := `{"UNIQUE_RESPONSE_CANARY_4729":!}`
	s.ObserveDeepFrame(0, deepText(text))
	s.ObserveDeepFrame(2, nil)
	_, _, err := s.ValidatedTextRange(text, nil, "")
	require.Error(t, err)
	waitDevinJSONDiagnostics(t)
	files, err := filepath.Glob(filepath.Join(dir, "[0-9]*.json"))
	require.NoError(t, err)
	require.Len(t, files, 1)
	data, err := os.ReadFile(files[0])
	require.NoError(t, err)
	assert.NotContains(t, string(data), "CANARY")
	assert.NotContains(t, string(data), "answer")
	assert.LessOrEqual(t, len(data), 2049)
	var profile devinJSONFailureProfile
	require.NoError(t, json.Unmarshal(data, &profile))
	require.NotNil(t, profile.Deep)
	assert.Equal(t, "preserved", profile.Deep.Instruction)
	assert.Equal(t, "mapped", profile.Deep.State)
	lock, err := os.OpenFile(filepath.Join(dir, ".lock"), os.O_RDWR, 0600)
	require.NoError(t, err)
	defer lock.Close()
	require.NoError(t, syscall.Flock(int(lock.Fd()), syscall.LOCK_EX))
	defer syscall.Flock(int(lock.Fd()), syscall.LOCK_UN)
	s.BeginDeepObservation()
	before := devinJSONDiagnosticDropped.Load()
	_, _, err = s.ValidatedTextRange(text, nil, "")
	require.Error(t, err)
	waitDevinJSONDiagnostics(t)
	assert.Greater(t, devinJSONDiagnosticDropped.Load(), before)
	assert.False(t, writeDevinJSONDiagnostic(dir, []byte(`{}`)))
}

func TestDevinDeepTerminalCaptureIsOnceAndAllowlisted(t *testing.T) {
	dir := deepDiagnosticSink(t)
	s := diagnosticContract(t)
	s.BeginDeepObservation()
	s.CaptureStrictTerminalFailure("UNTRUSTED_CANARY")
	s.CaptureStrictTerminalFailure("output_limit")
	s.CaptureStrictTerminalFailure("malformed_upstream_frame")
	_, _, err := s.ValidatedTextRange(`{"answer":!}`, nil, "")
	require.Error(t, err)
	waitDevinJSONDiagnostics(t)
	files, err := filepath.Glob(filepath.Join(dir, "[0-9]*.json"))
	require.NoError(t, err)
	require.Len(t, files, 1)
	data, err := os.ReadFile(files[0])
	require.NoError(t, err)
	var p devinJSONFailureProfile
	require.NoError(t, json.Unmarshal(data, &p))
	assert.Equal(t, "output_limit", p.Reason)
	assert.Equal(t, "not_validated", p.Original.Class)
	assert.Equal(t, "unknown", p.Deep.State)
	assert.Equal(t, "output_limit", p.Deep.Cause)
	assert.Zero(t, p.Deep.Offset)
	assert.Zero(t, p.Deep.Frame)
	assert.NotContains(t, string(data), "CANARY")
}

func TestDevinWireAttributionSeparatesPolicyAndSchema(t *testing.T) {
	deepDiagnosticSink(t)
	for _, tc := range []struct{ text, want string }{
		{`{"answer":1,"answer":2}`, "incoming_json_policy_rejected"},
		{`{"answer":1e999999}`, "incoming_json_policy_rejected"},
		{`{"answer":"x"}`, "incoming_json_valid"},
		{`{"answer":`, "incoming_json_incomplete"},
	} {
		s := diagnosticContract(t)
		s.SetUpstreamModel("gemini-3-8-flash")
		s.BeginWireObservation()
		s.ObserveWireFrame(0, deepText(tc.text))
		s.ObserveWireFrame(2, nil)
		s.CompareWireContent(tc.text)
		assert.Equal(t, tc.want, s.wireDiagnostic().Attribution)
	}
}

func TestDevinEarlySchemaDiagnosisAtClosingFrame(t *testing.T) {
	dir := deepDiagnosticSink(t)
	s := diagnosticContract(t)
	s.SetUpstreamModel("gemini-3-8-flash")
	g := s.NewJSONPrefixGuard(devinTestGuardHeader(t))
	require.NotNil(t, g)
	defer g.Close()
	s.BeginWireObservation()
	s.BeginDeepObservation()
	at := time.Unix(1234567890, 0)
	o := s.deepObservation
	o.start, o.lastRead = at, at
	o.now = func() time.Time { return at }
	const head = "{\"private_field_SENTINEL\":"
	const end = "\"private_value_SENTINEL\"}"
	for i, part := range []string{head, end} {
		at = at.Add(time.Second)
		frame := deepText(part)
		s.ObserveWireFrame(0, frame)
		s.ObserveDeepFrame(0, frame)
		require.Equal(t, i == 1, g.Feed(part))
	}
	s.CompareWireContent(head + end)
	at = at.Add(time.Millisecond)
	s.CaptureEarlyJSONFailure(g, 2)
	waitDevinJSONDiagnostics(t)
	files, err := filepath.Glob(filepath.Join(dir, "[0-9]*.json"))
	require.NoError(t, err)
	require.Len(t, files, 1)
	data, err := os.ReadFile(files[0])
	require.NoError(t, err)
	require.NotContains(t, string(data), "SENTINEL")
	var p devinJSONFailureProfile
	require.NoError(t, json.Unmarshal(data, &p))
	require.Equal(t, "pre_eos", p.Finish)
	require.Equal(t, "schema_mismatch", p.Reason)
	require.Equal(t, "schema_mismatch", p.Original.Class)
	require.Empty(t, p.Original.Syntax)
	require.NotNil(t, p.Deep)
	require.Equal(t, "schema_mismatch", p.Deep.Cause)
	require.Equal(t, "rejected_in_stream", p.Deep.State)
	require.EqualValues(t, len(head+end), p.Deep.Offset)
	require.EqualValues(t, 2, p.Deep.Frame)
	require.EqualValues(t, time.Millisecond, p.Deep.RefusalAfterNS)
	require.NotNil(t, p.Wire)
	require.False(t, p.Wire.EOS)
	require.True(t, p.Wire.Equal)
}
