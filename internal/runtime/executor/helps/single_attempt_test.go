package helps

import (
	"context"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"

	coreexecutor "github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/executor"
)

func TestSingleAttemptRefusesReplayedGenerationAndRedirect(t *testing.T) {
	t.Setenv("APORTO_CLIPROXY_SINGLE_ATTEMPT", "1")
	var n atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		n.Add(1)
		if r.URL.Path == "/start" {
			http.Redirect(w, r, "/again", http.StatusTemporaryRedirect)
			return
		}
		w.WriteHeader(http.StatusOK)
	}))
	defer srv.Close()
	ctx := coreexecutor.ApplySingleAttemptPolicy(context.Background())
	client := (&UsageReporter{}).TrackHTTPClient(srv.Client())
	for _, path := range []string{"/start", "/again"} {
		req, err := http.NewRequestWithContext(ctx, http.MethodPost, srv.URL+path, strings.NewReader("fixture"))
		if err != nil {
			t.Fatal(err)
		}
		response, err := client.Do(req)
		if response != nil && response.Body != nil {
			response.Body.Close()
		}
		if err == nil {
			t.Fatal("second submission unexpectedly accepted")
		}
	}
	if n.Load() != 1 {
		t.Fatalf("upstream received %d calls", n.Load())
	}
}
