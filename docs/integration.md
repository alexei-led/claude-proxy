# User guide

**Using a ChatGPT subscription?** Start with the [subscription quickstart](chatgpt-plan.md) for sign-in, a complete profile and a first GPT turn. This guide covers native providers and automatic routing.

Configure Claude Code with an automatically started per-profile local proxy, or use manual mode when needed.
This recipe also prepares an optional mixed model-router profile.
The proxy does not require the Mod for direct native model selection.
No extra launcher is required.

Read [release readiness](verification.md#release-readiness) before a real session.

CAUTION: Authorize every destination before use.
The selected provider receives conversation history. GPT turns use the translated history described in the subscription quickstart.

## 1. Install the proxy and prepare the client

Homebrew is the default installation method:

```sh
brew install alexei-led/tap/claude-proxy
```

If your Homebrew version requests third-party trust, trust only this formula:

```sh
brew tap alexei-led/tap
brew trust --formula alexei-led/tap/claude-proxy
brew install alexei-led/tap/claude-proxy
```

The trust command permits Homebrew to load this formula's Ruby code.
Older Homebrew versions without that command do not need it.

The formula installs a prebuilt macOS/Linux binary for ARM64 or AMD64.
Installation creates no configuration, credentials or service and starts nothing at install or login. `run` starts a managed broker only when invoked.
The commands below use `claude-proxy` from PATH.

[Direct binaries](https://github.com/alexei-led/claude-proxy/releases) and
[source builds](../CONTRIBUTING.md#build-and-tests) are alternatives.
For a source build, use `bin/claude-proxy` at the command paths below.

1. Install Claude Code through its public instructions.
2. For automatic routing, install model-router through its public instructions.
3. Select the account's existing Claude Code configuration directory.
4. Keep its saved OAuth login unchanged.
5. Use native Anthropic mode.
6. Resolve conflicting API-key helpers, inherited provider configuration and managed policies.
7. Do not bypass a policy to enable the proxy.

| Example                                            | Purpose                                                         |
| -------------------------------------------------- | --------------------------------------------------------------- |
| [personal.json](../examples/personal.json)         | Direct Anthropic subscription and separately declared providers |
| [work.json](../examples/work.json)                 | Company endpoint placeholder and independent provider keys      |
| [synthetic.json](../examples/synthetic.json)       | Anthropic subscription and a Synthetic plan with a [quota reading](quota.md) |
| [model-proxy-router.json](../examples/model-proxy-router.json) | Two native models and explicit tier routes                     |

Make sure that every endpoint and model ID matches an authorized destination.
The company hostname is an unresolvable placeholder.
Remove unauthorized destinations from both the proxy and mixed router profile.

Hosted metadata comes from inspected router presets, not fresh provider measurements.
The example uses DeepSeek Flash at low/high effort and Opus at xhigh.
The strengths and tier assignments are starting policies, not benchmark results.
DeepSeek prices are peak API rates; subscription estimates are not cash charges.

The example disables activity/subagent routing and cache-cost assumptions.
It does not disable upstream caches or remove cache markers.

The DeepSeek ID includes a `[1m]` client metadata hint.
Claude Code 2.1.314 used that hint for a 1M context window and sent the bare ID over HTTP.
Without the hint, that client assumed 200K for these third-party models.
This observation does not prove successful inference with a full 1M-token history.
The proxy catalog still contains only native IDs, without hints.

### Optional classifier configuration

This section applies only to automatic model-router routing.
The example retains model-router's default Jev classifier. Configure its existing plugin key before automatic routing, or select another classifier explicitly in this profile.
Classifier overrides in another router profile do not carry over.
No local classifier server is required. If you choose Ollama yourself, prepare its server and model separately.
The proxy does not handle model-router classifier requests or credentials. For Claude Code permission checks on non-Claude routes, see [Auto Mode tool review](configuration.md#auto-mode-tool-review).

## 2. Select the profile

For personal:

```sh
proxy_profile=personal
```

For work, select its existing Claude Code configuration directory:

```sh
proxy_profile=work
export CLAUDE_CONFIG_DIR=/path/to/existing/work-profile
```

Make sure that the directory belongs to the intended account.
Run this selection block in each terminal used by this procedure:

```bash
: "${proxy_profile:?Select personal or work first}"
config_root="${XDG_CONFIG_HOME:-$HOME/.config}/claude-proxy"
case "$proxy_profile" in
  personal) proxy_base_url=http://127.0.0.1:43171 ;;
  work)
    : "${CLAUDE_CONFIG_DIR:?Select the existing work Claude Code config directory}"
    proxy_base_url=http://127.0.0.1:43172
    ;;
  *) printf 'Unknown proxy profile. Stop.\n' >&2; exit 1 ;;
esac
proxy_config="$config_root/$proxy_profile.json"
proxy_token_file="$config_root/secrets/$proxy_profile-access.key"
claude_dir="${CLAUDE_CONFIG_DIR:-$HOME/.claude}"
```

The block uses the example listeners and token filenames.
If you change those values, update the block to match.
Keep the listener loopback-only.

## 3. Prepare private configuration

Homebrew installs only the binary, not sample configuration.
Fetch the public version-1 schema examples into a fresh directory:

```bash
examples_dir=$(mktemp -d "${TMPDIR:-/tmp}/claude-proxy-examples.XXXXXX")
(
  set -eu
  for file in personal.json work.json model-proxy-router.json; do
    curl --fail --silent --show-error --location \
      "https://raw.githubusercontent.com/alexei-led/claude-proxy/v0.1.5/examples/$file" \
      --output "$examples_dir/$file"
  done
)
```

These examples are pinned to the v0.1.5 managed-lifecycle examples.
For a source checkout, use `examples_dir="$PWD/examples"` instead.
Review the downloaded files before copying them into your private directory.

Run this copy operation after selecting the profile.

It stops if a destination exists, including a dangling symlink.

```bash
(
  set -eu
  umask 077
  mkdir -p "$config_root/secrets" "$claude_dir"
  if test -e "$proxy_config" || test -L "$proxy_config"; then
    printf 'Selected proxy configuration already exists. Stop.\n' >&2
    exit 1
  fi
  if test -e "$claude_dir/model-proxy-router.json" || test -L "$claude_dir/model-proxy-router.json"; then
    printf 'Selected router profile already exists. Stop.\n' >&2
    exit 1
  fi
  cp -n "$examples_dir/$proxy_profile.json" "$proxy_config"
  cp -n "$examples_dir/model-proxy-router.json" "$claude_dir/model-proxy-router.json"
)
```

The selected profile supplies its configuration, token path and listener.
Do not combine values from different profiles.

Generate only the selected local token:

```sh
(
  set -eu
  umask 077
  set -C
  openssl rand -hex 32 > "$proxy_token_file"
)
```

The command refuses to overwrite an existing token.
Save provider-issued keys in the referenced private files.
Do not generate substitute provider keys or put keys in the router profile.

Use the [private-file rules](configuration.md#private-files).
The proxy reads only this configuration's referenced secrets.
It does not read Claude OAuth stores.

## 4. Choose automatic or manual startup

For normal sessions, skip the manual server and catalog commands below and use `run` from another shell with the selected account directory:

```sh
claude-proxy run --config "$proxy_config" -- claude --model 'deepseek-flash[1m]'
```

The first session starts its broker if none is registered; later sessions with the same configuration and executable reuse it. A matching registered manual server is reused too, without enabling automatic shutdown. Personal and work configurations remain separate. Agents waiting for input or tools keep their registration. Five minutes after all clients and requests finish, the example broker exits.

In the default mode, a Homebrew upgrade is used by the next new session. Existing sessions keep their old generation until they exit. This does not run package upgrades automatically. Managed policy still applies and saved OAuth is unchanged.

Inspect or stop the current generation without starting one:

```sh
claude-proxy status --config "$proxy_config"
claude-proxy stop --config "$proxy_config"
```

Stop refuses if clients or requests remain. Detached clients need their own registration; automatic process discovery is not supported.

### Opt-in fixed managed endpoint

Use this mode if you need the same managed client to survive a planned configuration change. Set `"managed_fixed_endpoint": true` in the configuration's `runtime` object. Give personal and work separate `listen` ports and local tokens. Start with `run` as above. Clients already using an ephemeral port must relaunch once to move to the fixed endpoint.

1. Wait until no request is active. Leave registered clients open.
2. Edit the configuration or static provider keys. Keep the fixed setting, profile, address, local token, router provider, model IDs and [request compatibility](configuration.md#fixed-managed-endpoint-and-planned-restart).
3. Validate and apply the edit:

   ```sh
   claude-proxy --config "$proxy_config" --check
   claude-proxy restart --config "$proxy_config"
   ```

4. After `restart` returns broker information successfully, send the next request from the same client. If restart reports an active request, wait for that request to finish or cancel it in the client before trying again. A [quota read](quota.md) can also cause this for up to 3 seconds. The broker does not replay it. If restart refuses the edit, `status` still reports the serving snapshot. If the control connection fails during restart, check `status` before trying again.

This command is only an in-process configuration reload. It holds the listener open and does not replace the binary, recover a crashed broker or resume an interrupted stream. To change the binary, local token or fixed address, exit all clients before stopping the broker and relaunch them with `run` after the change. If the broker dies or its ownership cannot be verified, do not send the retained token to that address from an old client. A listening port alone is not proof of ownership. `connect` verifies ownership only when it starts a client. It does not protect a client that is already running.

### Manual server alternative

Run these commands in the first terminal:

```sh
claude-proxy --config "$proxy_config" --check
claude-proxy --config "$proxy_config"
```

The first command performs local validation only.
Wait for the `ready` record from the second command.
Keep the process in the foreground. Logs are readable, with terminal-only color (`NO_COLOR` disables it). The startup line shows the configured address and manual mode with auto-close off. This server is discoverable by `run`; it does not exit when clients close. Older foreground servers need one restart after upgrading to gain discovery.

## 5. Inspect the catalog

Repeat the profile selection in another terminal.
Then run this catalog operation:

```bash
(
  set -eu
  umask 077
  temporary=$(mktemp -d "${TMPDIR:-/tmp}/claude-proxy-catalog.XXXXXX")
  trap 'rm -rf -- "$temporary"' EXIT
  header_file="$temporary/header"
  catalog_file="$temporary/catalog"
  token=$(cat "$proxy_token_file")
  token=${token%$'\r'}
  printf 'X-Claude-Proxy-Key: %s\n' "$token" > "$header_file"
  status=$(curl --noproxy '*' --proto '=http' --connect-timeout 2 --max-time 5 \
    --fail --silent --show-error --header "@$header_file" \
    --output "$catalog_file" --write-out '%{http_code}' \
    "$proxy_base_url/v1/models?limit=1000")
  if [ "$status" != 200 ]; then
    printf 'Expected HTTP 200 from the local catalog. Stop and inspect settings.\n' >&2
    exit 1
  fi
  cat "$catalog_file"
)
```

The operation keeps the token out of curl's arguments.
It disables ambient HTTP proxies, permits only HTTP and rejects non-200 responses.
It does not follow redirects or send OAuth.
The temporary header file is removed on exit.

Compare the mixed profile's `models.*.id` with the catalog's `data.*.id`.
For the `[1m]` metadata suffix, compare the bare native ID.
Make sure that every resulting ID exists in that catalog.
Do not add hints to the proxy catalog or expect the proxy to remove them.
Extra catalog models do not create router routes.
Catalog success does not prove provider access or OAuth compatibility.

## 6. Start the opted-in session

For automatic broker startup and reuse:

```sh
claude-proxy run --config "$proxy_config" -- claude --model 'deepseek-flash[1m]'
```

For an already running manual server, you can also use:

```sh
claude-proxy connect --config "$proxy_config" -- claude --model 'deepseek-flash[1m]'
```

`connect` sends the local token only to a server registered for the same configuration, credentials, executable and `listen` address.
It rejects any other listener. Start the server with the same installed binary.
It checks the local catalog without sending OAuth or contacting upstreams.
It sets the URL, local header and `CLAUDE_ROUTER_PROVIDER` from the proxy configuration only for the child. The default is `model-proxy`; see [router profile selection](configuration.md#router-profile-selection) to choose another profile.
It replaces its process with the explicit command, preserving terminal signals and exit status.
It neither starts the server nor changes login or configuration files.

Remove conflicting base URLs, cloud-backend flags, explicit OAuth-token overrides and reserved custom headers first.
Direct API-key environment overrides are removed only from the child.
The helper rejects connection/profile and API-key-helper overrides found in explicit `--settings` arguments.
File checks are a startup diagnostic, not a sandbox against another same-user writer changing the file later.

On macOS, `run` and `connect` check Claude Code managed preferences before starting a broker or sending the catalog request.
The per-user `com.anthropic.claudecode.plist` in `/Library/Managed Preferences/<user>/` takes precedence over the device copy in `/Library/Managed Preferences/`.
Only a missing per-user file permits the device fallback. An unreadable or invalid authoritative file stops the launch.
The check looks only at `env.ANTHROPIC_BASE_URL`. A set value stops an ephemeral `run` because the broker chooses its port at startup.
For a fixed-endpoint `run` or for `connect`, a set value must match the configured proxy URL exactly. An empty value is not a match.
If the check stops launch, ask your macOS administrator to review the managed preferences and approve the proxy route.
The helper does not change managed preferences or show their values.

The macOS check recognizes `claude` (including paths ending in `/claude`) and versioned executables in `.local/share/claude/versions/`.
It also recognizes `node` or `bun` followed by a path to `@anthropic-ai/claude-code/cli-wrapper.cjs` or `@anthropic-ai/claude-code/cli.js`.
The script path can follow `--`. The check does not interpret other interpreter options.
It does not inspect shell commands, aliases, renamed executables or package runners. Other clients and operating systems skip this check.
The check does not certify the client's effective settings. Review other user, project and managed overrides with the administrator.
Make sure that the actual route is correct during acceptance.

For manual process-local setup without the helper:

Use `CLAUDE_ROUTER_PROVIDER=model-proxy` for the default profile, or the `router_provider` from your proxy configuration for another profile.
The default selects `model-proxy-router.json` inside `CLAUDE_CONFIG_DIR`.
If `CLAUDE_CONFIG_DIR` is unset, the directory is `~/.claude`.
It is not a file path.
The default provider uses `router.json`.
Unknown provider names need a complete profile and do not select the default.
Without the Mod installed, `CLAUDE_ROUTER_PROVIDER` has no effect.
Select a configured native ID directly in that case.

CAUTION: Do not put the local token in `ANTHROPIC_API_KEY` or `ANTHROPIC_AUTH_TOKEN`.
Those variables can replace subscription authentication.

Use a profile without a conflicting API-key helper.
Run the session only after account and destination approval:

```bash
(
  set -eu
  headers=${ANTHROPIC_CUSTOM_HEADERS:-}
  if printf '%s\n' "$headers" |
    grep -Eiq '^[[:space:]]*(x-claude-proxy-key|authorization|x-api-key|proxy-authorization|cookie)[[:space:]]*:'
  then
    printf 'Remove conflicting reserved custom headers before starting.\n' >&2
    exit 1
  fi
  token=$(cat "$proxy_token_file")
  token=${token%$'\r'}
  unset ANTHROPIC_API_KEY ANTHROPIC_AUTH_TOKEN
  export ANTHROPIC_BASE_URL="$proxy_base_url"
  export ANTHROPIC_CUSTOM_HEADERS="${headers:+$headers$'\n'}X-Claude-Proxy-Key: $token"
  export CLAUDE_ROUTER_PROVIDER=model-proxy
  claude --model 'deepseek-flash[1m]'
)
```

The subshell preserves unrelated custom headers and rejects reserved credential headers.
Claude Code retains responsibility for saved OAuth.
See [authentication](configuration.md#authentication) for each outbound credential mode.

Open `/router` and make sure that the selected profile and routing state are correct.
Use a configured native model ID for the initial model.
Do not use `model-proxy` or a router-internal alias as an API model ID.

The native model picker is not the router's inventory.
Documented discovery limits can hide non-Claude IDs or skip custom-header-only discovery.
Do not rename models or replace OAuth to bypass those limits.

## Stop and rollback

1. Exit the opted-in Claude Code session.
2. Managed brokers close after their last client and the configured idle window. To close an already idle current broker sooner, use `claude-proxy stop --config "$proxy_config"`. Stop a manually started foreground server with Ctrl-C or SIGTERM.
3. Start the normal client command with its original connection configuration and router profile.
4. If you exported variables elsewhere, restore their previous values first.

The subshell changes end with the session.
No global configuration, saved login or existing profile file is overwritten.
A stopped proxy causes opted-in requests to fail without fallback.

CAUTION: Rollback cannot retract history already sent or provider charges already incurred.

## Troubleshooting

| Symptom                            | Action                                                                                              |
| ---------------------------------- | --------------------------------------------------------------------------------------------------- |
| Local 401                          | Make sure that the local key matches the profile and an OAuth route receives its Bearer value       |
| `OpenAI rejected the Codex credential` | Sign in again with `codex login` for the `codex_home` of the profile, or with Pi. `/login` in Claude Code does not change this credential |
| Local 403                          | Use the configured Host/port and remove browser-origin headers                                      |
| Local 404                          | Use an exact configured native ID and an available path                                             |
| Local 415                          | Use JSON and an uncompressed request body                                                           |
| Router unavailable                 | Make sure that the provider identifier, configuration directory, profile and classifier are correct |
| Catalog model never selected       | Add its metadata and rules to the mixed router profile                                              |
| Upstream rejects history or effort | Exclude that provider combination until approved acceptance succeeds                                |
| No matching registration           | The installed binary checks its own generation. Older/manual servers may still be alive; an occupied configured address is not verified as the same proxy. Restart an old manual server only when its clients can be interrupted. |
| Connection failure                 | Examine the endpoint, system TLS trust and network access                                           |
| Uncertain savings                  | Do not treat router estimates as provider invoices                                                  |

### Catalog works, but the conversation stalls

The catalog request checks the local connection. It does not show where Claude Code sends Messages requests.
Claude Code 2.1.332 on macOS can use a managed base URL instead of the URL from the launcher.
If the launcher reports a managed preference error, do not bypass the policy. Ask your macOS administrator to review it.

For an already running session, run `status` before and after an approved test turn:

```sh
claude-proxy status --config "$proxy_config"
```

Compare `stats.since` to make sure both snapshots cover the same server start or fixed-endpoint restart.
Use `stats.active_requests` to check for requests still in progress. `stats.routes[].requests` counts completed requests for that route.

- No increase for `stats.routes[]` entries with `path: "messages"`, after requests finish, means no Messages request completed on this proxy in that interval.
  A catalog or token-count request does not count. Check the client route and managed preferences before investigating upstreams.
- An increase for `messages` means a request reached this proxy. Concurrent sessions also contribute to the counts.
  To investigate a failure, use `outcomes` and the request completion record.
  An `upstream_broken` outcome means a response broke after headers. An `upstream_error` outcome can include a stream `error` event.
  Either can have HTTP status `200`. See [request records](configuration.md#request-records) for `failure_origin`, `failure_cause` and `error_type`.

If the client provides `X-Relay-Request-Id`, find `relay_request_id` in the proxy log at a level that includes request records.
For support, share only the necessary counts, outcome and relay request ID. Do not share plist contents, endpoint values, credentials or conversation data.

All local HTTP statuses are in the [reference](configuration.md#local-errors).
Development commands are in [CONTRIBUTING](../CONTRIBUTING.md#build-and-tests).
Test evidence and live gaps are in [verification](verification.md).

## Router compatibility

The profile uses the schema from
[claude-router 1.19.1](https://github.com/alexei-led/claude-router/tree/v1.19.1); the integration tests also cover the 1.19.2 preparation.
The local checkout is named `claude-model-router`.
Run the existing profile validator after a schema or profile change.
This does not prove current prices, provider capabilities or actual classifier decisions.
