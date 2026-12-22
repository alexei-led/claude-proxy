# Use your ChatGPT subscription in Claude Code

Sign in once, add a GPT route, and select it from Claude Code. The same mixed profile can send a GPT turn to your ChatGPT plan, a Claude turn to your Anthropic subscription, and a DeepSeek turn to your API-key account. Each model ID selects one upstream. Several agents using the same profile can share the broker and ChatGPT registration.

## Choose your path

| You already have                                             | Route                                     | Credential                                           |
| ------------------------------------------------------------ | ----------------------------------------- | ---------------------------------------------------- |
| Codex CLI or Pi signed in to the account you want            | `codex_oauth` reuse — no separate sign-in | An existing `~/.codex*` home or Pi `auth.json` entry |
| No Codex/Pi sign-in, or you want a grant separate from Codex | `codex-login` and `chatgpt_plan`          | A new browser sign-in for `claude-proxy`             |

Reuse is the route that works for business and other work workspaces. It uses the same client and endpoint as Codex CLI and Pi. The two routes can live in one profile.

## 1. Install claude-proxy

Install Claude Code and claude-proxy v0.6.0 or later. For a fresh Homebrew install, run `brew install alexei-led/tap/claude-proxy`. To upgrade an existing installation:

```sh
brew update
brew upgrade alexei-led/tap/claude-proxy
claude-proxy --version
```

The fresh-profile example below uses a file from the repository. To get a checkout matching this release:

```sh
git clone --branch v0.6.0 --depth 1 https://github.com/alexei-led/claude-proxy.git
cd claude-proxy
```

## 2. Authorize your subscription

```sh
config_root="${XDG_CONFIG_HOME:-$HOME/.config}/claude-proxy"
claude-proxy codex-login --account-dir "$config_root/accounts/personal"
```

Open the printed URL in a browser on the same machine. Select the ChatGPT account or workspace whose plan you want to use, approve plan access, and return to the terminal. The account directory contains renewable credentials. Keep it private and outside your dotfiles repository. Run the same command again if the grant expires or you revoke it. Use a different directory for a work account.

