package helps

import (
	"context"
	"io"
	"net/http"
	"net/http/httptrace"
	"os"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/google/uuid"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/logging"
	log "github.com/sirupsen/logrus"
	"golang.org/x/net/http2"
)

// The operator opts a build into upstream-only diagnostics. The default
// transport, proxy overrides and other providers must not be modified.
var devinPingDiagnostics = "0"

var directDevinPingTransport = sync.OnceValue(func() *devinObservedTransport {
	var observer *devinObservedTransport
	if tr, ok := http.DefaultTransport.(*http.Transport); ok && !strings.Contains(os.Getenv("GODEBUG"), "http2client=0") {
		observer = observeDevinH2(tr.Clone())
	}
	log.Infof("devin_h2_diagnostics available=%t", observer != nil)
	return observer
})

type devinObservedTransport struct {
	base *http.Transport
	idle *http2.Transport
}

func observeDevinH2(tr *http.Transport) *devinObservedTransport {
	if tr.TLSNextProto != nil || !tr.ForceAttemptHTTP2 || tr.Protocols != nil || tr.HTTP2 != nil || tr.IdleConnTimeout <= 0 {
		return nil
	}
	tr.DisableCompression = true
	h2, err := http2.ConfigureTransports(tr)
	if err != nil || h2.ConnPool == nil {
		// A transport that owns its connections internally cannot be probed.
		return nil
	}
	// x/net uses a private method on the original pool for idle cleanup.
	// Keep a handle to it before decorating GetClientConn.
	idle := &http2.Transport{ConnPool: h2.ConnPool}
	h2.ConnPool = devinObservingPool{h2.ConnPool}
	return &devinObservedTransport{base: tr, idle: idle}
}

func (t *devinObservedTransport) CloseIdleConnections() {
	t.base.CloseIdleConnections()
	t.idle.CloseIdleConnections()
}

type devinObservingPool struct{ http2.ClientConnPool }
type devinPingKey struct{}

func (p devinObservingPool) GetClientConn(req *http.Request, addr string) (*http2.ClientConn, error) {
	cc, err := p.ClientConnPool.GetClientConn(req, addr)
	if err == nil && cc != nil {
		if trace, ok := req.Context().Value(devinPingKey{}).(*devinTurn); ok {
			trace.conn.Store(cc)
		}
	}
	return cc, err
}

type devinTurn struct {
	start                       time.Time
	id                          string
	conn                        atomic.Pointer[http2.ClientConn]
	writes                      atomic.Int32
	write, headers, first, last atomic.Int64
}

func (t *devinObservedTransport) RoundTrip(req *http.Request) (*http.Response, error) {
	if req.Method != http.MethodPost || req.URL.Path != DevinChatPath || req.URL.Scheme != "https" {
		return t.base.RoundTrip(req)
	}
	id := logging.GetRequestID(req.Context())
	parsed, err := uuid.Parse(id)
	if err != nil || parsed.Version() != 7 || parsed.String() != id {
		return t.base.RoundTrip(req)
	}
	turn := &devinTurn{id: id, start: time.Now()}
	trace := &httptrace.ClientTrace{WroteRequest: func(w httptrace.WroteRequestInfo) {
		if w.Err == nil {
			turn.writes.Add(1)
			turn.write.Store(time.Since(turn.start).Nanoseconds())
		}
	}}
	ctx := context.WithValue(req.Context(), devinPingKey{}, turn)
	// Only stop the observer. Never use its context as the request context.
	watch, stop := context.WithCancel(req.Context())
	go turn.watch(watch, log.StandardLogger())
	resp, err := t.base.RoundTrip(req.WithContext(httptrace.WithClientTrace(ctx, trace)))
	if resp == nil || err != nil || resp.Body == nil {
		stop()
		return resp, err
	}
	turn.headers.Store(time.Since(turn.start).Nanoseconds())
	resp.Body = &devinObservedBody{ReadCloser: resp.Body, turn: turn, stop: stop}
	return resp, nil
}

type devinObservedBody struct {
	io.ReadCloser
	turn *devinTurn
	stop context.CancelFunc
}

