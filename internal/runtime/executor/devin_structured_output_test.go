package executor

import (
	"bytes"
	"context"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/MoeForge/moego/ojson"
	"github.com/gin-gonic/gin"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/config"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/runtime/executor/helps"
	apihandlers "github.com/router-for-me/CLIProxyAPI/v8/sdk/api/handlers"
	cliproxyauth "github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/auth"
	cliproxyexecutor "github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/executor"
	coreusage "github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/usage"
	sdktranslator "github.com/router-for-me/CLIProxyAPI/v8/sdk/translator"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

const devinOutputSchema = `{"type":"object","properties":{"answer":{"const":9007199254740993}},"required":["answer"],"additionalProperties":false}`

func TestDevinFlashGuardRejectsBeforeReadingAnotherFrame(t *testing.T) {
	const marker = "X-Aporto-Flash-JSON-Guard"
	for _, tc := range []struct {
		name, model string
		header      []string
		early       bool
	}{
		{"configured channel", "gemini-3-8-flash-medium", []string{"early-v1"}, true},
		{"no opt-in", "gemini-3-8-flash-medium", nil, false},
		{"incorrect opt-in", "gemini-3-8-flash-medium", []string{"off"}, false},
		{"duplicate opt-in", "gemini-3-8-flash-medium", []string{"early-v1", "early-v1"}, false},
		{"different model", "claude-sonnet-4-6", []string{"early-v1"}, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			e := NewDevinExecutor(&config.Config{})
			payload := devinSchemaRequest(sdktranslator.FormatOpenAI, devinOutputSchema)
			req := cliproxyexecutor.Request{Model: tc.model, Payload: payload}
			opts := cliproxyexecutor.Options{SourceFormat: sdktranslator.FormatOpenAI, OriginalRequest: payload, Headers: make(http.Header)}
			for _, v := range tc.header {
				opts.Headers.Add(marker, v)
			}
			upstream, _, _, err := e.prepareDevinHTTPRequest(t.Context(), &cliproxyauth.Auth{Attributes: map[string]string{"api_key": "synthetic-only"}}, req, opts)
			require.NoError(t, err)
			require.Empty(t, upstream.Header.Values(marker))
			contract := upstream.Context().Value(helps.DevinStructuredOutputContextKey{}).(*helps.DevinStructuredOutput)
			contract.SetUpstreamModel(tc.model)
			if tc.early {
				probe := contract.NewJSONPrefixGuard(opts.Headers)
				if probe == nil {
					t.Skip("requires isolated synthetic channel marker digest linked at test time")
				}
				probe.Close()
			}
			wire := helps.WrapConnectEnvelope(appendDevinFieldBytes(nil, 3, []byte("{\"answer\":\"a")))
			wire = append(wire, helps.WrapConnectEnvelope(appendDevinFieldBytes(nil, 3, []byte("\n")))...)
			remaining := devinSchemaNativeTurn("b\"}", "", 0, "{}")
			wire = append(wire, remaining...)
			reader := bytes.NewReader(wire)
			out := make(chan cliproxyexecutor.StreamChunk, 16)
			e.streamDevinFramesForAuth(t.Context(), reader, req, opts, tc.model, sdktranslator.FormatOpenAI, nil, out, nil, contract)
			close(out)
			chunks := 0
			for chunk := range out {
				chunks++
				require.Empty(t, chunk.Payload)
				var local helps.DevinStructuredOutputError
				require.ErrorAs(t, chunk.Err, &local)
				require.Equal(t, 422, local.StatusCode())
			}
			require.Equal(t, 1, chunks)
			want := 0
			if tc.early {
				want = len(remaining)
			}
			require.Equal(t, want, reader.Len(), "early rejection must precede the next upstream read")
		})
	}
}

func TestDevinFlashClosedContainerBeforeTrailer(t *testing.T) {
	const model = "gemini-3-8-flash-medium"
	const object = `{"type":"object","properties":{"kind":{"enum":["ok"]}},"required":["kind"],"additionalProperties":false}`
	const array = `{"type":"array","items":{"type":"integer"},"minItems":2}`
	const schemaMismatch = "output does not match the requested schema"
	const invalidJSON = "output is not one bounded, unambiguous JSON value"
	const tick = "\x60\x60\x60"
	for _, tc := range []struct {
		name, schema    string
		fragments       []string
		trailer, reason string
		early           bool
	}{
		{"closed missing required", object, []string{"{", "}"}, "{}", schemaMismatch, true},
		{"closed wrong enum", object, []string{`{"kind":"ba`, `d"}`}, "{}", schemaMismatch, true},
		{"closed additional property", object, []string{`{"kind":"ok","other":1}`}, "{}", schemaMismatch, true},
		{"closed short array", array, []string{"[2", "]"}, "{}", schemaMismatch, true},
		{"closed invalid fenced object", object, []string{tick + "jSoN\r\n", "{}"}, "{}", schemaMismatch, true},
		{"required arrives later", object, []string{`{`, `"ki`, `nd":"o`, `k"}`}, "{}", "", false},
		{"array grows later", array, []string{`[1`, `,2]`}, "{}", "", false},
		{"valid split fence", object, []string{tick + "json\n{", `"kind":"ok"}`, "\r\n" + tick}, "{}", "", false},
		{"fence never closes", object, []string{tick + "json\n", `{"kind":"ok"}`}, "{}", invalidJSON, false},
		{"late trailer error", object, []string{`{"kind":"ok"}`}, `{"error":{"code":"unavailable","message":"fixture"}}`, "trailer", false},
		{"late nonwhitespace", object, []string{`{"kind":"ok"}`, "!"}, "{}", invalidJSON, true},
		{"duplicate keys preserve terminal policy", object, []string{`{"kind":"ok",`, `"kind":"ok"}`}, "{}", invalidJSON, false},
		{"unpaired surrogate preserves terminal policy", object, []string{`{"kind":"\uD800"}`}, "{}", invalidJSON, false},
		{"paired surrogate split", `{"type":"object"}`, []string{`{"kind":"\uD83D`, `\uDE00"}`}, "{}", "", false},
		{"undelimited number can extend", `{"const":12}`, []string{"1", "2"}, "{}", "", false},
		{"wrong delimited scalar remains terminal", `{"const":12}`, []string{"1", " "}, "{}", schemaMismatch, false},
		{"nullable null root", `{"type":["object","null"]}`, []string{"nu", "ll", " "}, "{}", "", false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			payload := devinSchemaRequest(sdktranslator.FormatOpenAI, tc.schema)
			contract, err := helps.ParseDevinStructuredOutput(payload, nil)
			require.NoError(t, err)
			contract.SetUpstreamModel(model)
			opts := cliproxyexecutor.Options{Headers: http.Header{"X-Aporto-Flash-Json-Guard": {"early-v1"}}}
			probe := contract.NewJSONPrefixGuard(opts.Headers)
			if probe == nil {
				t.Skip("requires isolated synthetic channel marker digest linked at test time")
			}
			probe.Close()
			var frames []byte
			for _, part := range tc.fragments {
				frames = append(frames, helps.WrapConnectEnvelope(appendDevinFieldBytes(nil, 3, []byte(part)))...)
			}
			out := make(chan cliproxyexecutor.StreamChunk, 64)
			trailer := bytes.NewReader(helps.WrapConnectEnvelopeWithFlag(helps.ConnectFlagEndStream, []byte(tc.trailer)))
			trailerRead := false
			checkpoint := devinContentCheckpointReader(func(p []byte) (int, error) {
				trailerRead = true
				require.Empty(t, out, "no output before the actual trailer")
				return trailer.Read(p)
			})
			body := io.MultiReader(bytes.NewReader(frames), checkpoint)
			NewDevinExecutor(&config.Config{}).streamDevinFramesForAuth(t.Context(), body, cliproxyexecutor.Request{Model: model, Payload: payload}, opts, model, sdktranslator.FormatOpenAI, nil, out, nil, contract)
			close(out)
			require.Equal(t, !tc.early, trailerRead)
			var failures []error
			chunks := 0
			for c := range out {
				if c.Err != nil {
					failures = append(failures, c.Err)
				}
				if len(c.Payload) > 0 {
					chunks++
				}
			}
			if tc.reason == "" {
				require.Empty(t, failures)
				require.Positive(t, chunks)
				return
			}
			require.Len(t, failures, 1)
			require.Zero(t, chunks)
			var failure helps.DevinStructuredOutputError
			if tc.reason == "trailer" {
				require.NotErrorAs(t, failures[0], &failure)
				return
			}
			require.ErrorAs(t, failures[0], &failure)
			require.Equal(t, http.StatusUnprocessableEntity, failure.StatusCode())
			require.Equal(t, tc.reason, failure.Reason)
		})
	}
}

