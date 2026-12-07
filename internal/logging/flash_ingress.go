package logging

import (
	"errors"
	"fmt"
	"io"
	"net/http"
	"sync"
	"time"

	"github.com/gin-gonic/gin"
	"github.com/google/uuid"
	log "github.com/sirupsen/logrus"
)

const flashIngressKey = "__flash_ingress_timing__"

// FlashIngressTiming holds request-local elapsed times. No headers, body, or
// auth identifiers enter the record. Selection callbacks can outlive the handler.
type FlashIngressTiming struct {
	mu                                                               sync.Mutex
	start                                                            time.Time
	localID, route                                                   string
	now                                                              func() time.Time
	bytes                                                            int64
	handlerStart, first, last, eof, wireError, handlerDone, selected int64
	result                                                           string
	firstReadCall                                                    int64
	readCalls                                                        int
	readTotal, readMax                                               time.Duration
}

func BeginFlashIngress(c *gin.Context) *FlashIngressTiming {
	if c == nil || c.Request == nil || c.Request.Method != http.MethodPost {
		return nil
	}
	var route string
	switch c.Request.URL.Path {
	case "/v1/chat/completions":
		route = "chat"
	case "/v1/responses":
		route = "responses"
	default:
		return nil
	}
	id, err := uuid.Parse(GetGinRequestID(c))
	if err != nil || id.Version() != 7 {
		return nil
	}
	t := &FlashIngressTiming{
		now: time.Now, start: time.Now(), localID: id.String(), route: route,
		firstReadCall: -1, handlerStart: -1, first: -1, last: -1, eof: -1, wireError: -1,
		handlerDone: -1, selected: -1, result: "unread",
	}
	c.Set(flashIngressKey, t)
	return t
}

func GinFlashIngress(c *gin.Context) *FlashIngressTiming {
	if c == nil {
		return nil
	}
	t, _ := c.Get(flashIngressKey)
	trace, _ := t.(*FlashIngressTiming)
	return trace
}

func (t *FlashIngressTiming) HandlerStart() {
	t.mu.Lock()
	defer t.mu.Unlock()
	if t.handlerStart < 0 {
		t.handlerStart = t.now().Sub(t.start).Microseconds()
	}
}

// WireRead observes completion of one underlying body read. A slow consumer
// before the next Read cannot inflate the time measured inside the reader.
func (t *FlashIngressTiming) WireRead(start time.Time, n int, err error) {
	done := t.now()
	duration := done.Sub(start)
	t.mu.Lock()
	defer t.mu.Unlock()
	if t.firstReadCall < 0 {
		t.firstReadCall = start.Sub(t.start).Microseconds()
	}
	t.readCalls++
	t.readTotal += duration
	t.readMax = max(t.readMax, duration)
	at := done.Sub(t.start).Microseconds()
	if n > 0 {
		t.bytes += int64(n)
		if t.first < 0 {
			t.first = at
		}
		t.last = at
	}
	if errors.Is(err, io.EOF) {
		if t.eof < 0 {
			t.eof = at
		}
	} else if err != nil && t.wireError < 0 {
		t.wireError = at
	}
}

func (t *FlashIngressTiming) HandlerDone(failed bool) {
	t.mu.Lock()
	defer t.mu.Unlock()
	if t.handlerDone >= 0 {
		return
	}
	t.handlerDone = t.now().Sub(t.start).Microseconds()
	t.result = "ok"
	if failed {
		t.result = "error"
	}
}

// OnSelected composes with the caller's callback without retaining its auth ID.
func (t *FlashIngressTiming) OnSelected(next func(string)) func(string) {
	return func(id string) {
		t.mu.Lock()
		if t.selected < 0 {
			t.selected = t.now().Sub(t.start).Microseconds()
		}
		t.mu.Unlock()
		if next != nil {
			next(id)
		}
	}
}

func (t *FlashIngressTiming) Log() {
	log.Info(t.summary())
}

func (t *FlashIngressTiming) summary() string {
	t.mu.Lock()
	defer t.mu.Unlock()
	postEOF := int64(-1)
	if t.eof >= 0 && t.selected >= t.eof {
		postEOF = t.selected - t.eof
	}
	return fmt.Sprintf("flash_ingress_timing local_id=%s route=%s wire_bytes=%d first_read_call_us=%d wire_reads=%d wire_read_total_us=%d wire_read_max_us=%d handler_start_us=%d first_byte_us=%d last_byte_us=%d eof_us=%d wire_error_us=%d handler_done_us=%d selected_us=%d eof_to_selected_us=%d handler_result=%s", t.localID, t.route, t.bytes, t.firstReadCall, t.readCalls, t.readTotal.Microseconds(), t.readMax.Microseconds(), t.handlerStart, t.first, t.last, t.eof, t.wireError, t.handlerDone, t.selected, postEOF, t.result)
}
