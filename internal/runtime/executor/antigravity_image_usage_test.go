package executor

import (
	"context"
	"fmt"
	"testing"

	"github.com/MoeForge/moego/ojson"
	ag "github.com/router-for-me/CLIProxyAPI/v8/internal/translator/antigravity/openai/chat-completions"
)

func TestImageBreakdownInAggregate(t *testing.T) {
	for _, test := range []struct {
		tail     string
		expected int64
	}{
		{"", 1120},
		{`,"candidatesTokensDetails":[{"modality":"IMAGE","tokenCount":1117}]`, 1117},
		{`,"candidatesTokensDetails":[]`, 0},
	} {
		first := []byte(`{"response":{"candidates":[{"index":0,"content":{"role":"model","parts":[{"inlineData":{"mimeType":"image/png","data":"QUJD"}}]}}],"usageMetadata":{"promptTokenCount":360,"candidatesTokenCount":1120,"promptTokensDetails":[{"modality":"IMAGE","tokenCount":20}],"candidatesTokensDetails":[{"modality":"IMAGE","tokenCount":1120}]}}}`)
		last := []byte(fmt.Sprintf(`{"response":{"candidates":[{"index":0,"finishReason":"STOP"}],"usageMetadata":{"promptTokenCount":360,"candidatesTokenCount":1120,"thoughtsTokenCount":406,"totalTokenCount":1886%s}}}`, test.tail))
		joined := (&AntigravityExecutor{}).convertStreamChunksToNonStream([][]byte{first, last})
		out := ag.ConvertAntigravityResponseToOpenAINonStream(context.Background(), "gemini-3.1-flash-image", nil, nil, joined, nil)
		usage := ojson.GetBytesNoCopy(out, "usage")
		if usage.Get("prompt_tokens_details.image_tokens").Int() != 20 || usage.Get("completion_tokens_details.image_tokens").Int() != test.expected || usage.Get("completion_tokens").Int() != 1526 || ojson.GetBytesNoCopy(out, "choices.0.message.images.0.image_url.url").String() != "data:image/png;base64,QUJD" {
			t.Errorf("want %d, got %s", test.expected, usage.Raw)
		}
	}
}
