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
	cliproxyauth "github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/auth"
	cliproxyexecutor "github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/executor"
	sdktranslator "github.com/router-for-me/CLIProxyAPI/v8/sdk/translator"
	"google.golang.org/protobuf/encoding/protowire"
)

func TestDevinResponsesReportsSelectedEffortAndObservedReasoningUsage(t *testing.T) {
	for _, tc := range []struct {
		name       string
		count      float32
		hasMetric  bool
		wantCount  string
		model      string
		wantEffort string
	}{
		{name: "unknown", model: "devin/gpt-6-2-astra", wantEffort: "low"},
		{name: "reported count", count: 35, hasMetric: true, wantCount: "35", model: "devin/gpt-6-2-astra(xhigh)", wantEffort: "xhigh"},
		{name: "reported zero", hasMetric: true, wantCount: "0", model: "devin/gpt-6-2-astra-high-fast", wantEffort: "high"},
		{name: "invalid count", count: -1, hasMetric: true, model: "devin/gpt-6-2-astra", wantEffort: "low"},
		{name: "non-GPT variant", model: "devin/swe-2-high"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			// Start with complete totals in field 7. A later named metric must
			// still be read, and must leave the reported aggregate unchanged.
			var frames bytes.Buffer
			frames.Write(devinContentTestFrame(3, "42"))
			frames.Write(buildIssue7442DevinUsageFrame(12, 120, 4, 0))
			if tc.hasMetric {
				dimension := protowire.AppendFixed32(protowire.AppendTag(nil, 2, protowire.Fixed32Type), math.Float32bits(tc.count))
				metric := protowire.AppendBytes(protowire.AppendTag(nil, 4, protowire.BytesType), dimension)
				metric = protowire.AppendString(protowire.AppendTag(metric, 5, protowire.BytesType), "reasoning_tokens")
				group := protowire.AppendString(protowire.AppendTag(nil, 1, protowire.BytesType), "Token Usage")
				group = protowire.AppendBytes(protowire.AppendTag(group, 2, protowire.BytesType), metric)
				frame := protowire.AppendBytes(protowire.AppendTag(nil, 28, protowire.BytesType), group)
				frames.Write(helps.WrapConnectEnvelope(frame))
			}
			frames.Write(helps.WrapConnectEnvelopeWithFlag(helps.ConnectFlagEndStream, []byte(`{}`)))

			transport := roundTripperFunc(func(*http.Request) (*http.Response, error) {
				return &http.Response{
					StatusCode: http.StatusOK,
					Header:     http.Header{"Content-Type": {"application/connect+proto"}},
					Body:       io.NopCloser(bytes.NewReader(frames.Bytes())),
				}, nil
			})
			ctx := context.WithValue(t.Context(), "cliproxy.roundtripper", transport)
			exec := NewDevinExecutor(&config.Config{})
			auth := &cliproxyauth.Auth{ID: "devin-reasoning-test", Provider: "devin", Attributes: map[string]string{"api_key": "test-key"}}
			body := []byte(`{"input":"What is six times seven?","reasoning":{"effort":"low"}}`)
			req := cliproxyexecutor.Request{Model: tc.model, Payload: body}
			opts := cliproxyexecutor.Options{SourceFormat: sdktranslator.FormatOpenAIResponse, OriginalRequest: body}
			wantCount := tc.wantCount
			if tc.wantEffort == "" {
				wantCount = "0"
			}
			check := func(t *testing.T, response ojson.Result) {
				t.Helper()
				if got := response.Get("reasoning.effort").String(); got != tc.wantEffort {
					t.Errorf("reasoning.effort = %q, want %q", got, tc.wantEffort)
				}
				if got := response.Get("usage.output_tokens_details.reasoning_tokens").Raw; got != wantCount {
					t.Errorf("reasoning token count = %q, want %q", got, wantCount)
				}
				if got := response.Get("usage.output_tokens").Int(); got != 120 {
					t.Errorf("output token total = %d, want 120", got)
				}
			}

			t.Run("non-streaming", func(t *testing.T) {
				response, err := exec.Execute(ctx, auth, req, opts)
				if err != nil {
					t.Fatal(err)
				}
				check(t, ojson.ParseBytes(response.Payload))
			})
			t.Run("streaming", func(t *testing.T) {
				streamOpts := opts
				streamOpts.Stream = true
				result, err := exec.ExecuteStream(ctx, auth, req, streamOpts)
				if err != nil {
					t.Fatal(err)
				}
				var completed ojson.Result
				for chunk := range result.Chunks {
					if chunk.Err != nil {
						t.Fatal(chunk.Err)
					}
					for _, line := range strings.Split(string(chunk.Payload), "\n") {
						if data, ok := strings.CutPrefix(line, "data:"); ok {
							event := ojson.Parse(strings.TrimSpace(data))
							if event.Get("type").String() == "response.completed" {
								completed = event.Get("response")
							}
						}
					}
				}
				if !completed.Exists() {
					t.Fatal("response.completed missing")
				}
				check(t, completed)
			})
		})
	}
}
