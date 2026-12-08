// Package uploadtiming measures time spent inside inbound body reads. It never
// reads ahead, sets deadlines or affects the result of a read.
package uploadtiming

import (
	"fmt"
	"io"
	"net/http"
	"os"
	"strings"
	"sync"
	"time"
)

const Header = "X-Aporto-Upload-Attempt"

// Attempt returns only a single canonical gateway-generated identifier.
func Attempt(h http.Header) string {
	v := h.Values(Header)
	if len(v) != 1 || len(v[0]) != 32 || strings.Trim(v[0], "0123456789abcdef") != "" {
		return ""
	}
	return v[0]
}

func Begin(r *http.Request, id string) *Observer {
	if id == "" || os.Getenv("CLIPROXY_UPLOAD_TIMING") != "1" || r.Method != http.MethodPost {
		return nil
	}
	switch r.URL.Path {
	case "/v1/chat/completions", "/v1/responses", "/v1/messages":
	default:
		return nil
	}
	return &Observer{id: id, path: r.URL.Path, proto: r.ProtoMajor, length: r.ContentLength, first: -1,
		complete: r.Body == nil || r.Body == http.NoBody || r.ContentLength == 0}
}

type Observer struct {
	mu                           sync.Mutex
	id, path                     string
	proto                        int
	length, bytes, reads         int64
	first, active, idle, maxIdle time.Duration
	windowAge                    time.Duration
	windowBytes, windows, slow   int64
	complete, failed             bool
}

func (o *Observer) Record(wait time.Duration, n int, err error) {
	o.mu.Lock()
	defer o.mu.Unlock()
	if o.complete || o.failed {
		return
	}
	o.reads++
	o.active += wait
	o.idle += wait
	o.maxIdle = max(o.maxIdle, o.idle)
	if n > 0 {
		o.bytes += int64(n)
		if o.first < 0 {
			o.first = o.active
		}
		o.idle = 0
	}
	o.complete = (err == io.EOF && o.length < 0) || (o.length >= 0 && o.bytes >= o.length)
	o.failed = err != nil && (err != io.EOF || !o.complete)
	// Credit bytes when Read returns. Account for all 10 s windows that
	// closed before delivery, even if a single Read spanned several windows.
	const period = 10 * time.Second
	const low = 64 << 10
	o.windowAge += wait
	if o.windowAge > period {
		before := int64((o.windowAge - 1) / period)
		o.windows += before
		o.slow += before
		if o.windowBytes >= low {
			o.slow--
		}
		o.windowAge -= time.Duration(before) * period
		o.windowBytes = 0
	}
	o.windowBytes += int64(n)
	if o.windowAge == period {
		if !o.complete {
			o.windows++
			if o.windowBytes < low {
				o.slow++
			}
		}
		o.windowBytes, o.windowAge = 0, 0
	}
}

// Summary is safe when a proxy transport still owns the body as the handler exits.
func (o *Observer) Summary(stage string) string {
	o.mu.Lock()
	defer o.mu.Unlock()
	firstUS := int64(-1)
	if o.first >= 0 {
		firstUS = o.first.Microseconds()
	}
	return fmt.Sprintf("cliproxy_upload_read attempt=%s stage=%s path=%s http_major=%d content_length=%d wire_bytes=%d reads=%d complete=%t read_error=%t first_byte_wait_us=%d active_read_us=%d max_idle_us=%d full_windows_10s=%d below_64k_windows_10s=%d",
		o.id, stage, o.path, o.proto, o.length, o.bytes, o.reads, o.complete, o.failed, firstUS, o.active.Microseconds(), o.maxIdle.Microseconds(), o.windows, o.slow)
}

// Wrap observes a reader owned by the Responses adapter.
func (o *Observer) Wrap(body io.ReadCloser) io.ReadCloser { return &reader{body, o} }

type reader struct {
	io.ReadCloser
	observer *Observer
}

func (r *reader) Read(p []byte) (int, error) {
	start := time.Now()
	n, err := r.ReadCloser.Read(p)
	r.observer.Record(time.Since(start), n, err)
	return n, err
}
