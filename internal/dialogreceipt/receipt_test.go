package dialogreceipt

import (
	"context"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/gin-gonic/gin"
	"github.com/google/uuid"
)

func TestReceiptSurvivesDisconnectAndRestart(t *testing.T) {
	key := strings.Repeat("x", 32)
	t.Setenv("CPA_GEMINI_RECEIPT_CHANNEL", "9111")
	t.Setenv("CPA_GEMINI_RECEIPT_SECRET_9111", key)
	t.Setenv("CPA_GEMINI_RECEIPT_DB", filepath.Join(t.TempDir(), "claims.db"))
	const path = "/v1/chat/completions"
	var streamDone func()
	var inherited context.Context
	calls := 0
	server := func() *gin.Engine {
		r := gin.New()
		r.Use(Capture, Middleware())
		r.POST(path, func(c *gin.Context) {
			calls++
			if c.GetHeader(Header) != "" {
				t.Fatal("private header leaked")
			}
			inherited = Inherit(context.Background(), c.Request.Context())
			release, ok := Hold(inherited)
			if !ok || release == nil {
				t.Fatal("missing manager scope")
			}
			defer release()
			streamDone, _ = Hold(inherited)
			c.Status(499)
		})
		r.GET(Path, func(c *gin.Context) { t.Fatal("lookup forwarded") })
		return r
	}
	r := server()
	a := Attempt{Channel: 9111, ID: uuid.NewString()}
	deadline := time.Now().Add(time.Minute).UnixMilli()
	post := a.Sign(key, "POST "+path, deadline)
	query := a.Sign(key, "GET "+Path, deadline)
	call := func(method, url, token string, want int) string {
		t.Helper()
		req := httptest.NewRequest(method, url, nil)
		req.Header.Set(Header, token)
		rr := httptest.NewRecorder()
		r.ServeHTTP(rr, req)
		if rr.Code != want {
			t.Fatalf("status %d, want %d", rr.Code, want)
		}
		return rr.Body.String()
	}
	call("POST", path, query, 403)
	call("POST", path, post+"bad", 403)
	call("POST", path, a.Sign(key, "POST "+path, 1), 403)
	call("GET", Path, query, 404)
	call("POST", path, post, 499)
	call("POST", path, post, 409)
	call("GET", Path, query, 202)
	r = server()
	call("GET", Path, query, 202)
	streamDone()
	if _, ok := Hold(inherited); ok {
		t.Fatal("late execution accepted")
	}
	r = server()
	result := call("GET", Path, query, 200)
	if got, _, ok := Verify(result, key, "finished"); !ok || got != a {
		t.Fatal("invalid receipt")
	}
	if call("GET", Path, query, 200) != result || calls != 1 {
		t.Fatal("receipt replay executed work")
	}
	call("POST", path, post, 409)
}

func TestLedgerFailureIsClosed(t *testing.T) {
	db := ledger{path: filepath.Join(t.TempDir(), "absent", "claims.db")}
	if db.claim("test", time.Now()) == nil {
		t.Fatal("admitted without durable claim")
	}
}
