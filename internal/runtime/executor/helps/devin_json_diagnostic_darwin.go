//go:build darwin

package helps

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"syscall"
	"time"
	"unicode/utf8"

	"github.com/MoeForge/moego/json"
	"github.com/google/uuid"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/logging"
)

// Empty in ordinary builds. The local diagnostic build sets a private bounded directory.
var devinJSONDiagnosticDirectory string

var devinJSONDiagnosticDropped atomic.Uint64
var devinJSONDiagnosticPending atomic.Int64
var devinJSONDiagnosticStart sync.Once
var devinJSONDiagnosticQueue = make(chan devinJSONDiagnosticRecord, 16)

type devinJSONDiagnosticRecord struct {
	dir     string
	payload []byte
}

// A bounded nonblocking queue keeps filesystem stalls off the request path.
func enqueueDevinJSONDiagnostic(payload []byte) {
	enqueueDevinJSONDiagnosticRecord(devinJSONDiagnosticRecord{dir: devinJSONDiagnosticDirectory, payload: payload})
}

func enqueueDevinJSONDiagnosticRecord(record devinJSONDiagnosticRecord) {
	devinJSONDiagnosticStart.Do(func() {
		go func() {
			for record := range devinJSONDiagnosticQueue {
				if !writeDevinJSONDiagnostic(record.dir, record.payload) {
					devinJSONDiagnosticDropped.Add(1)
				}
				devinJSONDiagnosticPending.Add(-1)
			}
		}()
	})
	devinJSONDiagnosticPending.Add(1)
	select {
	case devinJSONDiagnosticQueue <- record:
	default:
		devinJSONDiagnosticPending.Add(-1)
		devinJSONDiagnosticDropped.Add(1)
	}
}

type devinJSONParseProfile struct {
	Syntax string `json:"syntax,omitempty"`
	Class  string `json:"class"`
	Offset int64  `json:"offset"`
	Bytes  int    `json:"bytes"`
	Start  string `json:"start"`
	End    string `json:"end"`
}

type devinJSONFailureProfile struct {
	Deep        *devinDeepDiagnostic   `json:"deep,omitempty"`
	Dropped     uint64                 `json:"dropped,omitempty"`
	Wire        *devinWireDiagnostic   `json:"wire,omitempty"`
	Reason      string                 `json:"reason"`
	Version     int                    `json:"version"`
	UTC         string                 `json:"utc"`
	Model       string                 `json:"model"`
	RequestHash string                 `json:"request_hash"`
	Finish      string                 `json:"finish"`
	Wrapper     string                 `json:"wrapper"`
	Original    devinJSONParseProfile  `json:"original"`
	Inner       *devinJSONParseProfile `json:"inner,omitempty"`
}

// SetDiagnosticRequestContext retains only a hash of the server-generated request UUID.
func (s *DevinStructuredOutput) SetDiagnosticRequestContext(ctx context.Context) {
	if devinJSONDiagnosticDirectory == "" || s == nil {
		return
	}
	id := logging.GetRequestID(ctx)
	if parsed, err := uuid.Parse(id); err != nil || parsed.Version() != 7 {
		return
	}
	hash := sha256.Sum256([]byte(id))
	s.diagnosticRequestHash = hex.EncodeToString(hash[:])
}

