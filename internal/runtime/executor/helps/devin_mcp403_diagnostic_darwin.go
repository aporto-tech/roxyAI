//go:build darwin

package helps

import (
	"context"
	"encoding/hex"
	"net/http"
	"path/filepath"
	"strconv"
	"strings"
	"sync/atomic"
	"time"

	"github.com/MoeForge/moego/base64"
	"github.com/MoeForge/moego/json"
	"github.com/google/uuid"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/logging"
	coreexecutor "github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/executor"
	"google.golang.org/protobuf/encoding/protowire"
)

// Set only by an operator build that enables channel-scoped diagnostics.
var devinMCP403ChannelID string

type devinMCP403Key struct{}

type devinMCP403Scope struct {
	requestID string
	channelID int
	model     string
	captured  atomic.Bool
}

type devinMCP403Record struct {
	Version             int                     `json:"version"`
	Event               string                  `json:"event"`
	UTC                 string                  `json:"utc"`
	RequestID           string                  `json:"request_id"`
	ChannelID           int                     `json:"channel_id"`
	Model               string                  `json:"model"`
	Transport           string                  `json:"transport"`
	HTTPStatus          int                     `json:"http_status"`
	ErrorCode           string                  `json:"error_code"`
	DetailStatus        string                  `json:"detail_status"`
	DetailKinds         []string                `json:"detail_kinds"`
	FieldOrdinals       []uint32                `json:"field_ordinals"`
	FieldOrdinalRefs    []devinMCP403OrdinalRef `json:"field_ordinal_refs"`
	FieldOrdinalsStatus string                  `json:"field_ordinals_status"`
	TraceID             string                  `json:"trace_id"`
	TraceSource         string                  `json:"trace_source"`
}

type devinMCP403OrdinalRef struct {
	Kind    string `json:"kind"`
	Ordinal uint32 `json:"ordinal"`
}

// BindDevinMCP403Diagnostic retains only verified routing identity, never payload or headers.
func BindDevinMCP403Diagnostic(ctx context.Context, requested, wire string, headers http.Header) context.Context {
	if ctx == nil {
		return ctx
	}
	previous, _ := ctx.Value(devinMCP403Key{}).(*devinMCP403Scope)
	if previous != nil {
		ctx = context.WithValue(ctx, devinMCP403Key{}, (*devinMCP403Scope)(nil))
	}
	channelID, errChannel := strconv.Atoi(devinMCP403ChannelID)
	if errChannel != nil || channelID <= 0 {
		return ctx
	}
	if devinJSONDiagnosticDirectory == "" || !coreexecutor.SingleAttempt(ctx) || !DevinFlashGuardMatches(headers) {
		return ctx
	}
	if !strings.HasPrefix(requested, "devin/") {
		return ctx
	}
	base := strings.ReplaceAll(strings.TrimPrefix(requested, "devin/"), ".", "-")
	public := ""
	switch base {
	case "gemini-3-5-flash", "gemini-3-6-flash", "gemini-3-7-flash", "gemini-3-8-flash":
		public = "google/" + strings.Replace(base, "3-", "3.", 1)
	case "gemini-4-argon", "gemini-4-carbon", "gemini-4-hydrogen", "gemini-4-neon":
		public = "google/" + base
	default:
		return ctx
	}
	matches := wire == base || wire == base+"-low" || wire == base+"-medium" || wire == base+"-high"
	if base == "gemini-4-hydrogen" || base == "gemini-4-neon" {
		matches = matches || wire == base+"-xhigh"
	}
	if !matches {
		return ctx
	}
	id := logging.GetRequestID(ctx)
	parsed, err := uuid.Parse(id)
	if err != nil || parsed.Version() != 7 || parsed.String() != id {
		return ctx
	}
	if previous != nil && previous.requestID == id && previous.model == public && previous.channelID == channelID {
		return context.WithValue(ctx, devinMCP403Key{}, previous)
	}
	return context.WithValue(ctx, devinMCP403Key{}, &devinMCP403Scope{requestID: id, channelID: channelID, model: public})
}

