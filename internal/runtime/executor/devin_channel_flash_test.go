package executor

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"io"
	"net/http"
	"strings"
	"testing"

	"github.com/MoeForge/moego/ojson"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/config"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/logging"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/runtime/executor/helps"
	cliproxyauth "github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/auth"
	cliproxyexecutor "github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/executor"
	sdktranslator "github.com/router-for-me/CLIProxyAPI/v8/sdk/translator"
	log "github.com/sirupsen/logrus"
	logtest "github.com/sirupsen/logrus/hooks/test"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestDevinFlashControlJSONConsume(t *testing.T) {
	header := http.Header{"X-Aporto-Flash-Json-Guard": {"early-v1"}}
	if !helps.DevinFlashGuardMatches(header) {
		t.Skip("requires the isolated synthetic channel marker digest linked at test time")
	}
	savedHooks := log.StandardLogger().ReplaceHooks(make(log.LevelHooks))
	t.Cleanup(func() { log.StandardLogger().ReplaceHooks(savedHooks) })
	hook := logtest.NewGlobal()
	const schema = `{"type":"object","properties":{"answer":{"type":"string"}},"required":["answer"],"additionalProperties":false}`
	for _, format := range []sdktranslator.Format{sdktranslator.FormatOpenAI, sdktranslator.FormatOpenAIResponse} {
		for _, streaming := range []bool{false, true} {
			for _, tc := range []struct {
				name, raw, want string
				invalid         bool
			}{
				{"split control", "{\"answer\":\"A\nB\x00雪\tC\"}", `{"answer":"A\nB\u0000雪\tC"}`, false},
				{"fenced", "```json\r\n{\"answer\":\"A\rB\"}\r\n```", `{"answer":"A\rB"}`, false},
				{"schema mismatch", "{\"other\":\"A\nB\"}", "", true},
				{"ambiguous escape", "{\"answer\":\"A\\\nB\"}", "", true},
				{"invalid escape", "{\"answer\":\"A\n\\qB\"}", "", true},
				{"duplicate key", "{\"answer\":\"A\nB\",\"answer\":\"C\"}", "", true},
				{"unpaired surrogate", "{\"answer\":\"A\n\\uD800\"}", "", true},
				{"outside string", "\x01{\"answer\":\"A\"}", "", true},
				{"incomplete length", "{\"answer\":\"A\nB\"}", "", true},
				{"incomplete string", "{\"answer\":\"A\nB", "", true},
				{"valid unchanged", ` {"answer":"A\nB\\\"雪"} `, ` {"answer":"A\nB\\\"雪"} `, false},
			} {
				t.Run(fmt.Sprintf("%s/stream=%t/%s", format, streaming, tc.name), func(t *testing.T) {
					hook.Reset()
					payload := devinSchemaRequest(format, schema)
					usage := appendDevinFieldBytes(nil, 8, []byte("synthetic-provider-request"))
					wire := helps.WrapConnectEnvelope(appendDevinFieldBytes(nil, 7, usage))
					// One-byte frames exercise string, escape, control and UTF-8 boundaries.
					for i := range len(tc.raw) {
						wire = append(wire, helps.WrapConnectEnvelope(appendDevinFieldBytes(nil, 3, []byte(tc.raw[i:i+1])))...)
					}
					var stop uint64
					if tc.name == "incomplete length" {
						stop = 3
					}
					wire = append(wire, devinSchemaNativeTurn("", "", stop, `{}`)...)
					calls := 0
					var providerTrace string
					rt := roundTripperFunc(func(request *http.Request) (*http.Response, error) {
						calls++
						providerTrace = request.Header.Get("Sentry-Trace")
						return &http.Response{StatusCode: 200, Header: http.Header{"X-Fixture": {"unchanged"}}, Body: io.NopCloser(bytes.NewReader(wire))}, nil
					})
					ctx := context.WithValue(t.Context(), "cliproxy.roundtripper", rt)
					e := NewDevinExecutor(&config.Config{})
					auth := &cliproxyauth.Auth{Attributes: map[string]string{"api_key": "synthetic-only"}}
					req := cliproxyexecutor.Request{Model: "devin/gemini-3-8-flash-medium", Payload: payload}
					opts := cliproxyexecutor.Options{SourceFormat: format, OriginalRequest: payload, Stream: streaming, Headers: header}
					var text strings.Builder
					var responseID string
					var errResult error
					if streaming {
						stream, err := e.ExecuteStream(ctx, auth, req, opts)
						require.NoError(t, err)
						assert.Equal(t, "unchanged", stream.Headers.Get("X-Fixture"))
						for chunk := range stream.Chunks {
							if chunk.Err != nil {
								errResult = chunk.Err
							}
							if tc.invalid {
								require.Empty(t, chunk.Payload, "invalid strict output must not escape buffering")
							}
							for _, line := range strings.Split(string(chunk.Payload), "\n") {
								line = strings.TrimPrefix(line, "data: ")
								if id := ojson.Get(line, "id").String(); id != "" && format == sdktranslator.FormatOpenAI {
									responseID = id
								}
								if id := ojson.Get(line, "response.id").String(); id != "" && format == sdktranslator.FormatOpenAIResponse {
									responseID = id
								}
								if format == sdktranslator.FormatOpenAI {
									text.WriteString(ojson.Get(line, "choices.0.delta.content").String())
								} else if ojson.Get(line, "type").String() == "response.output_text.delta" {
									text.WriteString(ojson.Get(line, "delta").String())
								} else if ojson.Get(line, "type").String() == "response.completed" {
									assert.Equal(t, text.String(), ojson.Get(line, "response.output.0.content.0.text").String())
								}
							}
						}
					} else {
						response, err := e.Execute(ctx, auth, req, opts)
						errResult = err
						if err == nil {
							assert.Equal(t, "unchanged", response.Headers.Get("X-Fixture"))
							responseID = ojson.GetBytesNoCopy(response.Payload, "id").String()
							path := "choices.0.message.content"
							if format == sdktranslator.FormatOpenAIResponse {
								path = "output.0.content.0.text"
							}
							text.WriteString(ojson.GetBytesNoCopy(response.Payload, path).String())
						}
					}
					require.Equal(t, 1, calls, "consume must never re-invoke the provider")
					if tc.invalid {
						var rejected helps.DevinStructuredOutputError
						require.ErrorAs(t, errResult, &rejected)
						assert.Empty(t, text.String())
					} else {
						require.NoError(t, errResult)
						assert.Equal(t, tc.want, text.String())
					}
					var outcomes []*log.Entry
					for _, entry := range hook.AllEntries() {
						if entry.Data["event"] == "devin_json_control_normalization" {
							outcomes = append(outcomes, entry)
						}
					}
					if tc.name == "ambiguous escape" || tc.name == "outside string" || tc.name == "valid unchanged" {
						require.Empty(t, outcomes)
					} else {
						require.Len(t, outcomes, 1, "only a validated outcome may be counted, once")
						wantOutcome := "repaired"
						if tc.invalid {
							wantOutcome = "attempted_but_invalid"
						}
						assert.Equal(t, wantOutcome, outcomes[0].Data["outcome"])
						line, formatErr := (&logging.LogFormatter{}).Format(outcomes[0])
						require.NoError(t, formatErr)
						assert.Contains(t, string(line), "outcome="+wantOutcome)
						if !tc.invalid {
							require.NotEmpty(t, responseID)
							correlation := sha256.Sum256([]byte(responseID))
							assert.Contains(t, string(line), "interaction_hash="+hex.EncodeToString(correlation[:]))
						}
						traceHash := sha256.Sum256([]byte(providerTrace))
						assert.Equal(t, hex.EncodeToString(traceHash[:]), outcomes[0].Data["provider_trace_hash"])
						requestHash := sha256.Sum256([]byte("synthetic-provider-request"))
						assert.Equal(t, hex.EncodeToString(requestHash[:]), outcomes[0].Data["provider_request_hash"])
						assert.NotEmpty(t, outcomes[0].Data["event_id"])
						assert.Len(t, outcomes[0].Data, 7, "telemetry contains fixed metadata only")
					}
				})
			}
		}
	}
}

