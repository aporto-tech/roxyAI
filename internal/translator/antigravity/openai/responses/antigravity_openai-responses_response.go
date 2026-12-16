package responses

import (
	"bytes"
	"context"

	"github.com/MoeForge/moego/ojson"
	agusage "github.com/router-for-me/CLIProxyAPI/v8/internal/translator/antigravity/openai"
	translatorcommon "github.com/router-for-me/CLIProxyAPI/v8/internal/translator/common"
	. "github.com/router-for-me/CLIProxyAPI/v8/internal/translator/gemini/openai/responses"
)

// Preserve the Responses transport's error and EOF handling when an
// image-bearing stream needs extra accounting state.
type toolState interface {
	ToolInputError() error
	SetToolInputError(error)
	FinalizeToolInput() [][]byte
}
type antigravityResponsesState struct {
	toolState
	images agusage.ImageUsage
}

func mergeResponseImages(images *agusage.ImageUsage, raw []byte) {
	meta := ojson.GetBytesNoCopy(raw, "usageMetadata")
	if !meta.Exists() {
		meta = ojson.GetBytesNoCopy(raw, "cpaUsageMetadata")
	}
	images.Merge(meta)
}

func ConvertAntigravityResponseToOpenAIResponses(ctx context.Context, modelName string, originalRequestRawJSON, requestRawJSON, rawJSON []byte, param *any) [][]byte {
	responseResult := ojson.GetBytesNoCopy(rawJSON, "response")
	if responseResult.Exists() {
		rawJSON = []byte(responseResult.Raw)
	}
	var images agusage.ImageUsage
	if state, ok := (*param).(*antigravityResponsesState); ok {
		images = state.images
		*param = state.toolState
	}
	mergeResponseImages(&images, rawJSON)
	frames := ConvertGeminiResponseToOpenAIResponses(ctx, modelName, originalRequestRawJSON, requestRawJSON, rawJSON, param)
	if !images.Present() {
		return frames
	}
	if original, ok := (*param).(toolState); ok {
		*param = &antigravityResponsesState{toolState: original, images: images}
	}
	for i, frame := range frames {
		if !bytes.HasPrefix(frame, []byte("event: response.completed\n")) && !bytes.HasPrefix(frame, []byte("event: response.incomplete\n")) {
			continue
		}
		header, body, ok := bytes.Cut(frame, []byte("\ndata: "))
		if !ok {
			continue
		}
		payload := images.Attach(bytes.TrimSuffix(body, []byte("\n\n")), "response.usage.", true)
		frames[i] = translatorcommon.SSEEventData(string(bytes.TrimPrefix(header, []byte("event: "))), payload)
	}
	return frames
}

func ConvertAntigravityResponseToOpenAIResponsesNonStream(ctx context.Context, modelName string, originalRequestRawJSON, requestRawJSON, rawJSON []byte, param *any) []byte {
	responseResult := ojson.GetBytesNoCopy(rawJSON, "response")
	if responseResult.Exists() {
		rawJSON = []byte(responseResult.Raw)
	}

	requestResult := ojson.GetBytesNoCopy(originalRequestRawJSON, "request")
	if requestResult.Exists() {
		originalRequestRawJSON = []byte(requestResult.Raw)
	}

	requestResult = ojson.GetBytesNoCopy(requestRawJSON, "request")
	if requestResult.Exists() {
		requestRawJSON = []byte(requestResult.Raw)
	}

	var images agusage.ImageUsage
	mergeResponseImages(&images, rawJSON)
	converted := ConvertGeminiResponseToOpenAIResponsesNonStream(ctx, modelName, originalRequestRawJSON, requestRawJSON, rawJSON, param)
	return images.Attach(converted, "usage.", true)
}
