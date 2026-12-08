package main

import (
	"bufio"
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log"
	"mime"
	"net/http"
	"net/http/httputil"
	"net/url"
	"strings"
	"time"

	"github.com/router-for-me/CLIProxyAPI/v8/sdk/uploadtiming"
)

const model = "google/gemini-3.8-flash"
const wire = "gemini-3.8-flash-tiered"
const marker = "X-Aporto-Responses-Format"

type object = map[string]any

func decode(b []byte) (object, error) {
	dec := json.NewDecoder(bytes.NewReader(b))
	dec.UseNumber()
	var obj object
	if err := dec.Decode(&obj); err != nil {
		return nil, err
	}
	if obj == nil {
		return nil, errors.New("expected JSON object")
	}
	var extra any
	if err := dec.Decode(&extra); err != io.EOF {
		return nil, errors.New("invalid trailing JSON")
	}
	return obj, nil
}
func parts(v any) []any { a, _ := v.([]any); return a }
func mapReasoningItem(v any, status string) {
	item, ok := v.(object)
	if !ok || item["type"] != "reasoning" {
		return
	}
	if _, exists := item["format"]; !exists {
		item["format"] = "google-gemini-v1"
	}
	content := parts(item["content"])
	for _, v := range parts(item["summary"]) {
		part, ok := v.(object)
		if ok && part["type"] == "summary_text" {
			content = append(content, object{"type": "reasoning_text", "text": part["text"]})
		}
	}
	if len(content) > 0 || item["encrypted_content"] == "" {
		item["content"] = content
		if content == nil {
			item["content"] = []any{}
		}
	}
	item["summary"] = []any{}
	if item["encrypted_content"] == "" {
		delete(item, "encrypted_content")
	}
	if _, ok := item["status"]; !ok {
		item["status"] = status
	}
}
func mapResponse(obj object) {
	if obj == nil {
		return
	}
	obj["model"] = model
	status, _ := obj["status"].(string)
	for _, v := range parts(obj["output"]) {
		mapReasoningItem(v, status)
	}
}
func mapEvent(obj object) string {
	kind, _ := obj["type"].(string)
	if response, ok := obj["response"].(object); ok {
		mapResponse(response)
	}
	switch kind {
	case "response.output_item.added":
		mapReasoningItem(obj["item"], "in_progress")
	case "response.output_item.done":
		mapReasoningItem(obj["item"], "completed")
	case "response.reasoning_summary_part.added", "response.reasoning_summary_part.done", "response.reasoning_summary_text.delta", "response.reasoning_summary_text.done":
		kind = strings.Replace(kind, "reasoning_summary_part", "content_part", 1)
		kind = strings.Replace(kind, "reasoning_summary_text", "reasoning_text", 1)
		obj["type"] = kind
		obj["content_index"] = obj["summary_index"]
		delete(obj, "summary_index")
		if p, ok := obj["part"].(object); ok && p["type"] == "summary_text" {
			p["type"] = "reasoning_text"
		}
	}
	return kind
}

