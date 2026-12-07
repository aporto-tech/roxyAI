package helps

import (
	"fmt"
	"math"
	"strings"

	"github.com/MoeForge/moego/ojson"
	sdktranslator "github.com/router-for-me/CLIProxyAPI/v8/sdk/translator"
)

// DevinSampling holds explicit sampling values; nil preserves the native defaults.
type DevinSampling struct {
	TopP *float64
	TopK *uint64
}

// ApplyDevinRequestConfig bridges client fields that Interactions translation omits.
// It runs only for Devin, before the final user payload rules.
func ApplyDevinRequestConfig(doc *ojson.Doc, request []byte, format sdktranslator.Format) (DevinSampling, bool, error) {
	var sampling DevinSampling
	root := ojson.ParseBytes(request)
	genPath := "generation_config"
	if !doc.Get(genPath).Exists() && doc.Get("generationConfig").Exists() {
		genPath = "generationConfig"
	}
	for _, field := range []string{"top_p", "top_k"} {
		value := doc.Get(genPath + "." + field)
		if !value.Exists() {
			alias := "topP"
			if field == "top_k" {
				alias = "topK"
			}
			value = doc.Get(genPath + "." + alias)
		}
		if format == sdktranslator.FormatOpenAI || format == sdktranslator.FormatOpenAIResponse || format == sdktranslator.FormatClaude {
			if original := root.Get(field); original.Exists() {
				value = original
			}
		}
		if !value.Exists() || value.Type == ojson.Null {
			continue
		}
		number := value.Float()
		if value.Type != ojson.Number || math.IsNaN(number) || math.IsInf(number, 0) || number < 0 {
			return sampling, false, fmt.Errorf("%s must be a non-negative number", field)
		}
		if field == "top_p" {
			if number > 1 {
				return sampling, false, fmt.Errorf("top_p must be between 0 and 1")
			}
			sampling.TopP = &number
		} else {
			if number != math.Trunc(number) || number > math.MaxInt32 {
				return sampling, false, fmt.Errorf("top_k must be a whole number between 0 and %d", math.MaxInt32)
			}
			count := uint64(number)
			sampling.TopK = &count
		}
		_ = doc.SetRaw(genPath+"."+field, value.Raw)
	}
	if format != sdktranslator.FormatOpenAI && format != sdktranslator.FormatOpenAIResponse {
		return sampling, false, nil
	}
	if effort := root.Get("reasoning.effort"); effort.Type == ojson.String && strings.TrimSpace(effort.String()) != "" {
		_ = doc.Set(genPath+".thinking_level", strings.ToLower(strings.TrimSpace(effort.String())))
	}
	disabled := root.Get("reasoning.enabled").Type == ojson.False
	if disabled {
		_ = doc.Set(genPath+".thinking_level", "none")
	}
	return sampling, disabled, nil
}

// DevinReasoningExcluded controls presentation without changing model selection.
func DevinReasoningExcluded(request []byte) bool {
	root := ojson.ParseBytes(request)
	return root.Get("reasoning.exclude").Type == ojson.True || root.Get("include_reasoning").Type == ojson.False
}

// ExcludeDevinReasoningDoc removes client-visible thought items and standalone signatures.
// A true result suppresses the whole stream event; ordinary tool events remain intact.
func ExcludeDevinReasoningDoc(doc *ojson.Doc, hiddenSteps map[int64]bool) bool {
	steps := doc.Get("steps").Array()
	for index := len(steps) - 1; index >= 0; index-- {
		if steps[index].Get("type").String() == "thought" {
			_ = doc.Delete(fmt.Sprintf("steps.%d", index))
		}
	}
	event := doc.Get("event_type").String()
	index := doc.Get("index").Int()
	if event == "step.start" && doc.Get("step.type").String() == "thought" {
		if hiddenSteps != nil {
			hiddenSteps[index] = true
		}
		return true
	}
	if kind := doc.Get("delta.type").String(); kind == "thought_summary" || kind == "thought_signature" {
		return true
	}
	return (event == "step.delta" || event == "step.stop") && hiddenSteps[index]
}
