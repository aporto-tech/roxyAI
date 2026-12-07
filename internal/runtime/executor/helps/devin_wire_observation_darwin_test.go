package helps

import (
	"bytes"
	"compress/gzip"
	"encoding/binary"
	"strings"
	"testing"

	"github.com/MoeForge/moego/json"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"google.golang.org/protobuf/encoding/protowire"
)

func observedContract(t *testing.T) *DevinStructuredOutput {
	t.Helper()
	old := devinJSONDiagnosticDirectory
	devinJSONDiagnosticDirectory = t.TempDir()
	t.Cleanup(func() { devinJSONDiagnosticDirectory = old })
	s := diagnosticContract(t)
	s.SetUpstreamModel("gemini-3-8-flash-medium")
	s.BeginWireObservation()
	require.NotNil(t, s.wireObservation)
	return s
}

func observedTextField(payload []byte, field protowire.Number, text []byte) []byte {
	return protowire.AppendBytes(protowire.AppendTag(payload, field, protowire.BytesType), text)
}

func TestDevinWireObservationNativeMetadataAndCompression(t *testing.T) {
	for _, compressed := range []bool{false, true} {
		t.Run(map[bool]string{false: "plain", true: "gzip"}[compressed], func(t *testing.T) {
			s := observedContract(t)
			timestamp := protowire.AppendVarint(protowire.AppendTag(nil, 1, protowire.VarintType), 123)
			frame := protowire.AppendVarint(protowire.AppendTag(nil, 2, protowire.VarintType), 0)
			frame = observedTextField(frame, 2, timestamp)
			frame = observedTextField(frame, 1, []byte("private-metadata"))
			frame = observedTextField(frame, 9, []byte("PRIVATE_REASONING"))
			frame = protowire.AppendFixed64(protowire.AppendTag(frame, 12, protowire.Fixed64Type), 0)
			frame = protowire.AppendFixed32(protowire.AppendTag(frame, 30, protowire.Fixed32Type), 0)
			frame = observedTextField(frame, 7, []byte{0})
			frame = observedTextField(frame, 3, []byte(`{"answer":`))
			frame = observedTextField(frame, 3, []byte(`1}`))
			frame = observedTextField(frame, 17, []byte("PRIVATE_MESSAGE_ID"))
			flag := ConnectFlagData
			wirePayload := frame
			if compressed {
				var packed bytes.Buffer
				gz := gzip.NewWriter(&packed)
				_, err := gz.Write(frame)
				require.NoError(t, err)
				require.NoError(t, gz.Close())
				wirePayload = packed.Bytes()
				flag = ConnectFlagCompressed
			}
			wire := make([]byte, 5)
			wire[0] = flag
			binary.BigEndian.PutUint32(wire[1:], uint32(len(wirePayload)))
			wire = append(wire, wirePayload...)
			gotFlag, payload, err := ReadConnectFrame(bytes.NewReader(wire))
			require.NoError(t, err)
			s.ObserveWireFrame(gotFlag, payload)
			primary, err := ParseDevinFrame(payload)
			require.NoError(t, err)
			assert.Equal(t, `{"answer":1}`, primary.ContentText)
			s.ObserveWireFrame(ConnectFlagEndStream, []byte(`{}`))
			s.CompareWireContent(primary.ContentText)
			p := s.wireDiagnostic()
			require.NotNil(t, p)
			assert.Equal(t, "complete", p.Coverage)
			assert.True(t, p.Equal)
			assert.Equal(t, 2, p.TextFields)
			assert.Equal(t, 1, p.Messages)
			assert.Equal(t, "incoming_json_valid", p.Attribution)
			assert.Equal(t, map[bool]int{false: 0, true: 1}[compressed], p.Compressed)
			encoded, err := json.Marshal(p)
			require.NoError(t, err)
			assert.NotContains(t, string(encoded), "PRIVATE")
			assert.NotContains(t, string(encoded), "private-metadata")
		})
	}
}

func TestDevinWireObservationAttributionAndHypotheses(t *testing.T) {
	yes, no := true, false
	for _, tc := range []struct {
		name              string
		messages          []string
		local             string
		want              string
		equal             int
		prefix            int
		dedup, desnapshot *bool
	}{
		{name: "malformed incoming", messages: []string{`{"answer":!}`}, want: "incoming_incremental_json_invalid"},
		{name: "local duplicate injection", messages: []string{`{"answer":1}`}, local: `{"answer":1}{"answer":1}`, want: "local_accumulation_mismatch"},
		{name: "local byte dropped", messages: []string{`{"answer":1}`}, local: `{"answer":}`, want: "local_accumulation_mismatch"},
		{name: "incoming identical text messages", messages: []string{`{`, `"answer":1`, ``, `"answer":1`, `}`}, want: "incoming_overlap_hypothesis", equal: 1, dedup: &yes},
		{name: "incoming growing snapshots", messages: []string{`{"answer":`, ``, `{"answer":1`, ``, `{"answer":1}`}, want: "incoming_overlap_hypothesis", prefix: 2, desnapshot: &yes},
		{name: "repeated text may be legitimate", messages: []string{`{"answer":`, `1`, `1`, `}`}, want: "incoming_json_valid", equal: 1, dedup: &yes},
		{name: "invalid hypothetical is not replay evidence", messages: []string{`{`, `private`, `private`, `}`}, want: "incoming_incremental_json_invalid", equal: 1, dedup: &no},
	} {
		t.Run(tc.name, func(t *testing.T) {
			s := observedContract(t)
			var original strings.Builder
			for _, text := range tc.messages {
				s.ObserveWireFrame(ConnectFlagData, observedTextField(nil, 3, []byte(text)))
				original.WriteString(text)
			}
			s.ObserveWireFrame(ConnectFlagEndStream, []byte(`{}`))
			local := original.String()
			if tc.local != "" {
				local = tc.local
			}
			s.CompareWireContent(local)
			p := s.wireDiagnostic()
			assert.Equal(t, tc.want, p.Attribution)
			assert.Equal(t, tc.equal, p.EqualMessages)
			assert.Equal(t, tc.prefix, p.PrefixMessages)
			if tc.dedup != nil {
				require.NotNil(t, p.DedupValid)
				assert.Equal(t, *tc.dedup, *p.DedupValid)
			}
			if tc.desnapshot != nil {
				require.NotNil(t, p.DesnapshotValid)
				assert.Equal(t, *tc.desnapshot, *p.DesnapshotValid)
			}
		})
	}
}

