package logging

import (
	"context"
	"net/http"
	"os"
	"strings"
	"sync"

	"github.com/MoeForge/moego/json"
	log "github.com/sirupsen/logrus"
)

const maxCodexDispatches = 64

type codexAuditKey struct{}

type codexCall struct {
	Seq    int    `json:"seq"`
	AuthID string `json:"auth_id"`
	Status int    `json:"status"`
}

type codexSummary struct {
	DispatchID string      `json:"dispatch_id"`
	HTTPStatus int         `json:"http_status"`
	Complete   bool        `json:"complete"`
	TotalCalls int         `json:"total_calls"`
	Calls      []codexCall `json:"calls"`
}

// CodexAudit belongs to one inbound HTTP request, including executor retries.
// Only the explicit numeric aliases may appear in its output.
type CodexAudit struct {
	mu                    sync.Mutex
	tag                   string
	aliases               map[string]string
	calls                 []codexCall
	seen, invalid, closed bool
	pending               int
}

func parseCodexAliases(raw string) map[string]string {
	if len(raw) == 0 || len(raw) > 4096 {
		return nil
	}
	aliases := make(map[string]string)
	used := make(map[string]bool)
	for pair := range strings.SplitSeq(raw, ",") {
		index, alias, ok := strings.Cut(pair, "=")
		digits := strings.TrimPrefix(alias, "auth-")
		if !ok || len(index) != 16 || strings.Trim(index, "0123456789abcdef") != "" ||
			digits == alias || len(digits) < 3 || len(digits) > 10 || strings.Trim(digits, "0123456789") != "" ||
			aliases[index] != "" || used[alias] {
			return nil
		}
		aliases[index] = alias
		used[alias] = true
	}
	return aliases
}

// BeginCodexAudit receives the single validated uploadtiming.Attempt after
// the inbound correlation header has been consumed by the server.
func BeginCodexAudit(r *http.Request, tag string) (*http.Request, *CodexAudit) {
	if tag == "" || r.Method != http.MethodPost || (r.URL.Path != "/v1/responses" && r.URL.Path != "/v1/chat/completions") ||
		os.Getenv("APORTO_CODEX_DISPATCH_AUDIT") != "1" || len(tag) != 32 || strings.Trim(tag, "0123456789abcdef") != "" {
		return r, nil
	}
	aliases := parseCodexAliases(os.Getenv("APORTO_CODEX_AUTH_ALIASES"))
	a := &CodexAudit{tag: tag, aliases: aliases, invalid: aliases == nil, calls: make([]codexCall, 0, 2)}
	return r.WithContext(context.WithValue(r.Context(), codexAuditKey{}, a)), a
}

// InheritCodexAudit preserves the request scope when handlers use a new parent.
func InheritCodexAudit(parent, request context.Context) context.Context {
	if a, ok := request.Value(codexAuditKey{}).(*CodexAudit); ok {
		return context.WithValue(parent, codexAuditKey{}, a)
	}
	return parent
}

// CodexAuditFor marks an executor invocation, including a possible zero-call
// rejection. A mixed-provider chain cannot be certified by the Codex observer.
func CodexAuditFor(ctx context.Context, provider string) *CodexAudit {
	if ctx == nil {
		return nil
	}
	a, _ := ctx.Value(codexAuditKey{}).(*CodexAudit)
	if a == nil {
		return nil
	}
	a.mu.Lock()
	defer a.mu.Unlock()
	if provider != "codex" {
		a.invalid = true
		return nil
	}
	a.seen = true
	return a
}

// Start reserves sequence numbers in submission order, after the send budget
// check. A redirect can change authentication, so discard that chain.
func (a *CodexAudit) Start(index string, redirected bool) int {
	a.mu.Lock()
	defer a.mu.Unlock()
	alias := a.aliases[index]
	if a.invalid || a.closed || redirected || alias == "" || len(a.calls) >= maxCodexDispatches {
		a.invalid = true
		return -1
	}
	slot := len(a.calls)
	a.calls = append(a.calls, codexCall{Seq: slot + 1, AuthID: alias})
	a.pending++
	return slot
}

func (a *CodexAudit) End(slot int, resp *http.Response) {
	if slot < 0 {
		return
	}
	a.mu.Lock()
	defer a.mu.Unlock()
	if a.closed {
		return
	}
	if resp != nil {
		a.calls[slot].Status = resp.StatusCode
	}
	a.pending--
}

func (a *CodexAudit) snapshot(status int, canceled bool) (codexSummary, bool) {
	a.mu.Lock()
	defer a.mu.Unlock()
	if a.closed {
		return codexSummary{}, false
	}
	a.closed = true
	a.aliases = nil
	if !a.seen {
		return codexSummary{}, false
	}
	out := codexSummary{DispatchID: a.tag, HTTPStatus: status}
	if !a.invalid && !canceled && a.pending == 0 {
		out.Complete = true
		out.TotalCalls = len(a.calls)
		out.Calls = a.calls
	}
	return out, true
}

// Finish emits one bounded summary. A committed HTTP 200 says nothing about
// the outcome of an SSE stream. A transport status of zero means no response.
func (a *CodexAudit) Finish(status int, canceled bool) {
	out, ok := a.snapshot(status, canceled)
	if !ok {
		return
	}
	if data, err := json.Marshal(out); err == nil {
		log.Infof("codex_dispatch_audit %s", data)
	}
}
