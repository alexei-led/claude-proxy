---
worth: yes
where: cmd/claude-proxy/connect_test.go:39
added: 2026-11-30
---

# Tests depend on ambient process state

Priority: low.

On 2026-11-30, 8 tests failed with `ANTHROPIC_BASE_URL` set in the shell. With this variable unset, `go test -race ./...` passed in all packages. A proxy-configured shell is the normal environment for this project's users.

Two more ambient dependencies exist. `codex_test.go:1032-1075` combines a one-second token lifetime with a 1200 ms sleep. Mutable package-global hooks in `internal/relay/config.go:35-36`, `internal/chatgpt/session.go:48-56`, and `internal/chatgpt/codex.go:44-48` block safe test parallelization.

Fix: scrub Anthropic environment variables in test setup. Add a small clock seam for expiry tests. Capture endpoint and timing dependencies per instance at construction.
