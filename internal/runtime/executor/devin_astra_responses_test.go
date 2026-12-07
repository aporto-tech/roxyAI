package executor

import (
	"bytes"
	"context"
	"io"
	"math"
	"net/http"
	"strings"
	"testing"

	"github.com/MoeForge/moego/ojson"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/config"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/runtime/executor/helps"
	_ "github.com/router-for-me/CLIProxyAPI/v8/internal/translator/openai/interactions/responses"
	cliproxyauth "github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/auth"
	cliproxyexecutor "github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/executor"
	sdktranslator "github.com/router-for-me/CLIProxyAPI/v8/sdk/translator"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"google.golang.org/protobuf/encoding/protowire"
)

func TestDevinAstraResponsesReportedReasoning(t *testing.T) {
	for _, tc := range []struct {
		name, model, reported, metric, effort string
		count                                 float32
		wantCount                             bool
		stop                                  uint64
	}{
		{"reported medium", "devin/gpt-6-2-astra", "gpt-6.2-astra-medium", "reasoning_tokens", "medium", 19, true, 2},
		{"explicit zero and truncated", "devin/gpt-6-2-astra", "gpt-6-2-astra-xhigh", "total_thought_tokens", "xhigh", 0, true, 3},
		{"absent counter", "devin/gpt-6-2-astra", "gpt-6.2-astra-high", "", "high", 0, false, 2},
		{"requested effort not evidence", "devin/gpt-6-2-astra", "", "", "", 0, false, 2},
		{"fractional counter", "devin/gpt-6-2-astra", "gpt-6-2-astra-max", "reasoning_tokens", "max", 1.5, false, 2},
		{"count exceeds output", "devin/gpt-6-2-astra", "gpt-6-2-astra-low", "reasoning_tokens", "low", 1000, false, 2},
		{"other GPT", "devin/gpt-6-2-sol", "gpt-6-2-sol-high", "reasoning_tokens", "high", 12, true, 2},
		{"older GPT", "devin/gpt-5-5", "MODEL_GPT_5_5_MEDIUM", "reasoning_tokens", "medium", 12, true, 2},
		{"provider fast variant", "devin/gpt-6-2-astra", "gpt-6-2-astra-high-fast", "reasoning_tokens", "high", 12, true, 2},
		{"negative counter", "devin/gpt-6-2-astra", "gpt-6-2-astra-high", "reasoning_tokens", "high", -1, false, 2},
		{"nan counter", "devin/gpt-6-2-astra", "gpt-6-2-astra-high", "reasoning_tokens", "high", float32(math.NaN()), false, 2},
		{"infinite counter", "devin/gpt-6-2-astra", "gpt-6-2-astra-high", "reasoning_tokens", "high", float32(math.Inf(1)), false, 2},
		{"non GPT", "devin/swe-2", "swe-2-high", "reasoning_tokens", "", 12, false, 2},
		{"reported other GPT family", "devin/gpt-6-2-astra", "gpt-6-sol-high", "reasoning_tokens", "", 12, false, 2},
		{"reported other provider", "devin/gpt-6-2-astra", "swe-2-high", "reasoning_tokens", "", 12, false, 2},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var usage []byte
			for _, x := range []struct {
				k protowire.Number
				v uint64
			}{{2, 12}, {3, 40}, {5, 4}} {
				usage = protowire.AppendVarint(protowire.AppendTag(usage, x.k, 0), x.v)
			}
			usage = protowire.AppendString(protowire.AppendTag(usage, 9, 2), tc.reported)
			body := helps.WrapConnectEnvelope(protowire.AppendBytes(protowire.AppendTag(nil, 7, 2), usage))
			if tc.metric != "" {
				value := protowire.AppendFixed32(protowire.AppendTag(nil, 2, 5), math.Float32bits(tc.count))
				metric := protowire.AppendBytes(protowire.AppendTag(nil, 4, 2), value)
				metric = protowire.AppendString(protowire.AppendTag(metric, 5, 2), tc.metric)
				group := protowire.AppendString(protowire.AppendTag(nil, 1, 2), "Token Usage")
				group = protowire.AppendBytes(protowire.AppendTag(group, 2, 2), metric)
				body = append(body, helps.WrapConnectEnvelope(protowire.AppendBytes(protowire.AppendTag(nil, 28, 2), group))...)
			}
			message := protowire.AppendString(protowire.AppendTag(nil, 3, 2), "ok")
			message = protowire.AppendVarint(protowire.AppendTag(message, 5, 0), tc.stop)
			body = append(body, helps.WrapConnectEnvelope(message)...)
			body = append(body, helps.WrapConnectEnvelopeWithFlag(helps.ConnectFlagEndStream, []byte("{}"))...)
			calls := 0
			mock := roundTripperFunc(func(request *http.Request) (*http.Response, error) {
				calls++
				framed, err := io.ReadAll(request.Body)
				require.NoError(t, err)
				_, wire, err := helps.ReadConnectFrame(bytes.NewReader(framed))
				require.NoError(t, err)
				assert.Equal(t, strings.TrimPrefix(tc.model, "devin/")+"-medium", string(devinParityProtoField(t, wire, 21)))
				return &http.Response{StatusCode: http.StatusOK, Header: http.Header{}, Body: io.NopCloser(bytes.NewReader(body))}, nil
			})
			ctx := context.WithValue(t.Context(), "cliproxy.roundtripper", mock)
			request := cliproxyexecutor.Request{Model: tc.model, Payload: []byte(`{"input":"hello","reasoning":{"effort":"medium"}}`)}
			opts := cliproxyexecutor.Options{OriginalRequest: request.Payload, SourceFormat: sdktranslator.FormatOpenAIResponse}
			credential := &cliproxyauth.Auth{Provider: "devin", Attributes: map[string]string{"api_key": "mock"}}
			ex := NewDevinExecutor(&config.Config{})
			check := func(t *testing.T, res ojson.Result) {
				t.Helper()
				eff := res.Get("reasoning.effort")
				if eff.Exists() != (tc.effort != "") || eff.String() != tc.effort {
					t.Errorf("effort = %s, want %q", eff.Raw, tc.effort)
				}
				n := res.Get("usage.output_tokens_details.reasoning_tokens")
				if n.Exists() != tc.wantCount || (tc.wantCount && n.Int() != int64(tc.count)) {
					t.Errorf("reasoning count = %s, expected present %v value %v", n.Raw, tc.wantCount, tc.count)
				}
				if res.Get("usage.output_tokens").Int() != 40 || res.Get("usage.total_tokens").Int() != 56 {
					t.Errorf("incorrect output or total usage: %s", res.Get("usage").Raw)
				}
			}
			t.Run("nonstream", func(t *testing.T) {
				r, e := ex.Execute(ctx, credential, request, opts)
				if e != nil {
					t.Fatal(e)
				}
				check(t, ojson.ParseBytes(r.Payload))
			})
			t.Run("stream", func(t *testing.T) {
				opts.Stream = true
				r, e := ex.ExecuteStream(ctx, credential, request, opts)
				if e != nil {
					t.Fatal(e)
				}
				var terminal int
				for chunk := range r.Chunks {
					if chunk.Err != nil {
						t.Fatal(chunk.Err)
					}
					for _, line := range bytes.Split(chunk.Payload, []byte("\n")) {
						p, ok := bytes.CutPrefix(line, []byte("data:"))
						if !ok {
							continue
						}
						ev := ojson.ParseBytes(p)
						typ := ev.Get("type").String()
						if typ == "response.completed" || typ == "response.incomplete" {
							terminal++
							check(t, ev.Get("response"))
						}
					}
				}
				if terminal != 1 {
					t.Errorf("expected one terminal, got %d", terminal)
				}
			})
			assert.Equal(t, 2, calls, "one call per stream/nonstream request, including provider effort mismatch")
		})
	}
}
