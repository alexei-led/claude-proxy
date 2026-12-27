# claude-proxy

Use **your ChatGPT subscription for GPT and your Claude subscription for Claude** in the same Claude Code session. Multiple agents can share one local broker. Choose a model yourself or let [claude-model-router](https://github.com/alexei-led/claude-router) pick one each turn.

For mixed Valar, DeepSeek, Z.ai, and Codex profiles, the proxy can [review Claude Code Auto Mode tool calls](docs/configuration.md#auto-mode-tool-review) with a separate classifier endpoint. No LiteLLM required.

## Start with your ChatGPT subscription

1. Sign in once on the machine that runs the broker. Open the printed URL and approve plan usage for `claude-proxy`.

   ```sh
   claude-proxy codex-login --account-dir "${XDG_CONFIG_HOME:-$HOME/.config}/claude-proxy/accounts/personal"
   ```

2. Add the `codex` upstream and a GPT model ID to your profile. The [subscription quickstart](docs/chatgpt-plan.md) has copyable commands for a first installation and the exact changes for an existing mixed profile.
3. Start Claude Code. With the example profile installed by the quickstart:

   ```sh
   claude-proxy run --config "${XDG_CONFIG_HOME:-$HOME/.config}/claude-proxy/chatgpt-demo.json" -- claude --model gpt-6.2-sol
   ```

The proxy uses a separate OpenAI authorization for your account, or reuses an existing Codex CLI or Pi sign-in with `codex_oauth` — including for work workspaces. Claude Code keeps its own Anthropic login. GPT model availability depends on the selected ChatGPT account. [Complete two-subscription example](examples/chatgpt-personal.json) · [Credential reuse example](examples/codex-reuse.json) · [Verify plan usage](https://chatgpt.com/settings/usage)

```mermaid
flowchart TD
    A["Claude Code sessions"] --> B["Shared claude-proxy broker"]
    B -->|"GPT model ID · chatgpt_plan"| C["Built-in Messages to Responses translator"]
    B -->|"GPT model ID · codex_oauth"| G["Existing Codex CLI or Pi credential"]
    C --> D["OpenAI · ChatGPT plan"]
    G --> D
    B -->|Claude model ID| E["Anthropic · Claude subscription"]
    B -->|DeepSeek model ID| F["DeepSeek · provider API key"]
```

## API keys

For a Valar work account, use Valar CLI SSO in a mixed profile. Connect [directly to Valar](docs/configuration.md#direct-valar-sso-for-work-models) or through a [trusted gateway](docs/configuration.md#trusted-valar-gateway), which also accepts a Valar key.

DeepSeek and other providers with an Anthropic Messages endpoint can use their own keys alongside both subscriptions. For GPT billed through a gateway, see the [OpenRouter key example](docs/chatgpt-plan.md#optional-api-keys). Direct OpenAI Platform API-key billing is currently unsupported. The built-in GPT route uses the ChatGPT plan grant.

## Install

Released builds are available through Homebrew:

```sh
brew install alexei-led/tap/claude-proxy
```

For [personal and work accounts on one broker](docs/chatgpt-plan.md#personal-and-work-subscriptions-in-one-broker) or single-account ChatGPT subscription setup, follow the [login and routing guide](docs/chatgpt-plan.md). Homebrew installs the binary only. [Formula trust](docs/integration.md#1-install-the-proxy-and-prepare-the-client) · [Release binaries](https://github.com/alexei-led/claude-proxy/releases)

## Documentation

[ChatGPT subscription quickstart](docs/chatgpt-plan.md) · [Native providers and mixed routing](docs/integration.md) · [Configuration reference](docs/configuration.md) · [Quota endpoint](docs/quota.md) · [Architecture](docs/design.md) · [Verification and live-test coverage](docs/verification.md)

[Build and contribute](CONTRIBUTING.md) · [Release notes](https://github.com/alexei-led/claude-proxy/releases) · [MIT license](LICENSE)