func (s *DevinStructuredOutput) captureJSONFailure(content string, tools []DevinToolCall, finish string, terminalCause ...string) {
	if devinJSONDiagnosticDirectory == "" || s == nil {
		return
	}
	if s.deepObservation != nil {
		if s.deepObservation.captured {
			return
		}
		s.deepObservation.captured = true
	}
	profile := devinJSONFailureProfile{Version: 2, UTC: time.Now().UTC().Format(time.RFC3339Nano), Model: s.diagnosticModel, RequestHash: s.diagnosticRequestHash, Finish: "unknown", Wrapper: "none"}
	terminal := time.Now()
	if s.deepObservation != nil {
		terminal = s.deepObservation.now()
	}
	if profile.Model == "" {
		profile.Model = "unknown"
	}
	switch finish {
	case "":
		profile.Finish = "complete"
	case "length":
		profile.Finish = "length"
	case "content_filter":
		profile.Finish = "content_filter"
	}
	profile.Wire = s.wireDiagnostic()
	if len(terminalCause) == 0 {
		profile.Original = s.jsonParseProfile(content)
	} else {
		profile.Original = devinJSONParseProfile{Class: "not_validated", Start: "empty", End: "empty"}
	}
	profile.Reason = profile.Original.Class
	for _, tool := range tools {
		if !s.tools[tool.Name] {
			profile.Reason = "undeclared_tool"
			break
		}
	}
	trimmed := strings.TrimSpace(content)
	header, body, hasLine := strings.Cut(trimmed, "\n")
	header = strings.TrimRight(header, " \t\r")
	if hasLine && (header == "```" || strings.EqualFold(header, "```json")) {
		profile.Wrapper = "missing_closer"
		if end := strings.Index(body, "\n```"); end >= 0 {
			profile.Wrapper = "whole"
			if strings.TrimSpace(body[end+4:]) != "" {
				profile.Wrapper = "trailing_data"
			}
			inner := s.jsonParseProfile(strings.TrimSuffix(body[:end], "\r"))
			profile.Inner = &inner
		}
	} else if strings.Contains(trimmed, "```") {
		profile.Wrapper = "prefix_or_unrecognized_fence"
	}
	profile.Dropped = devinJSONDiagnosticDropped.Load()
	if len(terminalCause) == 0 {
		profile.Deep = s.deepDiagnostic(content, profile.Original.Class, profile.Wrapper, finish, terminal)
	} else {
		profile.Reason = terminalCause[0]
		profile.Finish = "unknown"
		profile.Deep = &devinDeepDiagnostic{Instruction: "unknown", State: "unknown", Cause: terminalCause[0]}
		if s.deepObservation != nil {
			profile.Deep.Instruction = s.deepObservation.instruction
		}
	}
	enqueueDevinFailureProfile(profile)
}

// CaptureEarlyJSONFailure records the current frame's read and decision times;
// an interrupted response has no observed provider completion time.
func (s *DevinStructuredOutput) CaptureEarlyJSONFailure(g *DevinJSONPrefixGuard, frame int) {
	if s == nil || devinJSONDiagnosticDirectory == "" || s.deepObservation == nil || s.deepObservation.captured {
		return
	}
	o := s.deepObservation
	o.captured = true
	now := o.now()
	reason, class := "irreparable_json_prefix", "syntax"
	if g.schemaMismatch {
		reason, class = "schema_mismatch", "schema_mismatch"
	}
	deep := &devinDeepDiagnostic{Instruction: o.instruction, State: "rejected_in_stream", Cause: reason, Syntax: g.syntax, Offset: g.offset, Frame: uint32(frame)}
	if o.unknown == "" && !o.lastRead.IsZero() {
		deep.FrameUTC = o.lastRead.UTC().Format(time.RFC3339Nano)
		deep.ReadElapsedNS = o.lastRead.Sub(o.start).Nanoseconds()
		deep.RefusalAfterNS = now.Sub(o.lastRead).Nanoseconds()
	}
	profile := devinJSONFailureProfile{Version: 2, UTC: now.UTC().Format(time.RFC3339Nano), Model: s.diagnosticModel, RequestHash: s.diagnosticRequestHash, Finish: "pre_eos", Wrapper: "unknown", Reason: reason, Deep: deep, Wire: s.wireDiagnostic(),
		Original: devinJSONParseProfile{Class: class, Syntax: g.syntax, Offset: g.offset}, Dropped: devinJSONDiagnosticDropped.Load()}
	enqueueDevinFailureProfile(profile)
}

func enqueueDevinFailureProfile(profile devinJSONFailureProfile) {
	payload, err := json.Marshal(profile)
	if err != nil || len(payload) > 2048 {
		devinJSONDiagnosticDropped.Add(1)
		return
	}
	enqueueDevinJSONDiagnostic(payload)
}