// CaptureDevinMCP403Diagnostic never changes the public error or the execution policy.
func CaptureDevinMCP403Diagnostic(ctx context.Context, status int, payload []byte, transport string) {
	if ctx == nil || status != http.StatusForbidden || len(payload) > 64<<10 || (transport != "connect_end_stream" && transport != "http_error") {
		return
	}
	scope, _ := ctx.Value(devinMCP403Key{}).(*devinMCP403Scope)
	if scope == nil {
		return
	}
	var envelope struct {
		Error struct {
			Code    string          `json:"code"`
			Message string          `json:"message"`
			Details json.RawMessage `json:"details"`
		} `json:"error"`
	}
	if json.Unmarshal(payload, &envelope) != nil || envelope.Error.Code != "permission_denied" ||
		!strings.Contains(strings.ToLower(envelope.Error.Message), "mcp configuration issue") {
		return
	}
	record := devinMCP403Record{Version: 1, Event: "devin_mcp403_v1", UTC: time.Now().UTC().Format(time.RFC3339Nano),
		RequestID: scope.requestID, ChannelID: scope.channelID, Model: scope.model, Transport: transport, HTTPStatus: status, ErrorCode: "permission_denied",
		DetailStatus: "absent", DetailKinds: []string{}, FieldOrdinals: []uint32{}, FieldOrdinalsStatus: "unavailable",
		FieldOrdinalRefs: []devinMCP403OrdinalRef{},
		TraceID:          "unavailable", TraceSource: "unavailable"}
	message := envelope.Error.Message
	for len(message) > 0 {
		_, after, found := strings.Cut(message, "(trace ID: ")
		if !found {
			break
		}
		value, rest, closed := strings.Cut(after, ")")
		if !closed {
			break
		}
		record.observeTrace(value, "message")
		message = rest
	}
	var details []json.RawMessage
	if len(envelope.Error.Details) > 0 && string(envelope.Error.Details) != "null" {
		if json.Unmarshal(envelope.Error.Details, &details) != nil {
			record.DetailStatus = "invalid"
		}
	}
	if len(details) > 0 {
		record.DetailStatus = "present"
	}
	if len(details) > 8 {
		record.DetailStatus = "limited"
		details = details[:8]
	}
	for _, detail := range details {
		record.observeDetail(detail)
	}
	data, err := json.Marshal(record)
	if err != nil || len(data) > 2048 || !scope.captured.CompareAndSwap(false, true) {
		return
	}
	enqueueDevinJSONDiagnosticRecord(devinJSONDiagnosticRecord{dir: filepath.Join(devinJSONDiagnosticDirectory, "mcp403"), payload: data})
}

func (r *devinMCP403Record) observeTrace(value, source string) {
	if len(value) != 32 {
		return
	}
	if _, err := hex.DecodeString(value); err != nil {
		return
	}
	value = strings.ToLower(value)
	if r.TraceSource == "ambiguous" {
		return
	}
	if r.TraceID != "unavailable" && r.TraceID != value {
		r.TraceID, r.TraceSource = "unavailable", "ambiguous"
		return
	}
	r.TraceID, r.TraceSource = value, source
}

func (r *devinMCP403Record) observeDetail(raw []byte) {
	if len(raw) > 16<<10 {
		r.DetailStatus = "limited"
		return
	}
	var detail struct {
		Type  string          `json:"type"`
		URL   string          `json:"@type"`
		Value string          `json:"value"`
		Debug json.RawMessage `json:"debug"`
	}
	if json.Unmarshal(raw, &detail) != nil {
		r.DetailStatus = "invalid"
		return
	}
	name := detail.Type
	if name == "" {
		name = detail.URL
	} else if detail.URL != "" && detail.URL != detail.Type {
		r.DetailStatus = "invalid"
		return
	}
	name = strings.TrimPrefix(name, "type.googleapis.com/")
	kind := strings.TrimPrefix(name, "google.rpc.")
	switch kind {
	case "BadRequest", "ErrorInfo", "RequestInfo", "RetryInfo":
		if name != "google.rpc."+kind {
			return
		}
	default:
		return
	}
	found := false
	for _, previous := range r.DetailKinds {
		found = found || previous == kind
	}
	if !found {
		r.DetailKinds = append(r.DetailKinds, kind)
	}
	if detail.Value != "" {
		if len(detail.Value) > 12<<10 {
			r.DetailStatus = "limited"
			return
		}
		wire, err := base64.StdEncoding.DecodeString(detail.Value)
		if err != nil || len(wire) > 8<<10 {
			r.DetailStatus = "invalid"
			return
		}
		r.observeDetailWire(kind, wire)
	}
	if len(detail.Debug) > 0 {
		if len(detail.Debug) > 8<<10 {
			r.DetailStatus = "limited"
			return
		}
		r.observeDetailJSON(kind, detail.Debug)
	} else if detail.Value == "" {
		r.observeDetailJSON(kind, raw)
	}
}

