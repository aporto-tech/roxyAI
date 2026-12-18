//go:build darwin

package helps

import (
	"bytes"
	"crypto/sha256"
	"errors"
	"hash"
	"io"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/MoeForge/moego/json"
	"google.golang.org/protobuf/encoding/protowire"
)

// shortcut: More than 2048 text-bearing frames report unknown; raise only when
// organic coverage justifies increasing the per-request 64-KiB span bound.
const devinDeepSpanLimit = 2048

type devinDeepSpan struct {
	end, frame uint32
	read       time.Time
}

// No response text is retained. Digest equality binds source byte offsets to the
// exact accumulation validated by the existing business path.
type devinDeepObservation struct {
	instruction               string
	unknown                   string
	now                       func() time.Time
	start                     time.Time
	lastRead                  time.Time
	digest                    hash.Hash
	spans                     []devinDeepSpan
	textBytes, frames, fields int
	sawEOS                    bool
	captured                  bool
}

type devinDeepDiagnostic struct {
	Instruction    string `json:"instruction"`
	State          string `json:"state"`
	Cause          string `json:"cause"`
	Syntax         string `json:"syntax,omitempty"`
	Offset         int64  `json:"offset,omitempty"`
	Frame          uint32 `json:"frame,omitempty"`
	FrameUTC       string `json:"frame_utc,omitempty"`
	ReadElapsedNS  int64  `json:"read_elapsed_ns,omitempty"`
	RefusalAfterNS int64  `json:"refusal_after_ns,omitempty"`
}

// ObserveFinalDevinRequest is read-only and must follow the final payload rules.
func (s *DevinStructuredOutput) ObserveFinalDevinRequest(payload []byte) {
	if s == nil || devinJSONDiagnosticDirectory == "" {
		return
	}
	o := &devinDeepObservation{instruction: "unknown", now: time.Now}
	s.deepObservation = o
	found := false
	fidelity := "changed_or_missing"
	for fields := 0; len(payload) > 0; fields++ {
		if fields >= devinWireObservationFieldLimit {
			return
		}
		number, kind, n := protowire.ConsumeTag(payload)
		if n < 0 {
			return
		}
		payload = payload[n:]
		if number == 2 {
			if found || kind != protowire.BytesType {
				o.instruction = "unknown"
				return
			}
			value, size := protowire.ConsumeBytes(payload)
			if size < 0 || len(value) > devinJSONLimit {
				return
			}
			found = true
			if s.Instruction != "" && bytes.Contains(value, []byte(s.Instruction)) {
				fidelity = "preserved"
			}
		}
		if kind == protowire.StartGroupType || kind == protowire.EndGroupType {
			return
		}
		size := protowire.ConsumeFieldValue(number, kind, payload)
		if size < 0 {
			o.instruction = "unknown"
			return
		}
		payload = payload[size:]
	}
	o.instruction = fidelity
}

func (s *DevinStructuredOutput) BeginDeepObservation() {
	if s == nil || devinJSONDiagnosticDirectory == "" {
		return
	}
	if s.deepObservation == nil {
		s.deepObservation = &devinDeepObservation{instruction: "unknown", now: time.Now}
	}
	o := s.deepObservation
	instruction, now := o.instruction, o.now
	*o = devinDeepObservation{instruction: instruction, now: now, digest: sha256.New()}
	o.start = now()
	o.lastRead = o.start
}

// Frames are 1-based, including metadata and EOS. Times mean ReadConnectFrame
// completed, not network arrival; the monotonic component measures intervals.
func (s *DevinStructuredOutput) ObserveDeepFrame(flag byte, payload []byte) {
	if s == nil || s.deepObservation == nil {
		return
	}
	o := s.deepObservation
	if o.digest == nil || o.unknown != "" {
		return
	}
	read := o.now()
	o.frames++
	if read.Before(o.lastRead) {
		o.stop("clock_unknown")
		return
	}
	o.lastRead = read
	if o.frames > 8192 {
		o.stop("observation_limit")
		return
	}
	if flag != ConnectFlagData && flag != ConnectFlagCompressed && flag != ConnectFlagEndStream && flag != ConnectFlagCompressed|ConnectFlagEndStream {
		o.stop("unsupported_connect_flag")
		return
	}
	if flag&ConnectFlagEndStream != 0 {
		o.sawEOS = true
		return
	}
	if o.sawEOS {
		o.stop("data_after_eos")
		return
	}
	before := o.textBytes
	for len(payload) > 0 {
		o.fields++
		if o.fields > devinWireObservationFieldLimit {
			o.stop("observation_limit")
			return
		}
		number, kind, n := protowire.ConsumeTag(payload)
		if n < 0 {
			o.stop("invalid_wire")
			return
		}
		payload = payload[n:]
		if number == 3 {
			if kind != protowire.BytesType {
				o.stop("unmapped_text_encoding")
				return
			}
			value, size := protowire.ConsumeBytes(payload)
			if size < 0 {
				o.stop("invalid_wire")
				return
			}
			if len(value) > devinJSONLimit-o.textBytes {
				o.stop("observation_limit")
				return
			}
			o.textBytes += len(value)
			_, _ = o.digest.Write(value)
		}
		if kind == protowire.StartGroupType || kind == protowire.EndGroupType {
			o.stop("invalid_wire")
			return
		}
		size := protowire.ConsumeFieldValue(number, kind, payload)
		if size < 0 {
			o.stop("invalid_wire")
			return
		}
		payload = payload[size:]
	}
	if o.textBytes != before {
		if len(o.spans) == devinDeepSpanLimit {
			o.stop("frame_map_limit")
			return
		}
		if len(o.spans) == cap(o.spans) {
			spans := make([]devinDeepSpan, len(o.spans), min(devinDeepSpanLimit, max(16, cap(o.spans)*2)))
			copy(spans, o.spans)
			o.spans = spans
		}
		o.spans = append(o.spans, devinDeepSpan{end: uint32(o.textBytes), frame: uint32(o.frames), read: read})
	}
}

