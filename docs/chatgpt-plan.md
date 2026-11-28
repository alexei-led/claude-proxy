# Use your ChatGPT subscription in Claude Code

Sign in once, add a GPT route, and select it from Claude Code. The same mixed profile can send a GPT turn to your ChatGPT plan, a Claude turn to your Anthropic subscription, and a DeepSeek turn to your API-key account. Each model ID selects one upstream. Several agents using the same profile can share the broker and ChatGPT registration.

## 1. Use a build with subscription support

You need Claude Code and a build of `claude-proxy` that includes `codex-login`. To try [PR #18](https://github.com/alexei-led/claude-proxy/pull/18) before its first release, run these commands from the repository root with Go 1.27.4 or later. The PATH setting selects the preview binary for this terminal and for launchers such as `ce`.

```sh
git fetch origin pull/18/head
git worktree add --detach ../claude-proxy-plan-preview FETCH_HEAD
cd ../claude-proxy-plan-preview
make build
export PATH="$PWD/bin:$PATH"
claude-proxy --version
```

If you already have a build with this feature, use it directly. The fresh-profile instructions below copy a file from the repository checkout.

## 2. Authorize your subscription

```sh
config_root="${XDG_CONFIG_HOME:-$HOME/.config}/claude-proxy"
claude-proxy codex-login --account-dir "$config_root/accounts/personal"
```

Open the printed URL in a browser on the same machine. Select the ChatGPT account or workspace whose plan you want to use, approve plan access, and return to the terminal. The account directory contains renewable credentials. Keep it private and outside your dotfiles repository. Run the same command again if the grant expires or you revoke it. Use a different directory for a work account.

This login authorizes **claude-proxy** with OpenAI. An existing Codex CLI login alone does not authorize the proxy. An OpenAI Platform key is unnecessary for this route. [OpenAI plan authorization](https://developers.openai.com/siwc/token-sharing-open-source)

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
      "auth": {"mode": "chatgpt_plan", "account_dir": "accounts/personal"}
    }
  },
  "models": {
    "gpt-6.2-sol": {"upstream": "codex", "display_name": "GPT via ChatGPT plan"}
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

`--check` validates local configuration. To verify inference, ask GPT to read a file and summarize it. Check the app's activity in [ChatGPT usage settings](https://chatgpt.com/settings/usage). In the demo profile, select `/model claude-opus-5-5` for the next turn, then `/model gpt-6.2-sol` to switch back. The Claude route uses the subscription signed in to Claude Code.

If your dotfiles provide **`ce mp`**, start a new `ce mp` session after applying the updated personal profile. For a deterministic first check, use the explicit launch above with automatic routing disabled. For automatic routing, add the same GPT ID to your `model-proxy-router.json` model catalog and select it in the desired route. Existing agents keep their current broker generation. [Router and proxy configuration](configuration.md#router-profile-selection)

## Optional API keys

| What you want to use | How to configure it | Where to check usage |
| --- | --- | --- |
| GPT with a ChatGPT subscription | `chatgpt_plan` and `codex-login`, as above | ChatGPT |
| DeepSeek with its API key | `bearer` and a private `key_file`. See [personal.json](../examples/personal.json). | DeepSeek |
| GPT via OpenRouter | OpenRouter's native Messages endpoint and an OpenRouter bearer key | OpenRouter |
| GPT billed directly to OpenAI Platform | Direct OpenAI API-key support is not implemented. A `bearer` route forwards Anthropic Messages; it does not translate them into Responses. | — |

For OpenRouter, add the following members to the mixed profile. Save your **OpenRouter** key in `secrets/openrouter-personal.key` relative to the profile, owned by your user with mode `0600` or `0400`. OpenRouter receives the conversation on turns routed to this model. [OpenRouter Claude Code integration](https://openrouter.ai/docs/cookbook/coding-agents/claude-code-integration)

```json
{
  "upstreams": {
    "openrouter": {
      "messages_url": "https://openrouter.ai/api/v1/messages",
      "auth": {"mode": "bearer", "key_file": "secrets/openrouter-personal.key"}
    }
  },
  "models": {
    "openai/gpt-5.4": {"upstream": "openrouter", "display_name": "GPT via OpenRouter"}
  }
}
```

## Troubleshooting and limits

| Symptom | What to check |
| --- | --- |
| `codex-login` returns the general config usage error | Run `command -v claude-proxy` and make sure PATH selects the subscription-enabled build. |
| The catalog contains GPT but the first request fails | Confirm that login and `account_dir` refer to the same directory, the selected account granted plan access, and the model is available to it. |
| The session selects a different model | Check the active router profile and its per-turn rules. `/router` shows the selected profile when the router plugin is installed. |
| One of several agents receives a 429 | Check the broker's global `max_inflight` and the account's plan limits. All agents using that account share its quota. |

The ChatGPT plan route supports Messages requests with streaming or JSON replies and always streams from OpenAI. Its limits are 32 MiB per upstream event and 64 MiB per upstream stream. The plan endpoint does not accept a per-request output-token cap. The broker returns 404 for token counting on this route.

The adapter preserves GPT reasoning for later GPT turns and removes its marked reasoning blocks when handing history to a native provider. Tool calls and results stay in the conversation. Histories created outside this broker or compacted by the client require a live compatibility check. [Verification coverage](verification.md)
