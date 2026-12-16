package executor

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"testing"

	"github.com/MoeForge/moego/ojson"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/config"
	cliproxyauth "github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/auth"
	cliproxyexecutor "github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/executor"
	sdktranslator "github.com/router-for-me/CLIProxyAPI/v8/sdk/translator"
)

func TestCodexHTTPContinuation(t *testing.T) {
	for _, stream := range []bool{false, true} {
		for _, tc := range []struct {
			name, input string
			reject      bool
		}{
			{"delta", `"previous_response_id":"resp_previous","input":"next"`, true},
			{"tool", `"previous_response_id":"resp_previous","input":[{"type":"function_call_output","call_id":"c","output":"ok"}]`, true},
			{"full", `"previous_response_id":null,"input":[{"role":"user","content":"first"},{"role":"assistant","content":"answer"},{"role":"user","content":"next"}]`, false},
		} {
			t.Run(fmt.Sprintf("%s/stream=%t", tc.name, stream), func(t *testing.T) {
				calls := 0
				transport := roundTripFunc(func(r *http.Request) (*http.Response, error) {
					calls++
					return codexAllocationTransport{stream: codexAllocationStream(2, 16)}.RoundTrip(r)
				})
				ctx := context.WithValue(t.Context(), "cliproxy.roundtripper", transport)
				e := NewCodexExecutor(&config.Config{})
				auth := &cliproxyauth.Auth{Attributes: map[string]string{"api_key": "test"}}
				req := cliproxyexecutor.Request{Model: "gpt-5.4", Payload: []byte(`{"model":"gpt-5.4",` + tc.input + `}`)}
				opts := cliproxyexecutor.Options{Stream: stream, SourceFormat: sdktranslator.FormatOpenAIResponse}
				var err error
				if stream {
					var result *cliproxyexecutor.StreamResult
					result, err = e.ExecuteStream(ctx, auth, req, opts)
					if err == nil {
						for chunk := range result.Chunks {
							if chunk.Err != nil {
								t.Fatal(chunk.Err)
							}
						}
					}
				} else {
					_, err = e.Execute(ctx, auth, req, opts)
				}
				if !tc.reject {
					if err != nil || calls != 1 {
						t.Fatalf("full history: calls=%d err=%v", calls, err)
					}
					return
				}
				var se statusErr
				if calls != 0 || !errors.As(err, &se) || se.StatusCode() != 400 || !se.IsRequestScoped() ||
					ojson.GetBytes([]byte(se.Error()), "error.code").String() != "previous_response_not_found" ||
					ojson.GetBytes([]byte(se.Error()), "error.param").String() != "previous_response_id" {
					t.Fatalf("unresolved continuation: calls=%d err=%v", calls, err)
				}
			})
		}
	}
}
