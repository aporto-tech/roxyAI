package executor

import (
	"bytes"
	"context"
	"fmt"
	"io"
	"math"
	"net/http"
	"strings"
	"testing"

	"github.com/MoeForge/moego/ojson"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/config"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/runtime/executor/helps"
	cliproxyauth "github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/auth"
	cliproxyexecutor "github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/executor"
	coreusage "github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/usage"
	sdktranslator "github.com/router-for-me/CLIProxyAPI/v8/sdk/translator"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"google.golang.org/protobuf/encoding/protowire"
)

func devinParityRequest(format sdktranslator.Format, fields string) []byte {
	input := `"messages":[{"role":"user","content":"answer"}]`
	if format == sdktranslator.FormatOpenAIResponse {
		input = `"input":"answer"`
	} else if format == sdktranslator.FormatInteractions {
		input = `"input":[{"type":"user_input","content":[{"type":"text","text":"answer"}]}]`
	}
	if fields != "" {
		input += "," + fields
	}
	return []byte("{" + input + "}")
}

func devinParityTurn(cacheWrite *uint64, tool bool) []byte {
	frame := appendDevinFieldBytes(nil, 3, []byte("answer"))
	if tool {
		call := appendDevinFieldBytes(nil, 1, []byte("toolu_original"))
		call = appendDevinFieldBytes(call, 2, []byte("weather"))
		call = appendDevinFieldBytes(call, 3, []byte(`{"city":"Paris"}`))
		frame = appendDevinFieldBytes(frame, 6, call)
	}
	usage := appendVarintField(nil, 2, 11)
	usage = appendVarintField(usage, 3, 7)
	usage = appendVarintField(usage, 5, 5)
	if cacheWrite != nil {
		usage = appendVarintField(usage, 4, *cacheWrite)
	}
	frame = appendDevinFieldBytes(frame, 7, usage)
	wire := helps.WrapConnectEnvelope(frame)
	// Repeated usage is a final snapshot, not another billable request.
	wire = append(wire, helps.WrapConnectEnvelope(appendDevinFieldBytes(nil, 7, usage))...)
	return append(wire, helps.WrapConnectEnvelopeWithFlag(helps.ConnectFlagEndStream, []byte(`{}`))...)
}

func runDevinParityFixture(t *testing.T, model string, format sdktranslator.Format, streaming bool, payload, responseWire []byte, cfg *config.Config) ([]byte, []byte, error) {
	t.Helper()
	var requestWire []byte
	calls := 0
	rt := roundTripperFunc(func(request *http.Request) (*http.Response, error) {
		calls++
		var err error
		requestWire, err = io.ReadAll(request.Body)
		if err != nil {
			return nil, err
		}
		return &http.Response{StatusCode: http.StatusOK, Header: http.Header{}, Body: io.NopCloser(bytes.NewReader(responseWire))}, nil
	})
	ctx := context.WithValue(t.Context(), "cliproxy.roundtripper", rt)
	ctx = coreusage.WithRequestedModelAlias(ctx, t.Name())
	e := NewDevinExecutor(cfg)
	auth := &cliproxyauth.Auth{Provider: "devin", Attributes: map[string]string{"api_key": "offline-fixture"}}
	req := cliproxyexecutor.Request{Model: model, Payload: payload}
	opts := cliproxyexecutor.Options{SourceFormat: format, OriginalRequest: payload, Stream: streaming}
	var result []byte
	if streaming {
		stream, err := e.ExecuteStream(ctx, auth, req, opts)
		if err != nil {
			assert.Zero(t, calls)
			return nil, nil, err
		}
		for chunk := range stream.Chunks {
			if chunk.Err != nil {
				return result, requestWire, chunk.Err
			}
			result = append(result, chunk.Payload...)
			result = append(result, '\n')
		}
	} else {
		response, err := e.Execute(ctx, auth, req, opts)
		if err != nil {
			return response.Payload, requestWire, err
		}
		result = response.Payload
	}
	assert.Equal(t, 1, calls)
	return result, requestWire, nil
}

