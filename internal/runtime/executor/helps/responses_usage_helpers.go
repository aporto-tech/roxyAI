package helps

import (
	"bytes"

	"github.com/MoeForge/moego/ojson"
)

// EnsureResponsesUsageDetails ensures that Responses usage objects contain output_tokens_details
// (defaulting reasoning_tokens to 0) and input_tokens_details (defaulting cached_tokens to 0).
// It supports plain JSON payloads, single-line SSE data: lines, and multi-line SSE frames (e.g. event: ...\ndata: ...).
func EnsureResponsesUsageDetails(payload []byte) []byte {
	return ensureResponsesUsageDetails(payload, "")
}

// FinalizeDevinResponsesUsage adds the selected GPT effort to responses with usage.
// For those variants a missing reasoning token count stays unknown.
func FinalizeDevinResponsesUsage(payload []byte, selectedEffort string) []byte {
	return ensureResponsesUsageDetails(payload, selectedEffort)
}

func ensureResponsesUsageDetails(payload []byte, selectedEffort string) []byte {
	if len(payload) == 0 {
		return payload
	}

	trimmed := bytes.TrimSpace(payload)
	if len(trimmed) == 0 {
		return payload
	}

	// 1. JSON-first: If trimmed payload starts with '{', process as a plain JSON object.
	if trimmed[0] == '{' {
		if ojson.GetBytesNoCopy(trimmed, "object").String() == "response.compaction" {
			return payload
		}
		doc := ojson.NewDoc(trimmed)
		if !ensureResponsesUsageDetailsDoc(doc, selectedEffort) {
			return payload
		}
		return doc.Bytes()
	}

	// 2. SSE frames: Scan lines for data: prefixed lines and patch their JSON payloads.
	if bytes.Contains(payload, []byte("data:")) {
		lines := bytes.Split(payload, []byte("\n"))
		modified := false
		for i, line := range lines {
			trimmedLine := bytes.TrimSpace(line)
			if !bytes.HasPrefix(trimmedLine, []byte("data:")) {
				continue
			}
			prefixLen := len("data:")
			if bytes.HasPrefix(line, []byte("data: ")) {
				prefixLen = len("data: ")
			} else if bytes.HasPrefix(line, []byte("data:")) {
				prefixLen = len("data:")
			}
			dataPayload := bytes.TrimSpace(line[prefixLen:])
			if len(dataPayload) == 0 || dataPayload[0] != '{' {
				continue
			}
			if ojson.GetBytesNoCopy(dataPayload, "object").String() == "response.compaction" {
				continue
			}
			doc := ojson.NewDoc(dataPayload)
			if ensureResponsesUsageDetailsDoc(doc, selectedEffort) {
				newPrefix := bytes.Clone(line[:prefixLen])
				lines[i] = append(newPrefix, doc.Bytes()...)
				modified = true
			}
		}
		if modified {
			return bytes.Join(lines, []byte("\n"))
		}
		return payload
	}

	return payload
}

// EnsureResponsesUsageDetailsDoc ensures that Responses usage objects in doc contain
// output_tokens_details and input_tokens_details in place.
func EnsureResponsesUsageDetailsDoc(doc *ojson.Doc) bool {
	return ensureResponsesUsageDetailsDoc(doc, "")
}

func ensureResponsesUsageDetailsDoc(doc *ojson.Doc, selectedEffort string) bool {
	if doc == nil || doc.Len() == 0 {
		return false
	}
	if doc.Get("object").String() == "response.compaction" {
		return false
	}
	changed1 := ensureUsageDetailsAtDoc(doc, "response.", selectedEffort)
	changed2 := ensureUsageDetailsAtDoc(doc, "", selectedEffort)
	return changed1 || changed2
}

func ensureUsageDetailsAtDoc(doc *ojson.Doc, responsePrefix, selectedEffort string) bool {
	path := responsePrefix + "usage"
	usageNode := doc.Get(path)
	if !usageNode.Exists() || !usageNode.IsObject() {
		return false
	}

	changed := false
	if selectedEffort == "" {
		outputDetails := usageNode.Get("output_tokens_details")
		reasoning := outputDetails.Get("reasoning_tokens")
		switch {
		case outputDetails.Exists() && !outputDetails.IsObject():
			changed = doc.SetRaw(path+".output_tokens_details", `{"reasoning_tokens":0}`) == nil
		case !reasoning.Exists() || reasoning.Type == ojson.Null:
			changed = doc.Set(path+".output_tokens_details.reasoning_tokens", 0) == nil
		}
	}

	inputDetails := usageNode.Get("input_tokens_details")
	if !inputDetails.Exists() {
		if errSet := doc.Set(path+".input_tokens_details.cached_tokens", 0); errSet == nil {
			changed = true
		}
	} else if inputDetails.Type == ojson.Null || !inputDetails.IsObject() {
		if errSet := doc.SetRaw(path+".input_tokens_details", `{"cached_tokens":0}`); errSet == nil {
			changed = true
		}
	} else {
		cached := inputDetails.Get("cached_tokens")
		if !cached.Exists() || cached.Type == ojson.Null {
			if errSet := doc.Set(path+".input_tokens_details.cached_tokens", 0); errSet == nil {
				changed = true
			}
		}
	}

	if selectedEffort != "" && doc.Get(responsePrefix+"reasoning.effort").String() != selectedEffort {
		changed = doc.Set(responsePrefix+"reasoning.effort", selectedEffort) == nil || changed
	}
	return changed
}
