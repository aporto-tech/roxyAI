package executor

import (
	"bytes"
	"context"
	"io"
	"strings"
	"testing"
	"testing/synctest"
	"time"

	"github.com/router-for-me/CLIProxyAPI/v8/internal/runtime/executor/helps"
	cliproxyexecutor "github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/executor"
	sdktranslator "github.com/router-for-me/CLIProxyAPI/v8/sdk/translator"
	"google.golang.org/protobuf/encoding/protowire"
)

// The checkpoint advances virtual time only after all events for the previous
// frame have been emitted. No timer or connection is needed in the executor.
func devinProgressDelay(d time.Duration) io.Reader {
	return devinContentCheckpointReader(func([]byte) (int, error) {
		<-time.After(d)
		return 0, io.EOF
	})
}

func TestDevinResponsesProgress(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		const model = "devin/gemini-4-neon"
		const format = sdktranslator.FormatOpenAIResponse
		var tool []byte
		for i, v := range []string{"call_1", "lookup", `{"arg":"private"}`} {
			tool = protowire.AppendString(protowire.AppendTag(tool, protowire.Number(i+1), protowire.BytesType), v)
		}
		usage := func(n uint64) io.Reader {
			return bytes.NewReader(buildIssue7442DevinUsageFrame(11, n, 0, 0))
		}
		readers := []io.Reader{
			usage(1), devinProgressDelay(time.Minute), usage(2),
			bytes.NewReader(devinContentTestFrame(9, "planning")),
			devinProgressDelay(time.Minute), usage(3),
			devinProgressDelay(time.Second), usage(4),
			devinProgressDelay(time.Minute), usage(4), usage(2), usage(4),
			bytes.NewReader(devinContentTestFrame(10, "signature-only")),
			bytes.NewReader(helps.WrapConnectEnvelope([]byte{16, 1, 32, 1})),
			devinProgressDelay(time.Minute),
			bytes.NewReader(devinContentTestFrame(6, string(tool))),
			devinProgressDelay(time.Minute),
			bytes.NewReader(devinContentTestFrame(3, "delayed")),
			bytes.NewReader(helps.WrapConnectEnvelopeWithFlag(helps.ConnectFlagEndStream, []byte("{}"))),
		}
		out := make(chan cliproxyexecutor.StreamChunk, 64)
		e := &DevinExecutor{}
		e.streamDevinFrames(t.Context(), io.MultiReader(readers...), cliproxyexecutor.Request{Model: model}, cliproxyexecutor.Options{SourceFormat: format}, model, format, nil, out)
		events, errs := devinContentTestEvents(out)
		if len(errs) != 0 || len(events) == 0 {
			t.Fatalf("failed stream: %v", errs)
		}
		id := events[0].Get("response.id").String()
		if id == "" || events[0].Get("type").String() != "response.created" {
			t.Fatal("missing response.created")
		}
		var progress, completed, tools int
		var text string
		for i, ev := range events {
			if seq := ev.Get("sequence_number").Int(); seq != int64(i+1) {
				t.Fatalf("event %d sequence %d: %s", i, seq, ev.Raw)
			}
			switch ev.Get("type").String() {
			case "response.in_progress":
				progress++
				if ev.Get("response.id").String() != id || ev.Get("response.model").String() != model || ev.Get("response.status").String() != "in_progress" ||
					ev.Get("response.usage").Exists() || ev.Get("response.output").Exists() || ev.Get("delta").Exists() || strings.Contains(ev.Raw, "private") {
					t.Errorf("invalid progress: %s", ev.Raw)
				}
			case "response.output_item.done":
				if ev.Get("item.call_id").String() == "call_1" {
					tools++
				}
			case "response.output_text.delta":
				text += ev.Get("delta").String()
			case "response.completed":
				completed++
				if ev.Get("response.usage.output_tokens").Int() != 4 || ev.Get("response.id").String() != id {
					t.Errorf("changed completion: %s", ev.Raw)
				}
			}
		}
		if progress != 3 || completed != 1 || text != "delayed" || tools != 1 {
			t.Fatalf("progress=%d completed=%d text=%q tools=%d", progress, completed, text, tools)
		}
	})
}