func devinParityProtoField(t *testing.T, data []byte, field protowire.Number) []byte {
	t.Helper()
	for len(data) > 0 {
		num, kind, tagLen := protowire.ConsumeTag(data)
		require.Greater(t, tagLen, 0)
		data = data[tagLen:]
		n := protowire.ConsumeFieldValue(num, kind, data)
		require.Greater(t, n, 0)
		if num == field {
			if kind == protowire.BytesType {
				value, consumed := protowire.ConsumeBytes(data)
				require.Greater(t, consumed, 0)
				return value
			}
			return data[:n]
		}
		data = data[n:]
	}
	return nil
}

func TestDevinParitySamplingWire(t *testing.T) {
	for _, format := range []sdktranslator.Format{sdktranslator.FormatOpenAI, sdktranslator.FormatOpenAIResponse, sdktranslator.FormatInteractions} {
		for _, streaming := range []bool{false, true} {
			for _, test := range []struct {
				name, fields string
				topP         float64
				topK         uint64
			}{
				{"defaults", "", float64(float32(0.95)), 40},
				{"explicit zero", `"top_p":0,"top_k":0`, 0, 0},
				{"explicit values", `"top_p":0.25,"top_k":17`, 0.25, 17},
			} {
				t.Run(fmt.Sprintf("%s/stream=%t/%s", format, streaming, test.name), func(t *testing.T) {
					fields := test.fields
					if format == sdktranslator.FormatInteractions && fields != "" {
						fields = `"generation_config":{` + fields + `}`
					}
					payload := devinParityRequest(format, fields)
					before := bytes.Clone(payload)
					_, framed, err := runDevinParityFixture(t, "devin/swe-2", format, streaming, payload, devinParityTurn(nil, false), &config.Config{})
					require.NoError(t, err)
					_, wire, err := helps.ReadConnectFrame(bytes.NewReader(framed))
					require.NoError(t, err)
					completion := devinParityProtoField(t, wire, 8)
					p, n := protowire.ConsumeFixed64(devinParityProtoField(t, completion, 8))
					require.Positive(t, n)
					k, n := protowire.ConsumeVarint(devinParityProtoField(t, completion, 7))
					require.Positive(t, n)
					assert.Equal(t, test.topP, math.Float64frombits(p))
					assert.Equal(t, test.topK, k)
					assert.Equal(t, before, payload)
				})
			}
		}
	}
}

func TestDevinParityEffortAndDisabledWire(t *testing.T) {
	for _, format := range []sdktranslator.Format{sdktranslator.FormatOpenAI, sdktranslator.FormatOpenAIResponse} {
		for _, streaming := range []bool{false, true} {
			for _, test := range []struct {
				name, model, fields, want string
				refused                   bool
			}{
				{"nested", "devin/swe-2", `"reasoning":{"effort":"medium"}`, "swe-2-medium", false},
				{"nested wins", "devin/swe-2", `"reasoning_effort":"max","reasoning":{"effort":"medium"}`, "swe-2-medium", false},
				{"suffix wins", "devin/swe-2(max)", `"reasoning":{"effort":"medium"}`, "swe-2-max", false},
				{"presentation only", "devin/swe-2", `"reasoning":{"exclude":true}`, "swe-2-high", false},
				{"disabled supported", "devin/gpt-5-5", `"reasoning":{"enabled":false}`, "gpt-5-5-none", false},
				{"disabled unsupported", "devin/swe-2", `"reasoning":{"enabled":false}`, "", true},
				{"disabled suffix conflict", "devin/gpt-5-5(high)", `"reasoning":{"enabled":false}`, "", true},
			} {
				t.Run(fmt.Sprintf("%s/stream=%t/%s", format, streaming, test.name), func(t *testing.T) {
					_, framed, err := runDevinParityFixture(t, test.model, format, streaming, devinParityRequest(format, test.fields), devinParityTurn(nil, false), &config.Config{})
					if test.refused {
						require.Error(t, err)
						assert.NotContains(t, strings.ToLower(err.Error()), "devin")
						assert.NotContains(t, err.Error(), "swe-2")
						assert.NotContains(t, err.Error(), "gpt-5-5")
						assert.Empty(t, framed, "unsupported disabling must fail before dispatch")
						return
					}
					require.NoError(t, err)
					_, wire, err := helps.ReadConnectFrame(bytes.NewReader(framed))
					require.NoError(t, err)
					assert.Equal(t, test.want, string(devinParityProtoField(t, wire, 21)))
				})
			}
		}
	}
}

