# Aporto CLIProxyAPI

Aporto maintains a CLIProxyAPI fork based on v8.1.8, upstream commit `dbe641f286a489ecb39e3c041c554371e6add864`, together with a small Go adapter for Gemini Flash Responses. The adapter and a portable example of the routing settings are in this directory. [Upstream release](https://github.com/router-for-me/CLIProxyAPI/releases/tag/v8.1.8) · [MIT license](../../LICENSE)

On a Devin channel opted in through the Flash JSON guard, `json_object` validates the complete visible answer as a single JSON object before any content is sent. The same check applies to Chat and Responses, including streams. Invalid generated output uses the existing non-retryable 422 contract.

## GPT reasoning through Devin

Chat accepts `reasoning_effort` and Responses accepts `reasoning.effort`. An explicit level must match the GPT variant in the final request to Devin. Unsupported levels, conflicting selections and payload rules that would change the level produce a request error before dispatch. Requests without an explicit level use the normal model defaults. Responses reports the level confirmed by Devin when available. A separate reasoning-token count is returned only when the provider supplies a valid count, including an explicit zero.

## Build the Aporto server

From a clean checkout on macOS or Windows, use Git and Go 1.26.10 or later.

```sh
go run ./contrib/aporto/build
```

This command builds the server with one generation attempt per request and Devin ping diagnostics enabled. The existing runtime variable `APORTO_CLIPROXY_SINGLE_ATTEMPT` takes precedence over the compiled default. A plain `go build` still uses upstream defaults.

Each invocation stages a new binary under `bin/` and prints the full Git commit, UTC build time, enabled options and SHA-256. It does not install the binary, change routing or restart a service. Compare commits and profile options across machines. Checksums identify individual artifacts and can differ by platform and build time.

### Private deployment settings

Supply these environment variables from the host's private build environment. The values are embedded in the resulting binary. Keep that artifact private. Never supply an API key or the original guard header.

| Variable | Value |
| --- | --- |
| `APORTO_DEVIN_GUARD_SHA256` | Optional on either platform. Lowercase SHA-256 hex digest of the channel marker. Without the digest the channel guard is inactive. |
| `APORTO_DEVIN_DIAGNOSTIC_DIR` | macOS only. Absolute path to the private diagnostic directory, without single quotes. |
| `APORTO_DEVIN_MCP403_CHANNEL_ID` | macOS only. Positive numeric channel ID for MCP diagnostics. |

For a Mac with JSON and MCP diagnostics, set all three variables and run the following command. It fails if any value is missing. The two macOS-only settings must always be supplied together with the digest. Omit them on Windows.

```sh
go run ./contrib/aporto/build -mac-diagnostics
```

To verify a native build without starting the server, run `node --test contrib/aporto/build/build.test.mjs` from the repository root with Node.js 22 or later. Only this integration test needs Node.js. It builds the current command against a temporary local clone of the committed source.

### Devin Carbon tool schemas

A build without a private guard digest leaves tool schemas unchanged even if the gateway sends its marker. To bind just the Carbon tool normalizer at service start, set `APORTO_DEVIN_CARBON_GUARD_SHA256` in the private environment of the target proxy. Supply the lowercase SHA-256 hex digest of the existing trusted gateway marker for that route. Never put the marker itself in this setting. The gateway must strip any client copy and inject a single header. No client changes are needed.

This setting replaces the compiled binding only for tool schema normalization on Devin Gemini 4 Carbon (base, low, medium and high). An empty, invalid or mismatched override disables this transformation. Unset the variable to restore the build setting. JSON output validation and other models keep their compiled settings. Operator payload rules remain final.

For one diagnostic window set `APORTO_DEVIN_CARBON_SCHEMA_DIAGNOSTICS=1` on the service. Compare `build_guard` with the effective `guard` before payload rules. Both use fixed labels.

| Label | Check |
| --- | --- |
| `unconfigured`, `invalid_digest` | Check the selected build or runtime setting. |
| `missing_header`, `invalid_header` | Check gateway injection and forwarding of exactly one nonempty marker. |
| `mismatch` | Check that the selected binding belongs to this gateway route. |
| `matched` | Check the number of changed tools and the remaining hints. |

`changed_tools` counts rewritten tools. `remaining_type_array_hints` counts tools still containing a literal type array pattern. This cheap scan may also match examples. Unsupported schemas remain unchanged. The diagnostic emits only fixed labels and counts. Remove the diagnostic setting after verification.

## Run locally

For a local development server with upstream defaults and the adapter, run from the repository root with Go 1.26.10 or later.

```sh
mkdir -p bin
go build -o bin/cli-proxy-api ./cmd/server
(cd contrib/aporto/responses-compat && go test ./... && go build -o ../../../bin/responses-compat .)
```

To reproduce the macOS arm64 adapter binary from this revision, use Go 1.27.3 and run `go build -trimpath -buildvcs=false -o responses-compat-server .` in `contrib/aporto/responses-compat`.

Create a private configuration. The following command generates a client API key and stores it in the local configuration file. The example enables rotating application logs and leaves debug and request-body logging off.

```sh
mkdir -p "$HOME/.aporto-cliproxy"
chmod 700 "$HOME/.aporto-cliproxy"
(umask 077; set -C; sed \
  -e "s/REPLACE_WITH_CLIENT_API_KEY/$(openssl rand -hex 32)/g" \
  contrib/aporto/config.example.yaml > "$HOME/.aporto-cliproxy/config.yaml")
```

Sign in to the provider you plan to use. To use both providers, run both login commands.

```sh
cfg="$HOME/.aporto-cliproxy/config.yaml"
./bin/cli-proxy-api --config "$cfg" -antigravity-login
./bin/cli-proxy-api --config "$cfg" -codex-login
```

Start the two processes in separate terminals, each opened at the repository root.

```sh
./bin/cli-proxy-api --config "$HOME/.aporto-cliproxy/config.yaml"
```

```sh
./bin/responses-compat
```

## Route gateway requests

| Request path | Local destination | Behavior |
| --- | --- | --- |
| `/v1/responses` | `http://127.0.0.1:18318` | For marked Flash POSTs, the adapter normalizes reasoning in JSON and SSE and returns the public model name. Other requests on this path pass through to the server. |
| `/v1/responses/*` | `http://127.0.0.1:18318` | Forwarded to the original Responses handler. |
| `/v1/chat/completions`, `/v1/models`, other API paths | `http://127.0.0.1:8317` | Handled directly by CLIProxyAPI. |

Configure the gateway to supply the proxy client key in `Authorization: Bearer <key>`. For Flash, map the public model ID `google/gemini-3.8-flash` to the Antigravity model ID `gemini-3.8-flash-tiered`. For a Responses request on this route, set `X-Aporto-Responses-Format: openrouter-gemini38`. The adapter converts summary deltas to `response.reasoning_text.delta` and preserves text deltas. The format header is consumed by the adapter.

Have the trusted gateway strip any client-supplied `X-Aporto-Responses-Format` header before setting it on the selected route. For marked Flash Responses, an omitted or empty `reasoning.effort` selects `low`. Explicit `low`, `medium`, and `high` pass through. The adapter maps `minimal` to `low`, `xhigh` to `high`, and `none` to `medium`.

For `gemini-3.8-flash-tiered`, the proxy configuration defaults the translated Antigravity payload to `LOW` when it has neither a thinking level nor a thinking budget. An explicit level or budget takes precedence. In Chat requests to CLIProxyAPI, pass an explicit level in the top-level `reasoning_effort` field. A gateway accepting OpenRouter-style Chat can map `reasoning.effort` into that field when `reasoning_effort` is absent. In native Gemini requests the lowest supported explicit level for this model is `LOW`. When the client omits a service tier, Antigravity chooses it. Native Gemini requests retain an explicit `serviceTier`.

For the listed text Codex models, the sample adds `service_tier: priority` when the translated payload omits it. In v8.1.8, Chat and Responses can remove explicit `default` or `auto` during translation, so these requests can receive the same default. [Configuration example](config.example.yaml)

## Observing gateway uploads

Set `CLIPROXY_UPLOAD_TIMING=1` on the proxy and its Responses adapter for the
pilot. Enable the corresponding channel/model selector on NewAPI. The adapter
build uses the shared observer from this checkout and Go 1.26.10 or later.

Join `cliproxy_upload_read` records to NewAPI's `cliproxy_upload_timing` by
`attempt`. Only requests with one 32-character lowercase hexadecimal attempt
ID on the three measured POST routes produce receiver records. The ID is a
correlation hint. Use a matching sender record to attribute a request to NewAPI.
The adapter forwards the ID to the local proxy; the proxy removes it before
provider handling. The two stages describe different hops and may have different
body lengths after conversion.

`max_idle_us` is the maximum accumulated time spent inside body reads between
positive byte counts, including the first read and an interrupted final read.
Count attempts crossing 3, 5 and 10 seconds separately for completed, partial
and zero-byte bodies. `below_64k_windows_10s` counts full, non-overlapping
10-second windows of active reading with fewer than 65,536 bytes returned.
An exact boundary at successful completion is excluded. Read times describe
delivery to the application, not packet arrival. The handler-exit snapshot can
be incomplete after cancellation or an early response. Neither reads nor
generation are interrupted by the observer.

## Auditing Codex HTTP dispatches

The audit is off by default. It covers tagged POST requests to `/v1/responses`
and `/v1/chat/completions`, including SSE. It leaves retry policy, routing and
billing unchanged. Use it on a trusted gateway route for a limited test window.

1. In NewAPI, select the test channel with `CLIPROXY_UPLOAD_TIMING_CHANNEL`
   and optionally narrow it with `CLIPROXY_UPLOAD_TIMING_MODEL`. The gateway
   removes client-supplied values and generates one `X-Aporto-Upload-Attempt`
   per proxy call. Verify that there is exactly one matching gateway event.
   The header alone cannot authenticate its sender.
2. On each proxy host, map the local Codex `auth_index` values to distinct
   registry aliases. Keep the mapping on the host. Use 16 lowercase hex digits,
   an equals sign and `auth-` followed by 3 to 10 digits. Separate entries with
   commas, without spaces. Use different aliases for different authorizations,
   including those on different machines. Recheck the mapping after rotation.
3. Supply both variables to the **running server's startup environment** on
   macOS or Windows. These are runtime settings. The following values are
   synthetic. The proxy's separate `CLIPROXY_UPLOAD_TIMING` flag is optional.

   ```text
   APORTO_CODEX_AUTH_ALIASES=0123456789abcdef=auth-001,fedcba9876543210=auth-002
   APORTO_CODEX_DISPATCH_AUDIT=1
   ```

4. Read the single `codex_dispatch_audit` JSON summary at info level on
   handler exit. Join `dispatch_id` to NewAPI's `cliproxy_upload_timing.attempt`.
   Include the machine, revision and registry snapshot from the deployment
   record when reconciling attempts. Keep raw logs private.
5. To disable, remove both proxy settings and restore the gateway selectors.
   Restart affected processes with their original environments. Verify that
   tagged calls no longer produce audit summaries.

For a complete summary, `total_calls` counts HTTP transport invocations.
Each item in `calls` gives the submission order (`seq`, starting at 1), the
local alias (`auth_id`) and the HTTP response status (`status`, 0 if no
response was observed). A retry without compression can reuse the same
alias. A Codex rejection before dispatch can produce an empty array.
`http_status` is the downstream HTTP status and cannot prove SSE completion.
An invocation does not prove delivery, token usage or payment.

Treat missing or duplicate events as unknown. Requests that never reach
the Codex usage reporter have no summary. Invalid or missing mappings,
unmapped dispatches, redirects, mixed providers, cancellation, pending
calls or more than 64 calls give `complete=false` and suppress all call
details. Ignore counts in incomplete summaries. WebSocket traffic and
replays internal to a single transport invocation are outside this scope.
