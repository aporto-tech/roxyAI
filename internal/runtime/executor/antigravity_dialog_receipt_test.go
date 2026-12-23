package executor

import (
	"context"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/gin-gonic/gin"
	"github.com/google/uuid"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/config"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/dialogreceipt"
	cliproxyexecutor "github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/executor"
	sdktranslator "github.com/router-for-me/CLIProxyAPI/v8/sdk/translator"
)

func TestAntigravityReceiptWaitsForCancelledStream(t *testing.T) {
	enableIssue7881LocalKV(t)
	key := strings.Repeat("x", 32)
	t.Setenv("CPA_GEMINI_RECEIPT_CHANNEL", "9111")
	t.Setenv("CPA_GEMINI_RECEIPT_SECRET_9111", key)
	t.Setenv("CPA_GEMINI_RECEIPT_DB", filepath.Join(t.TempDir(), "claims.db"))
	a := dialogreceipt.Attempt{Channel: 9111, ID: uuid.NewString()}
	router := gin.New()
	router.Use(dialogreceipt.Capture, dialogreceipt.Middleware())
	const path = "/v1/chat/completions"
	router.GET(dialogreceipt.Path, func(c *gin.Context) { t.Error("receipt lookup fell through") })
	draining := make(chan struct{})
	stop := make(chan struct{})
	ended := make(chan struct{})
	router.POST(path, func(c *gin.Context) {
		ctx, cancel := context.WithCancel(c.Request.Context())
		defer cancel()
		ctx = context.WithValue(ctx, "cliproxy.roundtripper", roundTripperFunc(func(r *http.Request) (*http.Response, error) {
			if r.Header.Get(dialogreceipt.Header) != "" {
				t.Error("header leaked upstream")
			}
			body := &issue7881StepStreamBody{chunk: []byte(": keepalive\n\n"), onSecondRd: func() error {
				close(draining)
				<-stop
				return context.Canceled
			}}
			return &http.Response{StatusCode: 200, Header: http.Header{"Content-Type": []string{"text/event-stream"}}, Body: body}, nil
		}))
		exec := NewAntigravityExecutor(&config.Config{})
		stream, err := exec.ExecuteStream(ctx, newIssue7881TestAuth("receipt"), cliproxyexecutor.Request{
			Model: "gemini-3.8-flash-high", Payload: []byte(`{"model":"gemini-3.8-flash-high","stream":true,"messages":[{"role":"user","content":"test"}]}`),
		}, cliproxyexecutor.Options{SourceFormat: sdktranslator.FormatClaude, ResponseFormat: sdktranslator.FormatClaude, Stream: true})
		if err != nil {
			t.Fatal(err)
		}
		go func() {
			for range stream.Chunks {
			}
			close(ended)
		}()
		c.Writer.WriteHeaderNow()
		<-draining
		cancel()
	})
	request := func(method, path string) *httptest.ResponseRecorder {
		r := httptest.NewRequest(method, path, nil)
		r.Header.Set(dialogreceipt.Header, a.Sign(key, method+" "+path, time.Now().Add(time.Minute).UnixMilli()))
		rr := httptest.NewRecorder()
		router.ServeHTTP(rr, r)
		return rr
	}
	request("POST", path)
	pending := request("GET", dialogreceipt.Path)
	close(stop)
	if pending.Code != 202 {
		t.Fatalf("premature completion %d", pending.Code)
	}
	<-ended
	deadline := time.Now().Add(3 * time.Second)
	for {
		receipt := request("GET", dialogreceipt.Path)
		if receipt.Code == 200 {
			got, _, ok := dialogreceipt.Verify(receipt.Body.String(), key, "finished")
			if !ok || got != a {
				t.Fatal("invalid receipt")
			}
			break
		}
		if receipt.Code != 202 || time.Now().After(deadline) {
			t.Fatalf("missing receipt: status %d", receipt.Code)
		}
	}
}