func devinSchemaRequest(format sdktranslator.Format, schema string) []byte {
	if format == sdktranslator.FormatOpenAIResponse {
		return []byte(`{"model":"devin/swe-2","input":"answer","text":{"format":{"type":"json_schema","name":"output_marker","strict":true,"schema":` + schema + `}}}`)
	}
	return []byte(`{"model":"devin/swe-2","messages":[{"role":"user","content":"answer"}],"response_format":{"type":"json_schema","json_schema":{"name":"output_marker","strict":true,"schema":` + schema + `}}}`)
}

func devinSchemaNativeTurn(content, toolName string, stop uint64, trailer string) []byte {
	var frame []byte
	if content != "" {
		frame = appendDevinFieldBytes(frame, 3, []byte(content))
	}
	if toolName != "" {
		tool := appendDevinFieldBytes(nil, 1, []byte("toolu_original"))
		tool = appendDevinFieldBytes(tool, 2, []byte(toolName))
		tool = appendDevinFieldBytes(tool, 3, []byte(`{"city":"Paris"}`))
		frame = appendDevinFieldBytes(frame, 6, tool)
	}
	usage := appendVarintField(nil, 2, 11)
	usage = appendVarintField(usage, 3, 7)
	usage = appendVarintField(usage, 4, 3)
	usage = appendVarintField(usage, 5, 5)
	frame = appendDevinFieldBytes(frame, 7, usage)
	if stop > 0 {
		frame = appendVarintField(frame, 5, stop)
	}
	wire := helps.WrapConnectEnvelope(frame)
	if trailer != "" {
		wire = append(wire, helps.WrapConnectEnvelopeWithFlag(helps.ConnectFlagEndStream, []byte(trailer))...)
	}
	return wire
}

func TestDevinStructuredOutputRequestAndFinalPayloadRules(t *testing.T) {
	for _, format := range []sdktranslator.Format{sdktranslator.FormatOpenAI, sdktranslator.FormatOpenAIResponse} {
		for _, model := range []string{"devin/swe-2", "devin/future-family-model"} {
			t.Run(format.String()+"/"+model, func(t *testing.T) {
				payload := devinSchemaRequest(format, devinOutputSchema)
				req := cliproxyexecutor.Request{Model: model, Payload: payload}
				opts := cliproxyexecutor.Options{SourceFormat: format, OriginalRequest: payload}
				auth := &cliproxyauth.Auth{Attributes: map[string]string{"api_key": "offline-fixture"}}
				e := NewDevinExecutor(&config.Config{})
				httpReq, _, logBody, err := e.prepareDevinHTTPRequest(t.Context(), auth, req, opts)
				require.NoError(t, err)
				_, wire, err := helps.ReadConnectFrame(httpReq.Body)
				require.NoError(t, err)
				assert.Contains(t, string(wire), "output_marker")
				assert.Contains(t, string(wire), "9007199254740993")
				assert.Contains(t, ojson.GetBytesNoCopy(logBody, "system_prompt").String(), "JSON Schema:")
				contract, ok := httpReq.Context().Value(helps.DevinStructuredOutputContextKey{}).(*helps.DevinStructuredOutput)
				require.True(t, ok)
				require.NoError(t, contract.Validate(`{"answer":9007199254740993}`, nil, ""))

				e = NewDevinExecutor(&config.Config{Payload: config.PayloadConfig{Override: []config.PayloadRule{{
					Models: []config.PayloadModelRule{{Name: "*", Protocol: "devin"}},
					Params: map[string]any{"system_prompt": "explicit operator instruction"},
				}}}})
				httpReq, _, logBody, err = e.prepareDevinHTTPRequest(t.Context(), auth, req, opts)
				require.NoError(t, err)
				assert.Equal(t, "explicit operator instruction", ojson.GetBytesNoCopy(logBody, "system_prompt").String())
				_, wire, err = helps.ReadConnectFrame(httpReq.Body)
				require.NoError(t, err)
				assert.NotContains(t, string(wire), "output_marker")
				contract = httpReq.Context().Value(helps.DevinStructuredOutputContextKey{}).(*helps.DevinStructuredOutput)
				assert.Error(t, contract.Validate(`{"answer":1}`, nil, ""))
			})
		}
	}
}

