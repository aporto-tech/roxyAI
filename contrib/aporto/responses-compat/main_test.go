package main

import (
	"bytes"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"testing"
	"time"
)

func TestResponseContentAndSignature(t *testing.T) {
	data := []byte(`{"type":"response.completed","response":{"status":"completed","model":"gemini-3.8-flash-tiered","output":[{"id":"r","type":"reasoning","summary":[{"type":"summary_text","text":"published"}],"encrypted_content":"opaque"},{"type":"function_call","arguments":"{}","call_id":"c"}]}}`)
	obj, _ := decode(data)
	mapEvent(obj)
	r := obj["response"].(object)
	items := parts(r["output"])
	why := items[0].(object)
	if r["model"] != model || why["encrypted_content"] != "opaque" || len(parts(why["summary"])) != 0 || parts(why["content"])[0].(object)["type"] != "reasoning_text" || parts(why["content"])[0].(object)["text"] != "published" || items[1].(object)["call_id"] != "c" {
		t.Fatal("reasoning content, signature or tool contract broken")
	}
}
func TestFramesKeepIndexesAndFlushBeforeCompletion(t *testing.T) {
	prev := ": heartbeat\r\n\r\n"
	next := "id: e1\r\nevent: response.reasoning_summary_text.delta\r\ndata: {\"type\":\"response.reasoning_summary_text.delta\",\r\ndata: \"item_id\":\"r\",\"output_index\":3,\"summary_index\":2,\"sequence_number\":9,\"delta\":\"published\"}\r\n\r\n"
	var frames bytes.Buffer
	if err := streamSSE(&frames, strings.NewReader(prev+next)); err != nil {
		t.Fatal(err)
	}
	for _, s := range []string{": heartbeat\n\n", "id: e1\n", "event: response.reasoning_text.delta\n", `"content_index":2`, `"output_index":3`, `"item_id":"r"`, `"sequence_number":9`} {
		if !strings.Contains(frames.String(), s) {
			t.Fatalf("missing %q", s)
		}
	}
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/event-stream")
		w.WriteHeader(200)
		io.WriteString(w, next)
		w.(http.Flusher).Flush()
		<-r.Context().Done()
	}))
	defer upstream.Close()
	target, _ := url.Parse(upstream.URL)
	front := httptest.NewServer(handler(target))
	defer front.Close()
	req, _ := http.NewRequest("POST", front.URL+"/v1/responses", strings.NewReader(`{"model":"gemini-3.8-flash-tiered"}`))
	req.Header.Set(marker, "openrouter-gemini38")
	req.Header.Set("Authorization", "Bearer example")
	client := http.Client{Timeout: 2 * time.Second}
	resp, err := client.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	b := make([]byte, 16)
	if _, err := io.ReadFull(resp.Body, b); err != nil {
		t.Fatal(err)
	}
}
func TestRequestRoutingAndRoundTrip(t *testing.T) {
	t.Setenv("CLIPROXY_UPLOAD_TIMING", "1")
	const attempt = "0123456789abcdef0123456789abcdef"
	for _, tc := range []struct {
		name      string
		m         string
		flag      bool
		reasoning object
		want      string
	}{
		{"absent-reasoning", wire, true, nil, "low"},
		{"absent-effort", wire, true, object{}, "low"},
		{"empty-effort", wire, true, object{"effort": ""}, "low"},
		{"low", wire, true, object{"effort": "low"}, "low"},
		{"medium", wire, true, object{"effort": "medium"}, "medium"},
		{"high", wire, true, object{"effort": "high"}, "high"},
		{"xhigh", wire, true, object{"effort": "xhigh"}, "high"},
		{"minimal", wire, true, object{"effort": "minimal"}, "low"},
		{"none", wire, true, object{"effort": "none"}, "medium"},
		{"unmarked", wire, false, nil, ""},
		{"other-model", "another", true, nil, ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			raw := object{"model": tc.m, "input": []any{object{"type": "reasoning", "id": "r", "encrypted_content": "opaque", "content": []any{object{"type": "reasoning_text", "text": "public"}}}}, "extra": json.Number("9007199254740993")}
			if tc.reasoning != nil {
				raw["reasoning"] = tc.reasoning
			}
			body, _ := json.Marshal(raw)
			upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if r.Header.Get("X-Aporto-Upload-Attempt") != attempt {
					t.Error("lost upload correlation")
				}
				b, _ := io.ReadAll(r.Body)
				if r.Header.Get(marker) != "" || r.Header.Get("Authorization") != "Bearer example" {
					t.Error("auth or routing marker")
				}
				if tc.want == "" {
					if !bytes.Equal(b, body) {
						t.Error("passthrough changed request")
					}
				} else {
					ob, _ := decode(b)
					if ob["reasoning"].(object)["effort"] != tc.want || ob["extra"] != json.Number("9007199254740993") {
						t.Error("effort or number")
					}
					item := parts(ob["input"])[0].(object)
					if item["encrypted_content"] != "opaque" || parts(item["summary"])[0].(object)["text"] != "public" {
						t.Error("replay")
					}
				}
				w.Header().Set("Content-Type", "application/json")
				io.WriteString(w, "{\"model\":\"original\",\"output\":[]}")
			}))
			defer upstream.Close()
			target, _ := url.Parse(upstream.URL)
			req := httptest.NewRequest("POST", "/v1/responses", bytes.NewReader(body))
			req.Header.Set("X-Aporto-Upload-Attempt", attempt)
			req.Header.Set("Authorization", "Bearer example")
			if tc.flag {
				req.Header.Set(marker, "openrouter-gemini38")
			}
			w := httptest.NewRecorder()
			handler(target).ServeHTTP(w, req)
			res, _ := decode(w.Body.Bytes())
			wantModel := "original"
			if tc.want != "" {
				wantModel = model
			}
			if w.Code != 200 || res["model"] != wantModel {
				t.Fatal("result", w.Code, res)
			}
		})
	}
}