func TestDevinParitySamplingValidationAndFinalRules(t *testing.T) {
	models := []config.PayloadModelRule{{Name: "*", Protocol: "devin"}}
	for _, format := range []sdktranslator.Format{sdktranslator.FormatOpenAI, sdktranslator.FormatOpenAIResponse} {
		for _, streaming := range []bool{false, true} {
			for _, fields := range []string{`"top_p":-1`, `"top_p":1.1`, `"top_p":"0"`, `"top_p":true`, `"top_k":-1`, `"top_k":1.5`, `"top_k":2147483648`, `"top_k":"0"`} {
				t.Run(fmt.Sprintf("%s/stream=%t/refuse/%s", format, streaming, fields), func(t *testing.T) {
					_, framed, err := runDevinParityFixture(t, "devin/swe-2", format, streaming, devinParityRequest(format, fields), devinParityTurn(nil, false), &config.Config{})
					require.Error(t, err)
					assert.NotContains(t, strings.ToLower(err.Error()), "devin")
					assert.NotContains(t, err.Error(), "swe-2")
					assert.Empty(t, framed)
				})
			}
			for _, test := range []struct {
				name, fields string
				config       config.PayloadConfig
				topP         float64
				topK         uint64
				filtered     bool
			}{
				{"default absent", "", config.PayloadConfig{Default: []config.PayloadRule{{Models: models, Params: map[string]any{"completion_config.top_p": 0.6, "completion_config.top_k": 9}}}}, 0.6, 9, false},
				{"default explicit zero", `"top_p":0,"top_k":0`, config.PayloadConfig{Default: []config.PayloadRule{{Models: models, Params: map[string]any{"completion_config.top_p": 0.6, "completion_config.top_k": 9}}}}, 0, 0, false},
				{"override", `"top_p":0,"top_k":0`, config.PayloadConfig{Override: []config.PayloadRule{{Models: models, Params: map[string]any{"completion_config.top_p": 0.2, "completion_config.top_k": 13}}}}, 0.2, 13, false},
				{"filter", `"top_p":0.2,"top_k":13`, config.PayloadConfig{Filter: []config.PayloadFilterRule{{Models: models, Params: []string{"completion_config.top_p", "completion_config.top_k"}}}}, 0, 0, true},
			} {
				t.Run(fmt.Sprintf("%s/stream=%t/%s", format, streaming, test.name), func(t *testing.T) {
					_, framed, err := runDevinParityFixture(t, "devin/swe-2", format, streaming, devinParityRequest(format, test.fields), devinParityTurn(nil, false), &config.Config{Payload: test.config})
					require.NoError(t, err)
					_, wire, err := helps.ReadConnectFrame(bytes.NewReader(framed))
					require.NoError(t, err)
					completion := devinParityProtoField(t, wire, 8)
					pWire, kWire := devinParityProtoField(t, completion, 8), devinParityProtoField(t, completion, 7)
					if test.filtered {
						assert.Nil(t, pWire)
						assert.Nil(t, kWire)
						return
					}
					p, n := protowire.ConsumeFixed64(pWire)
					require.Positive(t, n)
					k, n := protowire.ConsumeVarint(kWire)
					require.Positive(t, n)
					assert.Equal(t, test.topP, math.Float64frombits(p))
					assert.Equal(t, test.topK, k)
				})
			}
			cfg := &config.Config{Payload: config.PayloadConfig{Override: []config.PayloadRule{{Models: models, Params: map[string]any{"model": "gpt-5-5-high"}}}}}
			_, framed, err := runDevinParityFixture(t, "devin/gpt-5-5", format, streaming, devinParityRequest(format, `"reasoning":{"enabled":false}`), devinParityTurn(nil, false), cfg)
			require.Error(t, err)
			assert.NotContains(t, strings.ToLower(err.Error()), "devin")
			assert.NotContains(t, err.Error(), "gpt-5-5")
			assert.Empty(t, framed, "final payload rules may not silently re-enable reasoning")
		}
	}
}

