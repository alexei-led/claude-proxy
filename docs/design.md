# Architecture

claude-proxy serves one local profile per process from an immutable snapshot. It can run in the foreground or as a launcher-managed broker.
It forwards native Anthropic requests to explicitly configured upstreams. An opt-in ChatGPT route converts Messages and Responses inside the same process. The CLIProxyAPI dependency supplies the translators only. Listener lifecycle, authentication, model selection and transport limits remain under the existing broker and router.
Model selection stays with the client or model-router.

See [configuration](configuration.md) for the wire contract, schema and limits.
See [integration](integration.md) for the user procedure.
See [verification](verification.md) for evidence and open acceptance gates.

## Design constraints

| ID  | Constraint                                                                                                      |
| --- | --------------------------------------------------------------------------------------------------------------- |
| D1  | One Go binary with an embedded translator for explicit ChatGPT plan routes (`chatgpt_plan`, `codex_oauth`)      |
| D2  | Native passthrough by default; explicit ChatGPT translation and per-model tool review are opt-in                                 |
| D3  | Separate processes, listeners and credentials for personal/work native routes                                   |
| D4  | Explicit destinations only, with no shared credential pool or account switching                                 |
| D5  | Model metadata, model-selection classification and routing policy stay in model-router                                        |
| D6  | Exact model IDs on native routes; only plan routes may map an ID (`upstream_model`)                             |
| D7  | No provider fallback; optional retry only of 503/529 answers and failed dials                                   |
| D8  | Loopback listener and a separate local access token                                                             |
| D9  | Explicit startup and fixed-mode configuration reload; no login service or automatic reload                      |
| D10 | Process-local client configuration; a reused Codex/Pi grant is written only by a refresh under the owner's lock |

The relay owns exact routing and admission. The ChatGPT adapter uses a pinned translator SDK.
`run` discovers or starts a private managed broker and registers the client process before exec. `connect` attaches to an already started server: it registers its process in the private control registry, which proves the listener, before it sends the local token. Matching foreground servers are also discoverable by `run`; a repeated manual start reports an existing server without changing its mode.
The managed generation snapshots only the selected configuration and referenced credentials. In opt-in fixed mode, the private control socket and lifecycle lock are keyed by canonical configuration path. An explicit restart checks compatibility before replacing the relay snapshot at the request gate. The broker holds the same listener, HTTP server and process watches. It never opens a port ownership gap for clients that retain their token. The attach-only `connect` command opens the same referenced files as `run`, because it computes the expected generation.
Claude Code owns the native Anthropic login. A ChatGPT plan route is authorized explicitly by `codex-login`, or it reuses an existing Codex CLI or Pi credential. Both renew with the credential owner's write lock, shared by broker generations; a rotation the owner persisted first is reused.
It does not execute tools or add missing provider capabilities.

## Request flow

```mermaid
sequenceDiagram
    participant C as Claude Code
    participant P as Local proxy
    participant U as Upstream
    C->>P: POST /v1/messages<br/>Local key
    P->>U: Original body and route credentials
    U-->>P: Native status and headers<br/>Response stream
    P-->>C: Same status/body, safe headers
```