This login authorizes **claude-proxy** with OpenAI. An existing Codex CLI or Pi login can be reused instead; see [Reuse an existing Codex CLI or Pi sign-in](#reuse-an-existing-codex-cli-or-pi-sign-in). An OpenAI Platform key is unnecessary for either route. [OpenAI plan authorization](https://developers.openai.com/siwc/token-sharing-open-source)

### Reuse an existing Codex CLI or Pi sign-in

An existing Codex CLI or Pi login can authorize the proxy without another browser sign-in. This route uses the same OpenAI client and the same `chatgpt.com/backend-api/codex/responses` endpoint as those tools. It is the route that works for business and other work workspaces, and it does not use `codex-login` or the `chatgpt_plan` registration.

```mermaid
flowchart LR
    CC["Claude Code"] -->|"Messages + local key"| B["claude-proxy broker"]
    B -->|"codex_home"| H["Codex home<br/>~/.codex or ~/.codex-work"]
    B -->|"credential_file + credential"| P["Pi auth.json<br/>openai-codex-*"]
    H -->|"Bearer + chatgpt-account-id"| O["ChatGPT Codex backend"]
    P -->|"Bearer + chatgpt-account-id"| O
    B -->|"other model ID"| A["Anthropic subscription"]
```

Name a Codex home (`codex_home`) or a Pi credential (`credential_file` plus `credential`):

```json
{
  "upstreams": {
    "codex-personal": {
      "messages_url": "https://chatgpt.com/backend-api/codex/responses",
      "auth": { "mode": "codex_oauth", "codex_home": "~/.codex" }
    },
    "codex-work": {
      "messages_url": "https://chatgpt.com/backend-api/codex/responses",
      "auth": { "mode": "codex_oauth", "codex_home": "~/.codex-work" }
    },
    "pi-work": {
      "messages_url": "https://chatgpt.com/backend-api/codex/responses",
      "auth": {
        "mode": "codex_oauth",
        "credential_file": "~/.pi/agent/auth.json",
        "credential": "openai-codex-work"
      }
    }
  },
  "models": {
    "codex/gpt-6.2-sol": {
      "upstream": "codex-personal",
      "upstream_model": "gpt-6.2-sol"
    },
    "codex-work/gpt-6.2-sol": {
      "upstream": "codex-work",
      "upstream_model": "gpt-6.2-sol"
    },
    "pi-work/gpt-6.2-sol": {
      "upstream": "pi-work",
      "upstream_model": "gpt-6.2-sol"
    }
  }
}
```

There is no profile limit. Add one upstream per Codex home or Pi credential and one model entry per public ID. The [four-profile example](../examples/codex-reuse.json) adds a second Pi credential, the four work models and the Claude route.

To install that example as a standalone profile from a checkout:

```sh
config_root="${XDG_CONFIG_HOME:-$HOME/.config}/claude-proxy"
(
  set -euC
  umask 077
  mkdir -p "$config_root/secrets"
  if [ ! -e "$config_root/secrets/codex-reuse-access.key" ]; then
    openssl rand -hex 32 > "$config_root/secrets/codex-reuse-access.key"
  fi
  cat examples/codex-reuse.json > "$config_root/codex-reuse.json"
)
claude-proxy --config "$config_root/codex-reuse.json" --check
claude-proxy run --config "$config_root/codex-reuse.json" -- claude --model codex-work/gpt-6.2-sol
```

`codex_home` points at a directory containing `auth.json`, so `~/.codex` and `~/.codex-work` are separate profiles. `credential_file` points at a Pi `auth.json`; `credential` selects its provider key, such as `openai-codex-work`. Paths may be absolute, relative to the profile, or start with `~/`. The credential file must be owned by you with mode `0600` or `0400`, and must not be a symlink. `--check` validates the selected credential without contacting OpenAI.

A Codex access token lasts about ten days. When less than five minutes remain, the proxy takes the same write lock as Codex or Pi, re-reads the file, refreshes with the Codex OAuth client, and writes the new access and refresh tokens back before returning. A rotation the owning tool already persisted is reused on re-read. Set the file to `0600` to allow renewal; a `0400` file is used until expiry and then rejected. If the store cannot take a rotated grant, the proxy keeps that grant in memory and retries the write when the store recovers.

```mermaid
sequenceDiagram
    participant P as claude-proxy
    participant L as Codex/Pi lock
    participant F as auth.json
    participant O as auth.openai.com
    P->>L: acquire owner lock
    P->>F: re-read credential
    alt token still valid
        P-->>P: reuse the new token
    else expiring
        P->>O: refresh_token + Codex client
        O-->>P: access + refresh
        P->>F: write rotated grant
    end
    P->>L: release
```

The [credential reuse example](../examples/codex-reuse.json) maps these work models.
Check your account's catalog before switching. [GPT-6.3 Astra](https://developers.openai.com/api/docs/models/gpt-6.3-astra)
replaces Astra 6.2 in this example, not in existing profiles. The [earlier live checks](verification.md) used Astra 6.2.

| Model     | Catalog slug    |
| --------- | --------------- |
| Sol 6.2   | `gpt-6.2-sol`   |
| Astra 6.3 | `gpt-6.3-astra` |
| Terra 6.1 | `gpt-6.1-terra` |
| Luna 6    | `gpt-6-luna`    |

Other accounts can have a different catalog. Query it with `GET https://chatgpt.com/backend-api/codex/models` using that account's token, then map the public ID to the slug with `upstream_model`, as in the example. The two modes can coexist: `chatgpt_plan` uses the separate sign-in from step 2, and `codex_oauth` reuses Codex or Pi.

Claude Code does not know GPT catalog IDs. It warns once and assumes a 1m-token window. Follow [Correct the window for a gateway or custom model ID](https://code.claude.com/docs/en/model-config#correct-the-window-for-a-gateway-or-custom-model-id) to set the window for each ID. The proxy forwards the ID unchanged.

### Route reused models with claude-model-router

Set `router_provider` in the proxy profile and create the matching `<name>-router.json` in the Claude Code profile directory (`~/.claude` by default). `claude-proxy run` exports `CLAUDE_ROUTER_PROVIDER` for the child. Keep the router model `id` identical to the proxy `models` key.

| Router model key | Router `id` (proxy catalog ID) | `billing` | `account`    |
| ---------------- | ------------------------------ | --------- | ------------ |
| `gpt`            | `codex-work/gpt-6.2-sol`       | `plan`    | `codex-work` |
| `pi`             | `pi-work/gpt-6.2-sol`          | `plan`    | `pi-work`    |

The router's `account` field groups quota signals. The model ID selects the credential and upstream; the router does not know either. A route can mix a GPT model with Claude or DeepSeek, because every ID is an explicit proxy catalog entry.

```json
{
  "router_provider": "codex-mixed"
}
```

```json
{
  "baselineTier": "low",
  "mode": "balanced",
  "models": {
    "gpt": {
      "id": "codex-work/gpt-6.2-sol",
      "input": 1,
      "output": 1,
      "cacheRead": 0,
      "contextWindow": 1000000,
      "billing": "plan",
      "account": "codex-work",
      "efforts": ["low", "high"],
      "strength": 4,
      "imageInput": true
    }
  },
  "routes": {
    "micro": { "model": "gpt", "effort": "low" },
    "low": { "model": "gpt", "effort": "low" },
    "medium": { "model": "gpt", "effort": "high" },
    "high": { "model": "gpt", "effort": "high" }
  }
}
```

The router reports `routing on` when the session starts on a model a tier routes to. `/router` prints that state, including under `claude -p`.

## 3. Choose your profile

### First installation

From the repository checkout, install the [complete example](../examples/chatgpt-personal.json). It includes GPT and Claude subscription routes and uses a separate demo filename. The generated local key authenticates Claude Code to the broker. Only the broker sees the OpenAI plan credential.

```sh
(
  set -euC
  umask 077
  mkdir -p "$config_root/secrets"
  if [ ! -e "$config_root/secrets/chatgpt-demo-access.key" ]; then
    openssl rand -hex 32 > "$config_root/secrets/chatgpt-demo-access.key"
  fi
  if [ ! -e "$config_root/chatgpt-demo.json" ]; then
    cat examples/chatgpt-personal.json > "$config_root/chatgpt-demo.json"
  fi
)
proxy_config="$config_root/chatgpt-demo.json"
```

### Existing mixed profile or chezmoi

Keep your existing local access key, Claude route, DeepSeek route and model IDs. Merge the following two members into the corresponding objects in your personal profile. For chezmoi, edit the managed source for `~/.config/claude-proxy/personal.json` and apply the change. The example model slug is `gpt-6.2-sol`; use a slug available to your account.

```json
{
  "upstreams": {
    "codex": {
      "messages_url": "https://api.openai.com/v1/responses",
      "auth": { "mode": "chatgpt_plan", "account_dir": "accounts/personal" }
    }
  },
  "models": {
    "gpt-6.2-sol": {
      "upstream": "codex",
      "display_name": "GPT via ChatGPT plan"
    }
  }
}
```

```sh
proxy_config="$config_root/personal.json"
```

Relative account directories resolve from the profile file's directory. `accounts/personal` in either example resolves to the directory used for login above.

## 4. Verify the route

```sh
claude-proxy --config "$proxy_config" --check
claude-proxy run --config "$proxy_config" -- claude --model gpt-6.2-sol
```

`--check` validates local configuration. To verify inference, ask GPT to read a file and summarize it. Check the app's activity in [ChatGPT usage settings](https://chatgpt.com/settings/usage). In the demo profile, select `/model claude-opus-5-6` for the next turn, then `/model gpt-6.2-sol` to switch back. The Claude route uses the subscription signed in to Claude Code.

If your dotfiles provide **`ce mp`**, start a new `ce mp` session after applying the updated personal profile. For a deterministic first check, use the explicit launch above with automatic routing disabled. For automatic routing, add the same GPT ID to your `model-proxy-router.json` model catalog and select it in the desired route. Existing agents keep their current broker generation. [Router and proxy configuration](configuration.md#router-profile-selection)

## Personal and work subscriptions in one broker

Use a build that supports `upstream_model` and the [two-account profile](../examples/chatgpt-accounts.json) from the same revision. Each upstream names one registration directory. The model table maps each public ID to an upstream and the OpenAI model slug. Prefixes are ordinary text in exact IDs. A third subscription needs one more directory, upstream and model entry.

From the checkout, complete the first-install instructions above to create the private broker key. Then run:

```sh
config_root="${XDG_CONFIG_HOME:-$HOME/.config}/claude-proxy"
claude-proxy codex-login --account-dir "$config_root/accounts/work"
proxy_config="$config_root/chatgpt-accounts.json"
( set -C; umask 077; cat examples/chatgpt-accounts.json > "$proxy_config" )
claude-proxy --config "$proxy_config" --check
```

Select the work account or workspace in the browser. The personal route uses the `accounts/personal` registration from step 2. If your work plan requires an organizational gateway, check whether your organization permits this direct OpenAI endpoint before enabling the work route. Codex CLI homes, router settings and credentials are independent of these registrations.

Launch two Claude Code agents in separate terminals with the same config:

```sh
claude-proxy run --config "${XDG_CONFIG_HOME:-$HOME/.config}/claude-proxy/chatgpt-accounts.json" -- claude --model codex/gpt-6.2-sol
```

```sh
claude-proxy run --config "${XDG_CONFIG_HOME:-$HOME/.config}/claude-proxy/chatgpt-accounts.json" -- claude --model codex-work/gpt-6.2-sol
```

For `ce mp`, merge the example's upstreams and models into the profile it loads. In the router catalog, copy your GPT model settings into two entries and set the following fields. In tier rules, `routes.<tier>.model` selects the router entry by its key.

| Router model key | Router model `id` (proxy catalog ID) | `billing` | `account`    |
| ---------------- | ------------------------------------ | --------- | ------------ |
| `codex`          | `codex/gpt-6.2-sol`                  | `plan`    | `codex`      |
| `codex-work`     | `codex-work/gpt-6.2-sol`             | `plan`    | `codex-work` |

The router's `account` field groups quota signals. The model ID determines which credential the proxy uses. The proxy returns upstream failures to the caller. If your router can choose an alternative model, limit its candidates to accounts permitted for the session. A shared broker key authorizes every route it exposes. For clients that must only use one account, use separate broker configs, ports and access keys.

Switching the model in an existing conversation sends its visible history and tool results to the selected account. Start a new session to keep personal and work conversations separate. Broker-marked encrypted reasoning is replayed only within its original registration. Older unscoped reasoning is omitted on replay.

## Optional API keys

| What you want to use                   | How to configure it                                                                                                                        | Where to check usage |
| -------------------------------------- | ------------------------------------------------------------------------------------------------------------------------------------------ | -------------------- |
| GPT with a ChatGPT subscription        | `chatgpt_plan` and `codex-login`, as above                                                                                                 | ChatGPT              |
| DeepSeek with its API key              | `bearer` and a private `key_file`. See [personal.json](../examples/personal.json).                                                         | DeepSeek             |
| GPT via OpenRouter                     | OpenRouter's native Messages endpoint and an OpenRouter bearer key                                                                         | OpenRouter           |
| GPT billed directly to OpenAI Platform | Direct OpenAI API-key support is not implemented. A `bearer` route forwards Anthropic Messages; it does not translate them into Responses. | —                    |

For OpenRouter, add the following members to the mixed profile. Save your **OpenRouter** key in `secrets/openrouter-personal.key` relative to the profile, owned by your user with mode `0600` or `0400`. OpenRouter receives the conversation on turns routed to this model. [OpenRouter Claude Code integration](https://openrouter.ai/docs/cookbook/coding-agents/claude-code-integration)

```json
{
  "upstreams": {
    "openrouter": {
      "messages_url": "https://openrouter.ai/api/v1/messages",
      "auth": {
        "mode": "bearer",
        "key_file": "secrets/openrouter-personal.key"
      }
    }
  },
  "models": {
    "openai/gpt-5.4": {
      "upstream": "openrouter",
      "display_name": "GPT via OpenRouter"
    }
  }
}
```

## Troubleshooting and limits

| Symptom                                              | What to check                                                                                                                                 |
| ---------------------------------------------------- | --------------------------------------------------------------------------------------------------------------------------------------------- |
| `codex-login` returns the general config usage error | Run `command -v claude-proxy` and make sure PATH selects the subscription-enabled build.                                                      |
| The catalog contains GPT but the first request fails | Confirm that login and `account_dir` refer to the same directory, the selected account granted plan access, and the model is available to it. |
| The session selects a different model                | Check the active router profile and its per-turn rules. `/router` shows the selected profile when the router plugin is installed.             |
| One of several agents receives a 429                 | Check the broker's global `max_inflight` and the account's plan limits. All agents using that account share its quota.                        |

The ChatGPT plan route supports Messages requests with streaming or JSON replies and always streams from OpenAI. Its limits are 32 MiB per upstream event and 64 MiB per upstream stream. The plan endpoint does not accept a per-request output-token cap. The broker returns 404 for token counting on this route.

The adapter preserves GPT reasoning for later turns on the same registration and removes its marked reasoning blocks when handing history to a native provider. Tool calls and results stay in the conversation. Histories created outside this broker or compacted by the client require a live compatibility check. [Verification coverage](verification.md)