func TestDevinParityObservedCacheWriteAndTools(t *testing.T) {
	zero, positive := uint64(0), uint64(3)
	for _, format := range []sdktranslator.Format{sdktranslator.FormatOpenAI, sdktranslator.FormatOpenAIResponse} {
		for _, streaming := range []bool{false, true} {
			for _, test := range []struct {
				name  string
				write *uint64
			}{
				{"missing", nil}, {"zero", &zero}, {"positive", &positive},
			} {
				t.Run(fmt.Sprintf("%s/stream=%t/%s", format, streaming, test.name), func(t *testing.T) {
					capture := &multiProviderUsageCapture{alias: t.Name(), records: make(chan coreusage.Record, 8)}
					coreusage.RegisterNamedPlugin(t.Name(), capture)
					t.Cleanup(func() { coreusage.RegisterNamedPlugin(t.Name(), multiProviderNoopUsagePlugin{}) })
					tools := `"tools":[{"type":"function","function":{"name":"weather","parameters":{"type":"object"}}}]`
					if streaming && format == sdktranslator.FormatOpenAI {
						tools += `,"stream_options":{"include_usage":true}`
					}
					if format == sdktranslator.FormatOpenAIResponse {
						tools = `"tools":[{"type":"function","name":"weather","parameters":{"type":"object"}}]`
					}
					result, _, err := runDevinParityFixture(t, "devin/swe-2", format, streaming, devinParityRequest(format, tools), devinParityTurn(test.write, true), &config.Config{})
					require.NoError(t, err)
					assert.Contains(t, string(result), "weather")
					assert.Contains(t, string(result), "Paris")
					var usage ojson.Result
					if !streaming {
						usage = ojson.GetBytesNoCopy(result, "usage")
					} else {
						for _, line := range bytes.Split(result, []byte("\n")) {
							if !bytes.HasPrefix(line, []byte("data:")) && !bytes.HasPrefix(line, []byte("{")) {
								continue
							}
							root := ojson.ParseBytes(bytes.TrimSpace(bytes.TrimPrefix(line, []byte("data:"))))
							if node := root.Get("usage"); node.Exists() {
								usage = node
							} else if node := root.Get("response.usage"); node.Exists() {
								usage = node
							}
						}
					}
					require.True(t, usage.Exists())
					inputPath, details := "prompt_tokens", "prompt_tokens_details"
					if format == sdktranslator.FormatOpenAIResponse {
						inputPath, details = "input_tokens", "input_tokens_details"
					}
					wantInput := int64(16)
					if test.write != nil {
						wantInput += int64(*test.write)
					}
					assert.Equal(t, wantInput, usage.Get(inputPath).Int())
					assert.Equal(t, wantInput+7, usage.Get("total_tokens").Int())
					assert.EqualValues(t, 5, usage.Get(details+".cached_tokens").Int())
					write := usage.Get(details + ".cache_write_tokens")
					assert.Equal(t, test.write != nil, write.Exists())
					if test.write != nil {
						assert.EqualValues(t, *test.write, write.Int())
					}
					assert.False(t, usage.Get(details+".cache_creation_tokens").Exists())
					assert.False(t, usage.Get("completion_tokens_details.reasoning_tokens").Exists())
					assert.False(t, usage.Get("output_tokens_details.reasoning_tokens").Exists())
					ctx := coreusage.WithRequestedModelAlias(t.Context(), t.Name())
					coreusage.PublishRecord(ctx, coreusage.Record{Alias: t.Name(), Model: "barrier"})
					count := 0
					for {
						record := capture.await(t)
						if record.Model == "barrier" {
							break
						}
						count++
						assert.Equal(t, wantInput, record.Detail.InputTokens)
						assert.Equal(t, wantInput+7, record.Detail.TotalTokens)
						assert.EqualValues(t, wantInput-16, record.Detail.CacheCreationTokens)
					}
					assert.Equal(t, 1, count)
					assert.False(t, strings.Contains(string(result), "ephemeral_"))
				})
			}
		}
	}
}

