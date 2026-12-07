package auth

import (
	"context"
	"testing"

	cliproxyexecutor "github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/executor"
)

func TestSingleAttemptRetainsFirstFailureAcrossCredentialPool(t *testing.T) {
	t.Setenv("APORTO_CLIPROXY_SINGLE_ATTEMPT", "1")
	for _, kind := range []string{"execute", "stream"} {
		t.Run(kind, func(t *testing.T) {
			manager := NewManager(nil, nil, nil)
			manager.SetRetryConfig(3, 0, 0)
			upstream := &retryRoundCallExecutor{identifier: "retry-round-test"}
			manager.RegisterExecutor(upstream)
			registerRetryRoundLocalAuths(t, manager, "retry-round-test", "single-attempt-model", map[string]int{"single-a": 3, "single-b": 3})
			ctx := cliproxyexecutor.ApplySingleAttemptPolicy(context.Background())
			req := cliproxyexecutor.Request{Model: "single-attempt-model"}
			var err error
			if kind == "stream" {
				_, err = manager.ExecuteStream(ctx, []string{"retry-round-test"}, req, cliproxyexecutor.Options{})
			} else {
				_, err = manager.Execute(ctx, []string{"retry-round-test"}, req, cliproxyexecutor.Options{})
			}
			if err == nil {
				t.Fatal("expected provider error")
			}
			if n := len(upstream.ids(kind)); n != 1 {
				t.Fatalf("%s submissions=%d, want one", kind, n)
			}
		})
	}
}