func TestDevinStructuredOutputValidationBoundaries(t *testing.T) {
	contract, err := helps.ParseDevinStructuredOutput(devinSchemaRequest(sdktranslator.FormatOpenAI, devinOutputSchema), []helps.DevinTool{{Name: "weather"}})
	require.NoError(t, err)
	for _, test := range []struct {
		name, content string
		valid         bool
	}{
		{"exact integer", `{"answer":9007199254740993}`, true},
		{"wrong const", `{"answer":9007199254740992}`, false},
		{"missing required", `{}`, false},
		{"extra property", `{"answer":9007199254740993,"extra":0}`, false},
		{"wrong type", `{"answer":"9007199254740993"}`, false},
		{"duplicate key", `{"answer":0,"answer":9007199254740993}`, false},
		{"duplicate escaped key", `{"answer":0,"answ\u0065r":9007199254740993}`, false},
		{"unpaired surrogate", `{"answer":"\ud800"}`, false},
		{"multiple documents", `{"answer":9007199254740993} {}`, false},
		{"markdown", "```json\n{\"answer\":9007199254740993}\n```", false},
		{"refusal", "I cannot help with that", false},
		{"partial", `{"answer":`, false},
		{"oversized", strings.Repeat(" ", 1<<20) + `{}`, false},
		{"huge exponent", `{"answer":1e999999999}`, false},
		{"depth", strings.Repeat("[", 65) + "0" + strings.Repeat("]", 65), false},
	} {
		t.Run(test.name, func(t *testing.T) {
			errValidate := contract.Validate(test.content, nil, "")
			if test.valid {
				require.NoError(t, errValidate)
				return
			}
			var structuredErr helps.DevinStructuredOutputError
			require.ErrorAs(t, errValidate, &structuredErr)
			assert.Equal(t, http.StatusUnprocessableEntity, structuredErr.StatusCode())
			assert.True(t, structuredErr.IsRequestStop())
			assert.True(t, structuredErr.IsRequestScoped())
			assert.NotContains(t, errValidate.Error(), test.content)
		})
	}
	assert.NoError(t, contract.Validate("", []helps.DevinToolCall{{Name: "weather"}}, ""))
	assert.NoError(t, contract.Validate(`{"answer":9007199254740993}`, []helps.DevinToolCall{{Name: "weather"}}, ""))
	assert.Error(t, contract.Validate("plain preamble", []helps.DevinToolCall{{Name: "weather"}}, ""))
	assert.Error(t, contract.Validate("", []helps.DevinToolCall{{Name: "unknown"}}, ""))
	assert.NoError(t, contract.Validate("", nil, "length"))
	assert.NoError(t, contract.Validate("", nil, "content_filter"))
	assert.Contains(t, contract.Validate(`{"answer":`, nil, "length").Error(), "length limit")
	assert.Contains(t, contract.Validate(`{"answer":`, nil, "content_filter").Error(), "filtered")
}

func TestDevinStructuredOutputPublicErrorsPreserveTerminalStatus(t *testing.T) {
	for _, output := range []bool{false, true} {
		err := helps.DevinStructuredOutputError{Output: output, Reason: "output does not match the requested schema"}
		status := err.StatusCode()
		chat := apihandlers.BuildErrorResponseBody(status, err.Error())
		responses := apihandlers.BuildOpenAIResponsesStreamErrorChunk(status, err.Error(), 0)
		codex := apihandlers.BuildOpenAIResponsesStreamFailedChunk(status, err.Error(), 0)
		for _, test := range []struct {
			body []byte
			path string
		}{{chat, "error"}, {responses, "error"}, {codex, "response.error"}} {
			node := ojson.GetBytesNoCopy(test.body, test.path)
			assert.Equal(t, ojson.Number, node.Get("code").Type)
			assert.EqualValues(t, status, node.Get("code").Int())
			assert.False(t, node.Get("retryable").Bool())
			assert.Equal(t, "invalid_request_error", node.Get("type").String())
			assert.NotContains(t, strings.ToLower(node.Get("message").String()), "devin")
			assert.NotContains(t, node.Get("message").String(), `{"error"`)
		}
	}
}

func TestDevinStructuredOutputPatchToolCannotReclassifySchemaFailure(t *testing.T) {
	doc := ojson.NewDoc(devinSchemaRequest(sdktranslator.FormatOpenAIResponse, devinOutputSchema))
	require.NoError(t, doc.SetRaw("tools", `[{"type":"custom","name":"apply_patch"}]`))
	payload := doc.Bytes()
	require.True(t, helps.ApplyPatchRequested(payload))
	wire := devinSchemaNativeTurn("plain preamble", "apply_patch", 0, `{}`)
	rt := roundTripperFunc(func(*http.Request) (*http.Response, error) {
		return &http.Response{StatusCode: 200, Header: http.Header{}, Body: io.NopCloser(bytes.NewReader(wire))}, nil
	})
	ctx := context.WithValue(t.Context(), "cliproxy.roundtripper", rt)
	response, err := NewDevinExecutor(&config.Config{}).Execute(ctx, &cliproxyauth.Auth{Attributes: map[string]string{"api_key": "offline-fixture"}}, cliproxyexecutor.Request{Model: "devin/swe-2", Payload: payload}, cliproxyexecutor.Options{SourceFormat: sdktranslator.FormatOpenAIResponse, OriginalRequest: payload})
	var structuredErr helps.DevinStructuredOutputError
	require.ErrorAs(t, err, &structuredErr)
	assert.Equal(t, http.StatusUnprocessableEntity, structuredErr.StatusCode())
	assert.Empty(t, response.Payload)
}