func TestDevinNewFlashChannelJSONContract(t *testing.T) {
	validHeader := http.Header{"X-Aporto-Flash-Json-Guard": {"early-v1"}}
	if !helps.DevinFlashGuardMatches(validHeader) {
		t.Skip("requires the isolated synthetic channel marker digest linked at test time")
	}
	const valid = `{"answer":9007199254740993}`
	fenced := "```json\n" + valid + "\n```"
	for _, tc := range []struct {
		model string
		new   bool
	}{
		{"gemini-3-5-flash", true}, {"gemini-3-5-flash-minimal", false}, {"gemini-3-5-flash-low", true}, {"gemini-3-5-flash-medium", true}, {"gemini-3-5-flash-high", true},
		{"gemini-3-6-flash", true}, {"gemini-3-6-flash-minimal", false}, {"gemini-3-6-flash-low", true}, {"gemini-3-6-flash-medium", true}, {"gemini-3-6-flash-high", true},
		{"gemini-3-7-flash", true}, {"gemini-3-7-flash-low", true}, {"gemini-3-7-flash-medium", true}, {"gemini-3-7-flash-high", true},
		{"gemini-3-8-flash", false}, {"gemini-3-8-flash-low", false}, {"gemini-3-8-flash-medium", false}, {"gemini-3-8-flash-high", false},
		{"gemini-3-7-flash-lite", false}, {"gemini-3-9-flash", false}, {"swe-2-high", false},
	} {
		for _, marker := range []struct {
			name   string
			values []string
			valid  bool
		}{
			{"fixture channel", []string{"early-v1"}, true},
			{"other channel", nil, false},
			{"wrong marker", []string{"off"}, false},
			{"duplicate marker", []string{"early-v1", "early-v1"}, false},
		} {
			t.Run(tc.model+"/"+marker.name, func(t *testing.T) {
				payload := devinSchemaRequest(sdktranslator.FormatOpenAI, devinOutputSchema)
				requestModel, effort := tc.model, ""
				if strings.HasSuffix(requestModel, "-minimal") {
					requestModel, effort = strings.TrimSuffix(requestModel, "-minimal"), "minimal"
					doc := ojson.NewDoc(payload)
					require.NoError(t, doc.Set("reasoning.effort", effort))
					payload = doc.Bytes()
				}
				req := cliproxyexecutor.Request{Model: "devin/" + requestModel, Payload: payload}
				opts := cliproxyexecutor.Options{SourceFormat: sdktranslator.FormatOpenAI, OriginalRequest: payload, Headers: http.Header{"X-Aporto-Flash-Json-Guard": marker.values}}
				auth := &cliproxyauth.Auth{Attributes: map[string]string{"api_key": "synthetic-only"}}
				upstream, _, logBody, err := NewDevinExecutor(&config.Config{}).prepareDevinHTTPRequest(t.Context(), auth, req, opts)
				require.NoError(t, err)
				assert.Equal(t, helps.ResolveDevinChatModelUID(req.Model, effort, 0), ojson.GetBytesNoCopy(logBody, "model").String(), "guard must not change the resolved provider model")
				require.Empty(t, upstream.Header.Values("X-Aporto-Flash-JSON-Guard"))
				contract := upstream.Context().Value(helps.DevinStructuredOutputContextKey{}).(*helps.DevinStructuredOutput)
				is38 := tc.model == "gemini-3-8-flash" || tc.model == "gemini-3-8-flash-low" || tc.model == "gemini-3-8-flash-medium" || tc.model == "gemini-3-8-flash-high"
				wantFence := is38 || tc.new && marker.valid
				require.Equal(t, wantFence && marker.valid, contract.NewJSONControlNormalizer("synthetic") != nil)
				guard := contract.NewJSONPrefixGuard(opts.Headers)
				if wantFence && marker.valid {
					require.NotNil(t, guard)
					require.True(t, guard.Feed("{\"answer\":\"a\n"), "reject a decisive invalid prefix before another read")
					guard.Close()
				} else {
					require.Nil(t, guard)
				}
				for _, decisive := range []string{`{"answer":"a\q`, `{"answer":0}`} {
					remaining := devinSchemaNativeTurn("", "", 0, `{}`)
					wire := helps.WrapConnectEnvelope(appendDevinFieldBytes(nil, 3, []byte(decisive)))
					reader := bytes.NewReader(append(wire, remaining...))
					out := make(chan cliproxyexecutor.StreamChunk, 16)
					NewDevinExecutor(&config.Config{}).streamDevinFramesForAuth(t.Context(), reader, req, opts, tc.model, sdktranslator.FormatOpenAI, nil, out, auth, contract)
					close(out)
					chunks := 0
					for chunk := range out {
						chunks++
						require.Empty(t, chunk.Payload)
						var rejected helps.DevinStructuredOutputError
						require.ErrorAs(t, chunk.Err, &rejected)
						assert.Equal(t, 422, rejected.StatusCode())
					}
					require.Equal(t, 1, chunks)
					if wantFence && marker.valid {
						assert.Equal(t, len(remaining), reader.Len(), "syntax/schema rejection must precede the next upstream read")
					} else {
						assert.Zero(t, reader.Len())
					}
				}
				wire := devinSchemaNativeTurn(fenced, "", 0, `{}`)
				reply, audit, err := consumeDevinFramesToInteractionsWithOutput(bytes.NewReader(wire), req.Model, tc.model, auth, contract)
				require.Equal(t, fenced, audit.Content, "audit retains the original provider text")
				if wantFence {
					require.NoError(t, err)
					assert.Equal(t, valid, ojson.GetBytesNoCopy(reply, "steps.0.content.0.text").String())
				} else {
					var rejected helps.DevinStructuredOutputError
					require.ErrorAs(t, err, &rejected)
					assert.Equal(t, 422, rejected.StatusCode())
					require.Empty(t, reply)
				}
			})
		}
	}
}