// CLIProxyAPI emits one event per SSE frame. Preserve comments, ids and terminal markers.
func streamSSE(dst io.Writer, src io.Reader) error {
	reader := bufio.NewReader(src)
	var fields, data []string
	frameSize := 0
	flush := func() error {
		if len(fields) == 0 && len(data) == 0 {
			return nil
		}
		event := ""
		payload := strings.Join(data, "\n")
		if len(data) > 0 && payload != "[DONE]" {
			obj, err := decode([]byte(payload))
			if err != nil {
				return err
			}
			event = mapEvent(obj)
			encoded, err := json.Marshal(obj)
			if err != nil {
				return err
			}
			payload = string(encoded)
		}
		var frame strings.Builder
		for _, line := range fields {
			if event != "" && strings.HasPrefix(line, "event:") {
				line = "event: " + event
			}
			frame.WriteString(line)
			frame.WriteByte('\n')
		}
		if len(data) > 0 {
			frame.WriteString("data: ")
			frame.WriteString(payload)
			frame.WriteByte('\n')
		}
		frame.WriteByte('\n')
		_, err := io.WriteString(dst, frame.String())
		fields = nil
		data = nil
		frameSize = 0
		return err
	}
	for {
		line, err := reader.ReadString('\n')
		frameSize += len(line)
		if frameSize > 128<<20 {
			return errors.New("upstream event too large")
		}
		if len(line) > 0 {
			line = strings.TrimRight(line, "\r\n")
			switch {
			case line == "":
				if err := flush(); err != nil {
					return err
				}
			case strings.HasPrefix(line, "data:"):
				data = append(data, strings.TrimPrefix(line[5:], " "))
			default:
				fields = append(fields, line)
			}
		}
		if err == io.EOF {
			return flush()
		}
		if err != nil {
			return err
		}
	}
}
func transform(resp *http.Response) error {
	if resp.StatusCode != http.StatusOK {
		return nil
	}
	typ, _, _ := mime.ParseMediaType(resp.Header.Get("Content-Type"))
	switch typ {
	case "text/event-stream":
		upstream := resp.Body
		r, w := io.Pipe()
		go func() { defer upstream.Close(); err := streamSSE(w, upstream); w.CloseWithError(err) }()
		resp.Body = r
	case "application/json":
		defer resp.Body.Close()
		data, err := io.ReadAll(io.LimitReader(resp.Body, (128<<20)+1))
		if err != nil {
			return err
		}
		if len(data) > 128<<20 {
			return errors.New("upstream response too large")
		}
		obj, err := decode(data)
		if err != nil {
			return err
		}
		mapResponse(obj)
		data, err = json.Marshal(obj)
		if err != nil {
			return err
		}
		resp.Body = io.NopCloser(bytes.NewReader(data))
	default:
		return nil
	}
	resp.ContentLength = -1
	resp.Header.Del("Content-Length")
	resp.Header.Del("ETag")
	return nil
}
func proxy(target *url.URL, compat bool) *httputil.ReverseProxy {
	p := &httputil.ReverseProxy{Rewrite: func(r *httputil.ProxyRequest) {
		r.SetURL(target)
		r.Out.Header.Del(marker)
		if compat {
			r.Out.Header.Set("Accept-Encoding", "identity")
		}
	}, FlushInterval: -1}
	if compat {
		p.ModifyResponse = transform
	}
	return p
}
func handler(target *url.URL) http.Handler {
	plain, adapted := proxy(target, false), proxy(target, true)
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		attempt := uploadtiming.Attempt(r.Header)
		if attempt == "" {
			r.Header.Del(uploadtiming.Header)
		}
		if obs := uploadtiming.Begin(r, attempt); obs != nil && r.URL.Path == "/v1/responses" {
			if r.Body != nil && r.Body != http.NoBody {
				r.Body = obs.Wrap(r.Body)
			}
			defer func() { log.Print(obs.Summary("responses_compat")) }()
		}
		if r.URL.Path != "/v1/responses" {
			// Descendants such as /v1/responses/compact retain their original upstream handler.
			if strings.HasPrefix(r.URL.Path, "/v1/responses/") {
				plain.ServeHTTP(w, r)
				return
			}
			http.NotFound(w, r)
			return
		}
		if r.Method != http.MethodPost || r.Header.Get(marker) != "openrouter-gemini38" {
			plain.ServeHTTP(w, r)
			return
		}
		// NewAPI authenticates before adding its per-model header. Keep CLIProxyAPI authentication intact.
		if r.Header.Get("Authorization") == "" {
			plain.ServeHTTP(w, r)
			return
		}
		body, err := io.ReadAll(http.MaxBytesReader(w, r.Body, 128<<20))
		if err != nil {
			http.Error(w, "request exceeds limit or could not be read", 413)
			return
		}
		obj, err := decode(body)
		if err != nil {
			http.Error(w, "invalid JSON request", 400)
			return
		}
		if obj["model"] != wire {
			r.Body = io.NopCloser(bytes.NewReader(body))
			plain.ServeHTTP(w, r)
			return
		}
		reason, _ := obj["reasoning"].(object)
		if reason == nil {
			reason = object{}
			obj["reasoning"] = reason
		}
		switch reason["effort"] {
		case nil, "", "minimal":
			reason["effort"] = "low"
		case "none":
			reason["effort"] = "medium"
		case "xhigh":
			reason["effort"] = "high"
		}
		for _, input := range parts(obj["input"]) {
			item, ok := input.(object)
			if !ok || item["type"] != "reasoning" || len(parts(item["summary"])) > 0 {
				continue
			}
			var summary []any
			for _, v := range parts(item["content"]) {
				if part, ok := v.(object); ok && part["type"] == "reasoning_text" {
					summary = append(summary, object{"type": "summary_text", "text": part["text"]})
				}
			}
			if len(summary) > 0 {
				item["summary"] = summary
				delete(item, "content")
			}
		}
		body, err = json.Marshal(obj)
		if err != nil {
			http.Error(w, "invalid reasoning request", 400)
			return
		}
		r.Body = io.NopCloser(bytes.NewReader(body))
		r.ContentLength = int64(len(body))
		r.Header.Del("Content-Length")
		adapted.ServeHTTP(w, r)
	})
}
func main() {
	target, err := url.Parse("http://127.0.0.1:8317")
	if err != nil {
		panic(err)
	}
	server := &http.Server{Addr: "127.0.0.1:18318", Handler: handler(target), ReadHeaderTimeout: 10 * time.Second, IdleTimeout: 90 * time.Second}
	if err := server.ListenAndServe(); err != nil && !errors.Is(err, http.ErrServerClosed) {
		log.Fatal(fmt.Errorf("responses listener: %w", err))
	}
}
