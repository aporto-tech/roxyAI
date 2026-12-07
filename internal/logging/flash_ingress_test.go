package logging

import (
	"context"
	"io"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/gin-gonic/gin"
	"github.com/stretchr/testify/require"
)

func TestFlashIngressTimingMonotonicPrivacyAndPartialReads(t *testing.T) {
	const id = "019b9810-7628-7c91-acdc-750fcac9e211"
	for _, tc := range []struct {
		name, route string
		fail        bool
	}{
		{"complete", "chat", false}, {"abandoned", "responses", true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			path := "/v1/chat/completions"
			if tc.route == "responses" {
				path = "/v1/responses"
			}
			c, _ := gin.CreateTestContext(httptest.NewRecorder())
			c.Request = httptest.NewRequest(http.MethodPost, path+"?CANARY", nil)
			c.Request.Header.Set("Authorization", "private-CANARY")
			SetGinRequestID(c, id)
			r := BeginFlashIngress(c)
			require.NotNil(t, r)
			require.Same(t, r, GinFlashIngress(c))
			ticks := time.Duration(0)
			r.now = func() time.Time { return r.start.Add(ticks * time.Microsecond) }
			ticks = 8
			r.HandlerStart()
			ticks = 12
			r.WireRead(r.start.Add(10*time.Microsecond), 0, nil)
			ticks = 23
			r.WireRead(r.start.Add(17*time.Microsecond), 3, nil)
			ticks = 50
			if tc.fail {
				r.WireRead(r.start.Add(31*time.Microsecond), 5, context.Canceled)
			} else {
				r.WireRead(r.start.Add(31*time.Microsecond), 5, nil)
				ticks = 60
				r.WireRead(r.start.Add(58*time.Microsecond), 0, io.EOF)
			}
			ticks = 73
			r.HandlerDone(tc.fail)
			if tc.fail {
				require.Equal(t, "flash_ingress_timing local_id="+id+" route=responses wire_bytes=8 first_read_call_us=10 wire_reads=3 wire_read_total_us=27 wire_read_max_us=19 handler_start_us=8 first_byte_us=23 last_byte_us=50 eof_us=-1 wire_error_us=50 handler_done_us=73 selected_us=-1 eof_to_selected_us=-1 handler_result=error", r.summary())
			} else {
				seen := 0
				cb := r.OnSelected(func(actual string) { require.Equal(t, "CANARY-auth", actual); seen++ })
				ticks = 99
				cb("CANARY-auth")
				ticks = 132
				cb("CANARY-auth")
				require.Equal(t, 2, seen)
				require.Equal(t, "flash_ingress_timing local_id="+id+" route=chat wire_bytes=8 first_read_call_us=10 wire_reads=4 wire_read_total_us=29 wire_read_max_us=19 handler_start_us=8 first_byte_us=23 last_byte_us=50 eof_us=60 wire_error_us=-1 handler_done_us=73 selected_us=99 eof_to_selected_us=39 handler_result=ok", r.summary())
			}
		})
	}
}

func TestFlashIngressRequiresLocalIdentityAndTargetRoute(t *testing.T) {
	for _, tc := range []struct{ method, path, id string }{
		{"GET", "/v1/responses", "019b9810-7628-7c91-acdc-750fcac9e211"},
		{"POST", "/v1/responses/compact", "019b9810-7628-7c91-acdc-750fcac9e211"},
		{"POST", "/v1/chat/completions", "untrusted-client-label"},
	} {
		c, _ := gin.CreateTestContext(httptest.NewRecorder())
		c.Request = httptest.NewRequest(tc.method, tc.path, nil)
		SetGinRequestID(c, tc.id)
		require.Nil(t, BeginFlashIngress(c))
	}
}