func TestDevinStructuredOutputSchemaAssertions(t *testing.T) {
	for _, test := range []struct {
		name, schema, valid, invalid string
	}{
		{"local ref", `{"$defs":{"n":{"type":"integer"}},"type":"object","properties":{"n":{"$ref":"#/$defs/n"}},"required":["n"]}`, `{"n":1}`, `{"n":1.1}`},
		{"range and multiple", `{"type":"object","properties":{"n":{"type":"number","minimum":0.1,"exclusiveMaximum":0.5,"multipleOf":0.1}},"required":["n"]}`, `{"n":0.3}`, `{"n":0.31}`},
		{"array", `{"type":"object","properties":{"a":{"type":"array","items":{"enum":[1,2]},"uniqueItems":true,"minItems":1,"maxItems":2}},"required":["a"]}`, `{"a":[1,2]}`, `{"a":[1,1]}`},
		{"oneOf", `{"type":"object","properties":{"v":{"oneOf":[{"type":"string"},{"type":"number"}]}},"required":["v"]}`, `{"v":2}`, `{"v":false}`},
		{"format", `{"type":"object","properties":{"v":{"type":"string","format":"date"}},"required":["v"]}`, `{"v":"2026-12-03"}`, `{"v":"not-a-date"}`},
		{"pattern", `{"type":"object","properties":{"v":{"type":"string","pattern":"^[a-z]{2}$"}},"required":["v"]}`, `{"v":"ab"}`, `{"v":"abc"}`},
		{"surrogates", `{"type":"object","properties":{"v":{"const":"𝄞"}},"required":["v"]}`, `{"v":"\uD834\uDD1E"}`, `{"v":"\uD834"}`},
	} {
		t.Run(test.name, func(t *testing.T) {
			contract, err := helps.ParseDevinStructuredOutput(devinSchemaRequest(sdktranslator.FormatOpenAI, test.schema), nil)
			require.NoError(t, err)
			require.NoError(t, contract.Validate(test.valid, nil, ""))
			assert.Error(t, contract.Validate(test.invalid, nil, ""))
		})
	}
}

func TestDevinStructuredOutputRejectsUnsupportedSchemasBeforeDispatch(t *testing.T) {
	for _, schema := range []string{
		`{"$ref":"https://example.invalid/schema"}`,
		`{"$ref":"file:///private/fixture.json"}`,
		`{"$schema":"http://json-schema.org/draft-07/schema#"}`,
		`{"$id":"https://example.invalid/schema"}`,
		`{"unknownAssertion":true}`,
		`{"type":"unknown"}`,
		`{"format":"unknown"}`,
		`{"$defs":{"recursive":{"$ref":"#/$defs/recursive"}},"$ref":"#/$defs/recursive"}`,
		`{"type":"object","type":"string"}`,
		`{"type":"string","contentEncoding":"base64"}`,
		`{"description":"` + strings.Repeat("x", 65536) + `"}`,
	} {
		t.Run(schema[:min(len(schema), 70)], func(t *testing.T) {
			payload := devinSchemaRequest(sdktranslator.FormatOpenAI, schema)
			calls := 0
			rt := roundTripperFunc(func(*http.Request) (*http.Response, error) { calls++; return nil, fmt.Errorf("unexpected transport") })
			ctx := context.WithValue(t.Context(), "cliproxy.roundtripper", rt)
			_, err := NewDevinExecutor(&config.Config{}).Execute(ctx, &cliproxyauth.Auth{Attributes: map[string]string{"api_key": "offline-fixture"}}, cliproxyexecutor.Request{Model: "devin/swe-2", Payload: payload}, cliproxyexecutor.Options{SourceFormat: sdktranslator.FormatOpenAI})
			var structuredErr helps.DevinStructuredOutputError
			require.ErrorAs(t, err, &structuredErr)
			assert.Equal(t, http.StatusBadRequest, structuredErr.StatusCode())
			assert.Zero(t, calls)
		})
	}
	for _, schema := range []string{
		`{"$defs":{"value":{"type":"integer"}},"type":"object","properties":{"value":{"$ref":"#/$defs/value"}}}`,
		`{"type":"object","properties":{"$ref":{"const":{"format":"literal data","unknownAssertion":1}}}}`,
	} {
		_, err := helps.ParseDevinStructuredOutput(devinSchemaRequest(sdktranslator.FormatOpenAI, schema), nil)
		require.NoError(t, err)
	}
}