// The private fixed-size ring is best effort; contention drops instead of waiting.
func writeDevinJSONDiagnostic(dir string, payload []byte) bool {
	if os.MkdirAll(dir, 0700) != nil {
		return false
	}
	info, err := os.Lstat(dir)
	if err != nil || !info.IsDir() || info.Mode().Perm() != 0700 {
		return false
	}
	lock, err := os.OpenFile(filepath.Join(dir, ".lock"), os.O_CREATE|os.O_RDWR|syscall.O_NOFOLLOW, 0600)
	if err != nil {
		return false
	}
	defer lock.Close()
	if syscall.Flock(int(lock.Fd()), syscall.LOCK_EX|syscall.LOCK_NB) != nil {
		return false
	}
	defer syscall.Flock(int(lock.Fd()), syscall.LOCK_UN)
	// Choose the oldest slot. Only 128 fixed names plus one temporary file are used.
	slot := 0
	oldest := time.Now()
	for i := 0; i < 128; i++ {
		entry, err := os.Lstat(filepath.Join(dir, fmt.Sprintf("%03d.json", i)))
		if os.IsNotExist(err) {
			slot = i
			break
		}
		if err != nil || !entry.Mode().IsRegular() {
			return false
		}
		if entry.ModTime().Before(oldest) {
			oldest = entry.ModTime()
			slot = i
		}
	}
	temporary := filepath.Join(dir, ".pending")
	_ = os.Remove(temporary)
	f, err := os.OpenFile(temporary, os.O_CREATE|os.O_EXCL|os.O_WRONLY|syscall.O_NOFOLLOW, 0600)
	if err != nil {
		return false
	}
	_, writeErr := f.Write(append(payload, '\n'))
	closeErr := f.Close()
	if writeErr != nil || closeErr != nil {
		_ = os.Remove(temporary)
		return false
	}
	if os.Rename(temporary, filepath.Join(dir, fmt.Sprintf("%03d.json", slot))) != nil {
		_ = os.Remove(temporary)
		return false
	}
	return true
}

func (s *DevinStructuredOutput) jsonParseProfile(content string) devinJSONParseProfile {
	p := devinJSONParseProfile{Class: "unknown", Bytes: len(content), Start: "empty", End: "empty"}
	trimmed := strings.TrimSpace(content)
	if trimmed != "" {
		p.Start = jsonBoundaryClass(trimmed[0])
		p.End = jsonBoundaryClass(trimmed[len(trimmed)-1])
	}
	if len(content) > devinJSONLimit {
		p.Class = "size_limit"
		return p
	}
	if !utf8.ValidString(content) {
		p.Class = "invalid_utf8"
		return p
	}
	if !validDevinJSONUnicode([]byte(content)) {
		p.Class = "invalid_unicode_escape"
		return p
	}
	d := json.NewDecoder(strings.NewReader(content))
	d.UseNumber()
	nodes := 8192
	v, err := readDevinJSONValue(d, 0, &nodes)
	p.Offset = d.InputOffset()
	if err != nil {
		var syntax *json.SyntaxError
		switch {
		case errors.Is(err, io.EOF), errors.Is(err, io.ErrUnexpectedEOF):
			p.Class = "truncated"
		case errors.As(err, &syntax):
			p.Class = "syntax"
			p.Offset = syntax.Offset
			p.Syntax = devinJSONSyntaxClass(syntax.Error())
		default:
			switch err.Error() {
			case "JSON complexity limit":
				p.Class = "depth_limit"
				if nodes < 0 {
					p.Class = "node_limit"
				}
			case "duplicate object key":
				p.Class = "duplicate_key"
			case "JSON number limit":
				p.Class = "number_limit"
			case "JSON exponent limit":
				p.Class = "exponent_limit"
			case "invalid object key":
				p.Class = "invalid_key_type"
			}
		}
		return p
	}
	if _, err = d.Token(); err != io.EOF {
		p.Class = "trailing_data"
		p.Offset = d.InputOffset()
		return p
	}
	p.Class = "valid_json"
	if s.schema.Validate(v) != nil {
		p.Class = "schema_mismatch"
	}
	return p
}

func jsonBoundaryClass(c byte) string {
	switch c {
	case '{', '}':
		return "object_delimiter"
	case '[', ']':
		return "array_delimiter"
	case '"':
		return "string_delimiter"
	case '`':
		return "fence_marker"
	case 't', 'f', 'n':
		return "literal"
	case '-', '0', '1', '2', '3', '4', '5', '6', '7', '8', '9':
		return "number"
	default:
		return "other"
	}
}

