# Aporto CLIProxyAPI

Aporto runs the upstream CLIProxyAPI v8.1.8 server together with a small Go adapter for Gemini Flash Responses. The server source in this revision matches upstream commit `dbe641f286a489ecb39e3c041c554371e6add864`. The adapter and a portable example of the routing settings are in this directory. [Upstream release](https://github.com/router-for-me/CLIProxyAPI/releases/tag/v8.1.8) · [MIT license](../../LICENSE)

## Run locally

From the repository root, build the server and the adapter with Go 1.26.10 or later.

```sh
mkdir -p bin
go build -o bin/cli-proxy-api ./cmd/server
(cd contrib/aporto/responses-compat && go test ./... && go build -o ../../../bin/responses-compat .)
```

Create a private configuration. The following command generates a client API key and a separate routing marker. Both stay in the local file.

```sh
mkdir -p "$HOME/.aporto-cliproxy"
chmod 700 "$HOME/.aporto-cliproxy"
(umask 077; set -C; sed \
  -e "s/REPLACE_WITH_CLIENT_API_KEY/$(openssl rand -hex 32)/g" \
  -e "s/REPLACE_WITH_CHANNEL_PROFILE/$(openssl rand -hex 32)/g" \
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

The configuration requests priority for Antigravity calls tagged with `X-Aporto-Channel-Profile`. Have the trusted gateway strip any client-supplied copies of both Aporto headers before setting them according to the selected route. Use the routing marker from the generated config as the profile header value. CLIProxyAPI translates incoming formats, including Chat and Responses, to the Antigravity payload. The rule sets native `serviceTier: SERVICE_TIER_PRIORITY` and removes `service_tier`. The field requests a tier. Provider scheduling and any latency benefit require separate measurement.

For the listed text Codex models, the sample adds `service_tier: priority` when the translated payload omits it. In v8.1.8, Chat and Responses can remove explicit `default` or `auto` during translation, so these requests can receive the same default. [Configuration example](config.example.yaml)