func TestDevinWireObservationUnknownBoundariesAndNoActivation(t *testing.T) {
	for _, tc := range []struct {
		name  string
		frame []byte
		want  string
	}{
		{"missing", observedTextField(nil, 9, []byte("private reasoning")), "missing_text"},
		{"empty", observedTextField(nil, 3, nil), "empty_text"},
		{"text wrong wire kind", protowire.AppendVarint(protowire.AppendTag(nil, 3, protowire.VarintType), 0), "unmapped_text_encoding"},
		{"invalid zero field", []byte{0}, "invalid_wire"},
		{"truncated length", []byte{26, 10, 1}, "invalid_wire"},
		{"unsupported group", protowire.AppendTag(nil, 30, protowire.StartGroupType), "unsupported_wire_encoding"},
		{"bounded", observedTextField(nil, 3, bytes.Repeat([]byte("x"), devinWireObservationByteLimit+1)), "observation_limit"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			s := observedContract(t)
			s.ObserveWireFrame(0, tc.frame)
			s.ObserveWireFrame(2, nil)
			s.CompareWireContent("")
			p := s.wireDiagnostic()
			assert.Equal(t, "unknown", p.Coverage)
			assert.Equal(t, "unknown", p.Attribution)
			assert.Equal(t, tc.want, p.Unknown)
		})
	}
	s := observedContract(t)
	s.SetUpstreamModel("PRIVATE_UNMAPPED_MODEL")
	s.wireObservation = nil
	s.BeginWireObservation()
	assert.Nil(t, s.wireObservation)
	s.SetUpstreamModel("gemini-3-8-flash")
	devinJSONDiagnosticDirectory = ""
	s.BeginWireObservation()
	assert.Nil(t, s.wireObservation)
	var absent *DevinStructuredOutput
	absent.BeginWireObservation()
	absent.ObserveWireFrame(0, nil)
	absent.CompareWireContent("")
}

func TestDevinWireDiagnosticMaximumRecordAndSyntaxPrivacy(t *testing.T) {
	s := observedContract(t)
	s.ObserveWireFrame(0, observedTextField(nil, 3, []byte(`{"PRIVATE_KEY":!}`)))
	s.ObserveWireFrame(2, nil)
	s.CompareWireContent(`{"PRIVATE_KEY":!}`)
	p := s.wireDiagnostic()
	require.NotNil(t, p.Incoming)
	assert.Equal(t, "syntax", p.Incoming.Class)
	assert.Equal(t, "invalid_value", p.Incoming.Syntax)
	yes := true
	p.DedupValid = &yes
	p.DesnapshotValid = &yes
	p.Unknown = "unsupported_wire_encoding"
	for _, n := range []*int{&p.Messages, &p.Compressed, &p.TextMessages, &p.TextFields, &p.EmptyFields, &p.TextBytes, &p.AccumulatedBytes, &p.EqualMessages, &p.PrefixMessages} {
		*n = devinWireObservationByteLimit
	}
	profile := devinJSONFailureProfile{Version: 1, UTC: "2026-12-04T05:59:59.999999999Z", Model: "gemini-3-8-flash", RequestHash: strings.Repeat("a", 64), Reason: "incoming_incremental_json_invalid", Finish: "content_filter", Wrapper: "prefix_or_unrecognized_fence", Original: *p.Incoming, Inner: p.Incoming, Wire: p}
	profile.Deep = &devinDeepDiagnostic{Instruction: "changed_or_missing", State: "mapped", Cause: "structural_syntax", Syntax: "missing_comma_or_close", Offset: devinJSONLimit, Frame: 8192, FrameUTC: "2026-12-04T05:59:59.999999999Z", ReadElapsedNS: 9223372036854775807, RefusalAfterNS: 9223372036854775807}
	profile.Dropped = 18446744073709551615
	data, err := json.Marshal(profile)
	require.NoError(t, err)
	assert.LessOrEqual(t, len(data), 2048)
	assert.NotContains(t, string(data), "PRIVATE_KEY")
	assert.NotContains(t, string(data), "digest")
	assert.NotContains(t, string(data), "sha256")
}
