// Package openai carries Antigravity image accounting across OpenAI formats.
package openai

import (
	"math"
	"strconv"
	"strings"

	"github.com/MoeForge/moego/ojson"
)

// ImageUsage holds only the latest provider-reported counts, never the frames.
type ImageUsage struct {
	prompt, candidates int64
}

// Merge replaces each supplied breakdown. Usage snapshots are cumulative and
// the final frame may contain totals only.
func (u *ImageUsage) Merge(meta ojson.Result) {
	if !meta.Exists() {
		return
	}
	u.prompt = imageCount(meta, "promptTokensDetails", "prompt_tokens_details", u.prompt)
	u.candidates = imageCount(meta, "candidatesTokensDetails", "candidates_tokens_details", u.candidates)
}

func imageCount(meta ojson.Result, key, alias string, previous int64) int64 {
	details := meta.Get(key)
	if !details.Exists() {
		details = meta.Get(alias)
	}
	if !details.Exists() {
		return previous
	}
	if !details.IsArray() {
		return 0
	}
	var sum int64
	for _, part := range details.Array() {
		if !strings.EqualFold(strings.TrimSpace(part.Get("modality").String()), "IMAGE") {
			continue
		}
		value := part.Get("tokenCount")
		if !value.Exists() {
			value = part.Get("token_count")
		}
		count, err := strconv.ParseInt(value.Raw, 10, 64)
		if err != nil || count < 0 || count > math.MaxInt64-sum {
			return 0
		}
		sum += count
	}
	return sum
}

func (u ImageUsage) Present() bool { return u.prompt > 0 || u.candidates > 0 }

// Apply preserves the totals. Reasoning is already included in output tokens
// and cannot also be charged as generated pixels.
func (u ImageUsage) Apply(doc *ojson.Doc, base string, responses bool) {
	if !u.Present() {
		return
	}
	input, output := "prompt_tokens", "completion_tokens"
	if responses {
		input, output = "input_tokens", "output_tokens"
	}
	if u.prompt > 0 && u.prompt <= doc.Get(base+input).Int() {
		_ = doc.Set(base+input+"_details.image_tokens", u.prompt)
	}
	if u.candidates > 0 {
		total := doc.Get(base + output).Int()
		reasoning := doc.Get(base + output + "_details.reasoning_tokens").Int()
		if reasoning >= 0 && total >= reasoning && u.candidates <= total-reasoning {
			_ = doc.Set(base+output+"_details.image_tokens", u.candidates)
		}
	}
}

func (u ImageUsage) Attach(data []byte, base string, responses bool) []byte {
	if !u.Present() || len(data) == 0 {
		return data
	}
	doc := ojson.NewDoc(data)
	u.Apply(doc, base, responses)
	return doc.Bytes()
}
