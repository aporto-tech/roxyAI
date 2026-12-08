# Aporto CLIProxyAPI

Aporto maintains a CLIProxyAPI fork based on v8.1.8, upstream commit `dbe641f286a489ecb39e3c041c554371e6add864`, together with a small Go adapter for Gemini Flash Responses. The adapter and a portable example of the routing settings are in this directory. [Upstream release](https://github.com/router-for-me/CLIProxyAPI/releases/tag/v8.1.8) · [MIT license](../../LICENSE)

On a Devin channel opted in through the Flash JSON guard, `json_object` validates the complete visible answer as a single JSON object before any content is sent. The same check applies to Chat and Responses, including streams. Invalid generated output uses the existing non-retryable 422 contract.

## GPT reasoning through Devin

Chat accepts `reasoning_effort` and Responses accepts `reasoning.effort`. An explicit level must match the GPT variant in the final request to Devin. Unsupported levels, conflicting selections and payload rules that would change the level produce a request error before dispatch. Requests without an explicit level use the normal model defaults. Responses reports the level confirmed by Devin when available. A separate reasoning-token count is returned only when the provider supplies a valid count, including an explicit zero.

The server supports enforcing one generation attempt per request. To make that the build default, pass `-ldflags="-X github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/executor.defaultSingleAttempt=1"` to `go build`. Deployment-specific diagnostic settings are supplied privately.

## Run locally

From the repository root, build the server and the adapter with Go 1.26.10 or later.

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