This diagram shows successful native Messages forwarding.
The proxy authenticates the request, resolves the exact model ID and adds route credentials.
Catalog requests stay local. A [quota read](quota.md) sends no model request.
The local key never reaches the upstream.
The [authentication reference](configuration.md#authentication) defines credential filtering.
Cancellation and broken-stream behavior are defined by boundary C3.

### ChatGPT plan routes

Both modes translate Anthropic Messages to OpenAI Responses with the same embedded translator; credentials, endpoint and headers differ.

| Mode           | Credential                                 | Endpoint                                          | Fit                                               |
| -------------- | ------------------------------------------ | ------------------------------------------------- | ------------------------------------------------- |
| `chatgpt_plan` | SIWC registration created by `codex-login` | `https://api.openai.com/v1/responses`             | Personal grants that consent to the dynamic agent |
| `codex_oauth`  | Existing Codex CLI or Pi `auth.json`       | `https://chatgpt.com/backend-api/codex/responses` | Personal and work grants; the Codex client        |

`codex_oauth` adds `Chatgpt-Account-Id`, `Originator` and `OpenAI-Beta` headers. When the JSON string in `metadata.user_id` contains a `session_id`, it sends the same opaque key as `prompt_cache_key` and the `Session-Id` header. The key is scoped to the relay and Codex credential. A compatible configuration reload keeps that scope. Stopping and starting a new relay process changes it. Subagents with the same session ID share the key. An opaque user ID or malformed metadata does not supply a cache key. Its credential file is read for every request; an expiring token is refreshed under the owning tool's write lock and written back before use. The lock serializes writes, not the owner's own network exchange. Proxy processes hold a `flock` on a Pi lock directory while they remove it and check that the path still names the same directory. Pi does not take that `flock`, so its own stale recovery can still race ours. A read-only file is served until expiry and never rewritten.

One case breaks "written back before use". If the write fails, the proxy serves the new grant from memory and retries the write on later requests. If the proxy stops before a write succeeds, the new refresh token is lost. Sign in again with Codex or Pi.

## Components

| Component                                 | Responsibility                                                                     |
| ----------------------------------------- | ---------------------------------------------------------------------------------- |
| `cmd/claude-proxy`                        | Flags, process signals and exit status                                             |
| `internal/relay/config.go` and `files.go` | Strict configuration, private-file access and immutable snapshots                  |
| `internal/relay/auth.go`                  | Local token comparison and outbound credentials                                    |
| `internal/relay/server.go`                | HTTP boundary, request limits and exact model lookup                               |
| `internal/relay/catalog.go`               | Complete local model catalog                                                       |
| `internal/relay/quota.go`                 | Last plan quota reading per upstream and its local snapshot                        |
| `internal/relay/forward.go`               | ReverseProxy, shared transport and response filtering                              |
| `internal/chatgpt`                        | Loopback sign-in, identity, account storage, refresh and Codex/Pi credential reuse |
| `internal/relay/plan.go`                  | Translate `chatgpt_plan` and `codex_oauth` requests and streams                    |
| `internal/relay/process.go`               | Listener, request ownership and bounded shutdown                                   |
| `internal/relay/log.go` and `usage.go`    | Request outcomes, access records and passive usage reading                         |
| `internal/relay/stats.go`                 | In-process traffic counts, status stats and periodic summaries                     |

One cohesive relay package owns the transport.
There is no plugin interface or general routing framework.

## Boundaries

### C1: model-router → Claude Code → proxy

Model-router selects a native ID and effort.
Claude Code constructs the request.
The proxy reads enough JSON to select an upstream. It forwards the original bytes unless a documented transformation applies. On an opted-in Auto Mode route it consumes the review request and checks the response separately.
On server-key and `none` routes it removes `pattern` keywords from tool input schemas.
Third-party providers validate those regexes in other dialects and reject the whole request;
DeepSeek fails on Claude Code's `^[^\0]*$`. Native-only OAuth traffic stays byte-exact,
except one moved `cache_control` when the main conversation returns to a Claude model
(see [return marks](configuration.md#return-marks-for-claude-models)). To place it, the proxy
parses the message blocks of main-conversation Claude requests.

The plan adapter tags its own reasoning signatures on responses. In mixed profiles it unwraps these on later GPT requests and omits only the tagged reasoning blocks on native requests. Tool calls, results and native signatures are preserved.
New client fields remain opaque unless they affect safe request framing.
Tool and thinking history can still be incompatible with the selected provider.

### C2: client configuration → proxy

The client uses one loopback URL and a separate local header.
Saved Anthropic subscription OAuth remains the client's responsibility.
The proxy does not extract it from a credential store.

Profiles are separate operational boundaries, not a sandbox.
A same-user process can read both profiles' private files.
The user remains responsible for account selection and destination approval.

### C3: proxy → upstream

The configured model selects one explicit URL and authentication mode.
ReverseProxy removes hop-by-hop headers before credential injection.
OAuth routes retain session context.
Server-key routes receive allowed protocol headers and their selected key. A ChatGPT request starts with new headers, a fixed HTTPS endpoint and the account-specific access token.

The transport uses system TLS trust.
It ignores ambient forward-proxy variables.
The transport never replays a request by itself: the body is not replayable.
The proxy does not follow redirects.

A read of the [quota snapshot](quota.md) can start one GET request to a fixed Synthetic URL. This occurs only if the configuration has a Synthetic upstream. The request uses its own connection, so it does not delay a generation. The proxy reports quota. Routing policy stays in model-router (D5).

An upstream may opt in to `retry`. The relay then re-sends a request only when the provider provably did not start generating: a 503 or 529 answer, or a failed connection dial. It never retries after the request left, such as a timeout or reset, because the provider may already have billed it.
A retry happens before any response byte reaches the client, so a stream is never joined or repeated.
Attempts are capped at 5 with jittered exponential backoff of at most 4 seconds per step. A `Retry-After` of more than 4 seconds is passed to the client unchanged. Claude Code retries too, so the relay budget stays small. Backoff stops when the client hangs up.
There is no fallback to another model or provider.

The relay does not buffer a full stream. For Auto Mode, it buffers a native JSON reply up to 4 MiB, or holds the final SSE delta and bounded tool arguments until review completes.
After response commitment, a transport error ends the connection.
An upstream body that sends no bytes for 10 minutes is aborted. Each read restarts the wait, so a long stream is not cut. One blocked write to the client has the same limit.
Native forwarding preserves transport failures. The ChatGPT adapter translates explicit upstream failure events to Anthropic errors and treats premature EOF as a broken stream.

### C4: catalog → mixed router profile

The catalog contains configured native IDs and display names.
The mixed router profile holds metadata and routing rules.
The router does not import the catalog automatically.

The configuration examples share native IDs across these files.
A router ID can also contain a client-only context hint.
Inventory tests compare the resulting API IDs without a shared metadata schema.
The router's existing validator remains the owner of its full profile schema.

## Integration evidence

The external router source was inspected at
[version 1.17.1, commit 7e1274b](https://github.com/alexei-led/claude-router/tree/7e1274b69969bc4ddb09d7f12e3377e6afd030e1).

| Source                               | Relevant boundary                                                                  |
| ------------------------------------ | ---------------------------------------------------------------------------------- |
| `lib/config.mjs`                     | Model metadata, cache policy, classifier configuration and pure profile validation |
| `lib/providers.mjs`                  | Provider identifiers, file selection and native-ID context hints                   |
| `hooks/native-router.mjs`            | Client request control and the legacy gateway guard                                |
| `lib/cost.mjs` and `lib/savings.mjs` | Router-owned estimates, not provider invoices                                      |

Public client contracts are described in Anthropic's
[gateway documentation](https://code.claude.com/docs/en/llm-gateway#subscriptions-and-gateways)
and [gateway protocol](https://code.claude.com/docs/en/llm-gateway-protocol).
These sources do not replace live acceptance for the installed client version.

The integration guide records provider-file selection and discovery limits.
Model-router's classifier chooses a model. The proxy's optional [Auto Mode review](configuration.md#auto-mode-tool-review) instead evaluates tool calls on the final Messages response, including after Codex translation. The relay sends these calls and bounded context to a dedicated Chat Completions, System One, or OpenAI Decisions endpoint in the same profile. Decisions responses must match the full batch’s question IDs and pass probability validation; only a safe choice at or above the configured threshold can produce a permissive verdict. Native Claude routes can continue to pass upstream verdicts through untouched.
Its optional development validator imports the trusted router source, not a runtime dependency.

## Risks

| ID  | Risk and stop condition                                                                        |
| --- | ---------------------------------------------------------------------------------------------- |
| R1  | Work history can contain company data. Do not send it to an unapproved destination             |
| R2  | Company TLS and OAuth context need live acceptance. Do not bypass managed restrictions         |
| R3  | Native API support does not prove tool, thinking, history or effort compatibility              |
| R4  | Saved OAuth and the custom local header need acceptance with the installed Claude Code version |
| R5  | Mixed billing and cache estimates can be inaccurate. Do not treat estimates as charges         |
| R6  | If reliable operation needs router source changes, stop and define separate work               |
| R7  | Configuration rotation needs a restart and can interrupt requests after the shutdown bound     |
| R8  | Fake-provider tests do not prove real account identity, OAuth refresh or provider behavior     |

CAUTION: Do not use rollback as a data-protection mechanism.
Rollback cannot retract history already sent or provider charges already incurred.

## Acceptance

Test definitions and current evidence are in [verification](verification.md#coverage).
Pending work is in the [implementation plan](plans/implement-claude-proxy.md).
No design note authorizes a live call, service installation or publication.

## Managed lifecycle

A private same-user control socket owns process registrations for both manual and managed servers. Foreground mode retains explicit ownership and never applies the managed idle timer. Per-generation startup locking prevents duplicate brokers. The client registers its PID before exec; macOS exit notifications and Linux birth identity checks distinguish live clients from reused numeric PIDs. Uncertain tracking keeps the broker alive.

Idle shutdown checks registrations and forwarding under synchronized admission. A new session resets the timer. Draining rejects new forwarding while existing work is never treated as idle. A new binary or configuration/credential snapshot starts a separate generation on another loopback port; old sessions are not moved.

Broker startup uses a short-lived starter so the OS reaps detached brokers rather than leaving unwaited children attached to Claude. A failed start reports the starter's sanitized cause to the client. Runtime directory and files are private and owner-validated. Only a startup-lock holder removes stale sockets, preventing a retiring broker from unlinking its replacement.