func TestDevinStructuredOutputProtocols(t *testing.T) {
	for _, format := range []sdktranslator.Format{sdktranslator.FormatOpenAI, sdktranslator.FormatOpenAIResponse} {
		for _, streaming := range []bool{false, true} {
			for _, test := range []struct {
				name, content, tool, trailer string
				stop                         uint64
				valid                        bool
			}{
				{"valid", `{"answer":9007199254740993}`, "", `{}`, 0, true},
				{"mismatch", `{"answer":9007199254740992}`, "", `{}`, 0, false},
				{"refusal", "I cannot help with that", "", `{}`, 0, false},
				{"tool", "", "weather", `{}`, 0, true},
				{"mixed valid", `{"answer":9007199254740993}`, "weather", `{}`, 0, true},
				{"mixed", "plain preamble", "weather", `{}`, 0, false},
				{"undeclared", "", "unknown", `{}`, 0, false},
				{"length", "", "", `{}`, 3, true},
				{"filtered", "", "", `{}`, 11, true},
				{"truncated", `{"answer":9007199254740993}`, "", "", 0, false},
				{"trailer failure", `{"answer":9007199254740993}`, "", `{"error":{"code":"internal","message":"fixture failure"}}`, 0, false},
			} {
				t.Run(fmt.Sprintf("%s/stream=%t/%s", format, streaming, test.name), func(t *testing.T) {
					capture := &multiProviderUsageCapture{alias: t.Name(), records: make(chan coreusage.Record, 8)}
					coreusage.RegisterNamedPlugin(t.Name(), capture)
					t.Cleanup(func() { coreusage.RegisterNamedPlugin(t.Name(), multiProviderNoopUsagePlugin{}) })
					payload := devinSchemaRequest(format, devinOutputSchema)
					doc := ojson.NewDoc(payload)
					if format == sdktranslator.FormatOpenAI {
						require.NoError(t, doc.SetRaw("tools", `[{"type":"function","function":{"name":"weather","parameters":{"type":"object"}}}]`))
					} else {
						require.NoError(t, doc.SetRaw("tools", `[{"type":"function","name":"weather","parameters":{"type":"object"}}]`))
					}
					payload = doc.Bytes()
					wire := devinSchemaNativeTurn(test.content, test.tool, test.stop, test.trailer)
					calls := 0
					rt := roundTripperFunc(func(*http.Request) (*http.Response, error) {
						calls++
						return &http.Response{StatusCode: 200, Header: http.Header{}, Body: io.NopCloser(bytes.NewReader(wire))}, nil
					})
					ctx := context.WithValue(t.Context(), "cliproxy.roundtripper", rt)
					ctx = coreusage.WithRequestedModelAlias(ctx, t.Name())
					e := NewDevinExecutor(&config.Config{})
					auth := &cliproxyauth.Auth{Provider: "devin", Attributes: map[string]string{"api_key": "offline-fixture"}}
					req := cliproxyexecutor.Request{Model: "devin/swe-2", Payload: payload}
					opts := cliproxyexecutor.Options{SourceFormat: format, OriginalRequest: payload, Stream: streaming}
					var result []byte
					var err error
					if streaming {
						var stream *cliproxyexecutor.StreamResult
						stream, err = e.ExecuteStream(ctx, auth, req, opts)
						require.NoError(t, err)
						for chunk := range stream.Chunks {
							result = append(result, chunk.Payload...)
							if chunk.Err != nil {
								err = chunk.Err
								assert.Empty(t, result, "invalid output must never escape before the error")
							}
						}
					} else {
						var response cliproxyexecutor.Response
						response, err = e.Execute(ctx, auth, req, opts)
						result = response.Payload
					}
					assert.Equal(t, 1, calls)
					// A queue barrier makes the exactly-once assertion deterministic.
					coreusage.PublishRecord(ctx, coreusage.Record{Alias: t.Name(), Model: "barrier"})
					usageRecords := 0
					for {
						record := capture.await(t)
						if record.Model == "barrier" {
							break
						}
						usageRecords++
						assert.EqualValues(t, 19, record.Detail.InputTokens)
						assert.EqualValues(t, 7, record.Detail.OutputTokens)
						assert.EqualValues(t, 5, record.Detail.CachedTokens)
						assert.EqualValues(t, 3, record.Detail.CacheCreationTokens)
						assert.Equal(t, !test.valid, record.Failed)
					}
					assert.Equal(t, 1, usageRecords)
					if !test.valid {
						require.Error(t, err)
						assert.Empty(t, result)
						if test.name == "mismatch" || test.name == "refusal" || test.name == "mixed" || test.name == "undeclared" {
							var structuredErr helps.DevinStructuredOutputError
							require.ErrorAs(t, err, &structuredErr)
							assert.Equal(t, http.StatusUnprocessableEntity, structuredErr.StatusCode())
							assert.NotContains(t, strings.ToLower(err.Error()), "devin")
						}
						return
					}
					require.NoError(t, err)
					require.NotEmpty(t, result)
					if test.name == "valid" || test.name == "mixed valid" {
						assert.Contains(t, string(result), "9007199254740993")
					}
					if test.name == "tool" || test.name == "mixed valid" {
						assert.Contains(t, string(result), "weather")
						assert.Contains(t, string(result), "toolu_original")
						assert.Contains(t, string(result), "Paris")
					}
					if test.stop != 0 {
						if format == sdktranslator.FormatOpenAI {
							assert.Contains(t, string(result), map[uint64]string{3: "length", 11: "content_filter"}[test.stop])
						} else {
							assert.Contains(t, string(result), "incomplete")
						}
					}
				})
			}
		}
	}
}

func TestDevinJSONObjectOnOptedInChannel(t *testing.T) {
	header := http.Header{"X-Aporto-Flash-Json-Guard": {"early-v1"}}
	if !helps.DevinFlashGuardMatches(header) {
		t.Skip("requires isolated synthetic channel marker digest linked at test time")
	}
	for _, wire := range []struct {
		format  sdktranslator.Format
		payload string
	}{
		{sdktranslator.FormatOpenAI, `{"messages":[{"role":"user","content":"Return JSON"}],"response_format":{"type":"json_object"}}`},
		{sdktranslator.FormatOpenAIResponse, `{"input":"Return JSON","text":{"format":{"type":"json_object"}}}`},
	} {
		for _, streaming := range []bool{false, true} {
			for _, test := range []struct {
				name, content string
				optedIn, ok   bool
			}{
				{"object", `{"answer":9007199254740993}`, true, true},
				{"array", `[{"answer":1}]`, true, false},
				{"truncated", `{"answer":`, true, false},
				{"multiple values", `{} {}`, true, false},
				{"unmarked channel", `[{"answer":1}]`, false, true},
			} {
				t.Run(fmt.Sprintf("%s/stream=%t/%s", wire.format, streaming, test.name), func(t *testing.T) {
					rt := roundTripperFunc(func(*http.Request) (*http.Response, error) {
						body := devinSchemaNativeTurn(test.content, "", 0, "{}")
						return &http.Response{StatusCode: http.StatusOK, Header: http.Header{}, Body: io.NopCloser(bytes.NewReader(body))}, nil
					})
					ctx := context.WithValue(t.Context(), "cliproxy.roundtripper", rt)
					e := NewDevinExecutor(&config.Config{})
					auth := &cliproxyauth.Auth{Provider: "devin", Attributes: map[string]string{"api_key": "offline-fixture"}}
					req := cliproxyexecutor.Request{Model: "devin/gemini-3-8-flash-medium", Payload: []byte(wire.payload)}
					opts := cliproxyexecutor.Options{SourceFormat: wire.format, OriginalRequest: req.Payload, Stream: streaming}
					if test.optedIn {
						opts.Headers = header.Clone()
					}

					var body []byte
					var err error
					if streaming {
						stream, errStream := e.ExecuteStream(ctx, auth, req, opts)
						require.NoError(t, errStream)
						for chunk := range stream.Chunks {
							body = append(body, chunk.Payload...)
							if chunk.Err != nil {
								err = chunk.Err
							}
						}
					} else {
						response, execErr := e.Execute(ctx, auth, req, opts)
						body, err = response.Payload, execErr
					}
					if test.ok {
						require.NoError(t, err)
						require.NotEmpty(t, body)
						assert.Contains(t, string(body), "answer")
						return
					}
					var rejection helps.DevinStructuredOutputError
					require.ErrorAs(t, err, &rejection)
					assert.Equal(t, http.StatusUnprocessableEntity, rejection.StatusCode())
					assert.Empty(t, body)
				})
			}
		}
	}
}