func TestDevinParityReasoningPresentation(t *testing.T) {
	for _, format := range []sdktranslator.Format{sdktranslator.FormatOpenAI, sdktranslator.FormatOpenAIResponse} {
		for _, streaming := range []bool{false, true} {
			for _, thoughtText := range []string{"private-thought-marker", ""} {
				for _, test := range []struct {
					name, fields string
					hidden       bool
				}{
					{"default", `"reasoning":{"effort":"medium"}`, false},
					{"exclude", `"reasoning":{"effort":"medium","exclude":true}`, true},
					{"include false", `"reasoning":{"effort":"medium"},"include_reasoning":false`, true},
					{"exclude false", `"reasoning":{"effort":"medium","exclude":false}`, false},
					{"include true", `"reasoning":{"effort":"medium"},"include_reasoning":true`, false},
					{"exclude wins include", `"reasoning":{"effort":"medium","exclude":true},"include_reasoning":true`, true},
				} {
					t.Run(fmt.Sprintf("%s/stream=%t/opaque=%t/%s", format, streaming, thoughtText == "", test.name), func(t *testing.T) {
						fields := test.fields + `,"tools":[{"type":"function","function":{"name":"weather","parameters":{"type":"object"}}}],"stream_options":{"include_usage":true}`
						if format == sdktranslator.FormatOpenAIResponse {
							fields = test.fields + `,"tools":[{"type":"function","name":"weather","parameters":{"type":"object"}}]`
						}
						payload := devinParityRequest(format, fields)
						before := bytes.Clone(payload)
						cache := uint64(3)
						thought := appendDevinFieldBytes(nil, 10, []byte("sealed.v1.private-signature-marker"))
						if thoughtText != "" {
							thought = appendDevinFieldBytes(thought, 9, []byte(thoughtText))
						}
						wire := append(helps.WrapConnectEnvelope(thought), devinParityTurn(&cache, true)...)
						result, framed, err := runDevinParityFixture(t, "devin/swe-2", format, streaming, payload, wire, &config.Config{})
						require.NoError(t, err)
						if test.hidden {
							for _, marker := range []string{"private-thought-marker", "private-signature-marker", `"type":"reasoning"`, "reasoning_content", "reasoning_details", "reasoning_summary", "encrypted_content"} {
								assert.NotContains(t, string(result), marker)
							}
						} else {
							if thoughtText != "" {
								assert.Contains(t, string(result), thoughtText)
							}
							if format == sdktranslator.FormatOpenAIResponse {
								assert.Contains(t, string(result), "sealed.v1.private-signature-marker")
							}
						}
						assert.Contains(t, string(result), "answer")
						assert.Contains(t, string(result), "weather")
						assert.Contains(t, string(result), "toolu_original")
						assert.Contains(t, string(result), "Paris")
						assert.Contains(t, string(result), `"cache_write_tokens":3`)
						_, request, err := helps.ReadConnectFrame(bytes.NewReader(framed))
						require.NoError(t, err)
						assert.Equal(t, "swe-2-medium", string(devinParityProtoField(t, request, 21)))
						assert.Equal(t, before, payload)
					})
				}
			}
		}
	}
}
