package helps

import (
	"testing"

	sdktranslator "github.com/router-for-me/CLIProxyAPI/v8/sdk/translator"
	"github.com/stretchr/testify/assert"
)

func TestDevinUsageFinalizationPreservesCompactions(t *testing.T) {
	n := int64(3)
	usage := &DevinUsage{ModelName: "gpt-6-2-astra-high", ReasoningTokens: &n, CompletionTokens: 10, CacheWriteTokensReported: true}
	for _, payload := range []string{
		`{"object":"response.compaction","usage":{"output_tokens":10}}`,
		"event: response.completed\ndata: {\"response\":{\"object\":\"response.compaction\",\"usage\":{\"output_tokens\":10}}}\n\n",
	} {
		assert.Equal(t, payload, string(FinalizeDevinUsage([]byte(payload), sdktranslator.FormatOpenAIResponse, usage, "gpt-6-2-astra")))
	}
}