func TestDevinStructuredOutputNonStrictIsolation(t *testing.T) {
	for _, format := range []sdktranslator.Format{sdktranslator.FormatOpenAI, sdktranslator.FormatOpenAIResponse} {
		for _, strict := range []string{"false", "absent"} {
			t.Run(format.String()+"/"+strict, func(t *testing.T) {
				doc := ojson.NewDoc(devinSchemaRequest(format, `{"unsupported":"ignored as before"}`))
				path := "response_format.json_schema.strict"
				if format == sdktranslator.FormatOpenAIResponse {
					path = "text.format.strict"
				}
				if strict == "absent" {
					require.NoError(t, doc.Delete(path))
				} else {
					require.NoError(t, doc.Set(path, false))
				}
				payload := doc.Bytes()
				contract, err := helps.ParseDevinStructuredOutput(payload, nil)
				require.NoError(t, err)
				assert.Nil(t, contract)
				rt := roundTripperFunc(func(*http.Request) (*http.Response, error) {
					return &http.Response{StatusCode: 200, Header: http.Header{}, Body: io.NopCloser(bytes.NewReader(devinSchemaNativeTurn("ordinary prose", "", 0, `{}`)))}, nil
				})
				ctx := context.WithValue(t.Context(), "cliproxy.roundtripper", rt)
				response, err := NewDevinExecutor(&config.Config{}).Execute(ctx, &cliproxyauth.Auth{Attributes: map[string]string{"api_key": "offline-fixture"}}, cliproxyexecutor.Request{Model: "devin/swe-2", Payload: payload}, cliproxyexecutor.Options{SourceFormat: format})
				require.NoError(t, err)
				assert.Contains(t, string(response.Payload), "ordinary prose")
			})
		}
	}
}

func TestDevinStructuredOutputAggregateLimitsAndCancellation(t *testing.T) {
	contract, err := helps.ParseDevinStructuredOutput(devinSchemaRequest(sdktranslator.FormatOpenAI, devinOutputSchema), nil)
	require.NoError(t, err)
	for _, field := range []int{3, 6, 9, 10} {
		t.Run(fmt.Sprintf("field_%d", field), func(t *testing.T) {
			frame := appendDevinFieldBytes(nil, field, bytes.Repeat([]byte("x"), helps.DevinStructuredOutputBufferLimit+1))
			wire := helps.WrapConnectEnvelope(frame)
			_, _, errConsume := consumeDevinFramesToInteractionsWithOutput(bytes.NewReader(wire), "devin/swe-2", "swe-2-high", nil, contract)
			var structuredErr helps.DevinStructuredOutputError
			require.ErrorAs(t, errConsume, &structuredErr)
			out := make(chan cliproxyexecutor.StreamChunk, 2)
			NewDevinExecutor(&config.Config{}).streamDevinFramesForAuth(t.Context(), bytes.NewReader(wire), cliproxyexecutor.Request{Model: "devin/swe-2"}, cliproxyexecutor.Options{}, "swe-2-high", sdktranslator.FormatOpenAI, nil, out, nil, contract)
			close(out)
			chunk := <-out
			require.ErrorAs(t, chunk.Err, &structuredErr)
			assert.Empty(t, chunk.Payload)
			assert.Empty(t, out)
		})
	}
	ctx, cancel := context.WithCancel(t.Context())
	wire := devinSchemaNativeTurn(`{"answer":9007199254740993}`, "", 0, "")
	out := make(chan cliproxyexecutor.StreamChunk, 8)
	body := io.MultiReader(bytes.NewReader(wire), devinContentCheckpointReader(func([]byte) (int, error) {
		assert.Empty(t, out)
		cancel()
		return 0, context.Canceled
	}))
	NewDevinExecutor(&config.Config{}).streamDevinFramesForAuth(ctx, body, cliproxyexecutor.Request{Model: "devin/swe-2"}, cliproxyexecutor.Options{}, "swe-2-high", sdktranslator.FormatOpenAI, nil, out, nil, contract)
	assert.Empty(t, out)
}

func TestDevinTemperatureOnlyExplicitNumericZero(t *testing.T) {
	for _, format := range []sdktranslator.Format{sdktranslator.FormatOpenAI, sdktranslator.FormatOpenAIResponse, sdktranslator.FormatInteractions} {
		for _, test := range []struct {
			literal string
			want    float64
		}{
			{"", 1}, {"null", 0}, {`"0"`, 0}, {"false", 0},
			{"0", 0.01}, {"0.0", 0.01}, {"-0", 0.01}, {"0e2", 0.01}, {"0e999999999", 0.01},
			{"0.001", 0.001}, {"0.7", 0.7}, {"1e-400", 0},
		} {
			t.Run(format.String()+"/"+test.literal, func(t *testing.T) {
				body := ojson.NewDocString(`{"messages":[{"role":"user","content":"answer"}]}`)
				path := "temperature"
				if format == sdktranslator.FormatOpenAIResponse {
					body = ojson.NewDocString(`{"input":"answer"}`)
				} else if format == sdktranslator.FormatInteractions {
					body = ojson.NewDocString(`{"input":[{"type":"user_input","content":[{"type":"text","text":"answer"}]}]}`)
					path = "generation_config.temperature"
				}
				if test.literal != "" {
					require.NoError(t, body.SetRaw(path, test.literal))
				}
				payload := bytes.Clone(body.Bytes())
				original := bytes.Clone(payload)
				req := cliproxyexecutor.Request{Model: "devin/swe-2", Payload: payload}
				opts := cliproxyexecutor.Options{SourceFormat: format, OriginalRequest: original}
				httpReq, _, _, err := NewDevinExecutor(&config.Config{}).prepareDevinHTTPRequest(t.Context(), &cliproxyauth.Auth{Attributes: map[string]string{"api_key": "offline-fixture"}}, req, opts)
				require.NoError(t, err)
				_, wire, err := helps.ReadConnectFrame(httpReq.Body)
				require.NoError(t, err)
				_, nativeView, err := helps.FinalizeDevinPayload(wire, func(b []byte) []byte { return b })
				require.NoError(t, err)
				assert.Equal(t, test.want, ojson.GetBytesNoCopy(nativeView, "completion_config.temperature").Float())
				assert.Equal(t, body.Bytes(), req.Payload)
				assert.Equal(t, body.Bytes(), opts.OriginalRequest)
			})
		}
	}
}

