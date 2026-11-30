---
worth: yes
where: docs/design.md:17
added: 2026-11-30
---

# Documentation states invariants that the code no longer keeps

Priority: low.

Three statements drifted from the code:

- `docs/design.md:17,20` (D3, D6) promises independent personal and work processes and no model rewriting. `examples/chatgpt-accounts.json` and `upstream_model` deliberately support one broker with two accounts and alias rewriting.
- `docs/design.md:61` and `internal/chatgpt/codex.go:126` say a renewed grant is persisted before use. `codex.go:277-283` returns an in-memory grant after a persist failure.
- `docs/verification.md:59,80` says the proxy has no third-party Go modules. `go.mod` lists OIDC, OAuth, and CLIProxyAPI dependencies.

Fix: scope D3 and D6 to native routes, state the persist fallback and its crash window, and regenerate the dependency inventory for the current release.
