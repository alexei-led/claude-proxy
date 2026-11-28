# claude-proxy

**One local endpoint for Claude Code. Native providers and ChatGPT plan models.**

claude-proxy is a local Anthropic Messages endpoint.
Keep one connection while selecting models from different providers.
Each exact model ID selects one configured upstream.

![Claude Code sends a native request through one local proxy to one selected provider.](docs/assets/overview.svg)

- **Native requests and streams.** Native providers retain their passthrough routes. Optional per-upstream retry of 503/529 answers.
- **Separate credentials.** Session OAuth on explicit passthrough routes. Server-held keys for other providers.
- **Local only.** One Go binary, a loopback listener and a private local token.

Select models directly or use [claude-model-router](https://github.com/alexei-led/claude-router)
with a mixed profile. The router chooses the model and effort.
For a GPT route, sign in with ChatGPT and use the built-in Codex translator. See [ChatGPT plan setup](docs/chatgpt-plan.md).

> **Compatibility limits:** [scoped live results](docs/verification.md#live-acceptance) cover specific client/model combinations.
> OAuth refresh, billing and untested provider combinations remain unverified.

## Install

```sh
brew install alexei-led/tap/claude-proxy
```

After configuring a profile, launch an opted-in client. The matching proxy starts automatically and is shared by sessions using that configuration:

```sh
claude-proxy run --config /path/to/profile.json -- claude --model 'deepseek-flash[1m]'
```

Homebrew is the default install method. It installs only the binary.
If Homebrew requests third-party trust, use the
[formula-specific trust step](docs/integration.md#1-install-the-proxy-and-prepare-the-client).
Configuration and startup remain manual.
[Direct binaries](https://github.com/alexei-led/claude-proxy/releases) and
[source builds](CONTRIBUTING.md#build-and-tests) remain available.

## Explore

[User guide →](docs/integration.md) ·
[Configuration reference](docs/configuration.md) ·
[Architecture](docs/design.md) ·
[Tests and readiness](docs/verification.md)

[Build and contribute](CONTRIBUTING.md) ·
[Release notes](docs/releases/v0.1.2.md) ·
[MIT license](LICENSE)