func TestDevinTemperaturePreservesFinalPayloadRules(t *testing.T) {
	for _, test := range []struct {
		literal string
		config  config.PayloadConfig
		want    float64
	}{
		{"0", config.PayloadConfig{Override: []config.PayloadRule{{Models: []config.PayloadModelRule{{Name: "*", Protocol: "devin"}}, Params: map[string]any{"completion_config.temperature": 0}}}}, 0},
		{"0", config.PayloadConfig{Override: []config.PayloadRule{{Models: []config.PayloadModelRule{{Name: "*", Protocol: "devin"}}, Params: map[string]any{"completion_config.temperature": 0.4}}}}, 0.4},
		{"", config.PayloadConfig{Default: []config.PayloadRule{{Models: []config.PayloadModelRule{{Name: "*", Protocol: "devin"}}, Params: map[string]any{"completion_config.temperature": 0.3}}}}, 0.3},
	} {
		body := ojson.NewDocString(`{"messages":[{"role":"user","content":"answer"}]}`)
		if test.literal != "" {
			require.NoError(t, body.SetRaw("temperature", test.literal))
		}
		_, _, view, err := NewDevinExecutor(&config.Config{Payload: test.config}).prepareDevinHTTPRequest(t.Context(), &cliproxyauth.Auth{Attributes: map[string]string{"api_key": "offline-fixture"}}, cliproxyexecutor.Request{Model: "devin/swe-2", Payload: body.Bytes()}, cliproxyexecutor.Options{SourceFormat: sdktranslator.FormatOpenAI})
		require.NoError(t, err)
		assert.Equal(t, test.want, ojson.GetBytesNoCopy(view, "completion_config.temperature").Float())
	}
}

func TestDevinTemperatureDoesNotChangeClientResponse(t *testing.T) {
	for _, format := range []sdktranslator.Format{sdktranslator.FormatOpenAI, sdktranslator.FormatOpenAIResponse} {
		for _, streaming := range []bool{false, true} {
			t.Run(fmt.Sprintf("%s/stream=%t", format, streaming), func(t *testing.T) {
				doc := ojson.NewDoc(devinSchemaRequest(format, devinOutputSchema))
				require.NoError(t, doc.Set("temperature", 0))
				payload := bytes.Clone(doc.Bytes())
				wire := devinSchemaNativeTurn(`{"answer":9007199254740993}`, "", 0, `{}`)
				rt := roundTripperFunc(func(*http.Request) (*http.Response, error) {
					return &http.Response{StatusCode: 200, Header: http.Header{}, Body: io.NopCloser(bytes.NewReader(wire))}, nil
				})
				ctx := context.WithValue(t.Context(), "cliproxy.roundtripper", rt)
				e := NewDevinExecutor(&config.Config{})
				auth := &cliproxyauth.Auth{Attributes: map[string]string{"api_key": "offline-fixture"}}
				req := cliproxyexecutor.Request{Model: "devin/swe-2", Payload: payload}
				opts := cliproxyexecutor.Options{SourceFormat: format, OriginalRequest: payload, Stream: streaming}
				var result []byte
				if streaming {
					stream, err := e.ExecuteStream(ctx, auth, req, opts)
					require.NoError(t, err)
					assert.Empty(t, stream.Headers)
					for chunk := range stream.Chunks {
						require.NoError(t, chunk.Err)
						result = append(result, chunk.Payload...)
					}
				} else {
					response, err := e.Execute(ctx, auth, req, opts)
					require.NoError(t, err)
					assert.Empty(t, response.Headers)
					result = response.Payload
				}
				assert.NotContains(t, string(result), "0.01")
				assert.Equal(t, doc.Bytes(), req.Payload)
				assert.Equal(t, doc.Bytes(), opts.OriginalRequest)
				for _, line := range strings.Split(string(result), "\n") {
					line = strings.TrimPrefix(line, "data: ")
					for _, path := range []string{"temperature", "response.temperature"} {
						if value := ojson.Get(line, path); value.Exists() {
							assert.Zero(t, value.Float())
						}
					}
				}
			})
		}
	}
}

// The checkpoint is reached only after the text frame has been fully consumed.
// Seeing no emitted chunks there proves validation precedes the first content delta.
func TestDevinStructuredOutputStreamWithholdsUntilTrailer(t *testing.T) {
	contract, err := helps.ParseDevinStructuredOutput(devinSchemaRequest(sdktranslator.FormatOpenAI, devinOutputSchema), nil)
	require.NoError(t, err)
	wire := devinSchemaNativeTurn(`{"answer":9007199254740993}`, "", 0, "")
	out := make(chan cliproxyexecutor.StreamChunk, 32)
	trailer := bytes.NewReader(helps.WrapConnectEnvelopeWithFlag(helps.ConnectFlagEndStream, []byte(`{}`)))
	checkpoint := devinContentCheckpointReader(func(p []byte) (int, error) {
		assert.Empty(t, out)
		return trailer.Read(p)
	})
	body := io.MultiReader(bytes.NewReader(wire), checkpoint)
	NewDevinExecutor(&config.Config{}).streamDevinFramesForAuth(t.Context(), body, cliproxyexecutor.Request{Model: "devin/swe-2"}, cliproxyexecutor.Options{}, "swe-2-high", sdktranslator.FormatOpenAI, nil, out, nil, contract)
	close(out)
	var payload []byte
	for chunk := range out {
		assert.NoError(t, chunk.Err)
		payload = append(payload, chunk.Payload...)
	}
	assert.Contains(t, string(payload), "9007199254740993")
}