func (o *devinDeepObservation) stop(cause string) {
	o.unknown = cause
	o.spans = nil
	o.digest = nil
}

// CaptureStrictTerminalFailure covers typed local 422 exits before validation.
func (s *DevinStructuredOutput) CaptureStrictTerminalFailure(cause string) {
	switch cause {
	case "output_limit", "stream_buffer_limit", "malformed_upstream_frame":
		s.captureJSONFailure("", nil, "", cause)
	}
}

func (s *DevinStructuredOutput) deepDiagnostic(content, originalClass, wrapper, finish string, terminal time.Time) *devinDeepDiagnostic {
	o := s.deepObservation
	p := &devinDeepDiagnostic{Instruction: "unknown", State: "unknown", Cause: "not_observed"}
	if o == nil {
		return p
	}
	p.Instruction = o.instruction
	if !o.lastRead.IsZero() && terminal.Before(o.lastRead) {
		p.Cause = "clock_unknown"
		return p
	}
	if o.unknown != "" {
		p.Cause = o.unknown
		return p
	}
	if wrapper != "none" {
		p.State, p.Cause = "deferred", "wrapper"
		return p
	}

	if len(content) > devinJSONLimit {
		p.Cause = "observation_limit"
		return p
	}
	if !utf8.ValidString(content) || !validDevinJSONUnicode([]byte(content)) {
		p.State, p.Cause = "deferred", "unicode"
		return p
	}
	if originalClass == "trailing_data" {
		p.State, p.Cause = "deferred", "trailing_data"
		return p
	}
	if originalClass != "syntax" && originalClass != "truncated" {
		p.State, p.Cause = "not_syntax", "validator_category"
		return p
	}
	// Decode once, at terminal failure. The whole-buffer scanner can report
	// a synthetic space at EOF after an escape or exponent. The streaming
	// decoder distinguishes that EOF from an actual bad byte in a frame.
	decoder := json.NewDecoder(strings.NewReader(content))
	var raw json.RawMessage
	err := decoder.Decode(&raw)
	if err == nil {
		if strings.Trim(content[decoder.InputOffset():], " \t\r\n") != "" {
			p.State, p.Cause = "deferred", "trailing_data"
			return p
		}
		p.State, p.Cause = "not_syntax", "valid_json"
		return p
	}
	if errors.Is(err, io.EOF) || errors.Is(err, io.ErrUnexpectedEOF) {
		p.State, p.Cause = "deferred", "incomplete_json"
		return p
	}
	var syntax *json.SyntaxError
	if !errors.As(err, &syntax) {
		p.State, p.Cause = "deferred", "parser_unknown"
		return p
	}
	p.Syntax = devinJSONSyntaxClass(syntax.Error())
	if p.Syntax == "unknown" {
		p.State, p.Cause = "deferred", "parser_unknown"
		return p
	}
	if o.digest == nil || !o.sawEOS {
		p.Cause = "incomplete_wire"
		return p
	}
	actual := sha256.Sum256([]byte(content))
	if o.textBytes != len(content) || !bytes.Equal(o.digest.Sum(nil), actual[:]) {
		p.Cause = "accumulation_mismatch"
		return p
	}
	if syntax.Offset <= 0 || syntax.Offset > int64(o.textBytes) {
		p.Cause = "offset_unknown"
		return p
	}
	for _, span := range o.spans {
		if int64(span.end) < syntax.Offset {
			continue
		}
		if terminal.Before(span.read) {
			p.Cause = "clock_unknown"
			return p
		}
		p.State, p.Cause = "mapped", "structural_syntax"
		p.Offset, p.Frame = syntax.Offset, span.frame
		p.FrameUTC = span.read.UTC().Format(time.RFC3339Nano)
		p.ReadElapsedNS = span.read.Sub(o.start).Nanoseconds()
		p.RefusalAfterNS = terminal.Sub(span.read).Nanoseconds()
		return p
	}
	p.Cause = "offset_unknown"
	return p
}
