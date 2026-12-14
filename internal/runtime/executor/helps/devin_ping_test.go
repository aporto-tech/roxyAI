package helps

import (
	"bytes"
	"context"
	"io"
	"net/http"
	"net/http/httptest"
	"net/http/httptrace"
	"strings"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	"github.com/google/uuid"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/logging"
	log "github.com/sirupsen/logrus"
	"golang.org/x/net/http2"
)

// Bind to the h2 connection selected for the actual POST. The handler
// deliberately awaits the PING before returning even the response headers.
func TestDevinPingSameConnection(t *testing.T) {
	started := make(chan struct{}, 2)
	release := make(chan struct{})
	var calls atomic.Int32
	srv := httptest.NewUnstartedServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, err := io.ReadAll(r.Body)
		if err != nil || string(body) != "synthetic" || r.ProtoMajor != 2 {
			t.Error("wire request changed")
		}
		if calls.Add(1) == 1 {
			started <- struct{}{}
			select {
			case <-release:
			case <-r.Context().Done():
				return
			}
		}
		w.WriteHeader(http.StatusTooManyRequests)
		_, _ = io.WriteString(w, "unaltered")
	}))
	srv.EnableHTTP2 = true
	srv.StartTLS()
	defer srv.Close()
	tr := srv.Client().Transport.(*http.Transport).Clone()
	tr.IdleConnTimeout = time.Minute
	tr.ForceAttemptHTTP2 = true
	observed := observeDevinH2(tr)
	if observed == nil {
		if x, err := http2.ConfigureTransports(&http.Transport{}); err != nil || x.ConnPool != nil {
			t.Fatal("cannot observe a supported transport")
		}
		t.Skip("this toolchain does not expose the HTTP/2 connection pool")
	}
	defer observed.CloseIdleConnections()
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	turn := new(devinTurn)
	ctx = context.WithValue(ctx, devinPingKey{}, turn)
	var writes atomic.Int32
	ctx = httptrace.WithClientTrace(ctx, &httptrace.ClientTrace{WroteRequest: func(info httptrace.WroteRequestInfo) {
		if info.Err == nil {
			writes.Add(1)
		}
	}})
	client := &http.Client{Transport: observed}
	call := func(ctx context.Context) error {
		req, err := http.NewRequestWithContext(ctx, "POST", srv.URL+DevinChatPath, strings.NewReader("synthetic"))
		if err != nil {
			return err
		}
		resp, err := client.Do(req)
		if err != nil {
			return err
		}
		defer resp.Body.Close()
		b, err := io.ReadAll(resp.Body)
		if resp.StatusCode != http.StatusTooManyRequests || string(b) != "unaltered" {
			t.Error("upstream error not preserved")
		}
		return err
	}
	done := make(chan error, 1)
	go func() { done <- call(ctx) }()
	select {
	case <-started:
	case err := <-done:
		t.Fatalf("request ended before headers: %v", err)
	case <-time.After(5 * time.Second):
		t.Fatal("no POST")
	}
	cc := turn.conn.Load()
	if cc == nil {
		t.Fatal("no connection observed")
	}
	p := devinProbes.get(cc)
	select {
	case <-p.done:
		if p.result != "ack" || cc.State().StreamsActive != 1 || calls.Load() != 1 {
			t.Fatal("probe failed to use the active connection")
		}
	case <-time.After(5 * time.Second):
		t.Fatal("no PING ACK")
	}
	close(release)
	if err := <-done; err != nil {
		t.Fatal(err)
	}
	id, err := uuid.NewV7()
	if err != nil {
		t.Fatal(err)
	}
	if err := call(logging.WithRequestID(ctx, id.String())); err != nil {
		t.Fatal(err)
	}
	if calls.Load() != 2 || writes.Load() != 2 || cc.State().Closed {
		t.Fatal("changed submission count, trace or reuse")
	}
	observed.CloseIdleConnections()
	if !cc.State().Closed {
		t.Fatal("idle connection retained after pool cleanup")
	}
}

type devinSilentConn struct {
	calls   atomic.Int32
	release chan struct{}
}

func (c *devinSilentConn) Ping(ctx context.Context) error {
	c.calls.Add(1)
	select {
	case <-ctx.Done():
		return ctx.Err()
	case <-c.release:
		return nil
	}
}

func TestDevinPingBoundedAndNoCancellation(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		conn := &devinSilentConn{release: make(chan struct{})}
		s := devinProbeSet{active: make(map[devinPingConn][]*devinProbe)}
		first := s.get(conn)
		if s.get(conn) != first {
			t.Fatal("overlapping probes were not coalesced")
		}
		time.Sleep(5 * time.Second)
		second := s.get(conn)
		if second == first {
			t.Fatal("no second observation after missing ACK")
		}
		time.Sleep(2 * time.Minute)
		synctest.Wait()
		if s.get(conn) != second || conn.calls.Load() != 2 {
			t.Fatal("unbounded probes during silence")
		}
		close(conn.release)
		<-first.done
		<-second.done
		synctest.Wait()
		time.Sleep(5 * time.Second)
		synctest.Wait()
		if first.result != "ack" || second.result != "ack" || len(s.active) != 0 {
			t.Fatal("aborted a late ACK or retained closed probes")
		}
	})
}

func TestDevinPingQuietStagesWithProductionFormatter(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		var output bytes.Buffer
		logger := log.New()
		logger.SetOutput(&output)
		logger.SetFormatter(&logging.LogFormatter{})
		ctx, cancel := context.WithCancel(t.Context())
		defer cancel()
		id, err := uuid.NewV7()
		if err != nil {
			t.Fatal(err)
		}
		turn := &devinTurn{start: time.Now(), id: id.String()}
		turn.writes.Store(1)
		turn.write.Store(1)
		go turn.watch(ctx, logger)
		time.Sleep(11 * time.Second)
		synctest.Wait()
		turn.headers.Store(time.Since(turn.start).Nanoseconds())
		time.Sleep(11 * time.Second)
		synctest.Wait()
		body := devinObservedBody{ReadCloser: io.NopCloser(strings.NewReader("private-probe-text")), turn: turn, stop: cancel}
		if _, err = body.Read(make([]byte, 20)); err != nil {
			t.Fatal(err)
		}
		time.Sleep(11 * time.Second)
		synctest.Wait()
		if err = body.Close(); err != nil {
			t.Fatal(err)
		}
		time.Sleep(time.Minute)
		synctest.Wait()
		got := output.String()
		for _, expect := range []string{"stage=await_headers", "stage=await_body", "stage=body_idle"} {
			if strings.Count(got, expect) != 1 {
				t.Fatalf("missing stage %s in %q", expect, got)
			}
		}
		if strings.Count(got, "local_id="+id.String()) != 3 || strings.Count(got, "result=unavailable") != 3 || strings.Contains(got, "private-probe-text") {
			t.Fatalf("unsafe or ambiguous diagnostic %q", got)
		}
	})
}
