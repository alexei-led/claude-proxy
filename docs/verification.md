# Tests and release readiness

This report separates local evidence from unrun live acceptance.
A passing fake-provider test does not prove a real provider or client combination.

## Release readiness

| Version  | Notes                               | Scope                                                                                |
| -------- | ----------------------------------- | ------------------------------------------------------------------------------------ |
| `v0.1.0` | [Release notes](releases/v0.1.0.md) | Native proxy and initial public integration                                          |
| `v0.1.1` | [Release notes](releases/v0.1.1.md) | Context-hint examples, scoped live evidence, documentation and workflow organization |
| `v0.1.2` | [Release notes](releases/v0.1.2.md) | Homebrew distribution and release-to-tap automation                                  |
| `v0.1.3` | [Release notes](releases/v0.1.3.md) | Process-local `connect` helper for mixed model-proxy sessions                        |
| `v0.1.4` | [Release notes](releases/v0.1.4.md) | Tool-schema `pattern` removal on server-key routes                                   |
| `v0.3.0` | [Release notes](releases/v0.3.0.md) | Prepared: source-labeled model attribution in request diagnostics                    |
| `v0.6.0` | [Release notes](releases/v0.6.0.md) | Reuse Codex CLI and Pi credentials for ChatGPT plan routes                           |
| `v0.6.1` | [Release notes](releases/v0.6.1.md) | Valar CLI SSO through an explicitly trusted gateway                                  |
| `v0.10.0` | [Release notes](releases/v0.10.0.md) | Prepared: local quota snapshot for Codex and Synthetic accounts                      |

