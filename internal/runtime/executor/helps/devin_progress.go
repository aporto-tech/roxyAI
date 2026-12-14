package helps

import (
	"bytes"
	"context"
	"time"

	"github.com/MoeForge/moego/ojson"
	"github.com/google/uuid"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/logging"
	translatorcommon "github.com/router-for-me/CLIProxyAPI/v8/internal/translator/common"
	log "github.com/sirupsen/logrus"
)

// DevinResponsesProgress belongs to one unbuffered Responses stream. Only the
// frame reader touches it. No timer can extend a stalled generation on its own.
type DevinResponsesProgress struct {
	lastEvent, lastLog time.Time
	id, model          string
	sequence, inserted int64
	output, reasoning  int64
}

// Translated sees one complete SSE event from the Interactions translator.
// Only streams that actually needed a status event need their sequence shifted.
func (p *DevinResponsesProgress) Translated(line []byte) []byte {
	if p == nil {
		return line
	}
	header, data, ok := bytes.Cut(line, []byte("\ndata: "))
	if !ok || !bytes.HasPrefix(header, []byte("event: response.")) {
		return line
	}
	data = bytes.TrimSpace(data)
	seq := ojson.GetBytesNoCopy(data, "sequence_number")
	if !seq.Exists() {
		return line
	}
	if p.lastEvent.IsZero() {
		if !bytes.Equal(header, []byte("event: response.created")) {
			return line
		}
		p.id = ojson.GetBytes(data, "response.id").String()
		p.model = ojson.GetBytes(data, "response.model").String()
	}
	p.lastEvent = time.Now()
	p.sequence = seq.Int() + p.inserted
	if p.inserted == 0 {
		return line
	}
	doc := ojson.NewDoc(data)
	_ = doc.Set("sequence_number", p.sequence)
	return translatorcommon.SSEEventData(string(header[len("event: "):]), doc.Bytes())
}

// Observe the original frame before merging usage into the billing totals.
// The first sample establishes a baseline. A repeated or smaller counter is
// not evidence of generation, even if its timestamp or input usage changed.
func (p *DevinResponsesProgress) Observe(frame *DevinFrameResult) string {
	if p == nil {
		return ""
	}
	var output, reasoning int64
	if frame.Usage != nil {
		output = frame.Usage.CompletionTokens
	}
	if len(frame.ResponseDimensionGroups) > 0 {
		dims, _ := parseDevinDimensions(frame.ResponseDimensionGroups, true)
		output = max(output, dims.CompletionTokens)
		if dims.ReasoningTokens != nil {
			reasoning = *dims.ReasoningTokens
		}
	}
	grew := (p.output > 0 && output > p.output) || (p.reasoning > 0 && reasoning > p.reasoning)
	p.output = max(p.output, output)
	p.reasoning = max(p.reasoning, reasoning)
	switch {
	case frame.ContentText != "":
		return "text"
	case frame.ThinkingText != "":
		return "thinking"
	case grew:
		return "tokens"
	}
	for _, call := range frame.ToolCallDeltas {
		if call.Arguments != "" {
			return "tool_arguments"
		}
	}
	return ""
}

// Status is called after normal deltas. Never publish hidden fields, tool
// arguments or usage. An idle connection, signature or HTTP/2 ACK is insufficient.
func (p *DevinResponsesProgress) Status(ctx context.Context, reason string) []byte {
	if p == nil || p.id == "" || ctx.Err() != nil {
		return nil
	}
	now := time.Now()
	quiet := now.Sub(p.lastEvent)
	if quiet < time.Minute {
		return nil
	}
	if devinPingDiagnostics == "1" && (reason != "" || now.Sub(p.lastLog) >= time.Minute) {
		p.lastLog = now
		id := logging.GetRequestID(ctx)
		if parsed, err := uuid.Parse(id); err == nil && parsed.Version() == 7 && parsed.String() == id {
			kind := reason
			if kind == "" {
				kind = "unconfirmed"
			}
			log.WithField("request_id", id).Infof("devin_response_activity local_id=%s quiet_ms=%d kind=%s eligible=%t", id, quiet.Milliseconds(), kind, reason != "")
		}
	}
	if reason == "" {
		return nil
	}
	p.lastEvent = now
	p.sequence++
	p.inserted++
	// Omit output rather than replacing already delivered items with an empty snapshot.
	doc := ojson.NewDocString(`{"type":"response.in_progress","response":{"object":"response","status":"in_progress"}}`)
	_ = doc.Set("sequence_number", p.sequence)
	_ = doc.Set("response.id", p.id)
	_ = doc.Set("response.model", p.model)
	return translatorcommon.SSEEventData("response.in_progress", doc.Bytes())
}
