# Claude dialog account verification

The protected routes are intended for the NewAPI #337 pilot. Normal endpoints stay unchanged. Do not send customer traffic until the gateway and the proxy are both staged and the owner has approved the pilot.

An operator independently enrolls the same account on each side. The proxy setting `APORTO_CLAUDE_ACCOUNT_SHA256` contains the lowercase hex SHA-256 digest of the canonical lowercase UUID obtained from a verified Claude profile. A generated or cached account UUID cannot establish that identity. Do not use a setup credential or expose the OAuth token, UUID or profile in logs. Changing the account requires re-enrollment and does not migrate earlier dialogs.

The gateway sends its expected digest in `X-Aporto-Claude-Account` on authenticated POST requests to `/v1/owned/chat/completions`, `/v1/owned/messages` or `/v1/owned/responses`. The digest is an enrollment check, never a substitute for API authentication. Use a dedicated authenticated HTTPS endpoint, a trusted gateway, local Claude execution and no external interceptors or request logging. Protect ordinary API access separately. Misconfigured reverse proxies must never rewrite an owned route to the standard API.

The ingress removes the header and carries the checked value in the request context. The manager rejects Home and non-Claude or mixed providers. Immediately before each Claude send, the executor checks the effective destination and bearer token and requests the profile with that credential. It never trusts a synthetic UUID. Profile failure, account mismatch, ambiguous authorization or redirected delivery cannot authorize a different recipient. No verified profile is cached. This adds a profile request per attempt and may make the channel unavailable when profile access is restricted.

Local tests use synthetic credentials, fake profiles and an in-memory upstream.

```sh
go test -race -count=1 -run '^Test(ClaudeDialogAccount|DialogAccountRoutes)$' ./internal/runtime/executor ./internal/api
go build -o /tmp/roxy-verify ./cmd/server
```
