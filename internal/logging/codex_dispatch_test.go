package logging

import (
	"context"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"

	"github.com/stretchr/testify/require"
)

const (
	auditTag     = "1234567890abcdef1234567890abcdef"
	auditIndex   = "fedcba0987654321"
	auditAliases = auditIndex + "=auth-001,0123456789abcdef=auth-002"
)

func newTestAudit(t *testing.T) *CodexAudit {
	t.Helper()
	t.Setenv("APORTO_CODEX_DISPATCH_AUDIT", "1")
	t.Setenv("APORTO_CODEX_AUTH_ALIASES", auditAliases)
	req, a := BeginCodexAudit(httptest.NewRequest(http.MethodPost, "/v1/responses", nil), auditTag)
	require.NotNil(t, a)
	parent := InheritCodexAudit(context.Background(), req.Context())
	require.Same(t, a, CodexAuditFor(parent, "codex"))
	return a
}

func TestCodexDispatchScope(t *testing.T) {
	for _, tc := range []struct {
		enable, method, path, tag string
	}{
		{"", "POST", "/v1/responses", auditTag},
		{"true", "POST", "/v1/responses", auditTag},
		{"1", "GET", "/v1/responses", auditTag},
		{"1", "POST", "/v1/messages", auditTag},
		{"1", "POST", "/v1/responses", ""},
		{"1", "POST", "/v1/responses", strings.ToUpper(auditTag)},
	} {
		t.Setenv("APORTO_CODEX_DISPATCH_AUDIT", tc.enable)
		r := httptest.NewRequest(tc.method, tc.path, nil)
		got, j := BeginCodexAudit(r, tc.tag)
		require.Same(t, r, got)
		require.Nil(t, j)
	}
	t.Setenv("APORTO_CODEX_DISPATCH_AUDIT", "1")
	r, j := BeginCodexAudit(httptest.NewRequest("POST", "/v1/chat/completions", nil), auditTag)
	require.NotNil(t, j)
	require.Nil(t, CodexAuditFor(r.Context(), "other"))
	_, emit := j.snapshot(200, false)
	require.False(t, emit)
}

func TestCodexDispatchAliasValidation(t *testing.T) {
	for _, raw := range []string{
		"", "a=auth-001", auditIndex + "=email@example.invalid",
		auditIndex + "=auth-1", auditIndex + "=auth-001\n",
		auditAliases + "," + auditIndex + "=auth-003",
		auditAliases + ",aaaaaaaaaaaaaaaa=auth-002", strings.Repeat("a", 4097),
	} {
		require.Nil(t, parseCodexAliases(raw))
	}
	require.Len(t, parseCodexAliases(auditAliases), 2)
}

func TestCodexDispatchIncomplete(t *testing.T) {
	for _, scenario := range []string{"missing", "unknown", "redirect", "overflow", "pending", "canceled", "mixed"} {
		t.Run(scenario, func(t *testing.T) {
			a := newTestAudit(t)
			a.End(a.Start(auditIndex, false), &http.Response{StatusCode: 503})
			switch scenario {
			case "missing":
				a.aliases = nil
				a.Start(auditIndex, false)
			case "unknown":
				a.Start("unmapped", false)
			case "redirect":
				a.Start(auditIndex, true)
			case "overflow":
				for range maxCodexDispatches {
					a.End(a.Start(auditIndex, false), nil)
				}
			case "pending":
				a.Start(auditIndex, false)
			case "mixed":
				CodexAuditFor(context.WithValue(t.Context(), codexAuditKey{}, a), "other")
			}
			out, emit := a.snapshot(200, scenario == "canceled")
			require.True(t, emit)
			require.False(t, out.Complete)
			require.Nil(t, out.Calls)
			require.Zero(t, out.TotalCalls)
			_, emit = a.snapshot(200, false)
			require.False(t, emit)
		})
	}
}

func TestCodexDispatchConcurrent(t *testing.T) {
	a, b := newTestAudit(t), newTestAudit(t)
	first := a.Start(auditIndex, false)
	var group sync.WaitGroup
	for range maxCodexDispatches - 1 {
		group.Go(func() { a.End(a.Start("0123456789abcdef", false), &http.Response{StatusCode: 200}) })
	}
	group.Wait()
	a.End(first, nil)
	out, emit := a.snapshot(200, false)
	require.True(t, emit && out.Complete)
	require.Len(t, out.Calls, maxCodexDispatches)
	require.Equal(t, codexCall{Seq: 1, AuthID: "auth-001", Status: 0}, out.Calls[0])
	for i, c := range out.Calls[1:] {
		require.Equal(t, codexCall{Seq: i + 2, AuthID: "auth-002", Status: 200}, c)
	}
	other, emit := b.snapshot(400, false)
	require.True(t, emit && other.Complete)
	require.Empty(t, other.Calls)
}