func TestDevinFlashControlJSONTerminalAndAudit(t *testing.T) {
	header := http.Header{"X-Aporto-Flash-Json-Guard": {"early-v1"}}
	if !helps.DevinFlashGuardMatches(header) {
		t.Skip("requires the isolated synthetic channel marker digest linked at test time")
	}
	const model = "gemini-3-8-flash-medium"
	for _, tc := range []struct {
		name, raw, tool, trailer string
		invalid                  bool
	}{
		{"raw audit and tool", "{\"answer\":\"A\nB\"}", "lookup", `{}`, false},
		{"tool only", " \t", "lookup", `{}`, false},
		{"large tool whitespace", strings.Repeat(" ", (1<<20)+1), "lookup", `{}`, false},
		{"undeclared tool", "{\"answer\":\"A\nB\"}", "unknown", `{}`, true},
		{"missing eos", "{\"answer\":\"A\nB\"}", "", "", true},
		{"trailer failure", "{\"answer\":\"A\nB\"}", "", `{"error":{"code":"unavailable","message":"synthetic"}}`, true},
		{"normalized cap", `{"answer":"` + strings.Repeat("\x00", (1<<20)/6+1) + `"}`, "", `{}`, true},
		{"raw cap", `{"answer":"` + strings.Repeat("a", 1<<20) + `"}`, "", `{}`, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			payload := devinSchemaRequest(sdktranslator.FormatOpenAI, `{"type":"object","properties":{"answer":{"type":"string"}},"required":["answer"],"additionalProperties":false}`)
			newContract := func() *helps.DevinStructuredOutput {
				contract, err := helps.ParseDevinStructuredOutput(payload, []helps.DevinTool{{Name: "lookup"}})
				require.NoError(t, err)
				contract.SetUpstreamModel(model, header)
				return contract
			}
			wire := devinSchemaNativeTurn(tc.raw, tc.tool, 0, tc.trailer)
			reply, audit, err := consumeDevinFramesToInteractionsWithOutput(bytes.NewReader(wire), model, model, nil, newContract())
			if tc.invalid {
				require.Error(t, err)
				require.Empty(t, reply)
			} else {
				require.NoError(t, err)
				require.Equal(t, tc.raw, audit.Content, "audit must preserve raw generated bytes")
				require.Equal(t, "lookup", ojson.GetBytesNoCopy(reply, "steps.0.name").String())
				require.Equal(t, "Paris", ojson.GetBytesNoCopy(reply, "steps.0.arguments.city").String())
				want := strings.ReplaceAll(tc.raw, "\n", `\n`)
				require.Equal(t, want, ojson.GetBytesNoCopy(reply, "steps.1.content.0.text").String())
			}
			out := make(chan cliproxyexecutor.StreamChunk, 64)
			NewDevinExecutor(&config.Config{}).streamDevinFramesForAuth(t.Context(), bytes.NewReader(wire), cliproxyexecutor.Request{Model: model, Payload: payload}, cliproxyexecutor.Options{Headers: header}, model, sdktranslator.FormatOpenAIResponse, nil, out, nil, newContract())
			close(out)
			var failures []error
			for chunk := range out {
				if chunk.Err != nil {
					failures = append(failures, chunk.Err)
				}
				if tc.invalid {
					require.Empty(t, chunk.Payload)
				}
			}
			if tc.invalid {
				require.Len(t, failures, 1)
			} else {
				require.Empty(t, failures)
			}
		})
	}
}