func (r *devinMCP403Record) observeDetailJSON(kind string, raw []byte) {
	switch kind {
	case "BadRequest":
		var detail struct {
			Fields []struct {
				Field string `json:"field"`
			} `json:"fieldViolations"`
			SnakeFields []struct {
				Field string `json:"field"`
			} `json:"field_violations"`
		}
		if json.Unmarshal(raw, &detail) != nil {
			r.DetailStatus = "invalid"
			return
		}
		fields := append(detail.Fields, detail.SnakeFields...)
		if len(fields) > 16 {
			r.FieldOrdinalsStatus = "limited"
			fields = fields[:16]
		}
		for _, field := range fields {
			r.observeField(field.Field)
		}
	case "RequestInfo":
		var detail struct {
			RequestID string `json:"requestId"`
			SnakeID   string `json:"request_id"`
		}
		if json.Unmarshal(raw, &detail) != nil {
			r.DetailStatus = "invalid"
			return
		}
		r.observeTrace(detail.RequestID, "request_info")
		r.observeTrace(detail.SnakeID, "request_info")
	}
}

func (r *devinMCP403Record) observeDetailWire(kind string, wire []byte) {
	for n := 0; len(wire) > 0; n++ {
		if n == 64 {
			r.DetailStatus = "limited"
			return
		}
		number, typ, consumed := protowire.ConsumeTag(wire)
		if consumed < 0 {
			r.DetailStatus = "invalid"
			return
		}
		wire = wire[consumed:]
		if number == 1 && typ == protowire.BytesType && (kind == "BadRequest" || kind == "RequestInfo") {
			value, size := protowire.ConsumeBytes(wire)
			if size < 0 {
				r.DetailStatus = "invalid"
				return
			}
			if kind == "RequestInfo" {
				r.observeTrace(string(value), "request_info")
			} else {
				r.observeFieldViolationWire(value)
			}
		}
		size := protowire.ConsumeFieldValue(number, typ, wire)
		if size < 0 {
			r.DetailStatus = "invalid"
			return
		}
		wire = wire[size:]
	}
}

func (r *devinMCP403Record) observeFieldViolationWire(wire []byte) {
	for n := 0; len(wire) > 0; n++ {
		if n == 32 {
			r.DetailStatus = "limited"
			return
		}
		number, typ, consumed := protowire.ConsumeTag(wire)
		if consumed < 0 {
			r.DetailStatus = "invalid"
			return
		}
		wire = wire[consumed:]
		if number == 1 && typ == protowire.BytesType {
			value, size := protowire.ConsumeBytes(wire)
			if size < 0 {
				r.DetailStatus = "invalid"
				return
			}
			r.observeField(string(value))
		}
		size := protowire.ConsumeFieldValue(number, typ, wire)
		if size < 0 {
			r.DetailStatus = "invalid"
			return
		}
		wire = wire[size:]
	}
}

func (r *devinMCP403Record) observeField(field string) {
	if len(field) > 1024 {
		r.FieldOrdinalsStatus = "limited"
		return
	}
	for start := 0; start < len(field); start++ {
		if field[start] < '0' || field[start] > '9' || start > 0 && field[start-1] != '[' && field[start-1] != '.' {
			continue
		}
		end := start
		for end < len(field) && field[end] >= '0' && field[end] <= '9' {
			end++
		}
		bracket := start > 0 && field[start-1] == '['
		if (bracket && (end == len(field) || field[end] != ']')) ||
			(!bracket && end < len(field) && field[end] != '.') || end-start > 7 {
			start = end
			continue
		}
		ordinal, err := strconv.ParseUint(field[start:end], 10, 32)
		prefix := field[:start]
		start = end
		if err != nil || ordinal > 1000000 {
			continue
		}
		kind := "unknown"
		switch prefix {
		case "tools[", "tools.":
			kind = "tools"
		case "function_declarations[", "function_declarations.", "functionDeclarations[", "functionDeclarations.":
			kind = "function_declarations"
		case "mcp_servers[", "mcp_servers.", "mcpServers[", "mcpServers.":
			kind = "mcp_servers"
		}
		ref := devinMCP403OrdinalRef{Kind: kind, Ordinal: uint32(ordinal)}
		seenRef := false
		for _, old := range r.FieldOrdinalRefs {
			seenRef = seenRef || old == ref
		}
		if !seenRef && len(r.FieldOrdinalRefs) < 16 {
			r.FieldOrdinalRefs = append(r.FieldOrdinalRefs, ref)
		}
		found := false
		for _, old := range r.FieldOrdinals {
			found = found || old == uint32(ordinal)
		}
		if found {
			continue
		}
		if len(r.FieldOrdinals) == 16 {
			r.FieldOrdinalsStatus = "limited"
			return
		}
		r.FieldOrdinals = append(r.FieldOrdinals, uint32(ordinal))
		if r.FieldOrdinalsStatus != "limited" {
			r.FieldOrdinalsStatus = "available"
		}
	}
}