func safeDevinDiagnosticModel(uid string) string {
	switch uid {
	case "swe-1-6-slow":
		return "swe-1-6-slow"
	case "swe-2-1", "swe-2-1-high", "swe-2-1-low", "swe-2-1-max", "swe-2-1-medium", "swe-2-1-xhigh":
		return "swe-2-1"
	case "swe-2", "swe-2-high", "swe-2-max", "swe-2-medium":
		return "swe-2"
	case "swe-2-flash", "swe-2-flash-high", "swe-2-flash-max", "swe-2-flash-medium":
		return "swe-2-flash"
	case "claude-fable-5-2", "claude-fable-5-2-high", "claude-fable-5-2-low", "claude-fable-5-2-max", "claude-fable-5-2-medium", "claude-fable-5-2-xhigh":
		return "claude-fable-5-2"
	case "claude-opus-5-5", "claude-opus-5-5-high", "claude-opus-5-5-low", "claude-opus-5-5-max", "claude-opus-5-5-medium", "claude-opus-5-5-xhigh":
		return "claude-opus-5-5"
	case "gpt-6-2-astra", "gpt-6-2-astra-high", "gpt-6-2-astra-low", "gpt-6-2-astra-max", "gpt-6-2-astra-medium", "gpt-6-2-astra-xhigh":
		return "gpt-6-2-astra"
	case "gpt-6-astra", "gpt-6-astra-high", "gpt-6-astra-low", "gpt-6-astra-max", "gpt-6-astra-medium", "gpt-6-astra-xhigh":
		return "gpt-6-astra"
	case "gpt-6-sol", "gpt-6-sol-high", "gpt-6-sol-low", "gpt-6-sol-max", "gpt-6-sol-medium", "gpt-6-sol-none", "gpt-6-sol-xhigh":
		return "gpt-6-sol"
	case "gpt-6-luna", "gpt-6-luna-high", "gpt-6-luna-low", "gpt-6-luna-max", "gpt-6-luna-medium", "gpt-6-luna-none", "gpt-6-luna-xhigh":
		return "gpt-6-luna"
	case "gemini-4-carbon", "gemini-4-carbon-high", "gemini-4-carbon-low", "gemini-4-carbon-medium":
		return "gemini-4-carbon"
	case "kimi-k3-1-pro", "kimi-k3-1-pro-high", "kimi-k3-1-pro-low", "kimi-k3-1-pro-max", "kimi-k3-1-pro-medium":
		return "kimi-k3-1-pro"
	case "glm-5-3", "glm-5-3-high", "glm-5-3-low", "glm-5-3-max":
		return "glm-5-3"
	case "claude-sonnet-5-5", "claude-sonnet-5-5-high", "claude-sonnet-5-5-low", "claude-sonnet-5-5-max", "claude-sonnet-5-5-medium", "claude-sonnet-5-5-xhigh":
		return "claude-sonnet-5-5"
	case "gemini-3-8-flash", "gemini-3-8-flash-high", "gemini-3-8-flash-low", "gemini-3-8-flash-medium":
		return "gemini-3-8-flash"
	case "claude-opus-4-7", "claude-opus-4-7-high", "claude-opus-4-7-low", "claude-opus-4-7-max", "claude-opus-4-7-medium", "claude-opus-4-7-xhigh":
		return "claude-opus-4-7"
	case "claude-opus-4-8", "claude-opus-4-8-high", "claude-opus-4-8-low", "claude-opus-4-8-max", "claude-opus-4-8-medium", "claude-opus-4-8-xhigh":
		return "claude-opus-4-8"
	case "claude-opus-5", "claude-opus-5-high", "claude-opus-5-low", "claude-opus-5-max", "claude-opus-5-medium", "claude-opus-5-xhigh":
		return "claude-opus-5"
	case "claude-5-fable", "claude-5-fable-high", "claude-5-fable-low", "claude-5-fable-max", "claude-5-fable-medium", "claude-5-fable-xhigh":
		return "claude-5-fable"
	case "claude-fable-5-1", "claude-fable-5-1-high", "claude-fable-5-1-low", "claude-fable-5-1-max", "claude-fable-5-1-medium", "claude-fable-5-1-xhigh":
		return "claude-fable-5-1"
	case "claude-sonnet-5", "claude-sonnet-5-high", "claude-sonnet-5-low", "claude-sonnet-5-max", "claude-sonnet-5-medium", "claude-sonnet-5-xhigh":
		return "claude-sonnet-5"
	case "claude-haiku-5-5", "claude-haiku-5-5-high", "claude-haiku-5-5-low", "claude-haiku-5-5-max", "claude-haiku-5-5-medium", "claude-haiku-5-5-xhigh":
		return "claude-haiku-5-5"
	case "gemini-3-5-flash", "gemini-3-5-flash-high", "gemini-3-5-flash-low", "gemini-3-5-flash-medium", "gemini-3-5-flash-minimal":
		return "gemini-3-5-flash"
	case "gemini-3-6-flash", "gemini-3-6-flash-high", "gemini-3-6-flash-low", "gemini-3-6-flash-medium", "gemini-3-6-flash-minimal":
		return "gemini-3-6-flash"
	case "gemini-3-7-flash", "gemini-3-7-flash-high", "gemini-3-7-flash-low", "gemini-3-7-flash-medium":
		return "gemini-3-7-flash"
	case "gemini-4-argon", "gemini-4-argon-high", "gemini-4-argon-low", "gemini-4-argon-medium":
		return "gemini-4-argon"
	case "gemini-4-hydrogen", "gemini-4-hydrogen-high", "gemini-4-hydrogen-low", "gemini-4-hydrogen-medium", "gemini-4-hydrogen-xhigh":
		return "gemini-4-hydrogen"
	case "gemini-4-neon", "gemini-4-neon-high", "gemini-4-neon-low", "gemini-4-neon-medium", "gemini-4-neon-xhigh":
		return "gemini-4-neon"
	case "gpt-5-6-sol", "gpt-5-6-sol-high", "gpt-5-6-sol-low", "gpt-5-6-sol-max", "gpt-5-6-sol-medium", "gpt-5-6-sol-none", "gpt-5-6-sol-xhigh":
		return "gpt-5-6-sol"
	case "gpt-5-6-terra", "gpt-5-6-terra-high", "gpt-5-6-terra-low", "gpt-5-6-terra-max", "gpt-5-6-terra-medium", "gpt-5-6-terra-none", "gpt-5-6-terra-xhigh":
		return "gpt-5-6-terra"
	case "gpt-5-6-luna", "gpt-5-6-luna-high", "gpt-5-6-luna-low", "gpt-5-6-luna-max", "gpt-5-6-luna-medium", "gpt-5-6-luna-none", "gpt-5-6-luna-xhigh":
		return "gpt-5-6-luna"
	case "gpt-6-2-sol", "gpt-6-2-sol-high", "gpt-6-2-sol-low", "gpt-6-2-sol-max", "gpt-6-2-sol-medium", "gpt-6-2-sol-xhigh":
		return "gpt-6-2-sol"
	case "gpt-6-1-sol", "gpt-6-1-sol-high", "gpt-6-1-sol-low", "gpt-6-1-sol-max", "gpt-6-1-sol-medium", "gpt-6-1-sol-xhigh":
		return "gpt-6-1-sol"
	case "gpt-6-1-terra", "gpt-6-1-terra-high", "gpt-6-1-terra-low", "gpt-6-1-terra-max", "gpt-6-1-terra-medium", "gpt-6-1-terra-xhigh":
		return "gpt-6-1-terra"
	case "glm-5-2", "glm-5-2-max", "glm-5-2-none":
		return "glm-5-2"
	case "glm-5-2-1m", "glm-5-2-1m-max", "glm-5-2-1m-none":
		return "glm-5-2-1m"
	case "grok-4-6", "grok-4-6-high", "grok-4-6-low", "grok-4-6-medium", "grok-4-6-xhigh":
		return "grok-4-6"
	case "grok-4-7", "grok-4-7-high", "grok-4-7-low", "grok-4-7-medium", "grok-4-7-xhigh":
		return "grok-4-7"
	case "muse-wonder-1-0", "muse-wonder-1-0-high", "muse-wonder-1-0-low", "muse-wonder-1-0-max", "muse-wonder-1-0-medium", "muse-wonder-1-0-minimal", "muse-wonder-1-0-xhigh":
		return "muse-wonder-1-0"
	case "nemotron-3-5-super", "nemotron-3-5-super-high", "nemotron-3-5-super-medium", "nemotron-3-5-super-none":
		return "nemotron-3-5-super"
	case "nemotron-3-5-lightning", "nemotron-3-5-lightning-high", "nemotron-3-5-lightning-none":
		return "nemotron-3-5-lightning"
	case "kimi-k3", "kimi-k3-high", "kimi-k3-low", "kimi-k3-max":
		return "kimi-k3"
	case "glm-5-3-flash", "glm-5-3-flash-high", "glm-5-3-flash-low", "glm-5-3-flash-max":
		return "glm-5-3-flash"
	case "deepseek-v4-flash", "deepseek-v4-flash-high", "deepseek-v4-flash-max":
		return "deepseek-v4-flash"
	case "deepseek-v4-1-flash-1017", "deepseek-v4-1-flash-1017-high", "deepseek-v4-1-flash-1017-low", "deepseek-v4-1-flash-1017-max", "deepseek-v4-1-flash-1017-none":
		return "deepseek-v4-1-flash-1017"
	case "swe-1-7", "swe-1-7-medium":
		return "swe-1-7"
	case "swe-2-flash-lightning", "swe-2-flash-lightning-high", "swe-2-flash-lightning-max", "swe-2-flash-lightning-medium":
		return "swe-2-flash-lightning"
	case "swe-2-lightning", "swe-2-lightning-high", "swe-2-lightning-max", "swe-2-lightning-medium":
		return "swe-2-lightning"
	case "claude-opus-4-6":
		return "claude-opus-4-6"
	case "claude-opus-4-6-1m":
		return "claude-opus-4-6-1m"
	case "gpt-5-4", "gpt-5-4-high", "gpt-5-4-low", "gpt-5-4-medium", "gpt-5-4-none", "gpt-5-4-xhigh":
		return "gpt-5-4"
	case "gpt-5-5", "gpt-5-5-high", "gpt-5-5-low", "gpt-5-5-medium", "gpt-5-5-none", "gpt-5-5-xhigh":
		return "gpt-5-5"
	case "gpt-5-4-mini", "gpt-5-4-mini-high", "gpt-5-4-mini-low", "gpt-5-4-mini-medium", "gpt-5-4-mini-xhigh":
		return "gpt-5-4-mini"
	case "claude-sonnet-4-6":
		return "claude-sonnet-4-6"
	case "claude-sonnet-4-6-1m":
		return "claude-sonnet-4-6-1m"
	case "kimi-k2-6":
		return "kimi-k2-6"
	case "kimi-k2-7":
		return "kimi-k2-7"
	case "nemotron-3-ultra", "nemotron-3-ultra-high", "nemotron-3-ultra-medium", "nemotron-3-ultra-none":
		return "nemotron-3-ultra"
	case "swe-1-6":
		return "swe-1-6"
	case "deepseek-v4-pro", "deepseek-v4-pro-high", "deepseek-v4-pro-max":
		return "deepseek-v4-pro"
	case "swe-2-1-lightning", "swe-2-1-lightning-high", "swe-2-1-lightning-low", "swe-2-1-lightning-max", "swe-2-1-lightning-medium", "swe-2-1-lightning-xhigh":
		return "swe-2-1-lightning"
	case "MODEL_CHAT_GPT_4_1_2025_04_14":
		return "model_chat_gpt_4_1_2025_04_14"
	case "MODEL_CLAUDE_4_5_OPUS":
		return "model_claude_4_5_opus"
	case "MODEL_CLAUDE_4_5_OPUS_THINKING":
		return "model_claude_4_5_opus_thinking"
	case "MODEL_GOOGLE_GEMINI_3_0_FLASH":
		return "model_google_gemini_3_0_flash"
	case "MODEL_GOOGLE_GEMINI_3_0_FLASH_":
		return "model_google_gemini_3_0_flash_"
	case "MODEL_GPT_5_2":
		return "model_gpt_5_2"
	case "MODEL_GPT_5_2_":
		return "model_gpt_5_2_"
	case "MODEL_PRIVATE_11":
		return "model_private_11"
	case "MODEL_PRIVATE_2":
		return "model_private_2"
	case "MODEL_PRIVATE_3":
		return "model_private_3"
	default:
		return "unknown"
	}
}
