//go:build darwin

package executor

import (
	"bytes"
	"crypto/sha256"
	"encoding/hex"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/MoeForge/moego/ojson"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/config"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/logging"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/runtime/executor/helps"
	cliproxyauth "github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/auth"
	cliproxyexecutor "github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/executor"
	sdktranslator "github.com/router-for-me/CLIProxyAPI/v8/sdk/translator"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestDevinDeepTyped422TerminalCoverage(t *testing.T) {
	if devinWireFixtureDirectory == "" {
		t.Skip("requires isolated diagnostic link sink")
	}
	for _, streaming := range []bool{false, true} {
		for _, cause := range []string{"output_limit", "malformed_upstream_frame", "stream_buffer_limit"} {
			if !streaming && cause == "stream_buffer_limit" {
				continue
			}
			t.Run(cause+map[bool]string{false: "/nonstream", true: "/stream"}[streaming], func(t *testing.T) {
				id, err := logging.GenerateRequestID()
				require.NoError(t, err)
				ctx := logging.WithRequestID(t.Context(), id)
				e := NewDevinExecutor(&config.Config{})
				payload := devinSchemaRequest(sdktranslator.FormatOpenAI, devinOutputSchema)
				req := cliproxyexecutor.Request{Model: "devin/gemini-3-8-flash", Payload: payload}
				opts := cliproxyexecutor.Options{SourceFormat: sdktranslator.FormatOpenAI, OriginalRequest: payload}
				httpReq, _, _, err := e.prepareDevinHTTPRequest(ctx, &cliproxyauth.Auth{Attributes: map[string]string{"api_key": "synthetic-only"}}, req, opts)
				require.NoError(t, err)
				contract := httpReq.Context().Value(helps.DevinStructuredOutputContextKey{}).(*helps.DevinStructuredOutput)
				var frame []byte
				switch cause {
				case "output_limit":
					frame = appendDevinFieldBytes(nil, 3, bytes.Repeat([]byte("x"), helps.DevinStructuredOutputBufferLimit+1))
				case "malformed_upstream_frame":
					frame = []byte{0x1a, 0xff}
				case "stream_buffer_limit":
					frame = appendDevinFieldBytes(nil, 3, []byte(strings.Repeat("\"", 4<<20)))
				}
				wire := helps.WrapConnectEnvelope(frame)
				var terminal error
				if streaming {
					out := make(chan cliproxyexecutor.StreamChunk, 2)
					e.streamDevinFramesForAuth(ctx, bytes.NewReader(wire), req, opts, "gemini-3-8-flash", sdktranslator.FormatOpenAI, nil, out, nil, contract)
					close(out)
					chunks := 0
					for chunk := range out {
						chunks++
						assert.Empty(t, chunk.Payload)
						terminal = chunk.Err
					}
					assert.Equal(t, 1, chunks)
				} else {
					_, _, terminal = consumeDevinFramesToInteractionsWithOutput(bytes.NewReader(wire), req.Model, "gemini-3-8-flash", nil, contract)
				}
				var typed helps.DevinStructuredOutputError
				require.ErrorAs(t, terminal, &typed)
				assert.Equal(t, 422, typed.StatusCode())
				contract.CaptureStrictTerminalFailure(cause)
				sum := sha256.Sum256([]byte(id))
				wantHash := hex.EncodeToString(sum[:])
				var data []byte
				matches := 0
				require.Eventually(t, func() bool {
					matches = 0
					files, _ := filepath.Glob(filepath.Join(devinWireFixtureDirectory, "[0-9]*.json"))
					for _, f := range files {
						p, readErr := os.ReadFile(f)
						if readErr == nil && ojson.GetBytesNoCopy(p, "request_hash").String() == wantHash {
							data = p
							matches++
						}
					}
					return matches > 0
				}, 5*time.Second, time.Millisecond)
				assert.Equal(t, 1, matches)
				p := ojson.ParseBytes(data)
				assert.Equal(t, cause, p.Get("reason").String())
				assert.Equal(t, cause, p.Get("deep.cause").String())
				assert.Equal(t, "unknown", p.Get("deep.state").String())
				assert.Equal(t, "not_validated", p.Get("original.class").String())
				assert.Equal(t, "preserved", p.Get("deep.instruction").String())
				assert.Zero(t, p.Get("deep.offset").Int())
				assert.Zero(t, p.Get("deep.frame").Int())
			})
		}
	}
}