func TestDevinStrictJSONFenceUsesFinalModel(t *testing.T) {
	const valid = `{"answer":9007199254740993}`
	fenced := "```json\n" + valid + "\n```"
	for _, tc := range []struct {
		request, override string
		repair            bool
	}{
		{"devin/gemini-3-8-flash", "", true},
		{"devin/gemini-3.8-flash(low)", "", true},
		{"devin/gemini-3-8-flash", "swe-2-high", false},
		{"devin/swe-2", "gemini-3-8-flash-medium", true},
		{"devin/swe-2", "gemini-3-8-flash-lite", false},
	} {
		t.Run(tc.request+"/"+tc.override, func(t *testing.T) {
			cfg := &config.Config{}
			if tc.override != "" {
				cfg.Payload.Override = []config.PayloadRule{{
					Models: []config.PayloadModelRule{{Name: "*", Protocol: "devin"}},
					Params: map[string]any{"model": tc.override},
				}}
			}
			e := NewDevinExecutor(cfg)
			req := cliproxyexecutor.Request{Model: tc.request, Payload: devinSchemaRequest(sdktranslator.FormatOpenAI, devinOutputSchema)}
			auth := &cliproxyauth.Auth{Attributes: map[string]string{"api_key": "offline-fixture"}}
			upstream, _, _, err := e.prepareDevinHTTPRequest(t.Context(), auth, req, cliproxyexecutor.Options{SourceFormat: sdktranslator.FormatOpenAI})
			require.NoError(t, err)
			contract := upstream.Context().Value(helps.DevinStructuredOutputContextKey{}).(*helps.DevinStructuredOutput)
			wire := devinSchemaNativeTurn(fenced, "", 0, `{}`)
			reply, audit, err := consumeDevinFramesToInteractionsWithOutput(bytes.NewReader(wire), req.Model, tc.override, auth, contract)
			require.Equal(t, fenced, audit.Content)
			if !tc.repair {
				var rejected helps.DevinStructuredOutputError
				require.ErrorAs(t, err, &rejected)
				require.Equal(t, 422, rejected.StatusCode())
				require.Empty(t, reply)
				return
			}
			require.NoError(t, err)
			assert.Equal(t, valid, ojson.GetBytesNoCopy(reply, "steps.0.content.0.text").String())
		})
	}
}

func TestDevinStrictJSONFenceBoundaries(t *testing.T) {
	contract, err := helps.ParseDevinStructuredOutput(devinSchemaRequest(sdktranslator.FormatOpenAI, `{"type":"object","properties":{"value":{"type":"string"}},"required":["value"],"additionalProperties":false}`), []helps.DevinTool{{Name: "lookup"}})
	require.NoError(t, err)
	contract.SetUpstreamModel("gemini-3-8-flash-high")
	text := "{\"value\":\"é```雪\"}"
	fenced := "```json\n" + text + "\n```"
	for _, tc := range []struct {
		name, raw, want, finish string
		calls                   []helps.DevinToolCall
	}{
		{name: "original bytes", raw: " \n" + text + " ", want: " \n" + text + " "},
		{name: "single labeled block", raw: fenced, want: text},
		{name: "bare block CRLF", raw: " \t```\r\n " + text + " \r\n```\n", want: " " + text + " "},
		{name: "trailing explanation", raw: fenced + "\nDone"},
		{name: "multiple blocks", raw: fenced + "\n" + fenced},
		{name: "duplicate keys", raw: "```json\n{\"value\":\"a\",\"value\":\"b\"}\n```"},
		{name: "wrong schema", raw: "```json\n{}\n```"},
		{name: "oversize envelope", raw: strings.Repeat(" ", 1<<20) + fenced},
		{name: "incomplete", raw: fenced, finish: "length"},
		{name: "filtered", raw: fenced, finish: "content_filter"},
		{name: "mixed tool turn", raw: fenced, calls: []helps.DevinToolCall{{Name: "lookup"}}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			first, last, err := contract.ValidatedTextRange(tc.raw, tc.calls, tc.finish)
			if tc.want == "" {
				var rejected helps.DevinStructuredOutputError
				require.ErrorAs(t, err, &rejected)
				assert.Equal(t, 422, rejected.StatusCode())
				return
			}
			require.NoError(t, err)
			assert.Equal(t, tc.want, tc.raw[first:last])
		})
	}
}

func TestDevinStrictJSONFencePreservesStreamFragments(t *testing.T) {
	for _, marker := range []string{"", "early-v1"} {
		t.Run("channel-"+marker, func(t *testing.T) {
			contract, err := helps.ParseDevinStructuredOutput(devinSchemaRequest(sdktranslator.FormatOpenAI, `{"type":"string"}`), nil)
			require.NoError(t, err)
			contract.SetUpstreamModel("gemini-3-8-flash-medium")
			// Split the opening fence, a multibyte character, and the closing fence across native frames.
			var wire []byte
			for _, fragment := range []string{"``", "`json\r\n\"A", "\xe9", "\x9b\xaa", "B\"\r", "\n``", "`"} {
				wire = append(wire, helps.WrapConnectEnvelope(appendDevinFieldBytes(nil, 3, []byte(fragment)))...)
			}
			wire = append(wire, helps.WrapConnectEnvelopeWithFlag(helps.ConnectFlagEndStream, []byte(`{}`))...)
			out := make(chan cliproxyexecutor.StreamChunk, 32)
			ginCtx, _ := gin.CreateTestContext(httptest.NewRecorder())
			ctx := context.WithValue(t.Context(), "gin", ginCtx)
			e := NewDevinExecutor(&config.Config{SDKConfig: config.SDKConfig{RequestLog: true}})
			e.streamDevinFramesForAuth(ctx, bytes.NewReader(wire), cliproxyexecutor.Request{Model: "devin/gemini-3-8-flash"}, cliproxyexecutor.Options{Headers: http.Header{"X-Aporto-Flash-Json-Guard": {marker}}}, "gemini-3-8-flash-medium", sdktranslator.FormatOpenAIResponse, nil, out, nil, contract)
			close(out)
			var deltas []string
			var terminalText string
			for chunk := range out {
				require.NoError(t, chunk.Err)
				for _, line := range strings.Split(string(chunk.Payload), "\n") {
					doc := ojson.ParseBytes([]byte(strings.TrimPrefix(line, "data: ")))
					switch doc.Get("type").String() {
					case "response.output_text.delta":
						deltas = append(deltas, doc.Get("delta").String())
					case "response.completed":
						terminalText = doc.Get("response.output.0.content.0.text").String()
					}
				}
			}
			assert.Equal(t, []string{"\"A", "雪", "B\""}, deltas)
			assert.Equal(t, "\"A雪B\"", terminalText)
			// The upstream summary retains the original envelope, even without a usage frame.
			logged, ok := ginCtx.Get("API_RESPONSE")
			require.True(t, ok)
			captured, ok := logged.([]byte)
			require.True(t, ok)
			_, summary, ok := strings.Cut(string(captured), "=== DEVIN UPSTREAM RESPONSE SUMMARY ===")
			require.True(t, ok)
			assert.Equal(t, "```json\r\n\"A雪B\"\r\n```", ojson.Get(summary, "content").String())
		})
	}
}