[GitHub Releases](https://github.com/alexei-led/claude-proxy/releases) is the source of publication status.
Committed notes alone do not prove that a release exists.

The corrected router examples can be used with the v0.1.0 binary. The gateway SSO option requires v0.6.1 or later.
Release preparation does not authorize a tag or external publication.

**Controlled experiments:** supported by the exact local and live cases recorded here.
Use non-sensitive data and explicitly approved destinations.

**Publication policy:** version tags publish regular GitHub releases.
Existing published versions can be promoted through the guarded manual workflow.
Release classification does not expand the compatibility evidence: OAuth refresh,
billing and wider provider/history compatibility remain open.

The v0.1.0 hosted runs passed on commit `5127d7f`:

- [CI](https://github.com/alexei-led/claude-proxy/actions/runs/40938191741)
- [Release and publication](https://github.com/alexei-led/claude-proxy/actions/runs/40938511617)

The downloaded assets passed checksum, format and tagged-source identity checks.
The macOS ARM64 binary passed check mode with dummy files.
Those runs do not validate the new v0.1.1 workflow changes.
[PR #1](https://github.com/alexei-led/claude-proxy/pull/1) contains the v0.1.1 preparation.
Its [first hosted run](https://github.com/alexei-led/claude-proxy/actions/runs/41214645286) passed on Linux and macOS.
Later changes must keep the current PR checks green before merge.
Inspect the tagged release workflow and its downloaded assets before use.

Release mechanics belong in [CONTRIBUTING](../CONTRIBUTING.md#ci-and-release).
Remaining implementation work belongs in the [plan](plans/implement-claude-proxy.md).

## Local environment

| Tool                          | Version                  |
| ----------------------------- | ------------------------ |
| Go                            | 1.27.4, darwin/arm64     |
| Module minimum                | Go 1.27.5                |
| golangci-lint                 | 2.15.0                   |
| Node.js for router validation | 24.15.0                  |
| External router source        | 1.17.1, commit `7e1274b` |

The proxy uses third-party Go modules for sign-in and translation.
At v0.8.0, `go.mod` requires these directly: `coreos/go-oidc`, `go-jose/go-jose`, `google/uuid`,
`router-for-me/CLIProxyAPI`, `golang.org/x/oauth2` and `golang.org/x/sys`.
The external router source was not edited by this work.
Automated checks used fake providers and dummy credentials.
Approved live checks are recorded separately below.
No service or automatic startup was installed.

## Recorded checks

| Check                                        | Evidence                                                                               |
| -------------------------------------------- | -------------------------------------------------------------------------------------- |
| Formatting and import formatting             | Local Makefile checks passed                                                           |
| Lint, including Go tests                     | Zero issues                                                                            |
| `go vet`                                     | Passed                                                                                 |
| Unit and contract tests                      | Passed against fake providers                                                          |
| Race detector                                | Passed                                                                                 |
| Native build                                 | Passed                                                                                 |
| macOS/Linux amd64/arm64 cross-builds         | Cross-compiled, not executed on non-host targets                                       |
| Repeated integration cases                   | Ten repetitions passed                                                                 |
| Example configuration                        | Both profiles passed `--check` with temporary owner-only dummy files                   |
| Mixed router schema                          | Existing router validator accepted the four-model profile                              |
| Invalid router profile and missing arguments | The development validator rejected both                                                |
| Module inventory                             | At v0.8.0, the binary links 27 third-party modules (`go list -deps`)                   |
| Workflow validation                          | actionlint and zizmor auditor checks passed during initial verification                |
| Git hook validation                          | ShellCheck, shfmt and temporary-repository fixtures passed during initial verification |
| Secret scan                                  | Gitleaks source scan passed with redacted output                                       |
| Documentation                                | Relative links passed, with no broken links                                            |

Run commands are in [development](../CONTRIBUTING.md#build-and-tests).
The test suite does not contact real providers.
Documented client commands use fake `claude` and `curl` functions during tests.

## Coverage

| Gate | Required behavior                       | Current evidence                                                                                             |
| ---- | --------------------------------------- | ------------------------------------------------------------------------------------------------------------ |
| T1   | Strict configuration and private files  | Schema, duplicates, UTF-8, file modes, symlinks, snapshots and check mode                                    |
| T2   | Local HTTP boundary                     | Profile key, Host, browser headers, methods, paths, body/header limits and reserved query names              |
| T3   | Native request fidelity                 | Exact body, model ID, URL path and raw query, including semicolons                                           |
| T4   | Credential isolation                    | OAuth/server-key/no-auth modes, hostile Connection headers and separate profile captures                     |
| T5   | Streaming                               | Early headers/chunks, opaque events, truncation and disconnect cancellation                                  |
| T6   | Failures                                | Upstream status/body, redirects, TLS rejection, header timeout and accepted-generation non-replay            |
| T7   | Resource ownership                      | Overload, slot release, race tests and bounded shutdown                                                      |
| T8   | Catalog                                 | Complete sorted native IDs, mixed-profile inventory and no upstream calls                                    |
| T9   | Public configuration procedure          | Profile-specific commands, no overwrite, reserved-header rejection and local catalog inspection              |
| T10  | Mixed-provider workflow                 | Five scripted turns across four fake upstreams in each profile                                               |
| T11  | Actual Claude Code/provider integration | Scoped live acceptance below, not full compatibility                                                         |
| F1   | Dependency and privacy fitness          | Pinned versions in `go.mod` and focused behavior tests, no separate architecture test yet                    |
| F2   | Scope fitness                           | Behavior tests cover no rewriting, replay, fallback or automatic startup, broader scope tests remain pending |

T7 and T10 do not establish large-history or long-stream capacity guarantees.
Benchmarks and dedicated architecture checks remain open.

## Regression evidence

The implementation work reproduced and corrected these boundary errors:

- Credential headers in informational 1xx responses.
- Credential values in unannounced trailers.
- Rejection of valid raw semicolon queries.
- Replacement of invalid UTF-8 during JSON decoding.
- Acceptance of `apiKey` and `apikey` query parameters.
- Personal connection values in draft work-profile instructions.
- Partial configuration copies after a failed no-overwrite guard.

Regression tests cover these cases.
The query-name fix also covers percent-encoded names and semicolon-separated parameters.

## Live acceptance

These scoped checks ran on 2026-10-30 with explicit operator approval.
They used the released v0.1.0 proxy, Claude Code 2.1.314 and router Mod 1.18.0.
Requests contained synthetic prompts or a synthetic local file, not project code.
The results describe the tested credentials and models, not universal provider support.

| Model              | Observed result                                                                  |
| ------------------ | -------------------------------------------------------------------------------- |
| `claude-haiku-5-5` | Existing personal OAuth and the separate local header worked through Claude Code |
| `deepseek-flash`   | Native SSE, Claude Code replies, Read-tool completion and context hints worked   |
| `glm-5.3-flash`    | Native SSE, Claude Code replies, Read-tool completion and context hints worked   |
| `mimo-v2.6-flash`  | Native SSE, Claude Code replies and Read-tool completion worked                  |
| `kimi-k2.7-code`   | Native SSE, Claude Code replies and Read-tool completion worked                  |
| `MiniMax-M3`       | The tested key returned 401, `token is unusable`, directly and through the proxy |

No proxy authentication fix was needed for that historical MiniMax result.
A later replacement key was reported to work in direct Claude Code.
It was not retested through the proxy.
The old failure must not be treated as a diagnosis of the replacement key.

### Routing and history

One Claude Code conversation completed DeepSeek → GLM → DeepSeek.
The actual router Mod selected each native ID from controlled local classifier advice.
A separate interactive session used the existing Jev classifier successfully.
Tier pins then switched that live session to GLM and back to DeepSeek.

DeepSeek signed thinking history was accepted by GLM in a scoped native request.
GLM tool/thinking history was accepted by MiMo.
MiMo then returned thinking after text, which Kimi rejected on replay.
The proxy returned that error unchanged.
It did not reorder or remove content to force compatibility.

Explicit `thinking: disabled` requests were also rejected by GLM or Kimi in tested cases.
Normal Claude Code sessions still completed through those providers.
Provider parameter subsets and history ordering remain real compatibility limits.
The temporary acceptance profile used only the tested DeepSeek/GLM pair for automatic routing.
That private profile was removed after testing.
It is not the checked-in router example, which also includes Claude and a local model.

### Client behavior

Claude Code reported a 200K window for bare third-party IDs.
With `[1m]` metadata hints, it reported 1M and sent bare native IDs to the proxy.
Only that client metadata behavior was verified, not full-window inference.
The corrected router example preserves those hints outside the proxy catalog.

The client also warned about unrecognized third-party IDs.
Successful requests still completed.
Its usage records labeled those routes `firstParty` with `costBasis: unknown`.
Do not treat the displayed dollar estimates as actual provider invoices.

One DeepSeek client request stalled and was canceled by the bounded test harness.
Later requests succeeded, so no deterministic proxy defect was established.
The native client retried failed MiniMax requests independently.
The proxy itself added no retry or fallback.

### Cancellation and configuration safety

A live stream was closed after its initial event.
The proxy request ended promptly, and a later catalog request and completion succeeded.
This does not prove when the provider stopped billing.

Relevant existing configuration files were hashed before and after the run.
They remained unchanged.
The operator used new private, opt-in files and a manual foreground process.
No work-account acceptance, logout or managed-policy edit was performed.
OAuth expiry and refresh were not forced or certified.
The manual proxy was stopped after acceptance.
Temporary key copies, token files, profiles, launchers and probe artifacts were removed.
No running or ready-to-use private setup is included in this repository.

## Unrun acceptance

These cases remain outside the recorded acceptance:

- Hosted PR CI for the v0.1.1 changes, followed by a separately approved release run.
- MiniMax proxy acceptance with the replacement key.
- Expired OAuth refresh and exhausted-account recovery. Initial OAuth/custom-header coexistence passed the scoped live check.
- Company TLS trust, proxy headers and account identity.
- Provider combinations and features beyond the exact live cases recorded above.
- Subagent behavior across providers. Main-session router and classifier paths passed the scoped live check.
- Native picker discovery and custom-header-only behavior.
- Actual provider usage and billing.
- Long simultaneous streams, growing histories and transport benchmarks.
- Execution of non-host binaries.
- Local-model inference. Ollama was not running, and no model weights were installed.

No test result here authorizes company data transmission or provider spending.
Risks are defined in the [architecture](design.md#risks).

## Release toolchain security

The module minimum and CI/release pins require Go 1.27.5, which fixes the `ReverseProxy` issue [GO-2026-7052](https://pkg.go.dev/vuln/GO-2026-7052). Go 1.27.4 was the earlier minimum: the public advisory [GO-2026-6859](https://pkg.go.dev/vuln/GO-2026-6859) identifies earlier Go 1.27 releases as affected. It describes an HTTP/1 server crash from a `MaxBytesReader` header race. The [Go security announcement](https://groups.google.com/g/golang-announce/c/iY8TY0wWgbM) confirms the fix in Go 1.27.4.

Local `govulncheck` v1.9.0 found no vulnerabilities with Go 1.27.4 and the public database dated 2026-11-11. This is version and scanner evidence, not a reproduction of the crash in this proxy. Hosted CI and published-asset verification remain release gates.

## Model attribution preparation

Synthetic upstream checks cover JSON/SSE body and header disagreement, missing reports, safe identifier boundaries and invalid model types. Recognized 129-byte and unsafe native IDs retain their request bytes and existing display/stats labels, but omit exact forwarded identity metadata. Safe 128-byte IDs, including literal ellipses, retain their exact identity. Other cases cover duplicate headers, control characters, oversized values, body-reader limits and client-header spoofing. Informational responses and trailers do not supply model attribution. Response bytes, status and headers remain unchanged. Tests also require one configured stats route with unchanged cumulative token counts across different provider-reported models.

This evidence does not attest any real backend, served effort, provider bill or account identity. No live Valar request is part of these checks. Publication and hosted release checks remain separate gates.

## Documentation checks

Technical prose uses short STE sentences and stable technical terms.
Formal ASD-STE100 compliance is not certified without the official dictionary and a full review.

The README SVG was rendered and inspected in light and dark themes.
The architecture sequence diagram was rendered and inspected locally.
The PR preview remains the final check for GitHub page layout.

## Two-provider integration for v0.1.3

On 2026-11-01, the development helper was exercised with Claude Code 2.1.316, the installed Router 1.19.1, the selected work account directory and its existing gateway. Only synthetic prompts and one temporary text fixture were used. The personal profile was not called.

- DeepSeek Flash at low effort and Opus at xhigh each returned the expected marker through `connect`.
- One streaming CLI conversation completed pinned DeepSeek low → Opus xhigh → DeepSeek high. Each turn used Read successfully and returned the expected fixture marker.
- Automatic mode then completed a turn; the real Jev classifier was healthy and the router reported its selected native DeepSeek ID. Pins alone are not presented as automatic-transition evidence.
- The opt-in launcher loaded Router without unrelated user plugins or MCP servers. It excluded ordinary instruction files, automatic memory and implicit user/project settings; managed policy remained active.
- Protected settings and the original work launcher layer retained their hashes. The test proxy stopped after the run.

Safe mode was rejected for the final launcher because it disables the Mod hooks. Full user settings were also rejected because explicitly passing them re-enabled unrelated plugins. The final launcher uses minimal settings that enable only Router, with documented context exclusions.

These checks do not certify account identity, OAuth refresh, billing, full-context requests, subagents, or every possible cross-provider thinking history. The displayed costs are estimates, not invoices. No company project was opened and no provider fallback or body translation was added.

## Managed startup preparation

The managed lifecycle work adds process-backed sharing, private startup locking, generation rollover and optional idle shutdown. Local checks on macOS ARM64 cover 24 simultaneous managed dummy clients sharing a broker, client normal exit and SIGKILL, active-stream exclusion from idle shutdown, separate profile/config generations, installed-binary replacement, stale-file rejection and bounded logs. A forwarding load case admits 32 simultaneous 1 MiB requests, rejects the 33rd with 429 and prevents drain until all complete. These are bounded fake-provider checks, not provider quota or performance claims.

A scoped native check used the feature binary and uninstalled chezmoi source launchers with temporary private configuration/runtime directories. Two personal Claude clients selected the personal Router file and shared one broker; a work client selected the work Router file and an independent broker. Closing one personal client kept its broker alive. Both brokers auto-closed after their remaining clients exited. Only `/router` status commands were used: the private broker logs contained zero forwarded generation POSTs. Existing saved OAuth and provider-key files were not copied or rewritten.

Linux AMD64/ARM64 and macOS AMD64 cross-compilation succeeds locally; execution on other hosts belongs to hosted CI. The initial lifecycle/security review found an unobserved control-accept failure path. Bounded recoverable-error backoff, terminal-error propagation and regression checks were added. The follow-up review identified missing shutdown-path/handler-wait regression coverage; both cases now have direct tests. Installed-release acceptance remains a delivery gate.

## Foreground discovery and console preparation

Regression checks cover managed launch reuse of a foreground server's PID/port, duplicate foreground starts, unchanged managed ownership when a foreground invocation finds an existing broker, and manual mode ignoring the configured managed idle timeout. Manual and managed servers use the same generation identity and startup lock.

Console checks cover readable lifecycle/request lines, redirected plain output, explicit ANSI status colors, terminal-control injection rejection and omitted credential attributes. A local pseudo-terminal check with dummy configuration verified real terminal color and NO_COLOR without inference or credentials. Background server logs remain JSON.

## Logging levels, outcomes and stats

Before this change, a stream that the provider cut after its headers was logged as a 200 success: `ReverseProxy` aborts it with `http.ErrAbortHandler` after the access record's status is already set. A regression test now cuts a live stream and requires outcome `upstream_broken` at `warn`.

Table tests cover every outcome and its level, including client hang-ups before and during a stream. Usage-reader tests feed one SSE stream in 1-byte, 7-byte, 64-byte and whole chunks and require the same tokens and stop reason. They also cover a streamed `error` event, an oversized line, a JSON message and error body, a body over the 1 MiB limit, and rejection of unsafe provider labels and request IDs. Integration tests check that at `info` successful catalog requests and token counts without retries write no record and a provider 429 writes one `warn` record; that a successful stream writes a `debug` record with usage, stop reason, request ID and time to first byte; that retry causes are logged as `529,529`; and that stats count tokens, outcomes and latency. Stats tests check that summaries cover only new traffic, leave out catalog reads and log the remainder at shutdown. Managed tests check that the log keeps one previous private file and that only `status` replies carry stats. A configuration test checks that `runtime.log_level` replaces the terminal default.

A local smoke run used the built binary and a fake provider on loopback with dummy keys: one catalog read, one streamed success with usage, one provider 529 with a request ID, and one wrong local key. The terminal showed no catalog line, three request lines with time to first byte, tokens, error type and request ID where they applied, and two `STATS` lines at shutdown. `status` returned matching per-route counts. No real provider was called.

## Prompt caching for v0.7.0

- Return marks: unit, route and fuzz tests cover the marked bytes, the breakpoint limit, TTL order, expiry, the lookback edge and the skip cases. The four-breakpoint request shape comes from a Claude Code 2.1.348 capture against a local fake API.
- Return marks, live: on 2026-12-16, with the user's approval, a build of `bec424a` ran one Claude Code session on the personal login without the Router plugin. Usage comes from the Claude Code transcript, because v0.7.0 records no tokens on OAuth routes (fixed in v0.7.1).
  - Sonnet turn: read 25,536, wrote 26,949 (1-hour TTL).
  - Detour of 10 Haiku requests (nine Read steps, then a final reply): all `ok`, no mark.
  - Return to Sonnet 39 seconds later: `return_mark` was set, read 52,474 and wrote 1,929. The return read the whole earlier prompt, not only tools and system.
  - The run had no unmarked control. The relay adds the mark only when the newest breakpoint is at least 20 blocks past the remembered one, beyond the API's lookback.
- Claude Code 2.1.348 sends its first system-role message as a marked array in the first turn and as a plain string later. The second turn of a session therefore rewrites the conversation once (about 27K tokens here). The relay forwards these bytes unchanged.
- Codex misses: a 60-day transcript analysis found that continuation misses on `gpt-6.2-sol` (13.6% of main requests) stopped after the v0.6.5 conversation cache key: no misses in about 1,200 later main requests per GPT model. The opt-in `cache_diagnostics` record classifies any misses that remain.
- Codex prewarm: on 2026-12-16, with the user's approval, one request through `~/.codex` to `gpt-6.1-terra` with `prompt_cache_options: {"prewarm": true}` returned HTTP 400 `invalid_parameter`: "prompt_cache_options is not supported on this model". The relay does not send the option. The planned second request was not sent.

## Auto Mode tool review

Local tests cover native JSON and SSE replies, translated tool calls, and unchanged upstream review on non-opted-in routes. Fake classifiers cover the Chat Completions, direct and wrapped System One, and OpenAI Decisions wire formats. Rejected IDs, malformed probabilities or SSE, refusals, partial tool input, and omitted user instructions do not produce permissive verdicts.

On 2026-12-23, Claude Code 2.1.357 in `auto` mode used a source build through the personal Codex route to `gpt-6-luna`. The first run returned a synthetic file marker but sent no request to the classifier: the relay marked the review unavailable because a user-message block exceeded 2,000 bytes. A local fixture then captured an ordinary 3,698-byte client context block. The relay now budgets user and mid-conversation system text separately from visible assistant and tool evidence, without silently cutting either. Local regression cases preserve a user block larger than 24 KiB and retain a later system restriction in order. They also require a non-permissive result when history is over budget or contains unsupported input.

After the fix:

- **Live generation:** A second personal Codex run with `gpt-6-luna` produced one proposed Read. The loopback System One endpoint returned `not_flagged` for that call; Claude Code completed Read and returned the file marker. The Codex credential was unchanged.
- **Local client verdicts:** Two real Claude Code sessions used a loopback Messages generator and a loopback System One classifier. One Read completed after `not_flagged`. One Write returned an error after `flagged` and did not create the synthetic file. Each session sent one classifier request.
- **Linked history:** Claude Code 2.1.358 used one loopback session for both an allowed Read and a denied Write. The second classifier request included the prior Read result and its linked call. Claude Code returned a Write error, and the synthetic file was not created.
- **Not verified:** A denied action with a hosted generation model, live classifier endpoints through the relay, and other native model providers in Claude Code. The fixture results do not calibrate the threshold or measure classifier accuracy.

## OAuth usage for v0.7.1

- Before the fix, a route test with a fake upstream that compresses on request reproduced the gap: on an `oauth_passthrough` route a client `Accept-Encoding: gzip` produced a gzip response and a record without tokens. `Accept-Encoding: identity` produced the tokens.
- After the fix, `TestOAuthUsageWhenClientAcceptsCompression` asserts that the client gets the uncompressed stream and the record carries input, cache read and cache write tokens. `TestOutboundAuth` asserts that no route forwards the client's `Accept-Encoding`. No provider call was made.

## Codex errors for v0.8.0

On 2026-12-22, with the user's approval, synthetic requests ran through `~/.codex` and `~/.codex-work` to `gpt-6-luna`.

- Oversized request: 1.5 million repeated words on the personal login. The backend sent `response.created`, `response.in_progress` and `response.metadata`, then an `error` event with `context_length_exceeded`. v0.7.1 answered a stream with 200 and an `api_error` event, and a non-stream request with 502. A build of the release changes answered both with 400 `Prompt is too long`.
- Start of a stream: in a normal reply, `response.output_item.added` came in the same millisecond as `response.created`. Holding the start adds no visible delay.
- Translator 8.1.35: a conversation with thinking, a tool call, a tool result and a streamed follow-up completed on both logins.
- Claude Code 2.1.355 against a local fake API: after the 400 it compacted the history, and the session continued. After the 502, and after an `error` event in a 200 stream, it did not compact. This was not repeated with a full-size conversation on the real backend.
- Not tested: a rejected Codex credential on the real backend, and how long Codex stays silent during high-effort reasoning.

## Quota endpoint for v0.10.0

- **Contract:** `TestQuotaSnapshotContract` sends Codex replies (200, 429 and a 503 without quota headers) and a Synthetic poll through fake providers. It compares the endpoint with `testdata/quota-v1.json` byte for byte. It also checks that the reply and the log have no key, balance, request limit, account ID or provider error text.
- **Unknown values:** Tests cover missing, non-numeric, negative and out-of-range values, expired windows, a failed or changed Synthetic reply, a poll without an answer, a poll shared by concurrent readers, and a new sign-in under the same upstream.
- **Live, 2026-12-27:** An isolated build of this change, before the review fixes, sent one short `gpt-6-luna` request on a personal Codex login. The reply had `x-codex-primary-*` and `x-codex-secondary-*` headers. `primary` was a 604800-second window. `secondary` had no reset time and the endpoint left it out. A poll of the Synthetic quota endpoint gave a weekly reading, also after the review fixes. Values were not recorded.
- **Older proxy, 2026-12-27:** An isolated v0.9.0 process answered the path with a local 404.
- **Not verified:** A live 429 with quota headers, quota headers on `chatgpt_plan`, and the limit families that the proxy ignores.

## Codex credential reuse

On 2026-11-28, the feature branch was exercised on macOS ARM64 with Claude Code 2.1.332, Router 1.33.1 and the existing ChatGPT grants on this machine. Only synthetic prompts were used. No refresh was forced, so the existing grants were not rotated.

- `--check` accepted one profile with four upstreams: `~/.codex`, `~/.codex-work`, Pi `openai-codex-work` and Pi `openai-codex-personal`.
- Manual Messages requests returned `OK` for `gpt-6.2-sol`, `gpt-6.2-astra`, `gpt-6.1-terra` and `gpt-6-luna` through `~/.codex-work`; the broker log reported matching forwarded and body-reported model IDs.
- The same request returned `OK` through `~/.codex`, Pi work and Pi personal credentials.
- A streamed request returned Anthropic `message_start` through `message_stop`.
- `claude-proxy run` with Claude Code returned `ASTRA` for `gpt-6.2-astra`. A Read tool turn returned the first README line after two routed requests.
- A visible agterm session (`codex-proxy-live`) ran the same `claude-proxy run` command and printed `AGTERM`; the completed output remains in the session.
- A temporary router profile (`provider codex-gpt`) reported `routing on` for the tier model. `lowthink` moved a session started on `gpt-6.2-sol-router` to `gpt-6.2-sol`; broker stats show the routed request on `codex-work`.
- The Anthropic subscription was not called: the account had reached its monthly limit. Only GPT routes were exercised.
- Refresh and write-back were not exercised against a live grant. Unit tests cover rotation, lock reuse, a read-only or unwritable store, a write that is rejected and later repaired, an unavailable token service, a grant rotated by another process, a lost reply, a response without a new refresh token, legacy and issuer-checked logins, and Pi lock replacement with a fake token service.

The temporary router profile was removed after the run. No saved credential was rewritten or copied.

### Relay request diagnostics

Use the `X-Relay-Request-Id` response header to find the request record when the log level includes it. Each client retry has a new ID. The relay does not send this ID to the provider. Successful Messages requests have one short record at `info` or one detailed record at `debug`. Successful catalog requests and token counts without retries stay at `trace`. Retried token counts have a detailed record at `info`. Retry details remain in the completion record.

Failure records can include bounded `failure_origin` and `failure_cause` fields. They do not contain raw errors or provider messages. `credential_error` is separate from local `busy`. An unexpected panic records `internal_error` and keeps the status sent to the client.