func TestDevinProgressGuards(t *testing.T) {
	const format = sdktranslator.FormatOpenAIResponse
	const model = "devin/gemini-4-neon"
	for _, ending := range []string{"truncated", "trailer_error", "invalid_schema"} {
		t.Run(ending, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				var trailer []byte
				var contract *helps.DevinStructuredOutput
				switch ending {
				case "trailer_error":
					trailer = helps.WrapConnectEnvelopeWithFlag(helps.ConnectFlagEndStream, []byte(`{"error":{"code":"unavailable","message":"unavailable"}}`))
				case "invalid_schema":
					var err error
					contract, err = helps.ParseDevinStructuredOutput(devinSchemaRequest(format, devinOutputSchema), nil)
					if err != nil || contract == nil {
						t.Fatalf("missing schema: %v", err)
					}
					trailer = helps.WrapConnectEnvelopeWithFlag(helps.ConnectFlagEndStream, []byte("{}"))
				}
				body := io.MultiReader(bytes.NewReader(devinContentTestFrame(9, "planning")),
					bytes.NewReader(buildIssue7442DevinUsageFrame(10, 1, 0, 0)), devinProgressDelay(2*time.Minute),
					bytes.NewReader(buildIssue7442DevinUsageFrame(10, 2, 0, 0)), bytes.NewReader(trailer))
				out := make(chan cliproxyexecutor.StreamChunk, 64)
				(&DevinExecutor{}).streamDevinFramesForAuth(t.Context(), body, cliproxyexecutor.Request{Model: model}, cliproxyexecutor.Options{SourceFormat: format}, model, format, nil, out, nil, contract)
				events, errs := devinContentTestEvents(out)
				if len(errs) != 1 {
					t.Fatalf("expected one stream error, got %v", errs)
				}
				if contract != nil {
					if len(events) != 0 {
						t.Fatal("unvalidated response committed before schema error")
					}
					return
				}
				var progress, failed int
				for i, ev := range events {
					if ev.Get("sequence_number").Int() != int64(i+1) {
						t.Fatalf("unexpected sequence: %s", ev.Raw)
					}
					switch ev.Get("type").String() {
					case "response.completed":
						t.Fatal("reported success after stream failure")
					case "response.in_progress":
						progress++
					case "response.failed":
						failed++
						if i != len(events)-1 || ev.Get("response.id").String() != events[0].Get("response.id").String() {
							t.Fatalf("invalid terminal failure: %s", ev.Raw)
						}
					}
				}
				if progress != 1 || failed != 1 {
					t.Fatalf("progress=%d failed=%d", progress, failed)
				}
			})
		})
	}
}

func TestDevinProgressHiddenReasoning(t *testing.T) {
	for _, format := range []sdktranslator.Format{sdktranslator.FormatOpenAIResponse, sdktranslator.FormatOpenAI} {
		t.Run(string(format), func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				ctx, cancel := context.WithCancel(t.Context())
				defer cancel()
				out := make(chan cliproxyexecutor.StreamChunk, 64)
				body := io.MultiReader(bytes.NewReader(devinContentTestFrame(9, "hidden")), devinProgressDelay(2*time.Minute),
					bytes.NewReader(devinContentTestFrame(9, "still-hidden")), devinProgressDelay(2*time.Minute),
					devinContentCheckpointReader(func([]byte) (int, error) { cancel(); return 0, io.EOF }),
					bytes.NewReader(devinContentTestFrame(9, "cancelled")))
				opts := cliproxyexecutor.Options{SourceFormat: format, OriginalRequest: []byte(`{"reasoning":{"exclude":true}}`)}
				(&DevinExecutor{}).streamDevinFrames(ctx, body, cliproxyexecutor.Request{Model: "devin/gemini-4-neon"}, opts, "gemini-4-neon", format, nil, out)
				events, _ := devinContentTestEvents(out)
				var progress int
				for _, ev := range events {
					if ev.Get("type").String() == "response.in_progress" {
						progress++
					}
					if ev.Get("type").String() == "response.completed" || strings.Contains(ev.Raw, "hidden") {
						t.Fatalf("unexpected event: %s", ev.Raw)
					}
				}
				want := 0
				if format == sdktranslator.FormatOpenAIResponse {
					want = 1
				}
				if progress != want {
					t.Fatalf("progress = %d, want %d", progress, want)
				}
			})
		})
	}
}