func (b *devinObservedBody) Read(buf []byte) (int, error) {
	n, err := b.ReadCloser.Read(buf)
	if n > 0 {
		now := time.Since(b.turn.start).Nanoseconds()
		b.turn.first.CompareAndSwap(0, now)
		b.turn.last.Store(now)
	}
	if err != nil {
		b.stop()
	}
	return n, err
}

func (b *devinObservedBody) Close() error {
	b.stop()
	return b.ReadCloser.Close()
}

const devinQuietInterval = 10 * time.Second

// Multiplexed requests on the same socket share a single PING. At most two
// unacknowledged probes are allowed per connection. An unanswered probe never
// closes a socket or cancels an inference.
type devinProbe struct {
	started time.Time
	done    chan struct{}
	result  string
	rtt     time.Duration
}

type devinPingConn interface{ Ping(context.Context) error }

type devinProbeSet struct {
	mu     sync.Mutex
	active map[devinPingConn][]*devinProbe
}

var devinProbes = devinProbeSet{active: make(map[devinPingConn][]*devinProbe)}

func (s *devinProbeSet) get(cc devinPingConn) *devinProbe {
	s.mu.Lock()
	defer s.mu.Unlock()
	probes := s.active[cc]
	if n := len(probes); n > 0 {
		last := probes[n-1]
		if n >= 2 || time.Since(last.started) < 5*time.Second {
			return last
		}
	}
	p := &devinProbe{started: time.Now(), done: make(chan struct{})}
	s.active[cc] = append(probes, p)
	go func() {
		// ClientConn.Ping returns on ACK or connection shutdown. Never
		// configure ReadIdleTimeout, which would abort all active streams.
		err := cc.Ping(context.Background())
		p.rtt = time.Since(p.started)
		p.result = "ack"
		if err != nil {
			p.result = "error"
		}
		close(p.done)
		// Share even a fast ACK with other streams waiting at the same time.
		time.AfterFunc(max(0, 5*time.Second-p.rtt), func() {
			s.mu.Lock()
			defer s.mu.Unlock()
			left := s.active[cc]
			for i, v := range left {
				if v == p {
					left = append(left[:i], left[i+1:]...)
					break
				}
			}
			if len(left) == 0 {
				delete(s.active, cc)
			} else {
				s.active[cc] = left
			}
		})
	}()
	return p
}

func (t *devinTurn) watch(ctx context.Context, logger *log.Logger) {
	timer := time.NewTimer(devinQuietInterval)
	defer timer.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-timer.C:
		}
		if ctx.Err() != nil {
			return
		}
		elapsed := time.Since(t.start)
		write, headers, first, last := t.write.Load(), t.headers.Load(), t.first.Load(), t.last.Load()
		quiet := elapsed - time.Duration(max(write, headers, last))
		if quiet < devinQuietInterval {
			timer.Reset(devinQuietInterval - quiet)
			continue
		}
		stage := "pre_write"
		if write > 0 {
			stage = "await_headers"
		}
		if headers > 0 {
			stage = "await_body"
		}
		if last > 0 {
			stage = "body_idle"
		}
		result := "unavailable"
		var age, rtt time.Duration
		cc := t.conn.Load()
		if cc != nil && t.writes.Load() == 1 && write > 0 {
			p := devinProbes.get(cc)
			timer.Reset(5 * time.Second)
			select {
			case <-ctx.Done():
				return
			case <-p.done:
				result, rtt = p.result, p.rtt
			case <-timer.C:
				result = "pending"
			}
			age = time.Since(p.started)
		}
		if ctx.Err() != nil {
			return
		}
		logger.WithField("request_id", t.id).Infof("devin_h2_ping local_id=%s stage=%s elapsed_ms=%d quiet_ms=%d write_ms=%d headers_ms=%d first_body_ms=%d result=%s probe_age_ms=%d rtt_us=%d", t.id, stage, elapsed.Milliseconds(), quiet.Milliseconds(), write/1e6, headers/1e6, first/1e6, result, age.Milliseconds(), rtt.Microseconds())
		if result == "pending" && age < 10*time.Second {
			timer.Reset(0)
		} else {
			timer.Reset(devinQuietInterval)
		}
	}
}
