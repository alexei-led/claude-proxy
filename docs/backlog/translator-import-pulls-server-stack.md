---
worth: later
where: internal/relay/plan.go:18
added: 2026-11-30
---

# The translator import links a server stack into the binary

The repo imports only translator APIs, but the `builtin` package registers all formats. A `go list -deps` run shows that gin and logrus packages are linked into the binary, not only present in the module graph.

Unknown: whether upstream offers a narrow Claude-to-Codex registration package. Prefer that package if it exists. Otherwise accept the binary size and record the decision.
