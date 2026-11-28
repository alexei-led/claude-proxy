# ChatGPT plan models in Claude Code

Authorize this installation with an eligible ChatGPT account. This uses OpenAI's [plan usage flow](https://developers.openai.com/siwc/token-sharing-open-source) and creates a separate grant with its own rotating refresh token. Your existing Codex CLI session stays under Codex's control.

```sh
claude-proxy codex-login --account-dir "$HOME/.config/claude-proxy/accounts/personal"
```

Open the printed authorization URL on the same machine, select your account and grant plan usage. Review the app's limits in [ChatGPT usage settings](https://chatgpt.com/settings/usage). Use a separate account directory for a work registration. Keep the directory private and outside source control. Repeat the command for reauthorization.

In your personal proxy configuration add this member under `upstreams`:

```json
"codex": {
  "messages_url": "https://api.openai.com/v1/responses",
  "auth": {"mode": "chatgpt_plan", "account_dir": "accounts/personal"}
}
```

Under `models`, add the exact slug your account can use. For example:

```json
"gpt-6.2-sol": {"upstream": "codex", "display_name": "GPT via ChatGPT"}
```

Launch a new mixed session with the updated profile and select that model. To route automatically, use the same ID in the corresponding claude-router profile. In a chezmoi installation, edit the source profile.

The broker exchanges Anthropic messages, tool calls and results with OpenAI Responses using the embedded CLIProxyAPI translator. Both streaming and ordinary Messages clients use a streamed, stateless upstream request. Each request owns its translator state. The route always uses the fixed public Responses URL, sends only its own access token and sends no inbound query parameters. Only native routes support a configured token-count endpoint. The plan endpoint does not accept a per-request generation token cap. ChatGPT account limits apply across agents. Endpoint errors and broken streams never trigger a generation replay. The translated route bounds a single upstream event to 32 MiB and a whole upstream stream to 64 MiB, including the terminal event.

The adapter marks its own reasoning signatures. When a conversation returns to GPT, the broker restores the original signature. When switching to a native provider within a mixed profile, it removes those marked reasoning blocks while keeping tool calls and results. Older externally generated histories and histories resumed outside the mixed broker do not have this guarantee.

To verify a real account, ask GPT to read two files, hand the results to Claude for comparison and switch back to GPT. Run two agents concurrently, cancel one while streaming, and verify the other still finishes. Check plan usage in ChatGPT. Automated tests use synthetic data and cannot establish account entitlement or billing.
