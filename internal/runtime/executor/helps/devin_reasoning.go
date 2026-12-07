package helps

import (
	"bytes"
	"net/http"
	"strings"

	"github.com/MoeForge/moego/ojson"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/registry"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/thinking"
	sdktranslator "github.com/router-for-me/CLIProxyAPI/v8/sdk/translator"
)

// DevinReasoningError stops routing when an explicit effort cannot be honored.
type DevinReasoningError struct{ Message string }

func (e DevinReasoningError) Error() string     { return e.Message }
func (DevinReasoningError) StatusCode() int     { return http.StatusBadRequest }
func (DevinReasoningError) IsRequestStop() bool { return true }

// ExplicitDevinGPTEffort rejects contradictory client instructions rather than choosing a different level.
func ExplicitDevinGPTEffort(model string, request []byte, format sdktranslator.Format) (string, error) {
	parsed := thinking.ParseSuffix(model)
	base := parsed.ModelName
	suffix := ""
	if parsed.HasSuffix {
		suffix = parsed.RawSuffix
	} else if before, after, ok := strings.Cut(base, ":"); ok {
		base, suffix = before, after
	}
	_, nativeEffort, gpt := DevinGPTModel(base)
	if !gpt {
		return "", nil
	}
	candidates := []string{nativeEffort, suffix}
	root := ojson.ParseBytes(request)
	disabled := root.Get("reasoning.enabled").Type == ojson.False
	if disabled {
		candidates = append(candidates, "none")
	}
	paths := []string{"reasoning.effort", "reasoning_effort"}
	if format == sdktranslator.FormatInteractions || format == "" {
		paths = append(paths, "generation_config.thinking_level", "generationConfig.thinkingLevel", "generationConfig.thinking_level")
	}
	if format == sdktranslator.FormatClaude {
		if strings.EqualFold(strings.TrimSpace(root.Get("thinking.type").String()), "disabled") {
			candidates = append(candidates, "none")
		} else if directive := thinking.ClaudeEffortDirective(request); directive != "" {
			// Directive clients keep the top-level effort fixed only for prompt caching.
			candidates = append(candidates, directive)
		} else {
			paths = append(paths, "output_config.effort")
		}
	}
	for _, path := range paths {
		value := root.Get(path)
		if !value.Exists() || value.Type == ojson.Null {
			continue
		}
		if value.Type != ojson.String || strings.TrimSpace(value.String()) == "" {
			return "", DevinReasoningError{Message: "reasoning.effort must be a supported non-empty level"}
		}
		candidates = append(candidates, value.String())
	}
	explicit := ""
	for _, candidate := range candidates {
		value := strings.ToLower(strings.TrimSpace(candidate))
		if value == "" || value == "auto" || value == "adaptive" || value == "fast" {
			continue
		}
		if budget, ok := thinking.ParseNumericSuffix(value); ok {
			if budget == 0 {
				value = "none"
			} else {
				value, _ = thinking.ConvertBudgetToLevel(budget)
			}
		}
		value = strings.TrimSuffix(value, "-fast")
		value = normalizeDevinThinkingLevel(value)
		if value == "" {
			return "", DevinReasoningError{Message: "reasoning.effort is not a supported level"}
		}
		if explicit != "" && explicit != value {
			return "", DevinReasoningError{Message: "Conflicting explicit reasoning efforts"}
		}
		explicit = value
	}
	return explicit, nil
}

// ValidateDevinGPTEffort checks the resolved variant without clamping or selecting a default.
func ValidateDevinGPTEffort(uid, explicit string) error {
	base, effort, gpt := DevinGPTModel(uid)
	if !gpt || effort != explicit {
		return DevinReasoningError{Message: "The selected model cannot honor the explicit reasoning effort"}
	}
	info := registry.LookupDevinModel(base)
	if info != nil && info.Thinking != nil {
		for _, level := range info.Thinking.Levels {
			if level == explicit {
				return nil
			}
		}
	}
	return DevinReasoningError{Message: "The selected model does not support the explicit reasoning effort"}
}

// FinalizeDevinUsage preserves provider-observed metadata after public protocol translation.
func FinalizeDevinUsage(payload []byte, format sdktranslator.Format, usage *DevinUsage, family string) []byte {
	if usage == nil || (format != sdktranslator.FormatOpenAI && format != sdktranslator.FormatOpenAIResponse) {
		return payload
	}
	trimmed := bytes.TrimSpace(payload)
	if len(trimmed) == 0 {
		return payload
	}
	if trimmed[0] == '{' {
		doc := ojson.NewDoc(trimmed)
		if !finalizeDevinUsageDoc(doc, format, usage, family) {
			return payload
		}
		return doc.Bytes()
	}
	lines := bytes.Split(payload, []byte("\n"))
	changed := false
	for i, line := range lines {
		trimmedLine := bytes.TrimLeft(line, " \t")
		if !bytes.HasPrefix(trimmedLine, []byte("data:")) {
			continue
		}
		offset := len(line) - len(trimmedLine) + len("data:")
		data := bytes.TrimSpace(line[offset:])
		if len(data) == 0 || data[0] != '{' {
			continue
		}
		doc := ojson.NewDoc(data)
		if finalizeDevinUsageDoc(doc, format, usage, family) {
			lines[i] = append(bytes.Clone(line[:offset]), append([]byte(" "), doc.Bytes()...)...)
			changed = true
		}
	}
	if changed {
		return bytes.Join(lines, []byte("\n"))
	}
	return payload
}

func finalizeDevinUsageDoc(doc *ojson.Doc, format sdktranslator.Format, usage *DevinUsage, family string) bool {
	if doc.Get("object").String() == "response.compaction" || doc.Get("response.object").String() == "response.compaction" {
		return false
	}
	prefix := ""
	if doc.Get("response").IsObject() {
		prefix = "response."
	}
	path := prefix + "usage"
	if !doc.Get(path).IsObject() {
		return false
	}
	inputDetails := "input_tokens_details"
	if format == sdktranslator.FormatOpenAI {
		inputDetails = "prompt_tokens_details"
	}
	changed := false
	if usage.CacheWriteTokensReported || usage.CacheWriteTokens > 0 {
		changed = doc.Set(path+"."+inputDetails+".cache_write_tokens", usage.CacheWriteTokens) == nil
	}
	if format == sdktranslator.FormatOpenAIResponse && family != "" {
		reportedFamily, effort, matches := DevinGPTModel(usage.ModelName)
		if usage.ModelName != "" && (!matches || reportedFamily != family) {
			return changed
		}
		if effort != "" {
			changed = doc.Set(prefix+"reasoning.effort", effort) == nil || changed
		}
		if usage.ReasoningTokens != nil && *usage.ReasoningTokens >= 0 && *usage.ReasoningTokens <= usage.CompletionTokens {
			changed = doc.Set(path+".output_tokens_details.reasoning_tokens", *usage.ReasoningTokens) == nil || changed
		}
	}
	return changed
}
