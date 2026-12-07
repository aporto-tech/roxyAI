package executor

import (
	"context"
	"os"
	"testing"
)

func TestSingleAttemptBuildDefaultAndOperatorOverride(t *testing.T) {
	const key = "APORTO_CLIPROXY_SINGLE_ATTEMPT"
	t.Setenv(key, "")
	if err := os.Unsetenv(key); err != nil {
		t.Fatal(err)
	}
	if want := defaultSingleAttempt == "1"; SingleAttempt(ApplySingleAttemptPolicy(t.Context())) != want {
		t.Fatalf("build default %q ignored", defaultSingleAttempt)
	}
	t.Setenv(key, "0")
	if SingleAttempt(ApplySingleAttemptPolicy(t.Context())) {
		t.Fatal("operator off override ignored")
	}
	t.Setenv(key, "1")
	origin := ApplySingleAttemptPolicy(t.Context())
	derived := InheritSingleAttempt(context.Background(), origin)
	if err := ClaimGenerationSend(derived); err != nil {
		t.Fatal(err)
	}
	if err := ClaimGenerationSend(origin); err == nil {
		t.Fatal("second context obtained an independent budget")
	}
}
