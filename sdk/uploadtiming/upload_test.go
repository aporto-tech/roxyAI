package uploadtiming

import (
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"
)

const sample = "0123456789abcdef0123456789abcdef"

func TestProgressWindows(t *testing.T) {
	o := &Observer{length: 100000, first: -1}
	o.Record(2*time.Second, 0, nil)
	o.Record(3*time.Second, 70000, nil)
	// Time outside Read is never fed to the observer.
	o.Record(26*time.Second, 100, nil)
	o.Record(time.Second, 29900, nil)
	o.Record(time.Minute, 0, io.EOF)
	if o.first != 5*time.Second || o.maxIdle != 26*time.Second || o.windows != 3 || o.slow != 2 || !o.complete || o.active != 32*time.Second {
		t.Fatal(o.Summary("test"))
	}
}

func TestTerminalAndThresholdBoundaries(t *testing.T) {
	for _, tc := range []struct {
		name             string
		length           int64
		n                int
		err              error
		complete, failed bool
		windows, slow    int64
	}{
		{"exact threshold in partial upload", -1, 65536, nil, false, false, 1, 0},
		{"one byte below threshold", -1, 65535, nil, false, false, 1, 1},
		{"complete at boundary", 65536, 65536, nil, true, false, 0, 0},
		{"EOF at boundary", -1, 7, io.EOF, true, false, 0, 0},
		{"short EOF", 8, 7, io.EOF, false, true, 1, 1},
		{"zero byte termination", 8, 0, io.ErrUnexpectedEOF, false, true, 1, 1},
	} {
		t.Run(tc.name, func(t *testing.T) {
			o := &Observer{length: tc.length, first: -1}
			o.Record(10*time.Second, tc.n, tc.err)
			if o.complete != tc.complete || o.failed != tc.failed || o.windows != tc.windows || o.slow != tc.slow || o.bytes != int64(tc.n) {
				t.Fatal(o.Summary("test"))
			}
		})
	}
}

func TestScopeAndIdentifier(t *testing.T) {
	req := httptest.NewRequest(http.MethodPost, "/v1/messages", strings.NewReader("private payload"))
	req.Header.Add(Header, sample)
	t.Setenv("CLIPROXY_UPLOAD_TIMING", "")
	if Begin(req, Attempt(req.Header)) != nil {
		t.Fatal("enabled by default")
	}
	t.Setenv("CLIPROXY_UPLOAD_TIMING", "1")
	o := Begin(req, Attempt(req.Header))
	if o == nil {
		t.Fatal("missing observer")
	}
	body, err := io.ReadAll(o.Wrap(req.Body))
	if err != nil || string(body) != "private payload" || !o.complete || strings.Contains(o.Summary("test"), string(body)) {
		t.Fatal("body or metadata changed")
	}
	req.Header.Add(Header, sample)
	if Attempt(req.Header) != "" {
		t.Fatal("duplicate id")
	}
	req.Header.Set(Header, "untrusted")
	if Attempt(req.Header) != "" {
		t.Fatal("invalid id")
	}
	req.URL.Path = "/v1/messages/count_tokens"
	if Begin(req, sample) != nil {
		t.Fatal("out of scope")
	}
}
