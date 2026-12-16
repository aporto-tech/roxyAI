package openai_test

import (
	"bytes"
	"context"
	"fmt"
	"testing"

	"github.com/MoeForge/moego/ojson"
	chat "github.com/router-for-me/CLIProxyAPI/v8/internal/translator/antigravity/openai/chat-completions"
	resp "github.com/router-for-me/CLIProxyAPI/v8/internal/translator/antigravity/openai/responses"
)

const imageFrame = `{"response":{"responseId":"test","modelVersion":"gemini-3.1-flash-image","candidates":[{"index":0,"content":{"role":"model","parts":[{"inlineData":{"mimeType":"image/png","data":"QUJD"}}]},"finishReason":"STOP"}],"usageMetadata":{"promptTokenCount":360,"cachedContentTokenCount":13,"candidatesTokenCount":1120,"thoughtsTokenCount":406,"totalTokenCount":1886%s}}}`
const breakdown = `,"promptTokensDetails":[{"modality":"IMAGE","tokenCount":20},{"modality":"TEXT","tokenCount":340}],"candidatesTokensDetails":[{"modality":"IMAGE","tokenCount":1120}]`

func TestAntigravityImageUsage(t *testing.T) {
	ctx := context.Background()
	for _, tc := range []struct {
		name, extra   string
		input, output int64
	}{
		{"both", breakdown, 20, 1120},
		{"absent", "", 0, 0},
		{"text only", `,"candidatesTokensDetails":[{"modality":"TEXT","tokenCount":1120}]`, 0, 0},
		{"split", `,"candidates_tokens_details":[{"modality":"IMAGE","token_count":215},{"modality":"image","tokenCount":210}]`, 0, 425},
		{"over candidates", `,"candidatesTokensDetails":[{"modality":"IMAGE","tokenCount":1250}]`, 0, 0},
		{"invalid", `,"candidatesTokensDetails":[{"modality":"IMAGE","tokenCount":1120.5}],"promptTokensDetails":[{"modality":"IMAGE","tokenCount":-1}]`, 0, 0},
		{"overflow", `,"candidatesTokensDetails":[{"modality":"IMAGE","tokenCount":9223372036854775807},{"modality":"IMAGE","tokenCount":4}]`, 0, 0},
	} {
		t.Run(tc.name, func(t *testing.T) {
			data := []byte(fmt.Sprintf(imageFrame, tc.extra))
			req := []byte(`{"model":"gemini-3.1-flash-image","input":"test"}`)
			check := func(label string, u ojson.Result, responses bool) {
				t.Helper()
				in, out := "prompt_tokens", "completion_tokens"
				if responses {
					in, out = "input_tokens", "output_tokens"
				}
				if u.Get(in).Int() != 360 || u.Get(out).Int() != 1526 || u.Get("total_tokens").Int() != 1886 || u.Get(out+"_details.reasoning_tokens").Int() != 406 || u.Get(in+"_details.cached_tokens").Int() != 13 {
					t.Errorf("%s changed totals: %s", label, u.Raw)
				}
				for k, n := range map[string]int64{in: tc.input, out: tc.output} {
					got := u.Get(k + "_details.image_tokens")
					if got.Int() != n || got.Exists() != (n != 0) {
						t.Errorf("%s: %s image_tokens want %d, usage=%s", label, k, n, u.Raw)
					}
				}
			}
			c := chat.ConvertAntigravityResponseToOpenAINonStream(ctx, "flash", req, req, data, nil)
			if ojson.GetBytesNoCopy(c, "choices.0.message.images.0.image_url.url").String() != "data:image/png;base64,QUJD" {
				t.Fatal("lost image")
			}
			check("chat", ojson.GetBytesNoCopy(c, "usage"), false)
			check("responses", ojson.GetBytesNoCopy(resp.ConvertAntigravityResponseToOpenAIResponsesNonStream(ctx, "flash", req, req, data, nil), "usage"), true)
			for _, r := range []bool{false, true} {
				var state any
				emit := chat.ConvertAntigravityResponseToOpenAI
				if r {
					emit = resp.ConvertAntigravityResponseToOpenAIResponses
				}
				var seen int
				for _, chunk := range emit(ctx, "flash", req, req, data, &state) {
					u := ojson.GetBytesNoCopy(chunk, "usage")
					if r {
						_, raw, _ := bytes.Cut(chunk, []byte("data: "))
						u = ojson.GetBytesNoCopy(raw, "response.usage")
					}
					if u.Exists() {
						seen++
						check("stream", u, r)
					}
				}
				if seen != 1 {
					t.Errorf("responses=%t, usage count %d", r, seen)
				}
			}
		})
	}
}

func TestCumulativeImageUsage(t *testing.T) {
	ctx := context.Background()
	req := []byte(`{"model":"another-model","input":"test"}`)
	pending := []byte(`{"response":{"candidates":[{"index":0,"content":{"parts":[{"text":"test"}]}}],"cpaUsageMetadata":{"promptTokenCount":90,"candidatesTokenCount":80,"totalTokenCount":170,"promptTokensDetails":[{"modality":"IMAGE","tokenCount":12}],"candidatesTokensDetails":[{"modality":"IMAGE","tokenCount":37}]}}}`)
	final := []byte(`{"response":{"candidates":[{"index":0,"finishReason":"MAX_TOKENS"}],"usageMetadata":{"promptTokenCount":90,"candidatesTokenCount":80,"totalTokenCount":170}}}`)
	for _, r := range []bool{false, true} {
		var state any
		emit := chat.ConvertAntigravityResponseToOpenAI
		in, out := "prompt_tokens", "completion_tokens"
		if r {
			emit = resp.ConvertAntigravityResponseToOpenAIResponses
			in, out = "input_tokens", "output_tokens"
		}
		var seen int
		for _, part := range [][]byte{pending, pending, final, []byte("[DONE]")} {
			for _, chunk := range emit(ctx, "another-model", req, req, part, &state) {
				u := ojson.GetBytesNoCopy(chunk, "usage")
				if r {
					_, raw, _ := bytes.Cut(chunk, []byte("data: "))
					u = ojson.GetBytesNoCopy(raw, "response.usage")
					if u.Exists() && (!bytes.HasPrefix(chunk, []byte("event: response.incomplete\n")) || !bytes.HasSuffix(chunk, []byte("\n\n"))) {
						t.Fatal("incorrect terminal event")
					}
				}
				if !u.Exists() {
					continue
				}
				seen++
				if u.Get(in+"_details.image_tokens").Int() != 12 || u.Get(out+"_details.image_tokens").Int() != 37 {
					t.Errorf("responses=%t, usage=%s", r, u.Raw)
				}
			}
		}
		if seen != 1 {
			t.Errorf("responses=%t, usage events=%d", r, seen)
		}
	}
}
