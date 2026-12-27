# Configuration reference

One process serves one profile from a validated configuration and its referenced secrets.
Static keys remain in the serving snapshot until it is replaced. A ChatGPT route reads its separate renewable grant when needed.

See [integration](integration.md) for the procedure.
See the [examples](../examples/) for complete JSON files.

## Command line

```text
claude-proxy --version
claude-proxy codex-login --account-dir DIRECTORY
claude-proxy --config PATH
claude-proxy --config PATH --check
claude-proxy run --config PATH -- COMMAND [ARGS]
claude-proxy connect --config PATH -- COMMAND [ARGS]
claude-proxy status --config PATH
claude-proxy stop --config PATH
claude-proxy restart --config PATH
```

`--version` prints the release tag, or `dev` for a source build without an injected version.
`--check` performs file validation without a listener or network calls.
Foreground operation uses a live view on a capable terminal. It shows the address, registered sessions, active requests and up to 12 recent records. After 30 seconds without active requests or new request records, it clears the recent traffic and shows `IDLE`. The original terminal screen returns on exit. `NO_COLOR` disables colors, not the live view. Redirected output and `TERM=dumb` remain append-only plain text. Detached managed brokers retain bounded JSON logs with problems and traffic summaries only. All formats omit credentials and bodies. See [Logs](#logs).
SIGINT or SIGTERM starts bounded shutdown.

`run` starts or reuses a registered server for this configuration and installed binary, including a matching manually started foreground server. It registers its PID before replacing itself with the client. A process waiting for input or running tools still counts as a session.

By default, the managed broker binds a free loopback port. New configuration, selected key contents or executable bytes create a new generation on a different port. Existing clients keep their old broker. With `runtime.managed_fixed_endpoint`, a managed broker binds `listen` instead. Use `restart` to apply compatible edits at that endpoint without replacing the process.

`status` reports the serving fixed endpoint, if registered for this path, or the current default generation. It reports the actual address, mode (`manual` or `managed`), version, PID, sessions, active requests, tracking uncertainty and [traffic stats](#stats) without secrets. `fixed_endpoint: true` identifies a path-keyed registration. `stop` still refuses while clients or forwarded requests remain active.

macOS tracks process exits with kqueue. Linux records the process birth identity and checks exit/zombie state. Unknown liveness prevents idle shutdown. Detached descendants must register through their own launcher; scanning unrelated processes is not supported.

`connect` is an optional process-local client helper. It does not start a listener.
It loads the configuration and its referenced credentials, as `run` does, and requires a registered server with the same snapshot, executable and `listen` address. It rejects any other listener before it sends the local token. It then registers its process, checks the complete local catalog, and replaces its process with the supplied command. The registration counts as a session, so `stop` refuses while that client runs.
The child receives `ANTHROPIC_BASE_URL`, the separate access header and `CLAUDE_ROUTER_PROVIDER` set to the configuration's `router_provider` (`model-proxy` unless it names another). That name selects `<name>-router.json` in the child's Claude Code profile directory, except `anthropic` selects `router.json`. Two configurations over one account can run different router profiles.
The parent environment and saved OAuth remain unchanged. Resolve conflicting client settings and policies before use.
See [client setup](integration.md#6-start-the-opted-in-session) for constraints and the manual alternative.

## JSON schema

The maximum configuration size is 1 MiB.
The maximum JSON depth is 100 levels.
The parser rejects invalid UTF-8, duplicate keys and unknown fields.
Field names are case-sensitive.
The parser rejects null values, extra JSON values and unsupported versions.

| Field               | Required | Meaning                                                                  |
| ------------------- | -------- | ------------------------------------------------------------------------ |
| `version`           | Yes      | Integer `1`                                                              |
| `profile`           | Yes      | `personal` or `work`                                                     |
| `listen`            | Yes      | Literal `127.0.0.1` and an explicit port from 1 to 65535                 |
| `access_token_file` | Yes      | File that contains this profile's local access token                     |
| `router_provider`   | No       | Router profile name the child selects; `model-proxy` by default          |
| `upstreams`         | Yes      | Nonempty object of named upstreams                                       |
| `models`            | Yes      | Nonempty object of exact native model IDs                                |
| `auto_mode_classifier` | No    | Dedicated model endpoint for [Auto Mode tool review](#auto-mode-tool-review) |
| `runtime`           | No       | Idle timeout, concurrency, header wait, log level and fixed managed mode |

### Router profile selection

`router_provider` is a local claude-model-router profile name, not an upstream name or a file path. It does not choose a model, endpoint or credential. The router plugin chooses the model and effort; the proxy forwards the request to the upstream configured for that exact native model ID.

Add the optional field to a proxy configuration to select a different router profile for clients started with `run` or `connect`:

```text
"router_provider": "model-proxy-glm"
```

The helper sets `CLAUDE_ROUTER_PROVIDER=model-proxy-glm` in the child only. The router then reads `model-proxy-glm-router.json` in `CLAUDE_CONFIG_DIR`, or `~/.claude` if unset. Create and configure that router file separately; the proxy does not create or validate it. Missing or invalid selected router files leave the client's native model and effort unchanged, with a router warning. Check `/router` to confirm selection and routing state.

Omit the field or use an empty string to select `model-proxy` and its `model-proxy-router.json`. The special name `anthropic` selects `router.json`. Other names select `<name>-router.json`. Names must start with a lowercase letter, use only lowercase letters, digits and hyphens, and contain at most 64 characters. Invalid names fail proxy configuration validation.

Different proxy configurations can select different router profiles in one Claude Code account. Each configuration still needs its own listener and local token. Ensure every router model's bare native ID is in the matching proxy catalog. The helper owns the provider setting: do not put `CLAUDE_ROUTER_PROVIDER` or `ANTHROPIC_CUSTOM_HEADERS` in explicit client `--settings` arguments. If starting the client manually without `run` or `connect`, set `CLAUDE_ROUTER_PROVIDER` yourself; the proxy cannot set another process's environment. Without the router plugin, the setting has no effect.

### Discovery and ports

Both foreground and managed servers register in the same private control registry. Matching means the canonical configuration path, immutable configuration/credential snapshot and installed executable match; the catalog alone is not proof of identity. Servers from older versions without foreground registration need one restart after upgrading. A missing current-generation registration does not prove an older proxy is stopped. In that case `status` makes a bounded TCP-only observation of the configured listener, sends no credentials or HTTP request, and clearly labels an occupied port as unverified. Older managed generations may use other ports. Unknown processes listening on a port are never adopted or killed.

Foreground servers and fixed managed brokers bind `listen`. The launcher asks the registry for the actual address and passes it only to its child. Give different configurations separate local tokens and distinct fixed `listen` ports. A collision fails rather than attaching to another configuration.

A repeated foreground start reports an existing matching server and exits without creating a duplicate or changing its ownership mode. A managed server remains managed; a manual server remains manual. Manually started servers never auto-close, even when the config includes a managed idle timeout. Use Ctrl-C/SIGTERM or an explicit idle-only `stop` command to stop them. Stopping a manual server can affect clients attached to it.

### Fixed managed endpoint and planned restart

Set `runtime.managed_fixed_endpoint` to `true` to opt in. It is a boolean that defaults to `false`.
The private registry identifies the serving fixed endpoint by canonical configuration path, even if the file is edited or temporarily invalid. A new `run` requires a matching serving snapshot and executable. It does not apply edits or replace a serving broker.

`restart --config PATH` validates the candidate locally and installs it in the running managed process. It requires the same executable, fixed mode, profile, `listen`, local token contents and `router_provider`. Keep every existing model ID and token-count route. Do not add a client OAuth requirement to an existing model. You can change compatible upstream routes, static provider keys and other runtime settings. Manual servers do not support this command.

Restart refuses if an HTTP request is active, including a live stream. It does not interrupt, queue or replay a request. After a successful reply, the same client can send its next request with its original URL and token. The listener, HTTP connections and process registrations stay in place. The idle window restarts and traffic counters start at the new snapshot. Failed preflight leaves the serving snapshot unchanged.

This is a configuration reload, not a binary upgrade, forced reset or crash recovery. See the [operator procedure](integration.md#opt-in-fixed-managed-endpoint).

### Runtime settings

```json
{
  "runtime": {
    "idle_timeout": "5m",
    "max_inflight": 32,
    "response_header_timeout": "180s",
    "log_level": "info"
  }
}
```

`log_level` is optional: `trace`, `debug`, `info`, `warn` or `error`. Without it, a foreground terminal uses `debug`, which shows each successful generation, and a detached managed broker uses `info`, which shows problems, summaries and short successful Messages records. See [Logs](#logs) for what each level adds.

`cache_diagnostics` is optional and defaults to `false`. When `true`, each completed request on a `codex_oauth` route adds one `codex_cache` record at `info`. See [Codex cache records](#codex-cache-records). With a `log_level` above `info` it does nothing.

`response_header_timeout` defaults to `180s` and accepts 1 second to 10 minutes. It is how long one upstream try may take to start answering. Raise it for a provider that queues requests under load. It covers the wait after the request was sent; a dial or TLS handshake that stalls fails with 504 after its own 10 seconds.

`idle_timeout` defaults to `5m`; `0` disables managed idle shutdown. The timer runs only with zero living client registrations and zero active forwarded requests. New registrations or forwarding reset it. Unknown process tracking keeps the broker alive. Manually started servers do not use this timer.

`max_inflight` defaults to 8 and accepts integers 1 through 64. It controls forwarding admission and per-host transport connections in both modes. Excess requests receive 429 immediately; there is no hidden queue. The examples use 32 after a fake-provider check with 32 simultaneous 1 MiB bodies. At the 32 MiB per-request ceiling, 32 admitted bodies alone can require about 1 GiB before other allocations. Provider limits still apply.

Managed runtime files live in an owner-only `claude-proxy` directory below the OS user cache directory, or `XDG_RUNTIME_DIR` when set. Locks, control sockets and bounded private logs are machine state, not configuration. The selected runtime parent must be absolute and the control socket path must fit within 100 bytes. Set a shorter private `XDG_RUNTIME_DIR` if needed.

Control messages contain process and generation metadata and traffic counts, never API keys or OAuth. Each default generation or fixed registration keeps its current log and one previous `.log.1` file, each at most 1 MiB. Stopped brokers may leave stale sockets/locks/logs; the startup-lock owner safely replaces a stale socket. Do not delete runtime files while brokers are running.

Listener hostnames, wildcard addresses and leading-zero ports are invalid.
Each profile needs its own listener, token and provider keys.
No environment interpolation, inline secrets or shell commands are supported.

### Auto Mode tool review

This integration is experimental and supports bounded text history. Enable it only on models whose upstream does not provide Claude Code's server-side verdicts. The proxy makes a separate safety inference request for those models. The coding model still uses its original upstream and credentials. Leave `auto_mode` unset on Claude routes that return their own verdicts.

For example, merge these fields into an existing profile; keep its other model fields and use exact model IDs from that profile:

```json
{
  "auto_mode_classifier": {
    "url": "http://127.0.0.1:8080/v1/chat/completions",
    "model": "local-safety-model"
  },
  "models": {
    "valar-model-id": { "upstream": "valar", "auto_mode": true },
    "deepseek-flash": { "upstream": "deepseek", "auto_mode": true },
    "glm-model-id": { "upstream": "zai", "auto_mode": true },
    "gpt-model-id": { "upstream": "codex", "auto_mode": true },
    "claude-model-id": { "upstream": "anthropic" }
  }
}
```

- `api`: Wire protocol. Defaults to `chat-completions` for existing profiles. Set `system-one` or `openai-decisions` explicitly for a Decisions API.
- `url`: Complete endpoint for the selected protocol. The same [endpoint restrictions](#upstreams) apply; use HTTPS for remote endpoints and a literal loopback address for local HTTP. The proxy does not infer the protocol from this URL or interpolate variables in it.
- `model`: Exact model selector accepted by that endpoint.
- `threshold`: Decisions APIs only. Minimum reported probability for `not_flagged`, inclusive. Defaults to `0.9`; valid values are greater than `0.5` and at most `1`. Below the threshold, a safe choice becomes unavailable; `flagged` is not subject to this threshold. This is a policy setting, not a guarantee of safety or calibration.
- `key_file`: Optional dedicated Bearer key file, relative to the profile or absolute. A local endpoint can omit it. The proxy never reuses the generation credential or follows classifier redirects.
- `models.<id>.auto_mode`: Opts that model into this profile's classifier. Defaults to off. The adapter supports native Messages, `codex_oauth` and `chatgpt_plan` routes when the client requests server review.

| `api` | Endpoint and model examples |
| --- | --- |
| `chat-completions` | A compatible `/v1/chat/completions` endpoint, such as the local example above. The model returns one non-streaming choice with `finish_reason: "stop"` and an ID-to-verdict JSON object in `message.content`. |
| `system-one` | [TypeSafe Jev](https://docs.typesafe.ai/primitives/choice.md): `https://api.typesafe.ai/v1/systemone`, `jev-1.16.0`. [Cloudflare Clef 2](https://developers.cloudflare.com/workers-ai/models/clef-2/): `https://api.cloudflare.com/client/v4/accounts/<account-id>/ai/run/@cf/cloudflare/clef-2`, `clef-2`; for Clef Flash use `@cf/cloudflare/clef-flash` in the path and `clef-flash` as the model. [Valar](https://docs.valarhq.ai/api-reference/decisions-api/create-a-decision): `https://api.valarhq.ai/v1/decisions`, `joey-1` or `elephant-1`. A local System One-compatible endpoint can use this protocol too. |
| `openai-decisions` | [OpenAI Decisions](https://platform.openai.com/docs/guides/decisions): `https://api.openai.com/v1/decisions`, `gpt-6-luna`. This is not Chat Completions or the Responses API. |

#### Local Ollama examples

Ollama serves both protocols locally. Start Ollama separately and install only models you trust. Use the literal loopback URL shown below: the endpoint validator does not accept `localhost` for HTTP. Merge **one** of these `auto_mode_classifier` objects into your existing proxy profile.

For an Ollama decision model such as Clef Flash, use Ollama's [System One endpoint](https://docs.ollama.com/capabilities/decision):

```json
{
  "auto_mode_classifier": {
    "api": "system-one",
    "url": "http://127.0.0.1:11434/v1/systemone",
    "model": "clef-flash:latest",
    "threshold": 0.9
  }
}
```

For an Ollama chat model such as Qwen, use its [OpenAI-compatible Chat Completions endpoint](https://docs.ollama.com/openai):

```json
{
  "auto_mode_classifier": {
    "api": "chat-completions",
    "url": "http://127.0.0.1:11434/v1/chat/completions",
    "model": "qwen3.5:9b"
  }
}
```

Set `auto_mode: true` on each generation model that should use the classifier. Each proxy profile has **one** classifier configuration shared by its opted-in generation models; it does not select a different classifier per model. Use separate profiles for different classifiers. Neither example guarantees a usable verdict: the chat endpoint must return the JSON and finish reason described above, and a thinking model may not meet that contract. Test both allowed and denied actions before relying on a setup. The [small-sample classifier report](reports/safety-classifiers-2026-12.md) describes observed trade-offs, not a safety guarantee. Local inference still sends the review context to the configured endpoint.

For Decisions APIs, one request carries shared evidence and one named choice per proposed call. The relay binds answers by its own question IDs, not response order. Each answer must include exactly the three requested labels with finite probabilities in `[0, 1]`, summing to 1 within 0.001 for rounding, and select a highest-probability label. Missing, duplicate or unknown IDs, invalid probabilities, or a refusal make the whole batch unavailable. A valid `uncertain` or below-threshold `not_flagged` makes only that call unavailable. No other classifier is tried on failure.

Use Claude Code v2.1.345 or later for acceptance testing. Start a test session with `--permission-mode auto` and check **Auto mode server** under `/status` before and after a tool call that requires review. See the [Claude Code gateway guide](https://code.claude.com/docs/en/llm-gateway-protocol#debug-auto-mode-checks) for client prerequisites. The `auto` permission mode, an enabled status or a successful Read alone does not prove that Claude Code sent a review request or consumed the verdict. Check the relay's `review_requested` record and the actual tool outcome. See [Auto Mode verification](verification.md#auto-mode-tool-review) for tested combinations and gaps.

The proxy handles `dangerous-tool-use-2026-09-03` with version 1 classifier context. It rejects a safeguards body without that beta and does not forward the body to the generation provider. Ordinary requests are not reviewed; the proxy cannot force the client to request server review. A reviewed reply with no tool calls makes no classifier request. The classifier has up to 20 seconds for one check per tool-calling reply; there is no retry or fallback at the proxy.

To bound the classifier request, the relay accepts up to 32 tool calls and 64 KiB of IDs, names and arguments in one batch. The relay preserves user and mid-conversation system text and user-role tool results in original order within a separate 64 KiB budget. Tool results may contain user feedback. The relay preserves each result and its uniquely matched earlier tool call without truncation. Missing or ambiguous call IDs and nested non-text attachments make review unavailable. System entries can convey restrictions but cannot grant authorization. A separate 24 KiB budget holds visible assistant text and unlinked client tool calls in full, so an answer such as “no” does not lose the question it refers to. Private reasoning blocks and provider signatures are omitted. Codex commentary replayed in the same account scope is retained as assistant text. If the route cannot replay that commentary, the relay does not send it to the classifier and returns no permissive verdict until the incomplete history is removed. A classifier environment over 16 KiB, history over either budget, or unsupported history content or placement makes review unavailable (`review_failure=context_limit`). This can persist on later turns while the client keeps that history. Compact the conversation or start a new text-only session; restate any restrictions that still apply. A malformed or compressed reviewed native response, a JSON reply over 4 MiB, or an SSE frame over 1 MiB fails closed. The review accepts at most 256 content blocks. A timeout, refusal, malformed result or ambiguous tool call does not produce a permissive verdict. The adapter is not Anthropic's classifier or a sandbox, and does not implement Anthropic's natural-language policy override semantics. It reviews client tool calls only; a provider-side tool such as hosted search already ran before its result reaches the relay.

**Data boundary:** The classifier sees proposed tool arguments, the agent environment from Claude Code, and excerpts of conversation and tool results. These can contain paths, code and secrets. Hosted classifiers may impose smaller context limits or silently truncate text; the relay cannot attest what the provider evaluated. Use a classifier approved for the whole profile, use a separate configuration for work and personal data, and keep Claude Code permission rules and sandboxing in place. If no endpoint is approved, use a different Claude Code permission mode.

### Upstreams

An upstream label contains at most 64 ASCII letters, digits, hyphens or underscores.
The label is not a model prefix.

| Field                  | Required             | Meaning                                                                             |
| ---------------------- | -------------------- | ----------------------------------------------------------------------------------- |
| `messages_url`         | Yes                  | Complete upstream URL; fixed public Responses URL for ChatGPT plans                 |
| `count_tokens_url`     | No                   | Complete URL for native token-count requests                                        |
| `auth.mode`            | Yes                  | One of the modes in the authentication table                                        |
| `auth.key_file`        | For server-key modes | File that contains the selected provider's key                                      |
| `auth.account_dir`     | For `chatgpt_plan`   | Private registration directory, relative to configuration or absolute               |
| `auth.credential_file` | For `codex_oauth`    | Codex or Pi `auth.json`; absolute, relative to configuration, or starting with `~/` |
| `auth.credential`      | With a Pi file       | Provider key in the Pi `auth.json`, such as `openai-codex-work`                     |
| `auth.codex_home`      | For `codex_oauth`    | Codex home directory containing `auth.json`                                         |
| `auth.gateway_base_url` | For `valar_sso` or `bearer` | Explicit trusted HTTPS gateway base URL for Valar                           |
| `retry`                | No                   | `{"max_attempts": N}`, see below                                                    |

`retry.max_attempts` is the total number of tries per request, from 1 to 5. Omit `retry`, or use 1, for no retry. The relay re-sends only after an upstream 503 or 529 answer, or a failed connection dial, and waits 0.25 to 4 seconds between tries with jitter. It honors a `Retry-After`, in seconds or as an HTTP date, of up to 4 seconds and passes a longer one to the client. It never retries a timeout or a reset after the request was sent. The request log shows `retried ×N` and the cause of each retry, such as `(529,529)`. Each try gets its own `response_header_timeout`.

Endpoint URLs need an absolute path and host.
HTTPS is required, except for HTTP at a literal loopback IP.
User information, query strings and fragments are invalid.
The proxy does not infer paths, add `/v1` or follow redirects. The [Synthetic quota URL](quota.md#synthetic) is fixed and is not in the configuration.
It uses system TLS trust and ignores ambient HTTP proxy variables.

### Models

Each key in `models` is an exact, nonempty client-facing model ID.
Each entry requires `upstream`, which names one configured upstream.
An optional `display_name` changes only the catalog label.
If that label is absent or empty, the catalog uses the ID.

For `chatgpt_plan` and `codex_oauth`, optional `upstream_model` selects the OpenAI model sent to the provider. It defaults to the client-facing ID. Several explicit IDs may select the same GPT model on different accounts. The broker lists the configured IDs and echoes an alias in both streaming and JSON replies.
Duplicate IDs are invalid, even if the upstreams differ.
Native Messages routes forward the exact ID and reject `upstream_model`.

A `codex_oauth` model can set `service_tier` to `"priority"` to request the Fast tier. This is the only accepted value. Without it, the relay omits the tier. Other upstream modes reject this configuration field. Client-supplied tiers do not affect translated requests.

```json
{
  "gpt-6.3-astra-fast": {
    "upstream": "codex",
    "upstream_model": "gpt-6.3-astra",
    "service_tier": "priority"
  }
}
```

The upstream decides whether to serve the requested tier. This setting does not select reasoning effort. Prices, capabilities, efforts and routing rules do not belong in this file.

## Authentication

Every request needs one `X-Claude-Proxy-Key` header with the selected local token.
The proxy compares token hashes in constant time.
It removes this header before the upstream request.

| Mode                | Key file                 | Outbound credential                                             |
| ------------------- | ------------------------ | --------------------------------------------------------------- |
| `oauth_passthrough` | None                     | The client's single OAuth Bearer Authorization value            |
| `bearer`            | Required                 | `Authorization: Bearer` with the server-held key                |
| `x_api_key`         | Required                 | `X-Api-Key` with the server-held key                            |
| `none`              | None                     | No credential                                                   |
| `valar_sso`         | Optional CLI config path | Current Valar CLI SSO session as a Bearer token                 |
| `chatgpt_plan`      | None                     | Access token obtained from the selected plan registration       |
| `codex_oauth`       | None                     | Access token reused from an existing Codex CLI or Pi credential |

For `codex_oauth`, recognized Claude session metadata produces a relay-scoped cache key. The key changes when a new relay process starts. A compatible `claude-proxy restart` reloads configuration in the same process and preserves the key for an unchanged session and credential. Without a recognized session ID, no cache key is sent. Cache hits depend on the upstream provider.

`codex_oauth` requires `https://chatgpt.com/backend-api/codex/responses` and exactly one of `credential_file` or `codex_home`. `codex_home` names a directory containing `auth.json`; use it for separate homes such as `~/.codex` and `~/.codex-work`. `credential_file` names an `auth.json` directly; add `credential` to select a Pi provider key such as `openai-codex-work`. Add as many upstreams as you have credentials. The file must be owner-controlled, mode `0600` or `0400`, and not a symlink. When the access token is close to expiry, the proxy refreshes under the same file lock as Codex or Pi and writes the rotated tokens back. A read-only file is not renewed. Refresh and fallback are logged; see [Credential records](#credential-records).

`oauth_passthrough` routes retain the client protocol, app and organization context.
They remove conflicting API keys, cookies and proxy credentials.
Valar SSO, server-key and unauthenticated routes use this header allowlist:

- `Content-Type`
- `Accept`
- `Anthropic-Version`
- `Anthropic-Beta`
- `User-Agent`

These routes receive no client OAuth, device, workspace or organization headers.
Native routes still receive client body metadata. The ChatGPT route builds a Responses request with the fields supported for plan usage.
These routes remove `pattern` keywords from `tools[].input_schema`. For the other transformations, see [HTTP endpoints](#http-endpoints).

The server accepts only the configured Host and port.
It rejects Origin, browser Fetch Metadata, cookies, proxy credentials and upgrades.
It also rejects duplicate security-sensitive headers.
There is no CORS support.

The query filter rejects these reserved parameter names without case sensitivity:
`authorization`, `auth`, `api_key`, `api-key`, `apikey`, `x-api-key`,
`access_token`, `token`, `key` and `x-claude-proxy-key`.
The filter decodes parameter names and recognizes ampersand or semicolon separators.

Known credential headers and Set-Cookie do not return to the client.
This rule includes 1xx responses and announced or unannounced trailers.
Safe end-to-end headers and trailers remain intact.

### Private files

Relative paths resolve against the configuration directory.
Absolute paths are allowed.
Paths do not expand environment variables.
Only `auth.credential_file` and `auth.codex_home` expand a leading `~` or `~/`.

| File                        | Requirements                                                                 |
| --------------------------- | ---------------------------------------------------------------------------- |
| Configuration               | Current-user-owned regular file, no symlink, no group/other write permission |
| Local token or provider key | Current-user-owned regular file, no symlink, mode 0400 or 0600               |

Use a private parent directory and mode 0600 for the configuration.
Each secret needs printable ASCII bytes and a maximum size of 16 KiB.
One trailing LF or CRLF is allowed.
Empty values, embedded controls and a trailing bare CR are invalid.

The proxy reads only files referenced by the selected configuration.
It does not read Claude credential stores, Keychain or another process's environment.

## Prompt caching

### Return marks for Claude models

Claude Code 2.1.348 marks two system prompt blocks, the previous step's tail and the newest block, all with one TTL: four breakpoints, the API limit. Anthropic looks back at most 20 positions from each breakpoint. When the main conversation runs on another model for more than about six steps, a return to the first model no longer finds the entry that model wrote before it left. The relay moves one breakpoint to bring that entry back in reach:

- It tracks main-conversation Messages requests: `metadata.user_id` names a Claude session and the request has no `X-Claude-Code-Agent-Id` header. Every model and route counts, `codex_oauth` and `chatgpt_plan` included.
- For each session and Claude model (an ID that starts with `claude-`), it remembers the blocks that carried message breakpoints in the last successful request, each with a hash of the prompt up to that block. For a marked request it remembers the breakpoints as sent: with the mark, without the one it replaced.
- When the session's previous successful main request used another model, it adds `cache_control` to the newest remembered block that the prompt still repeats, with the TTL of the request's other breakpoints. If the request already has 4 breakpoints, the mark replaces the message breakpoint just before the newest one.
- It adds nothing if a later breakpoint is fewer than 20 blocks after the remembered block, because the API's lookback already finds the entry.
- It adds nothing if the entry's TTL has passed, the tools, system prompt or messages up to the block changed, the block already has a breakpoint, no breakpoint can be replaced, the request has a breakpoint the relay does not count (such as one inside tool result content), or the mark would put a longer TTL after a shorter one.
- If the provider answers a marked request with status 400, the relay forgets that model's block for the session, so the next attempt goes unchanged.

The relay re-encodes only the JSON around the changed blocks, without whitespace between members. Claude Code sends compact JSON, so the other bytes stay the same. The state lives in memory for at most 256 sessions, keyed by a hash of the session ID, and is lost when the relay process stops. A compatible configuration reload keeps it. The request record has `return_mark` when a mark was added.

## HTTP endpoints

| Request                          | Result                                               |
| -------------------------------- | ---------------------------------------------------- |
| `GET /v1/models`                 | Complete sorted local catalog                        |
| `GET /_proxy/quota`              | [Plan quota snapshot](quota.md) per account          |
| `POST /v1/messages`              | Request to the exact configured Messages URL         |
| `POST /v1/messages/count_tokens` | Request to the configured counting URL, or local 404 |

The catalog accepts `limit=1000` but does not paginate.
It returns native IDs, display names and `has_more: false`.
It uses `Cache-Control: no-store` and makes no upstream call.

The quota snapshot has the same access rules as the catalog. It sends no model request.
If an upstream uses the host `api.synthetic.new`, a read can poll the Synthetic quota endpoint. See [quota](quota.md#synthetic).

POSTs require `application/json` and identity or absent Content-Encoding.
A request needs one top-level, nonempty string `model`.
Malformed JSON and duplicate or case-conflicting model fields are invalid.

Native routes forward original body bytes, raw queries and upstream response bytes. See [ChatGPT plan setup](chatgpt-plan.md) for translation and plan-specific limits.
On `bearer`, `x_api_key` and `none` routes it first removes every `pattern` schema keyword from tool input schemas,
because third-party providers reject regexes Anthropic accepts.
A property named `pattern` and data keywords such as `enum` or `default` stay intact.
In mixed profiles, the broker removes private ChatGPT reasoning blocks from native requests. Native messages requiring neither edit retain their original bytes.
Native forwarding preserves SSE framing and model IDs when review is not requested.
The relay does not forward the client's `Accept-Encoding`, so providers send uncompressed responses and the relay can read their token usage. A response that a provider compresses anyway is normally forwarded unchanged, without usage.
For [Auto Mode tool review](#auto-mode-tool-review), the relay removes review fields before forwarding both generation and token-counting requests. For a reviewed generation it requires an uncompressed HTTP 200 for a successful reply, and adds its own verdicts to the JSON reply or final SSE delta. It does not preserve byte-for-byte framing on that path.
An upstream 3xx, 4xx or 5xx response normally remains an upstream response.
A broken stream ends without a synthetic completion or replay.

On ChatGPT plan routes, the relay maps the error codes of the backend. `context_length_exceeded` becomes status 400 with the text `Prompt is too long`, so Claude Code can compact the conversation. Quota codes become 429. The relay holds the start of a stream until the model produces output, so an earlier error keeps its HTTP status. After output, the error is a streamed `error` event.

### Local errors

Handler errors use the Anthropic-style `type: error` envelope.
Messages contain fixed text, not request values or secrets.

| Status | Cause                                                                      |
| ------ | -------------------------------------------------------------------------- |
| 400    | Invalid JSON, model field, credentials or request framing                  |
| 401    | Missing, wrong or duplicate local key, or missing OAuth for an OAuth route |
| 403    | Host mismatch or browser-origin request                                    |
| 404    | Unknown path/model or unavailable counting route                           |
| 405    | Unsupported method on a known path                                         |
| 413    | Request body exceeds its limit                                             |
| 415    | Unsupported media type or request encoding                                 |
| 429    | All forwarding slots are occupied                                          |
| 502    | Upstream connection, TLS or protocol error                                 |
| 499    | The client hung up before the upstream answered (logged only)              |
| 504    | Upstream dial, TLS handshake or response-header timeout                    |

The standard HTTP server can reject framing before the handler runs.
Those responses use the standard server format, including 431 for excessive headers.

## Resource limits

Most limits are implementation constants. Forwarding concurrency is configurable through `runtime.max_inflight`, and the upstream response-header wait through `runtime.response_header_timeout`.

| Resource                      | Limit                                                                |
| ----------------------------- | -------------------------------------------------------------------- |
| Request body                  | 32 MiB                                                               |
| Concurrent forwarded POSTs    | Default 8; configurable 1–64, immediate rejection of excess requests |
| Inbound headers               | 64 KiB configured server limit                                       |
| Upstream response-header size | 64 KiB                                                               |
| Header read                   | 5 seconds                                                            |
| Body read                     | 30 seconds                                                           |
| Dial / TLS handshake          | 10 seconds each                                                      |
| Upstream response-header wait | Default 180 seconds; configurable 1s–10m, per try                    |
| Upstream body silence         | 10 minutes without a byte                                            |
| One blocked client write      | 10 minutes                                                           |
| Graceful shutdown             | 30 seconds, then active connections close                            |
| Synthetic quota poll          | 3 seconds, at most one per upstream per minute                       |

There is no limit on the total length of a generation or stream.
The relay aborts an upstream response that sends no bytes for 10 minutes. Each received byte restarts the wait. The request log shows `failure_cause` `idle_timeout`.
A client that stops reading is disconnected after one write stays blocked for 10 minutes.
Both free the forwarding slot. These two limits are fixed.
A ChatGPT plan request that goes silent before any output gets a 504.
Catalog and quota requests do not use generation slots.
A disconnected client cancels its upstream request.

## Logs

Logs record lifecycle events, one record per request that deserves attention, and a periodic traffic summary. The level of a request record depends on how the request ended:

| Level   | Records                                                                                                                                                                                                      |
| ------- | ------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------ |
| `warn`  | Any failure except the expected rejections under `trace`: local rejection, capacity 429, provider error, timeout, broken stream, or failure of a requested tool review                                                                                     |
| `info`  | Lifecycle, 5-minute summaries, successful generations, retried token counts, client hang-ups                                                                                                                 |
| `debug` | Detailed successful generation records                                                                                                                                                                       |
| `trace` | Successful catalog requests, quota reads and token counts without retries, and expected rejections: token counts for a model without a counting URL (404), and `HEAD` probes of unknown paths without the local key (401) |

A setting shows its level and everything above it. The defaults are `debug` in a foreground terminal and `info` in a managed broker; `runtime.log_level` overrides both.

### Request records

Each record has the profile, relay request ID, method, path kind (`messages`, `count_tokens`, `models`, `quota` or `unknown`), status, outcome and elapsed time. The short success record at `info` also has the route and retry details, if applicable. Detailed records include byte counts. Reviewed requests also report `review_requested`. `review_failure` and `classifier_http_status` distinguish classifier failure from generation failure; `review_abstained` counts valid decisions that produced no verdict. These fields omit evidence, tokens, URLs and raw classifier replies. Other fields appear only when they apply:

| Field                                                                      | Meaning                                                                                                             |
| -------------------------------------------------------------------------- | ------------------------------------------------------------------------------------------------------------------- |
| `outcome`                                                                  | `ok`, `rejected`, `busy`, `upstream_error`, `upstream_unreachable`, `timeout`, `upstream_broken`, `client_closed`, `credential_error` or `internal_error` |
| `relay_request_id` | Local ID in the `X-Relay-Request-Id` response header. Each client retry gets a new ID. The relay does not send it upstream. |
| `failure_origin`, `failure_cause` | Bounded failure source and cause. These fields do not contain raw errors or provider messages. |
| `failure_code` | Error code from the ChatGPT backend, such as `context_length_exceeded`. Only short lowercase labels are recorded. |
| `model`, `upstream`                                                        | Requested model and configured upstream of a recognized route                                                       |
| `forwarded_model`                                                          | Safe, untruncated native model ID handed to the upstream proxy, when representable                                  |
| `body_reported_model`                                                      | Model reported in a Messages JSON body or SSE `message_start.message.model`                                         |
| `header_reported_model`                                                    | Model reported by the final upstream `x-valar-served-model` header                                                  |
| `category`                                                                 | Error type of a response the relay generated itself                                                                 |
| `ttfb`                                                                     | Time until the provider's response headers reached the client, retries included                                     |
| `retries`, `retry_reasons`                                                 | Retry count and the cause of each: an upstream status or `dial`                                                     |
| `upstream_request_id`                                                      | The provider's `request-id` or `x-request-id`; quote it to provider support                                         |
| `error_type`                                                               | Provider error type from an error body or a streamed `error` event                                                  |
| `stop_reason`                                                              | Why the generation ended, such as `end_turn` or `max_tokens`                                                        |
| `input_tokens`, `output_tokens`, `cache_read_tokens`, `cache_write_tokens` | Usage the provider reported for a Messages response                                                                 |
| `return_mark`                                                              | `true` when the relay added a [return mark](#return-marks-for-claude-models) to a Claude request                    |

`upstream_broken` means the provider cut a response after it began, for example a stream that stopped mid-generation. Its status stays 200 because the headers were already sent; before this outcome existed, such a stream looked like a success. A stream with an `error` event is `upstream_error`, also with status 200.

The terminal format shows these facts on one line. Model identity fields have explicit `forwarded`, `body-reported` and `header-reported` labels. Other details include failures, time to first byte, token counts, unusual stop reasons, retries and the provider request ID of a failed request.

Model reports are claims from the upstream, not independent backend attestation. A response body can echo the requested model. A header can disagree with that body. The proxy retains each available identity separately and does not infer served effort, change the route or retry because of a disagreement. An absent report means unknown, not proof that the requested model served the request.

Successful generation records are short at `info` and detailed at `debug` or `trace`. Each request has at most one completion record, subject to the configured log level. The provider request ID is separate from the relay request ID. Model reports do not create additional records.

### Codex cache records

With `runtime.cache_diagnostics`, the relay compares each completed `codex_oauth` request with the previous request of the same chain and model. A chain is one Claude Code session and one agent: the main conversation, or one subagent identified by the `X-Claude-Code-Agent-Id` request header. The relay keeps the last two requests of up to 128 chain and model pairs in memory and drops them after 6 hours. A restart or configuration reload clears them. Requests with more than 50,000 input items are not measured. The record contains an opaque chain label, counts, and item kinds, effort and tier from fixed lists; any other value shows as `other`. It never contains request text, tool names, session IDs or agent IDs.

| Field | Meaning |
| ----- | ------- |
| `chain` | Opaque 8-hex label of the chain. It changes when a new relay process starts. |
| `subagent` | `true` when the request carried an agent ID header |
| `model`, `effort`, `service_tier` | Upstream model, `reasoning.effort` and service tier sent to Codex |
| `cause` | First difference from the previous request: `new_chain`, `no_cache_key`, `service_tier_changed`, `tools_changed`, `text_format_changed`, `instructions_changed`, `reasoning_effort_changed`, `input_changed` or `none` |
| `previous_effort` | Effort of the previous request, when `cause` is `reasoning_effort_changed` |
| `cache` | `hit` when the provider read at least 80% of the previous prompt from cache, `miss` below 20%, `partial` between. `n/a` when the previous prompt had 2000 tokens or fewer, or this prompt is less than 90% of it. |
| `items`, `common_items` | Input items sent, and how many lead items match the previous request byte for byte |
| `first_changed` | Kind of the first differing input item, such as `message:user` or `function_call_output`; `-` if none |
| `new_endings` | Input items after the common part that end a user message, a tool output group or the initial developer block. OpenAI documents a cache lookback of 20 such endings for GPT-5.6 and later. |
| `input_tokens`, `cache_read_tokens`, `previous_prompt_tokens`, `gap` | Usage of this request, prompt size of the previous one and the time between them |

The relay compares with the earlier request that this one extends in full, else the one with the longest common part, so an auxiliary request between two steps does not hide the real predecessor. A `miss` with cause `none` means the request kept the previous prefix unchanged and the provider still did not read it from cache. Failed and interrupted requests are not compared or remembered. An interrupted request can still leave a provider cache entry; the next record then compares with the request before it.

### Stats

Each server counts requests per path, model and upstream from its start: outcomes, retries, tokens, and the 50th and 95th percentiles of time to first byte and of forwarded-request duration. Percentiles are upper bounds of fixed buckets from 100 ms to 5 minutes. Stats retain configured route labels only. Provider-reported model identities appear in request records, not aggregate keys or token totals.

- `status` returns the counts since start or the last successful fixed-endpoint restart in its `stats` field. It also returns current `registered_clients`, `active_requests` and `tracking_uncertain` values. Traffic summaries include these current values too.
- Registered clients are processes launched through `claude-proxy run` or `connect`, including clients of a foreground server. They may be waiting for input or tools. Direct, manually configured clients are not registered; the display marks that limit. Active requests include direct clients and live streams, not idle HTTP connections. A `tracking_uncertain` value of `true` means at least one registered process could not be verified.
- Every 5 minutes, and once at shutdown, the log gets one `info` summary per route that had traffic in that period. Intervals without new traffic emit no summary. Catalog and quota reads are left out. An idle live view does not redisplay these historical summaries; its current counts remain visible.

### Credential records

`codex_oauth` upstreams log what happens to the reused credential. Each record names the upstream and can have a `category`. It never has a token, account, email, path or file content.

| Record                              | Level  | Meaning                                                                    |
| ----------------------------------- | ------ | -------------------------------------------------------------------------- |
| `credential refresh started`        | `info` | A token exchange began                                                     |
| `credential refresh succeeded`      | `info` | The provider issued a new grant                                            |
| `credential refresh failed`         | `warn` | `category` is `rejected`, `unavailable` or `invalid_token`                 |
| `credential rotated by owner`       | `info` | Codex or Pi saved a newer grant after our exchange failed                  |
| `credential lock unavailable`       | `warn` | The owner's lock timed out or could not be taken                           |
| `credential store is not writable`  | `warn` | The token cannot be renewed                                                |
| `credential persist failed`         | `warn` | The new grant is only in memory and is lost if the process stops           |
| `credential repaired`               | `info` | A grant held in memory was saved                                           |
| `credential fallback in use`        | `warn` | `category` is `current_token` (older token) or `memory_grant` (unsaved)    |

The lock, store, persist and fallback records appear once per affected grant, not once per request.

### Content limits

The existing `model` display label truncates IDs after 128 bytes and adds `...`. It is not an exact identity when truncated. `forwarded_model` is omitted for truncated or unsafe labels. The proxy still forwards these configured native IDs unchanged.
Upstream labels have the schema bound stated earlier.
Forwarded and provider-reported identity fields must contain 1–128 ASCII bytes: letters, digits or `_`, `-`, `.`, `:`, `/`, `[` and `]`. Invalid or oversized values are omitted, not truncated. Duplicate or comma-combined `x-valar-served-model` values are omitted. Only the final response header supplies header attribution, not informational responses, trailers or client headers.
Body attribution uses the existing bounded usage reader: at most 1 MiB for JSON and 64 KiB per SSE line. Unsupported, invalid or oversized body data can leave body attribution unknown. Response bytes and headers remain unchanged.
Provider request IDs, error types and stop reasons are logged only when they are short tokens of safe characters.
Logs contain no bodies, secrets, arbitrary header values, secret paths or full upstream URLs.
A foreground server writes no log file. A managed broker writes only its bounded private log.

### ChatGPT plan upstream

Set `auth.mode` to `chatgpt_plan`, supply `auth.account_dir`, and use the exact public Responses endpoint. Relative account directories resolve against the config file. The broker loads this registration on request so credential rotation is shared by active generations. See [login, catalog and verification](chatgpt-plan.md).

### Direct Valar SSO for work models

Use an organization with ValarCode SSO enabled and an authorized `valar` CLI on the broker machine. Sign in once as the same OS user that runs the broker:

```sh
valar login
valar status
valar models list
```

For a headless machine use `valar login --device`. Confirm that the status shows the intended work sign-in. Organizations without SSO enabled may receive a coding key from login. The `valar_sso` route requires a sign-in credential. An existing inference key continues to work with `bearer`.

In a mixed Claude Code profile replace the `valar` upstream with this entry, keeping the model-to-upstream mappings and any company gateway for Claude as configured:

```json
{
  "valar": {
    "messages_url": "https://api.valarhq.ai/v1/messages",
    "auth": { "mode": "valar_sso" },
    "retry": { "max_attempts": 3 }
  }
}
```

Without `auth.gateway_base_url`, the broker connects directly to Valar. It reads the CLI's private `~/.valar/config.json` for each new request, sends the current sign-in as a Bearer token and sets `X-Valar-Harness: claude`. A valid stored client ID supplies an optional attribution header. The incoming Claude authorization and client-supplied Valar headers are discarded. Valar determines model access and billing from the signed-in account and organization routing. Select a model available for that account and check a real turn in Valar's request history.

If the session expires or is revoked, run `valar login` again. Active brokers pick up the replacement on the next request. The CLI owns login and logout. The broker never stores a second copy on disk or exchanges a refresh token. This integration reads the CLI 1.1.78 file format; an incompatible credential format fails closed. To select a separate owner-private CLI configuration, set `auth.key_file` to its path. The file must be an owner-controlled regular file with mode `0600` or `0400`. A missing or locally ended sign-in returns 401; the gateway can also reject a session or a model.

#### Trusted Valar gateway

A trusted gateway can carry Valar traffic for a `valar_sso` route or a `bearer` route that holds a Valar key. The gateway receives that credential and the request data. Set `auth.gateway_base_url` only for an explicitly trusted gateway.

1. Use an owner-only configuration file with mode `0600` or `0400`.
2. Use an HTTPS base URL without user information, a query, a fragment, a trailing slash, escaped path characters, or dot segments.
3. Set `messages_url` to the exact base URL followed by `/v1/messages`.
4. Do not set `count_tokens_url`.

```json
{
  "valar": {
    "messages_url": "https://gateway.example.com/anthropic/v1/messages",
    "auth": {
      "mode": "bearer",
      "key_file": "secrets/valar.key",
      "gateway_base_url": "https://gateway.example.com/anthropic"
    },
    "retry": { "max_attempts": 3 }
  }
}
```

The relay sends `X-DCI-GW-Upstream: valar`, `X-Valar-Completion-Window: asap`, and `X-DCI-GW-Version: v2`. A `valar_sso` route authorizes with the current sign-in and a `bearer` route with its key. It discards client route headers, client authorization, and the client query. It does not send the optional Valar client ID. It rejects gateway redirects with a local 502 response. Direct Valar behavior does not change.

[ValarCode SSO](https://docs.valarhq.ai/valarcode/sso) · [Valar direct routing](https://docs.valarhq.ai/valarcode/claude-code)
